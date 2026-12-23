package analysis

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/coltconsulting/click-dog/internal/model"
)

//go:embed htmltmpl
var htmlFiles embed.FS

var (
	htmlTemplate = template.Must(template.New("report.tmpl").ParseFS(htmlFiles, "htmltmpl/report.tmpl"))
	htmlCSS      = mustReadHTMLFile("htmltmpl/base.css")
	htmlTooltip  = mustReadHTMLFile("htmltmpl/tooltip.js")
)

func mustReadHTMLFile(name string) string {
	data, err := htmlFiles.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// maxTablePreviewRunes shortens previews in the families table, where a cell
// shows one line. Finding cards and the embedded JSON keep the full preview.
const maxTablePreviewRunes = 120

// RenderJSON renders the report as `--format json` prints it.
func RenderJSON(report AnalysisReport) (string, error) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data) + "\n", nil
}

// RenderHTML renders the report as one page. It needs no
// network access and is complete without JavaScript, which only adds tooltips.
// The same report always renders to the same bytes.
func RenderHTML(report AnalysisReport) (string, error) {
	payload, err := embeddedJSON(report)
	if err != nil {
		return "", err
	}
	page := buildHTMLPage(report)
	page.JSON = payload

	var b bytes.Buffer
	if err := htmlTemplate.Execute(&b, page); err != nil {
		return "", err
	}
	return b.String(), nil
}

