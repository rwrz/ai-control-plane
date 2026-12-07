// Package console is the operator console: a read-only view of the ledger,
// served by the binary itself so reading spend needs no Grafana, no data-source
// agent and no second credential to the database.
//
// It is for the people who run the relay. Tenants are internal service
// accounts and never see it, so it reads across all of them and has a single
// operator login.
package console

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/csv"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rwrz/ai-control-plane/internal/pricing"
)

//go:embed templates/*.html static/*
var assets embed.FS

// queryTimeout bounds every page. A console query that runs away must not hold
// a connection the ledger writer needs.
const queryTimeout = 15 * time.Second

// Status is what the status page reports about the running instance.
type Status struct {
	Version       string
	SchemaVersion int
	Database      string
	RetentionDays int
	AuthMode      string
	Tenants       []string
	Providers     map[string]bool
	Targets       map[string]string
	PricingPath   string
	Started       time.Time
}

// Config builds a console.
type Config struct {
	DB       DB
	Prices   *pricing.Config
	Password string
	Location *time.Location
	Status   Status
	Log      *slog.Logger
	// Now is the clock; tests pin it. Nil means time.Now.
	Now func() time.Time
}

// Console serves the operator UI.
type Console struct {
	cfg   Config
	pages map[string]*template.Template
	log   *slog.Logger
}

// New builds the console. It refuses an empty password: the console shows
// every tenant's spend, and there is no deployment where that should be open.
func New(cfg Config) (*Console, error) {
	if cfg.Password == "" {
		return nil, errors.New("CONSOLE_PASSWORD is required to serve the console")
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	c := &Console{cfg: cfg, pages: map[string]*template.Template{}, log: cfg.Log.With("component", "console")}
	for _, page := range []string{"overview", "explore", "entities", "models", "status"} {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", page, err)
		}
		c.pages[page] = t
	}
	return c, nil
}

// Handler returns the console's routes behind authentication.
func (c *Console) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", c.overview)
	mux.HandleFunc("GET /explore", c.explore)
	mux.HandleFunc("GET /entities", c.entities)
	mux.HandleFunc("GET /models", c.models)
	mux.HandleFunc("GET /status", c.status)
	return c.secure(mux)
}

