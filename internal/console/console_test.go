package console

import (
	"html/template"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rwrz/ai-control-plane/internal/pricing"
)

var saoPaulo = mustZone("America/Sao_Paulo")

func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newConsole(t *testing.T, cfg Config) *Console {
	t.Helper()
	if cfg.Password == "" {
		cfg.Password = "pw"
	}
	if cfg.Log == nil {
		cfg.Log = quiet()
	}
	if cfg.Location == nil {
		cfg.Location = saoPaulo
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewRefusesAnEmptyPassword(t *testing.T) {
	if _, err := New(Config{Log: quiet()}); err == nil {
		t.Fatal("a console with no password would show every tenant's spend to anyone")
	}
}

func TestEveryPageNeedsThePassword(t *testing.T) {
	h := newConsole(t, Config{Password: "right"}).Handler()
	for _, path := range []string{"/", "/explore", "/entities", "/models", "/status", "/static/console.css"} {
		for _, pass := range []string{"", "wrong", "righ", "right "} {
			req := httptest.NewRequest("GET", path, nil)
			if pass != "" {
				req.SetBasicAuth("admin", pass)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s with password %q: status %d, want 401", path, pass, rec.Code)
			}
			if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "Basic") {
				t.Errorf("%s: no Basic challenge, so a browser would never ask", path)
			}
		}
	}
}

func TestStatusPageShowsTheInstanceWithoutTouchingTheDatabase(t *testing.T) {
	h := newConsole(t, Config{Status: Status{
		Version: "v9.9.9", SchemaVersion: 14, RetentionDays: 0,
		Tenants:   []string{"hubbly", "monorepo"},
		Providers: map[string]bool{"gemini": true, "openai": false},
		Targets:   map[string]string{"gemini": "http://fake:8080"},
	}}).Handler()
	req := httptest.NewRequest("GET", "/status", nil)
	req.SetBasicAuth("admin", "pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, body)
	}
	for _, want := range []string{"v9.9.9", "keep everything", "hubbly", "monorepo", "credential set", "not configured", "→ http://fake:8080"} {
		if !strings.Contains(body, want) {
			t.Errorf("status page lacks %q", want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP %q does not keep the page to its own origin", csp)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("spend pages must not be cached by a proxy or the browser")
	}
}

func TestStaticAssetsAreServed(t *testing.T) {
	h := newConsole(t, Config{}).Handler()
	for _, path := range []string{"/static/console.css", "/static/console.js", "/static/fonts/barlow-400.woff2"} {
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.Len() == 0 {
			t.Errorf("%s: status %d, %d bytes", path, rec.Code, rec.Body.Len())
		}
	}
}

func TestParseFilter(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	c := newConsole(t, Config{Now: func() time.Time { return now }})
	parse := func(query string) (view, error) {
		return c.parseFilter(httptest.NewRequest("GET", "/?"+query, nil))
	}

	v, err := parse("")
	if err != nil || v.Range != "7d" || !v.F.From.Equal(now.Add(-7*24*time.Hour)) || !v.F.To.Equal(now) {
		t.Errorf("default: range %q from %v to %v, err %v; want the last 7 days", v.Range, v.F.From, v.F.To, err)
	}
	if v.RangeLabel != "Last 7 days" || v.PrevLabel != "the 7 days before" {
		t.Errorf("default words: %q / %q", v.RangeLabel, v.PrevLabel)
	}

	v, _ = parse("range=today")
	if want := time.Date(2026, 12, 7, 0, 0, 0, 0, saoPaulo); !v.F.From.Equal(want) {
		t.Errorf("today starts at %v, want local midnight %v", v.F.From, want)
	}
	if v.PrevLabel != "yesterday by this time" {
		t.Errorf("today compares with %q", v.PrevLabel)
	}

	v, _ = parse("range=bogus")
	if v.Range != "7d" {
		t.Errorf("an unknown range became %q, want the default", v.Range)
	}

	v, err = parse("from=2026-12-01&to=2026-12-03&tenant=hubbly&attr=location&attr_value=loc-1")
	if err != nil {
		t.Fatal(err)
	}
	if !v.F.From.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, saoPaulo)) || !v.F.To.Equal(time.Date(2026, 12, 4, 0, 0, 0, 0, saoPaulo)) {
		t.Errorf("custom 1–3 Dec: %v to %v; want the whole of the 3rd included", v.F.From, v.F.To)
	}
	if v.Range != "custom" || v.FromDay != "2026-12-01" || v.ToDay != "2026-12-03" {
		t.Errorf("custom echoes %q %q %q", v.Range, v.FromDay, v.ToDay)
	}
	if v.F.Tenant != "hubbly" || v.F.AttrKey != "location" || v.F.AttrValue != "loc-1" || v.Active != 2 {
		t.Errorf("filters: %+v active %d", v.F, v.Active)
	}
	if v.RangeLabel != "1 Dec to 3 Dec 2026" || v.PrevLabel != "the 3 days before" {
		t.Errorf("custom words: %q / %q", v.RangeLabel, v.PrevLabel)
	}
	if !strings.Contains(string(v.Query), "tenant=hubbly") || strings.Contains(string(v.Query), "by=") {
		t.Errorf("carried query %q", v.Query)
	}

	for _, bad := range []string{"from=yesterday", "from=2026-12-05&to=2026-12-01", "from=2026-12-01&to=x", "attr=Bad-Key"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestParseDimension(t *testing.T) {
	for _, name := range []string{"tenant", "user", "entity_type", "attr:location"} {
		if _, err := ParseDimension(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"", "tenant; drop table", "attr:", "attr:Location", "attr:a-b"} {
		if _, err := ParseDimension(name); err == nil {
			t.Errorf("%q was accepted as a dimension", name)
		}
	}
}

func TestWhereBindsEveryValue(t *testing.T) {
	var b sqlb
	f := Filter{
		From: time.Unix(0, 0), To: time.Unix(1, 0),
		Tenant: "t'; --", Module: "m", Feature: "f", Provider: "p", Model: "x", Modality: "llm",
		EntityType: "e", User: "u", AttrKey: "location", AttrValue: `a"b`,
	}
	sql := b.where(f)
	if strings.Contains(sql, "t';") || strings.Contains(sql, `a"b`) {
		t.Fatalf("a value reached the SQL text: %s", sql)
	}
	if len(b.args) != 11 {
		t.Errorf("%d args bound, want 11: %s", len(b.args), sql)
	}
	if b.args[10] != `{"location":"a\"b"}` {
		t.Errorf("attr containment document %q", b.args[10])
	}
	b = sqlb{}
	b.where(Filter{AttrKey: "location"})
	if b.args[2] != "location" {
		t.Errorf("a key with no value must test for the key: %v", b.args)
	}
}

func TestBuildPace(t *testing.T) {
	h := hourly{}
	h[[2]int{0, 9}] = 2   // today 09:xx
	h[[2]int{0, 15}] = 1  // today 15:xx, the hour in progress
	h[[2]int{1, 10}] = 4  // yesterday 10:xx
	h[[2]int{1, 15}] = 2  // yesterday 15:xx
	h[[2]int{1, 20}] = 10 // yesterday evening, after "now"
	h[[2]int{3, 8}] = 7   // three days ago
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, time.UTC)

	p := buildPace(h, now)
	if p.TodaySoFar != 3 {
		t.Errorf("today so far %v, want 3", p.TodaySoFar)
	}
	if len(p.Today) != 17 || p.Today[16] != 3 || p.Today[10] != 2 || p.Today[9] != 0 {
		t.Errorf("today curve %v: want 0 until 09:00, 2 by 10:00 and 3 at now", p.Today)
	}
	// Half of yesterday's 15:00 hour counts, since it is 15:30.
	if p.YesterdaySoFar != 5 {
		t.Errorf("yesterday by 15:30 %v, want 4 + half of 2", p.YesterdaySoFar)
	}
	if p.Yesterday[24] != 16 {
		t.Errorf("yesterday whole day %v, want 16", p.Yesterday[24])
	}
	if want := (16.0 + 7) / typicalDays; math.Abs(p.TypicalDay-want) > 1e-9 {
		t.Errorf("typical day %v, want %v", p.TypicalDay, want)
	}
	if math.Abs(p.Delta()-(3.0/5-1)) > 1e-9 {
		t.Errorf("delta %v", p.Delta())
	}
	if !math.IsNaN(buildPace(hourly{}, now).Delta()) {
		t.Error("with nothing yesterday the change must be unknown, not a number")
	}
}

func TestHourlyCountsDaysOnTheCalendar(t *testing.T) {
	mid := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	h := hourly{}
	h.add(mid, time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC), 1)
	h.add(mid, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC), 2)
	h.add(mid, time.Date(2026, 11, 30, 5, 0, 0, 0, time.UTC), 3)
	if h[[2]int{0, 23}] != 1 || h[[2]int{1, 0}] != 2 || h[[2]int{7, 5}] != 3 {
		t.Errorf("buckets %v", h)
	}
}

func TestProjectMonth(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, saoPaulo)
	m := projectMonth(70, 10, now, saoPaulo)
	// 24.5 days left of December from midday on the 7th.
	if m.Name != "December" || m.SoFar != 70 || math.Abs(m.Projected-(70+245)) > 1e-9 {
		t.Errorf("%+v", m)
	}
}

