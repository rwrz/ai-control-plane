package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/rwrz/ai-control-plane/internal/infra/db"
)

// seedDSN takes the ledger from -db or SEED_DB_URL only. Not DB_URL: that is
// the relay's own variable, and a shell set up to run the relay would point
// the seed at the real ledger without anyone typing its address.
func seedDSN(flagValue string, getenv func(string) string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := getenv("SEED_DB_URL"); v != "" {
		return v, nil
	}
	return "", errors.New("set -db or SEED_DB_URL (DB_URL is the relay's, and is not read)")
}

// checkHost refuses a database that is not on this machine unless the
// operator vouches for it: an empty production ledger passes the real-row
// guard, and the guard is all that stands between the seed and a real bill.
func checkHost(dsn string, notProduction bool) error {
	cfg, err := pgconn.ParseConfig(db.NormalizeScheme(dsn))
	if err != nil {
		return err
	}
	hosts := []string{cfg.Host}
	for _, fb := range cfg.Fallbacks {
		hosts = append(hosts, fb.Host)
	}
	for _, h := range hosts {
		if !localHost(h) && !notProduction {
			return fmt.Errorf("refusing host %q: the seed writes only to a local database unless -not-production is given", h)
		}
	}
	return nil
}

func localHost(h string) bool {
	switch h {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return strings.HasPrefix(h, "/") // a unix socket directory
}

var errRealRows = errors.New("the ledger holds real rows")

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// guard fails when anything but seeded rows is in the ledger: fake spend mixed
// into real spend cannot be told apart afterwards by anyone reading a total.
func guard(ctx context.Context, db querier) error {
	var real int64
	if err := db.QueryRow(ctx, `SELECT count(*) FROM usage_events WHERE source <> $1`, source).Scan(&real); err != nil {
		return err
	}
	if real > 0 {
		return fmt.Errorf("%w (%d)", errRealRows, real)
	}
	return nil
}

type ledgerDB interface {
	querier
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	CopyFrom(ctx context.Context, table pgx.Identifier, columns []string, src pgx.CopyFromSource) (int64, error)
}

// writeBatch checks the guard before every write, not once at start: -follow
// runs for hours, and a ledger that starts receiving real traffic meanwhile
// must stop receiving fake traffic.
func writeBatch(ctx context.Context, db ledgerDB, rows [][]any) (int64, error) {
	if err := guard(ctx, db); err != nil {
		return 0, err
	}
	return db.CopyFrom(ctx, pgx.Identifier{"usage_events"}, columns, pgx.CopyFromRows(rows))
}

// wipe deletes only what the seed wrote, so it is safe whatever else the
// ledger holds.
func wipe(ctx context.Context, db ledgerDB) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM usage_events WHERE source = $1`, source)
	return tag.RowsAffected(), err
}
