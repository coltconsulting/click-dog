package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/coltconsulting/click-dog/internal/analysis"
	"github.com/coltconsulting/click-dog/internal/clickhouse"
	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/datadog"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/model"
	"github.com/coltconsulting/click-dog/internal/processor"
	"github.com/coltconsulting/click-dog/internal/queryfamily"
	"github.com/coltconsulting/click-dog/internal/webhook"
)

// defaultAnalysisSpanSampleLimit is the auto span sample size, capped down to
// monitor.max_spans_per_cycle so the default analysis cost stays aligned with
// the operator's existing span-ingestion posture.
const defaultAnalysisSpanSampleLimit = 1000

const analysisPolicyExitCode = 3

type analysisFailOn string

const (
	failOnNone     analysisFailOn = "none"
	failOnCritical analysisFailOn = "critical"
	failOnWarning  analysisFailOn = "warning"
)

const analyzeUsage = `click-dog analyze — local, read-only query analysis reports

Usage:
  click-dog analyze <subcommand> [flags]

Subcommands:
  queries  Analyze recent query families and emit findings
  trace    Drill down from a query ID to its native trace spans

Run "click-dog analyze queries --help" or "click-dog analyze trace --help" for flags.
`

// runAnalyze dispatches the `analyze` subcommand family and returns the process
// exit code instead of exiting, so usage and dispatch behavior stay
// unit-testable. The subcommand registry in main.go performs the single os.Exit.
func runAnalyze(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(errOut, analyzeUsage)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		_, _ = fmt.Fprint(out, analyzeUsage)
		return 0
	case "queries":
		return runAnalyzeQueries(args[1:], out, errOut)
	case "trace":
		return runAnalyzeTrace(args[1:], out, errOut)
	}
	_, _ = fmt.Fprintf(errOut, "click-dog analyze: unknown command %q\n\n", args[0])
	_, _ = fmt.Fprint(errOut, analyzeUsage)
	return 2
}

// analyzeQueriesOptions carries the parsed `analyze queries` flags into the
// input bridge.
type analyzeQueriesOptions struct {
	Lookback           time.Duration
	Timeout            time.Duration
	RedactDimensions   bool
	MinExecutions      uint64
	FamilyLimit        int
	SpanSampleLimit    int
	QueryPreviewLength int
	BaselinePath       string
	SaveBaselinePath   string
	FailOn             analysisFailOn
	Notify             bool

	// labels, when set, is the labeler of a larger report that embeds this
	// analysis (the trace drilldown's findings), so a redacted value keeps
	// one label across that report. When nil, redaction uses a fresh one.
	labels *dimensionLabeler

	// errOut, when set, receives the ClickHouse error text a redacted report
	// leaves out.
	errOut io.Writer
}

func runAnalyzeQueries(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("analyze queries", flag.ContinueOnError)
	fs.SetOutput(errOut)
	configPath := fs.String("config", config.DefaultConfigFlag, "Path to configuration file")
	lookback := fs.Duration("lookback", time.Hour, "Analysis window ending at command start (e.g. 1h, 30m)")
	timeout := fs.Duration("timeout", 2*time.Minute, "Command-level timeout for the full analysis run")
	format := fs.String("format", "table", "Output format: table, json, or html")
	output := fs.String("output", "", "Write the report to this path instead of stdout")
	redact := fs.Bool("redact-dimensions", false, "Replace user, client, and host values and table lists with labels; normalized queries still name tables")
	minExecutions := fs.Uint64("min-executions", 3, "Minimum executions for exact query-family groups")
	familyLimit := fs.Int("family-limit", 200, "Exact normalized groups fetched before rollup, up to 1000")
	spanSampleLimit := fs.Int("span-sample-limit", 0, "Max query spans sampled for attribution and coverage (0 = auto)")
	previewLength := fs.Int("query-preview-length", 500, "Max normalized-query preview length, up to 2000")
	baselinePath := fs.String("baseline", "", "Compare this window with an analysis.baseline.v1 artifact")
	saveBaselinePath := fs.String("save-baseline", "", "Atomically save this window as an analysis.baseline.v1 artifact")
	failOn := fs.String("fail-on", string(failOnNone), "Policy threshold: none, critical, or warning (threshold exit = 3)")
	notify := fs.Bool("notify", false, "Synchronously notify every enabled analysis_findings destination")

	fs.Usage = func() {
		_, _ = fmt.Fprintf(errOut, `click-dog analyze queries — deterministic local query analysis

Usage:
  click-dog analyze queries [flags]

Builds a bounded, read-only analysis report from system.query_log and
system.opentelemetry_span_log: query-family resource outliers, log_comment
attribution gaps, user/client/host skew, and coverage prerequisites. No
exporter connections are opened and nothing is written to ClickHouse. Config
loading still expands env vars and reads configured *_file secret fields.

Use --save-baseline to capture an explicit known-good window, or --baseline to
compare a later non-overlapping window without modifying the artifact.

Use --format html with --output to write the report as a web page. It opens
offline and also holds the JSON report.

JSON and HTML reports contain normalized SQL and dimension values, which can
reveal table names and who runs which queries. Treat them like logs and traces.

Flags:
`)
		printFlagDefaults(errOut, fs)
	}

	if err := fs.Parse(args); err != nil {
		// -h/--help is a deliberate request: flag already printed usage, so
		// exit 0 like the ExitOnError subcommands do. Other parse errors are
		// bad CLI usage.
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := rejectLeftoverArgs("click-dog analyze queries", fs, args); err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2
	}
	if *format != "table" && *format != "json" && *format != "html" {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: invalid --format %q (want table, json, or html)\n", *format)
		return 2
	}
	if *lookback <= 0 {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: --lookback must be positive\n")
		return 2
	}
	if *timeout <= 0 {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: --timeout must be positive\n")
		return 2
	}
	if *baselinePath != "" && *saveBaselinePath != "" {
		_, _ = fmt.Fprintln(errOut, "click-dog analyze queries: --baseline and --save-baseline are mutually exclusive")
		return 2
	}
	parsedFailOn, err := parseAnalysisFailOn(*failOn)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: %v\n", err)
		return 2
	}
	parsedOpts := analyzeQueriesOptions{BaselinePath: *baselinePath, SaveBaselinePath: *saveBaselinePath}
	if err := validateAnalysisArtifactPaths(parsedOpts, *output); err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: %v\n", err)
		return 2
	}

	cfg, resolvedPath, err := loadConfig(*configPath)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: %v\n", err)
		return 1
	}

	// The reader is the only connection the command opens: no exporters,
	// metrics/health servers, leader election, or circuit breaker.
	reader, err := clickhouse.NewClickHouseReader(cfg.ClickHouse, cfg.Filters)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: %v\n", err)
		return 1
	}
	defer func() { _ = reader.Close() }()

	opts := analyzeQueriesOptions{
		Lookback:           *lookback,
		Timeout:            *timeout,
		RedactDimensions:   *redact,
		MinExecutions:      *minExecutions,
		FamilyLimit:        *familyLimit,
		SpanSampleLimit:    *spanSampleLimit,
		QueryPreviewLength: *previewLength,
		BaselinePath:       *baselinePath,
		SaveBaselinePath:   *saveBaselinePath,
		FailOn:             parsedFailOn,
		Notify:             *notify,
	}
	return analyzeQueriesWithSource(reader, cfg, resolvedPath, opts, *format, *output, out, errOut)
}

// analyzeQueriesWithSource runs the report against any queryAnalysisSource.
// Split from runAnalyzeQueries so tests can drive the full report path with a
// fake source instead of a live ClickHouse.
func analyzeQueriesWithSource(src queryAnalysisSource, cfg *config.Config, resolvedPath string, opts analyzeQueriesOptions, format, outputPath string, out, errOut io.Writer) int {
	return analyzeQueriesWithSourceAndDestinations(src, cfg, resolvedPath, opts, format, outputPath, out, errOut, analysisNotificationDestinations)
}

type analysisNotificationDestinationFactory func(*config.Config) ([]analysisNotificationDestination, error)

func analyzeQueriesWithSourceAndDestinations(src queryAnalysisSource, cfg *config.Config, resolvedPath string, opts analyzeQueriesOptions, format, outputPath string, out, errOut io.Writer, destinationFactory analysisNotificationDestinationFactory) int {
	if err := validateAnalysisArtifactPaths(opts, outputPath); err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()

	end := time.Now().UTC().Truncate(time.Second)
	window := analysis.AnalysisWindow{Start: end.Add(-opts.Lookback), End: end}

	opts.errOut = errOut
	input, err := buildAnalysisInput(ctx, src, cfg, resolvedPath, opts, window)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: %v\n", err)
		return 1
	}
	compatibility := buildBaselineCompatibility(cfg, opts, input.Coverage, src.QueryLogOperationSupported())
	if opts.BaselinePath != "" {
		baseline, err := analysis.LoadBaseline(opts.BaselinePath)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: load baseline: %v\n", err)
			return 1
		}
		comparison := analysis.BuildBaselineComparison(input, baseline, compatibility)
		input.Comparison = &comparison
	}
	if opts.SaveBaselinePath != "" {
		if !input.Coverage.NormalizedQuerySupported || !input.Coverage.QueryFamilyRollupsSupported {
			_, _ = fmt.Fprintln(errOut, "click-dog analyze queries: build baseline: normalized query-family rollups are required")
			return 1
		}
		baseline, err := analysis.BuildBaseline(input, end, compatibility)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: build baseline: %v\n", err)
			return 1
		}
		if err := analysis.WriteBaselineAtomic(opts.SaveBaselinePath, baseline); err != nil {
			_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: write baseline: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(errOut, "baseline %s saved to %s\n", baseline.BaselineID, opts.SaveBaselinePath)
	}

	warnings := append(append([]string{}, cfg.EnvWarnings...), cfg.ValidationWarnings...)
	registry := analysis.NewRegistry()
	if input.Comparison != nil {
		registry = analysis.NewRegistryWithRegression()
	}
	report := analysis.BuildReport(ctx, registry, input, end, warnings)

	rendered, err := renderAnalysisReport(report, format)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: render report: %v\n", err)
		return 1
	}

	// Env and validation warnings print above human table output; JSON and HTML
	// already carry them inside the report. With --output, stdout stays quiet, so
	// the warnings go to stderr instead.
	if format == "table" && len(report.Warnings) > 0 {
		if outputPath == "" {
			for _, w := range report.Warnings {
				_, _ = fmt.Fprintf(out, "warning: %s\n", w)
			}
			_, _ = fmt.Fprintln(out)
		} else {
			for _, w := range report.Warnings {
				_, _ = fmt.Fprintf(errOut, "warning: %s\n", w)
			}
		}
	}

	if err := writeAnalysisOutput(rendered, outputPath, out); err != nil {
		_, _ = fmt.Fprintf(errOut, "click-dog analyze queries: write report: %v\n", err)
		return 1
	}

	if opts.Notify {
		summary, err := analysis.BuildNotificationSummary(report, input.Comparison)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "Notification: failed to build privacy summary: %v\n", err)
			return 1
		}
		destinations, err := destinationFactory(cfg)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "Notification: %v\n", err)
			return 1
		}
		if len(destinations) == 0 {
			_, _ = fmt.Fprintln(errOut, "Notification: no destination is enabled for analysis_findings; enable webhook with that event or datadog_events")
			return 1
		}
		if deliverAnalysisNotifications(ctx, summary, destinations, errOut) {
			return 1
		}
	}

	failOn := opts.FailOn
	if failOn == "" {
		failOn = failOnNone
	}
	if analysisPolicyReached(report, failOn) {
		_, _ = fmt.Fprintf(errOut, "Policy: FAIL (--fail-on %s)\n", failOn)
		return analysisPolicyExitCode
	}
	if failOn != failOnNone {
		_, _ = fmt.Fprintf(errOut, "Policy: PASS (--fail-on %s)\n", failOn)
	}
	return 0
}

func parseAnalysisFailOn(value string) (analysisFailOn, error) {
	switch analysisFailOn(value) {
	case failOnNone, failOnCritical, failOnWarning:
		return analysisFailOn(value), nil
	default:
		return "", fmt.Errorf("invalid --fail-on %q (want none, critical, or warning)", value)
	}
}

func analysisPolicyReached(report analysis.AnalysisReport, failOn analysisFailOn) bool {
	for _, finding := range report.Findings {
		switch failOn {
		case failOnCritical:
			if finding.Severity == analysis.SeverityCritical {
				return true
			}
		case failOnWarning:
			if finding.Severity == analysis.SeverityCritical || finding.Severity == analysis.SeverityWarning {
				return true
			}
		}
	}
	return false
}

type analysisNotificationDestination struct {
	name string
	send func(context.Context, analysis.NotificationSummary) error
}

func analysisNotificationDestinations(cfg *config.Config) ([]analysisNotificationDestination, error) {
	var destinations []analysisNotificationDestination
	wh := webhook.NewWebhookNotifier(cfg.Webhook)
	if wh.Handles(webhook.EventAnalysisFindings) {
		destinations = append(destinations, analysisNotificationDestination{
			name: "webhook",
			send: wh.NotifyAnalysis,
		})
	}
	if cfg.DatadogEvents.Enabled {
		client, err := datadog.NewEventClient(cfg.DatadogEvents)
		if err != nil {
			return nil, fmt.Errorf("invalid Datadog Events destination: %v", err)
		}
		destinations = append(destinations, analysisNotificationDestination{
			name: "datadog_events",
			send: client.Send,
		})
	}
	return destinations, nil
}

// deliverAnalysisNotifications returns true when any destination failed. It
// never stops after a failure: every configured destination gets an outcome.
func deliverAnalysisNotifications(ctx context.Context, summary analysis.NotificationSummary, destinations []analysisNotificationDestination, errOut io.Writer) bool {
	failed := false
	for _, destination := range destinations {
		if summary.EligibleFindingCount == 0 {
			_, _ = fmt.Fprintf(errOut, "Notification: %s skipped (no eligible findings)\n", destination.name)
			continue
		}
		if err := destination.send(ctx, summary); err != nil {
			_, _ = fmt.Fprintf(errOut, "Notification: %s failed: %v\n", destination.name, err)
			failed = true
			continue
		}
		if destination.name == "datadog_events" {
			_, _ = fmt.Fprintln(errOut, "Notification: datadog_events accepted by intake (monitor evaluation and notification are not confirmed)")
		} else {
			_, _ = fmt.Fprintf(errOut, "Notification: %s sent\n", destination.name)
		}
	}
	return failed
}