func TestMoversRankByMoneyAndSkipRounding(t *testing.T) {
	got := movers(
		[]Row{{Key: "big", CostUSD: 120}, {Key: "tiny", CostUSD: 0.10}, {Key: "new", CostUSD: 3}, {Key: "same", CostUSD: 5.004}},
		[]Row{{Key: "big", CostUSD: 100}, {Key: "tiny", CostUSD: 0.01}, {Key: "gone", CostUSD: 8}, {Key: "same", CostUSD: 5}},
	)
	var keys []string
	for _, m := range got {
		keys = append(keys, m.Key)
	}
	if strings.Join(keys, ",") != "big,gone,new,tiny" {
		t.Fatalf("order %v: want ranked by the size of the change in money, under a cent dropped", keys)
	}
	if got[0].Change != 20 || math.Abs(got[0].ChangePercent-0.2) > 1e-9 {
		t.Errorf("big: %+v", got[0])
	}
	if got[1].Change != -8 || got[1].ChangePercent != -1 {
		t.Errorf("gone: %+v", got[1])
	}
	if !math.IsNaN(got[2].ChangePercent) {
		t.Errorf("new has no percentage, got %v", got[2].ChangePercent)
	}
	many := make([]Row, 10)
	for i := range many {
		many[i] = Row{Key: string(rune('a' + i)), CostUSD: float64(i + 1)}
	}
	if n := len(movers(many, nil)); n != maxMovers {
		t.Errorf("%d movers, want at most %d", n, maxMovers)
	}
}

