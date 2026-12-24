package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	chgo "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/analysis"
	"github.com/coltconsulting/click-dog/internal/clickhouse"
	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/model"
	"github.com/coltconsulting/click-dog/internal/webhook"
)

// fakeAnalysisSource is a canned queryAnalysisSource for the report path. No
// mock framework is needed: each method returns a configured value.
type fakeAnalysisSource struct {
	normalized      bool
	operation       bool
	families        []model.QueryFamilyRollup
	familiesErr     error
	spans           []model.OpenTelemetrySpan
	spansErr        error
	queryLog        map[string]model.QueryLog
	queryLogErr     error
	dimensionCounts []clickhouse.QueryFamilyDimensionCount
	dimensionErr    error
	// dimensionFamilies records the families the dimension read asked for.
	dimensionFamilies [][]uint64
	// traceQueriesErr and originsErr fail the trace-filter lookups behind
	// the span sample; otherwise both derive from spans and queryLog.
	traceQueriesErr error
	originsErr      error
	// origins replaces the query_log rows the trace filters read for an ID.
	origins map[string][]model.QueryOrigin

	queryLogStartUs uint64
	// spanFetchOpts and spanFetchLimit record the span sample request.
	spanFetchOpts  clickhouse.FetchOpts
	spanFetchLimit int
}

func (f *fakeAnalysisSource) QueryLogNormalizedSupported() bool { return f.normalized }
func (f *fakeAnalysisSource) QueryLogOperationSupported() bool  { return f.operation }

func (f *fakeAnalysisSource) FetchQueryFamilyRollups(_ context.Context, _ clickhouse.QueryFamilyRollupOptions) ([]model.QueryFamilyRollup, error) {
	return f.families, f.familiesErr
}

func (f *fakeAnalysisSource) FetchOpenTelemetrySpansWithOpts(_ context.Context, _ int, _ time.Duration, limit int, opts clickhouse.FetchOpts) ([]model.OpenTelemetrySpan, error) {
	f.spanFetchOpts = opts
	f.spanFetchLimit = limit
	return sampleSpans(f.spans, limit, opts), f.spansErr
}

// sampleSpans models the reader's span page: QuerySpansOnly keeps only `query`
// spans, and the limit then caps what is left.
func sampleSpans(spans []model.OpenTelemetrySpan, limit int, opts clickhouse.FetchOpts) []model.OpenTelemetrySpan {
	if spans == nil {
		return nil
	}
	out := make([]model.OpenTelemetrySpan, 0, len(spans))
	for _, span := range spans {
		if opts.QuerySpansOnly && span.OperationName != "query" {
			continue
		}
		out = append(out, span)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (f *fakeAnalysisSource) FetchQueryLogByQueryIDs(_ context.Context, _ []string, _ int, earliestStartUs uint64) (map[string][]model.QueryLog, error) {
	f.queryLogStartUs = earliestStartUs
	rows := make(map[string][]model.QueryLog)
	for _, s := range f.spans {
		id := s.Attributes["clickhouse.query_id"]
		if ql, ok := f.queryLog[id]; ok {
			ql.QueryStartUs = s.StartTimeUs
			rows[id] = append(rows[id], ql)
		}
	}
	return rows, f.queryLogErr
}

func (f *fakeAnalysisSource) FetchQueryFamilyDimensionCounts(_ context.Context, opts clickhouse.QueryFamilyDimensionCountOptions) ([]clickhouse.QueryFamilyDimensionCount, error) {
	f.dimensionFamilies = opts.Families
	return f.dimensionCounts, f.dimensionErr
}

func (f *fakeAnalysisSource) FetchTraceNodes(_ context.Context, traceIDs []uuid.UUID, _ int, _ uint64, _ model.AncestorRead) (map[uuid.UUID][]model.TraceNode, error) {
	if f.traceQueriesErr != nil {
		return nil, f.traceQueriesErr
	}
	return fakeTraceNodes(f.spans, traceIDs), nil
}

func (f *fakeAnalysisSource) FetchQueryOrigins(_ context.Context, queryIDs []string, _ int, _ uint64) (map[string][]model.QueryOrigin, error) {
	if f.originsErr != nil {
		return nil, f.originsErr
	}
	return fakeQueryOrigins(f.spans, f.queryLog, f.origins, queryIDs), nil
}

// fakeTraceNodes answers FetchTraceNodes the way the span log would, with
// every span of the asked traces: the ancestors asked for are among them.
func fakeTraceNodes(spans []model.OpenTelemetrySpan, traceIDs []uuid.UUID) map[uuid.UUID][]model.TraceNode {
	want := make(map[uuid.UUID]bool, len(traceIDs))
	for _, id := range traceIDs {
		want[id] = true
	}
	out := make(map[uuid.UUID][]model.TraceNode)
	for _, span := range spans {
		if !want[span.TraceID] {
			continue
		}
		qid := span.Attributes["clickhouse.query_id"]
		n := model.TraceNode{
			Hostname: span.Hostname, SpanID: span.SpanID, ParentSpanID: span.ParentSpanID, OperationName: span.OperationName, Kind: span.Kind,
			StartTimeUs: span.StartTimeUs, FinishTimeUs: span.FinishTimeUs, QueryID: qid,
		}
		if qid != "" {
			n.Statement = span.Attributes["db.statement"]
		}
		out[span.TraceID] = append(out[span.TraceID], n)
	}
	return out
}

// fakeQueryOrigins answers FetchQueryOrigins with one row for each query span
// that has the ID, stamped with the span's server and start. The row is the
// ID's origins when it has some, and otherwise a client query's, from its
// query_log row.
func fakeQueryOrigins(spans []model.OpenTelemetrySpan, queryLog map[string]model.QueryLog, origins map[string][]model.QueryOrigin, queryIDs []string) map[string][]model.QueryOrigin {
	out := make(map[string][]model.QueryOrigin)
	for _, qid := range queryIDs {
		rows := origins[qid]
		if ql, ok := queryLog[qid]; ok && rows == nil {
			rows = []model.QueryOrigin{{
				User: ql.User, InitialUser: ql.InitialUser, Address: ql.ClientAddress, InitialAddress: ql.InitialAddress,
				IsInitialQuery: true,
			}}
		}
		for _, s := range spans {
			if s.OperationName != "query" || s.Attributes["clickhouse.query_id"] != qid {
				continue
			}
			for _, o := range rows {
				o.Hostname, o.QueryStartUs = s.Hostname, s.StartTimeUs
				out[qid] = append(out[qid], o)
			}
		}
	}
	return out
}

func testAnalyzeConfig() *config.Config {
	cfg := &config.Config{}
	cfg.ClickHouse.Host = "ch.example.internal"
	cfg.Monitor.MinTraceDurationMs = 1000
	cfg.Monitor.MaxSpansPerCycle = 1000
	return cfg
}

func defaultAnalyzeOptions() analyzeQueriesOptions {
	return analyzeQueriesOptions{
		Lookback:           time.Hour,
		Timeout:            time.Minute,
		MinExecutions:      3,
		FamilyLimit:        200,
		QueryPreviewLength: 500,
	}
}

func TestRunAnalyze_NoNestedVerbExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyze(nil, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "Subcommands:") || !strings.Contains(errOut.String(), "queries") {
		t.Errorf("usage missing from stderr:\n%s", errOut.String())
	}
}

func TestRunAnalyze_UnknownVerbExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyze([]string{"foo"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), `unknown command "foo"`) {
		t.Errorf("stderr missing unknown-command line:\n%s", errOut.String())
	}
}

