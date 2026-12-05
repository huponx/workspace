package store

import "github.com/jackc/pgx/v5/pgxpool"

// Pool is the connection pool, for the audit outbox of the service (critical audit events are written to the
// database before they are sent).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }
