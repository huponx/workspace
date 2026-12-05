package store

import (
	"context"
	"errors"

	"github.com/huponx/gocommon/limits"
	"github.com/jackc/pgx/v5"
)

// Limit bounds of the number of family workspaces of a user.
const (
	MinFamilies        = 1
	MaxFamiliesCeiling = 100
)

// UserLimit is the limit of one user with what they use.
type UserLimit struct {
	UserID, Email, Name string
	// MaxFamilies is the limit set for the user, 0 when none.
	MaxFamilies int
	// Used is how many family workspaces the user is in.
	Used int
}

// querier is what a pool and a transaction share.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func intPtr(q querier, ctx context.Context, sql string, args ...any) (*int, error) {
	var v *int
	err := q.QueryRow(ctx, sql, args...).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return v, err
}

// effectiveFamilies is the limit that applies to the user: their own, else the one for everybody, else def.
func effectiveFamilies(ctx context.Context, q querier, userID string, def int) (int, error) {
	own, err := intPtr(q, ctx, `SELECT max_families FROM workspace_user_limits WHERE user_id = $1`, userID)
	if err != nil {
		return 0, err
	}
	global, err := intPtr(q, ctx, `SELECT max_families FROM workspace_limits WHERE id = 1`)
	if err != nil {
		return 0, err
	}
	return limits.Effective(own, global, def), nil
}

// EffectiveFamilies is the limit that applies to the user, def being the start-up setting.
func (s *Store) EffectiveFamilies(ctx context.Context, userID string, def int) (int, error) {
	return effectiveFamilies(ctx, s.pool, userID, def)
}

// GlobalFamilies is the limit set for everybody, 0 when none.
func (s *Store) GlobalFamilies(ctx context.Context) (int, error) {
	v, err := intPtr(s.pool, ctx, `SELECT max_families FROM workspace_limits WHERE id = 1`)
	if v == nil {
		return 0, err
	}
	return *v, err
}

// SetGlobalFamilies sets the limit for everybody; 0 removes it.
func (s *Store) SetGlobalFamilies(ctx context.Context, n int, by string) error {
	if n == 0 {
		_, err := s.pool.Exec(ctx, `DELETE FROM workspace_limits WHERE id = 1`)
		return err
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO workspace_limits (id, max_families, updated_by) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET max_families = EXCLUDED.max_families, updated_by = EXCLUDED.updated_by, updated_at = now()`, n, by)
	return err
}

// GetUserLimit returns the limit of one user (MaxFamilies 0: none of their own) and the families they are in. Whether
// the user exists is for the caller to check (identity); Email and Name stay empty.
func (s *Store) GetUserLimit(ctx context.Context, userID string) (UserLimit, error) {
	l := UserLimit{UserID: userID}
	err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT max_families FROM workspace_user_limits WHERE user_id::text = $1), 0),
		(SELECT count(*) FROM workspace_members m JOIN workspace_workspaces w ON w.id = m.workspace_id
			WHERE m.user_id::text = $1 AND w.kind = 'family')::int`, userID).Scan(&l.MaxFamilies, &l.Used)
	return l, err
}

// SetUserLimit sets the limit of one user; 0 removes it. The caller checked that the user exists.
func (s *Store) SetUserLimit(ctx context.Context, userID string, n int, by string) error {
	if n == 0 {
		_, err := s.pool.Exec(ctx, `DELETE FROM workspace_user_limits WHERE user_id::text = $1`, userID)
		return err
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO workspace_user_limits (user_id, max_families, set_by) VALUES ($1::uuid, $2, $3::uuid)
		ON CONFLICT (user_id) DO UPDATE SET max_families = EXCLUDED.max_families, set_by = EXCLUDED.set_by, updated_at = now()`, userID, n, by)
	return err
}

// ListUserLimits lists the users with a limit of their own, by user id, after the given id (the keyset of a page).
// Email and Name stay empty (identity).
func (s *Store) ListUserLimits(ctx context.Context, after string, size int) ([]UserLimit, error) {
	rows, err := s.pool.Query(ctx, `SELECT l.user_id::text, l.max_families,
		(SELECT count(*) FROM workspace_members m JOIN workspace_workspaces w ON w.id = m.workspace_id WHERE m.user_id = l.user_id AND w.kind = 'family')::int
		FROM workspace_user_limits l WHERE ($1 = '' OR l.user_id::text > $1) ORDER BY l.user_id::text LIMIT $2`, after, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserLimit
	for rows.Next() {
		var l UserLimit
		if err := rows.Scan(&l.UserID, &l.MaxFamilies, &l.Used); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