func TestRunAnalyze_HelpExits0(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyze([]string{"--help"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "analyze") {
		t.Errorf("help missing from stdout:\n%s", out.String())
	}
}

func TestAnalyzeQueries_HelpExits0(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeQueries([]string{"--help"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 for --help", code)
	}
	if !strings.Contains(errOut.String(), "analyze queries") {
		t.Errorf("help text missing:\n%s", errOut.String())
	}
}

func TestAnalyzeQueries_BadFormatExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeQueries([]string{"-format", "yaml"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if want := `invalid --format "yaml" (want table, json, or html)`; !strings.Contains(errOut.String(), want) {
		t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
	}
}

func TestAnalyzeQueries_BadFlagExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeQueries([]string{"-nonsense"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestAnalyzeQueries_InvalidFailOnExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeQueries([]string{"--fail-on", "fatal"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "invalid --fail-on") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestAnalysisPolicy_CompleteSeverityExitMatrix(t *testing.T) {
	tests := []struct {
		name     string
		failOn   analysisFailOn
		severity analysis.Severity
		wantExit int
	}{
		{name: "none critical", failOn: failOnNone, severity: analysis.SeverityCritical, wantExit: 0},
		{name: "none warning", failOn: failOnNone, severity: analysis.SeverityWarning, wantExit: 0},
		{name: "none info", failOn: failOnNone, severity: analysis.SeverityInfo, wantExit: 0},
		{name: "critical critical", failOn: failOnCritical, severity: analysis.SeverityCritical, wantExit: 3},
		{name: "critical warning", failOn: failOnCritical, severity: analysis.SeverityWarning, wantExit: 0},
		{name: "critical info", failOn: failOnCritical, severity: analysis.SeverityInfo, wantExit: 0},
		{name: "warning critical", failOn: failOnWarning, severity: analysis.SeverityCritical, wantExit: 3},
		{name: "warning warning", failOn: failOnWarning, severity: analysis.SeverityWarning, wantExit: 3},
		{name: "warning info", failOn: failOnWarning, severity: analysis.SeverityInfo, wantExit: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := analysis.AnalysisReport{Findings: []analysis.Finding{{Severity: tt.severity}}}
			got := 0
			if analysisPolicyReached(report, tt.failOn) {
				got = analysisPolicyExitCode
			}
			if got != tt.wantExit {
				t.Fatalf("exit = %d, want %d", got, tt.wantExit)
			}
		})
	}
}

func TestAnalysisPolicy_UsesOnlyIncludedReportFindings(t *testing.T) {
	report := analysis.AnalysisReport{
		Findings: []analysis.Finding{{Severity: analysis.SeverityInfo}},
		AnalyzerRuns: []analysis.AnalyzerRun{{
			Name:  "failed_analyzer",
			Error: "discarded critical output",
		}},
	}
	if analysisPolicyReached(report, failOnCritical) {
		t.Fatal("analyzer run metadata outside report.findings reached the policy gate")
	}
}

func TestAnalyzeQueries_DefaultFlagsDoNotConstructNotificationDestinations(t *testing.T) {
	called := false
	factory := func(*config.Config) ([]analysisNotificationDestination, error) {
		called = true
		return nil, errors.New("must not be called")
	}
	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSourceAndDestinations(criticalAnalysisSource(), testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", "", &out, &errOut, factory)
	if code != 0 {
		t.Fatalf("default exit = %d, want 0; stderr=%s", code, errOut.String())
	}
	if called {
		t.Fatal("notification destinations were constructed without --notify")
	}
}

func TestAnalyzeQueries_FailOnWarningTableAndJSON(t *testing.T) {
	for _, format := range []string{"table", "json"} {
		t.Run(format, func(t *testing.T) {
			opts := defaultAnalyzeOptions()
			opts.FailOn = failOnWarning
			var out, errOut bytes.Buffer
			code := analyzeQueriesWithSource(&fakeAnalysisSource{}, testAnalyzeConfig(), "", opts, format, "", &out, &errOut)
			if code != analysisPolicyExitCode {
				t.Fatalf("exit code = %d, want %d; stderr=%s", code, analysisPolicyExitCode, errOut.String())
			}
			if !strings.Contains(errOut.String(), "Policy: FAIL") {
				t.Fatalf("stderr missing policy result: %q", errOut.String())
			}
			if format == "json" {
				var report analysis.AnalysisReport
				if err := json.Unmarshal(out.Bytes(), &report); err != nil {
					t.Fatalf("policy-failed stdout is not valid JSON: %v\n%s", err, out.String())
				}
			} else if !strings.Contains(out.String(), "Query analysis") {
				t.Fatalf("table report incomplete: %s", out.String())
			}
		})
	}
}

func TestAnalyzeQueries_NotifyZeroOneAndBothDestinations(t *testing.T) {
	src := criticalAnalysisSource()
	tests := []struct {
		name         string
		destinations int
		wantExit     int
	}{
		{name: "zero", destinations: 0, wantExit: 1},
		{name: "one", destinations: 1, wantExit: 0},
		{name: "both", destinations: 2, wantExit: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := defaultAnalyzeOptions()
			opts.Notify = true
			calls := 0
			factory := func(*config.Config) ([]analysisNotificationDestination, error) {
				var destinations []analysisNotificationDestination
				for i := 0; i < tt.destinations; i++ {
					destinations = append(destinations, analysisNotificationDestination{
						name: fmt.Sprintf("destination_%d", i),
						send: func(context.Context, analysis.NotificationSummary) error {
							calls++
							return nil
						},
					})
				}
				return destinations, nil
			}
			var out, errOut bytes.Buffer
			code := analyzeQueriesWithSourceAndDestinations(src, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut, factory)
			if code != tt.wantExit {
				t.Fatalf("exit = %d, want %d; stderr=%s", code, tt.wantExit, errOut.String())
			}
			if calls != tt.destinations {
				t.Fatalf("delivery calls = %d, want %d", calls, tt.destinations)
			}
			var report analysis.AnalysisReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("stdout is not valid JSON: %v", err)
			}
		})
	}
}

func TestAnalysisNotificationDestinations_ConfiguredInventory(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*config.Config)
		wantNames string
	}{
		{name: "zero", configure: func(*config.Config) {}, wantNames: ""},
		{name: "webhook", configure: func(cfg *config.Config) {
			cfg.Webhook = config.WebhookConfig{Enabled: true, URL: "https://hooks.example/path", TimeoutS: 1, Events: []string{webhook.EventAnalysisFindings}}
		}, wantNames: "webhook"},
		{name: "filtered webhook", configure: func(cfg *config.Config) {
			cfg.Webhook = config.WebhookConfig{Enabled: true, URL: "https://hooks.example/path", TimeoutS: 1, Events: []string{webhook.EventStartup}}
		}, wantNames: ""},
		{name: "datadog", configure: func(cfg *config.Config) {
			cfg.DatadogEvents = testAnalyzeDatadogConfig()
		}, wantNames: "datadog_events"},
		{name: "both", configure: func(cfg *config.Config) {
			cfg.Webhook = config.WebhookConfig{Enabled: true, URL: "https://hooks.example/path", TimeoutS: 1}
			cfg.DatadogEvents = testAnalyzeDatadogConfig()
		}, wantNames: "webhook,datadog_events"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testAnalyzeConfig()
			tt.configure(cfg)
			destinations, err := analysisNotificationDestinations(cfg)
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, len(destinations))
			for i, destination := range destinations {
				names[i] = destination.name
			}
			if got := strings.Join(names, ","); got != tt.wantNames {
				t.Fatalf("destinations = %q, want %q", got, tt.wantNames)
			}
		})
	}
}

func testAnalyzeDatadogConfig() config.DatadogEventsConfig {
	return config.DatadogEventsConfig{
		Enabled: true, Site: "datadoghq.com", APIKey: "api-key", ApplicationKey: "app-key",
		TimeoutS: 1, Environment: "test", Service: "click-dog",
	}
}

func TestAnalyzeQueries_NotifyNoEligibleFindingsSkipsNetwork(t *testing.T) {
	opts := defaultAnalyzeOptions()
	opts.Notify = true
	calls := 0
	factory := func(*config.Config) ([]analysisNotificationDestination, error) {
		return []analysisNotificationDestination{{
			name: "webhook",
			send: func(context.Context, analysis.NotificationSummary) error {
				calls++
				return nil
			},
		}}, nil
	}
	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSourceAndDestinations(&fakeAnalysisSource{normalized: true}, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut, factory)
	if code != 0 {
		t.Fatalf("exit = %d; stderr=%s", code, errOut.String())
	}
	if calls != 0 || !strings.Contains(errOut.String(), "skipped (no eligible findings)") {
		t.Fatalf("calls=%d stderr=%q", calls, errOut.String())
	}
}

func TestAnalyzeQueries_NotificationFailurePrecedesPolicyAndAttemptsAll(t *testing.T) {
	opts := defaultAnalyzeOptions()
	opts.Notify = true
	opts.FailOn = failOnCritical
	var calls []string
	factory := func(*config.Config) ([]analysisNotificationDestination, error) {
		return []analysisNotificationDestination{
			{name: "webhook", send: func(context.Context, analysis.NotificationSummary) error {
				calls = append(calls, "webhook")
				return errors.New("rejected")
			}},
			{name: "datadog_events", send: func(context.Context, analysis.NotificationSummary) error {
				calls = append(calls, "datadog_events")
				return nil
			}},
		}, nil
	}
	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSourceAndDestinations(criticalAnalysisSource(), testAnalyzeConfig(), "", opts, "json", "", &out, &errOut, factory)
	if code != 1 {
		t.Fatalf("exit = %d, want operational 1; stderr=%s", code, errOut.String())
	}
	if strings.Join(calls, ",") != "webhook,datadog_events" {
		t.Fatalf("delivery calls = %v, want both in order", calls)
	}
	if strings.Contains(errOut.String(), "Policy: FAIL") {
		t.Fatalf("policy result should not replace operational failure: %s", errOut.String())
	}
	var report analysis.AnalysisReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("completed report was destroyed: %v\n%s", err, out.String())
	}
}

func TestDeliverAnalysisNotifications_IsSynchronous(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	returned := make(chan struct{})
	destination := analysisNotificationDestination{
		name: "webhook",
		send: func(context.Context, analysis.NotificationSummary) error {
			close(started)
			<-release
			return nil
		},
	}
	go func() {
		deliverAnalysisNotifications(context.Background(), analysis.NotificationSummary{EligibleFindingCount: 1}, []analysisNotificationDestination{destination}, io.Discard)
		close(returned)
	}()
	<-started
	select {
	case <-returned:
		t.Fatal("delivery returned before destination completed")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("delivery did not return after destination completed")
	}
}

func criticalAnalysisSource() *fakeAnalysisSource {
	families := make([]model.QueryFamilyRollup, 0, 7)
	for i := 0; i < 6; i++ {
		family := testRegressionFamily(uint64(100+i), 100, 100, 0, 100, 120, nil)
		family.FamilyID = fmt.Sprintf("qf_peer_%d", i)
		families = append(families, family)
	}
	outlier := testRegressionFamily(999, 100, 100, 0, 3000, 3500, nil)
	outlier.FamilyID = "qf_critical"
	families = append(families, outlier)
	return &fakeAnalysisSource{normalized: true, families: families}
}

func TestAnalyzeQueries_BaselineFlagsAreMutuallyExclusive(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeQueries([]string{"-baseline", "old.json", "-save-baseline", "new.json"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "mutually exclusive") {
		t.Fatalf("stderr = %q, want mutual-exclusion error", errOut.String())
	}
}

func TestAnalyzeQueries_BaselineArtifactsCannotAliasReportOutput(t *testing.T) {
	for _, artifactFlag := range []string{"-baseline", "-save-baseline"} {
		t.Run(artifactFlag, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "artifact.json")
			var out, errOut bytes.Buffer
			code := runAnalyzeQueries([]string{artifactFlag, path, "-output", path}, &out, &errOut)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2", code)
			}
			if !strings.Contains(errOut.String(), "must refer to different files") {
				t.Fatalf("stderr = %q", errOut.String())
			}
		})
	}
}

func TestAnalyzeQueries_JSONOutputIsValid(t *testing.T) {
	src := &fakeAnalysisSource{normalized: true}
	var out, errOut bytes.Buffer

	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "/etc/click-dog/click-dog.yaml", defaultAnalyzeOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (findings are not failures); stderr:\n%s", code, errOut.String())
	}

	var report analysis.AnalysisReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out.String())
	}
	if report.SchemaVersion != analysis.ReportSchemaVersion {
		t.Errorf("schema_version = %q, want %q", report.SchemaVersion, analysis.ReportSchemaVersion)
	}
	// Normalized supported but zero rollups → info coverage finding.
	if len(report.Findings) == 0 {
		t.Error("expected at least a coverage finding for an empty window")
	}
}

func TestAnalyzeQueries_OutputPathKeepsStdoutQuiet(t *testing.T) {
	src := &fakeAnalysisSource{normalized: true}
	var out, errOut bytes.Buffer
	path := filepath.Join(t.TempDir(), "report.txt")

	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "table", path, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout should be quiet when -output is set, got:\n%s", out.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("report file not written: %v", err)
	}
	if !strings.Contains(string(data), "Query analysis") {
		t.Errorf("report file missing table header:\n%s", data)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("report file perms = %o, want 600", perm)
	}
}

// TestAnalyzeQueries_OutputReassertsModeOnExistingFile guards the case the
// plain-create test cannot reach: a report written into a path that already
// exists must be brought to 0600, not left on the mode it inherits. Reports
// carry normalized query previews and user/client dimension values, so an
// operator re-running analyze into a fixed path a deploy step created 0644
// would otherwise publish them world-readable with no signal.
func TestAnalyzeQueries_OutputReassertsModeOnExistingFile(t *testing.T) {
	src := &fakeAnalysisSource{normalized: true}
	path := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", path, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("report perms after overwriting an existing file = %o, want 600", perm)
	}
}

// TestAnalyzeQueries_OutputRefusesDirectory proves the directory guard is
// actually wired into the user-facing path: an --output naming an existing
// directory must fail without destroying it, empty directories included.
func TestAnalyzeQueries_OutputRefusesDirectory(t *testing.T) {
	src := &fakeAnalysisSource{normalized: true}
	path := filepath.Join(t.TempDir(), "reports")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", path, &out, &errOut)
	if code == 0 {
		t.Fatal("exit code = 0; writing a report over a directory should fail")
	}
	if !strings.Contains(errOut.String(), "is a directory") {
		t.Errorf("stderr should name the directory conflict, got:\n%s", errOut.String())
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("output directory was removed: %v", err)
	}
	if !info.IsDir() {
		t.Error("output directory was replaced by a file")
	}
}

func TestAnalyzeQueries_JSONToFile(t *testing.T) {
	src := &fakeAnalysisSource{normalized: true}
	var out, errOut bytes.Buffer
	path := filepath.Join(t.TempDir(), "report.json")

	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", path, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout should be quiet when -output is set, got:\n%s", out.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("report file not written: %v", err)
	}
	var report analysis.AnalysisReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("file is not valid JSON: %v\n%s", err, data)
	}
}

