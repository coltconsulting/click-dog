package analysis

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStripScale_X(t *testing.T) {
	scale := newStripScale(24)
	right := stripPadLeft + stripPlotWidth
	for name, tt := range map[string]struct{ ratio, want float64 }{
		"left edge":          {stripMinRatio, stripPadLeft},
		"zero":               {0, stripPadLeft},
		"right edge":         {stripMinMax, right},
		"past the edge":      {1e9, right},
		"geometric midpoint": {math.Sqrt(stripMinRatio * stripMinMax), stripPadLeft + stripPlotWidth/2},
	} {
		t.Run(name, func(t *testing.T) {
			if got := scale.x(tt.ratio); math.Abs(got-tt.want) > 1e-6 {
				t.Errorf("x(%v) = %v, want %v", tt.ratio, got, tt.want)
			}
		})
	}
}

// A real cluster can hold a family thousands of times over the median. The
// axis grows to keep it off the edge, and its labels must still not collide.
func TestStripScale_FitsLargeRatios(t *testing.T) {
	for _, largest := range []float64{1, 60, 900, 45_000, 3e7, 1.8e19} {
		scale := newStripScale(largest)
		if right := stripPadLeft + stripPlotWidth; scale.x(largest) >= right {
			t.Errorf("ratio %v is on the right edge", largest)
		}
		ticks := scale.ticks()
		last, median := math.Inf(-1), false
		for _, tick := range ticks {
			x, err := strconv.ParseFloat(tick.X, 64)
			if err != nil {
				t.Fatal(err)
			}
			if x-last < 39.8 {
				t.Errorf("largest %v: label %q is %.1f units from the one before", largest, tick.Label, x-last)
			}
			last = x
			median = median || tick.Median
		}
		if !median {
			t.Errorf("largest %v: no median tick", largest)
		}
	}
}

// The chart must flag exactly the families resource_hog reports.
func TestBuildResourceChart_MatchesResourceHogFindings(t *testing.T) {
	report := htmlReport(htmlAllAnalyzersInput())
	flagged := make(map[string]bool)
	for _, finding := range report.Findings {
		if finding.Analyzer == "resource_hog" {
			flagged[shortFamilyID(finding.FamilyID)] = true
		}
	}
	page := buildHTMLPage(report)
	drawn := make(map[string]bool)
	hollow := 0
	for _, row := range page.ResourceChart.Rows {
		if len(row.Marks) != len(report.Families) {
			t.Errorf("row %q has %d marks for %d families", row.Label, len(row.Marks), len(report.Families))
		}
		for _, mark := range row.Marks {
			switch mark.Shape {
			case markWarning, markCritical:
				drawn[mark.Tip[:11]] = true
			case markHollow:
				hollow++
			}
		}
	}
	if len(flagged) == 0 || len(drawn) != len(flagged) {
		t.Errorf("chart flags %v, analyzer flags %v", drawn, flagged)
	}
	for id := range flagged {
		if !drawn[id] {
			t.Errorf("chart does not flag %s", id)
		}
	}
	if hollow != 1 {
		t.Errorf("%d hollow marks, want the one family under its floor", hollow)
	}
}

func TestHTMLFormat_Numbers(t *testing.T) {
	for name, tt := range map[string]struct{ got, want string }{
		"ratio zero":           {formatRatio(0), "0x"},
		"ratio tiny":           {formatRatio(0.001), "<0.01x"},
		"ratio below one":      {formatRatio(0.42), "0.42x"},
		"ratio":                {formatRatio(26.84), "26.8x"},
		"ratio thousands":      {formatRatio(45_200), "45Kx"},
		"threshold whole":      {formatThreshold(3), "3x"},
		"threshold fraction":   {formatThreshold(1.5), "1.5x"},
		"milliseconds":         {formatMillis(760), "760" + nbsp + "ms"},
		"milliseconds zero":    {formatMillis(0), "0" + nbsp + "ms"},
		"below a millisecond":  {formatMillis(0.45), "0.45" + nbsp + "ms"},
		"almost a millisecond": {formatMillis(0.999), "1" + nbsp + "ms"},
		"near zero":            {formatMillis(0.001), "under 0.01" + nbsp + "ms"},
		"seconds":              {formatMillis(4820), "4.82" + nbsp + "s"},
		"long seconds":         {formatMillis(123_400), "123" + nbsp + "s"},
		"rounds up to seconds": {formatMillis(999.6), "1.00" + nbsp + "s"},
		"minutes":              {formatMillis(720_000), "12" + nbsp + "min"},
		"bytes":                {formatBytes(96), "96" + nbsp + "B"},
		"small unit":           {formatBytes(1.5 * 1024), "1.5" + nbsp + "KiB"},
		"rounds up a unit":     {formatBytes(1023.9), "1.0" + nbsp + "KiB"},
		"compact":              {formatCompact(5_200_000), "5.2M"},
		"compact rounds up":    {formatCompact(999_700), "1.0M"},
		"count":                {formatCount(1_234_567), "1,234,567"},
		"count short":          {formatCount(999), "999"},
		"share":                {formatShare(0.7196), "72%"},
		"share decimal":        {formatShare(0.1208), "12.1%"},
		"plural one":           {plural(1, "finding", "findings"), "1 finding"},
		"plural many":          {plural(1200, "finding", "findings"), "1,200 findings"},
		"truncate fits":        {truncateRunes("héllo", 5), "héllo"},
		"truncate cuts":        {truncateRunes("héllo wörld", 6), "héllo…"},
		"percent clamps":       {svgPct(1.4), "100%"},
		"coordinate precision": {svgNum(12.3456), "12.3"},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("got %q, want %q", tt.got, tt.want)
			}
		})
	}
}

