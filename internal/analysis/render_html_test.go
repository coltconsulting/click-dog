package analysis

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"flag"
	"fmt"
	"html"
	"html/template"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coltconsulting/click-dog/internal/model"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files under testdata")

// htmlWindow is fixed so golden files never change with the clock.
func htmlWindow() AnalysisWindow {
	end := time.Date(2026, 9, 12, 7, 40, 0, 0, time.UTC)
	return AnalysisWindow{Start: end.Add(-time.Hour), End: end}
}

func htmlBaseInput() AnalysisInput {
	return AnalysisInput{
		Window: htmlWindow(),
		Config: ReportConfig{
			ConfigPath: "/etc/click-dog/click-dog.yaml", ClickHouseHost: "ch-prod-01.example", ClickHouseCluster: "prod_cluster",
			UseClusterQueries: true, Lookback: "1h0m0s", Timeout: "2m0s", MinTraceDurationMs: 1000,
			MinExecutions: 3, FamilyLimit: 200, SpanSampleLimit: 1000, QueryPreviewLength: 500,
		},
		Coverage: CoverageSummary{
			NormalizedQuerySupported: true, QueryFamilyRollupsSupported: true,
			SpanSampleAvailable: true, SpanSampleSize: 1000, SpansWithQueryID: 960, QueryIDRatio: 0.96,
			QueryLogByIDLookbackDays: 1,
		},
		AttributionByFamily: map[string]FamilyAttributionCoverage{},
		DimensionsByFamily:  map[string]FamilyDimensionBreakdown{},
	}
}

// htmlFamily is one ordinary family. Its values spread around fixed medians by
// index, without a random source.
func htmlFamily(i int, query string, tables ...string) model.QueryFamilyRollup {
	hash := uint64(1_000_000_007) * uint64(i+11) * 7_919
	_, u := math.Modf(float64(i+1) * 0.6180339887)
	_, v := math.Modf(float64(i+1) * 0.7548776662)
	around := func(median, at float64) float64 { return math.Round(median * math.Exp((at-0.5)*2)) }
	stats := model.QueryFamilyStats{
		ExecutionCount: uint64(20 + 37*((i*13)%41)),
		P95DurationMs:  around(180, u), P99DurationMs: around(330, u),
		P95ReadRows: around(150_000, v), P95ReadBytes: around(18<<20, v),
		MaxMemoryUsage: uint64(around(96<<20, u*0.5+v*0.5)),
		TopUsers:       []string{"raw_rollup_user"}, TopClients: []string{"raw_rollup_client"}, TopTables: tables,
		FirstSeen: htmlWindow().Start.Add(time.Duration(i) * time.Second), LastSeen: htmlWindow().End.Add(-time.Duration(i) * time.Second),
	}
	return model.QueryFamilyRollup{
		FamilyID: fmt.Sprintf("qf_%016x", hash*2_654_435_761), RepresentativeQuery: query,
		MemberHashesSorted: []uint64{hash}, Stats: stats,
		Members: []model.QueryFamilyMember{{
			NormalizedQueryHash: hash, ExecutionCount: stats.ExecutionCount, SuccessfulCount: stats.ExecutionCount,
			P95DurationMs: stats.P95DurationMs, P99DurationMs: stats.P99DurationMs,
		}},
	}
}

func htmlOrdinaryFamilies(from, n int) []model.QueryFamilyRollup {
	families := make([]model.QueryFamilyRollup, 0, n)
	for i := from; i < from+n; i++ {
		families = append(families, htmlFamily(i,
			fmt.Sprintf("SELECT status, count() FROM shop.orders_%d WHERE created_at >= ? AND created_at < ? GROUP BY status", i),
			fmt.Sprintf("shop.orders_%d", i)))
	}
	return families
}

func htmlDimensions(family model.QueryFamilyRollup, dims map[string][]DimensionHit) FamilyDimensionBreakdown {
	for _, hits := range dims {
		for i := range hits {
			hits[i].Ratio = float64(hits[i].ExecutionCount) / float64(family.Stats.ExecutionCount)
		}
	}
	return FamilyDimensionBreakdown{FamilyID: family.FamilyID, Values: dims}
}