func TestComparableWindow(t *testing.T) {
	from := time.Date(2026, 12, 7, 0, 0, 0, 0, saoPaulo)
	to := from.Add(15 * time.Hour)
	_, f := moverWindows(view{Range: "today", F: Filter{Loc: saoPaulo, From: from, To: to}}, to)
	if !f.From.Equal(from.AddDate(0, 0, -1)) || !f.To.Equal(to.AddDate(0, 0, -1)) {
		t.Errorf("today compares with %v–%v, want the same hours yesterday", f.From, f.To)
	}
	_, f = moverWindows(view{Range: "7d", F: Filter{Loc: saoPaulo, From: from, To: to}}, to)
	if !f.From.Equal(from.Add(-15*time.Hour)) || !f.To.Equal(from) {
		t.Errorf("a window compares with %v–%v, want the one just before", f.From, f.To)
	}
}

func TestCacheSavings(t *testing.T) {
	dir := t.TempDir()
	toml := `
[models."cached"]
input_per_mtok = 1.0
cached_input_per_mtok = 0.1
output_per_mtok = 4.0

[models."nocache"]
input_per_mtok = 2.0
output_per_mtok = 4.0
`
	path := filepath.Join(dir, "p.toml")
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	prices, err := pricing.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	read := func(n int64) pricing.Tokens { return pricing.Tokens{Input: n, Cached: n} }
	s := cacheSavings(prices, time.Now(), map[string]pricing.Tokens{"cached": read(2_000_000), "nocache": read(1_000_000), "unknown": read(5_000_000)})
	if math.Abs(s.Saved-1.8) > 1e-9 {
		t.Errorf("saved %v, want 2M tokens × $0.90/M; a model with no cached rate saves nothing", s.Saved)
	}
	if s.CachedTokens != 3_000_000 {
		t.Errorf("counted %d tokens; an unpriced model cannot be counted", s.CachedTokens)
	}
	if cacheSavings(nil, time.Now(), map[string]pricing.Tokens{"cached": read(1)}).Saved != 0 {
		t.Error("no price table, no savings")
	}
}