// secure is basic auth plus the headers a page showing money should carry.
// Basic auth rather than a session: there is one operator credential, the
// console is read-only (so there is nothing for CSRF to forge), and it is meant
// to sit behind TLS terminated by the proxy in front of it.
func (c *Console) secure(next http.Handler) http.Handler {
	wantUser, want := sha256.Sum256([]byte(consoleUser)), sha256.Sum256([]byte(c.cfg.Password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		// Hashing both sides makes the comparison constant-time regardless of
		// length, which subtle.ConstantTimeCompare alone is not.
		gotUser, got := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
		// Both compared before either is judged, so the time taken does not say
		// which one was wrong.
		match := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) & subtle.ConstantTimeCompare(got[:], want[:])
		if !ok || match != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="ai-control-plane console", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; style-src-attr 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// consoleUser is the one operator login, as the README and CONSOLE_PASSWORD's
// documentation name it.
const consoleUser = "admin"

// view is what every page template receives.
type view struct {
	Page    string
	Title   string
	F       Filter
	Range   string
	FromDay string
	ToDay   string
	Opts    Options
	Query   template.URL // the current filter, for links between pages
	By      string
	Err     string
	Data    any

	Now        time.Time // the clock this page was rendered at, in the console zone
	RangeLabel string    // the window, in words
	PrevLabel  string    // the window it is compared with, in words
	Active     int       // filters set besides the range
	Defaulted  bool      // the filter came from the saved default, not the URL
}

var rangePresets = []struct {
	Key   string
	Label string
	D     time.Duration
}{
	{"today", "Today", 0},
	{"24h", "24 h", 24 * time.Hour},
	{"7d", "7 days", 7 * 24 * time.Hour},
	{"30d", "30 days", 30 * 24 * time.Hour},
	{"90d", "90 days", 90 * 24 * time.Hour},
}

const defaultRange = "7d"

// parseFilter reads the filter bar. A custom range is whole local days, the
// "to" day included, because that is how a person reads "1 Dec – 7 Dec".
func (c *Console) parseFilter(r *http.Request) (view, error) {
	q := r.URL.Query()
	loc := c.cfg.Location
	now := c.now()
	v := view{F: Filter{Loc: loc}}
	if saved, ok := savedDefaults(r, q); ok {
		q, v.Defaulted = saved, true
	}
	f := &v.F

	var err error
	if v.Range, f.From, f.To, err = parseRange(q, now, loc); err != nil {
		return v, err
	}
	v.FromDay = f.From.In(loc).Format("2006-01-02")
	v.ToDay = f.To.Add(-time.Nanosecond).In(loc).Format("2006-01-02")

	f.Tenant, f.Module, f.Feature = q.Get("tenant"), q.Get("module"), q.Get("feature")
	f.Provider, f.Model, f.Modality = q.Get("provider"), q.Get("model"), q.Get("modality")
	f.EntityType, f.User = q.Get("entity_type"), q.Get("user")
	if k := q.Get("attr"); k != "" {
		if !attrKey.MatchString(k) {
			return v, fmt.Errorf("invalid attr key %q", k)
		}
		f.AttrKey, f.AttrValue = k, q.Get("attr_value")
	}

	v.By = q.Get("by")
	v.Query = viewQuery(q)
	v.Now = now.In(loc)
	v.RangeLabel, v.PrevLabel = rangeWords(v, now)
	v.Active = f.active()
	return v, nil
}

// viewQuery is the view as a query string, for links that keep it: only the
// keys that make up a view, so a link never carries format=csv along.
func viewQuery(q url.Values) template.URL {
	keep := url.Values{}
	for _, k := range append(filterKeys, "by") {
		if val := q.Get(k); val != "" {
			keep.Set(k, val)
		}
	}
	return template.URL(keep.Encode())
}

// active counts the filters set besides the window.
func (f Filter) active() int {
	n := 0
	for _, s := range []string{f.Tenant, f.Module, f.Feature, f.Provider, f.Model, f.Modality, f.EntityType, f.User, f.AttrKey} {
		if s != "" {
			n++
		}
	}
	return n
}

// load runs the filter parse and the option lookup every page needs.
func (c *Console) load(w http.ResponseWriter, r *http.Request, page, title string) (view, context.Context, context.CancelFunc, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	v, err := c.parseFilter(r)
	v.Page, v.Title = page, title
	if err != nil {
		v.Err = err.Error()
		c.render(w, v)
		cancel()
		return v, nil, nil, false
	}
	opts, err := queryOptions(ctx, c.cfg.DB, v.F.From, v.F.To)
	if err != nil {
		c.fail(w, v, "filter options", err)
		cancel()
		return v, nil, nil, false
	}
	v.Opts = opts
	return v, ctx, cancel, true
}

func (c *Console) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

func (c *Console) render(w http.ResponseWriter, v view) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.pages[v.Page].Execute(w, v); err != nil {
		c.log.Error("render", "page", v.Page, "err", err)
	}
}

// fail logs the cause and shows a generic message: the error text can carry
// SQL, which is for the log, not the page.
func (c *Console) fail(w http.ResponseWriter, v view, what string, err error) {
	c.log.Error("console query failed", "page", v.Page, "query", what, "err", err)
	v.Err = "Could not load " + what + ". The cause is in the server log."
	if errors.Is(err, context.DeadlineExceeded) {
		v.Err = "The query for " + what + " took longer than " + queryTimeout.String() + ". Narrow the range or the filters."
	}
	w.WriteHeader(http.StatusInternalServerError)
	c.render(w, v)
}

type overviewData struct {
	Pace     Pace
	PaceSVG  template.HTML
	LastHour float64
	Month    Month

	Totals     Totals
	Savings    CacheSavings
	Chart      template.HTML
	Legend     []LegendItem
	By         Dimension
	Dims       []Dimension
	SeriesUnit string
	Movers     []Mover
	Tail       []Call

	Tenants, Modules  []Row
	Providers, Models []Row
}

// tailSize is how many calls the live feed shows.
const tailSize = 14

func (c *Console) overview(w http.ResponseWriter, r *http.Request) {
	v, ctx, cancel, ok := c.load(w, r, "overview", "Overview")
	if !ok {
		return
	}
	defer cancel()
	by, err := ParseDimension(orDefault(v.By, "tenant"))
	if err != nil {
		by = dimensions[0]
	}
	now := c.now()
	d := overviewData{By: by, Dims: dimensions}

	// The meter ignores the range: it is always today, so it reads the same
	// whichever window the rest of the page is looking at.
	if d.Pace, err = queryPace(ctx, c.cfg.DB, v.F, now); err != nil {
		c.fail(w, v, "today's pace", err)
		return
	}
	d.PaceSVG = PaceChart(d.Pace)
	hour := v.F
	hour.From, hour.To = now.Add(-time.Hour), now
	lastHour, err := queryTotals(ctx, c.cfg.DB, hour)
	if err != nil {
		c.fail(w, v, "last hour", err)
		return
	}
	d.LastHour = lastHour.CostUSD
	month := v.F
	month.From, month.To = startOfMonth(now, v.F.Loc), now
	mtd, err := queryTotals(ctx, c.cfg.DB, month)
	if err != nil {
		c.fail(w, v, "month to date", err)
		return
	}
	d.Month = projectMonth(mtd.CostUSD, d.Pace.TypicalDay, now, v.F.Loc)

	if d.Totals, err = queryTotals(ctx, c.cfg.DB, v.F); err != nil {
		c.fail(w, v, "totals", err)
		return
	}
	if d.Savings, err = queryCacheSavings(ctx, c.cfg.DB, v.F, c.cfg.Prices, now); err != nil {
		c.fail(w, v, "cache savings", err)
		return
	}
	s, err := querySeries(ctx, c.cfg.DB, v.F, by)
	if err != nil {
		c.fail(w, v, "spend over time", err)
		return
	}
	d.Chart, d.Legend = StackedBars(s)
	d.SeriesUnit = s.Unit

	curW, prevW := moverWindows(v, now)
	cur, prev, err := queryMovers(ctx, c.cfg.DB, curW, prevW, by, moverScope)
	if err != nil {
		c.fail(w, v, "what moved", err)
		return
	}
	d.Movers = movers(cur, prev)
	if d.Tail, err = queryTail(ctx, c.cfg.DB, v.F, now, tailSize); err != nil {
		c.fail(w, v, "latest calls", err)
		return
	}

	for _, part := range []struct {
		dim string
		dst *[]Row
	}{{"tenant", &d.Tenants}, {"module", &d.Modules}, {"provider", &d.Providers}, {"model", &d.Models}} {
		dim, _ := ParseDimension(part.dim)
		if *part.dst, err = queryBreakdown(ctx, c.cfg.DB, v.F, dim, 6); err != nil {
			c.fail(w, v, part.dim+" breakdown", err)
			return
		}
	}
	v.Data = d
	c.render(w, v)
}

// moverScope is how many keys the comparison reads. They come ranked by how
// much their spend changed, so the keys left out moved less than any kept.
const moverScope = 200

func startOfMonth(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, loc)
}