func validateAnalysisArtifactPaths(opts analyzeQueriesOptions, outputPath string) error {
	if opts.BaselinePath != "" && opts.SaveBaselinePath != "" {
		return fmt.Errorf("--baseline and --save-baseline are mutually exclusive")
	}
	if outputPath == "" {
		return nil
	}
	artifacts := []struct {
		flag string
		path string
	}{
		{flag: "--baseline", path: opts.BaselinePath},
		{flag: "--save-baseline", path: opts.SaveBaselinePath},
	}
	for _, artifact := range artifacts {
		if artifact.path != "" && sameAnalysisArtifactPath(artifact.path, outputPath) {
			return fmt.Errorf("%s and --output must refer to different files", artifact.flag)
		}
	}
	return nil
}

func sameAnalysisArtifactPath(a, b string) bool {
	canonical := func(path string) string {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return filepath.Clean(path)
		}
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			return resolved
		}
		if parent, err := filepath.EvalSymlinks(filepath.Dir(absolute)); err == nil {
			return filepath.Join(parent, filepath.Base(absolute))
		}
		return filepath.Clean(absolute)
	}
	if canonical(a) == canonical(b) {
		return true
	}
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}

// queryAnalysisSource is the implementation seam between the command/input
// bridge and *clickhouse.ClickHouseReader. It is intentionally not part of
// the internal/analysis API.
type queryAnalysisSource interface {
	QueryLogNormalizedSupported() bool
	// QueryLogOperationSupported reports whether query_kind exists on every
	// server read, which lets the reads leave out async insert flushes.
	QueryLogOperationSupported() bool
	FetchQueryFamilyRollups(ctx context.Context, opts clickhouse.QueryFamilyRollupOptions) ([]model.QueryFamilyRollup, error)
	FetchOpenTelemetrySpansWithOpts(ctx context.Context, minTraceDurationMs int, lookback time.Duration, limit int, opts clickhouse.FetchOpts) ([]model.OpenTelemetrySpan, error)
	FetchQueryLogByQueryIDs(ctx context.Context, queryIDs []string, lookbackDays int, earliestStartUs uint64) (map[string][]model.QueryLog, error)
	FetchQueryFamilyDimensionCounts(ctx context.Context, opts clickhouse.QueryFamilyDimensionCountOptions) ([]clickhouse.QueryFamilyDimensionCount, error)
	processor.TraceQueryReader
}