// htmlAllAnalyzersInput trips every ordinary analyzer at least once.
func htmlAllAnalyzersInput() AnalysisInput {
	input := htmlBaseInput()
	input.Coverage.SpansWithQueryID, input.Coverage.QueryIDRatio = 720, 0.72

	report := htmlFamily(0, "SELECT user_id, count() FROM analytics.events WHERE event_date >= ? AND event_date < ? AND country IN (?) GROUP BY user_id ORDER BY count() DESC LIMIT ?", "analytics.events")
	report.MemberHashesSorted = append(report.MemberHashesSorted, report.MemberHashesSorted[0]+99)
	report.Stats.ExecutionCount = 146
	report.Stats.P95DurationMs, report.Stats.P99DurationMs = 4820, 6140
	report.Stats.P95ReadRows, report.Stats.P95ReadBytes, report.Stats.MaxMemoryUsage = 5_200_000, 412<<20, 1945<<20

	rollup := htmlFamily(1, "INSERT INTO analytics.daily_rollup SELECT toDate(ts), country, uniqExact(user_id) FROM analytics.events WHERE ts >= ? AND ts < ? GROUP BY ?, ?", "analytics.daily_rollup", "analytics.events")
	rollup.Stats.ExecutionCount = 61
	rollup.Stats.P95DurationMs, rollup.Stats.P99DurationMs = 1380, 2050
	rollup.Stats.P95ReadRows = 1_400_000

	sessions := htmlFamily(2, "SELECT * FROM analytics.sessions FINAL WHERE session_id IN (SELECT session_id FROM analytics.events WHERE ts >= ? AND user_id = ?)", "analytics.sessions")
	sessions.Stats.ExecutionCount, sessions.Stats.MaxMemoryUsage = 412, 640<<20

	orders := htmlFamily(3, "SELECT id, status, updated_at FROM app.orders WHERE id = ? LIMIT ?", "app.orders")
	orders.Stats.ExecutionCount = 2310
	orders.Stats.P95DurationMs, orders.Stats.P99DurationMs, orders.Stats.P95ReadRows = 12, 31, 1200
	orders.Stats.P95ReadBytes, orders.Stats.MaxMemoryUsage = 96<<10, 4<<20

	// Over the 3x ratio for duration and under its 1 s floor: the hollow mark.
	country := htmlFamily(4, "SELECT country, count() FROM analytics.events WHERE event_date = ? GROUP BY country", "analytics.events")
	country.Stats.P95DurationMs, country.Stats.P99DurationMs = 760, 910

	ingest := htmlFamily(5, "INSERT INTO analytics.events FORMAT ?", "analytics.events")
	ingest.Stats.ExecutionCount, ingest.Stats.P95ReadRows, ingest.Stats.P95ReadBytes = 1206, 0, 0

	input.Families = append([]model.QueryFamilyRollup{report, rollup, sessions, orders, country, ingest}, htmlOrdinaryFamilies(6, 32)...)
	input.Coverage.QueryFamilyCount = len(input.Families)
	input.DimensionsByFamily[report.FamilyID] = htmlDimensions(report, map[string][]DimensionHit{
		"user":            {{Value: "reporting_svc", ExecutionCount: 137}, {Value: "analyst_kb", ExecutionCount: 5}, {Value: "dashboards", ExecutionCount: 3}, {Value: "ops_admin", ExecutionCount: 1}},
		"client_name":     {{Value: "clickhouse-jdbc", ExecutionCount: 100}, {Value: "", ExecutionCount: 46}},
		"client_hostname": {{Value: "rpt-worker-3", ExecutionCount: 80}, {Value: "rpt-worker-4", ExecutionCount: 66}},
	})
	input.DimensionsByFamily[orders.FamilyID] = htmlDimensions(orders, map[string][]DimensionHit{
		"user":        {{Value: "app_orders", ExecutionCount: 1200}, {Value: "app_admin", ExecutionCount: 1110}},
		"client_name": {{Value: "clickhouse-jdbc", ExecutionCount: 2033}, {Value: "clickhouse-go", ExecutionCount: 200}},
	})
	input.AttributionByFamily[rollup.FamilyID] = FamilyAttributionCoverage{
		FamilyID: rollup.FamilyID, SampledSpans: 240, WithLogCommentApp: 29, AppRatio: 29.0 / 240,
	}
	input.Coverage.AttributionFamilyCount = 1
	return input
}