type exploreData struct {
	By     Dimension
	Dims   []Dimension
	Rows   []Row
	Total  Row
	Chart  template.HTML
	Legend []LegendItem
}

// exploreLimit caps the table. Past it the long tail is noise on a screen; the
// table and the CSV fold it into one "other" row, so the total and the shares
// still cover the whole window.
const exploreLimit = 500

func (c *Console) explore(w http.ResponseWriter, r *http.Request) {
	v, ctx, cancel, ok := c.load(w, r, "explore", "Explore")
	if !ok {
		return
	}
	defer cancel()
	by, err := ParseDimension(orDefault(v.By, "module"))
	if err != nil {
		v.Err = err.Error()
		c.render(w, v)
		return
	}
	d := exploreData{By: by, Dims: dimensions}
	if d.Rows, err = queryBreakdown(ctx, c.cfg.DB, v.F, by, exploreLimit); err != nil {
		c.fail(w, v, "breakdown", err)
		return
	}
	if d.Total, err = queryRollup(ctx, c.cfg.DB, v.F); err != nil {
		c.fail(w, v, "total", err)
		return
	}
	d.Rows = foldRest(d.Rows, d.Total, exploreLimit)
	if r.URL.Query().Get("format") == "csv" {
		writeCSV(w, by, d.Rows)
		return
	}
	s, err := querySeries(ctx, c.cfg.DB, v.F, by)
	if err != nil {
		c.fail(w, v, "cost over time", err)
		return
	}
	d.Chart, d.Legend = StackedBars(s)
	v.Data = d
	c.render(w, v)
}

