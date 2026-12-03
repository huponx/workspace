// Package store is the PostgreSQL access of the workspace service. The schema lives in the db-migration repository
// (workspace_* tables). The service reads two columns of identity_users (email, name) to show members and to bind an
// invitation to an e-mail; it never writes there.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound: no such workspace, member or invitation (for the caller).
	ErrNotFound = errors.New("store: not found")
	// ErrLimit: a user is in too many families, a family has too many members, or a workspace made too many invitations.
	ErrLimit = errors.New("store: limit reached")
	// ErrAlreadyMember: the e-mail of an invitation already belongs to a member.
	ErrAlreadyMember = errors.New("store: already a member")
	// ErrAlreadyInvited: a pending invitation for that e-mail exists.
	ErrAlreadyInvited = errors.New("store: already invited")
	// ErrInviteUnavailable: unknown, expired, used, revoked, or not for this account. One error for all, so
	// nothing is told about who was invited.
	ErrInviteUnavailable = errors.New("store: invitation unavailable")
)

// Kinds and roles.
const (
	KindPersonal = "personal"
	KindFamily   = "family"

	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// Workspace is a workspace as seen by one user.
type Workspace struct {
	ID          string
	Kind        string
	Name        string
	Role        string
	MemberCount int
	CreatedAt   time.Time
}

// Member is a row of workspace_members with the e-mail and name of the user.
type Member struct {
	UserID   string
	Email    string
	Name     string
	Role     string
	JoinedAt time.Time
}

// Invite is a row of workspace_invites.
type Invite struct {
	ID          string
	WorkspaceID string
	Role        string
	// Email is empty for a link-only invitation.
	Email     string
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    *time.Time
	UsedBy    string
	RevokedAt *time.Time
}

// Store wraps the pool.
type Store struct {
	pool *pgxpool.Pool
}

// New connects and pings.
func New(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return &Store{pool: pool}, nil
}

// NewFromPool wraps an existing pool (tests).
func NewFromPool(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Ping is the readiness check.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }

const workspaceColumns = `w.id::text, w.kind, w.name, m.role,
    (SELECT count(*) FROM workspace_members c WHERE c.workspace_id = w.id)::int, w.created_at`

func scanWorkspace(row pgx.Row) (Workspace, error) {
	var w Workspace
	err := row.Scan(&w.ID, &w.Kind, &w.Name, &w.Role, &w.MemberCount, &w.CreatedAt)
	return w, err
}

// EnsurePersonal returns the personal workspace of the user and creates it when it does not exist yet. The unique
// index on personal_owner_id makes this safe under concurrent calls (two tabs, two replicas): the losers wait for the
// winner's commit and read its row.
func (s *Store) EnsurePersonal(ctx context.Context, userID string) (Workspace, error) {
	var out Workspace
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_workspaces (kind, created_by, personal_owner_id)
			VALUES ('personal', $1, $1) ON CONFLICT (personal_owner_id) WHERE kind = 'personal' DO NOTHING`, userID); err != nil {
			return err
		}
		var id string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM workspace_workspaces WHERE personal_owner_id = $1 AND kind = 'personal'`, userID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner') ON CONFLICT DO NOTHING`, id, userID); err != nil {
			return err
		}
		w, err := scanWorkspace(tx.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM workspace_workspaces w
			JOIN workspace_members m ON m.workspace_id = w.id AND m.user_id = $2 WHERE w.id = $1`, id, userID))
		out = w
		return err
	})
	return out, err
}

// ListWorkspaces lists the workspaces of the user, the personal one first.
func (s *Store) ListWorkspaces(ctx context.Context, userID string) ([]Workspace, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+workspaceColumns+` FROM workspace_members m
		JOIN workspace_workspaces w ON w.id = m.workspace_id WHERE m.user_id = $1
		ORDER BY (w.kind = 'personal') DESC, w.created_at, w.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetWorkspace returns one workspace of the user, ErrNotFound when the user is not a member.
func (s *Store) GetWorkspace(ctx context.Context, workspaceID, userID string) (Workspace, error) {
	w, err := scanWorkspace(s.pool.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM workspace_workspaces w
		JOIN workspace_members m ON m.workspace_id = w.id AND m.user_id = $2 WHERE w.id::text = $1`, workspaceID, userID))
	return w, notFound(err)
}

// CreateFamily creates a family workspace owned by the user, or ErrLimit when the user is in as many as the limit allows:
// their own limit, else the one for everybody, else maxFamilies (the start-up setting). The limit is read in the same
// transaction as the count, under the lock of the user.
func (s *Store) CreateFamily(ctx context.Context, userID, name string, maxFamilies int) (Workspace, error) {
	var out Workspace
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One creation per user at a time, so the limit cannot be passed by two at once.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('workspace-families:' || $1::text, 0))`, userID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members m JOIN workspace_workspaces w ON w.id = m.workspace_id
			WHERE m.user_id = $1 AND w.kind = 'family'`, userID).Scan(&n); err != nil {
			return err
		}
		limit, err := effectiveFamilies(ctx, tx, userID, maxFamilies)
		if err != nil {
			return err
		}
		if n >= limit {
			return ErrLimit
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO workspace_workspaces (kind, name, created_by) VALUES ('family', $1, $2) RETURNING id::text`, name, userID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, id, userID); err != nil {
			return err
		}
		w, err := scanWorkspace(tx.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM workspace_workspaces w
			JOIN workspace_members m ON m.workspace_id = w.id AND m.user_id = $2 WHERE w.id = $1`, id, userID))
		out = w
		return err
	})
	return out, err
}

// Rename changes the name of a family.
func (s *Store) Rename(ctx context.Context, workspaceID, name string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE workspace_workspaces SET name = $2 WHERE id::text = $1 AND kind = 'family'`, workspaceID, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteFamily deletes a family and, by cascade, everything the apps keep in it.
func (s *Store) DeleteFamily(ctx context.Context, workspaceID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM workspace_workspaces WHERE id::text = $1 AND kind = 'family'`, workspaceID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Role returns the role and the kind of the user in a workspace, ErrNotFound when the user is not a member.
func (s *Store) Role(ctx context.Context, workspaceID, userID string) (role, kind string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT m.role, w.kind FROM workspace_members m JOIN workspace_workspaces w ON w.id = m.workspace_id
		WHERE w.id::text = $1 AND m.user_id = $2`, workspaceID, userID).Scan(&role, &kind)
	return role, kind, notFound(err)
}

// ListMembers lists the members, the owner first.
func (s *Store) ListMembers(ctx context.Context, workspaceID string) ([]Member, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.user_id::text, u.email, u.name, m.role, m.joined_at FROM workspace_members m
		JOIN identity_users u ON u.id = m.user_id WHERE m.workspace_id::text = $1
		ORDER BY CASE m.role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END, m.joined_at, m.user_id`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Name, &m.Role, &m.JoinedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetRole changes a member between admin and member. The owner's role never changes here.
func (s *Store) SetRole(ctx context.Context, workspaceID, userID, role string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE workspace_members SET role = $3 WHERE workspace_id::text = $1 AND user_id = $2 AND role <> 'owner'`, workspaceID, userID, role)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TransferOwnership makes `to` the owner and `from` an admin, in one transaction.
func (s *Store) TransferOwnership(ctx context.Context, workspaceID, from, to string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspace_workspaces WHERE id::text = $1 FOR UPDATE`, workspaceID); err != nil {
			return err
		}
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM workspace_members WHERE workspace_id::text = $1 AND user_id = $2`, workspaceID, from).Scan(&role); err != nil {
			return notFound(err)
		}
		if role != RoleOwner {
			return ErrNotFound
		}
		if err := tx.QueryRow(ctx, `SELECT role FROM workspace_members WHERE workspace_id::text = $1 AND user_id = $2`, workspaceID, to).Scan(&role); err != nil {
			return notFound(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE workspace_members SET role = 'admin' WHERE workspace_id::text = $1 AND user_id = $2`, workspaceID, from); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspace_members SET role = 'owner' WHERE workspace_id::text = $1 AND user_id = $2`, workspaceID, to)
		return err
	})
}

// RemoveMember removes a member. A family left with no member is deleted. It reports whether the workspace was deleted.
func (s *Store) RemoveMember(ctx context.Context, workspaceID, userID string) (deleted bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspace_workspaces WHERE id::text = $1 FOR UPDATE`, workspaceID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM workspace_members WHERE workspace_id::text = $1 AND user_id = $2`, workspaceID, userID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id::text = $1`, workspaceID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			deleted = true
			_, err = tx.Exec(ctx, `DELETE FROM workspace_workspaces WHERE id::text = $1 AND kind = 'family'`, workspaceID)
		}
		return err
	})
	return deleted, err
}

const inviteColumns = `i.id::text, i.workspace_id::text, i.role, COALESCE(i.email, ''), i.created_by::text, i.created_at, i.expires_at,
    i.used_at, COALESCE(i.used_by::text, ''), i.revoked_at`

func scanInvite(row pgx.Row) (Invite, error) {
	var i Invite
	err := row.Scan(&i.ID, &i.WorkspaceID, &i.Role, &i.Email, &i.CreatedBy, &i.CreatedAt, &i.ExpiresAt, &i.UsedAt, &i.UsedBy, &i.RevokedAt)
	return i, err
}

// NewInvite is what CreateInvite stores.
type NewInvite struct {
	WorkspaceID string
	Role        string
	// Email is lower case, or empty for a link-only invitation.
	Email     string
	CreatedBy string
	TokenHash []byte
	ExpiresAt time.Time
	// MaxMembers and PerDay bound the family and the rate of invitations.
	MaxMembers int
	PerDay     int
}

// CreateInvite stores an invitation. ErrLimit: the family is full or made too many invitations today;
// ErrAlreadyMember / ErrAlreadyInvited: the e-mail is a member / has a pending invitation.
func (s *Store) CreateInvite(ctx context.Context, n NewInvite) (Invite, error) {
	var out Invite
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspace_workspaces WHERE id::text = $1 FOR UPDATE`, n.WorkspaceID); err != nil {
			return err
		}
		var members, today int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id::text = $1`, n.WorkspaceID).Scan(&members); err != nil {
			return err
		}
		if members >= n.MaxMembers {
			return ErrLimit
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_invites WHERE workspace_id::text = $1 AND created_at > now() - interval '24 hours'`, n.WorkspaceID).Scan(&today); err != nil {
			return err
		}
		if today >= n.PerDay {
			return ErrLimit
		}
		if n.Email != "" {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_members m JOIN identity_users u ON u.id = m.user_id
				WHERE m.workspace_id::text = $1 AND lower(u.email) = $2)`, n.WorkspaceID, n.Email).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrAlreadyMember
			}
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_invites WHERE workspace_id::text = $1 AND email = $2
				AND used_at IS NULL AND revoked_at IS NULL AND expires_at > now())`, n.WorkspaceID, n.Email).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrAlreadyInvited
			}
		}
		var email *string
		if n.Email != "" {
			email = &n.Email
		}
		i, err := scanInvite(tx.QueryRow(ctx, `INSERT INTO workspace_invites AS i (workspace_id, token_hash, email, role, created_by, expires_at)
			VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6) RETURNING `+inviteColumns, n.WorkspaceID, n.TokenHash, email, n.Role, n.CreatedBy, n.ExpiresAt))
		out = i
		return err
	})
	return out, err
}