// htmlRegressionInput compares the window with a baseline in which two
// families were faster and two failed less.
func htmlRegressionInput(t *testing.T) AnalysisInput {
	t.Helper()
	input := htmlBaseInput()
	input.Families = htmlOrdinaryFamilies(0, 12)
	input.Coverage.QueryFamilyCount = len(input.Families)
	for i := range input.Families[:4] {
		input.Families[i].Members[0].ExecutionCount = 400
		input.Families[i].Members[0].SuccessfulCount = 400
		input.Families[i].Stats.ExecutionCount = 400
	}
	baselineInput := input
	baselineInput.Window = AnalysisWindow{Start: input.Window.Start.Add(-24 * time.Hour), End: input.Window.End.Add(-24 * time.Hour)}
	baselineInput.Families = append([]model.QueryFamilyRollup(nil), input.Families...)
	set := func(families []model.QueryFamilyRollup, i int, change func(*model.QueryFamilyMember)) {
		member := families[i].Members[0]
		change(&member)
		families[i].Members = []model.QueryFamilyMember{member}
		families[i].Stats.P95DurationMs, families[i].Stats.P99DurationMs = member.P95DurationMs, member.P99DurationMs
	}
	latency := func(p95, p99 float64) func(*model.QueryFamilyMember) {
		return func(m *model.QueryFamilyMember) { m.P95DurationMs, m.P99DurationMs = p95, p99 }
	}
	failures := func(failed uint64, exceptions ...model.QueryExceptionCount) func(*model.QueryFamilyMember) {
		return func(m *model.QueryFamilyMember) {
			m.FailedCount, m.SuccessfulCount, m.TopExceptions = failed, m.ExecutionCount-failed, exceptions
		}
	}
	set(baselineInput.Families, 0, latency(180, 300))
	set(input.Families, 0, latency(910, 1100))
	set(baselineInput.Families, 1, latency(1200, 2000))
	set(input.Families, 1, latency(1500, 4300))
	set(baselineInput.Families, 2, failures(4, model.QueryExceptionCount{Code: 159, Count: 4}))
	set(input.Families, 2, failures(28, model.QueryExceptionCount{Code: 241, Count: 22}, model.QueryExceptionCount{Code: 159, Count: 6}))
	set(input.Families, 3, failures(76, model.QueryExceptionCount{Code: 60, Count: 76}))

	snapshot, err := BuildBaseline(baselineInput, baselineInput.Window.End, testBaselineCompatibility())
	if err != nil {
		t.Fatal(err)
	}
	comparison := BuildBaselineComparison(input, snapshot, testBaselineCompatibility())
	input.Comparison = &comparison
	return input
}

func htmlReport(input AnalysisInput, warnings ...string) AnalysisReport {
	registry := NewRegistry()
	if input.Comparison != nil {
		registry = NewRegistryWithRegression()
	}
	for i := range input.Families {
		stats := &input.Families[i].Stats
		stats.TotalDurationMs = stats.ExecutionCount * uint64(stats.P95DurationMs) / 2
	}
	report := BuildReport(context.Background(), registry, input, input.Window.End, warnings)
	for i := range report.AnalyzerRuns {
		report.AnalyzerRuns[i].DurationMs = 0 // measured, so not reproducible
	}
	return report
}