// Writing a cache costs more than plain input; a window that wrote more than
// it read lost money to caching, and the page must not call that a saving.
func TestCacheSavingsCountsWhatTheWritesCost(t *testing.T) {
	haiku := &pricing.Config{Models: map[string]pricing.ModelPrice{"claude-haiku-5-5": {
		InputPerMtok: 0.10, CachedInputPerMtok: 0.01, CacheWritePerMtok: 0.125, CacheWrite1hPerMtok: 0.20, OutputPerMtok: 0.50,
	}}}
	s := cacheSavings(haiku, time.Now(), map[string]pricing.Tokens{"claude-haiku-5-5": {
		Input: 1_000_000, Cached: 100_000, CacheWrite: 900_000, CacheWrite1h: 900_000, Output: 5_000,
	}})
	// Nothing cached: 1M × $0.10 = $0.100. Actual: 100k × $0.01 + 900k × $0.20 = $0.181.
	if math.Abs(s.Saved-(-0.081)) > 1e-9 {
		t.Errorf("saved %v, want -0.081", s.Saved)
	}
	if s.Lost() <= 0 {
		t.Errorf("lost %v, want a positive loss", s.Lost())
	}
}

func TestColorSlotsFollowTheKeyNotItsRank(t *testing.T) {
	a := colorSlots([]string{"zeta", "alpha", OtherKey})
	b := colorSlots([]string{"alpha", "zeta"})
	if a["alpha"] != b["alpha"] || a["zeta"] != b["zeta"] {
		t.Errorf("reordering repainted the series: %v vs %v", a, b)
	}
	if a[OtherKey] != "so" {
		t.Errorf("other is %q, want the neutral slot", a[OtherKey])
	}
	seven := colorSlots([]string{"a", "b", "c", "d", "e", "f", "g"})
	seen := map[string]bool{}
	for _, slot := range seven {
		if slot == "s4" {
			t.Error("slot 4 is the yellow that reads as the live amber")
		}
		if seen[slot] {
			t.Errorf("two series share %s", slot)
		}
		seen[slot] = true
	}
}

func TestStackedBarsFoldsAndLabels(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := Series{
		Buckets: []time.Time{day, day.AddDate(0, 0, 1)},
		Keys:    []string{"hubbly", OtherKey},
		Cost:    map[string][]float64{"hubbly": {1.5, 0}, OtherKey: {0.25, 3}},
		Unit:    "day",
	}
	svg, legend := StackedBars(s)
	out := string(svg)
	if strings.Count(out, "<svg") != 2 || !strings.Contains(out, `class="chart wide"`) || !strings.Contains(out, `class="chart narrow"`) {
		t.Fatal("want a wide and a narrow drawing")
	}
	if len(legend) != 2 || legend[0].Total != 1.5 || legend[1].Total != 3.25 || legend[1].Slot != "so" {
		t.Errorf("legend %+v", legend)
	}
	if !strings.Contains(out, "$1.75") || !strings.Contains(out, "Tue 01 Dec 2026") {
		t.Error("the tooltip must carry the bucket's total and its date")
	}
	empty, _ := StackedBars(Series{Unit: "day"})
	if !strings.Contains(string(empty), "No spend in this window") {
		t.Error("an empty chart must say so")
	}
}

func TestPaceChart(t *testing.T) {
	h := hourly{}
	h[[2]int{0, 9}] = 2
	h[[2]int{1, 12}] = 4
	svg := string(PaceChart(buildPace(h, time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))))
	for _, want := range []string{`class="today"`, `class="yesterday"`, `class="typical"`, "today-dot", ">yesterday<", ">typical<", "by 24:00"} {
		if !strings.Contains(svg, want) {
			t.Errorf("pace chart lacks %s", want)
		}
	}
	if !strings.Contains(string(PaceChart(buildPace(hourly{}, time.Now()))), "Nothing spent") {
		t.Error("an empty pace chart must say so")
	}
}

