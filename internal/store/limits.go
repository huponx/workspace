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

const userLimitSelect = `SELECT u.id::text, u.email, COALESCE(u.name, ''), COALESCE(l.max_families, 0),
	(SELECT count(*) FROM workspace_members m JOIN workspace_workspaces w ON w.id = m.workspace_id WHERE m.user_id = u.id AND w.kind = 'family')::int
	FROM identity_users u LEFT JOIN workspace_user_limits l ON l.user_id = u.id`

// GetUserLimit returns the limit of one user, ErrNotFound for an unknown user.
func (s *Store) GetUserLimit(ctx context.Context, userID string) (UserLimit, error) {
	var l UserLimit
	err := s.pool.QueryRow(ctx, userLimitSelect+` WHERE u.id::text = $1`, userID).Scan(&l.UserID, &l.Email, &l.Name, &l.MaxFamilies, &l.Used)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, ErrNotFound
	}
	return l, err
}

// SetUserLimit sets the limit of one user; 0 removes it. ErrNotFound for an unknown user.
func (s *Store) SetUserLimit(ctx context.Context, userID string, n int, by string) error {
	if n == 0 {
		if _, err := s.GetUserLimit(ctx, userID); err != nil {
			return err
		}
		_, err := s.pool.Exec(ctx, `DELETE FROM workspace_user_limits WHERE user_id::text = $1`, userID)
		return err
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO workspace_user_limits (user_id, max_families, set_by)
		SELECT id, $2, $3 FROM identity_users WHERE id::text = $1
		ON CONFLICT (user_id) DO UPDATE SET max_families = EXCLUDED.max_families, set_by = EXCLUDED.set_by, updated_at = now()`, userID, n, by)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListUserLimits lists the users with a limit of their own, by user id, after the given id (the keyset of a page).
func (s *Store) ListUserLimits(ctx context.Context, after string, size int) ([]UserLimit, error) {
	rows, err := s.pool.Query(ctx, userLimitSelect+` WHERE l.user_id IS NOT NULL AND ($1 = '' OR u.id::text > $1) ORDER BY u.id::text LIMIT $2`, after, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserLimit
	for rows.Next() {
		var l UserLimit
		if err := rows.Scan(&l.UserID, &l.Email, &l.Name, &l.MaxFamilies, &l.Used); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
