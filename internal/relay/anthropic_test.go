package relay

import (
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rwrz/ai-control-plane/internal/pricing"
)

const anthropicPath = "/v1/relay/anthropic/v1/messages"

// anthropicRelay builds the full relay, as main does, with anthropic pointed at
// a fake upstream and Claude Haiku 5.5 at its published rates.
func anthropicRelay(t *testing.T, target string) (*http.ServeMux, *recordingSink) {
	t.Helper()
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"claude-haiku-5-5": {InputPerMtok: 0.10, CachedInputPerMtok: 0.01,
			CacheWritePerMtok: 0.125, CacheWrite1hPerMtok: 0.20, OutputPerMtok: 0.50},
	}}
	sink := &recordingSink{}
	r, err := New(prices, sink, discard(), Keys{
		Anthropic: "relay-anthropic-key",
		AuthKeys:  "secret:hubbly",
		Targets:   map[string]string{"anthropic": target},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	r.Register(mux)
	return mux, sink
}

// messagesRequest is what the official SDK sends: its own x-api-key (here a
// placeholder, since the relay holds the real one) and the API version.
func messagesRequest(path string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"claude-haiku-5-5","max_tokens":16}`))
	req.Header.Set("X-Relay-Key", "secret")
	req.Header.Set("x-api-key", "caller-placeholder")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "some-beta-2026-01-01")
	req.Header.Set("X-Usage-Feature", "chunk_reader")
	return req
}

func TestAnthropicMessagesAreRelayedAndPriced(t *testing.T) {
	var got http.Header
	var gotPath string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, gotPath = r.Header.Clone(), r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","model":"claude-haiku-5-5","content":[],
			"usage":{"input_tokens":100,"cache_read_input_tokens":2000,"cache_creation_input_tokens":500,
			"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":200},"output_tokens":40}}`)
	}))
	defer fake.Close()

	mux, sink := anthropicRelay(t, fake.URL)
	rec := serve(mux, messagesRequest(anthropicPath))

	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if gotPath != "/v1/messages" {
		t.Errorf("upstream path %q", gotPath)
	}
	if k := got.Get("x-api-key"); k != "relay-anthropic-key" {
		t.Errorf("upstream x-api-key %q; the relay must replace the caller's with its own", k)
	}
	if got.Get("anthropic-version") != "2023-06-01" || got.Get("anthropic-beta") != "some-beta-2026-01-01" {
		t.Errorf("anthropic headers not passed through: %v", got)
	}
	if len(sink.events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(sink.events))
	}
	ev := sink.events[0]
	if ev.Provider != "anthropic" || ev.Tenant != "hubbly" || ev.Feature != "chunk_reader" || ev.Model != "claude-haiku-5-5" {
		t.Errorf("attribution = %+v", ev.Meta)
	}
	if ev.InputTokens != 2600 || ev.CachedInputTokens != 2000 || ev.CacheWriteTokens != 500 ||
		ev.CacheWrite1hTokens != 200 || ev.OutputTokens != 40 {
		t.Errorf("tokens = %+v", ev)
	}
	want := (100*0.10 + 2000*0.01 + 300*0.125 + 200*0.20 + 40*0.50) / 1e6
	if !ev.CostKnown || math.Abs(ev.CostUSD-want) > 1e-12 {
		t.Errorf("cost = %v (known %v), want %v", ev.CostUSD, ev.CostKnown, want)
	}
}

func TestAnthropicStreamIsMetered(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\n"+
			`data: {"type":"message_start","message":{"model":"claude-haiku-5-5","usage":{"input_tokens":100,"cache_creation_input_tokens":50,"output_tokens":1}}}`+"\n\n"+
			"event: message_delta\n"+
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":40}}`+"\n\n"+
			"event: message_stop\n"+`data: {"type":"message_stop"}`+"\n\n")
	}))
	defer fake.Close()

	mux, sink := anthropicRelay(t, fake.URL)
	rec := serve(mux, messagesRequest(anthropicPath))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "message_stop") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if len(sink.events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(sink.events))
	}
	ev := sink.events[0]
	if ev.InputTokens != 150 || ev.CacheWriteTokens != 50 || ev.OutputTokens != 40 || ev.Model != "claude-haiku-5-5" {
		t.Errorf("event = %+v", ev)
	}
	if want := (100*0.10 + 50*0.125 + 40*0.50) / 1e6; math.Abs(ev.CostUSD-want) > 1e-12 {
		t.Errorf("cost = %v, want %v", ev.CostUSD, want)
	}
}

// 529 is Anthropic's "overloaded". It is the provider's answer, so it reaches
// the caller as the provider wrote it — the SDK retries on it — and without the
// relay's own error marker, which would tell the caller the provider never saw
// the request. Nothing is billed.
func TestAnthropicOverloadPassesThroughUnbilled(t *testing.T) {
	const overloaded = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	for _, status := range []int{529, http.StatusTooManyRequests} {
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("retry-after", "3")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, overloaded)
		}))
		mux, sink := anthropicRelay(t, fake.URL)
		rec := serve(mux, messagesRequest(anthropicPath))
		fake.Close()

		if rec.Code != status || rec.Body.String() != overloaded || rec.Header().Get("retry-after") != "3" {
			t.Errorf("%d: got %d %q %v", status, rec.Code, rec.Body, rec.Header())
		}
		if h := rec.Header().Get(HeaderRelayError); h != "" {
			t.Errorf("%d: %s = %q on a provider answer", status, HeaderRelayError, h)
		}
		if len(sink.events) != 0 {
			t.Errorf("%d: billed %d events", status, len(sink.events))
		}
	}
}

// count_tokens is free. It must not be recorded, and must not raise the
// unmetered alarm either: that line exists to catch a usage shape we stopped
// understanding, and a free endpoint firing it on every call would bury that.
func TestAnthropicCountTokensIsNeitherBilledNorAlarmed(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":42}`)
	}))
	defer fake.Close()

	var logs strings.Builder
	prices := &pricing.Config{}
	sink := &recordingSink{}
	r, err := New(prices, sink, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Keys{Anthropic: "k", Targets: map[string]string{"anthropic": fake.URL}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	r.Register(mux)
	rec := serve(mux, messagesRequest(anthropicPath+"/count_tokens"))

	if rec.Code != 200 || rec.Body.String() != `{"input_tokens":42}` {
		t.Fatalf("got %d %q", rec.Code, rec.Body)
	}
	if len(sink.events) != 0 {
		t.Errorf("recorded %d events for a free call", len(sink.events))
	}
	if strings.Contains(logs.String(), MsgUnmetered) || strings.Contains(logs.String(), "no usage extractor") {
		t.Errorf("a free call raised the unmetered alarm:\n%s", logs.String())
	}
}

func TestAnthropicWithoutKeyIsRefused(t *testing.T) {
	r, err := New(&pricing.Config{}, &recordingSink{}, discard(), Keys{})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	r.Register(mux)
	rec := serve(mux, messagesRequest(anthropicPath))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(HeaderRelayError) != RelayErrNoCredential {
		t.Errorf("got %d %q", rec.Code, rec.Header().Get(HeaderRelayError))
	}
}
