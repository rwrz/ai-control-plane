package console

import (
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"sort"
	"strings"
	"time"
)

// seriesSlots are the categorical colors a chart may use, in the validated
// order. Slot 4, yellow, is left out: it sits next to the amber that means
// "now" on this console, and a series must never read as the live marker.
// maxSeries (7) keeps a chart within them, so a color is never invented.
var seriesSlots = []string{"s1", "s2", "s3", "s5", "s6", "s7", "s8"}

// LegendItem pairs a key with its color slot.
type LegendItem struct {
	Key   string
	Label string
	Slot  string // CSS class: s1…s8, or so for "other"
	Total float64
}

// colorSlots assigns colors alphabetically rather than by rank, so a key keeps
// its color when a filter changes which keys are biggest.
func colorSlots(keys []string) map[string]string {
	named := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != OtherKey {
			named = append(named, k)
		}
	}
	sort.Strings(named)
	out := map[string]string{OtherKey: "so"}
	for i, k := range named {
		out[k] = seriesSlots[i%len(seriesSlots)]
	}
	return out
}

// StackedBars renders a cost-over-time chart as inline SVG. Server-side so the
// console needs no charting library and works with scripts off; a small script
// only adds the tooltip.
// Two drawings are sent, one shaped for a wide screen and one for a phone,
// and CSS shows one: an SVG scales its text with its width, so a single wide
// drawing shrunk to a phone has unreadable labels and squat bars.
func StackedBars(s Series) (template.HTML, []LegendItem) {
	colors := colorSlots(s.Keys)
	legend := make([]LegendItem, 0, len(s.Keys))
	for _, k := range s.Keys {
		var t float64
		for _, v := range s.Cost[k] {
			t += v
		}
		legend = append(legend, LegendItem{Key: k, Label: keyLabel(k), Slot: colors[k], Total: t})
	}
	wide := stackedSVG(s, colors, frame{w: 960, h: 260, maxXLabels: 12, class: "wide"})
	narrow := stackedSVG(s, colors, frame{w: 400, h: 280, maxXLabels: 4, class: "narrow"})
	return template.HTML(wide + narrow), legend
}

// frame is the size and label density of one drawing.
type frame struct {
	w, h       float64
	maxXLabels int
	class      string
}