func TestNiceTicks(t *testing.T) {
	for _, c := range []struct {
		max  float64
		want []float64
	}{
		{7.3, []float64{0, 2, 4, 6, 8}},
		{0.9, []float64{0, 0.25, 0.5, 0.75, 1}},
		{100, []float64{0, 25, 50, 75, 100}},
		// A peak that divides into exact powers of ten steps by that power.
		{4, []float64{0, 1, 2, 3, 4}},
	} {
		got := niceTicks(c.max, 4)
		if len(got) != len(c.want) {
			t.Errorf("%v: %v", c.max, got)
			continue
		}
		for i := range got {
			if math.Abs(got[i]-c.want[i]) > 1e-9 {
				t.Errorf("%v: %v, want %v", c.max, got, c.want)
				break
			}
		}
	}
}

func TestFormatting(t *testing.T) {
	cases := map[string]string{
		money(0):            "$0",
		money(0.00004):      "<$0.0001",
		money(0.0042):       "$0.0042",
		money(12.345):       "$12.35",
		money(1234567):      "$1,234,567",
		count(-1234):        "-1,234",
		compact(12_345):     "12.3k",
		compact(2.5e6):      "2.5M",
		compact(3e9):        "3.0B",
		compact(999):        "999",
		duration(42):        "42s",
		duration(125):       "2m05s",
		duration(3725):      "1h02m",
		signedPercent(.234): "+23%",
		signedPercent(-.5):  "−50%",
		signedPercent(.001): "no change",
		signedMoney(-2):     "−$2.00",
		signedMoney(2):      "+$2.00",
		keyLabel(""):        "(none)",
		csvSafe("=SUM(A1)"): "'=SUM(A1)",
		csvSafe("@x"):       "'@x",
		csvSafe("plain"):    "plain",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if signedPercent(math.NaN()) != "new" || trend(math.NaN()) != "up" || trend(-0.2) != "down" || trend(0) != "flat" {
		t.Error("trend words")
	}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{2 * time.Second: "just now", 40 * time.Second: "40 s ago", 5 * time.Minute: "5 min ago", 3 * time.Hour: "3 h ago", 50 * time.Hour: "5 Dec"} {
		if got := ago(now.Add(-d), now); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
	for c, want := range map[Call]string{
		{Unit: "seconds", AudioSeconds: 6.24}:  "6.2 s audio",
		{Unit: "characters", Characters: 1200}: "1,200 chars",
		{Unit: "tokens", Tokens: 15_000}:       "15.0k tokens",
	} {
		if got := callVolume(c); got != want {
			t.Errorf("volume %q, want %q", got, want)
		}
	}
}

func TestPriceRows(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	p := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"b-model": {InputPerMtok: 1, OutputPerMtok: 2, Changes: []pricing.PriceChange{
			{From: now.AddDate(0, -1, 0), ModelPrice: pricing.ModelPrice{InputPerMtok: 0.5}},
			{From: now.AddDate(0, 1, 0), ModelPrice: pricing.ModelPrice{InputPerMtok: 3}},
		}},
		"a-voice": {PerAudioMinute: 0.006},
		"c-free":  {},
	}}
	rows := priceRows(p, now)
	if len(rows) != 3 || rows[0].Model != "a-voice" || rows[2].Model != "c-free" {
		t.Fatalf("rows not sorted by model: %+v", rows)
	}
	if rows[0].Rate != "$0.006 /min" || rows[2].Rate != "free" {
		t.Errorf("rates %q %q", rows[0].Rate, rows[2].Rate)
	}
	b := rows[1]
	if b.Rate != "$0.5 in/Mtok" || b.Since != "2026-11-07" || len(b.Scheduled) != 1 || b.Scheduled[0] != "2027-01-07: $3 in/Mtok" {
		t.Errorf("a model with a past and a future change: %+v", b)
	}
	if priceRows(nil, now) != nil {
		t.Error("no table, no rows")
	}
}

