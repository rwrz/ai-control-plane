package ledger

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is the slice of pgxpool.Pool the purge needs.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// purgeBatch bounds one DELETE. Small enough that no single statement holds
// locks (Postgres) or grows a transaction past CockroachDB's comfortable size
// while the relay keeps inserting.
const purgeBatch = 1000

// Purge deletes every usage_events row older than cutoff, in batches, and
// returns how many went.
//
// It walks tenant by tenant so each batch is served by the (tenant,
// occurred_at) index that already exists. An index led by occurred_at alone
// would be a write hotspot on CockroachDB, and without any index every batch
// would scan the whole table.
func Purge(ctx context.Context, db DB, cutoff time.Time, pause time.Duration) (int64, error) {
	rows, err := db.Query(ctx, `SELECT DISTINCT tenant FROM usage_events`)
	if err != nil {
		return 0, err
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}

	var total int64
	for _, tenant := range tenants {
		for {
			tag, err := db.Exec(ctx, `
				DELETE FROM usage_events WHERE id IN (
					SELECT id FROM usage_events
					WHERE tenant = $1 AND occurred_at < $2
					ORDER BY occurred_at
					LIMIT $3)`, tenant, cutoff, purgeBatch)
			if err != nil {
				return total, err
			}
			total += tag.RowsAffected()
			if tag.RowsAffected() < purgeBatch {
				break
			}
			select {
			case <-ctx.Done():
				return total, ctx.Err()
			case <-time.After(pause):
			}
		}
	}
	return total, nil
}

// RunRetention purges rows older than keep, once at start and then every
// interval, until ctx ends. Several replicas running it at once is harmless:
// a row deleted by one is simply not found by the other.
func RunRetention(ctx context.Context, db DB, keep, interval time.Duration, log *slog.Logger) {
	log = log.With("component", "retention")
	log.Info("ledger retention enabled", "keep", keep, "every", interval)
	for {
		cutoff := time.Now().Add(-keep)
		start := time.Now()
		n, err := Purge(ctx, db, cutoff, 100*time.Millisecond)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			// Not fatal and not retried early: the next round covers the same
			// rows, and a purge is never urgent.
			log.Error("ledger purge failed", "err", err, "deleted_before_failure", n)
		default:
			log.Info("ledger purge done", "deleted", n,
				"cutoff", cutoff.UTC().Format(time.RFC3339), "took", time.Since(start).Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
