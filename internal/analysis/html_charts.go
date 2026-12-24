package analysis

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/coltconsulting/click-dog/internal/model"
)

// The view models below hold finished text and coordinates. The template only
// places them, so all scale math is testable without parsing HTML.

// metricFormats formats each resource_hog metric, in the order the report
// shows them: duration first, because that is what operators look for.
var metricFormats = []struct {
	key    string
	label  string
	format func(float64) string
	// absent is the tooltip text for a family whose value is zero.
	absent string
}{
	{"p95_duration_ms", "p95 duration", formatMillis, "no measurable duration"},
	{"p95_read_rows", "p95 read_rows", formatCompact, "reads no rows"},
	{"p95_read_bytes", "p95 read_bytes", formatBytes, "reads no bytes"},
	{"max_memory_usage", "max memory", formatBytes, "no memory recorded"},
}

func resourceMetric(key string) resourceHogMetric {
	for _, m := range resourceHogMetrics {
		if m.key == key {
			return m
		}
	}
	panic("analysis: no resource_hog metric " + key)
}

// Resource chart geometry, in viewBox units.
const (
	stripWidth     = 1040.0
	stripPadLeft   = 190.0
	stripPadRight  = 40.0
	stripTop       = 34.0
	stripRowHeight = 48.0
	stripPlotWidth = stripWidth - stripPadLeft - stripPadRight

	// stripMinRatio is the left edge. Smaller ratios, zeros included, are
	// drawn on it: how far below the median a family sits is not a finding.
	stripMinRatio = 0.05
	// stripMinMax keeps the critical line and some room past it in view even
	// when every family is ordinary.
	stripMinMax = 60.0
	// stripMaxMax is far past any real ratio and keeps the axis finite.
	stripMaxMax = 1e21
)

type markShape string

const (
	markPeer     markShape = "peer"
	markUnjudged markShape = "unjudged"
	markHollow   markShape = "hollow"
	markWarning  markShape = "warning"
	markCritical markShape = "critical"
)

type htmlResourceChart struct {
	Width, Height       string
	PlotTop, PlotBottom string
	TickY, AxisY, AxisX string
	Ticks               []stripTick
	Rows                []stripRow
}

type stripTick struct {
	X, Label string
	Median   bool
}

type stripRow struct {
	Label, Sub, Min  string
	LabelY           string
	SubY, MinY       string
	BandX, BandY     string
	BandW, BandH     string
	ThrX, CritX      string
	LineY1, LineY2   string
	NoteY            string
	ThrNote          string
	ThrNoteX         string
	CritNote         string
	CritNoteX        string
	Marks            []stripMark
	LabelX, LabelTxt string
	LabelMarkY       string
	LabelEnd         bool
}

type stripMark struct {
	Shape markShape
	X, Y  string
	Path  string
	Tip   string
}

// stripScale maps a ratio to an x coordinate on a log axis.
type stripScale struct{ min, max float64 }

func (s stripScale) x(ratio float64) float64 {
	ratio = math.Min(s.max, math.Max(s.min, ratio))
	return stripPadLeft + math.Log(ratio/s.min)/math.Log(s.max/s.min)*stripPlotWidth
}

// newStripScale fits the axis to the largest ratio. A real cluster has
// families thousands of times over the median, and pinning those to a fixed
// edge would hide the finding.
func newStripScale(largest float64) stripScale {
	return stripScale{min: stripMinRatio, max: math.Min(stripMaxMax, math.Max(stripMinMax, largest*1.3))}
}

// ticks picks round ratios that fit, most useful first, so a wide axis drops
// the in-between labels rather than overlapping them.
func (s stripScale) ticks() []stripTick {
	candidates := []float64{1, 10, 0.1, 5, 2, 20, 0.5, 50, 0.25}
	for decade := 100.0; decade <= s.max; decade *= 10 {
		candidates = append(candidates, decade)
	}
	for decade := 100.0; decade <= s.max; decade *= 10 {
		candidates = append(candidates, 5*decade)
	}
	var kept []float64
	for _, c := range candidates {
		if c > s.max {
			continue
		}
		fits := true
		for _, k := range kept {
			room := 40.0
			if k == 1 { // its label also says "median"
				room = 58
			}
			if math.Abs(s.x(c)-s.x(k)) < room {
				fits = false
				break
			}
		}
		if fits {
			kept = append(kept, c)
		}
	}
	sort.Float64s(kept)
	ticks := make([]stripTick, len(kept))
	for i, r := range kept {
		ticks[i] = stripTick{X: svgNum(s.x(r)), Label: tickLabel(r), Median: r == 1}
	}
	return ticks
}

