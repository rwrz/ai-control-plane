package usage

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/rwrz/ai-control-plane/internal/pricing"
	"github.com/rwrz/ai-control-plane/internal/relay"
)

func claudeIngest(t *testing.T) (*Ingest, *capturingSink) {
	t.Helper()
	keyring, err := relay.ParseKeyring("k:hubbly")
	if err != nil {
		t.Fatal(err)
	}
	sink := &capturingSink{}
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"claude-haiku-5-5": {InputPerMtok: 0.10, CachedInputPerMtok: 0.01,
			CacheWritePerMtok: 0.125, CacheWrite1hPerMtok: 0.20, OutputPerMtok: 0.50},
	}}
	return NewIngest(sink, prices, keyring, slog.New(slog.NewTextHandler(io.Discard, nil))), sink
}

// A consumer reporting a Claude call it made itself prices its cache writes
// the same way the relay does.
func TestIngestPricesCacheWrites(t *testing.T) {
	in, sink := claudeIngest(t)
	resp := post(t, in, "k", `{"events":[{"provider":"anthropic","model":"claude-haiku-5-5","modality":"llm",
		"input_tokens":2600,"cached_input_tokens":2000,"cache_write_input_tokens":500,
		"cache_write_1h_input_tokens":200,"output_tokens":40}]}`)
	var out IngestResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	events := sink.all()
	if out.Accepted != 1 || len(events) != 1 {
		t.Fatalf("response %+v, %d events", out, len(events))
	}
	ev := events[0]
	want := (100*0.10 + 2000*0.01 + 300*0.125 + 200*0.20 + 40*0.50) / 1e6
	if ev.CacheWriteTokens != 500 || ev.CacheWrite1hTokens != 200 || diff(ev.CostUSD, want) > 1e-12 {
		t.Errorf("event = %+v, want cost %v", ev, want)
	}
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// Writes are part of the prompt. A row claiming more written than sent, or
// more written for an hour than written at all, is a broken counter at the
// caller, and pricing it would bill a quantity nobody sent.
func TestIngestRejectsImpossibleCacheWrites(t *testing.T) {
	for _, row := range []string{
		`"input_tokens":100,"cache_write_input_tokens":-1`,
		`"input_tokens":100,"cache_write_input_tokens":10,"cache_write_1h_input_tokens":-1`,
		`"input_tokens":100,"cache_write_input_tokens":101`,
		`"input_tokens":100,"cached_input_tokens":60,"cache_write_input_tokens":50`,
		`"input_tokens":100,"cache_write_input_tokens":10,"cache_write_1h_input_tokens":11`,
	} {
		in, sink := claudeIngest(t)
		resp := post(t, in, "k", `{"events":[{"provider":"anthropic","model":"claude-haiku-5-5","modality":"llm",`+row+`}]}`)
		var out IngestResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if out.Rejected != 1 || len(sink.all()) != 0 {
			t.Errorf("%s: accepted (%+v)", row, out)
		}
	}
}

// The edges of a real call: every write kept for an hour, a prompt that is all
// cache, five-minute writes only. And a row with no writes at all is judged as
// before, even one whose cached count exceeds its input.
func TestIngestAcceptsPossibleCacheWrites(t *testing.T) {
	for _, row := range []string{
		`"input_tokens":100,"cache_write_input_tokens":100,"cache_write_1h_input_tokens":100`,
		`"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":60`,
		`"input_tokens":100,"cache_write_input_tokens":50,"cache_write_1h_input_tokens":0`,
		`"input_tokens":10,"cached_input_tokens":20`,
	} {
		in, sink := claudeIngest(t)
		resp := post(t, in, "k", `{"events":[{"provider":"anthropic","model":"claude-haiku-5-5","modality":"llm",`+row+`}]}`)
		var out IngestResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if out.Accepted != 1 || len(sink.all()) != 1 {
			t.Errorf("%s: rejected (%+v)", row, out)
		}
	}
}

// A sidecar's encode step must carry the writes; a provider that reports none
// keeps them off the wire, so older centres see the payload they always did.
func TestReportedEventFromCarriesCacheWrites(t *testing.T) {
	ev := relay.Event{Model: "claude-haiku-5-5", Modality: "llm", InputTokens: 2600, CacheWriteTokens: 500, CacheWrite1hTokens: 200}
	got := ReportedEventFrom(ev)
	if got.CacheWriteTokens != 500 || got.CacheWrite1hTokens != 200 {
		t.Errorf("encoded %+v", got)
	}
	blob, _ := json.Marshal(ReportedEventFrom(relay.Event{Model: "m", Modality: "llm", InputTokens: 1}))
	if strings.Contains(string(blob), "cache_write") {
		t.Errorf("a row with no writes still sends the field: %s", blob)
	}
}
