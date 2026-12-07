// Package pricing loads the per-model pricing table from pricing.toml and
// computes per-call cost from provider-reported token counts. Promoted from
// an in-house eval harness pricing package; extended with model-id normalization.
package pricing

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// ModelPrice is one [models."xxx"] block in pricing.toml.
//
// A model is priced in exactly one unit, determined by its modality:
//
//	llm  tokens   — *PerMtok, USD per million tokens
//	stt  seconds  — PerAudioSecond, USD per second of audio processed
//	tts  characters — PerCharacter, USD per character synthesised
//
// The exception is OpenAI's gpt-4o-transcribe family: STT billed in tokens, not
// seconds. Those carry *PerMtok despite being stt, which is why the cost helpers
// are selected by the unit the provider actually reported rather than by
// modality.
//
// CachedInputPerMtok defaults to InputPerMtok when omitted.
type ModelPrice struct {
	InputPerMtok       float64 `toml:"input_per_mtok"`
	CachedInputPerMtok float64 `toml:"cached_input_per_mtok"`
	OutputPerMtok      float64 `toml:"output_per_mtok"`

	// Cache WRITES, for providers that bill them apart from input (Anthropic:
	// 1.25x input for a five-minute entry, 2x for an hour). Omitted, a write
	// falls back to the input rate and an hour-long write to the write rate, so
	// a table that never priced writes keeps billing them as plain input — the
	// floor, never free.
	CacheWritePerMtok   float64 `toml:"cache_write_per_mtok"`
	CacheWrite1hPerMtok float64 `toml:"cache_write_1h_per_mtok"`

	// TTS rates. Providers publish $/1k characters; per_character exists for
	// anyone quoting the raw rate. Set exactly one.
	PerCharacter    float64 `toml:"per_character"`
	Per1kCharacters float64 `toml:"per_1k_characters"`

	// Audio rates may be written in whichever unit the provider publishes —
	// ElevenLabs quotes $/hour, Deepgram $/minute, LiteLLM $/second. Set exactly
	// one; Load normalizes to seconds and rejects a model that sets more than
	// one, since guessing which was meant would mis-bill every call silently.
	PerAudioSecond float64 `toml:"per_audio_second"`
	PerAudioMinute float64 `toml:"per_audio_minute"`
	PerAudioHour   float64 `toml:"per_audio_hour"`

	// Changes are scheduled re-pricings, written as [[models."x".changes]].
	// Each one REPLACES the whole rate from its From onward rather than
	// patching single fields: a partial change would silently keep an old rate
	// nobody re-read, and providers re-price every column at once anyway.
	Changes []PriceChange `toml:"changes"`
}

// PriceChange is the rate a model is billed at from From onward. Cost is
// fixed when a row is written, so an event is priced by its occurred_at: a
// call on Dec 31 keeps the old rate even if it is reported after midnight.
type PriceChange struct {
	From time.Time `toml:"from"`
	ModelPrice
}

// at returns the rate in effect at t. Changes are sorted by Load.
func (p ModelPrice) at(t time.Time) ModelPrice {
	cur := p
	for _, c := range p.Changes {
		if t.Before(c.From) {
			break
		}
		cur = c.ModelPrice
	}
	return cur
}

// charPerUnit resolves the TTS rate to USD/character, and reports how many units
// were set so Load can reject an ambiguous entry.
func (p ModelPrice) charPerUnit() (rate float64, unitsSet int) {
	if p.PerCharacter != 0 {
		unitsSet++
		rate = p.PerCharacter
	}
	if p.Per1kCharacters != 0 {
		unitsSet++
		rate = p.Per1kCharacters / 1000
	}
	return rate, unitsSet
}

