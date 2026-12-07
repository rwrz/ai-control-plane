// Package db builds the pgx connection pool used against CockroachDB.
package db

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// NewPool opens and pings a pgx pool. It accepts cockroachdb://, cockroach://,
// postgres://, or postgresql:// DSNs — the cockroachdb schemes (used by
// golang-migrate) are rewritten to postgres:// for pgx, which speaks the same
// wire protocol to CockroachDB.
func NewPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return NewPoolMax(ctx, dsn, 0)
}

// NewPoolMax is NewPool holding at most maxConns connections; 0 keeps pgx's
// default.
func NewPoolMax(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(NormalizeScheme(dsn))
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// NormalizeScheme rewrites the cockroachdb schemes to postgres://, which pgx
// reads; anything else is returned as given.
func NormalizeScheme(dsn string) string {
	for _, p := range []string{"cockroachdb://", "cockroach://"} {
		if strings.HasPrefix(dsn, p) {
			return "postgres://" + strings.TrimPrefix(dsn, p)
		}
	}
	return dsn
}