func TestAnalyzeQueries_SaveBaselineProducesV1ReportAndPrivateArtifact(t *testing.T) {
	family := testRegressionFamily(100, 100, 100, 0, 300, 500, nil)
	src := &fakeAnalysisSource{normalized: true, families: []model.QueryFamilyRollup{family}}
	opts := defaultAnalyzeOptions()
	opts.SaveBaselinePath = filepath.Join(t.TempDir(), "baseline.json")
	var out, errOut bytes.Buffer

	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.AnalysisReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid report JSON: %v", err)
	}
	if report.SchemaVersion != analysis.ReportSchemaVersion || report.Comparison != nil {
		t.Fatalf("save-only report changed ordinary v1 shape: %+v", report)
	}
	baseline, err := analysis.LoadBaseline(opts.SaveBaselinePath)
	if err != nil {
		t.Fatalf("saved baseline did not load: %v", err)
	}
	if baseline.SchemaVersion != analysis.BaselineSchemaVersion || !strings.Contains(errOut.String(), baseline.BaselineID) {
		t.Fatalf("baseline/status mismatch: %+v, stderr=%q", baseline, errOut.String())
	}
	info, err := os.Stat(opts.SaveBaselinePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("baseline permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestAnalyzeQueries_SaveBaselineRequiresSupportedNonEmptyExactGroups(t *testing.T) {
	tests := []struct {
		name string
		src  *fakeAnalysisSource
		want string
	}{
		{
			name: "unsupported rollups",
			src:  &fakeAnalysisSource{familiesErr: clickhouse.ErrQueryFamilyRollupsUnsupported},
			want: "normalized query-family rollups are required",
		},
		{
			name: "empty window",
			src:  &fakeAnalysisSource{normalized: true},
			want: "no exact query groups",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := defaultAnalyzeOptions()
			opts.SaveBaselinePath = filepath.Join(t.TempDir(), "baseline.json")
			var out, errOut bytes.Buffer
			code := analyzeQueriesWithSource(tt.src, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1", code)
			}
			if !strings.Contains(errOut.String(), tt.want) {
				t.Fatalf("stderr = %q, want %q", errOut.String(), tt.want)
			}
			if _, err := os.Stat(opts.SaveBaselinePath); !os.IsNotExist(err) {
				t.Fatalf("unexpected baseline artifact after failed capture: %v", err)
			}
		})
	}
}

func TestAnalyzeQueries_BaselineComparisonProducesV2JSONAndTable(t *testing.T) {
	cfg := testAnalyzeConfig()
	opts := defaultAnalyzeOptions()
	coverage := analysis.CoverageSummary{NormalizedQuerySupported: true, QueryFamilyRollupsSupported: true}
	compatibility := buildBaselineCompatibility(cfg, opts, coverage, false)
	baselineWindow := analysis.AnalysisWindow{
		Start: time.Now().UTC().Add(-4 * time.Hour).Truncate(time.Second),
		End:   time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second),
	}
	baselineFamily := testRegressionFamily(100, 100, 100, 0, 300, 500, nil)
	snapshot, err := analysis.BuildBaseline(analysis.AnalysisInput{
		Window:   baselineWindow,
		Coverage: coverage,
		Families: []model.QueryFamilyRollup{baselineFamily},
	}, baselineWindow.End, compatibility)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "baseline.json")
	if err := analysis.WriteBaselineAtomic(path, snapshot); err != nil {
		t.Fatal(err)
	}
	baselineBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	current := testRegressionFamily(100, 100, 100, 0, 1000, 1500, nil)
	src := &fakeAnalysisSource{normalized: true, families: []model.QueryFamilyRollup{current}}
	opts.BaselinePath = path

	t.Run("json", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := analyzeQueriesWithSource(src, cfg, "", opts, "json", "", &out, &errOut)
		if code != 0 {
			t.Fatalf("exit code = %d; stderr:\n%s", code, errOut.String())
		}
		var report analysis.AnalysisReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out.String())
		}
		if report.SchemaVersion != analysis.ComparisonReportSchemaVersion || report.Comparison == nil {
			t.Fatalf("report = %+v, want v2 comparison", report)
		}
		if report.Comparison.Status != analysis.ComparisonCompatible {
			t.Fatalf("comparison = %+v", report.Comparison)
		}
		if !containsAnalyzerFinding(report.Findings, "latency_regression") {
			t.Fatalf("report findings missing latency regression: %+v", report.Findings)
		}
	})

	t.Run("table", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := analyzeQueriesWithSource(src, cfg, "", opts, "table", "", &out, &errOut)
		if code != 0 {
			t.Fatalf("exit code = %d; stderr:\n%s", code, errOut.String())
		}
		for _, want := range []string{"Comparison:", "status: compatible", "Regressions:", "p95 latency"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("table missing %q:\n%s", want, out.String())
			}
		}
	})
	baselineAfter, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(baselineBefore, baselineAfter) {
		t.Fatal("baseline comparison mutated the baseline artifact")
	}
}

func TestAnalyzeQueries_RequestedMalformedBaselineIsOperationalFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":"analysis.baseline.v1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := defaultAnalyzeOptions()
	opts.BaselinePath = path
	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSource(&fakeAnalysisSource{normalized: true}, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if out.Len() != 0 || !strings.Contains(errOut.String(), "load baseline") {
		t.Fatalf("out=%q stderr=%q", out.String(), errOut.String())
	}
}

func testRegressionFamily(hash, executions, successful, failed uint64, p95, p99 float64, exceptions []model.QueryExceptionCount) model.QueryFamilyRollup {
	return model.QueryFamilyRollup{
		FamilyID:            "qf_regression_test",
		RepresentativeQuery: "SELECT id FROM app.events WHERE tenant = ?",
		MemberHashesSorted:  []uint64{hash},
		Members: []model.QueryFamilyMember{{
			NormalizedQueryHash: hash,
			NormalizedQuery:     "SELECT id FROM app.events WHERE tenant = ?",
			ExecutionCount:      executions,
			SuccessfulCount:     successful,
			FailedCount:         failed,
			P95DurationMs:       p95,
			P99DurationMs:       p99,
			TopExceptions:       exceptions,
		}},
		Stats: model.QueryFamilyStats{
			ExecutionCount:  executions,
			SuccessfulCount: successful,
			FailedCount:     failed,
			P95DurationMs:   p95,
			P99DurationMs:   p99,
			TopExceptions:   exceptions,
		},
	}
}

func containsAnalyzerFinding(findings []analysis.Finding, analyzer string) bool {
	for _, finding := range findings {
		if finding.Analyzer == analyzer {
			return true
		}
	}
	return false
}

func TestAnalyzeQueries_RollupsUnsupportedStillSucceeds(t *testing.T) {
	src := &fakeAnalysisSource{
		normalized:  false,
		familiesErr: clickhouse.ErrQueryFamilyRollupsUnsupported,
	}
	var out, errOut bytes.Buffer

	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("unsupported rollups must not fail the command; got code %d, stderr:\n%s", code, errOut.String())
	}
	var report analysis.AnalysisReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Coverage.QueryFamilyRollupsSupported {
		t.Error("coverage should record rollups as unsupported")
	}
}

func TestAnalyzeQueries_RequiredQueryErrorFailsCommand(t *testing.T) {
	src := &fakeAnalysisSource{
		normalized:  true,
		familiesErr: errors.New("connection reset"),
	}
	var out, errOut bytes.Buffer

	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "table", "", &out, &errOut)
	if code != 1 {
		t.Fatalf("a required query failure should exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "connection reset") {
		t.Errorf("stderr should surface the query error:\n%s", errOut.String())
	}
}

// TestAnalyzeQueries_DimensionReadUsesTheReportFamilies pins that the dimension
// read asks for the families in the report, each with all of its queries. Its own
// top queries can differ when rows arrive between the two reads.
func TestAnalyzeQueries_DimensionReadUsesTheReportFamilies(t *testing.T) {
	src := &fakeAnalysisSource{normalized: true, families: []model.QueryFamilyRollup{
		{FamilyID: "qf_1", MemberHashesSorted: []uint64{100, 300}, Stats: model.QueryFamilyStats{ExecutionCount: 9}},
		{FamilyID: "qf_2", MemberHashesSorted: []uint64{200}, Stats: model.QueryFamilyStats{ExecutionCount: 5}},
	}}
	var out, errOut bytes.Buffer
	if code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", "", &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	if want := [][]uint64{{100, 300}, {200}}; !reflect.DeepEqual(src.dimensionFamilies, want) {
		t.Errorf("dimension read asked for %v, want %v", src.dimensionFamilies, want)
	}
}