// audioPerSecond resolves the audio rate to USD/second, and reports how many
// units were set so Load can reject an ambiguous entry.
func (p ModelPrice) audioPerSecond() (rate float64, unitsSet int) {
	for _, u := range []struct {
		value   float64
		perUnit float64 // seconds in that unit
	}{
		{p.PerAudioSecond, 1},
		{p.PerAudioMinute, 60},
		{p.PerAudioHour, 3600},
	} {
		if u.value != 0 {
			unitsSet++
			rate = u.value / u.perUnit
		}
	}
	return rate, unitsSet
}

// Config is the parsed pricing.toml.
type Config struct {
	Models map[string]ModelPrice `toml:"models"`
}

// Load parses pricing.toml. Path can be a full path or relative.
func Load(path string) (*Config, error) {
	var cfg Config
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	// A mis-specified rate is worse than a missing one: a missing model is
	// reported as unpriced, whereas an ambiguous one would bill every call at a
	// rate nobody chose. Fail at load, where it is a deploy error.
	for name, p := range cfg.Models {
		if err := validateRates(name, p); err != nil {
			return nil, err
		}
		for i, c := range p.Changes {
			if c.From.IsZero() {
				return nil, fmt.Errorf("model %q: change #%d has no `from` date", name, i+1)
			}
			if len(c.Changes) > 0 {
				return nil, fmt.Errorf("model %q: a change cannot carry changes of its own", name)
			}
			if err := validateRates(name, c.ModelPrice); err != nil {
				return nil, err
			}
		}
		slices.SortFunc(p.Changes, func(a, b PriceChange) int { return a.From.Compare(b.From) })
		for i := 1; i < len(p.Changes); i++ {
			if p.Changes[i].From.Equal(p.Changes[i-1].From) {
				return nil, fmt.Errorf("model %q has two changes from %s", name, p.Changes[i].From.Format(time.RFC3339))
			}
		}
	}
	return &cfg, nil
}

func validateRates(name string, p ModelPrice) error {
	if _, unitsSet := p.audioPerSecond(); unitsSet > 1 {
		return fmt.Errorf(
			"model %q sets more than one audio rate (per_audio_second/minute/hour); set exactly one", name)
	}
	if _, unitsSet := p.charPerUnit(); unitsSet > 1 {
		return fmt.Errorf(
			"model %q sets both per_character and per_1k_characters; set exactly one", name)
	}
	if p.CacheWritePerMtok < 0 || p.CacheWrite1hPerMtok < 0 {
		return fmt.Errorf("model %q has a negative cache-write rate", name)
	}
	return nil
}

// versionSuffix is what may follow a priced id for the id to share its price:
// one or more numeric segments — "-001", "-20261111", "-1017". Anything else is
// a different model: "gemini-3.8-flash-lite" must not be billed as
// "gemini-3.8-flash" just because the lite variant is missing from the table.
var versionSuffix = regexp.MustCompile(`^(-\d+)+$`)

// lookup finds the rate for model at time t: the exact id first, then the
// longest priced id that model extends by a numeric version suffix. A zero t
// means now.
func (c *Config) lookup(model string, t time.Time) (ModelPrice, bool) {
	p, ok := c.Models[model]
	if !ok {
		best := -1
		for k, kp := range c.Models {
			if len(k) > best && strings.HasPrefix(model, k) && versionSuffix.MatchString(model[len(k):]) {
				p, best, ok = kp, len(k), true
			}
		}
	}
	if !ok {
		return ModelPrice{}, false
	}
	if t.IsZero() {
		t = time.Now()
	}
	return p.at(t), true
}

// Cost computes the USD cost of one call given provider-reported token counts
// and a model id, at the rate in effect at `at` (zero: now). Returns (0, false) when the model id has no pricing entry —
// callers must surface that as "unknown", never treat it as free.
//
//	uncached_input = input - cached
//	cost = uncached_input * input_per_mtok / 1M
//	     + cached         * cached_input_per_mtok / 1M
//	     + output         * output_per_mtok / 1M
func (c *Config) Cost(model string, at time.Time, input, cached, output int64) (float64, bool) {
	return c.CostTokens(model, at, Tokens{Input: input, Cached: cached, Output: output})
}