// buildAnalysisInput translates concrete reader calls into the pure
// analysis.AnalysisInput. Rollups failing with ErrQueryFamilyRollupsUnsupported
// and span sampling failures degrade to coverage findings/warnings; other
// query errors fail the command.
func buildAnalysisInput(ctx context.Context, src queryAnalysisSource, cfg *config.Config, resolvedPath string, opts analyzeQueriesOptions, window analysis.AnalysisWindow) (analysis.AnalysisInput, error) {
	input := analysis.AnalysisInput{
		Window: window,
		Config: buildAnalysisReportConfig(cfg, resolvedPath, opts),
	}
	cov := analysis.CoverageSummary{
		NormalizedQuerySupported:    src.QueryLogNormalizedSupported(),
		QueryFamilyRollupsSupported: true,
	}

	families, err := src.FetchQueryFamilyRollups(ctx, clickhouse.QueryFamilyRollupOptions{
		StartTime:         window.Start,
		EndTime:           window.End,
		MinExecutionCount: opts.MinExecutions,
		ExactGroupLimit:   opts.FamilyLimit,
		MaxPreviewLength:  opts.QueryPreviewLength,
	})
	switch {
	case errors.Is(err, clickhouse.ErrQueryFamilyRollupsUnsupported):
		// Not a command failure: the report continues with whatever
		// lower-fidelity inputs are available.
		cov.QueryFamilyRollupsSupported = false
	case err != nil:
		return input, fmt.Errorf("query family rollups failed: %w", err)
	}
	input.Families = families
	cov.QueryFamilyCount = len(families)

	spanLimit := resolveAnalysisSpanSampleLimit(opts.SpanSampleLimit, cfg.Monitor.MaxSpansPerCycle)
	input.Config.SpanSampleLimit = spanLimit
	lookbackDays := analysisQueryLogLookbackDays(opts.Lookback)
	cov.QueryLogByIDLookbackDays = lookbackDays

	// The sample holds only `query` spans. They alone carry
	// clickhouse.query_id and log_comment, and with dozens of child spans per
	// query a limit spent on every span would leave a few dozen queries from
	// the newest traces: too few for the query-ID ratio's 50-span minimum or
	// for attribution to reach older families in the window.
	spans, err := src.FetchOpenTelemetrySpansWithOpts(ctx, cfg.Monitor.MinTraceDurationMs, opts.Lookback, spanLimit, clickhouse.FetchOpts{
		MaxTraceDurationMs:  cfg.Monitor.MaxTraceDurationMs,
		MinSpanDurationMs:   cfg.Monitor.MinSpanDurationMs,
		MaxSpanDurationMs:   cfg.Monitor.MaxSpanDurationMs,
		BlacklistOperations: cfg.Filters.BlacklistOperations,
		QuerySpansOnly:      true,
	})
	if err == nil {
		// The ClickHouse reader applies the query-log filters in SQL; the span
		// sample needs the same per-trace decision scheduled export makes, so
		// attribution never counts a span the filters would withhold.
		spans, err = allowedAnalysisSpans(ctx, src, cfg, spans, lookbackDays)
	}
	if err != nil {
		// The core family/resource report remains useful without span
		// samples; record the gap and skip attribution.
		cov.Warnings = append(cov.Warnings, readWarning("span sampling unavailable", err, opts.RedactDimensions, opts.errOut))
	} else {
		cov.SpanSampleAvailable = true
		cov.SpanSampleSize = len(spans)
		for i := range spans {
			if spans[i].Attributes["clickhouse.query_id"] != "" {
				cov.SpansWithQueryID++
			}
		}
		if cov.SpanSampleSize > 0 {
			cov.QueryIDRatio = float64(cov.SpansWithQueryID) / float64(cov.SpanSampleSize)
		}

		attribution, err := buildAttributionCoverage(ctx, src, spans, families, lookbackDays)
		if err != nil {
			cov.Warnings = append(cov.Warnings, readWarning("query_log enrichment unavailable, attribution analysis skipped", err, opts.RedactDimensions, opts.errOut))
		}
		input.AttributionByFamily = attribution
		cov.AttributionFamilyCount = len(attribution)
	}

	if cov.QueryFamilyRollupsSupported && len(families) > 0 {
		members := make([][]uint64, len(families))
		for i := range families {
			members[i] = families[i].MemberHashesSorted
		}
		counts, err := src.FetchQueryFamilyDimensionCounts(ctx, clickhouse.QueryFamilyDimensionCountOptions{
			StartTime: window.Start,
			EndTime:   window.End,
			Families:  members,
		})
		if err != nil {
			return input, fmt.Errorf("query family dimension counts failed: %w", err)
		}
		input.DimensionsByFamily = buildDimensionBreakdowns(families, counts)
	}

	if opts.RedactDimensions {
		labels := opts.labels
		if labels == nil {
			labels = newDimensionLabeler()
		}
		redactDimensionBreakdowns(input.DimensionsByFamily, labels)
		input.Families = redactFamilyTables(input.Families, labels)
	}

	input.Coverage = cov
	return input, nil
}

// readWarning describes a failed read. ClickHouse errors can quote users,
// hosts, and query text, so a redacted report carries only the exception code
// and the full error goes to stderr.
func readWarning(what string, err error, redact bool, errOut io.Writer) string {
	if !redact {
		return fmt.Sprintf("%s: %v", what, err)
	}
	if errOut != nil {
		_, _ = fmt.Fprintf(errOut, "warning: %s: %v\n", what, err)
	}
	if code, ok := clickhouse.ExceptionCode(err); ok {
		return fmt.Sprintf("%s: ClickHouse error code %d (details redacted)", what, code)
	}
	return what + " (details redacted)"
}

// redactFamilyTables labels each family's table list. ClickHouse masks some
// identifiers in a normalized query, such as names with several digits, and
// the table list would show them. The families are copied, not changed.
func redactFamilyTables(families []model.QueryFamilyRollup, labels *dimensionLabeler) []model.QueryFamilyRollup {
	redacted := append([]model.QueryFamilyRollup(nil), families...)
	for i := range redacted {
		tables := make([]string, len(redacted[i].Stats.TopTables))
		for j, table := range redacted[i].Stats.TopTables {
			tables[j] = labels.label("table", table)
		}
		redacted[i].Stats.TopTables = tables
	}
	return redacted
}

// allowedAnalysisSpans keeps the sampled spans scheduled export would keep.
func allowedAnalysisSpans(ctx context.Context, src queryAnalysisSource, cfg *config.Config, spans []model.OpenTelemetrySpan, lookbackDays int) ([]model.OpenTelemetrySpan, error) {
	f, err := filter.NewQueryFilter(cfg.Filters)
	if err != nil {
		return nil, fmt.Errorf("filters: %w", err)
	}
	allowed, _, err := processor.AllowedSpans(ctx, src, spans, f, lookbackDays)
	if err != nil {
		return nil, fmt.Errorf("trace filters could not resolve the sample's queries: %w", err)
	}
	return allowed, nil
}

