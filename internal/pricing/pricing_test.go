package pricing

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func load(t *testing.T, body string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pricing.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

const dated = `
[models."gemini-3.8-flash"]
input_per_mtok        = 0.75
cached_input_per_mtok = 0.075
output_per_mtok       = 3.75

[[models."gemini-3.8-flash".changes]]
from                  = 2027-01-01T00:00:00Z
input_per_mtok        = 1.50
cached_input_per_mtok = 0.15
output_per_mtok       = 7.50
`

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The Gemini 3.8 Flash introductory rate ends at midnight UTC on 2027-01-01.
// Cost is fixed when the row is written, so a single-rate table would freeze the
// wrong price into every row of 2027.
func TestCostUsesRateInEffectAtOccurredAt(t *testing.T) {
	cfg := load(t, dated)
	before := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	after := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	c1, ok1 := cfg.Cost("gemini-3.8-flash", before, 1_000_000, 0, 1_000_000)
	c2, ok2 := cfg.Cost("gemini-3.8-flash", after, 1_000_000, 0, 1_000_000)
	if !ok1 || !ok2 {
		t.Fatal("model not priced")
	}
	if !near(c1, 4.50) || !near(c2, 9.00) {
		t.Errorf("Dec 31 = %v, Jan 1 = %v; want 4.50 and 9.00", c1, c2)
	}

	// The same instant written in another zone is the same instant.
	brt := time.FixedZone("BRT", -3*3600)
	c3, _ := cfg.Cost("gemini-3.8-flash", time.Date(2026, 12, 31, 21, 0, 0, 0, brt), 1_000_000, 0, 0)
	if !near(c3, 1.50) {
		t.Errorf("21:00 BRT on Dec 31 is 2027 in UTC; got %v, want 1.50", c3)
	}
}

func TestLongestPrefixOnlyAcrossNumericSuffix(t *testing.T) {
	cfg := load(t, dated+`
[models."gemini-3.8"]
input_per_mtok = 100

[models."google/gemini-decision-1"]
input_per_mtok = 2
`)
	jan := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for model, want := range map[string]float64{
		"gemini-3.8-flash-001":                0.75, // longest wins over "gemini-3.8"
		"gemini-3.8-flash-001-2":              0.75,
		"google/gemini-decision-1-20261111":   2,
		"gemini-3.8-flash":                    0.75,
	} {
		got, ok := cfg.Cost(model, jan, 1_000_000, 0, 0)
		if !ok || !near(got, want) {
			t.Errorf("%s: got %v, %v; want %v", model, got, ok, want)
		}
	}
	// A named variant is a different model, not a version of the shorter id.
	for _, model := range []string{"gemini-3.8-flash-lite", "gemini-3.8-flash001", "gemini-3.8-flash-"} {
		if _, ok := cfg.Cost(model, jan, 1, 0, 0); ok {
			t.Errorf("%s priced; want unknown", model)
		}
	}
	// The prefix match keeps the dated changes of the entry it matched.
	if got, _ := cfg.Cost("gemini-3.8-flash-001", time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), 1_000_000, 0, 0); !near(got, 1.50) {
		t.Errorf("suffixed id after the change = %v, want 1.50", got)
	}
}

func TestLoadRejectsBadChanges(t *testing.T) {
	for name, body := range map[string]string{
		"no date": `
[models."m"]
input_per_mtok = 1
[[models."m".changes]]
input_per_mtok = 2
`,
		"same date twice": `
[models."m"]
input_per_mtok = 1
[[models."m".changes]]
from = 2027-01-01T00:00:00Z
input_per_mtok = 2
[[models."m".changes]]
from = 2027-01-01T00:00:00Z
input_per_mtok = 3
`,
		"two audio units in a change": `
[models."m"]
per_audio_hour = 1
[[models."m".changes]]
from = 2027-01-01T00:00:00Z
per_audio_hour = 2
per_audio_minute = 1
`,
	} {
		path := filepath.Join(t.TempDir(), "p.toml")
		_ = os.WriteFile(path, []byte(body), 0o600)
		if _, err := Load(path); err == nil {
			t.Errorf("%s: loaded; want an error", name)
		}
	}
}

// Changes written out of order still apply by date.
func TestChangesAreSortedOnLoad(t *testing.T) {
	cfg := load(t, `
[models."m"]
input_per_mtok = 1
[[models."m".changes]]
from = 2028-01-01T00:00:00Z
input_per_mtok = 3
[[models."m".changes]]
from = 2027-01-01T00:00:00Z
input_per_mtok = 2
`)
	for at, want := range map[string]float64{"2026-06-01": 1, "2027-06-01": 2, "2028-06-01": 3} {
		ts, _ := time.Parse(time.DateOnly, at)
		if got, _ := cfg.Cost("m", ts, 1_000_000, 0, 0); !near(got, want) {
			t.Errorf("%s: %v, want %v", at, got, want)
		}
	}
}

// The shipped table must load: the image carries it, and a parse error there is
// a relay that will not start.
func TestShippedTableLoads(t *testing.T) {
	cfg, err := Load("../../pricing.toml")
	if err != nil {
		t.Fatal(err)
	}
	jan1 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, m := range []string{"gemini-3.8-flash", "gemini-3.7-flash", "gemini-3.6-flash"} {
		before, _ := cfg.Cost(m, jan1.Add(-time.Second), 0, 0, 1_000_000)
		after, _ := cfg.Cost(m, jan1, 0, 0, 1_000_000)
		if !near(after, 2*before) {
			t.Errorf("%s: output %v -> %v; the introductory rate should double on 2027-01-01", m, before, after)
		}
	}
}