func mustRenderHTML(t *testing.T, report AnalysisReport) string {
	t.Helper()
	page, err := RenderHTML(report)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestRenderHTML_Golden(t *testing.T) {
	quiet := htmlBaseInput()
	quiet.Families = htmlOrdinaryFamilies(0, 8)
	quiet.Coverage.QueryFamilyCount = len(quiet.Families)

	for name, tt := range map[string]struct {
		report    AnalysisReport
		analyzers []string
	}{
		"no-findings":   {report: htmlReport(quiet)},
		"all-analyzers": {report: htmlReport(htmlAllAnalyzersInput(), "config: example warning"), analyzers: []string{"coverage", "resource_hog", "attribution_gap", "skew"}},
		"regressions":   {report: htmlReport(htmlRegressionInput(t)), analyzers: []string{"latency_regression", "failure_spike"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := make(map[string]bool)
			for _, finding := range tt.report.Findings {
				got[finding.Analyzer] = true
			}
			for _, want := range tt.analyzers {
				if !got[want] {
					t.Errorf("fixture has no %s finding", want)
				}
			}
			if len(tt.analyzers) == 0 && len(got) > 0 {
				t.Errorf("fixture has findings: %v", got)
			}

			page := mustRenderHTML(t, tt.report)
			if again := mustRenderHTML(t, tt.report); again != page {
				t.Fatal("two renders of one report differ")
			}
			page = withPlainPayload(t, page)
			path := filepath.Join("testdata", "html", name+".html")
			if *updateGolden {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v; run: go test ./internal/analysis -run TestRenderHTML_Golden -update", err)
			}
			if page != string(want) {
				t.Errorf("%s differs from the rendered page; review it in a browser, then run: go test ./internal/analysis -run TestRenderHTML_Golden -update", path)
			}
		})
	}
}

// htmlPayload matches the embedded report between its script tags.
var htmlPayload = regexp.MustCompile(`(?s)(<script type="application/gzip" data-encoding="base64" id="report">)(.*?)(</script>)`)

// decodeEmbeddedReport unpacks the JSON report from a rendered page.
func decodeEmbeddedReport(t *testing.T, page string) string {
	t.Helper()
	match := htmlPayload.FindStringSubmatch(page)
	if match == nil {
		t.Fatal("page has no embedded report")
	}
	packed, err := base64.StdEncoding.DecodeString(match[2])
	if err != nil {
		t.Fatal(err)
	}
	zip, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(zip)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// withPlainPayload replaces the packed report with its JSON. Golden files hold
// that form: a Go release may compress the same JSON to different bytes, and a
// diff of the JSON is readable.
func withPlainPayload(t *testing.T, page string) string {
	t.Helper()
	data := decodeEmbeddedReport(t, page)
	return htmlPayload.ReplaceAllStringFunc(page, func(match string) string {
		parts := htmlPayload.FindStringSubmatch(match)
		return parts[1] + "\n" + data + parts[3]
	})
}

func TestRenderHTML_EmbedsTheJSONReport(t *testing.T) {
	report := htmlReport(htmlRegressionInput(t))
	want, err := RenderJSON(report)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeEmbeddedReport(t, mustRenderHTML(t, report)); got != want {
		t.Error("the embedded report differs from RenderJSON")
	}
}

func TestRenderHTML_ShowsEveryFindingAndFamily(t *testing.T) {
	for name, input := range map[string]AnalysisInput{
		"all-analyzers": htmlAllAnalyzersInput(),
		"regressions":   htmlRegressionInput(t),
	} {
		t.Run(name, func(t *testing.T) {
			report := htmlReport(input)
			page := mustRenderHTML(t, report)

			cards := regexp.MustCompile(`(?s)<article .*?</article>`).FindAllString(page, -1)
			if len(cards) != len(report.Findings) {
				t.Fatalf("%d cards for %d findings", len(cards), len(report.Findings))
			}
			for i, finding := range report.Findings {
				for _, want := range []string{finding.Analyzer, template.HTMLEscapeString(finding.Title), finding.FamilyID} {
					if !strings.Contains(cards[i], want) {
						t.Errorf("card %d lacks %q", i, want)
					}
				}
				evidence := cards[i][strings.Index(cards[i], `<div class="evidence">`):]
				if !strings.Contains(evidence, "<svg") {
					t.Errorf("card %d (%s) has no evidence chart", i, finding.Analyzer)
				}
			}

			table := page[strings.Index(page, "<tbody>"):strings.Index(page, "</tbody>")]
			rows := regexp.MustCompile(`<g data-tip-row=[^>]*>(?s:.*?)</g>`).FindAllString(page, -1)
			if len(rows) != len(resourceHogMetrics) {
				t.Fatalf("%d chart rows, want %d", len(rows), len(resourceHogMetrics))
			}
			for _, family := range report.Families {
				if !strings.Contains(table, family.FamilyID) {
					t.Errorf("table lacks %s", family.FamilyID)
				}
				for i, row := range rows {
					if n := strings.Count(row, ` data-tip="`+shortFamilyID(family.FamilyID)+"\n"); n != 1 {
						t.Errorf("chart row %d draws %s %d times", i, family.FamilyID, n)
					}
				}
			}
		})
	}
}

func TestRenderHTML_EscapesReportText(t *testing.T) {
	const attack = `SELECT '</script><script>alert(1)</script>' AS "x" onmouseover='alert(2)' -- <img src=x onerror=alert(3)>`
	input := htmlAllAnalyzersInput()
	input.Families[0].RepresentativeQuery = attack
	input.Families[0].Stats.TopTables = []string{attack}
	input.Config.ClickHouseCluster = attack
	for _, hits := range input.DimensionsByFamily[input.Families[0].FamilyID].Values {
		hits[0].Value = attack
	}
	page := mustRenderHTML(t, htmlReport(input, attack))

	if n := strings.Count(page, "<script"); n != 2 {
		t.Errorf("page has %d script tags, want the report and the tooltip", n)
	}
	for _, raw := range []string{"<script>alert", "<img", `"x" onmouseover`, `onmouseover='`} {
		if strings.Contains(page, raw) {
			t.Errorf("page holds unescaped %q", raw)
		}
	}
	if !strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("page does not show the query text")
	}
}

func TestRenderHTML_ReferencesNoRemoteHost(t *testing.T) {
	page := mustRenderHTML(t, htmlReport(htmlAllAnalyzersInput()))
	for _, remote := range []string{"http://", "https://", "//cdn", "@import", "url(", "<link", "<img", "<iframe", " src="} {
		if strings.Contains(page, remote) {
			t.Errorf("page contains %q", remote)
		}
	}
	for _, href := range regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		if !strings.HasPrefix(href[1], "#") {
			t.Errorf("page links to %q", href[1])
		}
	}
}