func buildAnalysisReportConfig(cfg *config.Config, resolvedPath string, opts analyzeQueriesOptions) analysis.ReportConfig {
	return analysis.ReportConfig{
		ConfigPath:         resolvedPath,
		ClickHouseHost:     cfg.ClickHouse.Host,
		ClickHouseCluster:  cfg.ClickHouse.Cluster,
		UseClusterQueries:  cfg.ClickHouse.UseClusterQueries,
		Lookback:           opts.Lookback.String(),
		Timeout:            opts.Timeout.String(),
		RedactDimensions:   opts.RedactDimensions,
		MinTraceDurationMs: cfg.Monitor.MinTraceDurationMs,
		MaxTraceDurationMs: cfg.Monitor.MaxTraceDurationMs,
		MinSpanDurationMs:  cfg.Monitor.MinSpanDurationMs,
		MaxSpanDurationMs:  cfg.Monitor.MaxSpanDurationMs,
		MinExecutions:      max(opts.MinExecutions, 1),
		FamilyLimit:        clickhouse.EffectiveFamilyLimit(opts.FamilyLimit),
		SpanSampleLimit:    opts.SpanSampleLimit,
		QueryPreviewLength: queryfamily.EffectivePreviewLength(opts.QueryPreviewLength),
	}
}

func buildBaselineCompatibility(cfg *config.Config, opts analyzeQueriesOptions, coverage analysis.CoverageSummary, flushesExcluded bool) analysis.BaselineCompatibility {
	minExecutions := opts.MinExecutions
	if minExecutions == 0 {
		minExecutions = 1
	}
	return analysis.BaselineCompatibility{
		FamilyAlgorithmVersion:    queryfamily.AlgorithmVersion,
		SimilarityThreshold:       queryfamily.DefaultSimilarityThreshold,
		FilterFingerprint:         analysisFilterFingerprint(cfg.Filters, flushesExcluded),
		MinExecutions:             minExecutions,
		FamilyLimit:               clickhouse.EffectiveFamilyLimit(opts.FamilyLimit),
		QueryPreviewLength:        queryfamily.EffectivePreviewLength(opts.QueryPreviewLength),
		NormalizedQuerySupported:  coverage.NormalizedQuerySupported,
		QueryFamilyRollupsSupport: coverage.QueryFamilyRollupsSupported,
	}
}

