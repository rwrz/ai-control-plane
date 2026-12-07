package extract

import (
	"encoding/json"
)

// NewAnthropicExtractor returns a reader for one Messages API call. It must be
// fresh per call: it carries state across the events of one stream.
//
// Anthropic splits the prompt three ways, and its input_tokens is only the
// PLAIN part — unlike OpenAI and Gemini, whose input count includes the cached
// part:
//
//	input_tokens                 read at the input rate
//	cache_read_input_tokens      read from the cache, at 0.1x
//	cache_creation_input_tokens  written to the cache, at 1.25x (5 min) or 2x
//	                             (1 h), split in cache_creation.ephemeral_*
//
// Usage.InputTokens is therefore the sum of the three, so it means the same
// thing as for every other provider, with the cached and written parts beside
// it. output_tokens already includes thinking.
//
// A stream states the prompt once, in message_start, and output cumulatively in
// message_delta. The relay's SSE tee keeps the LAST usage it saw, which for
// OpenAI and Gemini is complete; here it would drop the prompt. So this keeps
// what each event said and returns the merged state every time.
func NewAnthropicExtractor() Extractor {
	var st anthropicUsage
	var model string
	return func(b []byte) (*Usage, bool) {
		var env struct {
			Model   string          `json:"model"`
			Usage   json.RawMessage `json:"usage"`
			Message *struct {
				Model string          `json:"model"`
				Usage json.RawMessage `json:"usage"`
			} `json:"message"` // message_start
		}
		if json.Unmarshal(b, &env) != nil {
			return nil, false
		}
		if env.Message != nil {
			env.Model, env.Usage = env.Message.Model, env.Message.Usage
		}
		if !hasJSONValue(env.Usage) {
			return nil, false
		}
		var u anthropicUsage
		if json.Unmarshal(env.Usage, &u) != nil || !u.counted() {
			return nil, false
		}
		st.merge(u)
		if env.Model != "" {
			model = env.Model
		}
		return st.usage(model, env.Usage), true
	}
}

// anthropicUsage is read through pointers so an absent count is told apart from
// a zero, and a later event overrides only the counts it states.
type anthropicUsage struct {
	Input         *int64 `json:"input_tokens"`
	CacheRead     *int64 `json:"cache_read_input_tokens"`
	CacheCreation *int64 `json:"cache_creation_input_tokens"`
	Output        *int64 `json:"output_tokens"`
	ByTTL         *struct {
		FiveMinutes *int64 `json:"ephemeral_5m_input_tokens"`
		OneHour     *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

func (u anthropicUsage) counted() bool { return u.Input != nil || u.Output != nil }

func (u *anthropicUsage) merge(n anthropicUsage) {
	u.Input = firstNonNil(n.Input, u.Input)
	u.CacheRead = firstNonNil(n.CacheRead, u.CacheRead)
	u.CacheCreation = firstNonNil(n.CacheCreation, u.CacheCreation)
	u.Output = firstNonNil(n.Output, u.Output)
	if n.ByTTL != nil {
		u.ByTTL = n.ByTTL
	}
}

func firstNonNil(a, b *int64) *int64 {
	if a != nil {
		return a
	}
	return b
}

func (u anthropicUsage) usage(model string, raw json.RawMessage) *Usage {
	read, written := deref(u.CacheRead), deref(u.CacheCreation)
	input := deref(u.Input) + read + written
	var oneHour int64
	if u.ByTTL != nil {
		oneHour = deref(u.ByTTL.OneHour)
	}
	output := deref(u.Output)
	return &Usage{
		Model:              model,
		InputTokens:        input,
		CachedInputTokens:  read,
		CacheWriteTokens:   written,
		CacheWrite1hTokens: oneHour,
		OutputTokens:       output,
		TotalTokens:        input + output,
		Raw:                raw,
	}
}