// The browser runs the tooltip only if the policy's hash matches the script
// as rendered, so check the rendered page rather than the source file.
func TestRenderHTML_PolicyAllowsOnlyTheTooltip(t *testing.T) {
	page := mustRenderHTML(t, htmlReport(htmlBaseInput()))
	script := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindStringSubmatch(page)
	policy := regexp.MustCompile(`Content-Security-Policy" content="([^"]*)"`).FindStringSubmatch(page)
	if script == nil || policy == nil {
		t.Fatal("page lacks its script or its policy")
	}
	sum := sha256.Sum256([]byte(script[1]))
	want := "default-src 'none'; style-src 'unsafe-inline'; script-src 'sha256-" +
		base64.StdEncoding.EncodeToString(sum[:]) + "'; base-uri 'none'; form-action 'none'"
	if got := html.UnescapeString(policy[1]); got != want {
		t.Errorf("policy = %q, want %q", got, want)
	}
}

// Every in-page link must have a target, and no two elements may share an ID.
func TestRenderHTML_AnchorsResolve(t *testing.T) {
	page := mustRenderHTML(t, htmlReport(htmlAllAnalyzersInput()))
	ids := make(map[string]int)
	for _, id := range regexp.MustCompile(` id="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		ids[id[1]]++
	}
	for id, n := range ids {
		if n > 1 {
			t.Errorf("%d elements share the ID %q", n, id)
		}
	}
	for _, href := range regexp.MustCompile(`href="#([^"]*)"`).FindAllStringSubmatch(page, -1) {
		if ids[href[1]] == 0 {
			t.Errorf("link to missing #%s", href[1])
		}
	}
}