// analysisFilterFingerprint digests the rules that decide which queries an
// analysis counts: both user lists, blacklist_queries, and whitelist_ips (as
// normalized prefixes), that only client queries are read, and whether async
// insert flushes were left out, which needs query_kind on every server. Each
// list is a set, so order and duplicates do not change it, and no filter value
// enters the artifact. Under a blacklist the reads also leave out the work it
// cannot judge. A baseline saved under other rules, including an earlier
// version's choice of rows, compares as incompatible.
func analysisFilterFingerprint(filters config.FiltersConfig, flushesExcluded bool) string {
	clients := make([]string, 0, len(filters.WhitelistIPs))
	for _, entry := range filters.WhitelistIPs {
		if prefix, err := config.ClientPrefix(entry); err == nil {
			clients = append(clients, prefix.String())
		}
	}
	flushes := "counted"
	if flushesExcluded {
		flushes = "excluded"
	}
	rows := "client-queries"
	if len(filters.BlacklistUsers)+len(filters.BlacklistQueries) > 0 {
		rows = "judged-client-queries"
	}
	canonical, _ := json.Marshal(struct {
		WhitelistUsers     []string `json:"whitelist_users"`
		BlacklistUsers     []string `json:"blacklist_users"`
		BlacklistQueries   []string `json:"blacklist_queries"`
		WhitelistIPs       []string `json:"whitelist_ips"`
		Rows               string   `json:"rows"`
		AsyncInsertFlushes string   `json:"async_insert_flushes"`
	}{
		WhitelistUsers:     sortedUniqueAnalysisFilters(filters.WhitelistUsers),
		BlacklistUsers:     sortedUniqueAnalysisFilters(filters.BlacklistUsers),
		BlacklistQueries:   sortedUniqueAnalysisFilters(filters.BlacklistQueries),
		WhitelistIPs:       sortedUniqueAnalysisFilters(clients),
		Rows:               rows,
		AsyncInsertFlushes: flushes,
	})
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sortedUniqueAnalysisFilters(values []string) []string {
	values = append([]string(nil), values...)
	sort.Strings(values)
	unique := values[:0]
	for _, value := range values {
		if len(unique) == 0 || unique[len(unique)-1] != value {
			unique = append(unique, value)
		}
	}
	return unique
}

// resolveAnalysisSpanSampleLimit returns the effective span sample size: an
// explicit flag wins; otherwise the auto limit, capped down to
// monitor.max_spans_per_cycle when that is positive and lower.
func resolveAnalysisSpanSampleLimit(flagLimit, maxSpansPerCycle int) int {
	if flagLimit > 0 {
		return flagLimit
	}
	limit := defaultAnalysisSpanSampleLimit
	if maxSpansPerCycle > 0 && maxSpansPerCycle < limit {
		limit = maxSpansPerCycle
	}
	return limit
}

// analysisQueryLogLookbackDays rounds the command lookback up to whole days,
// floored at 1, for FetchQueryLogByQueryIDs partition pruning. The day count
// only selects partitions: the read itself starts shortly before the earliest
// start of the sampled spans (or the drilldown window), and the query-id set
// came from the bounded span sample, so the analysis window is unchanged.
func analysisQueryLogLookbackDays(lookback time.Duration) int {
	days := int(math.Ceil(lookback.Hours() / 24))
	if days < 1 {
		return 1
	}
	return days
}

// buildAttributionCoverage maps sampled spans back to query families via
// clickhouse.query_id -> query_log normalized hash and counts
// log_comment.app / log_comment.query_name attribution per family. An error
// means enrichment failed and attribution was skipped.
func buildAttributionCoverage(ctx context.Context, src queryAnalysisSource, spans []model.OpenTelemetrySpan, families []model.QueryFamilyRollup, lookbackDays int) (map[string]analysis.FamilyAttributionCoverage, error) {
	if len(families) == 0 || len(spans) == 0 {
		return nil, nil
	}
	queryIDs := processor.UniqueQueryIDs(spans)
	if len(queryIDs) == 0 {
		return nil, nil
	}
	rows, err := src.FetchQueryLogByQueryIDs(ctx, queryIDs, lookbackDays, processor.EarliestQueryStartUs(spans))
	if err != nil {
		return nil, err
	}

	queryLogs, _ := processor.MatchQueryLogs(spans, rows)
	hashToFamily := familyByMemberHash(families)
	type counters struct{ sampled, withApp, withName int }
	byFamily := make(map[string]*counters)

	for i := range spans {
		ql, ok := queryLogs[model.KeyOf(spans[i])]
		if !ok || ql.NormalizedQueryHash == 0 {
			continue
		}
		familyID, ok := hashToFamily[ql.NormalizedQueryHash]
		if !ok {
			continue
		}
		// Copy the span so log-comment promotion never mutates the sampled
		// slice; ExtractLogComment keeps parsing in lockstep with scheduled
		// export behavior.
		span := spans[i]
		processor.ExtractLogComment(&span)

		c := byFamily[familyID]
		if c == nil {
			c = &counters{}
			byFamily[familyID] = c
		}
		c.sampled++
		if span.Attributes["log_comment.app"] != "" {
			c.withApp++
		}
		if span.Attributes["log_comment.query_name"] != "" {
			c.withName++
		}
	}

	if len(byFamily) == 0 {
		return nil, nil
	}
	out := make(map[string]analysis.FamilyAttributionCoverage, len(byFamily))
	for familyID, c := range byFamily {
		out[familyID] = analysis.FamilyAttributionCoverage{
			FamilyID:                familyID,
			SampledSpans:            c.sampled,
			WithLogCommentApp:       c.withApp,
			WithLogCommentQueryName: c.withName,
			AppRatio:                float64(c.withApp) / float64(c.sampled),
			QueryNameRatio:          float64(c.withName) / float64(c.sampled),
		}
	}
	return out, nil
}

func familyByMemberHash(families []model.QueryFamilyRollup) map[uint64]string {
	out := make(map[uint64]string)
	for i := range families {
		for _, h := range families[i].MemberHashesSorted {
			out[h] = families[i].FamilyID
		}
	}
	return out
}

// buildDimensionBreakdowns joins dimension counts to rollup families by
// member hash, summing counts across member hashes. Ratios are computed
// against the rollup family execution count and stored clamped to [0, 1]
// because the two queries are separate reads that can race near the window
// edge.
func buildDimensionBreakdowns(families []model.QueryFamilyRollup, counts []clickhouse.QueryFamilyDimensionCount) map[string]analysis.FamilyDimensionBreakdown {
	hashToFamily := familyByMemberHash(families)
	familyExecutions := make(map[string]uint64, len(families))
	for i := range families {
		familyExecutions[families[i].FamilyID] = families[i].Stats.ExecutionCount
	}

	// family -> dimension -> value -> summed execution count
	agg := make(map[string]map[string]map[string]uint64)
	for _, count := range counts {
		familyID, ok := hashToFamily[count.NormalizedQueryHash]
		if !ok {
			continue
		}
		dims := agg[familyID]
		if dims == nil {
			dims = make(map[string]map[string]uint64)
			agg[familyID] = dims
		}
		byValue := dims[string(count.Dimension)]
		if byValue == nil {
			byValue = make(map[string]uint64)
			dims[string(count.Dimension)] = byValue
		}
		byValue[count.Value] += count.ExecutionCount
	}

	out := make(map[string]analysis.FamilyDimensionBreakdown, len(agg))
	for familyID, dims := range agg {
		values := make(map[string][]analysis.DimensionHit, len(dims))
		for dim, byValue := range dims {
			hits := make([]analysis.DimensionHit, 0, len(byValue))
			for value, executions := range byValue {
				ratio := 0.0
				if total := familyExecutions[familyID]; total > 0 {
					ratio = float64(executions) / float64(total)
				}
				if ratio > 1 {
					ratio = 1
				}
				hits = append(hits, analysis.DimensionHit{
					Value:          value,
					ExecutionCount: executions,
					Ratio:          ratio,
				})
			}
			sortDimensionHits(hits)
			values[dim] = hits
		}
		out[familyID] = analysis.FamilyDimensionBreakdown{FamilyID: familyID, Values: values}
	}
	return out
}

func sortDimensionHits(hits []analysis.DimensionHit) {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].ExecutionCount != hits[j].ExecutionCount {
			return hits[i].ExecutionCount > hits[j].ExecutionCount
		}
		return hits[i].Value < hits[j].Value
	})
}

