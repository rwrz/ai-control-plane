package console

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// DB is the slice of a pgx pool the console reads through.
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Filter narrows every query on a page. Empty fields match everything.
type Filter struct {
	From, To time.Time
	Loc      *time.Location

	Tenant, Module, Feature, Provider, Model, Modality, EntityType, User string
	AttrKey, AttrValue                                                   string
}

// attrKey mirrors relay.ParseAttrs: a key the ledger could never hold is
// refused here rather than sent to the database as a guaranteed empty result.
var attrKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// sqlb numbers placeholders as it goes, so conditions can be appended in any
// order without tracking $n by hand.
type sqlb struct{ args []any }

func (b *sqlb) arg(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

func (b *sqlb) where(f Filter) string {
	conds := []string{
		"occurred_at >= " + b.arg(f.From),
		"occurred_at < " + b.arg(f.To),
	}
	eq := func(col, v string) {
		if v != "" {
			conds = append(conds, col+" = "+b.arg(v))
		}
	}
	eq("tenant", f.Tenant)
	eq("module", f.Module)
	eq("feature", f.Feature)
	eq("provider", f.Provider)
	eq("model", f.Model)
	eq("modality", f.Modality)
	eq("entity_type", f.EntityType)
	eq("subject_user", f.User)
	if f.AttrKey != "" {
		if f.AttrValue != "" {
			doc, _ := json.Marshal(map[string]string{f.AttrKey: f.AttrValue})
			// @> rather than ->> = so the GIN index on attrs can answer it.
			conds = append(conds, "attrs @> "+b.arg(string(doc))+"::jsonb")
		} else {
			conds = append(conds, "attrs ->> "+b.arg(f.AttrKey)+" IS NOT NULL")
		}
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

// Dimension is something usage can be grouped by.
type Dimension struct {
	Name  string // as it appears in the URL
	Label string
	col   string // compile-time SQL; never built from input
	attr  string // set for attr:<key>; bound as an argument
}

var dimensions = []Dimension{
	{Name: "tenant", Label: "Tenant", col: "tenant"},
	{Name: "module", Label: "Module", col: "module"},
	{Name: "feature", Label: "Feature", col: "feature"},
	{Name: "provider", Label: "Provider", col: "provider"},
	{Name: "model", Label: "Model", col: "model"},
	{Name: "modality", Label: "Modality", col: "modality"},
	{Name: "entity_type", Label: "Entity type", col: "entity_type"},
	{Name: "user", Label: "User", col: "subject_user"},
}

// ParseDimension resolves a URL dimension, including attr:<key>.
func ParseDimension(name string) (Dimension, error) {
	if k, ok := strings.CutPrefix(name, "attr:"); ok {
		if !attrKey.MatchString(k) {
			return Dimension{}, fmt.Errorf("invalid attr key %q", k)
		}
		return Dimension{Name: name, Label: "attr " + k, attr: k}, nil
	}
	for _, d := range dimensions {
		if d.Name == name {
			return d, nil
		}
	}
	return Dimension{}, fmt.Errorf("unknown dimension %q", name)
}

func (b *sqlb) dim(d Dimension) string {
	if d.attr != "" {
		return "coalesce(attrs ->> " + b.arg(d.attr) + ", '')"
	}
	return "coalesce(" + d.col + ", '')"
}

// Totals is the headline over a filter.
type Totals struct {
	Calls, Unpriced   int64
	CostUSD           float64
	LLMInput, LLMCach float64
	Tenants           int64
}

// CacheRate is the share of LLM input tokens served from cache, or -1 when
// there were none: a rate over nothing is not 0%.
func (t Totals) CacheRate() float64 {
	if t.LLMInput == 0 {
		return -1
	}
	return t.LLMCach / t.LLMInput
}

// Every sum is cast to float8: CockroachDB's sum() over BIGINT yields DECIMAL,
// and pgx will not scan DECIMAL into a float64.
func queryTotals(ctx context.Context, db DB, f Filter) (Totals, error) {
	var b sqlb
	sql := `SELECT count(*),
		coalesce(sum(CASE WHEN cost_known THEN 0 ELSE 1 END), 0)::int8,
		coalesce(sum(cost_usd), 0)::float8,
		coalesce(sum(CASE WHEN modality = 'llm' THEN input_tokens ELSE 0 END), 0)::float8,
		coalesce(sum(CASE WHEN modality = 'llm' THEN cached_input_tokens ELSE 0 END), 0)::float8,
		count(DISTINCT tenant)
		FROM usage_events` + b.where(f)
	var t Totals
	err := db.QueryRow(ctx, sql, b.args...).Scan(&t.Calls, &t.Unpriced, &t.CostUSD, &t.LLMInput, &t.LLMCach, &t.Tenants)
	return t, err
}

// Row is one line of a breakdown.
type Row struct {
	Key                        string
	Calls, Unpriced            int64
	Tokens, Cached, Characters int64
	AudioSeconds, CostUSD      float64
	Share                      float64 // of the breakdown's total cost
}

// rowSums are a Row's columns after its key, in the order scanRow reads them.
const rowSums = `count(*),
		coalesce(sum(CASE WHEN cost_known THEN 0 ELSE 1 END), 0)::int8,
		coalesce(sum(input_tokens + output_tokens), 0)::int8,
		coalesce(sum(cached_input_tokens), 0)::int8,
		coalesce(sum(characters), 0)::int8,
		coalesce(sum(audio_seconds), 0)::float8,
		coalesce(sum(cost_usd), 0)::float8`

func scanRow(r pgx.CollectableRow) (Row, error) {
	var x Row
	err := r.Scan(&x.Key, &x.Calls, &x.Unpriced, &x.Tokens, &x.Cached, &x.Characters, &x.AudioSeconds, &x.CostUSD)
	return x, err
}

func queryBreakdown(ctx context.Context, db DB, f Filter, d Dimension, limit int) ([]Row, error) {
	var b sqlb
	key := b.dim(d)
	sql := `SELECT ` + key + ` AS k, ` + rowSums + `
		FROM usage_events` + b.where(f) + `
		GROUP BY k ORDER BY 8 DESC, k LIMIT ` + strconv.Itoa(limit)
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, scanRow)
	if err != nil {
		return nil, err
	}
	var total float64
	for _, r := range out {
		total += r.CostUSD
	}
	for i := range out {
		if total > 0 {
			out[i].Share = out[i].CostUSD / total
		}
	}
	return out, nil
}

// queryRollup is the whole window as one Row, keyed "", for what a capped
// breakdown leaves out.
func queryRollup(ctx context.Context, db DB, f Filter) (Row, error) {
	var b sqlb
	rows, err := db.Query(ctx, `SELECT ''::text, `+rowSums+` FROM usage_events`+b.where(f), b.args...)
	if err != nil {
		return Row{}, err
	}
	return pgx.CollectExactlyOneRow(rows, scanRow)
}

// foldRest appends what the rows leave out of total as one OtherKey row, and
// shares every row against total rather than against the rows kept. It folds
// only when the breakdown was cut at limit: the total is a second query, and a
// call landing between the two would otherwise show as a phantom tail.
func foldRest(rows []Row, total Row, limit int) []Row {
	rest := total
	rest.Key = OtherKey
	for _, x := range rows {
		rest.Calls -= x.Calls
		rest.Unpriced -= x.Unpriced
		rest.Tokens -= x.Tokens
		rest.Cached -= x.Cached
		rest.Characters -= x.Characters
		rest.AudioSeconds -= x.AudioSeconds
		rest.CostUSD -= x.CostUSD
	}
	// Calls, not cost: integers subtract exactly, and a cut key can cost $0.
	if len(rows) >= limit && rest.Calls > 0 {
		rows = append(rows, rest)
	}
	for i := range rows {
		rows[i].Share = 0
		if total.CostUSD > 0 {
			rows[i].Share = rows[i].CostUSD / total.CostUSD
		}
	}
	return rows
}

// queryMovers sums each key over both windows in one pass and keeps the keys
// whose spend changed most, so a key that ranks low in either window is still
// compared with what it really spent in the other.
func queryMovers(ctx context.Context, db DB, cur, prev Filter, d Dimension, limit int) (now, before []Row, err error) {
	var b sqlb
	key := b.dim(d)
	in := func(w Filter) string {
		return "occurred_at >= " + b.arg(w.From) + " AND occurred_at < " + b.arg(w.To)
	}
	inCur, inPrev := in(cur), in(prev)
	span := cur
	if prev.From.Before(span.From) {
		span.From = prev.From
	}
	if prev.To.After(span.To) {
		span.To = prev.To
	}
	sql := `SELECT k, n, p FROM (
		SELECT ` + key + ` AS k,
			coalesce(sum(cost_usd) FILTER (WHERE ` + inCur + `), 0)::float8 AS n,
			coalesce(sum(cost_usd) FILTER (WHERE ` + inPrev + `), 0)::float8 AS p
		FROM usage_events` + b.where(span) + ` GROUP BY k) s
		ORDER BY abs(n - p) DESC, k LIMIT ` + strconv.Itoa(limit)
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, nil, err
	}
	pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]Row, error) {
		var x [2]Row
		err := r.Scan(&x[0].Key, &x[0].CostUSD, &x[1].CostUSD)
		x[1].Key = x[0].Key
		return x, err
	})
	if err != nil {
		return nil, nil, err
	}
	for _, x := range pairs {
		now, before = append(now, x[0]), append(before, x[1])
	}
	return now, before, nil
}

