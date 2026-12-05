package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Info is the name and kind of a workspace, for the services that only hold its id.
type Info struct {
	ID   string
	Kind string
	Name string
}

// DirectoryMember is a membership without the profile data of the user (that stays in identity).
type DirectoryMember struct {
	UserID string
	Role   string
}

// DirectoryEntry is a workspace with its members.
type DirectoryEntry struct {
	Info
	Members []DirectoryMember
}

// Info returns the name and kind of a workspace, ErrNotFound when it does not exist.
func (s *Store) Info(ctx context.Context, workspaceID string) (Info, error) {
	var i Info
	err := s.pool.QueryRow(ctx, `SELECT id::text, kind, name FROM workspace_workspaces WHERE id::text = $1`, workspaceID).
		Scan(&i.ID, &i.Kind, &i.Name)
	return i, notFound(err)
}

// MemberRoles lists the memberships of a workspace (an unknown workspace has none), the owner first.
func (s *Store) MemberRoles(ctx context.Context, workspaceID string) ([]DirectoryMember, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id::text, role FROM workspace_members WHERE workspace_id::text = $1
		ORDER BY CASE role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END, joined_at, user_id`, workspaceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (DirectoryMember, error) {
		var m DirectoryMember
		return m, r.Scan(&m.UserID, &m.Role)
	})
}

// Directory returns the workspaces among ids that exist, with their members. Unknown ids are left out.
func (s *Store) Directory(ctx context.Context, ids []string) ([]DirectoryEntry, error) {
	rows, err := s.pool.Query(ctx, `SELECT w.id::text, w.kind, w.name, m.user_id::text, m.role
		FROM workspace_workspaces w LEFT JOIN workspace_members m ON m.workspace_id = w.id
		WHERE w.id::text = ANY ($1) ORDER BY w.id, m.joined_at, m.user_id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DirectoryEntry
	for rows.Next() {
		var e Info
		var uid, role *string
		if err := rows.Scan(&e.ID, &e.Kind, &e.Name, &uid, &role); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != e.ID {
			out = append(out, DirectoryEntry{Info: e})
		}
		if uid != nil && role != nil {
			last := &out[len(out)-1]
			last.Members = append(last.Members, DirectoryMember{UserID: *uid, Role: *role})
		}
	}
	return out, rows.Err()
}

// Membership is a workspace a user is in.
type Membership struct {
	WorkspaceID string
	Kind        string
	Role        string
}

// Memberships lists the workspaces of a user with their role there.
func (s *Store) Memberships(ctx context.Context, userID string) ([]Membership, error) {
	rows, err := s.pool.Query(ctx, `SELECT w.id::text, w.kind, m.role FROM workspace_members m
		JOIN workspace_workspaces w ON w.id = m.workspace_id WHERE m.user_id::text = $1 ORDER BY w.created_at, w.id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Membership, error) {
		var m Membership
		return m, r.Scan(&m.WorkspaceID, &m.Kind, &m.Role)
	})
}

// DeleteWorkspace deletes the row of a workspace of any kind (its members and invitations go with it, they are tables
// of this service). The data other services keep for it is deleted by the caller before. ErrNotFound when it is gone.
func (s *Store) DeleteWorkspace(ctx context.Context, workspaceID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM workspace_workspaces WHERE id::text = $1`, workspaceID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ForgetUser removes what this service keeps of a deleted account, except the workspaces they own (the caller deletes
// those first): the memberships, the user limit and the references to the user. Per column:
//   - workspace_members.user_id, workspace_user_limits.user_id: deleted (personal data of the user)
//   - workspace_invites.created_by (NOT NULL): kept as an opaque id, but a pending invitation is revoked (nobody
//     answers for it any more); used_by: set to NULL
//   - workspace_limits.updated_by, workspace_user_limits.set_by: set to NULL
//   - workspace_workspaces.created_by (NOT NULL): kept as an opaque id (the workspace belongs to its members)
func (s *Store) ForgetUser(ctx context.Context, userID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, q := range []string{
			`DELETE FROM workspace_members WHERE user_id::text = $1`,
			`UPDATE workspace_invites SET revoked_at = now() WHERE created_by::text = $1 AND used_at IS NULL AND revoked_at IS NULL`,
			`UPDATE workspace_invites SET used_by = NULL WHERE used_by::text = $1`,
			`DELETE FROM workspace_user_limits WHERE user_id::text = $1`,
			`UPDATE workspace_user_limits SET set_by = NULL WHERE set_by::text = $1`,
			`UPDATE workspace_limits SET updated_by = NULL WHERE updated_by::text = $1`,
		} {
			if _, err := tx.Exec(ctx, q, userID); err != nil {
				return err
			}
		}
		return nil
	})
}