// dimensionLabeler maps raw user, client, and host values to report-local
// labels such as user_1, numbered per dimension in the order values are first
// labeled. One labeler serves a whole report, so a value carries the same
// label in every section of it. A nil labeler leaves values raw.
type dimensionLabeler struct {
	labels map[string]map[string]string // dimension -> raw value -> label
}

func newDimensionLabeler() *dimensionLabeler {
	return &dimensionLabeler{labels: make(map[string]map[string]string)}
}

// dimensionLabelerFor returns a fresh labeler when redaction is requested and
// nil, which leaves values raw, when it is not.
func dimensionLabelerFor(redact bool) *dimensionLabeler {
	if !redact {
		return nil
	}
	return newDimensionLabeler()
}

// label returns value's label in dimension, assigning the dimension's next
// number on first use. An empty value has nothing to hide and stays empty; a
// nil labeler returns value unchanged.
func (l *dimensionLabeler) label(dimension, value string) string {
	if l == nil || value == "" {
		return value
	}
	byValue := l.labels[dimension]
	if byValue == nil {
		byValue = make(map[string]string)
		l.labels[dimension] = byValue
	}
	if label, ok := byValue[value]; ok {
		return label
	}
	label := fmt.Sprintf("%s_%d", dimension, len(byValue)+1)
	byValue[value] = label
	return label
}

// redactDimensionBreakdowns replaces raw user/client/host values with
// report-local stable labels such as user_1. Values the labeler has not seen
// are numbered per dimension in the same sorted order the report would
// otherwise use (execution count descending, value ascending, aggregated
// across families). Counts and ratios remain; raw values are omitted.
func redactDimensionBreakdowns(byFamily map[string]analysis.FamilyDimensionBreakdown, labels *dimensionLabeler) {
	if len(byFamily) == 0 {
		return
	}
	if labels == nil {
		// A nil labeler leaves values raw; this function always redacts.
		labels = newDimensionLabeler()
	}

	totals := make(map[string]map[string]uint64) // dimension -> raw value -> total executions
	for _, breakdown := range byFamily {
		for dim, hits := range breakdown.Values {
			byValue := totals[dim]
			if byValue == nil {
				byValue = make(map[string]uint64)
				totals[dim] = byValue
			}
			for _, hit := range hits {
				byValue[hit.Value] += hit.ExecutionCount
			}
		}
	}

	for dim, byValue := range totals {
		type valueCount struct {
			value string
			count uint64
		}
		ordered := make([]valueCount, 0, len(byValue))
		for value, count := range byValue {
			ordered = append(ordered, valueCount{value: value, count: count})
		}
		sort.Slice(ordered, func(i, j int) bool {
			if ordered[i].count != ordered[j].count {
				return ordered[i].count > ordered[j].count
			}
			return ordered[i].value < ordered[j].value
		})
		for _, vc := range ordered {
			labels.label(dim, vc.value)
		}
	}

	for familyID, breakdown := range byFamily {
		for dim, hits := range breakdown.Values {
			for i := range hits {
				hits[i].Value = labels.label(dim, hits[i].Value)
			}
			// Relabeling can perturb the value tie-break, so restore the
			// stored sort invariant.
			sortDimensionHits(hits)
			breakdown.Values[dim] = hits
		}
		byFamily[familyID] = breakdown
	}
}

func renderAnalysisReport(report analysis.AnalysisReport, format string) (string, error) {
	switch format {
	case "json":
		return analysis.RenderJSON(report)
	case "html":
		return analysis.RenderHTML(report)
	default:
		return analysis.RenderTable(report), nil
	}
}

// writeAnalysisOutput writes the rendered report to stdout, or to outputPath
// as a 0600 file.
//
// Reports carry the material query-text mode exists to bound — normalized query
// previews plus user, client hostname, and client address dimension values — so
// the mode is part of the artifact's contract, not a create-time nicety.
// writePrivateFile enforces it on every run: re-running analyze into a path a
// deploy step or log shipper already created 0644 rewrites it 0600 rather than
// inheriting the permissive mode, and a symlink at that path fails closed.
func writeAnalysisOutput(rendered, outputPath string, out io.Writer) error {
	if outputPath == "" {
		_, err := io.WriteString(out, rendered)
		return err
	}
	return writePrivateFile(outputPath, []byte(rendered), 0o600)
}
