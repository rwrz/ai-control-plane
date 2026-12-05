package relay

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rwrz/ai-control-plane/internal/pricing"
)

const geminiPath = "/v1/relay/gemini/v1beta/models/gemini-3.8-flash:generateContent"

const geminiBody = `{"modelVersion":"gemini-3.8-flash","usageMetadata":{"promptTokenCount":1000000,"candidatesTokenCount":0,"totalTokenCount":1000000}}`

// relayTo builds the full relay, as main does, with gemini pointed at target.
func relayTo(t *testing.T, keys Keys, target string, log *slog.Logger) (*http.ServeMux, *recordingSink) {
	t.Helper()
	if keys.Targets == nil && target != "" {
		keys.Targets = map[string]string{"gemini": target}
	}
	prices := &pricing.Config{Models: map[string]pricing.ModelPrice{
		"gemini-3.8-flash": {InputPerMtok: 0.75},
	}}
	sink := &recordingSink{}
	r, err := New(prices, sink, log, keys)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	r.Register(mux)
	return mux, sink
}

func serve(mux http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A caller falling back to the provider directly has to know whether the
// provider saw the request. The marker is that knowledge; a response passed
// through from the provider must never carry it.
func TestRelayWrittenResponsesCarryTheMarker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "google is busy", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	// A port nothing listens on: the dial fails before anything is sent.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + ln.Addr().String()
	_ = ln.Close()

	// A server that accepts, reads the request, then hangs up without answering.
	hangup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		_ = c.Close()
	}))
	defer hangup.Close()

	authed := Keys{Google: "g", AuthKeys: "secret:hubbly"}
	post := func(path string, key string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		if key != "" {
			r.Header.Set("X-Relay-Key", key)
		}
		return r
	}

	for _, tc := range []struct {
		name   string
		keys   Keys
		target string
		req    *http.Request
		status int
		reason string
	}{
		{"no caller key", authed, upstream.URL, post(geminiPath, ""), 401, RelayErrUnauthorized},
		{"unknown provider", authed, upstream.URL, post("/v1/relay/nope/x", "secret"), 404, RelayErrUnknownProvider},
		{"no google key", Keys{AuthKeys: "secret:hubbly"}, upstream.URL, post(geminiPath, "secret"), 503, RelayErrNoCredential},
		{"provider unreachable", authed, dead, post(geminiPath, "secret"), 502, RelayErrUpstreamDial},
		{"provider hung up", authed, hangup.URL, post(geminiPath, "secret"), 502, RelayErrUpstream},
		{"provider's own 503", authed, upstream.URL, post(geminiPath, "secret"), 503, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux, _ := relayTo(t, tc.keys, tc.target, discard())
			rec := serve(mux, tc.req)
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
			if got := rec.Header().Get(HeaderRelayError); got != tc.reason {
				t.Errorf("%s = %q, want %q", HeaderRelayError, got, tc.reason)
			}
		})
	}
}

// End to end against a fake Google: the request goes to the overridden target,
// with the relay's key, and the answer becomes a ledger row.
func TestTargetOverrideReachesFakeProviderAndRecords(t *testing.T) {
	var sawKey string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawKey = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, geminiBody)
	}))
	defer fake.Close()

	mux, sink := relayTo(t, Keys{Google: "relay-google-key", AuthKeys: "secret:hubbly"}, fake.URL, discard())
	req := httptest.NewRequest(http.MethodPost, geminiPath, strings.NewReader("{}"))
	req.Header.Set("X-Relay-Key", "secret")
	req.Header.Set("X-Usage-Feature", "classify")
	rec := serve(mux, req)

	if rec.Code != 200 || rec.Body.String() != geminiBody {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if sawKey != "relay-google-key" {
		t.Errorf("fake saw key %q; the relay must inject its own", sawKey)
	}
	if len(sink.events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(sink.events))
	}
	ev := sink.events[0]
	if ev.Tenant != "hubbly" || ev.Feature != "classify" || ev.Model != "gemini-3.8-flash" || !ev.CostKnown || ev.CostUSD != 0.75 {
		t.Errorf("event = %+v", ev)
	}
	if time.Since(ev.OccurredAt) > time.Minute {
		t.Errorf("occurred_at = %v", ev.OccurredAt)
	}
}

func TestTargetOverrideRejectsBadInput(t *testing.T) {
	for _, targets := range []map[string]string{
		{"gemeni": "http://x"},          // typo must not be a silent no-op
		{"gemini": "fake-google:8080"},  // no scheme
		{"gemini": "ftp://fake-google"}, // not http
	} {
		if _, err := New(&pricing.Config{}, &recordingSink{}, discard(), Keys{Targets: targets}); err == nil {
			t.Errorf("%v accepted", targets)
		}
	}
}

// A 200 the extractor cannot read is money spent with no row. The line is what
// an alert counts, so its message and fields are fixed.
func TestUnreadable200IsLogged(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		stream                  string
	}{
		{"json", "application/json", `{"candidates":[]}`, "stream=false"},
		{"sse", "text/event-stream", "data: {\"candidates\":[]}\n\n", "stream=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer fake.Close()

			var buf bytes.Buffer
			mux, sink := relayTo(t, Keys{Google: "g", AuthKeys: "secret:hubbly"}, fake.URL,
				slog.New(slog.NewTextHandler(&buf, nil)))
			req := httptest.NewRequest(http.MethodPost, geminiPath, strings.NewReader("{}"))
			req.Header.Set("X-Relay-Key", "secret")
			rec := serve(mux, req)

			if rec.Code != 200 || rec.Body.String() != tc.body {
				t.Fatalf("caller got %d %q; the body must pass through untouched", rec.Code, rec.Body.String())
			}
			if len(sink.events) != 0 {
				t.Errorf("recorded %d events from an unreadable body", len(sink.events))
			}
			var line string
			for _, l := range strings.Split(buf.String(), "\n") {
				if strings.Contains(l, MsgUnmetered) {
					line = l
				}
			}
			for _, want := range []string{"level=WARN", "tenant=hubbly", "provider=gemini",
				"path=/v1beta/models/gemini-3.8-flash:generateContent", tc.stream} {
				if !strings.Contains(line, want) {
					t.Errorf("unmetered line %q lacks %q", line, want)
				}
			}
		})
	}
}
