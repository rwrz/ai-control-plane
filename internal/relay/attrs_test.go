package relay

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestParseAttrs(t *testing.T) {
	got, dropped := ParseAttrs(" location = 3f2a9c1e-7b1d-4c55-9a51-0d2b6f1c8e77 , plan=pro ,region=sa-east-1")
	want := Attrs{"location": "3f2a9c1e-7b1d-4c55-9a51-0d2b6f1c8e77", "plan": "pro", "region": "sa-east-1"}
	if !reflect.DeepEqual(got, want) || len(dropped) != 0 {
		t.Errorf("got %v, dropped %v", got, dropped)
	}
}

func TestParseAttrsDropsWhatCannotBeStored(t *testing.T) {
	for raw, wantDropped := range map[string]string{
		"Location=x":                    "key must match",
		"tenant=other":                  "reserved",
		"note=hello world":              "value must be",
		"email=a@b.c,x=":                "value must be",
		"loc=1,loc=2":                   "repeated",
		"novalue":                       "novalue",
		"k=" + strings.Repeat("a", 129): "value must be",
	} {
		_, dropped := ParseAttrs(raw)
		if !strings.Contains(strings.Join(dropped, ";"), wantDropped) {
			t.Errorf("%q: dropped %v, want one naming %q", raw, dropped, wantDropped)
		}
	}
	// An e-mail-shaped id is allowed (@ is in the set); spaces are what free
	// text needs, and they are not.
	if got, _ := ParseAttrs("owner=a@b.c"); got["owner"] != "a@b.c" {
		t.Errorf("got %v", got)
	}
}

func TestCleanAttrsCapsKeysDeterministically(t *testing.T) {
	in := map[string]string{}
	for _, k := range strings.Split("a b c d e f g h i j k l", " ") {
		in[k] = "v"
	}
	for range 5 {
		got, dropped := CleanAttrs(in)
		if len(got) != MaxAttrs || got["k"] != "" || got["l"] != "" || len(dropped) != 2 {
			t.Fatalf("got %v, dropped %v; want a..j kept, k and l dropped", got, dropped)
		}
	}
}

// Attrs arrive by all three channels and never reach the provider.
func TestAttrsChannelsAndStripping(t *testing.T) {
	seg := EncodeAttributionSegment(url.Values{"usage_attrs": {"location=from-path"}})
	for name, req := range map[string]*http.Request{
		"header": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/relay/gemini/v1beta/m", nil)
			r.Header.Set("X-Usage-Attrs", "location=L1")
			return r
		}(),
		"query": httptest.NewRequest("GET", "/v1/relay/gemini/v1beta/m?usage_attrs=location%3DL1&alt=sse", nil),
		"path":  httptest.NewRequest("GET", "/v1/relay/gemini/"+seg+"/v1beta/m", nil),
	} {
		a := readAttribution(req, "/v1/relay/gemini")
		attrs, _ := ParseAttrs(a.attrsRaw)
		if attrs["location"] == "" {
			t.Errorf("%s: no location in %q", name, a.attrsRaw)
		}
		if req.Header.Get("X-Usage-Attrs") != "" || strings.Contains(req.URL.RawQuery, "usage_attrs") ||
			strings.Contains(req.URL.Path, "~") {
			t.Errorf("%s: attrs left on the request: %v %q", name, req.Header, req.URL.String())
		}
	}
}

func TestRelayRecordsAttrs(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Usage-Attrs") != "" {
			t.Error("attrs header forwarded to the provider")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiBody))
	}))
	defer fake.Close()

	mux, sink := relayTo(t, Keys{Google: "g", AuthKeys: "secret:acme"}, fake.URL, discard())
	req := httptest.NewRequest(http.MethodPost, geminiPath, strings.NewReader("{}"))
	req.Header.Set("X-Relay-Key", "secret")
	req.Header.Set("X-Usage-Attrs", "location=loc-1,bad key=x")
	serve(mux, req)

	if len(sink.events) != 1 {
		t.Fatalf("%d events", len(sink.events))
	}
	if got := sink.events[0].Attrs; !reflect.DeepEqual(got, Attrs{"location": "loc-1"}) {
		t.Errorf("attrs = %v; the bad pair is dropped, the good one kept", got)
	}
}