func tickLabel(r float64) string {
	switch {
	case r == 1:
		return "1x median"
	case r >= 1000:
		return formatCompact(r) + "x"
	default:
		return formatThreshold(r)
	}
}

// buildResourceChart places every family once per resource metric at its ratio to
// the peer median. It returns nil without families.
func buildResourceChart(families []ReportFamily, rollups []model.QueryFamilyRollup) *htmlResourceChart {
	if len(families) == 0 {
		return nil
	}
	scores := make([][]resourceScore, len(metricFormats))
	largest := 0.0
	for m, mf := range metricFormats {
		metric := resourceMetric(mf.key)
		scores[m] = make([]resourceScore, len(families))
		for i := range families {
			scores[m][i] = scoreResourceMetric(rollups, i, metric)
			largest = math.Max(largest, scores[m][i].ratio)
		}
	}
	scale := newStripScale(largest)
	bottom := stripTop + stripRowHeight*float64(len(metricFormats))
	chart := &htmlResourceChart{
		Width:      svgNum(stripWidth),
		Height:     svgNum(bottom + 40),
		PlotTop:    svgNum(stripTop - 8),
		PlotBottom: svgNum(bottom),
		TickY:      svgNum(bottom + 16),
		AxisY:      svgNum(bottom + 34),
		AxisX:      svgNum(stripPadLeft + stripPlotWidth/2),
		Ticks:      scale.ticks(),
	}
	for m := range metricFormats {
		chart.Rows = append(chart.Rows, buildStripRow(m, families, scores[m], scale))
	}
	return chart
}

func buildStripRow(m int, families []ReportFamily, scores []resourceScore, scale stripScale) stripRow {
	mf := metricFormats[m]
	metric := resourceMetric(mf.key)
	y0 := stripTop + stripRowHeight*float64(m)
	center := y0 + stripRowHeight/2
	thrX, critX := scale.x(metric.ratio), scale.x(resourceHogCriticalRatio)
	row := stripRow{
		Label:  mf.label,
		Min:    "minimum to flag " + mf.format(metric.floor),
		LabelY: svgNum(center - 8),
		SubY:   svgNum(center + 5),
		MinY:   svgNum(center + 18),
		BandX:  svgNum(thrX),
		BandY:  svgNum(y0 + 4),
		BandW:  svgNum(stripPadLeft + stripPlotWidth - thrX),
		BandH:  svgNum(stripRowHeight - 8),
		ThrX:   svgNum(thrX),
		CritX:  svgNum(critX),
		LineY1: svgNum(y0 + 4),
		LineY2: svgNum(y0 + stripRowHeight - 4),
		NoteY:  svgNum(y0 + 2),
	}
	// Repeat the threshold note only where the threshold changes.
	if m == 0 || resourceMetric(metricFormats[m-1].key).ratio != metric.ratio {
		row.ThrNote = "flag ≥ " + formatThreshold(metric.ratio)
		row.ThrNoteX = svgNum(thrX + 4)
	}
	if m == 0 {
		row.CritNote = "critical ≥ " + formatThreshold(resourceHogCriticalRatio)
		row.CritNoteX = svgNum(critX + 4)
	}
	row.Sub = stripRowSub(scores, mf.format)

	// Unflagged marks go down first so a flagged one is never hidden.
	var flagged []int
	for i, score := range scores {
		if score.tripped() {
			flagged = append(flagged, i)
			continue
		}
		shape, ratio := markPeer, score.ratio
		switch {
		case score.overRatio:
			shape = markHollow
		case score.value > 0 && !score.scored:
			shape = markUnjudged
			if score.median <= 0 {
				ratio = 1 // the only value, so it is its own median
			}
		}
		// The golden ratio spreads consecutive marks evenly without a random
		// source, so the same report always draws the same chart.
		_, spread := math.Modf(float64(i) * 0.6180339887)
		row.Marks = append(row.Marks, newStripMark(shape, scale.x(ratio), center+(spread-0.5)*24, stripTip(families[i], score, mf.format, mf.absent, metric)))
	}
	sort.SliceStable(flagged, func(a, b int) bool { return scores[flagged[a]].ratio < scores[flagged[b]].ratio })
	lastX, lane := math.Inf(-1), 0
	for n, i := range flagged {
		score := scores[i]
		x := scale.x(score.ratio)
		if x-lastX < 13 {
			lane = (lane + 1) % 3
		} else {
			lane = 0
		}
		lastX = x
		y := center + []float64{0, -10, 10}[lane]
		shape := markWarning
		if score.ratio >= resourceHogCriticalRatio {
			shape = markCritical
		}
		row.Marks = append(row.Marks, newStripMark(shape, x, y, stripTip(families[i], score, mf.format, mf.absent, metric)+"\n"+string(shape)))
		if n == len(flagged)-1 { // name only the furthest family
			row.LabelTxt = shortFamilyID(families[i].FamilyID)
			row.LabelMarkY = svgNum(y + 4)
			row.LabelX = svgNum(x + 11)
			if x+11+80 > stripWidth {
				row.LabelX, row.LabelEnd = svgNum(x-11), true
			}
		}
	}
	return row
}