// Series is cost over time, one line per key, on a shared bucket axis.
type Series struct {
	Buckets []time.Time
	Keys    []string // biggest first; "other" last when folded
	Cost    map[string][]float64
	Unit    string // hour | day | week
}

// maxSeries is where keys fold into "other": past it a stacked bar stops being
// readable, and a ninth color would have to be invented.
const maxSeries = 7

// OtherKey is the folded remainder. Not a value the ledger can hold, since an
// empty key is rendered as "(none)".
const OtherKey = "other ⋯"

func bucketUnit(f Filter) string {
	switch span := f.To.Sub(f.From); {
	case span <= 72*time.Hour:
		return "hour"
	case span <= 120*24*time.Hour:
		return "day"
	default:
		return "week"
	}
}

func querySeries(ctx context.Context, db DB, f Filter, d Dimension) (Series, error) {
	s := Series{Unit: bucketUnit(f), Cost: map[string][]float64{}}
	var b sqlb
	// AT TIME ZONE turns the instant into local wall time, so a "day" is the
	// operator's day. The unit and zone are bound, never interpolated.
	bucket := "date_trunc(" + b.arg(s.Unit) + ", occurred_at AT TIME ZONE " + b.arg(f.Loc.String()) + ")"
	key := b.dim(d)
	sql := `SELECT ` + bucket + ` AS bk, ` + key + ` AS k, coalesce(sum(cost_usd), 0)::float8
		FROM usage_events` + b.where(f) + ` GROUP BY bk, k`
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return s, err
	}
	type pt struct {
		b    time.Time
		k    string
		cost float64
	}
	pts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pt, error) {
		var p pt
		err := r.Scan(&p.b, &p.k, &p.cost)
		return p, err
	})
	if err != nil {
		return s, err
	}

	totals := map[string]float64{}
	for _, p := range pts {
		totals[p.k] += p.cost
	}
	keys := make([]string, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if totals[keys[i]] != totals[keys[j]] {
			return totals[keys[i]] > totals[keys[j]]
		}
		return keys[i] < keys[j]
	})
	keep := map[string]bool{}
	for i, k := range keys {
		if i < maxSeries {
			keep[k] = true
			s.Keys = append(s.Keys, k)
		}
	}
	if len(keys) > maxSeries {
		s.Keys = append(s.Keys, OtherKey)
	}

	// Every bucket in the window is present, empty ones included: a gap in the
	// axis reads as missing data, a zero bar reads as no spend.
	start := wallTime(f.From.In(f.Loc))
	end := wallTime(f.To.In(f.Loc))
	index := map[time.Time]int{}
	for t := truncate(start, s.Unit); t.Before(end); t = step(t, s.Unit) {
		index[t] = len(s.Buckets)
		s.Buckets = append(s.Buckets, t)
	}
	for _, k := range s.Keys {
		s.Cost[k] = make([]float64, len(s.Buckets))
	}
	for _, p := range pts {
		i, ok := index[truncate(p.b, s.Unit)]
		if !ok {
			continue
		}
		k := p.k
		if !keep[k] {
			k = OtherKey
		}
		s.Cost[k][i] += p.cost
	}
	return s, nil
}

