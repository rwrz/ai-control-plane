package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rwrz/ai-control-plane/db/migrations"
	"github.com/rwrz/ai-control-plane/internal/pricing"
)

func TestSeedDSNNeverReadsTheRelaysVariable(t *testing.T) {
	env := map[string]string{"DB_URL": "postgres://prod/ledger"}
	if _, err := seedDSN("", func(k string) string { return env[k] }); err == nil {
		t.Error("the seed took the relay's DB_URL")
	}
	env["SEED_DB_URL"] = "postgres://localhost/seed"
	if got, _ := seedDSN("", func(k string) string { return env[k] }); got != "postgres://localhost/seed" {
		t.Errorf("SEED_DB_URL gave %q", got)
	}
	if got, _ := seedDSN("postgres://localhost/flag", func(k string) string { return env[k] }); got != "postgres://localhost/flag" {
		t.Errorf("-db gave %q; the flag wins", got)
	}
}

func TestCheckHostRefusesADatabaseElsewhere(t *testing.T) {
	for dsn, ok := range map[string]bool{
		"postgres://u@localhost:5432/x":                    true,
		"postgres://u@127.0.0.1/x":                         true,
		"postgres://u@[::1]:5432/x":                        true,
		"host=/tmp dbname=x":                               true,
		"postgres://u@db.example.com/x":                    false,
		"postgres://u@localhost,db.example.com/x":          false,
		"postgres://u@10.0.0.5/x":                          false,
		"cockroachdb://u@crdb.internal:26257/x?sslmode=no": false,
	} {
		if err := checkHost(dsn, false); (err == nil) != ok {
			t.Errorf("%s: err %v, want allowed=%v", dsn, err, ok)
		}
	}
	if err := checkHost("postgres://u@db.example.com/x", true); err != nil {
		t.Errorf("-not-production must allow a named host: %v", err)
	}
	if err := checkHost("postgres://u@%zz/x", true); err == nil {
		t.Error("an unparsable DSN was accepted")
	}
}

func seedLedger(t *testing.T) *pgxpool.Pool {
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
	name := fmt.Sprintf("aicp_seed_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = conn.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = conn.Close(ctx)
	})
	ups, _ := fs.Glob(migrations.Files, "*.up.sql")
	sort.Strings(ups)
	for _, f := range ups {
		sql, _ := migrations.Files.ReadFile(f)
		if _, err := pool.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	return pool
}

func seeded(t *testing.T, pool *pgxpool.Pool) (seed, real int64) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE source = 'seed'), count(*) FILTER (WHERE source <> 'seed') FROM usage_events`).Scan(&seed, &real)
	if err != nil {
		t.Fatal(err)
	}
	return seed, real
}

func oneRow() [][]any {
	r, _ := row(&pricing.Config{}, event{tenant: "t", module: "m", feature: "f", provider: "p", model: "x", modality: "llm", unit: "tokens", at: time.Now()})
	return [][]any{r}
}

func insertReal(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `INSERT INTO usage_events
		(tenant, module, feature, provider, model, modality, unit, cost_usd, cost_known, occurred_at)
		VALUES ('real', 'm', 'f', 'gemini', 'x', 'llm', 'tokens', 1, true, now())`)
	if err != nil {
		t.Fatal(err)
	}
}

// -follow writes for hours; once real traffic lands in the ledger the next
// batch must not.
func TestEveryBatchRechecksForRealRows(t *testing.T) {
	pool := seedLedger(t)
	ctx := context.Background()
	if _, err := writeBatch(ctx, pool, oneRow()); err != nil {
		t.Fatalf("an empty ledger refused the seed: %v", err)
	}
	insertReal(t, pool)
	if n, err := writeBatch(ctx, pool, oneRow()); !errors.Is(err, errRealRows) || n != 0 {
		t.Fatalf("a batch after real rows arrived: wrote %d, err %v", n, err)
	}
	if s, r := seeded(t, pool); s != 1 || r != 1 {
		t.Errorf("%d seeded and %d real rows, want the batch after the real row dropped", s, r)
	}
}

func TestWipeRemovesOnlySeededRowsWhateverElseIsThere(t *testing.T) {
	pool := seedLedger(t)
	ctx := context.Background()
	if _, err := writeBatch(ctx, pool, append(oneRow(), oneRow()...)); err != nil {
		t.Fatal(err)
	}
	insertReal(t, pool)
	n, err := wipe(ctx, pool)
	if err != nil || n != 2 {
		t.Fatalf("wiped %d, err %v; want both seeded rows", n, err)
	}
	if s, r := seeded(t, pool); s != 0 || r != 1 {
		t.Errorf("%d seeded and %d real rows left", s, r)
	}
}