func writeCSV(w http.ResponseWriter, by Dimension, rows []Row) {
	name := strings.NewReplacer(":", "-").Replace(by.Name)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="usage-by-`+name+`.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{by.Name, "calls", "unpriced_calls", "tokens", "cached_input_tokens", "characters", "audio_seconds", "cost_usd"})
	for _, x := range rows {
		_ = cw.Write([]string{
			csvSafe(x.Key), strconv.FormatInt(x.Calls, 10), strconv.FormatInt(x.Unpriced, 10),
			strconv.FormatInt(x.Tokens, 10), strconv.FormatInt(x.Cached, 10), strconv.FormatInt(x.Characters, 10),
			strconv.FormatFloat(x.AudioSeconds, 'f', 1, 64), strconv.FormatFloat(x.CostUSD, 'f', 6, 64),
		})
	}
	cw.Flush()
}

// csvSafe defuses spreadsheet formula injection: keys come from callers, and a
// feature named "=HYPERLINK(…)" would otherwise run when the export is opened.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

type entitiesData struct {
	Stats []EntityStats
	Top   []Entity
}

func (c *Console) entities(w http.ResponseWriter, r *http.Request) {
	v, ctx, cancel, ok := c.load(w, r, "entities", "Entities")
	if !ok {
		return
	}
	defer cancel()
	var d entitiesData
	var err error
	if d.Stats, err = queryEntityStats(ctx, c.cfg.DB, v.F); err != nil {
		c.fail(w, v, "entity statistics", err)
		return
	}
	if d.Top, err = queryTopEntities(ctx, c.cfg.DB, v.F, 25); err != nil {
		c.fail(w, v, "top entities", err)
		return
	}
	v.Data = d
	c.render(w, v)
}

type modelsData struct {
	Usage    []ModelUsage
	Unpriced []ModelUsage
	Prices   []PriceRow
}

func (c *Console) models(w http.ResponseWriter, r *http.Request) {
	v, ctx, cancel, ok := c.load(w, r, "models", "Models & prices")
	if !ok {
		return
	}
	defer cancel()
	var d modelsData
	var err error
	if d.Usage, err = queryModels(ctx, c.cfg.DB, v.F); err != nil {
		c.fail(w, v, "model usage", err)
		return
	}
	for _, m := range d.Usage {
		if m.Unpriced > 0 {
			d.Unpriced = append(d.Unpriced, m)
		}
	}
	d.Prices = priceRows(c.cfg.Prices, c.now())
	v.Data = d
	c.render(w, v)
}

func (c *Console) status(w http.ResponseWriter, r *http.Request) {
	v := view{Page: "status", Title: "Status", Data: c.cfg.Status}
	v.Range = defaultRange
	c.render(w, v)
}

// PriceRow is one model's rate as it stands now, plus what is scheduled.
type PriceRow struct {
	Model     string
	Rate      string
	Since     string
	Scheduled []string
}