func stackedSVG(s Series, colors map[string]string, fr frame) string {
	const (
		left, right       = 64.0, 8.0
		top, bottom       = 10.0, 26.0
		gap               = 2.0
		maxBarW           = 28.0
		emptyChartMessage = "No spend in this window"
	)
	w, h, maxXLabels := fr.w, fr.h, fr.maxXLabels
	plotW, plotH := w-left-right, h-top-bottom

	n := len(s.Buckets)
	stack := make([]float64, n)
	for _, k := range s.Keys {
		for i, v := range s.Cost[k] {
			stack[i] += v
		}
	}
	peak := 0.0
	for _, v := range stack {
		peak = math.Max(peak, v)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="chart %s" viewBox="0 0 %.0f %.0f" role="img" aria-label="Spend over time">`, fr.class, w, h)
	if n == 0 || peak == 0 {
		fmt.Fprintf(&b, `<text class="axis" x="%.0f" y="%.0f" text-anchor="middle">%s</text></svg>`, w/2, h/2, emptyChartMessage)
		return b.String()
	}

	ticks := niceTicks(peak, 4)
	ymax := ticks[len(ticks)-1]
	// No fused multiply-add: see PaceChart.
	y := func(v float64) float64 { return top + plotH - float64(v/ymax*plotH) }
	for _, t := range ticks {
		fmt.Fprintf(&b, `<line class="grid" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, left, w-right, y(t), y(t))
		fmt.Fprintf(&b, `<text class="axis" x="%.1f" y="%.1f" text-anchor="end" dy="0.32em">%s</text>`, left-8, y(t), money(t))
	}

	band := plotW / float64(n)
	barW := math.Min(maxBarW, band*0.72)
	labelEvery := int(math.Ceil(float64(n) / float64(maxXLabels)))
	for i, bucket := range s.Buckets {
		cx := left + float64(band*(float64(i)+0.5))
		base := 0.0
		type tipLine struct {
			Label string `json:"l"`
			Value string `json:"v"`
			Slot  string `json:"s"`
		}
		var tip []tipLine
		for _, k := range s.Keys {
			v := s.Cost[k][i]
			if v <= 0 {
				continue
			}
			y0, y1 := y(base), y(base+v)
			hgt := y0 - y1
			// The gap is carved out of each segment's top so stacked fills read
			// as separate marks without shifting the total's height.
			if hgt > gap+0.5 {
				hgt -= gap
			}
			fmt.Fprintf(&b, `<rect class="%s" x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="1.5"/>`,
				colors[k], cx-barW/2, y1+(y0-y1-hgt), barW, hgt)
			base += v
			tip = append(tip, tipLine{keyLabel(k), money(v), colors[k]})
		}
		// Reverse so the tooltip lists segments top-down, as they are stacked.
		for l, r := 0, len(tip)-1; l < r; l, r = l+1, r-1 {
			tip[l], tip[r] = tip[r], tip[l]
		}
		data, _ := json.Marshal(map[string]any{"t": bucketLabel(bucket, s.Unit, true), "sum": money(stack[i]), "rows": tip})
		// The hit area is the whole column, not the bar: thin and short bars
		// would otherwise be nearly impossible to hover.
		fmt.Fprintf(&b, `<rect class="hit" x="%.1f" y="%.1f" width="%.1f" height="%.1f" data-tip="%s"/>`,
			left+float64(band*float64(i)), top, band, plotH, template.HTMLEscapeString(string(data)))
		if i%labelEvery == 0 {
			// Every other label is minor: a phone drops those, since the
			// enlarged text would otherwise collide.
			class := "axis"
			if (i/labelEvery)%2 == 1 {
				class = "axis minor"
			}
			fmt.Fprintf(&b, `<text class="%s" x="%.1f" y="%.1f" text-anchor="middle">%s</text>`,
				class, cx, h-8, bucketLabel(bucket, s.Unit, false))
		}
	}
	fmt.Fprintf(&b, `<line class="baseline" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, left, w-right, y(0), y(0))
	b.WriteString(`</svg>`)
	return b.String()
}

func bucketLabel(t time.Time, unit string, long bool) string {
	switch {
	case unit == "hour" && long:
		return t.Format("Mon 02 Jan 15:00")
	case unit == "hour":
		return t.Format("15h")
	case unit == "week" && long:
		return "week of " + t.Format("02 Jan 2006")
	case long:
		return t.Format("Mon 02 Jan 2006")
	default:
		return t.Format("02 Jan")
	}
}

// niceTicks returns count+1 round values from 0 covering max.
func niceTicks(max float64, count int) []float64 {
	raw := max / float64(count)
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	var stepV float64
	for _, m := range []float64{1, 2, 2.5, 5, 10} {
		if stepV = m * mag; stepV >= raw {
			break
		}
	}
	out := make([]float64, 0, count+1)
	for v := 0.0; v < max+stepV*0.999; v += stepV {
		out = append(out, v)
	}
	return out
}

// PaceChart draws today's cumulative spend over yesterday's and a typical
// day's, across the 24 hours of the local day.
func PaceChart(p Pace) template.HTML {
	const (
		w, h        = 640.0, 220.0
		left, right = 64.0, 76.0
		// Room under $0 for the hour labels: on a phone both grow to 18px.
		top, bottom  = 12.0, 34.0
		plotW, plotH = w - left - right, h - top - bottom
	)
	peak := math.Max(p.TodaySoFar, math.Max(lastOf(p.Yesterday), lastOf(p.Typical)))
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="chart pace" viewBox="0 0 %.0f %.0f" role="img" aria-label="Spend today against yesterday and a typical day">`, w, h)
	if peak == 0 {
		fmt.Fprintf(&b, `<text class="axis" x="%.0f" y="%.0f" text-anchor="middle">Nothing spent in the last %d days</text></svg>`, w/2, h/2, typicalDays+1)
		return template.HTML(b.String())
	}
	ticks := niceTicks(peak, 3)
	ymax := ticks[len(ticks)-1]
	// The float64() conversions stop arm64 fusing a multiply-add, which rounds
	// differently from amd64 and moves a coordinate one tenth on .x5 values.
	x := func(hour float64) float64 { return left + float64(hour/24*plotW) }
	y := func(v float64) float64 { return top + plotH - float64(v/ymax*plotH) }
	for _, t := range ticks {
		fmt.Fprintf(&b, `<line class="grid" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, left, w-right, y(t), y(t))
		fmt.Fprintf(&b, `<text class="axis" x="%.1f" y="%.1f" text-anchor="end" dy="0.32em">%s</text>`, left-8, y(t), money(t))
	}
	for hr := 0; hr <= 24; hr += 6 {
		fmt.Fprintf(&b, `<text class="axis" x="%.1f" y="%.1f" text-anchor="middle">%02d:00</text>`, x(float64(hr)), h-6, hr%24)
	}
	path := func(curve []float64, lastX float64) string {
		var s strings.Builder
		for i, v := range curve {
			hx := float64(i)
			if i == len(curve)-1 && lastX >= 0 {
				hx = lastX
			}
			cmd := "L"
			if i == 0 {
				cmd = "M"
			}
			fmt.Fprintf(&s, "%s%.1f %.1f ", cmd, x(hx), y(v))
		}
		return s.String()
	}
	nowH := float64(p.Now.Hour()) + float64(p.Now.Minute())/60
	fmt.Fprintf(&b, `<line class="now" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, x(nowH), x(nowH), top, top+plotH)
	fmt.Fprintf(&b, `<path class="typical" d="%s"/>`, path(p.Typical, -1))
	fmt.Fprintf(&b, `<path class="yesterday" d="%s"/>`, path(p.Yesterday, -1))
	fmt.Fprintf(&b, `<path class="today" d="%s"/>`, path(p.Today, nowH))
	fmt.Fprintf(&b, `<circle class="today-dot" cx="%.1f" cy="%.1f" r="4.5"/>`, x(nowH), y(p.TodaySoFar))

	// Direct labels at the line ends, nudged apart when they would overlap.
	yl, tl := y(lastOf(p.Yesterday)), y(lastOf(p.Typical))
	if math.Abs(yl-tl) < 14 {
		if yl < tl {
			yl, tl = (yl+tl)/2-7, (yl+tl)/2+7
		} else {
			yl, tl = (yl+tl)/2+7, (yl+tl)/2-7
		}
	}
	fmt.Fprintf(&b, `<text class="endlabel" x="%.1f" y="%.1f" dy="0.32em">yesterday</text>`, w-right+6, yl)
	fmt.Fprintf(&b, `<text class="endlabel" x="%.1f" y="%.1f" dy="0.32em">typical</text>`, w-right+6, tl)

	for hr := 0; hr < 24; hr++ {
		rows := []map[string]string{
			{"l": "typical", "v": money(p.Typical[hr+1]), "s": "typ"},
			{"l": "yesterday", "v": money(p.Yesterday[hr+1]), "s": "yst"},
		}
		if hr <= p.Now.Hour() {
			rows = append([]map[string]string{{"l": "today", "v": money(p.Today[hr+1]), "s": "tdy"}}, rows...)
		}
		data, _ := json.Marshal(map[string]any{"t": fmt.Sprintf("by %02d:00", hr+1), "rows": rows})
		fmt.Fprintf(&b, `<rect class="hit" x="%.1f" y="%.1f" width="%.1f" height="%.1f" data-tip="%s"/>`,
			x(float64(hr)), top, plotW/24, plotH, template.HTMLEscapeString(string(data)))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

func lastOf(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	return xs[len(xs)-1]
}