func TestAnalyzeQueries_RedactDimensionsOmitsRawValues(t *testing.T) {
	families := []model.QueryFamilyRollup{
		{
			FamilyID:            "qf_0000000000000001",
			RepresentativeQuery: "SELECT 1",
			MemberHashesSorted:  []uint64{100},
			Stats:               model.QueryFamilyStats{ExecutionCount: 100},
		},
	}
	dimCounts := []clickhouse.QueryFamilyDimensionCount{
		{NormalizedQueryHash: 100, Dimension: clickhouse.QueryFamilyDimensionUser, Value: "secret_etl_user", ExecutionCount: 95},
		{NormalizedQueryHash: 100, Dimension: clickhouse.QueryFamilyDimensionUser, Value: "other_user", ExecutionCount: 5},
	}
	src := &fakeAnalysisSource{normalized: true, families: families, dimensionCounts: dimCounts}

	opts := defaultAnalyzeOptions()
	opts.RedactDimensions = true

	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}

	output := out.String()
	if strings.Contains(output, "secret_etl_user") || strings.Contains(output, "other_user") {
		t.Errorf("redacted report leaked raw dimension values:\n%s", output)
	}
	if !strings.Contains(output, "user_1") {
		t.Errorf("redacted report should use stable labels like user_1:\n%s", output)
	}
	// Counts must survive redaction (the skew finding reports the dominant share).
	if !strings.Contains(output, `"value_execution_count": 95`) {
		t.Errorf("redaction should preserve counts:\n%s", output)
	}
}

func TestAnalyzeQueries_NotRedactedKeepsRawValues(t *testing.T) {
	families := []model.QueryFamilyRollup{
		{
			FamilyID:            "qf_0000000000000001",
			RepresentativeQuery: "SELECT 1",
			MemberHashesSorted:  []uint64{100},
			Stats:               model.QueryFamilyStats{ExecutionCount: 100},
		},
	}
	dimCounts := []clickhouse.QueryFamilyDimensionCount{
		{NormalizedQueryHash: 100, Dimension: clickhouse.QueryFamilyDimensionUser, Value: "etl_user", ExecutionCount: 95},
	}
	src := &fakeAnalysisSource{normalized: true, families: families, dimensionCounts: dimCounts}

	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", defaultAnalyzeOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "etl_user") {
		t.Errorf("default (non-redacted) report should keep raw dimension values:\n%s", out.String())
	}
}

func TestResolveAnalysisSpanSampleLimit(t *testing.T) {
	tests := []struct {
		name             string
		flagLimit        int
		maxSpansPerCycle int
		want             int
	}{
		{"auto default", 0, 0, 1000},
		{"capped by max spans per cycle", 0, 250, 250},
		{"max above auto keeps auto", 0, 5000, 1000},
		{"explicit flag overrides", 200, 50, 200},
		{"explicit flag above cap", 9000, 250, 9000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveAnalysisSpanSampleLimit(tt.flagLimit, tt.maxSpansPerCycle); got != tt.want {
				t.Errorf("resolveAnalysisSpanSampleLimit(%d, %d) = %d, want %d", tt.flagLimit, tt.maxSpansPerCycle, got, tt.want)
			}
		})
	}
}

func TestAnalysisQueryLogLookbackDays(t *testing.T) {
	tests := []struct {
		lookback time.Duration
		want     int
	}{
		{time.Hour, 1},
		{24 * time.Hour, 1},
		{25 * time.Hour, 2},
		{48 * time.Hour, 2},
		{time.Minute, 1},
	}
	for _, tt := range tests {
		if got := analysisQueryLogLookbackDays(tt.lookback); got != tt.want {
			t.Errorf("analysisQueryLogLookbackDays(%s) = %d, want %d", tt.lookback, got, tt.want)
		}
	}
}

func TestAnalysisFilterFingerprintUsesEffectiveSets(t *testing.T) {
	base := config.FiltersConfig{
		WhitelistUsers:   []string{"worker", "api", "api"},
		BlacklistUsers:   []string{"system", "backup"},
		BlacklistQueries: []string{"secret", "(?i)password"},
		WhitelistIPs:     []string{"10.0.0.0/8", "::ffff:192.168.1.5"},
	}
	equivalent := config.FiltersConfig{
		WhitelistUsers:   []string{"api", "worker"},
		BlacklistUsers:   []string{"backup", "system", "system"},
		BlacklistQueries: []string{"(?i)password", "secret"},
		WhitelistIPs:     []string{"192.168.1.5", "10.1.2.3/8"},
	}
	a := analysisFilterFingerprint(base, true)
	if b := analysisFilterFingerprint(equivalent, true); a != b {
		t.Fatalf("equivalent filter sets produced different fingerprints: %s != %s", a, b)
	}
	for _, value := range []string{"api", "system", "secret", "10.0.0.0"} {
		if strings.Contains(a, value) {
			t.Fatalf("fingerprint exposed filter value %q: %s", value, a)
		}
	}
	changes := map[string]func(*config.FiltersConfig){
		"whitelist_users":   func(f *config.FiltersConfig) { f.WhitelistUsers = []string{"different"} },
		"blacklist_users":   func(f *config.FiltersConfig) { f.BlacklistUsers = nil },
		"blacklist_queries": func(f *config.FiltersConfig) { f.BlacklistQueries = []string{"secret"} },
		"whitelist_ips":     func(f *config.FiltersConfig) { f.WhitelistIPs = []string{"10.0.0.0/16"} },
	}
	for name, change := range changes {
		changed := base
		change(&changed)
		if analysisFilterFingerprint(changed, true) == a {
			t.Errorf("changing %s did not change the fingerprint", name)
		}
	}
	if analysisFilterFingerprint(base, false) == a {
		t.Error("counting async insert flushes did not change the fingerprint")
	}

	// The digest of these filters from before the reads left out the work a
	// blacklist cannot judge. Such a baseline counted other rows.
	const before = "sha256:0faf346164d49bca5534bac7fe28160300fdc4241f713e07648735be0f803c9b"
	if analysisFilterFingerprint(config.FiltersConfig{BlacklistUsers: []string{"ops"}}, true) == before {
		t.Error("a blacklist's fingerprint still matches baselines that counted remote work")
	}
}

// The span sample behind attribution gets the per-trace decision scheduled
// export makes, so a filtered query's spans never reach the report or its
// notification. Each trace is one query span plus a child span, which the
// query-span sample leaves out; every query belongs to family qf_1.
func TestBuildAnalysisInput_SpanSampleHonorsFilters(t *testing.T) {
	type query struct{ user, addr, statement string }
	queries := map[string]query{
		"q1": {"app", "::ffff:10.0.0.1", "SELECT 1"},
		"q2": {"app", "::ffff:10.0.0.2", "SELECT secret FROM vault"},
		"q3": {"intruder", "::ffff:10.0.0.3", "SELECT 3"},
		"q4": {"app", "::ffff:192.168.0.9", "SELECT 4"},
	}
	var spans []model.OpenTelemetrySpan
	queryLog := make(map[string]model.QueryLog)
	for _, qid := range []string{"q1", "q2", "q3", "q4"} {
		q := queries[qid]
		trace := uuid.New()
		spans = append(spans,
			model.OpenTelemetrySpan{TraceID: trace, SpanID: 1, OperationName: "query", StartTimeUs: 1_000_000, FinishTimeUs: 2_000_000, Attributes: map[string]string{
				"clickhouse.query_id": qid, "db.statement": q.statement, "log_comment": `{"app":"billing"}`,
			}},
			model.OpenTelemetrySpan{TraceID: trace, SpanID: 2, ParentSpanID: 1, OperationName: "MergeTreeRead", Attributes: map[string]string{}},
		)
		queryLog[qid] = model.QueryLog{QueryID: qid, NormalizedQueryHash: 100, User: q.user, ClientAddress: q.addr}
	}
	families := []model.QueryFamilyRollup{{FamilyID: "qf_1", MemberHashesSorted: []uint64{100}}}

	tests := []struct {
		name        string
		filters     config.FiltersConfig
		wantSpans   int // sampled query spans kept
		wantQueries int // query spans attributed to qf_1
	}{
		{"no filters", config.FiltersConfig{}, 4, 4},
		{"blacklist_queries", config.FiltersConfig{BlacklistQueries: []string{"secret"}}, 3, 3},
		{"whitelist_ips", config.FiltersConfig{WhitelistIPs: []string{"10.0.0.0/8"}}, 3, 3},
		{"whitelist_users", config.FiltersConfig{WhitelistUsers: []string{"app"}}, 3, 3},
		{"blacklist_users", config.FiltersConfig{BlacklistUsers: []string{"intruder"}}, 3, 3},
		{"whitelist_operations", config.FiltersConfig{WhitelistOperations: []string{"query"}}, 4, 4},
		{"combined", config.FiltersConfig{
			BlacklistQueries: []string{"secret"},
			WhitelistIPs:     []string{"10.0.0.0/8"},
			WhitelistUsers:   []string{"app"},
		}, 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testAnalyzeConfig()
			cfg.Filters = tt.filters
			src := &fakeAnalysisSource{normalized: true, families: families, spans: spans, queryLog: queryLog}
			input, err := buildAnalysisInput(context.Background(), src, cfg, "", defaultAnalyzeOptions(), analysis.AnalysisWindow{})
			if err != nil {
				t.Fatalf("buildAnalysisInput: %v", err)
			}
			if !input.Coverage.SpanSampleAvailable {
				t.Fatalf("span sample unavailable: %v", input.Coverage.Warnings)
			}
			if input.Coverage.SpanSampleSize != tt.wantSpans {
				t.Errorf("span sample size = %d, want %d", input.Coverage.SpanSampleSize, tt.wantSpans)
			}
			if input.Coverage.SpansWithQueryID != tt.wantQueries {
				t.Errorf("spans with query_id = %d, want %d", input.Coverage.SpansWithQueryID, tt.wantQueries)
			}
			if got := input.AttributionByFamily["qf_1"].SampledSpans; got != tt.wantQueries {
				t.Errorf("qf_1 attributed spans = %d, want %d", got, tt.wantQueries)
			}
		})
	}
}