func priceRows(p *pricing.Config, now time.Time) []PriceRow {
	if p == nil {
		return nil
	}
	out := make([]PriceRow, 0, len(p.Models))
	for name, m := range p.Models {
		row := PriceRow{Model: name, Rate: describeRate(m)}
		for _, ch := range m.Changes {
			if ch.From.After(now) {
				row.Scheduled = append(row.Scheduled, ch.From.Format("2006-01-02")+": "+describeRate(ch.ModelPrice))
				continue
			}
			row.Rate, row.Since = describeRate(ch.ModelPrice), ch.From.Format("2006-01-02")
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

func describeRate(m pricing.ModelPrice) string {
	var parts []string
	add := func(v float64, unit string) {
		if v > 0 {
			parts = append(parts, "$"+strconv.FormatFloat(v, 'f', -1, 64)+" "+unit)
		}
	}
	add(m.InputPerMtok, "in/Mtok")
	add(m.CachedInputPerMtok, "cached/Mtok")
	add(m.CacheWritePerMtok, "cache write/Mtok")
	add(m.CacheWrite1hPerMtok, "1h cache write/Mtok")
	add(m.OutputPerMtok, "out/Mtok")
	add(m.PerCharacter, "/char")
	add(m.Per1kCharacters, "/1k chars")
	add(m.PerAudioSecond, "/s")
	add(m.PerAudioMinute, "/min")
	add(m.PerAudioHour, "/h")
	if len(parts) == 0 {
		return "free"
	}
	return strings.Join(parts, " · ")
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// keyLabel names the empty key: it is usage that arrived without that
// attribution, which is worth seeing rather than hiding.
func keyLabel(k string) string {
	if k == "" {
		return "(none)"
	}
	return k
}

func money(v float64) string {
	switch a := math.Abs(v); {
	case a == 0:
		return "$0"
	case a < 0.0001:
		// A real call too cheap for four decimals is not free; "$0.0000" says it is.
		return "<$0.0001"
	case a < 0.01:
		return "$" + strconv.FormatFloat(v, 'f', 4, 64)
	case a < 1000:
		return "$" + strconv.FormatFloat(v, 'f', 2, 64)
	default:
		return "$" + group(strconv.FormatFloat(v, 'f', 0, 64))
	}
}

func count(v int64) string { return group(strconv.FormatInt(v, 10)) }

// compact abbreviates large volumes so table columns stay narrow.
func compact(v float64) string {
	switch a := math.Abs(v); {
	case a >= 1e9:
		return strconv.FormatFloat(v/1e9, 'f', 1, 64) + "B"
	case a >= 1e6:
		return strconv.FormatFloat(v/1e6, 'f', 1, 64) + "M"
	case a >= 1e4:
		return strconv.FormatFloat(v/1e3, 'f', 1, 64) + "k"
	default:
		return group(strconv.FormatFloat(v, 'f', 0, 64))
	}
}

func group(s string) string {
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func duration(secs float64) string {
	d := time.Duration(secs * float64(time.Second)).Round(time.Second)
	switch {
	case d < time.Minute:
		return d.String()
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

var funcs = template.FuncMap{
	"money":    money,
	"count":    count,
	"compact":  compact,
	"duration": duration,
	"label":    keyLabel,
	"pct": func(v float64) string {
		if v < 0 {
			return "—"
		}
		return strconv.FormatFloat(v*100, 'f', 1, 64) + "%"
	},
	"presets": func() any { return rangePresets },
	"sortedKeys": func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	},
	// q links to a page carrying the current filter plus one override, so
	// a click on a row drills down instead of losing the context.
	"q": func(q template.URL, kv ...string) template.URL {
		vals, _ := url.ParseQuery(string(q))
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == "" {
				vals.Del(kv[i])
			} else {
				vals.Set(kv[i], kv[i+1])
			}
		}
		return template.URL(vals.Encode())
	},
	"filterKey": func(d Dimension) string { return d.Name },
	"f64":       func(v int64) float64 { return float64(v) },
	"list":      func(v ...string) []string { return v },
	"local":     func(t time.Time, loc *time.Location) string { return t.In(loc).Format("02 Jan 15:04") },
	"dict": func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
	"lower":    strings.ToLower,
	"otherKey": func() string { return OtherKey },
	"delta":    signedPercent,
	"trend":    trend,
	"change":   signedMoney,
	"volume":   callVolume,
	"ago":      ago,
	"clock":    func(t time.Time, loc *time.Location) string { return t.In(loc).Format("15:04:05") },
	"isAttr":   func(d Dimension) bool { return d.attr != "" },
	"attrName": func(d Dimension) string { return d.attr },
	"bar": func(share float64) string {
		return strconv.FormatFloat(math.Max(share*100, 0.5), 'f', 1, 64)
	},
}

// rangeWords names the window and the one it is compared with.
func rangeWords(v view, now time.Time) (string, string) {
	switch v.Range {
	case "today":
		return "Today", "yesterday by this time"
	case "custom":
		from, to := v.F.From.In(v.F.Loc), v.F.To.Add(-time.Nanosecond).In(v.F.Loc)
		days := int(math.Round(v.F.To.Sub(v.F.From).Hours() / 24))
		label := from.Format("2 Jan") + " to " + to.Format("2 Jan 2006")
		if from.Format("2006-01-02") == to.Format("2006-01-02") {
			label = from.Format("2 Jan 2006")
		}
		if v.F.To.After(now) && now.After(v.F.From) {
			return label, "the " + spanWords(now.Sub(v.F.From)) + " before " + from.Format("2 Jan") + ", as long as the range has run"
		}
		return label, fmt.Sprintf("the %d days before", max(days, 1))
	}
	for _, p := range rangePresets {
		if p.Key == v.Range {
			long := "Last " + p.Label
			if p.Key == "24h" {
				long = "Last 24 hours"
			}
			return long, "the " + strings.TrimPrefix(strings.ToLower(long), "last ") + " before"
		}
	}
	return "", ""
}

// moverWindows are the two windows "What moved" compares. The current one
// stops at now: a range ending later is only partly over, and its part against
// a whole window would read as a fall. Today compares with the same hours of
// yesterday on the console's clock, so a DST change does not move "this time
// yesterday" by an hour; any other window with as much time just before it.
func moverWindows(v view, now time.Time) (cur, prev Filter) {
	cur = v.F
	if cur.To.After(now) {
		cur.To = now
	}
	if cur.To.Before(cur.From) {
		cur.To = cur.From
	}
	if v.Range == "today" {
		prev = cur
		prev.From = cur.From.In(cur.Loc).AddDate(0, 0, -1)
		prev.To = cur.To.In(cur.Loc).AddDate(0, 0, -1)
		return cur, prev
	}
	return cur, previous(cur)
}

// spanWords writes a length of time as a person reads one: "1 day 15 h 30 min".
func spanWords(d time.Duration) string {
	d = d.Round(time.Minute)
	days, h, m := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour), int(d%time.Hour/time.Minute)
	var parts []string
	switch {
	case days == 1:
		parts = append(parts, "1 day")
	case days > 1:
		parts = append(parts, strconv.Itoa(days)+" days")
	}
	if h > 0 {
		parts = append(parts, strconv.Itoa(h)+" h")
	}
	if m > 0 {
		parts = append(parts, strconv.Itoa(m)+" min")
	}
	return strings.Join(parts, " ")
}

// signedPercent writes a change as "+23%" or "−12%", and "new" when there was
// nothing to compare with.
func signedPercent(v float64) string {
	if math.IsNaN(v) {
		return "new"
	}
	// The same bound as trend, so the number never contradicts its arrow.
	if math.Abs(v) <= 0.005 {
		return "no change"
	}
	s := strconv.FormatFloat(math.Abs(v)*100, 'f', 0, 64) + "%"
	if v < 0 {
		return "−" + s
	}
	return "+" + s
}

func signedMoney(v float64) string {
	if v < 0 {
		return "−" + money(-v)
	}
	return "+" + money(v)
}

// trend is a CSS class for a change. Up is not "bad": more spend can be more
// customers. It only says which way, and the page colors both the same.
func trend(v float64) string {
	switch {
	case math.IsNaN(v), v > 0.005:
		return "up"
	case v < -0.005:
		return "down"
	default:
		return "flat"
	}
}

// callVolume is one call's size in the unit it billed in.
func callVolume(c Call) string {
	switch c.Unit {
	case "seconds":
		return strconv.FormatFloat(c.AudioSeconds, 'f', 1, 64) + " s audio"
	case "characters":
		return count(c.Characters) + " chars"
	default:
		return compact(float64(c.Tokens)) + " tokens"
	}
}

func ago(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < 5*time.Second:
		return "just now"
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + " s ago"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min ago"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h ago"
	default:
		return t.Format("2 Jan")
	}
}

// filterKeys are the URL parameters that make up a view, "by" aside.
var filterKeys = []string{"range", "from", "to", "tenant", "module", "feature", "provider", "model", "modality", "entity_type", "user", "attr", "attr_value"}

// DefaultsCookie holds the operator's saved view, written by the page's
// "Save as my default". A cookie rather than browser storage so the server
// applies it while rendering: no flash of the unfiltered page, no redirect.
const DefaultsCookie = "aicp_view"

// savedDefaults returns the saved view when the URL names none. A URL that
// says anything about the view wins outright, so a shared link shows what its
// sender saw, and "Clear filters" (which keeps the range) really clears them.
func savedDefaults(r *http.Request, q url.Values) (url.Values, bool) {
	for _, k := range append(filterKeys, "by") {
		if q.Has(k) {
			return nil, false
		}
	}
	ck, err := r.Cookie(DefaultsCookie)
	if err != nil {
		return nil, false
	}
	raw, err := url.QueryUnescape(ck.Value)
	if err != nil {
		return nil, false
	}
	saved, err := url.ParseQuery(raw)
	if err != nil {
		return nil, false
	}
	out := url.Values{}
	for _, k := range append(filterKeys, "by") {
		if v := saved.Get(k); v != "" {
			out.Set(k, v)
		}
	}
	// Anything else on the request (format=csv) still applies.
	for k, vs := range q {
		out[k] = vs
	}
	return out, len(out) > 0
}

// parseRange reads the window: a preset, or whole local days from "from" to
// "to" inclusive. Dates win over a preset, since they are what was typed last.
func parseRange(q url.Values, now time.Time, loc *time.Location) (string, time.Time, time.Time, error) {
	if q.Get("from") == "" && q.Get("to") == "" {
		return presetRange(q.Get("range"), now, loc)
	}
	from, err := time.ParseInLocation("2006-01-02", q.Get("from"), loc)
	if err != nil {
		return "custom", from, from, errors.New("from must be a date, e.g. 2026-12-01")
	}
	to := now.In(loc)
	if q.Get("to") != "" {
		day, err := time.ParseInLocation("2006-01-02", q.Get("to"), loc)
		if err != nil {
			return "custom", from, from, errors.New("to must be a date, e.g. 2026-12-07")
		}
		to = day.AddDate(0, 0, 1)
	}
	if !to.After(from) {
		return "custom", from, from, errors.New("the range ends before it starts")
	}
	return "custom", from, to, nil
}

func presetRange(key string, now time.Time, loc *time.Location) (string, time.Time, time.Time, error) {
	for _, p := range rangePresets {
		if p.Key != key {
			continue
		}
		// "Today" is the local calendar day so far, which is what the meter
		// shows; a 0 duration marks it.
		if p.D == 0 {
			return key, localMidnight(now, loc), now, nil
		}
		return key, now.Add(-p.D), now, nil
	}
	return presetRange(defaultRange, now, loc)
}