// wallTime drops the zone, matching what AT TIME ZONE returns.
func wallTime(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

func truncate(t time.Time, unit string) time.Time {
	t = t.UTC()
	switch unit {
	case "hour":
		return t.Truncate(time.Hour)
	case "week":
		// date_trunc('week') starts weeks on Monday, in both engines.
		d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
	default:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
}

func step(t time.Time, unit string) time.Time {
	switch unit {
	case "hour":
		return t.Add(time.Hour)
	case "week":
		return t.AddDate(0, 0, 7)
	default:
		return t.AddDate(0, 0, 1)
	}
}

// EntityStats summarises what one entity (a conversation, a document…) costs.
type EntityStats struct {
	Type                        string
	Count                       int64
	Total, Mean, P50, P90, Max  float64
	MeanCalls, MeanDurationSecs float64
}

// The mean is taken over entities AFTER summing each one: averaging rows would
// answer "what does a call cost", which for a voice session is dominated by
// hundreds of tiny STT flushes.
const entityCTE = `WITH e AS (
	SELECT tenant, entity_type, entity_id,
		sum(cost_usd)::float8 AS cost, count(*) AS calls,
		extract(epoch FROM max(occurred_at) - min(occurred_at))::float8 AS dur,
		min(occurred_at) AS started
	FROM usage_events %s AND coalesce(entity_id, '') <> ''
	GROUP BY tenant, entity_type, entity_id)`

func queryEntityStats(ctx context.Context, db DB, f Filter) ([]EntityStats, error) {
	var b sqlb
	sql := fmt.Sprintf(entityCTE, b.where(f)) + `
	SELECT entity_type, count(*), sum(cost), avg(cost),
		percentile_cont(0.5) WITHIN GROUP (ORDER BY cost)::float8,
		percentile_cont(0.9) WITHIN GROUP (ORDER BY cost)::float8,
		max(cost), avg(calls)::float8, avg(dur)::float8
	FROM e GROUP BY entity_type ORDER BY 3 DESC`
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (EntityStats, error) {
		var x EntityStats
		err := r.Scan(&x.Type, &x.Count, &x.Total, &x.Mean, &x.P50, &x.P90, &x.Max, &x.MeanCalls, &x.MeanDurationSecs)
		return x, err
	})
}

// Entity is one costly entity.
type Entity struct {
	Tenant, Type, ID string
	Cost             float64
	Calls            int64
	DurationSecs     float64
	Started          time.Time
}

func queryTopEntities(ctx context.Context, db DB, f Filter, limit int) ([]Entity, error) {
	var b sqlb
	sql := fmt.Sprintf(entityCTE, b.where(f)) + `
	SELECT tenant, entity_type, entity_id, cost, calls, dur, started
	FROM e ORDER BY cost DESC LIMIT ` + strconv.Itoa(limit)
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Entity, error) {
		var x Entity
		err := r.Scan(&x.Tenant, &x.Type, &x.ID, &x.Cost, &x.Calls, &x.DurationSecs, &x.Started)
		return x, err
	})
}

