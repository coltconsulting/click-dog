package analysis

import (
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