func TestSavedDefaultView(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	c := newConsole(t, Config{Now: func() time.Time { return now }})
	saved := url.QueryEscape("range=30d&tenant=hubbly&by=attr:location&evil=1")
	parse := func(query string) view {
		req := httptest.NewRequest("GET", "/?"+query, nil)
		req.AddCookie(&http.Cookie{Name: DefaultsCookie, Value: saved})
		v, err := c.parseFilter(req)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	v := parse("")
	if !v.Defaulted || v.Range != "30d" || v.F.Tenant != "hubbly" || v.By != "attr:location" {
		t.Errorf("a bare URL must open the saved view: %+v", v)
	}
	if q := string(v.Query); !strings.Contains(q, "tenant=hubbly") || !strings.Contains(q, "by=attr%3Alocation") || strings.Contains(q, "evil") {
		t.Errorf("links must carry the saved view, and only known keys: %q", q)
	}

	v = parse("format=csv")
	if !v.Defaulted || v.F.Tenant != "hubbly" {
		t.Error("an export of the default view must export that view")
	}

	for _, explicit := range []string{"range=7d", "tenant=monorepo", "by=module"} {
		if v := parse(explicit); v.Defaulted || v.F.Tenant == "hubbly" {
			t.Errorf("%s: a URL that names a view must win over the saved one", explicit)
		}
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: DefaultsCookie, Value: "%zz"})
	if v, err := c.parseFilter(req); err != nil || v.Defaulted {
		t.Errorf("a garbled cookie must be ignored, not break the page: %v %v", v.Defaulted, err)
	}
}

func TestBuildPaceReadsTheSecondsAndAWholeWeek(t *testing.T) {
	h := hourly{}
	h[[2]int{1, 15}] = 3.6 // yesterday 15:xx
	h[[2]int{7, 5}] = 7    // a week ago: the oldest typical day
	h[[2]int{8, 5}] = 100  // eight days ago: outside the typical week
	// 15:30:36 is 51% into the hour, not 49%.
	p := buildPace(h, time.Date(2026, 12, 7, 15, 30, 36, 0, time.UTC))
	if want := 3.6 * 0.51; math.Abs(p.YesterdaySoFar-want) > 1e-9 {
		t.Errorf("yesterday by 15:30:36 %v, want %v", p.YesterdaySoFar, want)
	}
	if want := (3.6 + 7) / typicalDays; math.Abs(p.TypicalDay-want) > 1e-9 {
		t.Errorf("typical day %v, want %v: the seventh day back counts, the eighth does not", p.TypicalDay, want)
	}
}

func TestProjectMonthRunsToTheFirstInstantOfNextMonth(t *testing.T) {
	// One nanosecond before January, at one unit of spend per nanosecond of
	// day: exactly one more unit is left.
	now := time.Date(2026, 12, 31, 23, 59, 59, 999_999_999, saoPaulo)
	perDay := float64(24 * time.Hour)
	if m := projectMonth(0, perDay, now, saoPaulo); math.Abs(m.Projected-1) > 1e-3 {
		t.Errorf("projected %v, want 1", m.Projected)
	}
}

func TestMoversOrderIsByMoneyNotByName(t *testing.T) {
	got := movers(
		[]Row{{Key: "zeta", CostUSD: 60}, {Key: "alpha", CostUSD: 1}, {Key: "cent", CostUSD: 0.01}},
		[]Row{{Key: "zeta", CostUSD: 10}, {Key: "alpha", CostUSD: 4}},
	)
	var keys []string
	for _, m := range got {
		keys = append(keys, m.Key)
	}
	if strings.Join(keys, ",") != "zeta,alpha,cent" {
		t.Errorf("order %v: want zeta (+50), alpha (−3), then cent, whose change of exactly a cent is movement", keys)
	}
}

func TestCacheRate(t *testing.T) {
	for _, c := range []struct {
		t    Totals
		want float64
	}{
		{Totals{}, -1},
		{Totals{LLMInput: 1, LLMCach: 1}, 1},
		{Totals{LLMInput: 4, LLMCach: 1}, 0.25},
	} {
		if got := c.t.CacheRate(); got != c.want {
			t.Errorf("%+v: rate %v, want %v", c.t, got, c.want)
		}
	}
}