// TestBuildAnalysisInput_SpanSampleWithholdsUnjudgedRemoteWork pins that the
// sample leaves out remote work.
func TestBuildAnalysisInput_SpanSampleWithholdsUnjudgedRemoteWork(t *testing.T) {
	query := func(qid string) model.OpenTelemetrySpan {
		return model.OpenTelemetrySpan{TraceID: uuid.New(), SpanID: 1, OperationName: "query", StartTimeUs: 2_000_000, FinishTimeUs: 2_000_010,
			Attributes: map[string]string{"clickhouse.query_id": qid, "db.statement": "SELECT 1"}}
	}
	src := &fakeAnalysisSource{
		normalized: true, spans: []model.OpenTelemetrySpan{query("local"), query("shard")},
		queryLog: map[string]model.QueryLog{
			"local": {QueryID: "local", NormalizedQueryHash: 100, User: "app"}, "shard": {QueryID: "shard", NormalizedQueryHash: 100, User: "app"},
		},
		families: []model.QueryFamilyRollup{{FamilyID: "qf_1", MemberHashesSorted: []uint64{100}}},
		origins:  map[string][]model.QueryOrigin{"shard": {{User: "app", InitialUser: "app"}}},
	}
	cfg := testAnalyzeConfig()
	cfg.Filters.BlacklistQueries = []string{"secret"}
	input, err := buildAnalysisInput(context.Background(), src, cfg, "", defaultAnalyzeOptions(), analysis.AnalysisWindow{})
	if err != nil {
		t.Fatalf("buildAnalysisInput: %v", err)
	}
	if !input.Coverage.SpanSampleAvailable || input.Coverage.SpanSampleSize != 1 {
		t.Errorf("span sample available = %v with %d spans, want the client query's alone; warnings: %v",
			input.Coverage.SpanSampleAvailable, input.Coverage.SpanSampleSize, input.Coverage.Warnings)
	}
}

// querySpanMix builds a span sample shaped like real ClickHouse traces: each
// trace is one `query` span plus children child spans, and only the query span
// can carry clickhouse.query_id. The first withID traces carry it.
func querySpanMix(traces, children, withID int) []model.OpenTelemetrySpan {
	var spans []model.OpenTelemetrySpan
	for i := 0; i < traces; i++ {
		trace := uuid.New()
		attrs := map[string]string{}
		if i < withID {
			attrs["clickhouse.query_id"] = fmt.Sprintf("q%d", i)
		}
		spans = append(spans, model.OpenTelemetrySpan{TraceID: trace, SpanID: 1, OperationName: "query", Attributes: attrs})
		for c := 0; c < children; c++ {
			spans = append(spans, model.OpenTelemetrySpan{TraceID: trace, SpanID: uint64(c + 2), ParentSpanID: 1, OperationName: "MergeTreeRangeReader::read()", Attributes: map[string]string{}})
		}
	}
	return spans
}

// TestAnalyzeQueries_QueryIDCoverageCountsQuerySpans covers both halves of the
// query-ID coverage fix. Release testing found the warning firing on healthy
// data: the ratio was over every span, and child spans drove it to a few
// percent. Counting only the sampled `query` spans then left the warning
// unable to fire: at about 30 child spans per query, a default 1,000-span
// sample held about 32 queries, under the 50-span minimum, even at 0%
// coverage. The sample now holds only `query` spans, so the default limit
// counts queries.
func TestAnalyzeQueries_QueryIDCoverageCountsQuerySpans(t *testing.T) {
	tests := []struct {
		name        string
		spans       []model.OpenTelemetrySpan
		wantSample  int
		wantWithID  int
		wantRatio   float64
		wantWarning bool
		wantExit    int
	}{
		{"healthy: every query span carries the ID", querySpanMix(60, 30, 60), 60, 60, 1, false, 0},
		{"healthy: no child spans", querySpanMix(60, 0, 60), 60, 60, 1, false, 0},
		{"unhealthy: a third of query spans carry the ID", querySpanMix(60, 30, 20), 60, 20, 1.0 / 3, true, analysisPolicyExitCode},
		{"too few query spans for a verdict", querySpanMix(40, 30, 0), 40, 0, 0, false, 0},
		// 6,200 spans: an every-span sample at the default limit would hold
		// about 32 queries and never warn.
		{"no query span carries the ID, 30 child spans each", querySpanMix(200, 30, 0), 200, 0, 0, true, analysisPolicyExitCode},
		{"default limit caps query spans, not child spans", querySpanMix(1500, 30, 1500), 1000, 1000, 1, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeAnalysisSource{normalized: true, spans: tt.spans}
			opts := defaultAnalyzeOptions() // default span sample limit: 1,000
			opts.FailOn = failOnWarning
			var out, errOut bytes.Buffer
			code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", opts, "json", "", &out, &errOut)
			if code != tt.wantExit {
				t.Fatalf("exit = %d, want %d; stderr:\n%s", code, tt.wantExit, errOut.String())
			}
			var report analysis.AnalysisReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("invalid report JSON: %v", err)
			}
			if !src.spanFetchOpts.QuerySpansOnly || src.spanFetchLimit != defaultAnalysisSpanSampleLimit {
				t.Errorf("span sample request = %+v limit %d, want query spans only, limit %d", src.spanFetchOpts, src.spanFetchLimit, defaultAnalysisSpanSampleLimit)
			}
			cov := report.Coverage
			if cov.SpanSampleSize != tt.wantSample || cov.SpansWithQueryID != tt.wantWithID {
				t.Errorf("coverage sizes = %d/%d, want %d/%d", cov.SpanSampleSize, cov.SpansWithQueryID, tt.wantSample, tt.wantWithID)
			}
			if diff := cov.QueryIDRatio - tt.wantRatio; diff > 1e-9 || diff < -1e-9 {
				t.Errorf("query_id_ratio = %v, want %v", cov.QueryIDRatio, tt.wantRatio)
			}
			gotWarning := false
			for _, f := range report.Findings {
				if strings.HasPrefix(f.ID, "coverage:query_id_ratio:") {
					gotWarning = true
				}
			}
			if gotWarning != tt.wantWarning {
				t.Errorf("query_id_ratio finding = %v, want %v; findings: %+v", gotWarning, tt.wantWarning, report.Findings)
			}
		})
	}
}