// embeddedJSON packs the exact `--format json` output, gzip-compressed and
// base64-encoded. At the default limits the plain text is several hundred
// kilobytes, more than the rest of the page, and most of it repeats.
func embeddedJSON(report AnalysisReport) (template.HTML, error) {
	data, err := RenderJSON(report)
	if err != nil {
		return "", err
	}
	var packed bytes.Buffer
	zip, err := gzip.NewWriterLevel(&packed, gzip.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := zip.Write([]byte(data)); err != nil {
		return "", err
	}
	if err := zip.Close(); err != nil {
		return "", err
	}
	return template.HTML(base64.StdEncoding.EncodeToString(packed.Bytes())), nil // #nosec G203 -- base64 holds no markup
}

type htmlPage struct {
	CSP    string
	CSS    template.CSS
	Script template.JS
	JSON   template.HTML

	Title    string
	Heading  string
	Lede     string
	Header   []htmlMeta
	Notices  []string
	Coverage htmlCoverage

	Severities      []htmlSeverityTile
	FamilyCount     int
	FamiliesFlagged int

	FindingsTitle string
	ResourceChart *htmlResourceChart
	ResourceNote  string
	Findings      []htmlFinding
	HasDrilldown  bool // a card gives a command
	Redacted      bool
	Families      []htmlFamilyRow
	NoFamilies    string // shown where the families would be
	Generated     string
}

type htmlMeta struct {
	Name, Value string
	Mono        bool
}

type htmlCoverage struct {
	NormalizedOK bool
	RollupsOK    bool
	RollupNote   string
	SampleValue  string
	SampleNote   string
	QueryID      *htmlMeter
	QueryIDCount string
	QueryIDNote  string
}

type htmlSeverityTile struct {
	Severity htmlSeverity
	Count    int
	By       string
}

// htmlSeverity pairs the severity's CSS class with its label: severity is
// always shown as shape and text as well as color.
type htmlSeverity struct{ Class, Label string }

type htmlFinding struct {
	Anchor         string
	Severity       htmlSeverity
	Analyzer       string
	FamilyID       string
	FamilyAnchor   string
	Title          string
	Summary        string
	Query          string
	Recommendation []htmlText
	Drilldown      string
	DrilldownNote  string
	Evidence       htmlEvidence
}

// htmlText is one run of prose; Code marks a `backquoted` command.
type htmlText struct {
	Text string
	Code bool
}

type htmlFamilyRow struct {
	Anchor     string
	FamilyID   string
	Query      string
	Executions string
	P99        string
	Metrics    []htmlFamilyMetric // in metricFormats order
	TopUser    string
	TopTable   string
	Findings   []htmlFindingChip
}

type htmlFamilyMetric struct{ Value, Ratio string }

type htmlFindingChip struct {
	Anchor   string
	Severity htmlSeverity
	Analyzer string
}

func buildHTMLPage(report AnalysisReport) htmlPage {
	rollups := make([]model.QueryFamilyRollup, len(report.Families))
	familyIndex := make(map[string]int, len(report.Families))
	for i, family := range report.Families {
		rollups[i] = family.rollup()
		familyIndex[family.FamilyID] = i
	}

	scope := report.Config.ClickHouseHost
	if report.Config.UseClusterQueries && report.Config.ClickHouseCluster != "" {
		scope = report.Config.ClickHouseCluster
	}
	page := htmlPage{
		CSP:           htmlContentPolicy(),
		CSS:           template.CSS(htmlCSS),    // #nosec G203 -- embedded file
		Script:        template.JS(htmlTooltip), // #nosec G203 -- embedded file
		Title:         "Query analysis: " + scope + ", " + formatWindow(report.Window),
		Heading:       "Query analysis, " + formatLookback(report.Config.Lookback) + " on " + scope,
		Lede:          reportLede(report),
		Header:        reportHeader(report),
		Notices:       reportNotices(report),
		Coverage:      buildCoverage(report),
		Redacted:      report.Config.RedactDimensions,
		FamilyCount:   len(report.Families),
		FindingsTitle: plural(len(report.Findings), "finding", "findings"),
		ResourceChart: buildResourceChart(report.Families, rollups),
		Generated:     report.GeneratedAt.UTC().Format("2006-01-02 15:04:05") + " UTC",
	}
	if len(report.Findings) == 0 {
		page.FindingsTitle = "No findings"
	}
	page.NoFamilies = "No query families matched this window."
	if !report.Coverage.QueryFamilyRollupsSupported {
		page.NoFamilies = "Query families are unavailable on this ClickHouse, so none were compared."
	}
	page.ResourceNote = "Ratio to peer median, " + plural(len(report.Families), "family", "families")

	anchors := make(map[string]int, len(report.Findings))
	for i, finding := range report.Findings {
		anchors[finding.ID] = i
		var family *ReportFamily
		card := buildFindingCard(i, finding, report.Config)
		if at, ok := familyIndex[finding.FamilyID]; ok {
			family = &report.Families[at]
			card.FamilyAnchor = fmt.Sprintf("q%d", at+1)
			if n := len(family.MemberHashes); n > 1 && card.Drilldown != "" {
				card.DrilldownNote = fmt.Sprintf("One of %d exact queries in this family.", n)
			}
		}
		card.Evidence = buildEvidence(finding, family)
		page.HasDrilldown = page.HasDrilldown || card.Drilldown != ""
		page.Findings = append(page.Findings, card)
	}
	for i, family := range report.Families {
		if len(family.FindingIDs) > 0 {
			page.FamiliesFlagged++
		}
		page.Families = append(page.Families, buildFamilyRow(i, family, report, rollups, anchors))
	}
	page.Severities = severityTiles(report.Findings)
	return page
}

// htmlContentPolicy blocks every network request and every script except the
// embedded tooltip, so a value that was not escaped still could not run a
// script or send the report anywhere.
func htmlContentPolicy() string {
	sum := sha256.Sum256([]byte(htmlTooltip))
	return "default-src 'none'; style-src 'unsafe-inline'; script-src 'sha256-" +
		base64.StdEncoding.EncodeToString(sum[:]) + "'; base-uri 'none'; form-action 'none'"
}

func reportLede(report AnalysisReport) string {
	families := plural(report.Coverage.QueryFamilyCount, "query family", "query families")
	if len(report.Findings) == 0 {
		return "No findings across " + families + "."
	}
	return plural(len(report.Findings), "finding", "findings") + " across " + families +
		". Most severe: " + report.Findings[0].Title + "."
}

func reportHeader(report AnalysisReport) []htmlMeta {
	cfg := report.Config
	host := cfg.ClickHouseHost
	if cfg.UseClusterQueries {
		host += ", cluster queries on"
	}
	meta := []htmlMeta{
		{Name: "Window", Value: formatWindow(report.Window), Mono: true},
		{Name: "Host", Value: host, Mono: true},
	}
	if cfg.ConfigPath != "" {
		meta = append(meta, htmlMeta{Name: "Config", Value: cfg.ConfigPath, Mono: true})
	}
	redacted := "users, clients, client hosts and tables shown"
	if cfg.RedactDimensions {
		redacted = "users, clients, client hosts and table lists redacted"
	}
	meta = append(meta, htmlMeta{Name: "Limits", Value: fmt.Sprintf("at least %s, up to %s, %s",
		plural(int(cfg.MinExecutions), "execution", "executions"),
		plural(cfg.FamilyLimit, "exact query", "exact queries"), redacted)})
	if c := report.Comparison; c != nil {
		meta = append(meta,
			htmlMeta{Name: "Baseline", Value: fmt.Sprintf("%s, %s, %s", c.Status, c.BaselineID, formatWindow(c.BaselineWindow)), Mono: true},
			htmlMeta{Name: "Matched", Value: fmt.Sprintf("%s in both windows, %d only now, %d only in the baseline",
				plural(c.Counts.MatchedHashes, "exact query", "exact queries"), c.Counts.CurrentOnlyHashes, c.Counts.BaselineOnlyHashes)})
	}
	return meta
}

// reportNotices lists everything that limits the report:
// config warnings, data gaps, an unusable baseline, and failed analyzers.
func reportNotices(report AnalysisReport) []string {
	notices := append([]string(nil), report.Coverage.Warnings...)
	if report.Comparison != nil {
		if report.Comparison.Status != ComparisonCompatible {
			notices = append(notices, fmt.Sprintf("The baseline is %s, so regressions were not checked.", report.Comparison.Status))
		}
		notices = append(notices, report.Comparison.Warnings...)
	}
	for _, run := range report.AnalyzerRuns {
		if run.Error != "" {
			notices = append(notices, fmt.Sprintf("Analyzer %s reported an error: %s", run.Name, run.Error))
		}
	}
	notices = append(notices, report.Warnings...)
	for i := range notices {
		notices[i] = displayText(notices[i])
	}
	return notices
}

func buildCoverage(report AnalysisReport) htmlCoverage {
	cov := report.Coverage
	exact := 0
	for _, family := range report.Families {
		exact += len(family.MemberHashes)
	}
	out := htmlCoverage{
		NormalizedOK: cov.NormalizedQuerySupported,
		RollupsOK:    cov.QueryFamilyRollupsSupported,
		RollupNote: fmt.Sprintf("%s from %s.", plural(cov.QueryFamilyCount, "family", "families"),
			plural(exact, "exact query", "exact queries")),
		SampleValue: "Unavailable",
		SampleNote:  "Attribution and query ID coverage were not checked.",
		QueryIDNote: "No spans to measure.",
	}
	if !cov.SpanSampleAvailable {
		return out
	}
	out.SampleValue = formatCount(uint64(max(cov.SpanSampleSize, 0)))
	out.SampleNote = "Attribution and query ID coverage are measured on this sample."
	if cov.SpanSampleSize == 0 {
		return out
	}
	out.QueryIDCount = fmt.Sprintf("%s of %s", formatCount(uint64(max(cov.SpansWithQueryID, 0))), out.SampleValue)
	meter := newMeter("clickhouse.query_id", cov.QueryIDRatio, coverageQueryIDRatioThreshold, 1,
		out.QueryIDCount+" sampled query spans have clickhouse.query_id")
	out.QueryID = &meter
	out.QueryIDNote = ""
	if cov.SpanSampleSize < coverageQueryIDMinSampleSpans {
		out.QueryIDNote = fmt.Sprintf("Not judged: fewer than %d spans.", coverageQueryIDMinSampleSpans)
	}
	return out
}

func severityOf(s Severity) htmlSeverity {
	switch s {
	case SeverityCritical:
		return htmlSeverity{Class: "crit", Label: "Critical"}
	case SeverityWarning:
		return htmlSeverity{Class: "warn", Label: "Warning"}
	case SeverityInfo:
		return htmlSeverity{Class: "info", Label: "Info"}
	default:
		return htmlSeverity{Class: "info", Label: string(s)}
	}
}

func severityTiles(findings []Finding) []htmlSeverityTile {
	tiles := make([]htmlSeverityTile, 0, 3)
	for _, severity := range []Severity{SeverityCritical, SeverityWarning, SeverityInfo} {
		tile := htmlSeverityTile{Severity: severityOf(severity)}
		var order []string
		counts := make(map[string]int)
		for _, finding := range findings { // report order groups analyzers
			if finding.Severity != severity {
				continue
			}
			if counts[finding.Analyzer] == 0 {
				order = append(order, finding.Analyzer)
			}
			counts[finding.Analyzer]++
			tile.Count++
		}
		for i, analyzer := range order {
			order[i] = fmt.Sprintf("%s %d", analyzer, counts[analyzer])
		}
		tile.By = strings.Join(order, ", ")
		tiles = append(tiles, tile)
	}
	return tiles
}

func buildFindingCard(i int, finding Finding, cfg ReportConfig) htmlFinding {
	card := htmlFinding{
		Anchor:         fmt.Sprintf("f%d", i+1),
		Severity:       severityOf(finding.Severity),
		Analyzer:       finding.Analyzer,
		FamilyID:       finding.FamilyID,
		Title:          displayText(finding.Title),
		Summary:        displayText(finding.Summary),
		Query:          displayText(finding.RepresentativeQuery),
		Recommendation: splitCode(finding.Recommendation),
	}
	if len(finding.NormalizedQueryHashes) > 0 {
		card.Drilldown = recentRunsCommand(finding.NormalizedQueryHashes[0], cfg)
	}
	return card
}

// recentRunsCommand lists a query's slowest recent runs with the config and
// window the report used.
func recentRunsCommand(hash string, cfg ReportConfig) string {
	command := "click-dog analyze trace"
	if cfg.ConfigPath != "" {
		command += " --config " + shellWord(cfg.ConfigPath)
	}
	if lookback, err := time.ParseDuration(cfg.Lookback); err == nil && lookback > 0 {
		command += " --lookback " + compactDuration(lookback)
	}
	return command + " --normalized-query-hash " + hash
}

// splitCode turns `backquoted` commands in analyzer prose into code runs.
func splitCode(s string) []htmlText {
	parts := strings.Split(s, "`")
	if len(parts)%2 == 0 { // unbalanced: leave the text as written
		return []htmlText{{Text: s}}
	}
	var out []htmlText
	for i, part := range parts {
		if part != "" {
			out = append(out, htmlText{Text: part, Code: i%2 == 1})
		}
	}
	return out
}

func buildFamilyRow(i int, family ReportFamily, report AnalysisReport, rollups []model.QueryFamilyRollup, anchors map[string]int) htmlFamilyRow {
	row := htmlFamilyRow{
		Anchor:     fmt.Sprintf("q%d", i+1),
		FamilyID:   family.FamilyID,
		Query:      truncateRunes(displayText(family.RepresentativeQuery), maxTablePreviewRunes),
		Executions: formatCount(family.ExecutionCount),
		P99:        formatMillis(family.P99DurationMs),
	}
	for _, mf := range metricFormats {
		score := scoreResourceMetric(rollups, i, resourceMetric(mf.key))
		cell := htmlFamilyMetric{Value: mf.format(score.value)}
		if score.median > 0 && score.value > 0 {
			cell.Ratio = formatPeerRatio(score.ratio, resourceMetric(mf.key).ratio)
		}
		row.Metrics = append(row.Metrics, cell)
	}
	if users := family.Dimensions[skewDimensions[0].name]; len(users) > 0 {
		row.TopUser = dimensionText(users[0].Value)
	}
	if len(family.TopTables) > 0 {
		row.TopTable = DisplayName(family.TopTables[0])
	}
	seen := make(map[string]bool)
	for _, id := range family.FindingIDs {
		at, ok := anchors[id]
		if !ok || seen[report.Findings[at].Analyzer] {
			continue // one chip per analyzer; it links to the most severe card
		}
		seen[report.Findings[at].Analyzer] = true
		row.Findings = append(row.Findings, htmlFindingChip{
			Anchor:   fmt.Sprintf("f%d", at+1),
			Severity: severityOf(report.Findings[at].Severity),
			Analyzer: report.Findings[at].Analyzer,
		})
	}
	return row
}