func TestTruncateAndStepMatchDateTrunc(t *testing.T) {
	at := time.Date(2026, 12, 10, 17, 42, 13, 5, time.UTC) // a Thursday
	for unit, want := range map[string]time.Time{
		"hour": time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC),
		"day":  time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		"week": time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
	} {
		if got := truncate(at, unit); !got.Equal(want) {
			t.Errorf("truncate %s: %v, want %v", unit, got, want)
		}
	}
	day := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	for unit, want := range map[string]time.Time{
		"hour": day.Add(time.Hour),
		"day":  time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		"week": time.Date(2027, 1, 7, 0, 0, 0, 0, time.UTC),
	} {
		if got := step(day, unit); !got.Equal(want) {
			t.Errorf("step %s: %v, want %v", unit, got, want)
		}
	}
}

func TestTemplateHelpers(t *testing.T) {
	pct := funcs["pct"].(func(float64) string)
	if pct(0) != "0.0%" || pct(0.256) != "25.6%" || pct(-1) != "—" {
		t.Errorf("pct: %q %q %q", pct(0), pct(0.256), pct(-1))
	}
	bar := funcs["bar"].(func(float64) string)
	// A sliver stays visible: a share that rounds to nothing still gets 0.5%.
	if bar(0.42) != "42.0" || bar(0) != "0.5" || bar(0.001) != "0.5" {
		t.Errorf("bar: %q %q %q", bar(0.42), bar(0), bar(0.001))
	}
	sorted := funcs["sortedKeys"].(func(map[string]bool) []string)
	if got := sorted(map[string]bool{"openai": false, "gemini": true}); strings.Join(got, ",") != "gemini,openai" {
		t.Errorf("sortedKeys %q", got)
	}
	q := funcs["q"].(func(template.URL, ...string) template.URL)
	for _, c := range []struct {
		kv   []string
		want template.URL
	}{
		{[]string{"by", "module", "tenant", "x"}, "by=module&range=7d&tenant=x"},
		{[]string{"tenant", ""}, "range=7d"},
		// A dangling key with no value is ignored, not a crash mid-page.
		{[]string{"by"}, "range=7d&tenant=a"},
	} {
		if got := q("range=7d&tenant=a", c.kv...); got != c.want {
			t.Errorf("q %v = %q, want %q", c.kv, got, c.want)
		}
	}
	dict := funcs["dict"].(func(...any) map[string]any)
	if d := dict("a", 1, "b", "two"); len(d) != 2 || d["a"] != 1 || d["b"] != "two" {
		t.Errorf("dict %v", d)
	}
	if d := dict("a", 1, "dangling"); len(d) != 1 || d["a"] != 1 {
		t.Errorf("dict with a dangling key %v", d)
	}
}

func TestARenderedPageLogsNoError(t *testing.T) {
	var logged strings.Builder
	h := newConsole(t, Config{Log: slog.New(slog.NewTextHandler(&logged, nil))}).Handler()
	req := httptest.NewRequest("GET", "/status", nil)
	req.SetBasicAuth("admin", "pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || logged.Len() != 0 {
		t.Errorf("status %d, log %q: a page that rendered must not report a render error", rec.Code, logged.String())
	}
}

func TestSavedDefaultViewNeedsSomethingSaved(t *testing.T) {
	c := newConsole(t, Config{})
	parse := func(cookie string) view {
		req := httptest.NewRequest("GET", "/", nil)
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: DefaultsCookie, Value: url.QueryEscape(cookie)})
		}
		v, err := c.parseFilter(req)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := parse(""); v.Defaulted {
		t.Error("no cookie, no saved view")
	}
	if v := parse("evil=1"); v.Defaulted {
		t.Error("a cookie with no known key saves nothing")
	}
	if v := parse("tenant=hubbly"); !v.Defaulted || v.F.Tenant != "hubbly" {
		t.Errorf("one saved filter is a saved view: %+v", v)
	}
}

// The percentage and the arrow beside it must tell the same story: a change
// the arrow calls flat cannot read "+0%".
func TestSignedPercentAgreesWithTrend(t *testing.T) {
	for _, v := range []float64{0.005, -0.005, 0.0049, 0.0051, -0.0051, 0.004999} {
		if (trend(v) == "flat") != (signedPercent(v) == "no change") {
			t.Errorf("%v: trend %q but percent %q", v, trend(v), signedPercent(v))
		}
	}
}