func TestRenderHTML_SparseReports(t *testing.T) {
	noRollups := htmlBaseInput()
	noRollups.Coverage = CoverageSummary{NormalizedQuerySupported: true, SpanSampleAvailable: false, Warnings: []string{"system.query_log lacks a column"}}
	smallSample := htmlBaseInput()
	smallSample.Coverage.SpanSampleSize, smallSample.Coverage.SpansWithQueryID = 12, 3
	emptySample := htmlBaseInput()
	emptySample.Coverage.SpanSampleSize, emptySample.Coverage.SpansWithQueryID, emptySample.Coverage.QueryIDRatio = 0, 0, 0
	single := htmlBaseInput()
	single.Families = htmlOrdinaryFamilies(0, 1)
	single.Coverage.QueryFamilyCount = 1

	for name, tt := range map[string]struct {
		report AnalysisReport
		want   []string
	}{
		"zero report":     {report: AnalysisReport{}, want: []string{"Query families are unavailable"}},
		"empty window":    {report: htmlReport(htmlBaseInput()), want: []string{"No query families matched this window"}},
		"small sample":    {report: htmlReport(smallSample), want: []string{"Not judged: fewer than 50 spans"}},
		"empty sample":    {report: htmlReport(emptySample), want: []string{"No spans to measure"}},
		"stale baseline":  {report: AnalysisReport{Comparison: &ComparisonSummary{Status: ComparisonStale, Warnings: []string{"baseline is 40 days old"}}}, want: []string{"The baseline is stale, so regressions were not checked.", "baseline is 40 days old"}},
		"new analyzer":    {report: AnalysisReport{Findings: []Finding{{Analyzer: "hot_table", Evidence: map[string]any{"reads_per_second": 42}}}}, want: []string{"reads_per_second", "<dd>42</dd>"}},
		"no rollups":      {report: htmlReport(noRollups), want: []string{"Unavailable", "system.query_log lacks a column", "Query families are unavailable on this ClickHouse"}},
		"one family":      {report: htmlReport(single), want: []string{"no peers to compare", "too few families to judge", `class="unjudged"`}},
		"analyzer failed": {report: AnalysisReport{AnalyzerRuns: []AnalyzerRun{{Name: "skew", Error: "timed out"}}}, want: []string{"Analyzer skew reported an error: timed out"}},
	} {
		t.Run(name, func(t *testing.T) {
			page := mustRenderHTML(t, tt.report)
			for _, want := range tt.want {
				if !strings.Contains(page, want) {
					t.Errorf("page lacks %q", want)
				}
			}
			if regexp.MustCompile(`\b[+-]?(NaN|Inf)\b`).MatchString(page) {
				t.Error("page shows a non-finite number")
			}
		})
	}
}

func TestRenderHTML_ShowsMoreThanFiftyFindings(t *testing.T) {
	report := AnalysisReport{}
	for i := 0; i < 120; i++ {
		report.Findings = append(report.Findings, Finding{ID: fmt.Sprint(i), Analyzer: "skew", Title: fmt.Sprintf("finding %d.", i)})
	}
	if n := strings.Count(mustRenderHTML(t, report), "<article "); n != 120 {
		t.Errorf("page has %d cards, want 120", n)
	}
}

func TestRenderHTML_RecentRunsCommand(t *testing.T) {
	for name, tt := range map[string]struct {
		cfg  ReportConfig
		want string
	}{
		"default config": {ReportConfig{Lookback: "1h0m0s"}, "click-dog analyze trace --lookback 1h --normalized-query-hash 42"},
		"config and window": {ReportConfig{ConfigPath: "/srv/prod.yaml", Lookback: "24h0m0s"},
			"click-dog analyze trace --config /srv/prod.yaml --lookback 24h --normalized-query-hash 42"},
		"quoted path": {ReportConfig{ConfigPath: "/srv/it's $HOME/a.yaml", Lookback: "1m30s"},
			`click-dog analyze trace --config '/srv/it'\''s $HOME/a.yaml' --lookback 1m30s --normalized-query-hash 42`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := recentRunsCommand("42", tt.cfg); got != tt.want {
				t.Errorf("command = %s\nwant      %s", got, tt.want)
			}
		})
	}
}

