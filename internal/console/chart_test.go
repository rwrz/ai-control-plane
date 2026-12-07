package console

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The chart geometry is pinned by golden files: a coordinate that moves is
// only "wrong" against a drawing someone looked at, so the files were checked
// by eye (rendered with the console's CSS) before they were accepted.
// Regenerate with `go test ./internal/console/ -run Golden -update`, and look
// at the result again before committing it.
var update = flag.Bool("update", false, "rewrite the golden files in testdata")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got != string(want) {
		t.Errorf("%s changed; if the new drawing is right, look at it and rerun with -update.\ngot:  %s", name, got)
	}
}

// goldenPair stores the wide and the narrow drawing as separate files, so
// each one opens on its own.
func goldenPair(t *testing.T, name, got string) {
	t.Helper()
	parts := strings.SplitAfter(got, "</svg>")
	if len(parts) != 3 || parts[2] != "" {
		t.Fatalf("want exactly two drawings, got %d parts", len(parts))
	}
	golden(t, name+"-wide.svg", parts[0])
	golden(t, name+"-narrow.svg", parts[1])
}

func TestStackedBarsGolden(t *testing.T) {
	t.Run("hourly", func(t *testing.T) {
		start := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
		var buckets []time.Time
		for h := 0; h < 24; h++ {
			buckets = append(buckets, start.Add(time.Duration(h)*time.Hour))
		}
		// Small values on purpose: 0.07 is a segment between 1.5 and 2.5 px
		// tall, where the gap between stacked fills is not carved; 0.03 is
		// thinner still; zeros draw nothing.
		s := Series{
			Unit:    "hour",
			Buckets: buckets,
			Keys:    []string{"hubbly", "monorepo", "frontend", OtherKey},
			Cost: map[string][]float64{
				"hubbly":   {0, 0, 0, 0, 0, 0, 0, 0, 0.5, 1.25, 2, 2.5, 3, 2.75, 2.5, 3.5, 2, 1.75, 1.5, 1, 0.75, 0.5, 0, 0},
				"monorepo": {0.07, 0, 0.07, 0, 0.07, 0, 0.07, 0, 0.07, 0, 0.07, 0, 0.07, 0, 1.2, 0, 0.07, 0, 0.07, 0, 0.07, 0, 0.07, 0},
				"frontend": {0, 0, 0, 0, 0, 0, 0, 0.03, 0.03, 0.4, 0.6, 0.8, 0.5, 0.3, 0.2, 0.6, 0.4, 0.2, 0, 0, 0, 0.03, 0, 0},
				OtherKey:   {0.1, 0, 0, 0, 0, 0, 0.2, 0.3, 0.4, 0.5, 0.5, 0.4, 0.3, 0.5, 0.6, 0.7, 0.5, 0.3, 0.2, 0.1, 0.1, 0, 0, 0.05},
			},
		}
		svg, _ := StackedBars(s)
		goldenPair(t, "stacked-hourly", string(svg))
	})
	t.Run("daily", func(t *testing.T) {
		start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
		var buckets []time.Time
		for d := 0; d < 8; d++ {
			buckets = append(buckets, start.AddDate(0, 0, d))
		}
		s := Series{
			Unit:    "day",
			Buckets: buckets,
			Keys:    []string{"assistant", "backend", "web", OtherKey},
			Cost: map[string][]float64{
				"assistant": {12, 14.5, 9, 0, 16, 18.25, 11, 7},
				"backend":   {4, 3.5, 5, 0.2, 6, 2, 4.5, 3},
				"web":       {1, 0, 2.5, 0, 1.5, 3, 0.5, 1},
				OtherKey:    {0.5, 0.75, 1, 0, 0.25, 1.5, 0.5, 0.25},
			},
		}
		svg, _ := StackedBars(s)
		goldenPair(t, "stacked-daily", string(svg))
	})
}

// cumulate turns per-hour spend into the cumulative curve Pace carries.
func cumulate(perHour []float64) []float64 {
	out := make([]float64, len(perHour)+1)
	for i, v := range perHour {
		out[i+1] = out[i] + v
	}
	return out
}