func TestTodayComparesWithYesterdayOnTheConsoleClock(t *testing.T) {
	ny := mustZone("America/New_York")
	// 1 Nov 2026 is 25 hours long in New York; the clock reads UTC, as a server's does.
	now := time.Date(2026, 11, 1, 15, 30, 0, 0, ny).UTC()
	_, prev := moverWindows(view{Range: "today", F: Filter{Loc: ny, From: localMidnight(now, ny), To: now}}, now)
	if want := time.Date(2026, 10, 31, 15, 30, 0, 0, ny); !prev.To.Equal(want) {
		t.Errorf("yesterday by this time ends %v, want %v", prev.To.In(ny), want)
	}
}

func TestARangeEndingAfterNowComparesWhatHasRun(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, saoPaulo)
	from := time.Date(2026, 12, 6, 0, 0, 0, 0, saoPaulo)
	to := time.Date(2026, 12, 9, 0, 0, 0, 0, saoPaulo)
	v := view{Range: "custom", F: Filter{Loc: saoPaulo, From: from, To: to}}
	cur, prev := moverWindows(v, now)
	if !cur.To.Equal(now) || !prev.To.Equal(from) || !prev.From.Equal(from.Add(-39*time.Hour-30*time.Minute)) {
		t.Errorf("compares %v–%v with %v–%v", cur.From, cur.To, prev.From, prev.To)
	}
	if _, words := rangeWords(v, now); words != "the 1 day 15 h 30 min before 6 Dec, as long as the range has run" {
		t.Errorf("compared window in words: %q", words)
	}
	// Wholly in the future: nothing has run, so nothing compares.
	v.F.From = to.AddDate(0, 0, -1)
	cur, prev = moverWindows(v, now)
	if cur.To.After(cur.From) || prev.To.After(prev.From) {
		t.Errorf("a future range compared %v–%v with %v–%v", cur.From, cur.To, prev.From, prev.To)
	}
}

func TestBasicAuthNeedsTheAdminUser(t *testing.T) {
	h := newConsole(t, Config{Password: "right"}).Handler()
	for user, want := range map[string]int{"admin": 200, "root": 401, "": 401, "admin ": 401} {
		req := httptest.NewRequest("GET", "/status", nil)
		req.SetBasicAuth(user, "right")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("user %q: status %d, want %d", user, rec.Code, want)
		}
	}
}

func TestDescribeRateShowsCacheWrites(t *testing.T) {
	got := describeRate(pricing.ModelPrice{InputPerMtok: 0.1, CachedInputPerMtok: 0.01, CacheWritePerMtok: 0.125, CacheWrite1hPerMtok: 0.2, OutputPerMtok: 0.5})
	if want := "$0.1 in/Mtok · $0.01 cached/Mtok · $0.125 cache write/Mtok · $0.2 1h cache write/Mtok · $0.5 out/Mtok"; got != want {
		t.Errorf("rate %q, want %q", got, want)
	}
}

func TestSpanWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		24 * time.Hour:                  "1 day",
		49*time.Hour + time.Minute:      "2 days 1 h 1 min",
		30 * time.Minute:                "30 min",
		time.Hour + 29*time.Second:      "1 h",
		2*24*time.Hour + 30*time.Second: "2 days 1 min",
	} {
		if got := spanWords(d); got != want {
			t.Errorf("spanWords(%v) = %q, want %q", d, got, want)
		}
	}
}

// The breakdown and the total are two queries. A call landing between them
// must not show as a phantom "other" row when no key was cut.
func TestFoldRestFoldsOnlyWhenTheLimitCut(t *testing.T) {
	rows := []Row{{Key: "a", Calls: 1, CostUSD: 1}}
	total := Row{Calls: 2, CostUSD: 2}
	if got := foldRest(rows, total, 2); len(got) != 1 {
		t.Errorf("under the limit: %d rows, want only the one listed", len(got))
	}
	if got := foldRest(rows, total, 1); len(got) != 2 || got[1].Key != OtherKey || got[1].Calls != 1 {
		t.Errorf("at the limit: %+v, want the listed row and one other with 1 call", got)
	}
	if got := foldRest(rows, rows[0], 1); len(got) != 1 {
		t.Errorf("at the limit with nothing cut: %d rows, want no other row", len(got))
	}
}