// Regression findings list only the hashes matched to the baseline, so the
// card must count the family's hashes instead.
func TestBuildHTMLPage_CountsTheWholeFamily(t *testing.T) {
	page := buildHTMLPage(AnalysisReport{
		Families: []ReportFamily{{FamilyID: "qf_1", MemberHashes: []string{"1", "2", "3"}}},
		Findings: []Finding{{Analyzer: "latency_regression", FamilyID: "qf_1", NormalizedQueryHashes: []string{"1", "2"}}},
	})
	if got, want := page.Findings[0].DrilldownNote, "One of 3 exact queries in this family."; got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
}

func TestBuildHTMLPage_NamesWhatWasRead(t *testing.T) {
	cfg := ReportConfig{ClickHouseHost: "ch-1", ClickHouseCluster: "prod", Lookback: "1h0m0s"}
	for cluster, want := range map[bool]string{false: "Query analysis, last hour on ch-1", true: "Query analysis, last hour on prod"} {
		cfg.UseClusterQueries = cluster
		if got := buildHTMLPage(AnalysisReport{Config: cfg}).Heading; got != want {
			t.Errorf("cluster queries %t: heading = %q, want %q", cluster, got, want)
		}
	}
}

func TestBuildHTMLPage_OneChipPerAnalyzer(t *testing.T) {
	page := buildHTMLPage(AnalysisReport{
		Families: []ReportFamily{{FamilyID: "qf_1", FindingIDs: []string{"a", "b", "c"}}},
		Findings: []Finding{
			{ID: "a", Analyzer: "skew", Severity: SeverityWarning, FamilyID: "qf_1"},
			{ID: "b", Analyzer: "skew", Severity: SeverityInfo, FamilyID: "qf_1"},
			{ID: "c", Analyzer: "resource_hog", Severity: SeverityWarning, FamilyID: "qf_1"},
		},
	})
	chips := page.Families[0].Findings
	if len(chips) != 2 || chips[0].Anchor != "f1" || chips[1].Analyzer != "resource_hog" {
		t.Errorf("chips = %+v, want the most severe skew finding and resource_hog", chips)
	}
}

