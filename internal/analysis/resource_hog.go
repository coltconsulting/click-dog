package analysis

import (
	"context"
	"fmt"
	"sort"

	"github.com/coltconsulting/click-dog/internal/model"
)

const (
	// resourceHogMinPeerFamilies is the minimum number of OTHER families with
	// a non-zero value for a metric before that metric is scored — a median
	// over fewer peers is too noisy to call anything an outlier.
	resourceHogMinPeerFamilies = 5

	// resourceHogCriticalRatio escalates a finding to critical when any
	// tripped metric is at least this many times the peer median.
	resourceHogCriticalRatio = 20.0

	// Absolute floors keep tiny relative outliers from becoming findings.
	resourceHogFloorP95ReadRows   = 1_000_000.0
	resourceHogFloorP95ReadBytes  = 128.0 * 1024 * 1024
	resourceHogFloorMaxMemory     = 512.0 * 1024 * 1024
	resourceHogFloorP95DurationMs = 1000.0

	// Ratio thresholds against the peer median.
	resourceHogRatioP95ReadRows   = 5.0
	resourceHogRatioP95ReadBytes  = 5.0
	resourceHogRatioMaxMemory     = 3.0
	resourceHogRatioP95DurationMs = 3.0
)

// resourceHogMetric describes one scored rollup metric.
type resourceHogMetric struct {
	key   string
	label string
	floor float64
	ratio float64
	value func(model.QueryFamilyStats) float64
}

// resourceHogMetrics is the fixed metric set, in stable evidence order.
var resourceHogMetrics = []resourceHogMetric{
	{
		key:   "p95_read_rows",
		label: "p95 read_rows",
		floor: resourceHogFloorP95ReadRows,
		ratio: resourceHogRatioP95ReadRows,
		value: func(s model.QueryFamilyStats) float64 { return s.P95ReadRows },
	},
	{
		key:   "p95_read_bytes",
		label: "p95 read_bytes",
		floor: resourceHogFloorP95ReadBytes,
		ratio: resourceHogRatioP95ReadBytes,
		value: func(s model.QueryFamilyStats) float64 { return s.P95ReadBytes },
	},
	{
		key:   "max_memory_usage",
		label: "max memory_usage",
		floor: resourceHogFloorMaxMemory,
		ratio: resourceHogRatioMaxMemory,
		value: func(s model.QueryFamilyStats) float64 { return float64(s.MaxMemoryUsage) },
	},
	{
		key:   "p95_duration_ms",
		label: "p95 duration",
		floor: resourceHogFloorP95DurationMs,
		ratio: resourceHogRatioP95DurationMs,
		value: func(s model.QueryFamilyStats) float64 { return s.P95DurationMs },
	},
}

// resourceHogAnalyzer flags families whose resource profile is far above peer
// families in the same window. One finding per family; multiple tripped
// metrics share the finding with the title reflecting the strongest signal.
type resourceHogAnalyzer struct{}

func (a *resourceHogAnalyzer) Name() string { return "resource_hog" }

func (a *resourceHogAnalyzer) Analyze(_ context.Context, input AnalysisInput) ([]Finding, error) {
	var findings []Finding

	for i := range input.Families {
		family := &input.Families[i]
		if family.Stats.ExecutionCount < input.Config.MinExecutions {
			continue
		}

		evidence := map[string]any{
			"execution_count": family.Stats.ExecutionCount,
		}
		severity := SeverityWarning
		var strongest *trippedMetric
		tripped := 0

		for _, metric := range resourceHogMetrics {
			score := scoreResourceMetric(input.Families, i, metric)
			if !score.tripped() {
				continue
			}

			evidence[metric.key] = score.value
			evidence["peer_median_"+metric.key] = score.median
			evidence[metric.key+"_ratio"] = roundRatio(score.ratio)
			tripped++
			if score.ratio >= resourceHogCriticalRatio {
				severity = SeverityCritical
			}
			if strongest == nil || score.ratio > strongest.ratio {
				strongest = &trippedMetric{metric: metric, ratio: score.ratio}
			}
		}

		if strongest == nil {
			continue
		}
		metricLabel := "metrics"
		if tripped == 1 {
			metricLabel = "metric"
		}

		findings = append(findings, Finding{
			ID:                    FindingID(a.Name(), "family", family.FamilyID, input.Window.Start, family.MemberHashesSorted),
			Analyzer:              a.Name(),
			ConditionScope:        "family",
			Severity:              severity,
			Confidence:            1.0,
			Title:                 fmt.Sprintf("Query family %s is %.1fx peer median", strongest.metric.label, strongest.ratio),
			Summary:               fmt.Sprintf("%s is %.1fx the peer-family median in this window (%d %s above threshold).", strongest.metric.label, strongest.ratio, tripped, metricLabel),
			FamilyID:              family.FamilyID,
			NormalizedQueryHashes: hashStrings(family.MemberHashesSorted),
			RepresentativeQuery:   family.RepresentativeQuery,
			Evidence:              evidence,
			Recommendation:        "Inspect predicates, partition pruning, joins, and table access pattern for this family, and check whether it is expected batch/reporting workload.",
		})
	}

	return findings, nil
}

type trippedMetric struct {
	metric resourceHogMetric
	ratio  float64
}

// resourceScore is one metric of one family judged against its peers. The HTML
// report places its marks with the same score, so the chart matches the
// findings.
type resourceScore struct {
	value     float64
	median    float64 // leave-one-out median of the peers' non-zero values
	ratio     float64 // value / median, or 0 without peers
	scored    bool    // enough peers to compare with, and a median above zero
	overRatio bool    // scored, and at or above the metric's ratio threshold
	overFloor bool    // at or above the metric's absolute floor
}

// tripped reports whether the metric makes the family a finding.
func (s resourceScore) tripped() bool { return s.overRatio && s.overFloor }

func scoreResourceMetric(families []model.QueryFamilyRollup, self int, metric resourceHogMetric) resourceScore {
	peers := peerValues(families, self, metric.value)
	score := resourceScore{
		value:  metric.value(families[self].Stats),
		median: medianOf(peers),
	}
	if score.median > 0 {
		score.ratio = score.value / score.median
	}
	score.scored = len(peers) >= resourceHogMinPeerFamilies && score.median > 0
	score.overRatio = score.scored && score.value >= score.median*metric.ratio
	score.overFloor = score.value >= metric.floor
	return score
}

// peerValues returns the non-zero metric values of every family except the
// candidate at index self.
func peerValues(families []model.QueryFamilyRollup, self int, value func(model.QueryFamilyStats) float64) []float64 {
	var peers []float64
	for i := range families {
		if i == self {
			continue
		}
		if v := value(families[i].Stats); v > 0 {
			peers = append(peers, v)
		}
	}
	return peers
}

// medianOf returns the median of values (mean of the middle pair for even
// counts). values is copied before sorting.
func medianOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}