// stripRowSub states the row's median, or why nothing in the row is judged.
// Each family is scored against the median of the others, which is why the
// label says "of all".
func stripRowSub(scores []resourceScore, format func(float64) string) string {
	var values []float64
	scored := false
	for _, s := range scores {
		if s.value > 0 {
			values = append(values, s.value)
			scored = scored || s.scored
		}
	}
	if len(values) == 0 {
		return "no values"
	}
	if !scored {
		return "too few families to judge"
	}
	return "median of all " + format(medianOf(values))
}

func newStripMark(shape markShape, x, y float64, tip string) stripMark {
	mark := stripMark{Shape: shape, X: svgNum(x), Y: svgNum(y), Tip: tip}
	switch shape {
	case markCritical:
		mark.Path = "M" + mark.X + " " + svgNum(y-6) + "l6 11h-12z"
	case markWarning:
		mark.Path = "M" + mark.X + " " + svgNum(y-6) + "l6 6l-6 6l-6-6z"
	case markUnjudged:
		mark.Path = "M" + svgNum(x-4) + " " + svgNum(y-4) + "l8 8m0-8l-8 8"
	}
	return mark
}

func stripTip(family ReportFamily, score resourceScore, format func(float64) string, absent string, metric resourceHogMetric) string {
	tip := shortFamilyID(family.FamilyID) + "\n"
	switch {
	case score.value <= 0:
		return tip + absent
	case score.median <= 0:
		return tip + format(score.value) + ", no peers to compare"
	}
	value := format(score.value)
	if score.overRatio {
		value = formatBelow(score.value, metric.floor, format)
	}
	tip += value + ", " + formatPeerRatio(score.ratio, metric.ratio)
	switch {
	case score.tripped():
		tip += " the peer median of " + format(score.median)
	case !score.scored:
		tip += "\ntoo few families to judge"
	case score.overRatio:
		tip += "\nunder the " + format(metric.floor) + " minimum, so not flagged"
	}
	return tip
}

// shortFamilyID keeps enough of an ID to find it in the table.
func shortFamilyID(id string) string {
	if len(id) > 11 {
		return id[:11]
	}
	return id
}

// ---------------------------------------------------------------------------
// Evidence charts. Each is an SVG without a viewBox, positioned in percent, so
// it fills its column without stretching strokes or text.

type htmlEvidence struct {
	Title    string
	Bullets  []htmlBullet
	Stack    *htmlStack
	Meters   []htmlMeter
	Dumbbell *htmlDumbbell
	Facts    []htmlFact
	Notes    []string
}

type htmlFact struct{ Name, Value string }

type htmlBullet struct {
	Label, Value         string
	Bar, Median, Thr     string
	Detail, DetailMedian string
}

