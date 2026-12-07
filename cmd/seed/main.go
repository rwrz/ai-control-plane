// Command seed fills a ledger with fictitious usage, so the console can be
// looked at without production data.
//
//	go run ./cmd/seed -db "$DB_URL" -days 45
//
// Every row it writes has source='seed', and -wipe removes exactly those. It
// refuses to touch a ledger that holds anything else: fake spend mixed into
// real spend cannot be told apart afterwards by anyone reading a total.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rwrz/ai-control-plane/internal/pricing"
)

const source = "seed"

type event struct {
	tenant, user, feature, module, provider, model, modality, unit string
	in, cached, out, chars                                         int64
	seconds                                                        float64
	at                                                             time.Time
	entityType, entityID                                           string
	attrs                                                          map[string]string
}

func main() {
	dsn := flag.String("db", os.Getenv("DB_URL"), "ledger DSN")
	days := flag.Int("days", 45, "days of history to generate, ending now")
	scale := flag.Float64("scale", 1, "volume multiplier")
	wipe := flag.Bool("wipe", false, "delete previously seeded rows first")
	follow := flag.Bool("follow", false, "after seeding, keep writing calls as they would happen, until interrupted")
	pricingPath := flag.String("pricing", "pricing.toml", "price table used to cost the rows")
	flag.Parse()
	if *dsn == "" {
		log.Fatal("set -db or DB_URL")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	prices, err := pricing.Load(*pricingPath)
	if err != nil {
		log.Fatal(err)
	}

	var foreign int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM usage_events WHERE source <> $1`, source).Scan(&foreign); err != nil {
		log.Fatal(err)
	}
	if foreign > 0 {
		log.Fatalf("refusing to seed: this ledger already holds %d real rows", foreign)
	}
	if *wipe {
		tag, err := pool.Exec(ctx, `DELETE FROM usage_events WHERE source = $1`, source)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("wiped %d seeded rows", tag.RowsAffected())
	}

	rng := rand.New(rand.NewPCG(7, 11))
	end := time.Now().UTC()
	start := end.Truncate(time.Hour).AddDate(0, 0, -*days)
	var evs []event
	for h := start; h.Before(end); h = h.Add(time.Hour) {
		evs = append(evs, hour(rng, h, start, end, *scale)...)
	}

	rows := make([][]any, 0, len(evs))
	var spend float64
	for _, e := range evs {
		if e.at.After(end) {
			continue
		}
		r, cost := row(prices, e)
		rows = append(rows, r)
		spend += cost
	}
	n, err := write(ctx, pool, rows)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("seeded %d events over %d days, $%.2f in fictitious spend\n", n, *days, spend)
	if *follow {
		followNow(ctx, pool, prices, rng, start, *scale)
	}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func costOf(p *pricing.Config, e event) (float64, bool) {
	switch e.unit {
	case "seconds":
		return p.CostAudioSeconds(e.model, e.at, e.seconds)
	case "characters":
		return p.CostCharacters(e.model, e.at, e.chars)
	default:
		return p.Cost(e.model, e.at, e.in, e.cached, e.out)
	}
}

// activity shapes volume like a Brazilian product's day: quiet overnight,
// peaks mid-morning and evening (UTC-3), lighter weekends, steady growth.
func activity(t, start, end time.Time) float64 {
	local := t.Add(-3 * time.Hour)
	h := float64(local.Hour())
	day := 0.15 + 0.85*math.Exp(-math.Pow(h-10.5, 2)/10) + 0.7*math.Exp(-math.Pow(h-20, 2)/6)
	if wd := local.Weekday(); wd == time.Saturday || wd == time.Sunday {
		day *= 0.55
	}
	growth := 0.6 + 0.6*t.Sub(start).Hours()/end.Sub(start).Hours()
	return day * growth
}

func poisson(r *rand.Rand, mean float64) int {
	if mean > 30 {
		return max(0, int(math.Round(mean+math.Sqrt(mean)*r.NormFloat64())))
	}
	l, k, p := math.Exp(-mean), 0, 1.0
	for {
		p *= r.Float64()
		if p <= l {
			return k
		}
		k++
	}
}

// span is the length of the window being generated: an hour while seeding
// history, a few seconds while following.
var span = time.Hour

func within(r *rand.Rand, h time.Time) time.Time {
	return h.Add(time.Duration(r.Int64N(int64(span))))
}

func pick[T any](r *rand.Rand, xs []T) T { return xs[r.IntN(len(xs))] }

func tokens(r *rand.Rand, mean float64) int64 {
	return int64(math.Max(20, mean*math.Exp(0.5*r.NormFloat64())))
}

var locations = []string{
	"loc-3f2a91", "loc-7c1e04", "loc-a90b77", "loc-52d6e8", "loc-e4410c", "loc-0b9d3a",
}

func user(r *rand.Rand, prefix string, n int) string {
	// Zipf-ish: a few heavy users and a long tail, like real traffic.
	i := int(math.Floor(math.Pow(r.Float64(), 2.2) * float64(n)))
	return fmt.Sprintf("%s-%04d", prefix, i+1)
}

func id(r *rand.Rand) string { return fmt.Sprintf("%08x", r.Uint32()) }

func hour(r *rand.Rand, h, start, end time.Time, scale float64) []event {
	a := activity(h, start, end) * scale * span.Hours()
	var out []event
	add := func(e event) { out = append(out, e) }

	// hubbly: an assistant per location, metered per conversation.
	for range poisson(r, 6*a) {
		conv, loc, u := id(r), pick(r, locations), user(r, "hub", 400)
		t := within(r, h)
		for turn := range 2 + r.IntN(7) {
			in := tokens(r, 2600+float64(turn)*400)
			add(event{tenant: "hubbly", user: u, module: "assistant", feature: "chat_reply",
				provider: "gemini", model: "gemini-3.8-flash", modality: "llm", unit: "tokens",
				in: in, cached: int64(float64(in) * (0.35 + 0.4*r.Float64())), out: tokens(r, 320),
				at: t.Add(time.Duration(turn) * 40 * time.Second), entityType: "conversation", entityID: conv,
				attrs: map[string]string{"location": loc}})
		}
	}
	if h.Hour() == 9 && span == time.Hour {
		for _, loc := range locations {
			add(event{tenant: "hubbly", module: "summaries", feature: "daily_digest",
				provider: "gemini", model: "gemini-3.7-flash", modality: "llm", unit: "tokens",
				in: tokens(r, 24000), out: tokens(r, 1400), at: within(r, h),
				attrs: map[string]string{"location": loc}})
		}
	}

	// monorepo: back-office jobs.
	for range poisson(r, 14*a) {
		in := tokens(r, 3800)
		add(event{tenant: "monorepo", user: user(r, "ops", 40), module: "backend", feature: "doc_extract",
			provider: "openai", model: "gpt-5-mini", modality: "llm", unit: "tokens",
			in: in, cached: in / 5, out: tokens(r, 600), at: within(r, h),
			entityType: "document", entityID: id(r)})
	}
	for range poisson(r, 22*a) {
		add(event{tenant: "monorepo", module: "backend", feature: "classification",
			provider: "gemini", model: "gemini-3.5-flash-lite", modality: "llm", unit: "tokens",
			in: tokens(r, 900), out: tokens(r, 40), at: within(r, h)})
	}
	for range poisson(r, 0.35*a) {
		add(event{tenant: "monorepo", user: user(r, "ops", 40), module: "reports", feature: "report_gen",
			provider: "openai", model: "gpt-5.6-terra", modality: "llm", unit: "tokens",
			in: tokens(r, 42000), out: tokens(r, 6000), at: within(r, h), entityType: "report", entityID: id(r)})
	}

	// voice-agent: live sessions; many small STT flushes, TTS and LLM turns.
	for range poisson(r, 1.6*a) {
		sess, u := id(r), user(r, "lrn", 900)
		t := within(r, h)
		turns := 6 + r.IntN(40)
		for turn := range turns {
			at := t.Add(time.Duration(turn) * time.Duration(12+r.IntN(20)) * time.Second)
			common := event{tenant: "voice-agent", user: u, module: "coach", at: at, entityType: "session", entityID: sess}
			stt := common
			stt.feature, stt.provider, stt.model, stt.modality, stt.unit = "transcription", "deepgram", "nova-3", "stt", "seconds"
			stt.seconds = math.Round((2+8*r.Float64())*10) / 10
			add(stt)
			llm := common
			llm.feature, llm.provider, llm.model, llm.modality, llm.unit = "coach_reply", "gemini", "gemini-3.8-flash", "llm", "tokens"
			llm.in = tokens(r, 3000+float64(turn)*250)
			llm.cached, llm.out = llm.in*6/10, tokens(r, 180)
			add(llm)
			tts := common
			tts.feature, tts.provider, tts.model, tts.modality, tts.unit = "speech_synthesis", "elevenlabs", "eleven_flash_v2_5", "tts", "characters"
			tts.chars = 80 + r.Int64N(400)
			add(tts)
		}
	}

	// frontend: autocomplete, plus a model nobody priced yet.
	for range poisson(r, 30*a) {
		add(event{tenant: "frontend", user: user(r, "web", 2000), module: "web", feature: "autocomplete",
			provider: "openai", model: "gpt-4o-mini", modality: "llm", unit: "tokens",
			in: tokens(r, 400), out: tokens(r, 30), at: within(r, h)})
	}
	if h.After(end.AddDate(0, 0, -6)) {
		for range poisson(r, 2*a) {
			add(event{tenant: "frontend", module: "web", feature: "smart_search",
				provider: "openrouter", model: "acme/experimental-9", modality: "llm", unit: "tokens",
				in: tokens(r, 1200), out: tokens(r, 200), at: within(r, h)})
		}
	}
	return out
}

var columns = []string{
	"tenant", "subject_user", "feature", "module", "provider", "model", "modality", "unit",
	"input_tokens", "cached_input_tokens", "output_tokens", "characters", "audio_seconds",
	"cost_usd", "cost_known", "occurred_at", "source", "entity_type", "entity_id", "attrs",
}

func row(prices *pricing.Config, e event) ([]any, float64) {
	cost, known := costOf(prices, e)
	var attrs any
	if e.attrs != nil {
		attrs = e.attrs
	}
	return []any{
		e.tenant, nullable(e.user), e.feature, e.module, e.provider, e.model, e.modality, e.unit,
		e.in, e.cached, e.out, e.chars, e.seconds, cost, known, e.at, source,
		nullable(e.entityType), nullable(e.entityID), attrs,
	}, cost
}

func write(ctx context.Context, pool *pgxpool.Pool, rows [][]any) (int64, error) {
	return pool.CopyFrom(ctx, pgx.Identifier{"usage_events"}, columns, pgx.CopyFromRows(rows))
}

// followNow keeps the ledger moving, so a console on auto-refresh has
// something to show. Calls stamped in the future (a session's later turns)
// are dropped: the meter must never run ahead of the clock.
func followNow(ctx context.Context, pool *pgxpool.Pool, prices *pricing.Config, rng *rand.Rand, start time.Time, scale float64) {
	const every = 5 * time.Second
	span = every
	log.Printf("following: writing calls every %s until interrupted", every)
	for from := time.Now(); ; from = from.Add(every) {
		time.Sleep(time.Until(from.Add(every)))
		now := time.Now()
		var rows [][]any
		for _, e := range hour(rng, from, start, now, scale) {
			if e.at.After(now) {
				continue
			}
			r, _ := row(prices, e)
			rows = append(rows, r)
		}
		if _, err := write(ctx, pool, rows); err != nil {
			log.Fatal(err)
		}
	}
}
