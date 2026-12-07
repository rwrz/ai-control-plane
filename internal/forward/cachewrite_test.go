package forward

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rwrz/ai-control-plane/internal/pricing"
	"github.com/rwrz/ai-control-plane/internal/relay"
	"github.com/rwrz/ai-control-plane/internal/usage"
)

// The centre re-prices what a sidecar sends. If the cache-write counts did not
// survive the hop, the centre would price the written part of the prompt as
// plain input, and the hour-long part as five-minute writes.
func TestCacheWritesSurviveTheHop(t *testing.T) {
	keyring, err := relay.ParseKeyring("sidecar-key:hubbly")
	if err != nil {
		t.Fatal(err)
	}
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"claude-haiku-5-5": {InputPerMtok: 0.10, CachedInputPerMtok: 0.01,
			CacheWritePerMtok: 0.125, CacheWrite1hPerMtok: 0.20, OutputPerMtok: 0.50},
	}}
	ledger := &recordingSink{}
	mux := http.NewServeMux()
	usage.NewIngest(ledger, prices, keyring, quietLogger()).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	s, err := New(Config{Endpoint: srv.URL, Key: "sidecar-key", FlushEvery: time.Hour}, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	ev := sampleEvent()
	ev.Provider, ev.Model = "anthropic", "claude-haiku-5-5"
	ev.InputTokens, ev.CachedInputTokens, ev.CacheWriteTokens, ev.CacheWrite1hTokens, ev.OutputTokens = 2600, 2000, 500, 200, 40
	s.Record(context.Background(), ev)
	s.Close()

	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if len(ledger.events) != 1 {
		t.Fatalf("centre recorded %d events, want 1", len(ledger.events))
	}
	got := ledger.events[0]
	if got.CacheWriteTokens != 500 || got.CacheWrite1hTokens != 200 || got.CachedInputTokens != 2000 || got.InputTokens != 2600 {
		t.Errorf("quantities lost in transit: %+v", got)
	}
	want := (100*0.10 + 2000*0.01 + 300*0.125 + 200*0.20 + 40*0.50) / 1e6
	if math.Abs(got.CostUSD-want) > 1e-12 {
		t.Errorf("centre priced %v, want %v", got.CostUSD, want)
	}
}
