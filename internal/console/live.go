package console

import (
	"context"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rwrz/ai-control-plane/internal/pricing"
)

// typicalDays is how many previous days make "a typical day" on the pace
// curve. A week, so every weekday is in it once and a quiet Sunday does not
// pass for the norm on a Monday.
const typicalDays = 7

// Pace is today's spend against yesterday and a typical day, hour by hour,
// cumulative. It answers the question an operator actually asks of a meter:
// not "how much", but "is this normal for this time of day".
type Pace struct {
	Now time.Time // wall time in the console's zone
	// Cumulative spend at each hour boundary, index 0 = midnight. Today stops
	// at the current hour; the others run to 24.
	Today, Yesterday, Typical []float64
	// Spend so far, and the comparable figures at this same time of day.
	TodaySoFar, YesterdaySoFar, TypicalSoFar float64
	TypicalDay                               float64 // a whole typical day
}

// Delta is how today compares with yesterday at the same time, or NaN when
// yesterday had nothing to compare with.
func (p Pace) Delta() float64 {
	if p.YesterdaySoFar == 0 {
		return math.NaN()
	}
	return p.TodaySoFar/p.YesterdaySoFar - 1
}

func localMidnight(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
}

func queryPace(ctx context.Context, db DB, f Filter, now time.Time) (Pace, error) {
	midnight := localMidnight(now, f.Loc)
	f.From, f.To = midnight.AddDate(0, 0, -typicalDays), now
	var b sqlb
	sql := `SELECT date_trunc('hour', occurred_at AT TIME ZONE ` + b.arg(f.Loc.String()) + `) AS h,
		coalesce(sum(cost_usd), 0)::float8
		FROM usage_events` + b.where(f) + ` GROUP BY h`
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return Pace{}, err
	}
	type pt struct {
		h    time.Time
		cost float64
	}
	pts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pt, error) {
		var p pt
		err := r.Scan(&p.h, &p.cost)
		return p, err
	})
	if err != nil {
		return Pace{}, err
	}
	h := hourly{}
	for _, p := range pts {
		h.add(wallTime(midnight), p.h, p.cost)
	}
	return buildPace(h, wallTime(now.In(f.Loc))), nil
}

// hourly is spend per (days before today, hour of day).
type hourly map[[2]int]float64

func (o hourly) add(midnight, h time.Time, cost float64) {
	day := truncate(h, "day")
	// Days are counted on the calendar, not in 24h steps: a DST change
	// makes one local day 23 or 25 hours long.
	back := int(math.Round(midnight.Sub(day).Hours() / 24))
	o[[2]int{back, h.Hour()}] += cost
}

func buildPace(h hourly, now time.Time) Pace {
	p := Pace{Now: now}
	cumulative := func(back, upto int) []float64 {
		out := make([]float64, upto+1)
		for hr := 1; hr <= upto; hr++ {
			out[hr] = out[hr-1] + h[[2]int{back, hr - 1}]
		}
		return out
	}
	hour := now.Hour()
	frac := float64(now.Minute())/60 + float64(now.Second())/3600

	p.Today = cumulative(0, hour)
	p.TodaySoFar = p.Today[hour] + h[[2]int{0, hour}]
	p.Today = append(p.Today[:hour+1], p.TodaySoFar)

	at := func(curve []float64) float64 {
		// Linear within the current hour: comparing a partial hour of today
		// with a whole hour of yesterday would make every morning look cheap.
		return curve[hour] + (curve[hour+1]-curve[hour])*frac
	}
	p.Yesterday = cumulative(1, 24)
	p.YesterdaySoFar = at(p.Yesterday)

	p.Typical = make([]float64, 25)
	for back := 1; back <= typicalDays; back++ {
		c := cumulative(back, 24)
		for i := range p.Typical {
			p.Typical[i] += c[i] / typicalDays
		}
	}
	p.TypicalSoFar = at(p.Typical)
	p.TypicalDay = p.Typical[24]
	return p
}

// Month is month-to-date spend and where the month is heading.
type Month struct {
	Name      string
	SoFar     float64
	Projected float64
}

// projectMonth runs the month forward at the typical daily rate rather than at
// this month's average: a month that started with a spike would otherwise
// project the spike onto every remaining day.
func projectMonth(soFar, typicalDay float64, now time.Time, loc *time.Location) Month {
	l := now.In(loc)
	next := time.Date(l.Year(), l.Month()+1, 1, 0, 0, 0, 0, loc)
	left := next.Sub(now).Hours() / 24
	return Month{Name: l.Format("January"), SoFar: soFar, Projected: soFar + typicalDay*left}
}

// Mover is how one key's spend changed against the previous period.
type Mover struct {
	Key           string
	Now, Before   float64
	Change        float64
	ChangePercent float64 // NaN when there was nothing before
}

const maxMovers = 6