type htmlStack struct {
	Segments []htmlSegment
	Tick     string
	TickText string
}

type htmlSegment struct {
	X, W, Name, Count string
	Class             string
	Tip               string
}

type htmlMeter struct {
	Label, Value string
	Fill         string
	Tick         string // empty draws no reference
	TickText     string
	TickEnd      bool // anchor the label left of a tick near the right edge
	Tip          string
}

type htmlDumbbell struct {
	BaselineX, CurrentX    string
	Baseline, Current      string
	RatioX, DeltaX         string
	RatioText, DeltaText   string
	Change, ChangeAbsolute string
	Tip                    string
}

// buildEvidence draws the reference the finding's analyzer used. An analyzer
// without a chart lists its evidence, so its card is never blank.
func buildEvidence(f Finding, family *ReportFamily) htmlEvidence {
	switch f.Analyzer {
	case "resource_hog":
		return resourceHogEvidence(f)
	case "skew":
		return skewEvidence(f, family)
	case "attribution_gap":
		return attributionGapEvidence(f)
	case "coverage":
		return coverageEvidence(f)
	case "latency_regression":
		return latencyRegressionEvidence(f, family)
	case "failure_spike":
		return failureSpikeEvidence(f)
	default:
		return listedEvidence(f)
	}
}

func resourceHogEvidence(f Finding) htmlEvidence {
	ev := htmlEvidence{Title: "Family value against peer median"}
	for _, mf := range metricFormats {
		value := evidenceFloat(f.Evidence, mf.key)
		median := evidenceFloat(f.Evidence, "peer_median_"+mf.key)
		if value <= 0 || median <= 0 {
			continue // this metric did not trip
		}
		metric := resourceMetric(mf.key)
		threshold := median * metric.ratio
		// The flag line is the larger of the two limits. A tripped value is at
		// or past both, so it sets the scale.
		scale := value * 1.15
		ev.Bullets = append(ev.Bullets, htmlBullet{
			Label:        mf.label,
			Value:        mf.format(value),
			Bar:          svgPct(value / scale),
			Median:       svgPct(median / scale),
			Thr:          svgPct(math.Max(threshold, metric.floor) / scale),
			DetailMedian: formatPeerRatio(value/median, metric.ratio) + " the peer median of " + mf.format(median),
			Detail:       "Flagged at " + formatThreshold(metric.ratio) + " (" + mf.format(threshold) + ") and at least " + mf.format(metric.floor),
		})
	}
	return ev
}

func skewEvidence(f Finding, family *ReportFamily) htmlEvidence {
	dimension, _ := f.Evidence["dimension"].(string)
	value, _ := f.Evidence["value"].(string)
	label := dimension
	for _, dim := range skewDimensions {
		if dim.name == dimension {
			label = dim.label
		}
	}
	total := evidenceFloat(f.Evidence, "family_execution_count")
	hits := []DimensionHit{{Value: value, ExecutionCount: uint64(evidenceFloat(f.Evidence, "value_execution_count"))}}
	if family != nil && len(family.Dimensions[dimension]) > 0 {
		hits = family.Dimensions[dimension]
	}
	listed := 0.0
	for _, hit := range hits {
		listed += float64(hit.ExecutionCount)
	}
	if total <= 0 {
		total = listed
	}
	ev := htmlEvidence{Title: "Share of executions by " + label}
	if total <= 0 {
		return ev
	}
	stack := &htmlStack{Tick: svgPct(skewDominanceRatioThreshold), TickText: formatShare(skewDominanceRatioThreshold) + " threshold"}
	at := 0.0
	add := func(name string, count float64, class string) {
		// The counts come from two reads and can disagree near the window edge.
		// Keep the analyzer's total, which caps a value at all of it, and cut
		// whatever runs past the end.
		count = math.Min(count, total)
		share := count / total
		width := math.Min(share, 1-at)
		stack.Segments = append(stack.Segments, htmlSegment{
			X: svgPct(at), W: svgPct(width), Class: class,
			Name: name, Count: formatCount(uint64(count)),
			Tip: fmt.Sprintf("%s\n%s of %s executions, %s", name, formatCount(uint64(count)), formatCount(uint64(total)), formatShare(share)),
		})
		at += width
	}
	classes := []string{"focus", "peer"}
	for i, hit := range hits {
		class := "rest"
		if i < len(classes) {
			class = classes[i]
		}
		add(dimensionText(hit.Value), float64(hit.ExecutionCount), class)
	}
	if rest := total - listed; rest > 0 {
		add("all others", rest, "rest")
	}
	ev.Stack = stack
	return ev
}