func TestRenderHTML_ShowsControlCharactersAsCodes(t *testing.T) {
	input := htmlAllAnalyzersInput()
	id := input.Families[0].FamilyID
	input.DimensionsByFamily[id].Values["user"][0].Value = "batch\u202e\nsvc"
	input.Families[0].RepresentativeQuery = "SELECT ?\nFROM t\u2066"
	page := mustRenderHTML(t, htmlReport(input, "warning\u2067 text"))
	if strings.ContainsAny(page, "\u202e\u2066\u2067") {
		t.Error("page holds a text-direction character")
	}
	for _, want := range []string{`batch\u202e\nsvc`, "SELECT ?\nFROM t\\u2066", `warning\u2067 text`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

// Only a finding about a query family has a query to look up.
func TestRenderHTML_CommandNoteNeedsACommand(t *testing.T) {
	const note = "A card about a query family has a command"
	if page := mustRenderHTML(t, htmlReport(htmlAllAnalyzersInput())); !strings.Contains(page, note) || !strings.Contains(page, `<div class="drill">`) {
		t.Error("page with family findings lacks the command or the note about it")
	}
	input := htmlBaseInput()
	input.Coverage.QueryFamilyRollupsSupported = false
	report := htmlReport(input)
	if len(report.Findings) == 0 {
		t.Fatal("fixture has no coverage finding")
	}
	if page := mustRenderHTML(t, report); strings.Contains(page, note) || strings.Contains(page, `<div class="drill">`) {
		t.Error("page with only coverage findings mentions a command")
	}
}

func TestRenderHTML_SaysWhatItHolds(t *testing.T) {
	for _, tt := range []struct {
		redact         bool
		header, footer string
	}{
		{false, "users, clients, client hosts and tables shown", "normalized SQL and the names of users, clients, client hosts and tables."},
		{true, "users, clients, client hosts and table lists redacted", "normalized SQL, which can name tables."},
	} {
		input := htmlAllAnalyzersInput()
		input.Config.RedactDimensions = tt.redact
		page := mustRenderHTML(t, htmlReport(input))
		for _, want := range []string{tt.header, tt.footer} {
			if !strings.Contains(page, want) {
				t.Errorf("redacted=%t: page lacks %q", tt.redact, want)
			}
		}
	}
}

func TestRenderHTML_NamesSeverity(t *testing.T) {
	page := mustRenderHTML(t, htmlReport(htmlAllAnalyzersInput()))
	for name, pattern := range map[string]string{
		"family table link": `<a class="sev crit" href="#f\d+" title="Critical" aria-label="Critical: resource_hog">`,
		"critical mark":     `aria-label="p95 duration: qf_[^"]+\ncritical"`,
		"warning mark":      `aria-label="p95 duration: qf_[^"]+\nwarning"`,
	} {
		if !regexp.MustCompile(pattern).MatchString(page) {
			t.Errorf("%s does not name its severity: no match for %s", name, pattern)
		}
	}
}

func TestRenderHTML_SizeLimit(t *testing.T) {
	const limit = 500_000
	report := htmlMaximalReport()
	if len(report.Families) != 200 || len(report.Findings) != 50 {
		t.Fatalf("fixture has %d families and %d findings, want 200 and 50", len(report.Families), len(report.Findings))
	}
	if size := len(mustRenderHTML(t, report)); size >= limit {
		t.Errorf("page is %d bytes, want under %d", size, limit)
	}
}

// htmlMaximalReport is the largest report the default flags allow in the
// dimensions the size bound names: 200 families, 50 findings, a full preview,
// more values and tables than the caps keep, and names of ordinary length that
// do not repeat.
func htmlMaximalReport() AnalysisReport {
	input := htmlBaseInput()
	input.Families = htmlOrdinaryFamilies(0, 200)
	input.Coverage.QueryFamilyCount = len(input.Families)
	for i := range input.Families {
		family := &input.Families[i]
		family.RepresentativeQuery = htmlWideQuery(i, 500)
		family.Stats.TopTables = nil
		for v := 0; v < 8; v++ {
			family.Stats.TopTables = append(family.Stats.TopTables, "analytics."+strings.Trim(htmlWideQuery(1000+i*8+v, 60)[13:43], " ,("))
		}
		dims := make(map[string][]DimensionHit)
		for _, dim := range skewDimensions {
			for v := 0; v < 50; v++ {
				dims[dim.name] = append(dims[dim.name], DimensionHit{Value: fmt.Sprintf("%s-%x-%05x", dim.name, uint32((i*50+v)*2_654_435_761), (i*50+v)*40_503%1_048_576), ExecutionCount: uint64(1 + family.Stats.ExecutionCount/uint64(v+20))})
			}
		}
		if i < 50 {
			dims["user"][0].ExecutionCount = family.Stats.ExecutionCount
		}
		input.DimensionsByFamily[family.FamilyID] = htmlDimensions(*family, dims)
		input.AttributionByFamily[family.FamilyID] = FamilyAttributionCoverage{FamilyID: family.FamilyID, SampledSpans: 5}
	}
	return htmlReport(input)
}

// htmlWideQuery is a preview of exactly n bytes whose names differ between
// families, so the fixture does not compress better than real SQL.
func htmlWideQuery(seed, n int) string {
	words := []string{"user", "order", "session", "country", "device", "amount", "status", "event", "region", "channel", "price", "stock", "visit", "campaign", "refund", "tenant"}
	state := uint64(seed + 1)
	next := func(mod int) int {
		state = state*6_364_136_223_846_793_005 + 1_442_695_040_888_963_407
		return int((state >> 33) % uint64(mod))
	}
	name := func() string { return words[next(16)] + "_" + words[next(16)] + fmt.Sprint(next(100)) }
	var b strings.Builder
	b.WriteString("SELECT ")
	for b.Len() < n {
		fmt.Fprintf(&b, "sumIf(%s, %s >= ? AND %s < ?) AS %s, ", name(), name(), name(), name())
	}
	return b.String()[:n]
}
