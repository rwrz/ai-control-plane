package pricing

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const claude = `
[models."claude-haiku-5-5"]
input_per_mtok          = 0.10
cached_input_per_mtok   = 0.01
cache_write_per_mtok    = 0.125
cache_write_1h_per_mtok = 0.20
output_per_mtok         = 0.50

[models."writes-unpriced"]
input_per_mtok  = 1.00
output_per_mtok = 2.00

[models."no-1h-rate"]
input_per_mtok       = 1.00
cache_write_per_mtok = 1.25

[models."repriced"]
input_per_mtok       = 1.00
cache_write_per_mtok = 1.25

[[models."repriced".changes]]
from                 = 2027-01-01T00:00:00Z
input_per_mtok       = 1.00
cache_write_per_mtok = 2.50
`

// Anthropic bills a cache write above the input rate (1.25x for five minutes,
// 2x for an hour) and a cache read far below it. Each part of the prompt must
// land on its own rate; folding writes into input would under-bill every call
// that primes a cache.
func TestCostPricesEachPartOfThePromptAtItsOwnRate(t *testing.T) {
	cfg := load(t, claude)
	// 100 plain, 2000 read, 300 written for 5 min, 200 written for an hour.
	got, ok := cfg.CostTokens("claude-haiku-5-5", time.Time{},
		Tokens{Input: 2600, Cached: 2000, CacheWrite: 500, CacheWrite1h: 200, Output: 40})
	want := (100*0.10 + 2000*0.01 + 300*0.125 + 200*0.20 + 40*0.50) / 1e6
	if !ok || !near(got, want) {
		t.Errorf("cost = %v (known %v), want %v", got, ok, want)
	}
	// Unpriced rows are written as cost 0 with cost_known=false; a non-zero
	// figure here would land in the ledger as spend nobody priced.
	if c, ok := cfg.CostTokens("claude-unknown", time.Time{}, Tokens{Input: 1}); ok || c != 0 {
		t.Errorf("an unlisted model = (%v, %v), want (0, false)", c, ok)
	}
}

// A table written before cache writes had a column must keep pricing exactly as
// it did, and a write on a model with no write rate is still at least input:
// charging it nothing would book real spend as free.
func TestCacheWriteRatesFallBack(t *testing.T) {
	cfg := load(t, claude)
	got, _ := cfg.CostTokens("writes-unpriced", time.Time{}, Tokens{Input: 1_000_000, CacheWrite: 400_000, CacheWrite1h: 100_000})
	if !near(got, 1.00) {
		t.Errorf("writes with no write rate = %v, want 1.00 (the input rate)", got)
	}
	got, _ = cfg.CostTokens("no-1h-rate", time.Time{}, Tokens{Input: 1_000_000, CacheWrite: 1_000_000, CacheWrite1h: 1_000_000})
	if !near(got, 1.25) {
		t.Errorf("1h writes with no 1h rate = %v, want 1.25 (the write rate)", got)
	}
	plain, _ := cfg.Cost("writes-unpriced", time.Time{}, 1_000_000, 0, 1_000_000)
	same, _ := cfg.CostTokens("writes-unpriced", time.Time{}, Tokens{Input: 1_000_000, Output: 1_000_000})
	if !near(plain, 3.00) || !near(same, plain) {
		t.Errorf("Cost = %v, CostTokens = %v, want both 3.00", plain, same)
	}
}

// A dated change replaces the write rate too, like every other column.
func TestCacheWriteRateFollowsChanges(t *testing.T) {
	cfg := load(t, claude)
	jan1 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	before, _ := cfg.CostTokens("repriced", jan1.Add(-time.Second), Tokens{Input: 1_000_000, CacheWrite: 1_000_000})
	after, _ := cfg.CostTokens("repriced", jan1, Tokens{Input: 1_000_000, CacheWrite: 1_000_000})
	if !near(before, 1.25) || !near(after, 2.50) {
		t.Errorf("before = %v, after = %v; want 1.25 and 2.50", before, after)
	}
}

// Counts that contradict each other (more written than sent) must not produce
// a negative charge for the plain part of the prompt.
func TestInconsistentCountsNeverGoNegative(t *testing.T) {
	cfg := load(t, claude)
	got, _ := cfg.CostTokens("claude-haiku-5-5", time.Time{}, Tokens{Input: 100, Cached: 80, CacheWrite: 80, CacheWrite1h: 500})
	want := (80*0.01 + 80*0.20) / 1e6
	if !near(got, want) {
		t.Errorf("cost = %v, want %v", got, want)
	}
}

func TestLoadRejectsNegativeCacheWriteRates(t *testing.T) {
	for _, body := range []string{
		"[models.\"m\"]\ninput_per_mtok = 1\ncache_write_per_mtok = -1\n",
		"[models.\"m\"]\ninput_per_mtok = 1\ncache_write_1h_per_mtok = -1\n",
		"[models.\"m\"]\ninput_per_mtok = 1\n[[models.\"m\".changes]]\nfrom = 2027-01-01T00:00:00Z\ncache_write_per_mtok = -1\n",
	} {
		path := filepath.Join(t.TempDir(), "pricing.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("loaded %q; a negative rate turns spend into a credit", body)
		}
	}
}

func TestShippedTablePricesClaudeHaiku(t *testing.T) {
	cfg, err := Load("../../pricing.toml")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := cfg.CostTokens("claude-haiku-5-5", time.Time{},
		Tokens{Input: 4_000_000, Cached: 1_000_000, CacheWrite: 2_000_000, CacheWrite1h: 1_000_000, Output: 1_000_000})
	if want := 0.10 + 0.01 + 0.125 + 0.20 + 0.50; !ok || !near(got, want) {
		t.Errorf("claude-haiku-5-5 = %v (known %v), want %v", got, ok, want)
	}
}
