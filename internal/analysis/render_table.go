package analysis

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// maxTableFindings caps table output on noisy clusters. The table keeps the
// report's order, so it drops the least severe and least costly findings. JSON
// includes them all.
const maxTableFindings = 50

// PrintText is fmt.Fprintf for a plain-text report. It prints every string
// argument with DisplayName: text from ClickHouse could otherwise clear the
// terminal, or add lines that look like the report's own.
func PrintText(w io.Writer, format string, args ...any) {
	shown := make([]any, len(args))
	for i, arg := range args {
		if s, ok := arg.(string); ok {
			arg = DisplayName(s)
		}
		shown[i] = arg
	}
	_, _ = fmt.Fprintf(w, format, shown...)
}

// RenderTable renders the dense human-readable report. No ANSI color —
// output must stay friendly to logs and support bundles.
func RenderTable(report AnalysisReport) string {
	var b strings.Builder

	PrintText(&b, "Query analysis (lookback %s, %s..%s)\n",
		report.Config.Lookback,
		report.Window.Start.UTC().Format(time.RFC3339),
		report.Window.End.UTC().Format(time.RFC3339))

	b.WriteString("\nCoverage:\n")
	if report.Coverage.NormalizedQuerySupported {
		b.WriteString("  normalized_query_hash: ok\n")
	} else {
		b.WriteString("  normalized_query_hash: unsupported\n")
	}
	if !report.Coverage.QueryFamilyRollupsSupported {
		b.WriteString("  query_family_rollups: unsupported\n")
	}
	PrintText(&b, "  families analyzed: %d\n", report.Coverage.QueryFamilyCount)
	switch {
	case !report.Coverage.SpanSampleAvailable:
		b.WriteString("  span query_id coverage: unavailable\n")
	case report.Coverage.SpanSampleSize == 0:
		b.WriteString("  span query_id coverage: no query spans sampled\n")
	default:
		PrintText(&b, "  span query_id coverage: %.1f%% (%d/%d query spans)\n",
			report.Coverage.QueryIDRatio*100,
			report.Coverage.SpansWithQueryID,
			report.Coverage.SpanSampleSize)
	}
	for _, w := range report.Coverage.Warnings {
		PrintText(&b, "  warning: %s\n", w)
	}

	if report.Comparison != nil {
		renderComparisonSummary(&b, *report.Comparison)
	}

	if len(report.Findings) == 0 {
		b.WriteString("\nNo findings for this window.\n")
		return b.String()
	}

	// The cap applies to the report's order, before the regressions get a
	// section of their own, so they cannot push out a more severe finding.
	total := len(report.Findings)
	var regressions, ordinary []Finding
	hiddenRegressions := 0
	for i, finding := range report.Findings {
		regression := isRegressionAnalyzer(finding.Analyzer) && report.Comparison != nil
		switch {
		case i >= maxTableFindings:
			if regression {
				hiddenRegressions++
			}
		case regression:
			regressions = append(regressions, finding)
		default:
			ordinary = append(ordinary, finding)
		}
	}

	if report.Comparison != nil {
		renderRegressionFindings(&b, regressions, hiddenRegressions)
	}
	if len(ordinary) > 0 {
		b.WriteString("\nFindings:\n")
		PrintText(&b, "  %-8s %-16s %-18s %s\n", "SEV", "ANALYZER", "FAMILY", "SUMMARY")
	}
	for _, f := range ordinary {
		PrintText(&b, "  %-8s %-16s %-18s %s\n", f.Severity, f.Analyzer, tableFamilyColumn(f.FamilyID), f.Summary)
		if f.Recommendation != "" {
			PrintText(&b, "  %-8s %s\n", "", f.Recommendation)
		}
	}
	if total > maxTableFindings {
		PrintText(&b, "\n(showing %d of %d findings; use --format json for the full report)\n", maxTableFindings, total)
	}

	return b.String()
}