// A failed trace-filter lookup withholds the whole span sample rather than
// attributing spans the filters could not decide.
func TestBuildAnalysisInput_SpanSampleFailsClosedOnFilterLookupError(t *testing.T) {
	spans := []model.OpenTelemetrySpan{{TraceID: uuid.New(), OperationName: "query", Attributes: map[string]string{"clickhouse.query_id": "q1"}}}
	families := []model.QueryFamilyRollup{{FamilyID: "qf_1", MemberHashesSorted: []uint64{100}}}
	queryLog := map[string]model.QueryLog{"q1": {QueryID: "q1", NormalizedQueryHash: 100, User: "app"}}
	for _, src := range []*fakeAnalysisSource{
		{traceQueriesErr: errors.New("span log down")},
		{originsErr: errors.New("query_log down")},
	} {
		src.normalized, src.families, src.spans, src.queryLog = true, families, spans, queryLog
		cfg := testAnalyzeConfig()
		cfg.Filters.WhitelistUsers = []string{"app"}
		input, err := buildAnalysisInput(context.Background(), src, cfg, "", defaultAnalyzeOptions(), analysis.AnalysisWindow{})
		if err != nil {
			t.Fatalf("buildAnalysisInput: %v", err)
		}
		if input.Coverage.SpanSampleAvailable || input.AttributionByFamily != nil {
			t.Errorf("span sample should be withheld, got available=%v attribution=%v", input.Coverage.SpanSampleAvailable, input.AttributionByFamily)
		}
		if !strings.Contains(strings.Join(input.Coverage.Warnings, "\n"), "trace filters could not resolve") {
			t.Errorf("warnings should name the filter lookup, got %v", input.Coverage.Warnings)
		}
	}
}

func TestBuildAttributionCoverage_MapsSpansToFamilies(t *testing.T) {
	families := []model.QueryFamilyRollup{
		{FamilyID: "qf_1", MemberHashesSorted: []uint64{100}},
	}
	spans := []model.OpenTelemetrySpan{
		// Two spans map to qf_1 via query_id -> normalized hash 100.
		{SpanID: 1, StartTimeUs: 3_000_000, Attributes: map[string]string{"clickhouse.query_id": "q1", "log_comment": `{"app":"billing","query_name":"invoice"}`}},
		{SpanID: 2, StartTimeUs: 2_000_000, Attributes: map[string]string{"clickhouse.query_id": "q2", "log_comment": `{"app":"billing"}`}},
		// No query_id — skipped, and its earlier start does not widen the read.
		{StartTimeUs: 1_000_000, Attributes: map[string]string{}},
	}
	src := &fakeAnalysisSource{
		spans: spans,
		queryLog: map[string]model.QueryLog{
			"q1": {QueryID: "q1", NormalizedQueryHash: 100},
			"q2": {QueryID: "q2", NormalizedQueryHash: 100},
		},
	}

	attr, err := buildAttributionCoverage(context.Background(), src, spans, families, 1)
	if err != nil {
		t.Fatal(err)
	}
	if src.queryLogStartUs != 2_000_000 {
		t.Errorf("query_log lookup start = %d, want 2000000, the earliest query span start", src.queryLogStartUs)
	}
	cov, ok := attr["qf_1"]
	if !ok {
		t.Fatalf("qf_1 missing from attribution: %+v", attr)
	}
	if cov.SampledSpans != 2 {
		t.Errorf("sampled spans = %d, want 2", cov.SampledSpans)
	}
	if cov.WithLogCommentApp != 2 {
		t.Errorf("with app = %d, want 2", cov.WithLogCommentApp)
	}
	if cov.WithLogCommentQueryName != 1 {
		t.Errorf("with query_name = %d, want 1", cov.WithLogCommentQueryName)
	}
	if cov.AppRatio != 1.0 {
		t.Errorf("app ratio = %v, want 1.0", cov.AppRatio)
	}
	if cov.QueryNameRatio != 0.5 {
		t.Errorf("query_name ratio = %v, want 0.5", cov.QueryNameRatio)
	}
}

func TestBuildAttributionCoverage_ReturnsEnrichmentError(t *testing.T) {
	families := []model.QueryFamilyRollup{{FamilyID: "qf_1", MemberHashesSorted: []uint64{100}}}
	spans := []model.OpenTelemetrySpan{{Attributes: map[string]string{"clickhouse.query_id": "q1"}}}
	src := &fakeAnalysisSource{queryLogErr: errors.New("ACCESS_DENIED")}

	attr, err := buildAttributionCoverage(context.Background(), src, spans, families, 1)
	if attr != nil {
		t.Errorf("attribution should be nil on enrichment failure, got %+v", attr)
	}
	if !errors.Is(err, src.queryLogErr) {
		t.Errorf("err = %v, want the enrichment error", err)
	}
}

func TestMainUsageListsAnalyze(t *testing.T) {
	var out bytes.Buffer
	printUsage(&out)
	if !strings.Contains(out.String(), "analyze") {
		t.Errorf("main usage should list the analyze command:\n%s", out.String())
	}
}

// htmlAnalysisSource has one family with a dominant user, client and host, and
// peers with no dimension values.
func htmlAnalysisSource() *fakeAnalysisSource {
	src := &fakeAnalysisSource{normalized: true}
	for i := uint64(1); i <= 6; i++ {
		src.families = append(src.families, model.QueryFamilyRollup{
			FamilyID:            fmt.Sprintf("qf_%016d", i),
			RepresentativeQuery: "SELECT count() FROM db.events WHERE day = ?",
			MemberHashesSorted:  []uint64{100 + i},
			Stats: model.QueryFamilyStats{
				ExecutionCount: 100, P95DurationMs: 50, P95ReadRows: 1000,
				TopUsers: []string{"secret_user"}, TopClients: []string{"secret_client"}, TopTables: []string{"db.secret_table"},
			},
		})
	}
	src.families[0].Stats.P95DurationMs = 4000
	for dim, values := range map[clickhouse.QueryFamilyDimension][2]string{
		clickhouse.QueryFamilyDimensionUser:   {"secret_user", "other_user"},
		clickhouse.QueryFamilyDimensionClient: {"secret_client", "other_client"},
		clickhouse.QueryFamilyDimensionHost:   {"secret_host", "other_host"},
	} {
		src.dimensionCounts = append(src.dimensionCounts,
			clickhouse.QueryFamilyDimensionCount{NormalizedQueryHash: 101, Dimension: dim, Value: values[0], ExecutionCount: 95},
			clickhouse.QueryFamilyDimensionCount{NormalizedQueryHash: 101, Dimension: dim, Value: values[1], ExecutionCount: 5})
	}
	return src
}