// movers lists the keys whose spend moved most, in either direction. Ranked by
// money, not by percentage: +900% on a cent is noise, +20% on the biggest
// module is the bill.
func movers(now, before []Row) []Mover {
	m := map[string]*Mover{}
	get := func(k string) *Mover {
		if m[k] == nil {
			m[k] = &Mover{Key: k}
		}
		return m[k]
	}
	for _, r := range now {
		get(r.Key).Now = r.CostUSD
	}
	for _, r := range before {
		get(r.Key).Before = r.CostUSD
	}
	out := make([]Mover, 0, len(m))
	for _, x := range m {
		x.Change = x.Now - x.Before
		x.ChangePercent = math.NaN()
		if x.Before > 0 {
			x.ChangePercent = x.Change / x.Before
		}
		// A change under a cent is rounding, not movement.
		if math.Abs(x.Change) >= 0.01 {
			out = append(out, *x)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := math.Abs(out[i].Change), math.Abs(out[j].Change); a != b {
			return a > b
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > maxMovers {
		out = out[:maxMovers]
	}
	return out
}

// previous is the window of the same length right before f's.
func previous(f Filter) Filter {
	span := f.To.Sub(f.From)
	f.From, f.To = f.From.Add(-span), f.From
	return f
}

// CacheSavings is what prompt caching saved, at today's rates. Saved is
// negative when writing the cache cost more than reading it saved.
type CacheSavings struct {
	Saved        float64
	CachedTokens int64
}

func queryCacheSavings(ctx context.Context, db DB, f Filter, prices *pricing.Config, now time.Time) (CacheSavings, error) {
	var b sqlb
	sql := `SELECT model, coalesce(sum(input_tokens), 0)::int8, coalesce(sum(cached_input_tokens), 0)::int8,
		coalesce(sum(cache_write_input_tokens), 0)::int8, coalesce(sum(cache_write_1h_input_tokens), 0)::int8
		FROM usage_events` + b.where(f) +
		` AND modality = 'llm' AND (cached_input_tokens > 0 OR cache_write_input_tokens > 0) GROUP BY model`
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return CacheSavings{}, err
	}
	type mc struct {
		model string
		t     pricing.Tokens
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mc, error) {
		var x mc
		err := r.Scan(&x.model, &x.t.Input, &x.t.Cached, &x.t.CacheWrite, &x.t.CacheWrite1h)
		return x, err
	})
	if err != nil {
		return CacheSavings{}, err
	}
	byModel := map[string]pricing.Tokens{}
	for _, x := range got {
		byModel[x.model] = x.t
	}
	return cacheSavings(prices, now, byModel), nil
}

// Lost is a negative saving as a positive amount, for the page to say "lost".
func (s CacheSavings) Lost() float64 { return -s.Saved }

// cacheSavings prices each model's input twice through the CostTokens the
// ledger uses: as if nothing were cached, and as it was read and written. A
// model with no cached rate saves nothing instead of being assumed free, and
// writes priced above input can make the saving negative. Output is left out
// of both: caching does not change it.
func cacheSavings(prices *pricing.Config, at time.Time, byModel map[string]pricing.Tokens) CacheSavings {
	var s CacheSavings
	if prices == nil {
		return s
	}
	for model, tk := range byModel {
		plain, ok := prices.CostTokens(model, at, pricing.Tokens{Input: tk.Input})
		if !ok {
			continue
		}
		actual, _ := prices.CostTokens(model, at, pricing.Tokens{Input: tk.Input, Cached: tk.Cached, CacheWrite: tk.CacheWrite, CacheWrite1h: tk.CacheWrite1h})
		s.Saved += plain - actual
		s.CachedTokens += tk.Cached
	}
	return s
}

// Call is one metered call, for the live feed.
type Call struct {
	At                                       time.Time
	Tenant, Module, Feature, Model, Modality string
	Unit                                     string
	Tokens, Characters                       int64
	AudioSeconds, CostUSD                    float64
	CostKnown                                bool
}

// tailWindow bounds the live feed's scan. The feed is "what is happening",
// and a filter that matches nothing recent should come back empty and fast
// rather than walk the whole ledger looking for the last match.
const tailWindow = 24 * time.Hour

func queryTail(ctx context.Context, db DB, f Filter, now time.Time, limit int) ([]Call, error) {
	f.From, f.To = now.Add(-tailWindow), now.Add(time.Minute)
	var b sqlb
	sql := `SELECT occurred_at, tenant, module, feature, model, modality, unit,
		input_tokens + output_tokens, characters, audio_seconds::float8, cost_usd::float8, cost_known
		FROM usage_events` + b.where(f) + ` ORDER BY occurred_at DESC LIMIT ` + strconv.Itoa(limit)
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Call, error) {
		var c Call
		err := r.Scan(&c.At, &c.Tenant, &c.Module, &c.Feature, &c.Model, &c.Modality, &c.Unit,
			&c.Tokens, &c.Characters, &c.AudioSeconds, &c.CostUSD, &c.CostKnown)
		return c, err
	})
}