func attributionGapEvidence(f Finding) htmlEvidence {
	sampled := uint64(evidenceFloat(f.Evidence, "sampled_spans"))
	ev := htmlEvidence{Title: "Tagged spans, of " + formatCount(sampled) + " sampled"}
	for _, tag := range []struct{ name, count, ratio string }{
		{"log_comment.app", "with_log_comment_app", "app_ratio"},
		{"log_comment.query_name", "with_log_comment_query_name", "query_name_ratio"},
	} {
		ratio := evidenceFloat(f.Evidence, tag.ratio)
		tagged := formatCount(uint64(evidenceFloat(f.Evidence, tag.count)))
		ev.Meters = append(ev.Meters, newMeter(tag.name, ratio, attributionGapRatioThreshold, 1,
			fmt.Sprintf("%s of %s sampled spans have %s", tagged, formatCount(sampled), tag.name)))
	}
	return ev
}

func coverageEvidence(f Finding) htmlEvidence {
	if _, ok := f.Evidence["query_id_ratio"]; ok {
		return htmlEvidence{
			Title: "Sampled spans with a query ID",
			Meters: []htmlMeter{newMeter("clickhouse.query_id",
				evidenceFloat(f.Evidence, "query_id_ratio"), evidenceFloat(f.Evidence, "threshold"), 1,
				fmt.Sprintf("%s of %s sampled query spans have clickhouse.query_id",
					formatCount(uint64(evidenceFloat(f.Evidence, "spans_with_query_id"))),
					formatCount(uint64(evidenceFloat(f.Evidence, "span_sample_size")))))},
		}
	}
	// The other prerequisites are present or absent; there is nothing to scale.
	ev := listedEvidence(f)
	ev.Title = "Prerequisite"
	return ev
}

func latencyRegressionEvidence(f Finding, family *ReportFamily) htmlEvidence {
	signal, _ := f.Evidence["signal"].(string)
	signal = strings.ReplaceAll(signal, "_", " ")
	baseline := evidenceFloat(f.Evidence, "baseline_duration_ms")
	current := evidenceFloat(f.Evidence, "current_duration_ms")
	ratioThreshold := evidenceFloat(f.Evidence, "ratio_threshold")
	deltaThreshold := evidenceFloat(f.Evidence, "absolute_delta_threshold_ms")
	ratioGate, deltaGate := baseline*ratioThreshold, baseline+deltaThreshold
	scale := math.Max(current, math.Max(ratioGate, deltaGate)) * 1.1
	ev := htmlEvidence{Title: signal + ", baseline to current"}
	if scale > 0 {
		ev.Dumbbell = &htmlDumbbell{
			BaselineX: svgPct(baseline / scale), CurrentX: svgPct(current / scale),
			Baseline: formatMillis(baseline), Current: formatMillis(current),
			RatioX: svgPct(ratioGate / scale), DeltaX: svgPct(deltaGate / scale),
			RatioText:      formatThreshold(ratioThreshold) + " baseline (" + formatMillis(ratioGate) + ")",
			DeltaText:      "baseline + " + formatMillis(deltaThreshold) + " (" + formatMillis(deltaGate) + ")",
			Change:         formatRatio(evidenceFloat(f.Evidence, "duration_ratio")),
			ChangeAbsolute: "+" + formatMillis(evidenceFloat(f.Evidence, "absolute_delta_ms")),
			Tip: fmt.Sprintf("%s\nbaseline %s, current %s\nflagged past both %s and %s",
				signal, formatMillis(baseline), formatMillis(current), formatMillis(ratioGate), formatMillis(deltaGate)),
		}
	}
	ev.Notes = []string{matchedHashNote(f, family)}
	return ev
}

