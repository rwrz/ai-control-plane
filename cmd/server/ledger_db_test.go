package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	bobpgx "github.com/stephenafamo/bob/drivers/pgx"

	"github.com/rwrz/ai-control-plane/db/migrations"
	"github.com/rwrz/ai-control-plane/internal/infra/db"
	"github.com/rwrz/ai-control-plane/internal/ledger"
	"github.com/rwrz/ai-control-plane/internal/relay"
)

// freshDatabase creates an empty database on the server TEST_DB_URL points at
// and returns its URL. The test is skipped without one; CI runs it against
// Postgres 16 (.github/workflows/ci.yml).
func freshDatabase(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("TEST_DB_URL")
	if admin == "" {
		t.Skip("TEST_DB_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	var version string
	if err := conn.QueryRow(ctx, `SELECT version()`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("aicp_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		drop := "DROP DATABASE " + name + " WITH (FORCE)"
		if engineOf(version) == engineCockroach {
			drop = "DROP DATABASE " + name + " CASCADE"
		}
		_, _ = conn.Exec(ctx, drop)
		_ = conn.Close(ctx)
	})
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	return u.String()
}

func event(tenant string, at time.Time) relay.Event {
	return relay.Event{
		Meta:        relay.Meta{Tenant: tenant, Provider: "gemini", Feature: "classify", Attrs: relay.Attrs{"location": "loc-" + tenant}},
		Modality:    "llm",
		Model:       "gemini-3.8-flash",
		InputTokens: 10, OutputTokens: 2,
		CostUSD: 0.001, CostKnown: true,
		OccurredAt: at,
	}
}

func count(t *testing.T, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM usage_events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The acceptance for running the ledger on a database: an empty one migrates to
// the latest version, the boot check passes, and an event lands.
func TestLedgerOnRealDatabase(t *testing.T) {
	dbURL := freshDatabase(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := runMigrate(dbURL, []string{"up"}, log); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	if err := runMigrate(dbURL, []string{"up"}, log); err != nil {
		t.Fatalf("second migrate up must be a no-op: %v", err)
	}
	if err := runMigrate(dbURL, []string{"down"}, log); err != nil {
		t.Fatalf("migrate down one step: %v", err)
	}
	if err := runMigrate(dbURL, []string{"up"}, log); err != nil {
		t.Fatalf("migrate up after down: %v", err)
	}

	ctx := context.Background()
	pool, err := db.NewPool(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := db.CheckSchema(ctx, pool, migrations.Latest()); err != nil {
		t.Fatalf("CheckSchema: %v", err)
	}

	led := ledger.New(bobpgx.NewPool(pool), log)
	led.Record(ctx, event("hubbly", time.Now()))
	led.Close()
	if n := count(t, pool); n != 1 {
		t.Fatalf("%d rows after one event, want 1", n)
	}

	// The dashboard query shape: group by one attr, and filter by containment.
	var loc string
	var n int
	if err := pool.QueryRow(ctx, `SELECT attrs->>'location', count(*) FROM usage_events
		WHERE attrs @> '{"location":"loc-hubbly"}' GROUP BY 1`).Scan(&loc, &n); err != nil || loc != "loc-hubbly" || n != 1 {
		t.Errorf("group by attrs->>location: %q %d %v", loc, n, err)
	}

	// A cache write is billed above input, so the row must say how much of the
	// prompt was written and for how long, or it cannot be reconciled.
	t.Run("cache writes", func(t *testing.T) {
		ev := event("anthropic-writes", time.Now())
		ev.Provider, ev.Model = "anthropic", "claude-haiku-5-5"
		ev.InputTokens, ev.CachedInputTokens, ev.CacheWriteTokens, ev.CacheWrite1hTokens = 2600, 2000, 500, 200
		led := ledger.New(bobpgx.NewPool(pool), log)
		led.Record(ctx, ev)
		led.Close()
		var in, cached, write, write1h int64
		if err := pool.QueryRow(ctx, `SELECT input_tokens, cached_input_tokens, cache_write_input_tokens,
			cache_write_1h_input_tokens FROM usage_events WHERE tenant = 'anthropic-writes'`).
			Scan(&in, &cached, &write, &write1h); err != nil {
			t.Fatal(err)
		}
		if in != 2600 || cached != 2000 || write != 500 || write1h != 200 {
			t.Errorf("row = %d/%d/%d/%d, want 2600/2000/500/200", in, cached, write, write1h)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM usage_events WHERE tenant = 'anthropic-writes'`); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("retention", func(t *testing.T) {
		old := time.Now().AddDate(0, 0, -400)
		led := ledger.New(bobpgx.NewPool(pool), log)
		for range 3 {
			led.Record(ctx, event("hubbly", old))
		}
		led.Record(ctx, event("other", old))
		led.Record(ctx, event("other", time.Now()))
		led.Close()
		if n := count(t, pool); n != 6 {
			t.Fatalf("%d rows before purge, want 6", n)
		}

		cutoff := time.Now().AddDate(0, 0, -395)
		deleted, err := ledger.Purge(ctx, pool, cutoff, 0)
		if err != nil || deleted != 4 {
			t.Fatalf("purge deleted %d, %v; want 4", deleted, err)
		}
		again, err := ledger.Purge(ctx, pool, cutoff, 0)
		if err != nil || again != 0 {
			t.Errorf("second purge deleted %d, %v; want 0", again, err)
		}
		if n := count(t, pool); n != 2 {
			t.Errorf("%d rows left, want the 2 recent ones", n)
		}
	})
}
