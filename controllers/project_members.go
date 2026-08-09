package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Project member management, hosted on pREST behind the workspace-scoped
// subrouter (RequireWorkspaceMembership). Routes (all under
// /v1/workspaces/projects/{pid}/members):
//
//	GET    /v1/workspaces/projects/{pid}/members          — any workspace member
//	POST   /v1/workspaces/projects/{pid}/members {userId, role?} — admin/owner
//	PATCH  /v1/workspaces/projects/{pid}/members/{uid} {role}    — admin/owner
//	DELETE /v1/workspaces/projects/{pid}/members/{uid}           — admin/owner (or self-leave)
//
// Authz chain:
//  1. Oathkeeper: Kratos session → X-User-Id, X-User-Id, X-Tenant-Id
//  2. RequireWorkspaceMembership: caller ∈ workspace
//  3. Handler: project exists in this workspace (projects.tenant_id = ws)
//  4. Handler: caller is the project owner (projects.user_id) or a
//     project_members admin, for write operations
//
// Role model: admin|member (project_members_role_check). The project owner
// (projects.user_id) is always an implicit admin and always appears in the list,
// even without an explicit project_members row. Emails are resolved from
// tenant_members at read time (project_members.email is a denormalized cache).

const (
	projectRoleAdmin  = "admin"
	projectRoleMember = "member"
)

func validProjectRole(r string) bool {
	return r == projectRoleAdmin || r == projectRoleMember
}

type projectMemberRow struct {
	UserID    string `json:"userId"`
	Email     string `json:"email,omitempty"`
	Role      string `json:"role"`
	IsOwner   bool   `json:"isOwner"`
	CreatedAt string `json:"createdAt,omitempty"`
}

// projectOwnerInWorkspace confirms the project belongs to the active workspace
// and returns the owner (projects.user_id). Returns ok=false if the project is
// absent or in a different workspace.
func projectOwnerInWorkspace(ctx context.Context, db *pgxpool.Pool, projectID, tenantID string) (ownerID string, ok bool) {
	if projectID == "" || tenantID == "" {
		return "", false
	}
	err := db.QueryRow(ctx,
		`SELECT user_id FROM projects WHERE id = $1 AND tenant_id = $2`,
		projectID, tenantID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false
	}
	if err != nil {
		slog.Error("project owner lookup: query", "err", err)
		return "", false
	}
	return ownerID, true
}

// isProjectAdmin reports whether userID may manage the project's members: the
// project owner (projects.user_id) or an explicit project_members admin.
func isProjectAdmin(ctx context.Context, db *pgxpool.Pool, projectID, userID string) bool {
	if projectID == "" || userID == "" {
		return false
	}
	var ownerID string
	if err := db.QueryRow(ctx, `SELECT user_id FROM projects WHERE id = $1`, projectID).Scan(&ownerID); err == nil && ownerID == userID {
		return true
	}
	var role string
	err := db.QueryRow(ctx,
		`SELECT role FROM project_members WHERE project_id = $1 AND user_id = $2`,
		projectID, userID).Scan(&role)
	return err == nil && role == projectRoleAdmin
}