// Tokens is one call's token counts. Input is the WHOLE prompt; Cached and
// CacheWrite are the parts of it read from and written to a cache, and
// CacheWrite1h is the part of CacheWrite kept for an hour rather than five
// minutes. Providers that report neither cache leave them zero.
type Tokens struct {
	Input, Cached, CacheWrite, CacheWrite1h, Output int64
}

// CostTokens is Cost with cache writes:
//
//	plain = input - cached - write
//	cost  = plain          * input_per_mtok
//	      + cached         * cached_input_per_mtok
//	      + (write - 1h)   * cache_write_per_mtok
//	      + 1h             * cache_write_1h_per_mtok
//	      + output         * output_per_mtok          (all / 1M)
func (c *Config) CostTokens(model string, at time.Time, t Tokens) (float64, bool) {
	p, ok := c.lookup(model, at)
	if !ok {
		return 0, false
	}
	cachedRate := orRate(p.CachedInputPerMtok, p.InputPerMtok)
	writeRate := orRate(p.CacheWritePerMtok, p.InputPerMtok)
	write1hRate := orRate(p.CacheWrite1hPerMtok, writeRate)

	// Contradictory counts are clamped rather than trusted: a negative plain
	// part would subtract from the bill.
	write1h := min(t.CacheWrite1h, t.CacheWrite)
	plain := max(t.Input-t.Cached-t.CacheWrite, 0)

	const mtok = 1_000_000.0
	return float64(plain)*p.InputPerMtok/mtok +
		float64(t.Cached)*cachedRate/mtok +
		float64(t.CacheWrite-write1h)*writeRate/mtok +
		float64(write1h)*write1hRate/mtok +
		float64(t.Output)*p.OutputPerMtok/mtok, true
}

// orRate returns rate, or fallback when the table left it unset.
func orRate(rate, fallback float64) float64 {
	if rate == 0 {
		return fallback
	}
	return rate
}

// CostAudioSeconds prices STT billed by audio duration (Whisper, Deepgram,
// ElevenLabs Scribe). Seconds is fractional because every provider reports a
// fractional duration; rounding up to whole seconds would overstate every short
// utterance, and pronunciation checks are mostly short utterances.
//
// Returns (0, false) when the model has no entry OR has one that prices a
// different unit — a token-priced entry cannot answer "what does a second cost",
// and silently returning 0 would book the call as free.
func (c *Config) CostAudioSeconds(model string, at time.Time, seconds float64) (float64, bool) {
	p, ok := c.lookup(model, at)
	if !ok || seconds < 0 {
		return 0, false
	}
	rate, unitsSet := p.audioPerSecond()
	if unitsSet == 0 {
		return 0, false
	}
	return seconds * rate, true
}

// CostCharacters prices TTS billed by input characters (ElevenLabs, Inworld,
// Cartesia). The count is of the text submitted, not of anything returned — the
// response is audio bytes and carries no usage at all.
func (c *Config) CostCharacters(model string, at time.Time, chars int64) (float64, bool) {
	p, ok := c.lookup(model, at)
	if !ok || chars < 0 {
		return 0, false
	}
	rate, unitsSet := p.charPerUnit()
	if unitsSet == 0 {
		return 0, false
	}
	return float64(chars) * rate, true
}

// Has reports whether a model id resolves to a pricing entry.
func (c *Config) Has(model string) bool {
	_, ok := c.lookup(model, time.Time{})
	return ok
}

var dateSuffix = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)

// NormalizeModel maps a provider's response model id to a pricing-table key by
// stripping a trailing dated snapshot (e.g. "gpt-4o-mini-2024-07-18" ->
// "gpt-4o-mini"). Gemini's modelVersion ("gemini-2.5-flash") is already a key.
func NormalizeModel(model string) string {
	return dateSuffix.ReplaceAllString(model, "")
}
