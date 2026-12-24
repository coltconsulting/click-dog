package analysis

import (
	"fmt"
	"strings"
	"testing"
)

// A ClickHouse error in a warning can quote text a client chose.
func TestRenderTable_ShowsControlCharactersAsCodes(t *testing.T) {
	report := AnalysisReport{Window: testWindow()}
	report.Coverage.Warnings = []string{"span sampling unavailable: user 'a\x1b[2J\nFindings:\u202e'"}
	got := RenderTable(report)
	if strings.ContainsAny(got, "\x1b\u202e") || strings.Contains(got, "\nFindings:") {
		t.Errorf("table prints the characters as they are:\n%q", got)
	}
	if want := `  warning: span sampling unavailable: user 'a\u001b[2J\nFindings:\u202e'` + "\n"; !strings.Contains(got, want) {
		t.Errorf("table lacks %q:\n%s", want, got)
	}
}

// TestRenderTable_CapKeepsTheReportOrder pins that the table lists findings in
// the report's order, so its cap drops the least costly ones. The summaries
// count down: sorted by their text, the costliest would be the one dropped.
func TestRenderTable_CapKeepsTheReportOrder(t *testing.T) {
	report := AnalysisReport{Window: testWindow()}
	for i := 0; i <= maxTableFindings; i++ {
		report.Findings = append(report.Findings, Finding{
			Severity: SeverityCritical, Analyzer: "resource_hog", FamilyID: fmt.Sprintf("qf_%d", i),
			Summary: fmt.Sprintf("summary %03d", 100-i),
		})
	}
	got := RenderTable(report)
	at := -1
	for i := 0; i < maxTableFindings; i++ {
		next := strings.Index(got, fmt.Sprintf("summary %03d", 100-i))
		if next <= at {
			t.Fatalf("finding %d is missing or out of order:\n%s", i, got)
		}
		at = next
	}
	if strings.Contains(got, fmt.Sprintf("summary %03d", 100-maxTableFindings)) || !strings.Contains(got, "showing 50 of 51 findings") {
		t.Errorf("the cap should drop only the last finding:\n%s", got)
	}
}

// TestRenderTable_RegressionsKeepTheReportOrderInTheCap pins that the cap counts
// findings in the report's order before the regressions get their own section.
// Fifty regression warnings once filled the table and hid a critical finding.
func TestRenderTable_RegressionsKeepTheReportOrderInTheCap(t *testing.T) {
	findings := func(n int, analyzer string, severity Severity) []Finding {
		out := make([]Finding, n)
		for i := range out {
			out[i] = Finding{Severity: severity, Analyzer: analyzer, FamilyID: "qf_" + analyzer[:3], Summary: "summary of " + analyzer}
		}
		return out
	}
	for name, tt := range map[string]struct {
		critical, regressions         int
		wantCritical, wantRegressions int
		want, notWant                 string
	}{
		"regressions fill the rest": {critical: 1, regressions: 50, wantCritical: 1, wantRegressions: 49, want: "showing 50 of 51 findings"},
		"no room for regressions":   {critical: 50, regressions: 2, wantCritical: 50, want: "None in the first 50 findings. 2 more in --format json.", notWant: "No regression findings."},
		"no regressions":            {critical: 51, wantCritical: 50, want: "No regression findings."},
	} {
		t.Run(name, func(t *testing.T) {
			got := RenderTable(AnalysisReport{
				Window: testWindow(), Comparison: &ComparisonSummary{},
				Findings: append(findings(tt.critical, "resource_hog", SeverityCritical), findings(tt.regressions, "latency_regression", SeverityWarning)...),
			})
			if n := strings.Count(got, "qf_res"); n != tt.wantCritical {
				t.Errorf("table shows %d critical findings, want %d:\n%s", n, tt.wantCritical, got)
			}
			if n := strings.Count(got, "qf_lat"); n != tt.wantRegressions {
				t.Errorf("table shows %d regressions, want %d:\n%s", n, tt.wantRegressions, got)
			}
			if tt.wantCritical > 0 && tt.wantRegressions > 0 && strings.LastIndex(got, "qf_lat") > strings.Index(got, "qf_res") {
				t.Errorf("table should list the regressions before the other findings:\n%s", got)
			}
			if !strings.Contains(got, tt.want) || (tt.notWant != "" && strings.Contains(got, tt.notWant)) {
				t.Errorf("table should have %q and not %q:\n%s", tt.want, tt.notWant, got)
			}
		})
	}
}