// ListInvites lists the invitations of a workspace, newest first.
func (s *Store) ListInvites(ctx context.Context, workspaceID string) ([]Invite, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+inviteColumns+` FROM workspace_invites i WHERE i.workspace_id::text = $1
		ORDER BY i.created_at DESC, i.id LIMIT 200`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		i, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// GetInvite returns one invitation of a workspace.
func (s *Store) GetInvite(ctx context.Context, workspaceID, inviteID string) (Invite, error) {
	i, err := scanInvite(s.pool.QueryRow(ctx, `SELECT `+inviteColumns+` FROM workspace_invites i WHERE i.workspace_id::text = $1 AND i.id::text = $2`, workspaceID, inviteID))
	return i, notFound(err)
}

// RevokeInvite revokes a pending invitation.
func (s *Store) RevokeInvite(ctx context.Context, workspaceID, inviteID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE workspace_invites SET revoked_at = now() WHERE workspace_id::text = $1 AND id::text = $2
		AND used_at IS NULL AND revoked_at IS NULL`, workspaceID, inviteID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// PurgeInvites deletes the invitations that are over (used, revoked, or expired) since longer than retention, in
// batches (no long lock), and returns how many. A pending invitation is never deleted. Safe with several workers.
func (s *Store) PurgeInvites(ctx context.Context, retention time.Duration) (int64, error) {
	const batch = 1000
	var total int64
	for {
		tag, err := s.pool.Exec(ctx, `DELETE FROM workspace_invites WHERE id IN (
			SELECT id FROM workspace_invites WHERE COALESCE(used_at, revoked_at, expires_at) < now() - make_interval(secs => $1) LIMIT $2)`,
			retention.Seconds(), batch)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < batch {
			return total, nil
		}
	}
}

// ReplaceToken gives a pending invitation a new token and expiry (the old link stops working).
func (s *Store) ReplaceToken(ctx context.Context, workspaceID, inviteID string, tokenHash []byte, expiresAt time.Time) (Invite, error) {
	i, err := scanInvite(s.pool.QueryRow(ctx, `UPDATE workspace_invites AS i SET token_hash = $3, expires_at = $4
		WHERE i.workspace_id::text = $1 AND i.id::text = $2 AND i.used_at IS NULL AND i.revoked_at IS NULL RETURNING `+inviteColumns,
		workspaceID, inviteID, tokenHash, expiresAt))
	return i, notFound(err)
}

// AcceptInvite adds the user to the workspace of the invitation. An invitation with an e-mail is accepted only by the
// account that has that e-mail and has verified it (identity_users.email_verified_at). Every other failure is ErrInviteUnavailable, the same for an unknown token. A user who
// is a member already gets the workspace back and the invitation stays pending.
func (s *Store) AcceptInvite(ctx context.Context, tokenHash []byte, userID string, maxFamilies, maxMembers int) (Workspace, error) {
	var out Workspace
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The same user accepting the same link again (a double click, a retry, a page loaded twice) gets the workspace they
		// joined, while they are still a member: accepting is idempotent for the one who used the link.
		var usedWS string
		err := tx.QueryRow(ctx, `SELECT i.workspace_id::text FROM workspace_invites i
			JOIN workspace_members m ON m.workspace_id = i.workspace_id AND m.user_id = i.used_by
			WHERE i.token_hash = $1 AND i.used_by = $2 AND i.used_at IS NOT NULL AND i.revoked_at IS NULL`, tokenHash, userID).Scan(&usedWS)
		if err == nil {
			w, err := scanWorkspace(tx.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM workspace_workspaces w
				JOIN workspace_members m ON m.workspace_id = w.id AND m.user_id = $2 WHERE w.id::text = $1`, usedWS, userID))
			out = w
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var (
			inviteID, wsID, role string
			email                *string
		)
		err = tx.QueryRow(ctx, `SELECT i.id::text, i.workspace_id::text, i.role, i.email FROM workspace_invites i
			WHERE i.token_hash = $1 AND i.used_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > now() FOR UPDATE OF i`, tokenHash).Scan(&inviteID, &wsID, &role, &email)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInviteUnavailable
			}
			return err
		}
		var userEmail string
		var disabled, deleted, verified bool
		if err := tx.QueryRow(ctx, `SELECT lower(email), disabled, deleted_at IS NOT NULL, email_verified_at IS NOT NULL FROM identity_users WHERE id = $1`, userID).Scan(&userEmail, &disabled, &deleted, &verified); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInviteUnavailable
			}
			return err
		}
		// an invitation bound to an e-mail needs the account that has it AND has proved it reads the mailbox
		if disabled || deleted || (email != nil && (*email != userEmail || !verified)) {
			return ErrInviteUnavailable
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspace_workspaces WHERE id::text = $1 FOR UPDATE`, wsID); err != nil {
			return err
		}
		var member bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_members WHERE workspace_id::text = $1 AND user_id = $2)`, wsID, userID).Scan(&member); err != nil {
			return err
		}
		if !member {
			var members, families int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id::text = $1`, wsID).Scan(&members); err != nil {
				return err
			}
			if members >= maxMembers {
				return ErrLimit
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members m JOIN workspace_workspaces w ON w.id = m.workspace_id
				WHERE m.user_id = $1 AND w.kind = 'family'`, userID).Scan(&families); err != nil {
				return err
			}
			limit, err := effectiveFamilies(ctx, tx, userID, maxFamilies)
			if err != nil {
				return err
			}
			if families >= limit {
				return ErrLimit
			}
			if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1::uuid, $2, $3)`, wsID, userID, role); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE workspace_invites SET used_at = now(), used_by = $2 WHERE id::text = $1`, inviteID, userID); err != nil {
				return err
			}
		}
		w, err := scanWorkspace(tx.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM workspace_workspaces w
			JOIN workspace_members m ON m.workspace_id = w.id AND m.user_id = $2 WHERE w.id::text = $1`, wsID, userID))
		out = w
		return err
	})
	return out, err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