func TestHTMLFormat_Times(t *testing.T) {
	for in, want := range map[string]string{
		"1h0m0s": "last hour", "24h0m0s": "last 24 hours", "30m0s": "last 30 minutes", "1m0s": "last minute",
		"": "one window", "3h30m0s": "last 3h30m", "1m30s": "last 1m30s", "30s": "last 30s", "4h0m30s": "last 4h0m30s",
	} {
		if got := formatLookback(in); got != want {
			t.Errorf("formatLookback(%q) = %q, want %q", in, got, want)
		}
	}
	end := time.Date(2026, 9, 12, 0, 30, 0, 0, time.UTC)
	if got, want := formatWindow(AnalysisWindow{Start: end.Add(-time.Hour), End: end}), "2026-09-11 23:30 to 2026-09-12 00:30 UTC"; got != want {
		t.Errorf("window = %q, want %q", got, want)
	}
}

func TestStripScale_StaysFinite(t *testing.T) {
	for _, largest := range []float64{1e300, math.MaxFloat64, math.Inf(1)} {
		if ticks := newStripScale(largest).ticks(); len(ticks) == 0 || len(ticks) > 40 {
			t.Errorf("largest %v: %d ticks", largest, len(ticks))
		}
	}
}

// A family that is not judged must not look like one that was judged and
// passed.
func TestBuildResourceChart_MarksUnjudgedFamilies(t *testing.T) {
	const readRows = 1 // metricFormats order
	for name, tt := range map[string]struct {
		values []float64
		want   int
		sub    string
	}{
		"four peers and a zero": {[]float64{1e6, 1e6, 1e6, 1e6, 1e8, 0}, 5, "too few families to judge"},
		"no peers":              {[]float64{1e11, 0, 0, 0, 0, 0, 0, 0}, 1, "too few families to judge"},
		"enough peers":          {[]float64{1e6, 1e6, 1e6, 1e6, 1e6, 2e6}, 0, "median of all 1.0M"},
		"all zero":              {[]float64{0, 0, 0}, 0, "no values"},
	} {
		t.Run(name, func(t *testing.T) {
			input := htmlBaseInput()
			input.Families = htmlOrdinaryFamilies(0, len(tt.values))
			for i, v := range tt.values {
				input.Families[i].Stats.P95ReadRows = v
			}
			row := buildHTMLPage(htmlReport(input)).ResourceChart.Rows[readRows]
			unjudged := 0
			for _, mark := range row.Marks {
				if mark.Shape == markUnjudged {
					unjudged++
				}
				if mark.Shape != markPeer && mark.X == svgNum(stripPadLeft) {
					t.Errorf("mark %q is on the left edge", mark.Tip)
				}
			}
			if unjudged != tt.want || row.Sub != tt.sub {
				t.Errorf("%d unjudged marks and %q, want %d and %q", unjudged, row.Sub, tt.want, tt.sub)
			}
		})
	}
}

// Rounding must not show a value as having reached a limit it missed.
func TestHTMLFormat_NearLimits(t *testing.T) {
	for name, tt := range map[string]struct{ got, want string }{
		"flag line":     {formatPeerRatio(4.96, 5), "just under 5.0x"},
		"critical line": {formatPeerRatio(19.96, 5), "just under 20.0x"},
		"reached":       {formatPeerRatio(5, 5), "5.0x"},
		"far below":     {formatPeerRatio(4.2, 5), "4.2x"},
		"minimum":       {formatBelow(999.6, 1000, formatMillis), "just under 1.00" + nbsp + "s"},
		"meter":         {newMeter("", 0.7996, 0.8, 1, "").Value, "just under 80%"},
		"no reference":  {newMeter("", 0, 0, 1, "").Value, "0%"},
	} {
		if tt.got != tt.want {
			t.Errorf("%s: got %q, want %q", name, tt.got, tt.want)
		}
	}
}

func TestResourceHogEvidence_FlagLineIsTheLargerLimit(t *testing.T) {
	ev := resourceHogEvidence(Finding{Evidence: map[string]any{"p95_duration_ms": 1010.0, "peer_median_p95_duration_ms": 10.0}})
	if got, want := ev.Bullets[0].Thr, svgPct(1000/(1010*1.15)); got != want {
		t.Errorf("flag line at %s, want the 1 s minimum at %s", got, want)
	}
}

func TestSkewEvidence_KeepsTheAnalyzersShare(t *testing.T) {
	finding := Finding{Evidence: map[string]any{
		"dimension": "user", "value": "a", "value_execution_count": uint64(81), "family_execution_count": uint64(100),
	}}
	family := &ReportFamily{Dimensions: map[string][]DimensionHit{"user": {{Value: "a", ExecutionCount: 81}, {Value: "", ExecutionCount: 25}}}}

	segments := skewEvidence(finding, family).Stack.Segments
	if len(segments) != 2 || segments[0].W != "81%" || segments[1].W != "19%" {
		t.Errorf("segments = %+v, want 81%% and what is left", segments)
	}
	if segments[1].Name != "(empty)" {
		t.Errorf("empty value is named %q", segments[1].Name)
	}

	segments = skewEvidence(finding, nil).Stack.Segments
	if len(segments) != 2 || segments[0].W != "81%" || segments[1].Name != "all others" {
		t.Errorf("without the family: segments = %+v", segments)
	}

	// The later read can count more executions of one value than the total.
	family.Dimensions["user"] = []DimensionHit{{Value: "a", ExecutionCount: 103}}
	segments = skewEvidence(finding, family).Stack.Segments
	if len(segments) != 1 || segments[0].W != "100%" || segments[0].Count != "100" || !strings.HasSuffix(segments[0].Tip, "100 of 100 executions, 100%") {
		t.Errorf("segments = %+v, want one value with all 100 executions", segments)
	}
}