func renderComparisonSummary(b *strings.Builder, comparison ComparisonSummary) {
	b.WriteString("\nComparison:\n")
	PrintText(b, "  status: %s\n", comparison.Status)
	PrintText(b, "  baseline: %s (%s..%s)\n",
		comparison.BaselineID,
		comparison.BaselineWindow.Start.UTC().Format(time.RFC3339),
		comparison.BaselineWindow.End.UTC().Format(time.RFC3339))
	PrintText(b, "  hashes: %d matched, %d current-only, %d baseline-only\n",
		comparison.Counts.MatchedHashes,
		comparison.Counts.CurrentOnlyHashes,
		comparison.Counts.BaselineOnlyHashes)
	PrintText(b, "  families: %d matched, %d current-only, %d baseline-only\n",
		comparison.Counts.MatchedFamilies,
		comparison.Counts.CurrentOnlyFamilies,
		comparison.Counts.BaselineOnlyFamilies)
	for _, warning := range comparison.Warnings {
		PrintText(b, "  warning: %s\n", warning)
	}
}

// renderRegressionFindings lists the regressions within the cap. hidden is how
// many the cap dropped.
func renderRegressionFindings(b *strings.Builder, findings []Finding, hidden int) {
	b.WriteString("\nRegressions:\n")
	if len(findings) == 0 {
		if hidden > 0 {
			PrintText(b, "  None in the first %d findings. %d more in --format json.\n", maxTableFindings, hidden)
			return
		}
		b.WriteString("  No regression findings.\n")
		return
	}
	PrintText(b, "  %-8s %-18s %-14s %-12s %-12s %s\n", "SEV", "FAMILY", "SIGNAL", "BASELINE", "CURRENT", "CHANGE")
	for _, finding := range findings {
		signal, baseline, current, change := regressionTableValues(finding)
		PrintText(b, "  %-8s %-18s %-14s %-12s %-12s %s\n",
			finding.Severity,
			tableFamilyColumn(finding.FamilyID),
			signal,
			baseline,
			current,
			change)
		if finding.Recommendation != "" {
			PrintText(b, "  %-8s %s\n", "", finding.Recommendation)
		}
	}
}

func regressionTableValues(finding Finding) (string, string, string, string) {
	if finding.Analyzer == "failure_spike" {
		baseline := evidenceFloat(finding.Evidence, "baseline_failure_rate") * 100
		current := evidenceFloat(finding.Evidence, "current_failure_rate") * 100
		delta := evidenceFloat(finding.Evidence, "failure_rate_delta_percentage_points")
		return "failure rate", fmt.Sprintf("%.1f%%", baseline), fmt.Sprintf("%.1f%%", current), fmt.Sprintf("+%.1f pp", delta)
	}
	signal, _ := finding.Evidence["signal"].(string)
	baseline := evidenceFloat(finding.Evidence, "baseline_duration_ms")
	current := evidenceFloat(finding.Evidence, "current_duration_ms")
	ratio := evidenceFloat(finding.Evidence, "duration_ratio")
	return strings.ReplaceAll(signal, "_", " "), formatTableDuration(baseline), formatTableDuration(current), fmt.Sprintf("%.1fx", ratio)
}

func evidenceFloat(evidence map[string]any, key string) float64 {
	switch value := evidence[key].(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case uint64:
		return float64(value)
	default:
		return 0
	}
}

func formatTableDuration(milliseconds float64) string {
	if milliseconds >= 1000 {
		return fmt.Sprintf("%.2fs", milliseconds/1000)
	}
	return fmt.Sprintf("%.0fms", milliseconds)
}

func isRegressionAnalyzer(name string) bool {
	return name == "latency_regression" || name == "failure_spike"
}

func tableFamilyColumn(familyID string) string {
	if familyID == "" {
		return "-"
	}
	if len(familyID) > 18 {
		return familyID[:15] + "..."
	}
	return familyID
}