// ModelUsage is volume and cost per model, in the unit the model bills.
type ModelUsage struct {
	Model, Provider, Modality, Unit string
	Calls, Unpriced                 int64
	Volume, CostUSD                 float64
}

// unit is grouped, not reduced: a model can bill two ways (an STT model
// recorded in seconds and, rarely, in tokens), and folding them would report
// one volume in the wrong unit.
func queryModels(ctx context.Context, db DB, f Filter) ([]ModelUsage, error) {
	var b sqlb
	sql := `SELECT model, provider, max(modality), unit, count(*),
		coalesce(sum(CASE WHEN cost_known THEN 0 ELSE 1 END), 0)::int8,
		(CASE unit WHEN 'seconds' THEN sum(audio_seconds)
		           WHEN 'characters' THEN sum(characters)
		           ELSE sum(input_tokens + output_tokens) END)::float8,
		coalesce(sum(cost_usd), 0)::float8
		FROM usage_events` + b.where(f) + `
		GROUP BY model, provider, unit ORDER BY 8 DESC, 5 DESC`
	rows, err := db.Query(ctx, sql, b.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ModelUsage, error) {
		var x ModelUsage
		err := r.Scan(&x.Model, &x.Provider, &x.Modality, &x.Unit, &x.Calls, &x.Unpriced, &x.Volume, &x.CostUSD)
		return x, err
	})
}

// Options are the values each filter can take in the window, for the pickers.
type Options map[string][]string

var optionColumns = map[string]string{
	"tenant": "tenant", "module": "module", "feature": "feature", "provider": "provider",
	"model": "model", "modality": "modality", "entity_type": "entity_type",
}

func queryOptions(ctx context.Context, db DB, from, to time.Time) (Options, error) {
	out := Options{}
	for name, col := range optionColumns {
		rows, err := db.Query(ctx, `SELECT DISTINCT `+col+` FROM usage_events
			WHERE occurred_at >= $1 AND occurred_at < $2 AND coalesce(`+col+`, '') <> ''
			ORDER BY 1 LIMIT 300`, from, to)
		if err != nil {
			return nil, err
		}
		vals, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		out[name] = vals
	}
	rows, err := db.Query(ctx, `SELECT DISTINCT k FROM (
			SELECT jsonb_object_keys(attrs) AS k FROM usage_events
			WHERE attrs IS NOT NULL AND occurred_at >= $1 AND occurred_at < $2) s
		ORDER BY 1 LIMIT 100`, from, to)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out["attr"] = keys
	return out, nil
}