// ProjectMembersListHandler: GET /v1/workspaces/projects/{pid}/members — any
// workspace member. The project owner (projects.user_id) is always listed as an
// admin, even without an explicit project_members row.
func ProjectMembersListHandler(w http.ResponseWriter, r *http.Request) {
	u := userFromReq(r)
	if u.ID == "" {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	tenantID := r.Header.Get("X-Tenant-Id")
	pid := mux.Vars(r)["pid"]
	db := kawaiDB()

	if _, ok := projectOwnerInWorkspace(r.Context(), db, pid, tenantID); !ok {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}

	// Explicit members (email resolved from tenant_members, owner flagged via
	// the projects join) UNION ALL the implicit owner when they have no row of
	// their own — so the owner always appears.
	rows, err := db.Query(r.Context(), `
		SELECT user_id, email, role, is_owner, created_at FROM (
			SELECT pm.user_id,
			       COALESCE(NULLIF(pm.email, ''), tm.email, '') AS email,
			       pm.role,
			       (pm.user_id = p.user_id) AS is_owner,
			       pm.created_at
			FROM project_members pm
			JOIN projects p ON p.id = pm.project_id
			LEFT JOIN tenant_members tm
			       ON tm.tenant_id = pm.tenant_id AND tm.user_id = pm.user_id
			WHERE pm.project_id = $1 AND pm.tenant_id = $2
			UNION ALL
			SELECT p.user_id,
			       COALESCE(tm.email, ''),
			       $3,
			       true,
			       p.created_at
			FROM projects p
			LEFT JOIN tenant_members tm
			       ON tm.tenant_id = $2 AND tm.user_id = p.user_id
			WHERE p.id = $1 AND p.tenant_id = $2
			  AND NOT EXISTS (
			      SELECT 1 FROM project_members pm
			      WHERE pm.project_id = $1 AND pm.user_id = p.user_id)
		) m
		ORDER BY is_owner DESC, created_at ASC`, pid, tenantID, projectRoleAdmin)
	if err != nil {
		slog.Error("project members list: query", "err", err)
		writeJSONError(w, http.StatusBadGateway, "query failed")
		return
	}
	defer rows.Close()

	out := []projectMemberRow{}
	for rows.Next() {
		var m projectMemberRow
		var createdAt *time.Time
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.IsOwner, &createdAt); err != nil {
			slog.Error("project members list: scan", "err", err)
			writeJSONError(w, http.StatusBadGateway, "scan failed")
			return
		}
		if createdAt != nil {
			m.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		}
		out = append(out, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": out})
}

// ProjectMembersCreateHandler: POST /v1/workspaces/projects/{pid}/members
// {userId, role?} — project admin/owner only. The target must already be a
// workspace member; their email is resolved from tenant_members.
func ProjectMembersCreateHandler(w http.ResponseWriter, r *http.Request) {
	u := userFromReq(r)
	if u.ID == "" {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	tenantID := r.Header.Get("X-Tenant-Id")
	pid := mux.Vars(r)["pid"]
	var body struct {
		UserID string `json:"userId"`
		Role   string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.UserID) == "" {
		writeJSONError(w, http.StatusBadRequest, "userId required")
		return
	}
	body.UserID = strings.TrimSpace(body.UserID)
	if body.Role == "" {
		body.Role = projectRoleMember
	}
	if !validProjectRole(body.Role) {
		writeJSONError(w, http.StatusBadRequest, "role must be admin|member")
		return
	}

	db := kawaiDB()

	if _, ok := projectOwnerInWorkspace(r.Context(), db, pid, tenantID); !ok {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if !isProjectAdmin(r.Context(), db, pid, u.ID) {
		writeJSONError(w, http.StatusForbidden, "only a project admin can add members")
		return
	}
	// The target must be a workspace member; resolve their email for the cache.
	var email string
	err := db.QueryRow(r.Context(),
		`SELECT email FROM tenant_members WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, body.UserID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSONError(w, http.StatusBadRequest, "user is not a workspace member")
		return
	}
	if err != nil {
		slog.Error("project member create: lookup", "err", err)
		writeJSONError(w, http.StatusBadGateway, "lookup failed")
		return
	}
	email = strings.ToLower(email)

	if _, err := db.Exec(r.Context(), `
		INSERT INTO project_members (project_id, user_id, tenant_id, email, role)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (project_id, user_id)
		DO UPDATE SET role = EXCLUDED.role, email = EXCLUDED.email, tenant_id = EXCLUDED.tenant_id`,
		pid, body.UserID, tenantID, email, body.Role); err != nil {
		slog.Error("project member create: insert", "err", err)
		writeJSONError(w, http.StatusBadGateway, "could not add member")
		return
	}
	writeJSON(w, http.StatusOK, projectMemberRow{UserID: body.UserID, Email: email, Role: body.Role})
}

// ProjectMemberUpdateHandler: PATCH /v1/workspaces/projects/{pid}/members/{uid}
// {role} — admin/owner only. The project owner's role cannot be changed (they
// are always an implicit admin).
func ProjectMemberUpdateHandler(w http.ResponseWriter, r *http.Request) {
	u := userFromReq(r)
	if u.ID == "" {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	tenantID := r.Header.Get("X-Tenant-Id")
	vars := mux.Vars(r)
	pid := vars["pid"]
	targetID := vars["uid"]
	var body struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !validProjectRole(body.Role) {
		writeJSONError(w, http.StatusBadRequest, "role must be admin|member")
		return
	}

	db := kawaiDB()

	ownerID, ok := projectOwnerInWorkspace(r.Context(), db, pid, tenantID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if !isProjectAdmin(r.Context(), db, pid, u.ID) {
		writeJSONError(w, http.StatusForbidden, "only a project admin can manage members")
		return
	}
	if targetID == ownerID {
		writeJSONError(w, http.StatusBadRequest, "cannot change the project owner's role")
		return
	}

	res, err := db.Exec(r.Context(),
		`UPDATE project_members SET role = $1
		 WHERE project_id = $2 AND user_id = $3 AND tenant_id = $4`,
		body.Role, pid, targetID, tenantID)
	if err != nil {
		slog.Error("project member update: exec", "err", err)
		writeJSONError(w, http.StatusBadGateway, "update failed")
		return
	}
	if res.RowsAffected() == 0 {
		writeJSONError(w, http.StatusNotFound, "member not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"projectId": pid, "userId": targetID, "role": body.Role})
}

// ProjectMemberRemoveHandler: DELETE /v1/workspaces/projects/{pid}/members/{uid}
// — admin/owner can remove anyone; a non-admin member can remove themselves
// (leave). The project owner cannot be removed.
func ProjectMemberRemoveHandler(w http.ResponseWriter, r *http.Request) {
	u := userFromReq(r)
	if u.ID == "" {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	tenantID := r.Header.Get("X-Tenant-Id")
	vars := mux.Vars(r)
	pid := vars["pid"]
	targetID := vars["uid"]

	db := kawaiDB()

	ownerID, ok := projectOwnerInWorkspace(r.Context(), db, pid, tenantID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if targetID == ownerID {
		writeJSONError(w, http.StatusBadRequest, "cannot remove the project owner")
		return
	}
	if targetID != u.ID && !isProjectAdmin(r.Context(), db, pid, u.ID) {
		writeJSONError(w, http.StatusForbidden, "only a project admin can remove others")
		return
	}

	if _, err := db.Exec(r.Context(),
		`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2 AND tenant_id = $3`,
		pid, targetID, tenantID); err != nil {
		slog.Error("project member remove: exec", "err", err)
		writeJSONError(w, http.StatusBadGateway, "remove failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projectId": pid, "userId": targetID, "removed": true})
}