// embeddedHTMLReport unpacks the JSON report from an HTML report.
func embeddedHTMLReport(t *testing.T, page string) string {
	t.Helper()
	_, rest, ok := strings.Cut(page, ` id="report">`)
	if !ok {
		t.Fatalf("page has no embedded report:\n%.500s", page)
	}
	packed, _, _ := strings.Cut(rest, "<")
	zip, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(packed)))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(zip)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAnalyzeQueries_HTMLOutput(t *testing.T) {
	var out, errOut bytes.Buffer
	code := analyzeQueriesWithSource(htmlAnalysisSource(), testAnalyzeConfig(), "", defaultAnalyzeOptions(), "html", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	if !strings.HasPrefix(out.String(), "<!DOCTYPE html>") {
		t.Errorf("stdout is not an HTML page:\n%.200s", out.String())
	}
	var report analysis.AnalysisReport
	if err := json.Unmarshal([]byte(embeddedHTMLReport(t, out.String())), &report); err != nil {
		t.Fatal(err)
	}
	if report.SchemaVersion != analysis.ReportSchemaVersion || len(report.Families) != 6 || len(report.Findings) == 0 {
		t.Errorf("embedded report: schema %q, %d families, %d findings", report.SchemaVersion, len(report.Families), len(report.Findings))
	}
}

func TestAnalyzeQueries_HTMLRedactsEverywhere(t *testing.T) {
	secrets := []string{"secret_user", "other_user", "secret_client", "other_client", "secret_host", "other_host", "secret_table"}
	for _, redact := range []bool{false, true} {
		t.Run(fmt.Sprintf("redact=%t", redact), func(t *testing.T) {
			opts := defaultAnalyzeOptions()
			opts.RedactDimensions = redact
			var out, errOut bytes.Buffer
			if code := analyzeQueriesWithSource(htmlAnalysisSource(), testAnalyzeConfig(), "", opts, "html", "", &out, &errOut); code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
			}
			for part, text := range map[string]string{"page": out.String(), "embedded report": embeddedHTMLReport(t, out.String())} {
				if redact {
					for _, secret := range secrets {
						if strings.Contains(text, secret) {
							t.Errorf("redacted %s holds %q", part, secret)
						}
					}
				}
				if want := map[bool]string{false: "secret_user", true: "user_1"}[redact]; !strings.Contains(text, want) {
					t.Errorf("%s lacks %q", part, want)
				}
			}
		})
	}
}

func TestAnalyzeQueries_HTMLToFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.html")
	src := htmlAnalysisSource()
	src.spansErr = errors.New("span log unavailable")
	opts := defaultAnalyzeOptions()
	opts.FailOn = failOnWarning

	var out, errOut bytes.Buffer
	if code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", opts, "html", path, &out, &errOut); code != analysisPolicyExitCode {
		t.Fatalf("exit code = %d, want %d; stderr:\n%s", code, analysisPolicyExitCode, errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout should be quiet:\n%s", out.String())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("mode = %o, want 600", mode)
	}
	page, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), `<ul class="notices">`) {
		t.Error("page does not show the span sample warning")
	}
}

// ClickHouse errors can quote users and hosts. A redacted report keeps only
// the error code, and stderr gets the full text.
func TestAnalyzeQueries_RedactsClickHouseErrors(t *testing.T) {
	serverErr := &chgo.Exception{Code: 201, Message: "Quota for user `secret_user` exceeded on secret_host:9000"}
	for name, breakRead := range map[string]func(*fakeAnalysisSource){
		"span sample": func(src *fakeAnalysisSource) { src.spansErr = fmt.Errorf("read spans: %w", serverErr) },
		"query_log lookup": func(src *fakeAnalysisSource) {
			src.spans = querySpanMix(1, 0, 1)
			src.queryLogErr = serverErr
		},
	} {
		for _, format := range []string{"table", "json", "html"} {
			t.Run(name+"/"+format, func(t *testing.T) {
				src := htmlAnalysisSource()
				breakRead(src)
				opts := defaultAnalyzeOptions()
				opts.RedactDimensions = true
				var out, errOut bytes.Buffer
				if code := analyzeQueriesWithSource(src, testAnalyzeConfig(), "", opts, format, "", &out, &errOut); code != 0 {
					t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
				}
				report := out.String()
				if format == "html" {
					report += embeddedHTMLReport(t, report)
				}
				if strings.Contains(report, "secret_user") || strings.Contains(report, "secret_host") {
					t.Error("report quotes the ClickHouse error")
				}
				if !strings.Contains(report, "ClickHouse error code 201") {
					t.Error("report lacks the ClickHouse error code")
				}
				if !strings.Contains(errOut.String(), "secret_user") {
					t.Errorf("stderr lacks the full error:\n%s", errOut.String())
				}
			})
		}
	}
}

func TestReadWarning_KeepsErrorWithoutRedaction(t *testing.T) {
	var errOut bytes.Buffer
	err := errors.New("dial tcp: refused")
	if got, want := readWarning("span sampling unavailable", err, false, &errOut), "span sampling unavailable: dial tcp: refused"; got != want {
		t.Errorf("warning = %q, want %q", got, want)
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr should stay empty:\n%s", errOut.String())
	}
	if got, want := readWarning("span sampling unavailable", err, true, nil), "span sampling unavailable (details redacted)"; got != want {
		t.Errorf("redacted warning = %q, want %q", got, want)
	}
}

func TestRedactFamilyTables_LabelsWithoutChangingInput(t *testing.T) {
	families := []model.QueryFamilyRollup{
		{Stats: model.QueryFamilyStats{TopTables: []string{"db.a", "db.b"}}},
		{Stats: model.QueryFamilyStats{TopTables: []string{"db.b"}}},
	}
	got := redactFamilyTables(families, newDimensionLabeler())
	if a, b := got[0].Stats.TopTables, got[1].Stats.TopTables; a[0] != "table_1" || a[1] != "table_2" || b[0] != "table_2" {
		t.Errorf("tables = %v and %v, want one label per table", a, b)
	}
	if families[0].Stats.TopTables[0] != "db.a" {
		t.Error("redaction changed the source families")
	}
}

// Config warnings are part of the HTML page. Printed before it, they would
// break the page.
func TestAnalyzeQueries_HTMLKeepsWarningsInThePage(t *testing.T) {
	const warning = "monitor.example is unset"
	cfg := testAnalyzeConfig()
	cfg.EnvWarnings = []string{warning}
	path := filepath.Join(t.TempDir(), "report.html")
	for _, output := range []string{"", path} {
		var out, errOut bytes.Buffer
		if code := analyzeQueriesWithSource(htmlAnalysisSource(), cfg, "", defaultAnalyzeOptions(), "html", output, &out, &errOut); code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
		}
		page := out.String()
		if output != "" {
			if out.Len() != 0 {
				t.Errorf("stdout should be quiet:\n%s", page)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			page = string(data)
		}
		if !strings.HasPrefix(page, "<!DOCTYPE html>") || !strings.Contains(page, "<li>"+warning+"</li>") {
			t.Errorf("page does not start the document and list the warning:\n%.200s", page)
		}
		if strings.Contains(errOut.String(), warning) {
			t.Errorf("warning also printed to stderr:\n%s", errOut.String())
		}
	}
}

func TestBuildAnalysisReportConfig_ReportsLimitsInEffect(t *testing.T) {
	for _, tt := range []struct {
		minExecutions, wantMin uint64
		limit, wantLimit       int
		preview, wantPreview   int
	}{
		{0, 1, 0, 200, 0, 500},
		{3, 3, 50, 50, 80, 80},
		{5, 5, 5000, 1000, 9000, 2000},
	} {
		opts := analyzeQueriesOptions{MinExecutions: tt.minExecutions, FamilyLimit: tt.limit, QueryPreviewLength: tt.preview}
		got := buildAnalysisReportConfig(testAnalyzeConfig(), "", opts)
		if got.MinExecutions != tt.wantMin || got.FamilyLimit != tt.wantLimit {
			t.Errorf("limits for %d and %d = %d and %d, want %d and %d", tt.minExecutions, tt.limit, got.MinExecutions, got.FamilyLimit, tt.wantMin, tt.wantLimit)
		}
		if got.QueryPreviewLength != tt.wantPreview {
			t.Errorf("preview length for %d = %d, want %d", tt.preview, got.QueryPreviewLength, tt.wantPreview)
		}
		// A baseline is judged on the limits it reports. Two flags that read the
		// same groups must be comparable.
		saved := buildBaselineCompatibility(testAnalyzeConfig(), opts, analysis.CoverageSummary{}, false)
		if saved.MinExecutions != got.MinExecutions || saved.FamilyLimit != got.FamilyLimit || saved.QueryPreviewLength != got.QueryPreviewLength {
			t.Errorf("baseline limits = %d, %d, %d; the report has %d, %d, %d", saved.MinExecutions, saved.FamilyLimit, saved.QueryPreviewLength,
				got.MinExecutions, got.FamilyLimit, got.QueryPreviewLength)
		}
	}
}
