package console

import (
	"context"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rwrz/ai-control-plane/db/migrations"
	"github.com/rwrz/ai-control-plane/internal/pricing"
)

// freshLedger creates an empty, fully migrated database on the server
// TEST_DB_URL points at. Skipped without one; CI runs it on Postgres 16.
func freshLedger(t *testing.T) *pgxpool.Pool {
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
	name := fmt.Sprintf("aicp_console_%d", time.Now().UnixNano())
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
		drop := "DROP DATABASE " + name + " WITH (FORCE)"
		if strings.Contains(version, "CockroachDB") {
			drop = "DROP DATABASE " + name + " CASCADE"
		}
		_, _ = conn.Exec(ctx, drop)
		_ = conn.Close(ctx)
	})

	ups, _ := fs.Glob(migrations.Files, "*.up.sql")
	sort.Strings(ups)
	for _, f := range ups {
		sql, _ := migrations.Files.ReadFile(f)
		// The simple protocol, because a migration may hold several statements.
		if _, err := pool.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	return pool
}

type row struct {
	tenant, module, feature, model, unit string
	cost                                 float64
	known                                bool
	at                                   time.Time
	entityType, entityID, location       string
	input, cached, write, write1h        int64
}

func insert(t *testing.T, pool *pgxpool.Pool, rows ...row) {
	t.Helper()
	for _, r := range rows {
		var attrs any
		if r.location != "" {
			attrs = map[string]string{"location": r.location}
		}
		unit := r.unit
		if unit == "" {
			unit = "tokens"
		}
		var entityType, entityID any
		if r.entityID != "" {
			entityType, entityID = r.entityType, r.entityID
		}
		_, err := pool.Exec(context.Background(), `INSERT INTO usage_events
			(tenant, module, feature, provider, model, modality, unit, input_tokens, cached_input_tokens,
			 cost_usd, cost_known, occurred_at, entity_type, entity_id, attrs,
			 cache_write_input_tokens, cache_write_1h_input_tokens)
			VALUES ($1, $2, $3, 'gemini', $4, 'llm', $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			r.tenant, r.module, r.feature, r.model, unit, r.input, r.cached, r.cost, r.known, r.at,
			entityType, entityID, attrs, r.write, r.write1h)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// ledgerFixture is a small, known ledger around a pinned "now" of
// 7 Dec 2026 15:30 in São Paulo.
func ledgerFixture(t *testing.T) (http.Handler, time.Time) {
	pool, now := ledgerPool(t)
	c := newConsole(t, Config{DB: pool, Now: func() time.Time { return now }})
	return c.Handler(), now
}

func ledgerPool(t *testing.T) (*pgxpool.Pool, time.Time) {
	pool := freshLedger(t)
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	today := func(h, m int) time.Time { return time.Date(2026, 12, 7, h, m, 0, 0, saoPaulo) }
	day := func(back, h int) time.Time { return time.Date(2026, 12, 7-back, h, 0, 0, 0, saoPaulo) }
	insert(t, pool,
		row{tenant: "hubbly", module: "assistant", feature: "chat_reply", model: "gemini-3.8-flash", cost: 2, known: true,
			at: today(9, 10), entityType: "conversation", entityID: "c1", location: "loc-a", input: 1000, cached: 400},
		row{tenant: "hubbly", module: "assistant", feature: "chat_reply", model: "gemini-3.8-flash", cost: 1, known: true,
			at: today(14, 50), entityType: "conversation", entityID: "c1", location: "loc-b"},
		row{tenant: "monorepo", module: "backend", feature: "=HYPERLINK(1)", model: "gpt-5-mini", cost: 0.5, known: true,
			at: today(15, 20)},
		row{tenant: "hubbly", module: "assistant", feature: "chat_reply", model: "gemini-3.8-flash", cost: 1, known: true, at: day(1, 10)},
		row{tenant: "hubbly", module: "assistant", feature: "chat_reply", model: "gemini-3.8-flash", cost: 4, known: true, at: day(1, 20)},
		row{tenant: "frontend", module: "web", feature: "search", model: "acme/x", cost: 0, known: false, at: day(3, 12)},
		// Outside every window the tests read, so it must never show.
		row{tenant: "ghost", module: "old", feature: "old", model: "old", cost: 1000, known: true, at: day(200, 12)},
	)
	return pool, now
}

func get(t *testing.T, h http.Handler, path string) (int, string, http.Header) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.SetBasicAuth("admin", "pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String(), rec.Header()
}

// mustContain checks the text as a browser shows it: html/template writes
// "+" as "&#43;", which is the same character on screen.
func mustContain(t *testing.T, page, body string, want ...string) {
	t.Helper()
	body = html.UnescapeString(body)
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s lacks %q", page, w)
		}
	}
}

func TestPagesReadTheLedger(t *testing.T) {
	h, _ := ledgerFixture(t)

	t.Run("overview, today", func(t *testing.T) {
		code, body, _ := get(t, h, "/?range=today")
		if code != 200 {
			t.Fatalf("status %d: %s", code, body)
		}
		mustContain(t, "the meter", body,
			"Spent today, by 15:30",
			`data-k="today">$3.50<`,
			`+250%</span> against yesterday by this time, $1.00`,
			`data-k="hour">$1.50<`,
			`data-k="mtd">$8.50<`, // 3.50 today + 5.00 yesterday
		)
		mustContain(t, "the period", body, `data-k="cost">$3.50<`, `data-k="calls">3<`, "40.0%")
		// Against the same hours yesterday: hubbly 3.00 vs 1.00, monorepo new.
		mustContain(t, "what moved", body, "+$2.00", "+200%", "+$0.50", ">new<")
		mustContain(t, "latest calls", body, "=HYPERLINK(1)", "chat_reply")
		if strings.Contains(body, "ghost") {
			t.Error("a row from 200 days ago reached today's page")
		}
		if strings.Index(body, "=HYPERLINK(1)") > strings.Index(body, "chat_reply</span>") {
			t.Error("the newest call must come first in the feed")
		}
	})

	t.Run("overview, unpriced warning", func(t *testing.T) {
		_, body, _ := get(t, h, "/?range=7d")
		mustContain(t, "7 days", body, "calls have no price", `data-k="cost">$8.50<`)
	})

	t.Run("a filter narrows everything", func(t *testing.T) {
		_, body, _ := get(t, h, "/?range=today&tenant=monorepo")
		mustContain(t, "monorepo only", body, `data-k="today">$0.50<`, `data-k="cost">$0.50<`)
	})

	t.Run("explore by attribute", func(t *testing.T) {
		code, body, _ := get(t, h, "/explore?range=today&by=attr:location")
		if code != 200 {
			t.Fatalf("status %d", code)
		}
		mustContain(t, "by location", body, "loc-a", "loc-b", "$2.00", "$1.00", "attr_value=loc-a")
		_, body, _ = get(t, h, "/?range=today&by=attr:location")
		// A mover clicked while split by an attribute filters by that attribute.
		mustContain(t, "movers by location", body, "attr=location&attr_value=loc-a")
		_, body, _ = get(t, h, "/explore?range=today&by=module&attr=location&attr_value=loc-b")
		mustContain(t, "loc-b only", body, `<td class="num strong">$1.00</td>`)
		if strings.Contains(body, "$2.00") {
			t.Error("the loc-a call leaked through an attribute filter")
		}
	})

	t.Run("explore csv", func(t *testing.T) {
		code, body, hdr := get(t, h, "/explore?range=today&by=feature&format=csv")
		if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/csv") {
			t.Fatalf("status %d, type %q", code, hdr.Get("Content-Type"))
		}
		if !strings.Contains(hdr.Get("Content-Disposition"), "usage-by-feature.csv") {
			t.Errorf("disposition %q", hdr.Get("Content-Disposition"))
		}
		mustContain(t, "csv", body, "feature,calls,", "chat_reply,2,0,1000,400,0,0.0,3.000000", "'=HYPERLINK(1)")
	})

	t.Run("entities", func(t *testing.T) {
		_, body, _ := get(t, h, "/entities?range=today")
		mustContain(t, "entities", body, ">conversation<", "$3.00", "c1", "5h40m")
	})

	t.Run("models", func(t *testing.T) {
		_, body, _ := get(t, h, "/models?range=7d")
		mustContain(t, "models", body, "Models without a price", "acme/x", "gemini-3.8-flash")
	})

	t.Run("a bad filter is explained, not a 500", func(t *testing.T) {
		code, body, _ := get(t, h, "/explore?by=nope")
		if code != 200 || !strings.Contains(body, "unknown dimension") {
			t.Errorf("status %d", code)
		}
		code, body, _ = get(t, h, "/?from=2026-12-05&to=2026-12-01")
		if code != 200 || !strings.Contains(body, "the range ends before it starts") {
			t.Errorf("status %d", code)
		}
	})
}

func TestADatabaseFailureShowsAMessageNotSQL(t *testing.T) {
	pool := freshLedger(t)
	pool.Close()
	c := newConsole(t, Config{DB: pool})
	code, body, _ := get(t, c.Handler(), "/")
	if code != http.StatusInternalServerError {
		t.Errorf("status %d", code)
	}
	if !strings.Contains(body, "The cause is in the server log") || strings.Contains(body, "SELECT") {
		t.Errorf("body: %s", body)
	}
}

func TestOverviewDetails(t *testing.T) {
	pool, now := ledgerPool(t)
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"gemini-3.8-flash": {InputPerMtok: 1, CachedInputPerMtok: 0.1},
	}}
	h := newConsole(t, Config{DB: pool, Prices: prices, Now: func() time.Time { return now }}).Handler()

	_, body, _ := get(t, h, "/?range=today&by=module")
	// 400 cached tokens at $0.90/M less than plain input.
	mustContain(t, "cache savings", body, "$0.0004</b> saved by prompt caching")
	mustContain(t, "the chosen split", body, "Module, against yesterday by this time")
	mustContain(t, "the chart", body, "Mon 07 Dec 09:00")
	mustContain(t, "the filter pickers", body, "<option >hubbly</option>", "<option >gpt-5-mini</option>", "<option >location</option>")

	// monorepo's only call today sent no LLM input: a cache rate over nothing
	// is not 0%.
	_, body, _ = get(t, h, "/?range=today&tenant=monorepo")
	if strings.Contains(body, "of LLM input from cache") {
		t.Error("a window with no LLM input showed a cache rate")
	}
}

func TestExploreShares(t *testing.T) {
	h, _ := ledgerFixture(t)
	_, body, _ := get(t, h, "/explore?range=today&by=tenant&tenant=monorepo")
	mustContain(t, "a single row under a dollar", body, `<span class="muted">100.0%</span>`)
	// 4 Dec holds one unpriced call: a total of $0 shares as 0%, not NaN.
	_, body, _ = get(t, h, "/explore?from=2026-12-04&to=2026-12-04&by=tenant")
	mustContain(t, "a $0 window", body, "frontend", `<span class="muted">0.0%</span>`)
	if strings.Contains(body, "NaN") {
		t.Error("a $0 window divided by zero")
	}
}

func TestModelsListsOnlyUnpricedModelsAsUnpriced(t *testing.T) {
	h, _ := ledgerFixture(t)
	_, body, _ := get(t, h, "/models?range=7d")
	start := strings.Index(body, "Models without a price")
	end := strings.Index(body[start:], "</table>")
	if start < 0 || end < 0 {
		t.Fatalf("no unpriced section: %s", body)
	}
	section := body[start : start+end]
	if !strings.Contains(section, "acme/x") || strings.Contains(section, "gemini-3.8-flash") {
		t.Errorf("unpriced section: %s", section)
	}
}

func TestSeriesKeysAreRankedByMoney(t *testing.T) {
	pool, now := ledgerPool(t)
	f := Filter{Loc: saoPaulo, From: localMidnight(now, saoPaulo), To: now}
	by, _ := ParseDimension("feature")
	s, err := querySeries(context.Background(), pool, f, by)
	if err != nil {
		t.Fatal(err)
	}
	// "=HYPERLINK(1)" sorts first by name; chat_reply spent more.
	if strings.Join(s.Keys, ",") != "chat_reply,=HYPERLINK(1)" {
		t.Errorf("keys %q", s.Keys)
	}
}

func TestSeriesFoldsPastSevenKeys(t *testing.T) {
	pool := freshLedger(t)
	day := func(d int) time.Time { return time.Date(2026, 12, d, 12, 0, 0, 0, time.UTC) }
	for i := 1; i <= 8; i++ {
		tenant := fmt.Sprintf("t%d", i)
		cost := float64(9 - i) // t1 spends most
		insert(t, pool, row{tenant: tenant, module: "m", feature: "f", model: "x", cost: cost, known: true, at: day(1)})
		if i < 8 {
			insert(t, pool, row{tenant: tenant, module: "m", feature: "f", model: "x", cost: cost, known: true, at: day(2)})
		}
	}
	by, _ := ParseDimension("tenant")
	series := func(d int) Series {
		from := time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC)
		s, err := querySeries(context.Background(), pool, Filter{Loc: time.UTC, From: from, To: from.AddDate(0, 0, 1)}, by)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	eight := series(1)
	if strings.Join(eight.Keys, ",") != "t1,t2,t3,t4,t5,t6,t7,"+OtherKey {
		t.Errorf("eight keys: %q", eight.Keys)
	}
	var other float64
	for _, v := range eight.Cost[OtherKey] {
		other += v
	}
	if other != 1 {
		t.Errorf("other holds %v, want t8's $1", other)
	}
	if seven := series(2); strings.Join(seven.Keys, ",") != "t1,t2,t3,t4,t5,t6,t7" {
		t.Errorf("seven keys fit without folding: %q", seven.Keys)
	}
}

func TestMonthToDateStartsAtLocalMidnightOnTheFirst(t *testing.T) {
	pool := freshLedger(t)
	insert(t, pool,
		row{tenant: "a", module: "m", feature: "f", model: "x", cost: 100, known: true, at: time.Date(2026, 11, 30, 23, 59, 59, 0, saoPaulo)},
		row{tenant: "a", module: "m", feature: "f", model: "x", cost: 2, known: true, at: time.Date(2026, 12, 1, 0, 0, 0, 0, saoPaulo)},
	)
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	h := newConsole(t, Config{DB: pool, Now: func() time.Time { return now }}).Handler()
	_, body, _ := get(t, h, "/?range=today")
	mustContain(t, "month to date", body, `data-k="mtd">$2.00<`)
}

func TestOverviewShowsWhatCacheWritesLost(t *testing.T) {
	pool := freshLedger(t)
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	insert(t, pool, row{tenant: "a", module: "m", feature: "f", model: "claude-haiku-5-5", cost: 0.181, known: true,
		at: now.Add(-time.Hour), input: 1_000_000, cached: 100_000, write: 900_000, write1h: 900_000})
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{"claude-haiku-5-5": {
		InputPerMtok: 0.10, CachedInputPerMtok: 0.01, CacheWritePerMtok: 0.125, CacheWrite1hPerMtok: 0.20,
	}}}
	h := newConsole(t, Config{DB: pool, Prices: prices, Now: func() time.Time { return now }}).Handler()
	_, body, _ := get(t, h, "/?range=today")
	mustContain(t, "cache loss", body, "$0.08</b> lost to prompt caching")
	if strings.Contains(body, "saved by prompt caching") {
		t.Error("a window that paid more for caching than it saved reported a saving")
	}
}

// Explore shows the top keys only; what it cuts must still be in the total,
// the shares and the export, or the long tail silently disappears.
func TestExploreFoldsTheKeysPastTheLimit(t *testing.T) {
	pool := freshLedger(t)
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	insert(t, pool, row{tenant: "big", module: "m", feature: "f", model: "x", cost: 100, known: true, at: now.Add(-time.Hour)})
	_, err := pool.Exec(context.Background(), `INSERT INTO usage_events
		(tenant, module, feature, provider, model, modality, unit, cost_usd, cost_known, occurred_at)
		SELECT 't' || lpad(i::text, 3, '0'), 'm', 'f', 'gemini', 'x', 'llm', 'tokens', 1, true, $1
		FROM generate_series(1, $2::int) i`, now.Add(-time.Hour), exploreLimit)
	if err != nil {
		t.Fatal(err)
	}
	h := newConsole(t, Config{DB: pool, Now: func() time.Time { return now }}).Handler()

	_, body, _ := get(t, h, "/explore?range=today&by=tenant")
	// 100 + 500 × 1: the table holds big and 499 others; one folds away.
	mustContain(t, "the folded table", body, OtherKey, `<td class="num strong">$600.00</td>`, "16.7%")

	_, body, _ = get(t, h, "/explore?range=today&by=tenant&format=csv")
	mustContain(t, "the folded csv", body, OtherKey+",1,0,0,0,0,0.0,1.000000")
	if lines := strings.Count(body, "\n"); lines != exploreLimit+2 {
		t.Errorf("csv has %d lines, want a header, %d rows and the folded one", lines, exploreLimit)
	}
}

// A range that ends today is only partly over: it is compared with as much
// time just before it as it has run, not with a whole window.
func TestMoversCompareAsMuchTimeAsTheRangeHasRun(t *testing.T) {
	pool, now := ledgerPool(t)
	// 6 Dec 05:00 is more than 15 h 30 min before 7 Dec: outside the comparison.
	insert(t, pool, row{tenant: "hubbly", module: "assistant", feature: "chat_reply", model: "gemini-3.8-flash", cost: 2, known: true,
		at: time.Date(2026, 12, 6, 5, 0, 0, 0, saoPaulo)})
	h := newConsole(t, Config{DB: pool, Now: func() time.Time { return now }}).Handler()
	_, body, _ := get(t, h, "/?from=2026-12-07&to=2026-12-07&by=tenant")
	// hubbly: $3 today against $1 + $4 on 6 Dec from 08:30.
	mustContain(t, "what moved", body, "−$2.00", "−40%", "Tenant, against the 15 h 30 min before 7 Dec, as long as the range has run")
}

// A key outside the top keys of either window still compares against what it
// really spent before, not against nothing.
func TestMoversCompareKeysOutsideTheTopOfEitherWindow(t *testing.T) {
	pool := freshLedger(t)
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	today, yesterday := now.Add(-5*time.Hour), now.Add(-29*time.Hour)
	for _, at := range []time.Time{today, yesterday} {
		_, err := pool.Exec(context.Background(), `INSERT INTO usage_events
			(tenant, module, feature, provider, model, modality, unit, cost_usd, cost_known, occurred_at)
			SELECT 'p' || lpad(i::text, 3, '0'), 'm', 'f', 'gemini', 'x', 'llm', 'tokens', 10, true, $1
			FROM generate_series(1, $2::int) i`, at, moverScope)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(t, pool,
		row{tenant: "small", module: "m", feature: "f", model: "x", cost: 1.5, known: true, at: today},
		row{tenant: "small", module: "m", feature: "f", model: "x", cost: 1, known: true, at: yesterday},
	)
	h := newConsole(t, Config{DB: pool, Now: func() time.Time { return now }}).Handler()
	_, body, _ := get(t, h, "/?range=today&by=tenant")
	mustContain(t, "what moved", body, "+$0.50", "+50%")
}

// Nothing is cut when every key fits, so there is nothing to fold.
func TestExploreFoldsNothingWhenEveryKeyFits(t *testing.T) {
	h, _ := ledgerFixture(t)
	for _, path := range []string{"/explore?range=today&by=feature", "/explore?range=today&by=feature&format=csv"} {
		if _, body, _ := get(t, h, path); strings.Contains(body, OtherKey) {
			t.Errorf("%s folded a remainder that is not there", path)
		}
	}
}

// The overview's lists draw each key's share of their total as a bar.
func TestOverviewListsShareTheirTotal(t *testing.T) {
	h, _ := ledgerFixture(t)
	// monorepo's one call is $0.50: under a dollar, still the whole of it.
	_, body, _ := get(t, h, "/?range=today&tenant=monorepo")
	mustContain(t, "a single key under a dollar", body, "--w: 100.0%")
	// 4 Dec holds one unpriced call: a total of $0 draws no bar, not NaN.
	_, body, _ = get(t, h, "/?from=2026-12-04&to=2026-12-04")
	if strings.Contains(body, "NaN") {
		t.Error("a $0 window divided by zero")
	}
}
