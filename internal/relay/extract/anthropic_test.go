package extract

import (
	"io"
	"strings"
	"testing"
)

// A non-streaming Messages response. Anthropic's input_tokens EXCLUDES both
// cache counts, unlike OpenAI and Gemini, whose input includes the cached part.
const anthropicMessage = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
 "content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn",
 "usage":{"input_tokens":100,"cache_read_input_tokens":2000,"cache_creation_input_tokens":500,
  "cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":200},
  "output_tokens":40}}`

func TestAnthropicMessageUsage(t *testing.T) {
	u, ok := NewAnthropicExtractor()([]byte(anthropicMessage))
	if !ok {
		t.Fatal("usage not found")
	}
	want := Usage{Model: "claude-haiku-5-5", InputTokens: 2600, CachedInputTokens: 2000,
		CacheWriteTokens: 500, CacheWrite1hTokens: 200, OutputTokens: 40, TotalTokens: 2640}
	if u.Model != want.Model || u.InputTokens != want.InputTokens || u.CachedInputTokens != want.CachedInputTokens ||
		u.CacheWriteTokens != want.CacheWriteTokens || u.CacheWrite1hTokens != want.CacheWrite1hTokens ||
		u.OutputTokens != want.OutputTokens || u.TotalTokens != want.TotalTokens {
		t.Errorf("usage = %+v, want %+v", *u, want)
	}
	if !strings.Contains(string(u.Raw), `"cache_read_input_tokens":2000`) {
		t.Errorf("raw usage not kept: %s", u.Raw)
	}
}

// Without the per-TTL breakdown every write is a five-minute one: that is the
// default TTL, and the cheaper of the two, so it never over-bills.
func TestAnthropicWritesWithoutBreakdownAreFiveMinute(t *testing.T) {
	u, ok := NewAnthropicExtractor()([]byte(`{"model":"claude-haiku-5-5",
		"usage":{"input_tokens":10,"cache_creation_input_tokens":500,"output_tokens":1}}`))
	if !ok || u.InputTokens != 510 || u.CacheWriteTokens != 500 || u.CacheWrite1hTokens != 0 {
		t.Errorf("usage = %+v", u)
	}
}

// A usage object with none of the counts is a shape we do not understand, and
// must be reported as such rather than recorded as a free call.
func TestAnthropicRejectsUnknownShapes(t *testing.T) {
	for _, body := range []string{
		`{"model":"claude-haiku-5-5","usage":{}}`,
		`{"model":"claude-haiku-5-5","usage":null}`,
		`{"input_tokens":42}`, // count_tokens answers like this
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		`not json`,
		`{"model":"claude-haiku-5-5","usage":{"input_tokens":"many"}}`,
		`{"type":"message_start","message":{"model":"claude-haiku-5-5","usage":"x"}}`,
	} {
		if u, ok := NewAnthropicExtractor()([]byte(body)); ok {
			t.Errorf("%s: accepted as %+v", body, u)
		}
	}
}

// The stream states the prompt once, in message_start, and the output count in
// message_delta, cumulatively. Keeping only the last event (as for OpenAI and
// Gemini) would lose the whole prompt.
const anthropicStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","model":"claude-haiku-5-5","content":[],` +
	`"usage":{"input_tokens":100,"cache_read_input_tokens":2000,"cache_creation_input_tokens":500,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":40}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func TestAnthropicStreamCombinesStartAndDelta(t *testing.T) {
	var got *Usage
	body := NewSSETee(io.NopCloser(strings.NewReader(anthropicStream)), NewAnthropicExtractor(), func(u *Usage) { got = u })
	if _, err := io.Copy(io.Discard, body); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("no usage")
	}
	if got.Model != "claude-haiku-5-5" || got.InputTokens != 2600 || got.CachedInputTokens != 2000 ||
		got.CacheWriteTokens != 500 || got.OutputTokens != 40 || got.TotalTokens != 2640 {
		t.Errorf("usage = %+v", *got)
	}
}

// Newer API versions repeat the prompt counts in message_delta. They are
// cumulative, so the later figure replaces the earlier one rather than adding.
func TestAnthropicDeltaCountsReplaceStartCounts(t *testing.T) {
	ex := NewAnthropicExtractor()
	ex([]byte(`{"type":"message_start","message":{"model":"claude-haiku-5-5","usage":{"input_tokens":100,"output_tokens":1}}}`))
	u, ok := ex([]byte(`{"type":"message_delta","usage":{"input_tokens":120,"cache_read_input_tokens":5,"output_tokens":40}}`))
	if !ok || u.Model != "claude-haiku-5-5" || u.InputTokens != 125 || u.CachedInputTokens != 5 || u.OutputTokens != 40 {
		t.Errorf("usage = %+v", u)
	}
}

// Each call gets its own extractor: state from one stream must not leak into
// the next.
func TestAnthropicExtractorsDoNotShareState(t *testing.T) {
	NewAnthropicExtractor()([]byte(anthropicMessage))
	u, ok := NewAnthropicExtractor()([]byte(`{"type":"message_delta","usage":{"output_tokens":3}}`))
	if !ok || u.InputTokens != 0 || u.Model != "" || u.OutputTokens != 3 {
		t.Errorf("usage = %+v", u)
	}
}