func TestPaceChartGolden(t *testing.T) {
	// Multiples of 1/8, so the sums are exact and yesterday and the typical
	// day end on the very same value: the end labels must still be pushed
	// apart instead of printed over each other.
	yesterday := cumulate([]float64{0, 0, 0, 0, 0, 0, 0.25, 0.5, 0.75, 1, 1.25, 1, 0.875, 0.75, 1, 1.125, 1, 0.875, 0.75, 0.5, 0.375, 0.25, 0.125, 0.125})
	typical := cumulate([]float64{0.125, 0, 0, 0, 0, 0.125, 0.25, 0.5, 0.875, 1, 1, 1, 1, 1, 1, 1, 0.875, 0.75, 0.625, 0.5, 0.25, 0.25, 0.125, 0.25})
	if yesterday[24] != typical[24] {
		t.Fatalf("fixture: yesterday ends at %v, typical at %v", yesterday[24], typical[24])
	}
	today := cumulate([]float64{0, 0, 0, 0, 0, 0, 0.5, 0.75, 1, 1.5, 1.75, 1.5, 1.25, 1.5, 2, 1})
	// 15:40, two thirds into the hour in progress.
	soFar := today[15] + 1.25
	today = append(today[:16], soFar)
	p := Pace{
		Now:   time.Date(2026, 12, 7, 15, 40, 0, 0, time.UTC),
		Today: today, Yesterday: yesterday, Typical: typical,
		TodaySoFar: soFar, YesterdaySoFar: 9, TypicalSoFar: 8.5, TypicalDay: typical[24],
	}
	golden(t, "pace.svg", string(PaceChart(p)))
}

func TestStackedBarsDrawsAnyNonZeroBucket(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	one, _ := StackedBars(Series{Unit: "day", Buckets: []time.Time{day}, Keys: []string{"a"}, Cost: map[string][]float64{"a": {1}}})
	if strings.Contains(string(one), "No spend") || !strings.Contains(string(one), `class="s1"`) {
		t.Errorf("a single bucket of exactly $1 must be drawn: %s", one)
	}
	zeros, _ := StackedBars(Series{Unit: "day", Buckets: []time.Time{day, day.AddDate(0, 0, 1)}, Keys: []string{"a"}, Cost: map[string][]float64{"a": {0, 0}}})
	if strings.Count(string(zeros), "No spend in this window") != 2 {
		t.Errorf("buckets that are all zero are an empty chart: %s", zeros)
	}
}

func TestPaceChartSaysHowFarBackItLooked(t *testing.T) {
	if got := string(PaceChart(buildPace(hourly{}, time.Now()))); !strings.Contains(got, ">Nothing spent in the last 8 days<") {
		t.Errorf("today plus the seven typical days is eight: %s", got)
	}
}

func TestLastOf(t *testing.T) {
	for _, c := range []struct {
		in   []float64
		want float64
	}{{nil, 0}, {[]float64{5}, 5}, {[]float64{1, 2}, 2}} {
		if got := lastOf(c.in); got != c.want {
			t.Errorf("lastOf(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// Before 01:00 the today line still ends at "now", not at the next hour mark:
// at 00:00 that is the left edge (x 64.0), at 00:30 half an hour in (x 74.4).
func TestPaceChartJustAfterMidnight(t *testing.T) {
	h := hourly{}
	h[[2]int{1, 12}] = 4
	h[[2]int{0, 0}] = 1
	for _, c := range []struct {
		min  int
		want string
	}{{0, "L64.0 "}, {30, "L74.4 "}} {
		svg := string(PaceChart(buildPace(h, time.Date(2026, 12, 7, 0, c.min, 0, 0, time.UTC))))
		i := strings.Index(svg, `class="today" d="`)
		path := svg[i : i+strings.Index(svg[i:], `"/>`)]
		if last := path[strings.LastIndex(path, "L"):]; !strings.HasPrefix(last, c.want) {
			t.Errorf("00:%02d: today path %q, want it to end at %q", c.min, path, c.want)
		}
	}
}