// matchedHashNote says how much of the family the comparison rests on.
func matchedHashNote(f Finding, family *ReportFamily) string {
	matched := int(evidenceFloat(f.Evidence, "matched_hash_count"))
	subject := plural(matched, "exact query", "exact queries")
	if family != nil && len(family.MemberHashes) >= matched {
		subject = fmt.Sprintf("%d of %s", matched, plural(len(family.MemberHashes), "exact query", "exact queries"))
	}
	return fmt.Sprintf("Compares %s with the baseline, %s of current executions. Executions: %s in the baseline, %s now.",
		subject,
		formatShare(evidenceFloat(f.Evidence, "matched_current_execution_coverage")),
		formatCount(uint64(evidenceFloat(f.Evidence, "baseline_execution_count"))),
		formatCount(uint64(evidenceFloat(f.Evidence, "current_execution_count"))))
}

func failureSpikeEvidence(f Finding) htmlEvidence {
	baseline := evidenceFloat(f.Evidence, "baseline_failure_rate")
	current := evidenceFloat(f.Evidence, "current_failure_rate")
	points := evidenceFloat(f.Evidence, "percentage_point_threshold") / 100
	gate := math.Max(baseline*evidenceFloat(f.Evidence, "ratio_threshold"), baseline+points)
	if zero, _ := f.Evidence["baseline_rate_was_zero"].(bool); zero {
		gate = math.Max(points, evidenceFloat(f.Evidence, "zero_baseline_current_rate_threshold"))
	}
	scale := rateScale(math.Max(current, gate))
	row := func(label, prefix string, rate, tick float64) htmlMeter {
		return newMeter(label, rate, tick, scale, fmt.Sprintf("%s of %s executions failed",
			formatCount(uint64(evidenceFloat(f.Evidence, prefix+"_failed_count"))),
			formatCount(uint64(evidenceFloat(f.Evidence, prefix+"_execution_count")))))
	}
	return htmlEvidence{
		Title: "Failure rate, on a scale of 0 to " + formatShare(scale),
		Meters: []htmlMeter{
			row("baseline", "baseline", baseline, 0),
			row("current", "current", current, gate),
		},
		Facts: []htmlFact{
			{"Exception codes now", exceptionText(f.Evidence, "current")},
			{"In the baseline", exceptionText(f.Evidence, "baseline")},
		},
	}
}

// rateScale picks a round axis end above rate, because a jump from 1% to 7% is
// invisible on a 0 to 100% meter.
func rateScale(rate float64) float64 {
	for _, end := range []float64{0.1, 0.2, 0.25, 0.5} {
		if rate <= end*0.9 {
			return end
		}
	}
	return 1
}

func exceptionText(evidence map[string]any, prefix string) string {
	codes, _ := evidence[prefix+"_top_exception_codes"].([]int)
	counts, _ := evidence[prefix+"_top_exception_counts"].([]uint64)
	if len(codes) == 0 || len(codes) != len(counts) {
		return "none"
	}
	parts := make([]string, len(codes))
	for i, code := range codes {
		parts[i] = fmt.Sprintf("%d (%s)", code, formatCount(counts[i]))
	}
	return strings.Join(parts, ", ")
}

// newMeter fills value/scale of a track. A zero reference draws no tick.
func newMeter(label string, value, reference, scale float64, tip string) htmlMeter {
	meter := htmlMeter{Label: label, Value: formatBelow(value, reference, formatShare), Fill: svgPct(value / scale), Tip: tip}
	if reference > 0 {
		meter.Tick = svgPct(reference / scale)
		meter.TickText = formatShare(reference) + " threshold"
		meter.TickEnd = reference/scale > 0.75
	}
	return meter
}

func listedEvidence(f Finding) htmlEvidence {
	keys := make([]string, 0, len(f.Evidence))
	for key := range f.Evidence {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ev := htmlEvidence{Title: "Evidence"}
	for _, key := range keys {
		ev.Facts = append(ev.Facts, htmlFact{Name: key, Value: DisplayName(fmt.Sprint(f.Evidence[key]))})
	}
	return ev
}

// dimensionText names the empty value: a client that sends no name is common.
func dimensionText(value string) string {
	if value == "" {
		return "(empty)"
	}
	return DisplayName(value)
}
