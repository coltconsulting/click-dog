package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chgo "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/analysis"
	"github.com/coltconsulting/click-dog/internal/clickhouse"
	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/model"
)

// fakeTraceSource is a canned traceDrilldownSource. Each method records its
// inputs and returns configured values so the report path runs without a live
// ClickHouse.
type fakeTraceSource struct {
	traceIDs    []string
	traceIDsErr error
	// traceIDStart is the earliest query-span start the bridge reports with
	// a non-empty match.
	traceIDStart time.Time
	spans        []model.OpenTelemetrySpan
	spansErr     error
	queryLog     map[string]model.QueryLog
	// queryLogRows, when set, replaces queryLog in the named query's lookup.
	queryLogRows []model.QueryLog
	queryLogErr  error
	// origins replaces the query_log rows the trace filters read for an ID.
	origins map[string][]model.QueryOrigin

	candidates    []model.QueryLog
	candidatesErr error
	normalized    bool
	families      []model.QueryFamilyRollup
	familiesErr   error

	// analysisSpans and dimensionCounts back the findings fan-out's reuse of the
	// `analyze queries` buildAnalysisInput path; they are only read when
	// -fanout findings is requested. analysisSpansErr degrades the span sample to
	// a coverage warning (non-fatal); dimensionErr is a required read whose
	// failure makes the inline analysis-input build fail (so the fan-out degrades
	// to a warning rather than failing the command).
	analysisSpans    []model.OpenTelemetrySpan
	analysisSpansErr error
	dimensionCounts  []clickhouse.QueryFamilyDimensionCount
	dimensionErr     error

	// currentCandidates is the system.processes-backed `current` source.
	// currentCandidatesErr forces the required-search failure. Each call to
	// FetchTraceIDsByQueryID can be made to return increasingly-populated trace
	// IDs via traceIDsByCall to model -wait polling materialization.
	currentCandidates    []model.QueryLog
	currentCandidatesErr error
	traceIDsByCall       [][]string
	traceIDCallCount     int

	// traceQueriesErr fails the per-trace filter lookup.
	traceQueriesErr error

	// serverNow is the server's clock; zero makes ServerTime fail.
	serverNow time.Time

	traceIDQueryID  string
	traceIDSince    time.Time
	spanTraceIDs    []string
	spanSince       time.Time
	spanBlacklist   []string
	spanLimit       int
	queryLogQueryID string
	queryLogSince   time.Time
	queryLogUntil   time.Time
	candidateOpts   clickhouse.RecentQueryCandidateOptions
	currentOpts     clickhouse.CurrentQueryCandidateOptions
	rollupOpts      clickhouse.QueryFamilyRollupOptions
}

func (f *fakeTraceSource) FetchTraceIDsByQueryID(_ context.Context, queryID string, _ int, since time.Time, limit int) ([]string, time.Time, error) {
	f.traceIDQueryID = queryID
	f.traceIDSince = since
	call := f.traceIDCallCount
	f.traceIDCallCount++
	ids := f.traceIDs
	// traceIDsByCall models -wait polling: each successive call returns the
	// next configured result (the last entry repeats once exhausted), so a test
	// can make the trace materialize on the Nth poll.
	if f.traceIDsByCall != nil {
		if call >= len(f.traceIDsByCall) {
			call = len(f.traceIDsByCall) - 1
		}
		ids = f.traceIDsByCall[call]
	}
	ids = ids[:min(len(ids), limit)]
	if len(ids) == 0 {
		return ids, time.Time{}, f.traceIDsErr
	}
	return ids, f.traceIDStart, f.traceIDsErr
}

func (f *fakeTraceSource) ServerTime(context.Context) (time.Time, error) {
	if f.serverNow.IsZero() {
		return time.Time{}, errors.New("server time unavailable")
	}
	return f.serverNow, nil
}

func (f *fakeTraceSource) FetchSpansForTraceIDs(_ context.Context, traceIDs []string, _ int, since time.Time, limit int, blacklist []string) ([]model.OpenTelemetrySpan, error) {
	f.spanTraceIDs = traceIDs
	f.spanSince = since
	f.spanBlacklist = blacklist
	f.spanLimit = limit
	return f.spans[:min(len(f.spans), limit)], f.spansErr
}

// FetchQueryLogByQueryIDs returns no raw query text, as the reader's read by ID
// does not select it.
func (f *fakeTraceSource) FetchQueryLogByQueryIDs(_ context.Context, _ []string, _ int, _ uint64) (map[string][]model.QueryLog, error) {
	rows := make(map[string][]model.QueryLog)
	for _, s := range f.analysisSpans {
		id := s.Attributes["clickhouse.query_id"]
		if ql, ok := f.queryLog[id]; ok {
			ql.Query = ""
			ql.QueryStartUs = s.StartTimeUs
			rows[id] = append(rows[id], ql)
		}
	}
	return rows, f.queryLogErr
}

// FetchQueryLogRows returns the row as the reader does, with its query text and
// unfiltered. Rows from queryLog are client queries'.
func (f *fakeTraceSource) FetchQueryLogRows(_ context.Context, queryID string, _ int, since, until time.Time) ([]model.QueryLog, error) {
	f.queryLogQueryID = queryID
	f.queryLogSince, f.queryLogUntil = since, until
	if f.queryLogErr != nil {
		return nil, f.queryLogErr
	}
	if f.queryLogRows != nil {
		return f.queryLogRows, nil
	}
	if ql, ok := f.queryLog[queryID]; ok {
		ql.IsInitialQuery = true
		return []model.QueryLog{ql}, nil
	}
	return nil, nil
}

// FetchRecentQueryCandidates honors the SQL-level predicates the real builder
// now pushes into the WHERE clause: the -normalized-query-hash exact identity,
// the -match case-insensitive substring OR-group, and the cost-ordered LIMIT.
// Modeling them here (rather than returning the raw slice) keeps the fake
// faithful to the reader after the push-down fix, so the command tests prove the
// LIMIT bounds the matched rows — not a cost-truncated set the command then
// shrinks. f.normalized controls whether the normalized term participates, the
// same gate as the reader's queryLogNormalized.
func (f *fakeTraceSource) FetchRecentQueryCandidates(_ context.Context, opts clickhouse.RecentQueryCandidateOptions) ([]model.QueryLog, error) {
	f.candidateOpts = opts
	if f.candidatesErr != nil {
		return nil, f.candidatesErr
	}

	matched := make([]model.QueryLog, 0, len(f.candidates))
	for _, c := range f.candidates {
		if opts.HasHash && c.NormalizedQueryHash != opts.NormalizedQueryHash {
			continue
		}
		if opts.Match != "" && !fakeCandidateMatches(c, opts.Match, f.normalized) {
			continue
		}
		matched = append(matched, c)
	}
	if opts.Limit > 0 && len(matched) > opts.Limit {
		matched = matched[:opts.Limit]
	}
	return matched, nil
}

// fakeCandidateMatches mirrors the SQL OR-group in recentQueryCandidatesBuilder:
// a case-insensitive substring over query_id, user, client_name,
// client_hostname, tables, databases, plus the normalized query when normalized
// support is present.
func fakeCandidateMatches(ql model.QueryLog, needle string, normalized bool) bool {
	n := strings.ToLower(needle)
	fields := []string{ql.QueryID, ql.User, ql.ClientName, ql.ClientHostname}
	fields = append(fields, ql.TablesVisited...)
	fields = append(fields, ql.DatabasesVisited...)
	if normalized {
		fields = append(fields, ql.NormalizedQuery)
	}
	for _, fld := range fields {
		if fld != "" && strings.Contains(strings.ToLower(fld), n) {
			return true
		}
	}
	return false
}

// FetchCurrentQueryCandidates mirrors the system.processes search: it records
// the options and applies the same -match OR-group over the running-query
// metadata (and normalized preview when supported) plus the candidate-limit, so
// the command tests prove the LIMIT bounds the matched rows.
func (f *fakeTraceSource) FetchCurrentQueryCandidates(_ context.Context, opts clickhouse.CurrentQueryCandidateOptions) ([]model.QueryLog, error) {
	f.currentOpts = opts
	if f.currentCandidatesErr != nil {
		return nil, f.currentCandidatesErr
	}
	matched := make([]model.QueryLog, 0, len(f.currentCandidates))
	for _, c := range f.currentCandidates {
		if opts.Match != "" && !fakeCurrentMatches(c, opts.Match, f.normalized) {
			continue
		}
		matched = append(matched, c)
	}
	if opts.Limit > 0 && len(matched) > opts.Limit {
		matched = matched[:opts.Limit]
	}
	return matched, nil
}

// fakeCurrentMatches mirrors the SQL OR-group in currentQueryCandidatesBuilder:
// a case-insensitive substring over query_id, user, client_name,
// client_hostname, plus the normalized query when normalized support is present.
// system.processes has no tables/databases arrays.
func fakeCurrentMatches(ql model.QueryLog, needle string, normalized bool) bool {
	n := strings.ToLower(needle)
	fields := []string{ql.QueryID, ql.User, ql.ClientName, ql.ClientHostname}
	if normalized {
		fields = append(fields, ql.NormalizedQuery)
	}
	for _, fld := range fields {
		if fld != "" && strings.Contains(strings.ToLower(fld), n) {
			return true
		}
	}
	return false
}

func (f *fakeTraceSource) QueryLogNormalizedSupported() bool { return f.normalized }
func (f *fakeTraceSource) QueryLogOperationSupported() bool  { return false }

func (f *fakeTraceSource) FetchTraceNodes(_ context.Context, traceIDs []uuid.UUID, _ int, _ uint64, _ model.AncestorRead) (map[uuid.UUID][]model.TraceNode, error) {
	if f.traceQueriesErr != nil {
		return nil, f.traceQueriesErr
	}
	all := append(append([]model.OpenTelemetrySpan(nil), f.spans...), f.analysisSpans...)
	return fakeTraceNodes(all, traceIDs), nil
}

func (f *fakeTraceSource) FetchQueryOrigins(_ context.Context, queryIDs []string, _ int, _ uint64) (map[string][]model.QueryOrigin, error) {
	return fakeQueryOrigins(slices.Concat(f.spans, f.analysisSpans), f.queryLog, f.origins, queryIDs), nil
}

func (f *fakeTraceSource) FetchQueryFamilyRollups(_ context.Context, opts clickhouse.QueryFamilyRollupOptions) ([]model.QueryFamilyRollup, error) {
	f.rollupOpts = opts
	return f.families, f.familiesErr
}

// FetchOpenTelemetrySpansWithOpts and FetchQueryFamilyDimensionCounts let the
// fake satisfy queryAnalysisSource (embedded in traceDrilldownSource) so the
// findings fan-out can drive the SAME buildAnalysisInput path as `analyze
// queries`. They are only exercised when -fanout findings is requested.
func (f *fakeTraceSource) FetchOpenTelemetrySpansWithOpts(_ context.Context, _ int, _ time.Duration, limit int, opts clickhouse.FetchOpts) ([]model.OpenTelemetrySpan, error) {
	return sampleSpans(f.analysisSpans, limit, opts), f.analysisSpansErr
}

func (f *fakeTraceSource) FetchQueryFamilyDimensionCounts(_ context.Context, _ clickhouse.QueryFamilyDimensionCountOptions) ([]clickhouse.QueryFamilyDimensionCount, error) {
	return f.dimensionCounts, f.dimensionErr
}

func testTraceConfig() *config.Config {
	cfg := &config.Config{}
	cfg.ClickHouse.Host = "ch.example.internal"
	cfg.Filters.BlacklistOperations = []string{"MergeTreeIndex"}
	return cfg
}

func defaultTraceOptions() analyzeTraceOptions {
	return analyzeTraceOptions{
		Lookback:       time.Hour,
		Timeout:        time.Minute,
		Source:         "other",
		QueryID:        "q-123",
		CandidateLimit: defaultTraceCandidateLimit,
		SpanLimit:      1000,
		Fanout:         fanoutSet{Trace: true, Stats: true},
	}
}

func makeSpan(traceID uuid.UUID, spanID, parent uint64, op string, startUs, finishUs uint64) model.OpenTelemetrySpan {
	return model.OpenTelemetrySpan{
		Hostname:      "host-1",
		TraceID:       traceID,
		SpanID:        spanID,
		ParentSpanID:  parent,
		OperationName: op,
		Kind:          "server",
		StartTimeUs:   startUs,
		FinishTimeUs:  finishUs,
		FinishDate:    time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
		Attributes:    map[string]string{},
	}
}

// ---------------------------------------------------------------------------
// Flag validation and dispatch (exit codes 0 / 2)
// ---------------------------------------------------------------------------

func TestRunAnalyze_TraceVerbDispatches(t *testing.T) {
	// An invalid --source value is rejected as a usage error (exit 2) before any
	// config load — proves dispatch reached runAnalyzeTrace rather than the
	// unknown-command path. (With Phase 2, -source recent is the default and a
	// bare `trace` is a valid invocation, so it no longer fails on usage.)
	var out, errOut bytes.Buffer
	code := runAnalyze([]string{"trace", "-source", "bogus"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "invalid --source") {
		t.Errorf("stderr missing invalid-source rejection:\n%s", errOut.String())
	}
}

func TestRunAnalyze_TraceHelpListsTrace(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyze([]string{"--help"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "trace") {
		t.Errorf("analyze help should list the trace verb:\n%s", out.String())
	}
}

func TestAnalyzeTrace_HelpExits0(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeTrace([]string{"--help"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 for --help", code)
	}
	if !strings.Contains(errOut.String(), "analyze trace") {
		t.Errorf("help text missing:\n%s", errOut.String())
	}
}

func TestAnalyzeTrace_BadFormatExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeTrace([]string{"-query-id", "q1", "-format", "yaml"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "invalid --format") {
		t.Errorf("stderr missing invalid-format message:\n%s", errOut.String())
	}
}

func TestAnalyzeTrace_BadFlagExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAnalyzeTrace([]string{"-nonsense"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestAnalyzeTrace_SourceOtherWithoutIdentityExits2(t *testing.T) {
	// -source other means "drill an explicit identity"; supplying it with no
	// identity flag is a usage error (exit 2).
	var out, errOut bytes.Buffer
	code := runAnalyzeTrace([]string{"-source", "other"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "--source other requires an identity flag") {
		t.Errorf("stderr missing required-identity message:\n%s", errOut.String())
	}
}

// TestAnalyzeTrace_InvalidIdentityExits2 pins the documented usage exit for a
// malformed identity. Release testing found --normalized-query-hash abc
// exiting 1 after connecting, and --trace-id not-a-uuid exiting 0 with a
// report that resolved nothing. Both are rejected before the config loads,
// so the missing --config path here is never read.
func TestAnalyzeTrace_InvalidIdentityExits2(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--normalized-query-hash", "abc"}, `invalid --normalized-query-hash "abc"`},
		{[]string{"--normalized-query-hash", "-1"}, `invalid --normalized-query-hash "-1"`},
		// Zero is rejected like the all-zero trace ID below.
		{[]string{"--normalized-query-hash", "0"}, `invalid --normalized-query-hash "0": want a nonzero`},
		{[]string{"--normalized-query-hash", "18446744073709551616"}, `invalid --normalized-query-hash "18446744073709551616"`},
		{[]string{"--trace-id", "not-a-uuid"}, `invalid --trace-id "not-a-uuid"`},
		{[]string{"--trace-id", "0123456789abcdef0123456789abcde"}, `invalid --trace-id`},
		{[]string{"--trace-id", "00000000000000000000000000000000"}, `invalid --trace-id`},
		{[]string{"--source", "other", "--trace-id", "xyz"}, `invalid --trace-id "xyz"`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := runAnalyzeTrace(append(tc.args, "--config", missing), &out, &errOut)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2; stderr:\n%s", code, errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.want) {
				t.Errorf("stderr = %q, want it to contain %q", errOut.String(), tc.want)
			}
		})
	}
}

func TestValidateTraceIdentity_AcceptsValidForms(t *testing.T) {
	for _, tc := range []struct{ traceID, hash string }{
		{"", ""},
		{"0123456789abcdef0123456789abcdef", ""},
		{"01234567-89ab-cdef-0123-456789abcdef", ""},
		{"01234567-89AB-CDEF-0123-456789ABCDEF", ""},
		{"", "1"},
		{"", "18446744073709551615"},
	} {
		if err := validateTraceIdentity(tc.traceID, tc.hash); err != nil {
			t.Errorf("validateTraceIdentity(%q, %q) = %v, want nil", tc.traceID, tc.hash, err)
		}
	}
}

func TestAnalyzeTraceWizard_RepromptsOnInvalidIdentity(t *testing.T) {
	src := &fakeTraceSource{normalized: true}
	// other -> trace-id -> malformed value (re-asked) -> stdin closes.
	in := strings.NewReader("other\ntrace-id\nnot-a-uuid\n")
	var out, errOut bytes.Buffer
	code := runAnalyzeTraceWizard(in, &out, &errOut, src, testTraceConfig(), "", wizardBaseOptions(), "json", "")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 after stdin closed; stderr:\n%s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), `invalid --trace-id "not-a-uuid"`) {
		t.Errorf("stderr missing invalid trace ID message:\n%s", errOut.String())
	}
	if strings.Count(out.String(), "Identity kind") != 2 {
		t.Errorf("want the identity kind asked again after the invalid value:\n%s", out.String())
	}
}

func TestAnalyzeTrace_NonPositiveSpanLimitExits2(t *testing.T) {
	for _, limit := range []string{"0", "-5"} {
		var out, errOut bytes.Buffer
		code := runAnalyzeTrace([]string{"-query-id", "q1", "-span-limit", limit}, &out, &errOut)
		if code != 2 {
			t.Fatalf("--span-limit %s: exit code = %d, want 2", limit, code)
		}
		if !strings.Contains(errOut.String(), "-span-limit must be positive") {
			t.Errorf("--span-limit %s: stderr missing span-limit message:\n%s", limit, errOut.String())
		}
	}
}

// ---------------------------------------------------------------------------
// Report path scenarios (exit 0 with degradation warnings; exit 1 on required
// failures)
// ---------------------------------------------------------------------------

func TestAnalyzeTrace_TraceFoundProducesReport(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans: []model.OpenTelemetrySpan{
			makeSpan(traceID, 1, 0, "Query", 1_000_000, 5_000_000),    // root, 4000ms
			makeSpan(traceID, 2, 1, "ReadData", 1_500_000, 2_000_000), // child, 500ms
		},
		queryLog: map[string]model.QueryLog{
			"q-123": {
				QueryID:             "q-123",
				QueryKind:           "QueryFinish",
				QueryDurationMs:     4200,
				ReadRows:            1000,
				User:                "etl_user",
				NormalizedQueryHash: 777,
				NormalizedQuery:     "SELECT ? FROM events",
			},
		},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}

	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out.String())
	}
	if report.SchemaVersion != analysis.TraceDrilldownSchemaVersion {
		t.Errorf("schema_version = %q, want %q", report.SchemaVersion, analysis.TraceDrilldownSchemaVersion)
	}
	if report.Trace == nil || report.Trace.SpanCount != 2 {
		t.Fatalf("trace summary missing or wrong span count: %+v", report.Trace)
	}
	if report.Trace.RootOperation != "Query" {
		t.Errorf("root operation = %q, want Query", report.Trace.RootOperation)
	}
	if len(report.Trace.SlowestSpans) == 0 || report.Trace.SlowestSpans[0].OperationName != "Query" {
		t.Errorf("slowest span should be the 4000ms root Query, got %+v", report.Trace.SlowestSpans)
	}
	if report.QueryLog == nil || report.QueryLog.User != "etl_user" {
		t.Errorf("query-log summary missing user: %+v", report.QueryLog)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("trace-found run should have no warnings, got %v", report.Warnings)
	}
	// The blacklist must be threaded into the span fetch.
	if len(src.spanBlacklist) != 1 || src.spanBlacklist[0] != "MergeTreeIndex" {
		t.Errorf("blacklist not threaded to span fetch: %v", src.spanBlacklist)
	}
}

func TestAnalyzeTrace_QueryIDWithNoSpanMatchWarnsExit0(t *testing.T) {
	src := &fakeTraceSource{
		traceIDs: nil, // no trace IDs for this query ID
		queryLog: map[string]model.QueryLog{
			"q-123": {QueryID: "q-123", QueryDurationMs: 10, User: "u"},
		},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("missing trace must still exit 0; got %d, stderr:\n%s", code, errOut.String())
	}

	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Trace != nil {
		t.Errorf("trace section should be omitted when no spans, got %+v", report.Trace)
	}
	if report.QueryLog == nil {
		t.Error("query-log metadata should still be present when the trace is missing")
	}
	if !containsSubstring(report.Warnings, "no trace IDs found") {
		t.Errorf("expected a missing-trace warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_MissingQueryLogRowWarns(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{}, // no row for q-123
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}

	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Trace == nil {
		t.Error("trace section should be present even without a query-log row")
	}
	if report.QueryLog != nil {
		t.Errorf("query-log section should be omitted when no row found, got %+v", report.QueryLog)
	}
	if !containsSubstring(report.Warnings, "no query_log row found") {
		t.Errorf("expected a missing-query-log warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_QueryLogEnrichmentErrorIsNonFatal(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs:    []string{traceID.String()},
		spans:       []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLogErr: errors.New("ACCESS_DENIED"),
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("query-log enrichment failure must be non-fatal; got %d", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if !containsSubstring(report.Warnings, "ACCESS_DENIED") {
		t.Errorf("expected enrichment warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_TraceIDLookupFailureExits1(t *testing.T) {
	src := &fakeTraceSource{traceIDsErr: errors.New("connection reset")}
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "table", "", &out, &errOut)
	if code != 1 {
		t.Fatalf("required trace-id lookup failure should exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "connection reset") {
		t.Errorf("stderr should surface the query error:\n%s", errOut.String())
	}
}

func TestAnalyzeTrace_DirectTraceIDSkipsQueryIDLookup(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		spans: []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
	}
	opts := analyzeTraceOptions{
		Lookback:  time.Hour,
		Timeout:   time.Minute,
		TraceID:   traceID.String(),
		SpanLimit: 1000,
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	if src.traceIDQueryID != "" {
		t.Errorf("query-id lookup should be skipped when -trace-id is set; saw queryID %q", src.traceIDQueryID)
	}
	if len(src.spanTraceIDs) != 1 || src.spanTraceIDs[0] != traceID.String() {
		t.Errorf("span fetch should use the supplied trace ID, got %v", src.spanTraceIDs)
	}
	// No query ID was supplied, so no query-log lookup should run.
	if src.queryLogQueryID != "" {
		t.Errorf("no query-log lookup should run without a query ID, got %q", src.queryLogQueryID)
	}
}

func TestAnalyzeTrace_RedactDimensionsOmitsRawValues(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-123": {QueryID: "q-123", User: "secret_etl_user", ClientName: "secret_client"},
		},
	}
	opts := defaultTraceOptions()
	opts.RedactDimensions = true

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	output := out.String()
	if strings.Contains(output, "secret_etl_user") || strings.Contains(output, "secret_client") {
		t.Errorf("redacted report leaked raw dimension values:\n%s", output)
	}
	if !strings.Contains(output, `"user": "user_1"`) || !strings.Contains(output, `"client_name": "client_name_1"`) {
		t.Errorf("redacted report should use numbered labels like analyze queries:\n%s", output)
	}
}

// TestAnalyzeTrace_RedactionLabelsAreReportWide pins that one raw value keeps
// one label across the trace report and the analysis it embeds: a value the
// candidate labeled first keeps its label in the family breakdowns, and new
// values continue the numbering in the breakdowns' sorted order.
func TestAnalyzeTrace_RedactionLabelsAreReportWide(t *testing.T) {
	labels := newDimensionLabeler()
	ql := model.QueryLog{QueryID: "q-1", User: "alice", ClientName: "cli"}
	var candidate analysis.QueryCandidate
	applyQueryLogToCandidate(&candidate, ql, labels)
	summary := summarizeQueryLog(ql, labels)
	if candidate.User != "user_1" || summary.User != "user_1" {
		t.Fatalf("candidate user %q, query-log user %q; want user_1 in both", candidate.User, summary.User)
	}

	byFamily := map[string]analysis.FamilyDimensionBreakdown{
		"f1": {Values: map[string][]analysis.DimensionHit{
			"user": {{Value: "bob", ExecutionCount: 9}, {Value: "alice", ExecutionCount: 3}, {Value: "carol", ExecutionCount: 1}},
		}},
	}
	redactDimensionBreakdowns(byFamily, labels)
	got := map[string]bool{}
	for _, hit := range byFamily["f1"].Values["user"] {
		got[hit.Value] = true
	}
	for _, want := range []string{"user_1", "user_2", "user_3"} {
		if !got[want] {
			t.Errorf("breakdown labels %v, want %s", got, want)
		}
	}
	if labels.label("user", "alice") != "user_1" || labels.label("user", "bob") != "user_2" || labels.label("user", "carol") != "user_3" {
		t.Errorf("alice keeps user_1 and new values continue in sorted order; got alice=%s bob=%s carol=%s",
			labels.label("user", "alice"), labels.label("user", "bob"), labels.label("user", "carol"))
	}
}

func TestDimensionLabeler_EmptyAndNil(t *testing.T) {
	var raw *dimensionLabeler
	if got := raw.label("user", "alice"); got != "alice" {
		t.Errorf("nil labeler returned %q, want the raw value", got)
	}
	labels := newDimensionLabeler()
	if got := labels.label("client_hostname", ""); got != "" {
		t.Errorf("empty value labeled %q, want empty", got)
	}
	if a, b := labels.label("user", "x"), labels.label("user", "y"); a != "user_1" || b != "user_2" {
		t.Errorf("labels %q, %q; want user_1, user_2", a, b)
	}
	if got := labels.label("user", "x"); got != "user_1" {
		t.Errorf("repeat label %q, want user_1", got)
	}
}

func TestAnalyzeTrace_OutputPathWrites0600(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
	}
	path := filepath.Join(t.TempDir(), "trace.json")

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", path, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout should be quiet when -output is set, got:\n%s", out.String())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("report file not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("report file perms = %o, want 600", perm)
	}
}

// TestAnalyzeTrace_OutputReassertsModeOnExistingFile is the drilldown half of
// the report-permission contract; see the queries-side test for the rationale.
func TestAnalyzeTrace_OutputReassertsModeOnExistingFile(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
	}
	path := filepath.Join(t.TempDir(), "trace.json")
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", path, &out, &errOut)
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

func TestAnalyzeTrace_TableOutputIsCompact(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 5_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-123": {QueryID: "q-123", QueryDurationMs: 4200, User: "etl_user"},
		},
	}
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "table", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	output := out.String()
	for _, want := range []string{"Trace drilldown", "Selected query:", "Trace:", "span_count: 1", "Query log:"} {
		if !strings.Contains(output, want) {
			t.Errorf("table output missing %q:\n%s", want, output)
		}
	}
}

// TestAnalyzeTrace_QueryIDLookupStartsAtTheWindow pins the bridge's span-log
// bound: the query-id lookup reads from the start of the report window, not
// from the whole days the partition filter rounds the lookback up to.
func TestAnalyzeTrace_QueryIDLookupStartsAtTheWindow(t *testing.T) {
	fixedEnd := time.Date(2026, 6, 15, 13, 30, 0, 0, time.UTC)
	prevNow := traceNowFunc
	traceNowFunc = func() time.Time { return fixedEnd }
	defer func() { traceNowFunc = prevNow }()

	src := &fakeTraceSource{}
	opts := defaultTraceOptions()
	opts.QueryID = "q-123"
	opts.Lookback = 90 * time.Minute
	if _, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts); err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}
	if want := fixedEnd.Add(-opts.Lookback); !src.traceIDSince.Equal(want) {
		t.Errorf("query-id lookup since = %s, want the window start %s", src.traceIDSince, want)
	}
}

// TestAnalyzeTrace_ReadsStartAtTheServersWindowWhenThisClockIsAhead pins the
// floor against clock skew: the span log and query_log carry the server's
// clock, so a host clock ahead of it moves the reads back to the server's own
// window start. A host clock behind it keeps the host's earlier start.
func TestAnalyzeTrace_ReadsStartAtTheServersWindowWhenThisClockIsAhead(t *testing.T) {
	fixedEnd := time.Date(2026, 6, 15, 13, 30, 0, 0, time.UTC)
	prevNow := traceNowFunc
	traceNowFunc = func() time.Time { return fixedEnd }
	defer func() { traceNowFunc = prevNow }()

	for _, tt := range []struct {
		name   string
		server time.Time
		want   time.Time
	}{
		{"server behind", fixedEnd.Add(-5 * time.Minute), fixedEnd.Add(-5*time.Minute - time.Hour)},
		{"server ahead", fixedEnd.Add(5 * time.Minute), fixedEnd.Add(-time.Hour)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeTraceSource{serverNow: tt.server}
			opts := defaultTraceOptions()
			opts.QueryID = "q-123"
			opts.Lookback = time.Hour
			if _, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts); err != nil {
				t.Fatalf("buildTraceDrilldownReport: %v", err)
			}
			if !src.traceIDSince.Equal(tt.want) {
				t.Errorf("query-id lookup since = %s, want %s", src.traceIDSince, tt.want)
			}
			if !src.queryLogSince.Equal(tt.want) {
				t.Errorf("query_log lookup start = %v, want %v", src.queryLogSince, tt.want)
			}
		})
	}
}

// TestAnalyzeTrace_SpanFetchStartsAtTheQuery pins the span fetch's span-log
// bound on the query-id path: it reads from the matched query's own start,
// which the bridge reports, even when that is before the report window.
func TestAnalyzeTrace_SpanFetchStartsAtTheQuery(t *testing.T) {
	fixedEnd := time.Date(2026, 6, 15, 13, 30, 0, 0, time.UTC)
	prevNow := traceNowFunc
	traceNowFunc = func() time.Time { return fixedEnd }
	defer func() { traceNowFunc = prevNow }()

	traceID := uuid.New()
	queryStart := fixedEnd.Add(-3 * time.Hour)
	src := &fakeTraceSource{traceIDs: []string{traceID.String()}, traceIDStart: queryStart}
	opts := defaultTraceOptions()
	opts.QueryID = "q-123"
	if _, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts); err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}
	if !src.spanSince.Equal(queryStart) {
		t.Errorf("span fetch since = %s, want the query's start %s", src.spanSince, queryStart)
	}
}

// TestAnalyzeTrace_WaitedSpanFetchStartsAtTheQuery covers -wait: the start
// comes from the poll that found the trace.
func TestAnalyzeTrace_WaitedSpanFetchStartsAtTheQuery(t *testing.T) {
	prev := traceWaitPollInterval
	traceWaitPollInterval = time.Millisecond
	defer func() { traceWaitPollInterval = prev }()

	traceID := uuid.New()
	queryStart := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
	src := &fakeTraceSource{traceIDsByCall: [][]string{nil, {traceID.String()}}, traceIDStart: queryStart}
	opts := defaultTraceOptions()
	opts.QueryID = "q-123"
	opts.Wait = time.Second
	ids, start, err := resolveTraceIDsWithWait(context.Background(), src, opts, 1, queryStart.Add(-time.Hour))
	if err != nil {
		t.Fatalf("resolveTraceIDsWithWait: %v", err)
	}
	if len(ids) != 1 || !start.Equal(queryStart) {
		t.Errorf("ids, start = %v, %s; want [%s], %s", ids, start, traceID, queryStart)
	}
}

// TestAnalyzeTrace_NamedTraceSpanFetchStartsAtTheWindow pins the bound of a
// bare -trace-id, which has only the report window to go by.
func TestAnalyzeTrace_NamedTraceSpanFetchStartsAtTheWindow(t *testing.T) {
	fixedEnd := time.Date(2026, 6, 15, 13, 30, 0, 0, time.UTC)
	prevNow := traceNowFunc
	traceNowFunc = func() time.Time { return fixedEnd }
	defer func() { traceNowFunc = prevNow }()

	src := &fakeTraceSource{}
	opts := defaultTraceOptions()
	opts.TraceID = uuid.New().String()
	opts.Lookback = 90 * time.Minute
	if _, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts); err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}
	if want := fixedEnd.Add(-opts.Lookback); !src.spanSince.Equal(want) {
		t.Errorf("span fetch since = %s, want the window start %s", src.spanSince, want)
	}
}

// ---------------------------------------------------------------------------
// Lookback -> day rounding (shared rule reuse)
// ---------------------------------------------------------------------------

// TestAnalyzeTrace_QueryLogLookupStartsAtWindow pins the event_time floor of
// the selected query's query_log lookup: the query finished inside the
// requested window, so the reader is handed the window start, not the
// day-rounded partition floor.
func TestAnalyzeTrace_QueryLogLookupStartsAtWindow(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{},
	}
	fixedEnd := time.Date(2026, 6, 15, 1, 0, 0, 0, time.UTC)
	prevNow := traceNowFunc
	traceNowFunc = func() time.Time { return fixedEnd }
	defer func() { traceNowFunc = prevNow }()

	opts := defaultTraceOptions()
	opts.Lookback = 90 * time.Minute
	if _, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts); err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}
	if want := fixedEnd.Add(-90 * time.Minute); !src.queryLogSince.Equal(want) {
		t.Errorf("query_log lookup start = %v, want the window start %v", src.queryLogSince, want)
	}
}

func TestAnalyzeTrace_LookbackDayRoundingReusesSharedRule(t *testing.T) {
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

// ---------------------------------------------------------------------------
// Phase 2: source/fanout flag parsing and identity precedence
// ---------------------------------------------------------------------------

func TestResolveTraceSource_Table(t *testing.T) {
	tests := []struct {
		name       string
		source     string
		queryID    string
		traceID    string
		hash       string
		wantSource string
		wantErr    string
	}{
		{name: "recent default no identity", source: "recent", wantSource: "recent"},
		{name: "recent with identity becomes other", source: "recent", queryID: "q1", wantSource: "other"},
		{name: "current no identity", source: "current", wantSource: "current"},
		{name: "current with identity becomes other", source: "current", queryID: "q1", wantSource: "other"},
		{name: "other with identity", source: "other", traceID: "t1", wantSource: "other"},
		{name: "other without identity errors", source: "other", wantErr: "requires an identity flag"},
		{name: "unknown rejected", source: "bogus", wantErr: "invalid --source"},
		{name: "hash counts as identity", source: "recent", hash: "123", wantSource: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveTraceSource(tt.source, tt.queryID, tt.traceID, tt.hash)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.wantSource {
				t.Errorf("source = %q, want %q", got, tt.wantSource)
			}
		})
	}
}

func TestParseFanout_Table(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		want    fanoutSet
		wantErr string
	}{
		{name: "default", spec: "trace,stats", want: fanoutSet{Trace: true, Stats: true}},
		{name: "similar", spec: "trace,stats,similar", want: fanoutSet{Trace: true, Stats: true, Similar: true}},
		{name: "trace always implied", spec: "stats", want: fanoutSet{Trace: true, Stats: true}},
		{name: "stray commas", spec: "trace,,stats,", want: fanoutSet{Trace: true, Stats: true}},
		{name: "findings accepted", spec: "trace,findings", want: fanoutSet{Trace: true, Findings: true}},
		{name: "all views", spec: "stats,similar,findings", want: fanoutSet{Trace: true, Stats: true, Similar: true, Findings: true}},
		{name: "unknown rejected", spec: "trace,bogus", wantErr: "invalid --fanout view"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFanout(tt.spec)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("fanout = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestAnalyzeTrace_NegativeWaitExits2(t *testing.T) {
	// A negative -wait is bad usage (exit 2), validated before any config load.
	var out, errOut bytes.Buffer
	code := runAnalyzeTrace([]string{"-source", "current", "-wait", "-5s"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "-wait must not be negative") {
		t.Errorf("stderr missing negative-wait rejection:\n%s", errOut.String())
	}
}

func TestAnalyzeTrace_FanoutFindingsAccepted(t *testing.T) {
	// findings is now an accepted -fanout view (Phase 5). With a bogus config
	// path the run fails later at config load (exit 1), but it must NOT be
	// rejected as a usage error (exit 2) the way an unknown view is.
	var out, errOut bytes.Buffer
	code := runAnalyzeTrace([]string{"-config", filepath.Join(t.TempDir(), "missing.yaml"), "-query-id", "q1", "-fanout", "trace,findings"}, &out, &errOut)
	if code == 2 {
		t.Fatalf("findings must be accepted, not a usage error; got exit 2:\n%s", errOut.String())
	}
	if strings.Contains(errOut.String(), "invalid --fanout") || strings.Contains(errOut.String(), "not supported") {
		t.Errorf("findings should not be rejected at parse:\n%s", errOut.String())
	}
}

// ---------------------------------------------------------------------------
// Phase 2: recent candidate search + selection (exit 0, no blocking)
// ---------------------------------------------------------------------------

func recentSearchOptions(match string) analyzeTraceOptions {
	return analyzeTraceOptions{
		Lookback:       time.Hour,
		Timeout:        time.Minute,
		Source:         "recent",
		Match:          match,
		CandidateLimit: defaultTraceCandidateLimit,
		SpanLimit:      1000,
		Fanout:         fanoutSet{Trace: true, Stats: true},
	}
}

func TestAnalyzeTrace_SingleCandidateAutoSelects(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		candidates: []model.QueryLog{
			{QueryID: "q-only", NormalizedQueryHash: 42, NormalizedQuery: "SELECT ? FROM events", User: "etl"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-only": {QueryID: "q-only", QueryDurationMs: 1000, NormalizedQueryHash: 42, NormalizedQuery: "SELECT ? FROM events", User: "etl"},
		},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", recentSearchOptions("events"), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("single-candidate output should be a full report, not a list: %v\n%s", err, out.String())
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.QueryID != "q-only" {
		t.Fatalf("expected the single candidate to be selected and drilled, got %+v", report.SelectedCandidate)
	}
	// The search-discovered query_id must appear on the SELECTED candidate, not
	// be misreported as a SUPPLIED identity (the operator supplied -match).
	if report.SuppliedIdentity != nil && report.SuppliedIdentity.QueryID != "" {
		t.Errorf("supplied identity must not carry the search-discovered query_id, got %+v", report.SuppliedIdentity)
	}
	if report.Source != "recent" {
		t.Errorf("source should record the recent search, got %q", report.Source)
	}
	// The query-id lookup must have run for the auto-selected candidate.
	if src.traceIDQueryID != "q-only" {
		t.Errorf("trace lookup should use the selected query_id, got %q", src.traceIDQueryID)
	}
	// The candidate search window must bound to the lookback.
	if src.candidateOpts.Limit != defaultTraceCandidateLimit {
		t.Errorf("candidate limit = %d, want %d", src.candidateOpts.Limit, defaultTraceCandidateLimit)
	}
}

func TestAnalyzeTrace_MultiCandidateListsExit0NoBlock(t *testing.T) {
	src := &fakeTraceSource{
		normalized: true,
		candidates: []model.QueryLog{
			{QueryID: "q-a", QueryDurationMs: 9000, NormalizedQueryHash: 1, NormalizedQuery: "SELECT ? FROM events a"},
			{QueryID: "q-b", QueryDurationMs: 8000, NormalizedQueryHash: 2, NormalizedQuery: "SELECT ? FROM events b"},
		},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", recentSearchOptions("events"), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("multi-candidate must exit 0 (no blocking), got %d; stderr:\n%s", code, errOut.String())
	}
	// A multi-candidate run must NOT drill: no trace lookup, no span fetch.
	if src.traceIDQueryID != "" {
		t.Errorf("multi-candidate run must not drill into a trace, drilled %q", src.traceIDQueryID)
	}
	var list traceCandidateList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("multi-candidate output should be a candidate list: %v\n%s", err, out.String())
	}
	if len(list.Candidates) != 2 {
		t.Fatalf("candidate list = %d, want 2", len(list.Candidates))
	}
	if !strings.Contains(list.Note, "narrow") {
		t.Errorf("candidate list should note narrowing, got %q", list.Note)
	}
	// Raw query text must never leak: the previews are already-normalized.
	if strings.Contains(out.String(), "db.statement") {
		t.Errorf("candidate list leaked raw statement text:\n%s", out.String())
	}
}

func TestAnalyzeTrace_NormalizedHashIdentitySelects(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		candidates: []model.QueryLog{
			{QueryID: "q-a", NormalizedQueryHash: 100, NormalizedQuery: "SELECT ? FROM a"},
			{QueryID: "q-b", NormalizedQueryHash: 200, NormalizedQuery: "SELECT ? FROM b"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-b": {QueryID: "q-b", NormalizedQueryHash: 200, NormalizedQuery: "SELECT ? FROM b"},
		},
	}
	opts := recentSearchOptions("")
	opts.Source = "other"
	opts.NormalizedQueryHash = "200"

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("expected a full report for the resolved hash: %v\n%s", err, out.String())
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.QueryID != "q-b" {
		t.Fatalf("normalized-hash 200 should resolve to q-b, got %+v", report.SelectedCandidate)
	}
	if report.SuppliedIdentity == nil || report.SuppliedIdentity.NormalizedQueryHash != "200" {
		t.Errorf("supplied identity should record the normalized hash, got %+v", report.SuppliedIdentity)
	}
}

func TestAnalyzeTrace_IdentityPrecedenceTraceIDWinsTraceResolution(t *testing.T) {
	// trace-id beats query-id for trace resolution: with both set, the span
	// fetch uses the supplied trace-id directly and the query-id -> trace-id
	// lookup is skipped. The recent candidate search is also skipped because an
	// explicit identity is present.
	traceID := uuid.New()
	src := &fakeTraceSource{
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		candidates: []model.QueryLog{{QueryID: "should-not-be-searched"}},
	}
	opts := analyzeTraceOptions{
		Lookback:            time.Hour,
		Timeout:             time.Minute,
		Source:              "other",
		TraceID:             traceID.String(),
		QueryID:             "q-co",
		NormalizedQueryHash: "999",
		CandidateLimit:      defaultTraceCandidateLimit,
		SpanLimit:           1000,
		Fanout:              fanoutSet{Trace: true, Stats: true},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	// trace-id wins trace resolution: the query-id -> trace-id lookup is skipped.
	if src.traceIDQueryID != "" {
		t.Errorf("trace-id path must skip the query-id -> trace-id lookup, drilled %q", src.traceIDQueryID)
	}
	if len(src.spanTraceIDs) != 1 || src.spanTraceIDs[0] != traceID.String() {
		t.Errorf("span fetch should use the supplied trace ID, got %v", src.spanTraceIDs)
	}
	// An explicit identity skips the recent candidate search entirely.
	if !src.candidateOpts.StartTime.IsZero() {
		t.Errorf("explicit identity must skip the recent candidate search, but it ran: %+v", src.candidateOpts)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	// All supplied identities are recorded for transparency.
	if report.SuppliedIdentity == nil ||
		report.SuppliedIdentity.TraceID != traceID.String() ||
		report.SuppliedIdentity.QueryID != "q-co" ||
		report.SuppliedIdentity.NormalizedQueryHash != "999" {
		t.Errorf("supplied identity should record all supplied flags, got %+v", report.SuppliedIdentity)
	}
}

func TestAnalyzeTrace_NoCandidatesListsExit0(t *testing.T) {
	src := &fakeTraceSource{normalized: true, candidates: nil}
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", recentSearchOptions("nomatch"), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("no-candidate run must exit 0, got %d", code)
	}
	var list traceCandidateList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("expected a candidate list: %v\n%s", err, out.String())
	}
	if len(list.Candidates) != 0 || !strings.Contains(list.Note, "no candidates") {
		t.Errorf("expected an empty list with a narrowing note, got %+v", list)
	}
}

func TestAnalyzeTrace_MatchHitBelowCostLimitStillSelected(t *testing.T) {
	// The defect: -match was filtered in Go AFTER the SQL ORDER BY duration DESC
	// LIMIT candidate-limit, so a match ranking below the top candidate-limit by
	// cost was silently missed. The fix pushes the predicate into SQL so the
	// LIMIT bounds the MATCHED rows. With the predicate in SQL (modeled by the
	// fake), a candidate-limit of 1 must still surface the (cheap) matching query
	// even though several more-expensive non-matching queries exist.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		candidates: []model.QueryLog{
			// Most expensive, but does NOT match "audit_export".
			{QueryID: "q-expensive-1", QueryDurationMs: 9000, NormalizedQuery: "SELECT ? FROM hot_path_a"},
			{QueryID: "q-expensive-2", QueryDurationMs: 8000, NormalizedQuery: "SELECT ? FROM hot_path_b"},
			// The only match — and the cheapest row. Under the old post-limit
			// filtering with candidate-limit=1 it would be dropped.
			{QueryID: "q-cheap-match", QueryDurationMs: 5, NormalizedQuery: "SELECT ? FROM audit_export"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-cheap-match": {QueryID: "q-cheap-match", QueryDurationMs: 5, NormalizedQuery: "SELECT ? FROM audit_export"},
		},
	}
	opts := recentSearchOptions("audit_export")
	opts.CandidateLimit = 1

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	// The match must drill into the cheap matching query — proving the LIMIT now
	// applies to matched rows, not a cost-truncated top-N.
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("expected a full report for the single match, got:\n%s\nerr: %v", out.String(), err)
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.QueryID != "q-cheap-match" {
		t.Fatalf("expected the low-cost matching query to be selected, got %+v", report.SelectedCandidate)
	}
	// The match predicate must be pushed to the source (SQL), not applied post-fetch.
	if src.candidateOpts.Match != "audit_export" {
		t.Errorf("match needle should be pushed into the candidate options, got %q", src.candidateOpts.Match)
	}
	if src.candidateOpts.Limit != 1 {
		t.Errorf("candidate limit should be passed to the source unchanged, got %d", src.candidateOpts.Limit)
	}
}

func TestAnalyzeTrace_NormalizedHashResolvesNonMostExpensive(t *testing.T) {
	// -normalized-query-hash is an explicit identity, not a post-filter on a
	// cost-truncated set: the hash predicate is pushed into SQL so a less-
	// expensive query with the requested hash still resolves even with a tight
	// candidate-limit.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		candidates: []model.QueryLog{
			{QueryID: "q-expensive", QueryDurationMs: 9000, NormalizedQueryHash: 111, NormalizedQuery: "SELECT ? FROM a"},
			{QueryID: "q-target", QueryDurationMs: 12, NormalizedQueryHash: 222, NormalizedQuery: "SELECT ? FROM b"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-target": {QueryID: "q-target", NormalizedQueryHash: 222, NormalizedQuery: "SELECT ? FROM b"},
		},
	}
	opts := recentSearchOptions("")
	opts.Source = "other"
	opts.NormalizedQueryHash = "222"
	opts.CandidateLimit = 1

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("expected a full report for the resolved hash, got:\n%s\nerr: %v", out.String(), err)
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.QueryID != "q-target" {
		t.Fatalf("hash 222 should resolve to the cheaper q-target, got %+v", report.SelectedCandidate)
	}
	// The hash must be pushed into the source options as an explicit identity.
	if !src.candidateOpts.HasHash || src.candidateOpts.NormalizedQueryHash != 222 {
		t.Errorf("hash identity should be pushed into the candidate options, got %+v", src.candidateOpts)
	}
}

func TestAnalyzeTrace_MatchUnsupportedNormalizedFallsBackWithWarning(t *testing.T) {
	// Without normalized support, -match still runs but over metadata only; the
	// fake drops the normalized term to mirror the SQL, and the command emits the
	// previews-unavailable warning.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: false,
		candidates: []model.QueryLog{
			// Would only match on the normalized text (unavailable) — must be dropped.
			{QueryID: "q-norm-only", QueryDurationMs: 9000, NormalizedQuery: "SELECT ? FROM secret_audit"},
			// Matches on a metadata field (user) — must survive.
			{QueryID: "q-meta-match", QueryDurationMs: 5, User: "secret_audit_user"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-meta-match": {QueryID: "q-meta-match", User: "secret_audit_user"},
		},
	}
	opts := recentSearchOptions("secret_audit")

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("expected a full report for the single metadata match, got:\n%s\nerr: %v", out.String(), err)
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.QueryID != "q-meta-match" {
		t.Fatalf("metadata-only match should select q-meta-match, got %+v", report.SelectedCandidate)
	}
	if !containsSubstring(report.Warnings, "-match falls back to candidate metadata only") {
		t.Errorf("expected the metadata-only fallback warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_NormalizedHashUnsupportedEmptyListWithWarning(t *testing.T) {
	// -normalized-query-hash against a ClickHouse without normalized support must
	// NOT run a query against the missing column. The command short-circuits to
	// an empty candidate list with an "unsupported" warning and exits 0.
	src := &fakeTraceSource{
		normalized: false,
		// Even though a row exists, the search must not consult it: the column it
		// would filter on does not exist on this ClickHouse.
		candidates: []model.QueryLog{{QueryID: "q-x", NormalizedQueryHash: 222}},
	}
	opts := recentSearchOptions("")
	opts.Source = "other"
	opts.NormalizedQueryHash = "222"

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("unsupported-hash run must exit 0, got %d; stderr:\n%s", code, errOut.String())
	}
	// Must NOT drill: the source must not have been queried for candidates.
	if !src.candidateOpts.StartTime.IsZero() {
		t.Errorf("unsupported-hash search must short-circuit before the candidate query, but it ran: %+v", src.candidateOpts)
	}
	if src.traceIDQueryID != "" {
		t.Errorf("unsupported-hash run must not drill into a trace, drilled %q", src.traceIDQueryID)
	}
	var list traceCandidateList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("expected a candidate list, got:\n%s\nerr: %v", out.String(), err)
	}
	if len(list.Candidates) != 0 {
		t.Errorf("expected an empty candidate list, got %d", len(list.Candidates))
	}
	if !containsSubstring(list.Warnings, "normalized_query_hash unsupported on this ClickHouse") {
		t.Errorf("expected an unsupported-hash warning, got %v", list.Warnings)
	}
}

func TestAnalyzeTrace_CandidateSearchFailureExits1(t *testing.T) {
	src := &fakeTraceSource{normalized: true, candidatesErr: errors.New("connection reset")}
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", recentSearchOptions("x"), "table", "", &out, &errOut)
	if code != 1 {
		t.Fatalf("required candidate-search failure should exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "connection reset") {
		t.Errorf("stderr should surface the search error:\n%s", errOut.String())
	}
}

func TestAnalyzeTrace_InvalidNormalizedHashExits1(t *testing.T) {
	// A non-numeric -normalized-query-hash reaches the builder (flag parse
	// accepts any string) and fails the required search step.
	src := &fakeTraceSource{normalized: true}
	opts := recentSearchOptions("")
	opts.Source = "other"
	opts.NormalizedQueryHash = "not-a-number"
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "table", "", &out, &errOut)
	if code != 1 {
		t.Fatalf("invalid hash should fail the search step (exit 1), got %d", code)
	}
	if !strings.Contains(errOut.String(), "invalid --normalized-query-hash") {
		t.Errorf("stderr should explain the bad hash:\n%s", errOut.String())
	}
}

// ---------------------------------------------------------------------------
// Phase 2: similar query-family fan-out
// ---------------------------------------------------------------------------

func TestAnalyzeTrace_SimilarMapsToFamily(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		traceIDs:   []string{traceID.String()},
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-123": {QueryID: "q-123", NormalizedQueryHash: 777, NormalizedQuery: "SELECT ? FROM events"},
		},
		families: []model.QueryFamilyRollup{
			{
				FamilyID:            "fam-1",
				RepresentativeQuery: "SELECT ? FROM events",
				MemberHashesSorted:  []uint64{555, 777, 999},
			},
		},
	}
	opts := defaultTraceOptions()
	opts.Fanout.Similar = true

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Family == nil || report.Family.FamilyID != "fam-1" {
		t.Fatalf("similar fan-out should map hash 777 to fam-1, got %+v", report.Family)
	}
	if len(report.Family.MemberHashes) != 3 || report.Family.MemberHashes[1] != "777" {
		t.Errorf("family member hashes = %v, want [555 777 999] as strings", report.Family.MemberHashes)
	}
}

func TestAnalyzeTrace_SimilarUnsupportedRollupsWarnsExit0(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized:  true,
		traceIDs:    []string{traceID.String()},
		spans:       []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:    map[string]model.QueryLog{"q-123": {QueryID: "q-123", NormalizedQueryHash: 777}},
		familiesErr: clickhouse.ErrQueryFamilyRollupsUnsupported,
	}
	opts := defaultTraceOptions()
	opts.Fanout.Similar = true

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("unsupported rollups must degrade to a warning, got %d", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Family != nil {
		t.Errorf("family should be nil when rollups are unsupported, got %+v", report.Family)
	}
	if !containsSubstring(report.Warnings, "query-family rollups are unsupported") {
		t.Errorf("expected an unsupported-rollups warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_SimilarNoMatchingFamilyWarns(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		traceIDs:   []string{traceID.String()},
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:   map[string]model.QueryLog{"q-123": {QueryID: "q-123", NormalizedQueryHash: 777}},
		families: []model.QueryFamilyRollup{
			{FamilyID: "fam-other", MemberHashesSorted: []uint64{111, 222}},
		},
	}
	opts := defaultTraceOptions()
	opts.Fanout.Similar = true

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Family != nil {
		t.Errorf("family should be nil when no rollup contains the hash, got %+v", report.Family)
	}
	if !containsSubstring(report.Warnings, "no query-family rollup contains normalized_query_hash 777") {
		t.Errorf("expected a no-matching-family warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_SimilarMissingHashWarns(t *testing.T) {
	// A selected query with no normalized hash (unsupported CH) can't map to a
	// family; the command warns and continues.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: false,
		traceIDs:   []string{traceID.String()},
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:   map[string]model.QueryLog{"q-123": {QueryID: "q-123"}}, // hash 0
	}
	opts := defaultTraceOptions()
	opts.Fanout.Similar = true

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if !containsSubstring(report.Warnings, "normalized_query_hash is not supported") {
		t.Errorf("expected an unsupported-hash warning, got %v", report.Warnings)
	}
}

// ---------------------------------------------------------------------------
// JSON stability golden for analysis.trace_drilldown.v1
// ---------------------------------------------------------------------------

func TestBuildTraceDrilldownReport_JSONGolden(t *testing.T) {
	// A fixed trace UUID so the golden output is reproducible.
	traceID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	// Realistic microsecond timestamps so the golden time range is meaningful.
	base := uint64(time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC).UnixMicro())
	sec := uint64(time.Second.Microseconds())
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans: []model.OpenTelemetrySpan{
			makeSpan(traceID, 100, 0, "Query", base+1*sec, base+5*sec),      // 4000ms root
			makeSpan(traceID, 200, 100, "ReadData", base+2*sec, base+3*sec), // 1000ms child
		},
		queryLog: map[string]model.QueryLog{
			"q-123": {
				QueryID:             "q-123",
				QueryKind:           "QueryFinish",
				EventTime:           time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
				QueryDurationMs:     4200,
				ReadRows:            1000,
				ReadBytes:           2048,
				ResultRows:          10,
				MemoryUsage:         4096,
				User:                "etl_user",
				ClientName:          "clickhouse-client",
				TablesVisited:       []string{"db.events"},
				NormalizedQueryHash: 777,
				NormalizedQuery:     "SELECT ? FROM events",
			},
		},
		normalized: true,
		families: []model.QueryFamilyRollup{
			{
				FamilyID:            "fam-1",
				RepresentativeQuery: "SELECT ? FROM events",
				MemberHashesSorted:  []uint64{555, 777},
				Stats: model.QueryFamilyStats{
					ExecutionCount:  40,
					SuccessfulCount: 38,
					FailedCount:     2,
					FailureRate:     0.05,
					P95DurationMs:   4100,
					P99DurationMs:   4800,
					MaxMemoryUsage:  1048576,
					P95ReadRows:     250000,
					P95ReadBytes:    8000000,
					FirstSeen:       time.Date(2026, 6, 15, 0, 5, 0, 0, time.UTC),
					LastSeen:        time.Date(2026, 6, 15, 0, 55, 0, 0, time.UTC),
					TopUsers:        []string{"etl_user"},
					TopTables:       []string{"events"},
				},
			},
		},
	}

	// The Phase 2 golden exercises the full populated report: selected
	// candidate, query-log stats, and the similar query-family fan-out.
	opts := defaultTraceOptions()
	opts.NormalizedQueryHash = "777"
	opts.Fanout.Similar = true

	report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts)
	if err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}
	// GeneratedAt and Window are wall-clock; pin them for the golden compare.
	fixedEnd := time.Date(2026, 6, 15, 1, 0, 0, 0, time.UTC)
	report.GeneratedAt = fixedEnd
	report.Window = analysis.AnalysisWindow{Start: fixedEnd.Add(-time.Hour), End: fixedEnd}

	got, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}

	want := `{
  "schema_version": "analysis.trace_drilldown.v1",
  "generated_at": "2026-06-15T01:00:00Z",
  "window": {
    "start": "2026-06-15T00:00:00Z",
    "end": "2026-06-15T01:00:00Z"
  },
  "source": "other",
  "supplied_identity": {
    "query_id": "q-123",
    "normalized_query_hash": "777"
  },
  "selected_candidate": {
    "source": "other",
    "query_id": "q-123",
    "trace_ids": [
      "11111111-2222-3333-4444-555555555555"
    ],
    "event_time": "2026-06-15T00:00:00Z",
    "query_duration_ms": 4200,
    "query_kind": "QueryFinish",
    "user": "etl_user",
    "client_name": "clickhouse-client",
    "normalized_query_hash": 777,
    "normalized_query": "SELECT ? FROM events"
  },
  "trace": {
    "trace_ids": [
      "11111111-2222-3333-4444-555555555555"
    ],
    "span_count": 2,
    "earliest_start": "2026-06-15T00:00:01Z",
    "latest_finish": "2026-06-15T00:00:05Z",
    "root_operation": "Query",
    "slowest_spans": [
      {
        "trace_id": "11111111-2222-3333-4444-555555555555",
        "span_id": "100",
        "operation_name": "Query",
        "kind": "server",
        "duration_ms": 4000,
        "hostname": "host-1"
      },
      {
        "trace_id": "11111111-2222-3333-4444-555555555555",
        "span_id": "200",
        "parent_span_id": "100",
        "operation_name": "ReadData",
        "kind": "server",
        "duration_ms": 1000,
        "hostname": "host-1"
      }
    ]
  },
  "query_log": {
    "query_id": "q-123",
    "query_kind": "QueryFinish",
    "event_time": "2026-06-15T00:00:00Z",
    "query_duration_ms": 4200,
    "read_rows": 1000,
    "read_bytes": 2048,
    "result_rows": 10,
    "memory_usage": 4096,
    "user": "etl_user",
    "client_name": "clickhouse-client",
    "tables": [
      "db.events"
    ],
    "normalized_query_hash": 777,
    "normalized_query": "SELECT ? FROM events"
  },
  "family": {
    "family_id": "fam-1",
    "representative_query": "SELECT ? FROM events",
    "member_hashes": [
      "555",
      "777"
    ],
    "stats": {
      "execution_count": 40,
      "successful_count": 38,
      "failed_count": 2,
      "failure_rate": 0.05,
      "p95_duration_ms": 4100,
      "p99_duration_ms": 4800,
      "max_memory_usage": 1048576,
      "p95_read_rows": 250000,
      "p95_read_bytes": 8000000,
      "first_seen": "2026-06-15T00:05:00Z",
      "last_seen": "2026-06-15T00:55:00Z"
    }
  }
}`
	if string(got) != want {
		t.Errorf("trace drilldown JSON drifted from golden:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// ---------------------------------------------------------------------------
// Phase 4: current source (system.processes) + -wait polling
// ---------------------------------------------------------------------------

func currentSearchOptions(match string) analyzeTraceOptions {
	return analyzeTraceOptions{
		Lookback:       time.Hour,
		Timeout:        time.Minute,
		Source:         "current",
		Match:          match,
		CandidateLimit: defaultTraceCandidateLimit,
		SpanLimit:      1000,
		Fanout:         fanoutSet{Trace: true, Stats: true},
	}
}

func TestAnalyzeTrace_CurrentSingleCandidateDrillsWithElapsed(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		currentCandidates: []model.QueryLog{
			{QueryID: "run-1", ElapsedMs: 4200, User: "etl", NormalizedQuery: "SELECT ? FROM events"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		// Running query: no query-log row yet.
		queryLog: map[string]model.QueryLog{},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", currentSearchOptions("events"), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("single current candidate should produce a full report: %v\n%s", err, out.String())
	}
	if report.Source != "current" {
		t.Errorf("source = %q, want current", report.Source)
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.QueryID != "run-1" {
		t.Fatalf("expected run-1 selected, got %+v", report.SelectedCandidate)
	}
	// The running metadata must survive even with no query-log row.
	if report.SelectedCandidate.ElapsedMs != 4200 {
		t.Errorf("elapsed_ms = %d, want 4200", report.SelectedCandidate.ElapsedMs)
	}
	if report.SelectedCandidate.User != "etl" {
		t.Errorf("running user lost: %+v", report.SelectedCandidate)
	}
	// No query-log row -> warning, but still exit 0.
	if !containsSubstring(report.Warnings, "no query_log row found") {
		t.Errorf("expected a missing-query-log warning for the running query, got %v", report.Warnings)
	}
	// The current search must have been used (not the recent one).
	if src.currentOpts.Limit != defaultTraceCandidateLimit {
		t.Errorf("current search limit = %d, want %d", src.currentOpts.Limit, defaultTraceCandidateLimit)
	}
	if !src.candidateOpts.StartTime.IsZero() {
		t.Errorf("recent search must not run for the current source, but it did: %+v", src.candidateOpts)
	}
}

func TestAnalyzeTrace_CurrentMultiCandidateListsExit0(t *testing.T) {
	src := &fakeTraceSource{
		normalized: true,
		currentCandidates: []model.QueryLog{
			{QueryID: "run-a", ElapsedMs: 9000, NormalizedQuery: "SELECT ? FROM events a"},
			{QueryID: "run-b", ElapsedMs: 8000, NormalizedQuery: "SELECT ? FROM events b"},
		},
	}

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", currentSearchOptions("events"), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("multi current candidate must exit 0, got %d; stderr:\n%s", code, errOut.String())
	}
	if src.traceIDQueryID != "" {
		t.Errorf("multi-candidate run must not drill, drilled %q", src.traceIDQueryID)
	}
	var list traceCandidateList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("multi current candidate output should be a candidate list: %v\n%s", err, out.String())
	}
	if len(list.Candidates) != 2 || list.Source != "current" {
		t.Fatalf("candidate list = %+v, want 2 current candidates", list)
	}
	if list.Candidates[0].ElapsedMs != 9000 {
		t.Errorf("first candidate elapsed_ms = %d, want 9000", list.Candidates[0].ElapsedMs)
	}
}

func TestAnalyzeTrace_CurrentSearchFailureExits1(t *testing.T) {
	src := &fakeTraceSource{normalized: true, currentCandidatesErr: errors.New("connection reset")}
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", currentSearchOptions("x"), "table", "", &out, &errOut)
	if code != 1 {
		t.Fatalf("required current-search failure should exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "connection reset") {
		t.Errorf("stderr should surface the search error:\n%s", errOut.String())
	}
}

func TestAnalyzeTrace_CurrentIncompleteDegradesStatsAndSimilar(t *testing.T) {
	// A running query has no query-log stats and no normalized_query_hash yet:
	// both stats and similar fan-outs degrade to warnings, exit 0.
	src := &fakeTraceSource{
		normalized: true,
		currentCandidates: []model.QueryLog{
			{QueryID: "run-1", ElapsedMs: 1000, User: "etl"},
		},
		traceIDs: nil,                         // trace not materialized yet
		queryLog: map[string]model.QueryLog{}, // no query-log row yet
		families: []model.QueryFamilyRollup{{FamilyID: "fam-x", MemberHashesSorted: []uint64{1, 2}}},
	}
	opts := currentSearchOptions("")
	opts.Fanout.Similar = true

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("incomplete current query must exit 0, got %d; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if report.Trace != nil {
		t.Errorf("trace should be absent when not materialized, got %+v", report.Trace)
	}
	if report.QueryLog != nil {
		t.Errorf("query-log stats should be absent for a running query, got %+v", report.QueryLog)
	}
	if report.Family != nil {
		t.Errorf("similar family should be absent without a normalized hash, got %+v", report.Family)
	}
	// All three degradation warnings must be present.
	if !containsSubstring(report.Warnings, "no trace IDs found") {
		t.Errorf("expected a missing-trace warning, got %v", report.Warnings)
	}
	if !containsSubstring(report.Warnings, "no query_log row found") {
		t.Errorf("expected a missing-query-log warning, got %v", report.Warnings)
	}
	if !containsSubstring(report.Warnings, "normalized_query_hash") {
		t.Errorf("expected a similar-fanout degradation warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_WaitZeroDoesNoPolling(t *testing.T) {
	src := &fakeTraceSource{
		normalized:        true,
		currentCandidates: []model.QueryLog{{QueryID: "run-1", ElapsedMs: 100}},
		traceIDs:          nil, // never materializes
		queryLog:          map[string]model.QueryLog{},
	}
	opts := currentSearchOptions("")
	opts.Wait = 0

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	// -wait 0s means exactly one lookup: no polling.
	if src.traceIDCallCount != 1 {
		t.Errorf("with -wait 0s the trace lookup must run exactly once, ran %d times", src.traceIDCallCount)
	}
}

func TestAnalyzeTrace_WaitMaterializesWithinBound(t *testing.T) {
	prev := traceWaitPollInterval
	traceWaitPollInterval = time.Millisecond
	defer func() { traceWaitPollInterval = prev }()

	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized:        true,
		currentCandidates: []model.QueryLog{{QueryID: "run-1", ElapsedMs: 100}},
		// First two lookups: empty; third lookup: trace materialized.
		traceIDsByCall: [][]string{nil, nil, {traceID.String()}},
		spans:          []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:       map[string]model.QueryLog{},
	}
	opts := currentSearchOptions("")
	opts.Wait = 5 * time.Second

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	// The trace materialized within the wait, so it must appear in the report.
	if report.Trace == nil || report.Trace.SpanCount != 1 {
		t.Fatalf("expected the materialized trace in the report, got %+v", report.Trace)
	}
	if src.traceIDCallCount < 3 {
		t.Errorf("expected polling to re-check until materialization (>=3 calls), got %d", src.traceIDCallCount)
	}
	if containsSubstring(report.Warnings, "no trace IDs found") {
		t.Errorf("materialized trace should not warn about a missing trace: %v", report.Warnings)
	}
}

func TestAnalyzeTrace_WaitBelowPollIntervalStillPolls(t *testing.T) {
	// Regression: a -wait shorter than the poll interval must still do a lookup
	// inside its window. With the interval far larger than -wait, the recheck is
	// scheduled at the remaining wait (not the full interval), so a trace that
	// materializes within the wait is found instead of being missed.
	prev := traceWaitPollInterval
	traceWaitPollInterval = time.Hour
	defer func() { traceWaitPollInterval = prev }()

	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized:        true,
		currentCandidates: []model.QueryLog{{QueryID: "run-1", ElapsedMs: 100}},
		// Empty on the initial lookup; materialized on the first poll.
		traceIDsByCall: [][]string{nil, {traceID.String()}},
		spans:          []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:       map[string]model.QueryLog{},
	}
	opts := currentSearchOptions("")
	opts.Wait = 30 * time.Millisecond

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Trace == nil || report.Trace.SpanCount != 1 {
		t.Fatalf("trace materializing within a sub-interval -wait must appear, got %+v", report.Trace)
	}
	if src.traceIDCallCount < 2 {
		t.Errorf("expected a recheck within the wait window (>=2 calls), got %d", src.traceIDCallCount)
	}
}

func TestAnalyzeTrace_WaitTimesOutCleanly(t *testing.T) {
	prev := traceWaitPollInterval
	traceWaitPollInterval = time.Millisecond
	defer func() { traceWaitPollInterval = prev }()

	src := &fakeTraceSource{
		normalized:        true,
		currentCandidates: []model.QueryLog{{QueryID: "run-1", ElapsedMs: 100}},
		traceIDs:          nil, // never materializes
		queryLog:          map[string]model.QueryLog{},
	}
	opts := currentSearchOptions("")
	opts.Wait = 30 * time.Millisecond

	start := time.Now()
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("a wait that never materializes must still exit 0, got %d", code)
	}
	// The poll must not run forever: it is bounded by -wait.
	if elapsed > 2*time.Second {
		t.Errorf("wait should be bounded by -wait (30ms), took %s", elapsed)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if report.Trace != nil {
		t.Errorf("trace should be absent after a timed-out wait, got %+v", report.Trace)
	}
	if !containsSubstring(report.Warnings, "no trace IDs found") {
		t.Errorf("expected a missing-trace warning after the wait timed out, got %v", report.Warnings)
	}
	// Polling happened (more than the single initial lookup).
	if src.traceIDCallCount < 2 {
		t.Errorf("expected the wait to poll more than once, got %d calls", src.traceIDCallCount)
	}
}

func TestAnalyzeTrace_WaitHonorsTimeoutOverWait(t *testing.T) {
	// -timeout is shorter than -wait: the command must stop at -timeout, never
	// overrunning it, and still exit 0 with a missing-trace warning.
	prev := traceWaitPollInterval
	traceWaitPollInterval = 5 * time.Millisecond
	defer func() { traceWaitPollInterval = prev }()

	src := &fakeTraceSource{
		normalized:        true,
		currentCandidates: []model.QueryLog{{QueryID: "run-1", ElapsedMs: 100}},
		traceIDs:          nil, // never materializes
		queryLog:          map[string]model.QueryLog{},
	}
	opts := currentSearchOptions("")
	opts.Timeout = 50 * time.Millisecond // much shorter than the wait
	opts.Wait = 10 * time.Second

	start := time.Now()
	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	// Must stop near -timeout, well before the 10s -wait.
	if elapsed > 2*time.Second {
		t.Errorf("command must not overrun -timeout (50ms) waiting out the 10s -wait, took %s", elapsed)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if !containsSubstring(report.Warnings, "no trace IDs found") {
		t.Errorf("expected a missing-trace warning when -timeout bounds the wait, got %v", report.Warnings)
	}
}

// ---------------------------------------------------------------------------
// Phase 5: findings fan-out (reuse the analyze-queries registry, filter to the
// selected family, degrade gracefully)
// ---------------------------------------------------------------------------

// skewFamily builds a query-family rollup that trips the real skew analyzer: at
// least skewMinFamilyExecutions executions with one dimension value dominating
// (paired with skewDimCounts below). Using a real analyzer keeps the findings
// path faithful — the trace command runs the SAME compiled-in registry.
func skewFamily(familyID string, hash uint64, repr string) model.QueryFamilyRollup {
	return model.QueryFamilyRollup{
		FamilyID:            familyID,
		RepresentativeQuery: repr,
		MemberHashesSorted:  []uint64{hash},
		Stats:               model.QueryFamilyStats{ExecutionCount: 100},
	}
}

// skewDimCounts returns user-dimension counts for the hash of each user: the
// user has 90 of the family's 100 executions, above
// skewDominanceRatioThreshold, and mm_user has the other 10.
func skewDimCounts(users map[uint64]string) []clickhouse.QueryFamilyDimensionCount {
	var counts []clickhouse.QueryFamilyDimensionCount
	for hash, user := range users {
		counts = append(counts,
			clickhouse.QueryFamilyDimensionCount{NormalizedQueryHash: hash, Dimension: clickhouse.QueryFamilyDimensionUser, Value: user, ExecutionCount: 90},
			clickhouse.QueryFamilyDimensionCount{NormalizedQueryHash: hash, Dimension: clickhouse.QueryFamilyDimensionUser, Value: "mm_user", ExecutionCount: 10},
		)
	}
	return counts
}

// findingsTraceSource wires a selected query (q-sel, hash selHash) to a trace
// plus a multi-family analysis input where every family trips skew. The
// findings fan-out should keep only the selected family's finding.
func findingsTraceSource(t *testing.T, selHash uint64) (*fakeTraceSource, uuid.UUID) {
	t.Helper()
	traceID := uuid.New()
	return &fakeTraceSource{
		normalized: true,
		traceIDs:   []string{traceID.String()},
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{
			"q-sel": {QueryID: "q-sel", NormalizedQueryHash: selHash, NormalizedQuery: "SELECT ? FROM events"},
		},
		// Three families, all skew-tripping. fam-sel owns the selected hash.
		families: []model.QueryFamilyRollup{
			skewFamily("fam-sel", selHash, "SELECT ? FROM events"),
			skewFamily("fam-other-1", 111, "SELECT ? FROM other_a"),
			skewFamily("fam-other-2", 222, "SELECT ? FROM other_b"),
		},
		dimensionCounts: skewDimCounts(map[uint64]string{selHash: "etl_user", 111: "other_user_a", 222: "other_user_b"}),
	}, traceID
}

func findingsTraceOptions() analyzeTraceOptions {
	opts := defaultTraceOptions()
	opts.QueryID = "q-sel"
	opts.Fanout = fanoutSet{Trace: true, Findings: true}
	return opts
}

// TestAnalyzeTrace_RedactedFindingsShareTheCandidateLabels runs the whole
// report: the selected query's user sorts last among the window's users, so a
// findings fan-out with its own labeler would call it user_4. Sharing the
// report's labeler keeps the candidate's user_1 in the finding.
func TestAnalyzeTrace_RedactedFindingsShareTheCandidateLabels(t *testing.T) {
	const selHash = 777
	src, _ := findingsTraceSource(t, selHash)
	src.queryLog["q-sel"] = model.QueryLog{QueryID: "q-sel", User: "zz_etl", NormalizedQueryHash: selHash, NormalizedQuery: "SELECT ? FROM events"}
	src.dimensionCounts = skewDimCounts(map[uint64]string{selHash: "zz_etl", 111: "aa_user", 222: "bb_user"})
	opts := findingsTraceOptions()
	opts.RedactDimensions = true

	var out, errOut bytes.Buffer
	if code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if report.SelectedCandidate == nil || report.SelectedCandidate.User != "user_1" {
		t.Fatalf("selected candidate %+v, want user user_1", report.SelectedCandidate)
	}
	if len(report.Findings) == 0 {
		t.Fatalf("expected a skew finding for the selected family; warnings: %v", report.Warnings)
	}
	findings, err := json.Marshal(report.Findings)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(findings), "user_1") || strings.Contains(string(findings), "user_4") {
		t.Errorf("findings should name the candidate's user_1, not a fresh label:\n%s", findings)
	}
	if strings.Contains(out.String(), "zz_etl") {
		t.Errorf("redacted report leaked a raw user:\n%s", out.String())
	}
}

func TestAnalyzeTrace_FindingsFilteredToSelectedFamily(t *testing.T) {
	const selHash = 777
	src, _ := findingsTraceSource(t, selHash)

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", findingsTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if len(report.Findings) == 0 {
		t.Fatalf("expected findings for the selected family, got none; warnings: %v", report.Warnings)
	}
	// Every surviving finding must belong to the selected family — none of the
	// other families' findings may leak through.
	for _, f := range report.Findings {
		if f.FamilyID != "fam-sel" {
			t.Errorf("finding for non-selected family leaked: id=%s family=%s", f.ID, f.FamilyID)
		}
		if !findingHasHash(f, strconv.FormatUint(selHash, 10)) && f.FamilyID == "" {
			t.Errorf("finding %s neither matches the family id nor the selected hash", f.ID)
		}
	}
}

// A failed span sample leaves out attribution findings. The report keeps the
// other findings and says that the sample failed.
func TestAnalyzeTrace_FindingsWarnWhenTheSpanSampleFails(t *testing.T) {
	src, _ := findingsTraceSource(t, 777)
	src.analysisSpansErr = errors.New("TIMEOUT_EXCEEDED")
	report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", findingsTraceOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Findings) == 0 {
		t.Error("the report lost the findings that need no span sample")
	}
	if want := []string{"findings fan-out: span sampling unavailable: TIMEOUT_EXCEEDED"}; !slices.Equal(report.Warnings, want) {
		t.Errorf("warnings = %q, want %q", report.Warnings, want)
	}
}

func TestAnalyzeTrace_FindingsReuseCompiledRegistry(t *testing.T) {
	// The trace findings fan-out must run the SAME compiled-in registry as
	// analyze queries — no trace-specific analyzer/path. Prove it by building the
	// equivalent analysis input independently, running analysis.NewRegistry()
	// over it, filtering to the selected family, and asserting the trace path
	// produced the identical findings.
	const selHash = 777
	source := func() *fakeTraceSource {
		src, _ := findingsTraceSource(t, selHash)
		// A second finding for the family. The registry emits it after the user
		// finding, and the report sorts it before.
		for _, count := range skewDimCounts(map[uint64]string{selHash: "etl_client"}) {
			count.Dimension = clickhouse.QueryFamilyDimensionClient
			src.dimensionCounts = append(src.dimensionCounts, count)
		}
		return src
	}
	src := source()

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", findingsTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}

	// Independently build the same analysis input the command would and run the
	// compiled-in registry directly. Use a fresh source clone so the command's
	// recorded call state doesn't interfere.
	indep := source()
	window := report.Window
	queriesOpts := analyzeQueriesOptions{
		Lookback:           time.Hour,
		Timeout:            time.Minute,
		MinExecutions:      3,
		FamilyLimit:        200,
		QueryPreviewLength: traceNormalizedQueryPreviewLength,
	}
	input, err := buildAnalysisInput(context.Background(), indep, testTraceConfig(), "", queriesOpts, window)
	if err != nil {
		t.Fatalf("buildAnalysisInput: %v", err)
	}
	reg := analysis.NewRegistry()
	// The registry must be the documented compiled-in set — no trace analyzer.
	wantAnalyzers := []string{"coverage", "resource_hog", "attribution_gap", "skew"}
	if got := reg.AnalyzerNames(); strings.Join(got, ",") != strings.Join(wantAnalyzers, ",") {
		t.Fatalf("registry analyzers = %v, want the compiled-in set %v", got, wantAnalyzers)
	}
	allFindings, _ := reg.Run(context.Background(), input)
	wantFindings := filterFindingsToFamily(allFindings, selHash, report.Family)
	if len(wantFindings) < 2 {
		t.Fatalf("got %d findings for the family, want two to check their order", len(wantFindings))
	}
	analysis.SortFindings(wantFindings, input.Families)

	gotJSON, _ := json.Marshal(report.Findings)
	wantJSON, _ := json.Marshal(wantFindings)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("trace findings differ from the directly-run registry's filtered findings:\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
	// Sanity: the directly-run registry must have produced findings for ALL three
	// families (so the filtering is doing real work), but the report kept only one.
	if len(allFindings) <= len(report.Findings) {
		t.Errorf("expected the registry to emit more findings (%d) than survive filtering (%d)", len(allFindings), len(report.Findings))
	}
}

func TestAnalyzeTrace_FindingsMissingHashWarnsExit0(t *testing.T) {
	// A selected query with no normalized hash (unsupported CH) can't be matched
	// to a family; findings degrade to a warning and an empty section, exit 0.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: false,
		traceIDs:   []string{traceID.String()},
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:   map[string]model.QueryLog{"q-sel": {QueryID: "q-sel"}}, // hash 0
	}
	opts := findingsTraceOptions()

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("missing-hash findings must exit 0, got %d", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(report.Findings) != 0 {
		t.Errorf("findings should be empty without a normalized hash, got %+v", report.Findings)
	}
	if !containsSubstring(report.Warnings, "normalized_query_hash is not supported") {
		t.Errorf("expected a findings-skip warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_FindingsUnsupportedRollupsDegradesExit0(t *testing.T) {
	// Rollups unsupported -> buildAnalysisInput still succeeds (rollups become a
	// coverage gap). No family-specific finding can exist, and strict family-only
	// filtering also excludes the window-scoped coverage finding, so the findings
	// section is empty. The command exits 0 and records a warning so the operator
	// still learns findings could not be matched.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized:  true,
		traceIDs:    []string{traceID.String()},
		spans:       []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:    map[string]model.QueryLog{"q-sel": {QueryID: "q-sel", NormalizedQueryHash: 777}},
		familiesErr: clickhouse.ErrQueryFamilyRollupsUnsupported,
	}
	opts := findingsTraceOptions()

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("unsupported rollups in findings must exit 0, got %d", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	// Strict family-only: nothing survives without a family match — not even the
	// window-scoped coverage finding. Findings empty, exit 0, with a warning so
	// the operator still learns findings could not be matched.
	if len(report.Findings) != 0 {
		t.Errorf("strict family-only findings must be empty with unsupported rollups, got %+v", report.Findings)
	}
	sawWarn := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "no findings matched") {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Errorf("expected a 'no findings matched' warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_FindingsNoMatchingFamilyEmptyWarns(t *testing.T) {
	// Families trip findings, but none owns the selected hash: empty findings
	// section plus a warning, exit 0.
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		traceIDs:   []string{traceID.String()},
		spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog:   map[string]model.QueryLog{"q-sel": {QueryID: "q-sel", NormalizedQueryHash: 999}}, // hash not in any family
		families: []model.QueryFamilyRollup{
			skewFamily("fam-other-1", 111, "SELECT ? FROM other_a"),
			skewFamily("fam-other-2", 222, "SELECT ? FROM other_b"),
		},
		dimensionCounts: skewDimCounts(map[uint64]string{111: "other_user_a", 222: "other_user_b"}),
	}
	opts := findingsTraceOptions()

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("no-matching-family findings must exit 0, got %d", code)
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(report.Findings) != 0 {
		t.Errorf("findings should be empty when no family owns the hash, got %+v", report.Findings)
	}
	if !containsSubstring(report.Warnings, "no findings matched the selected family (normalized_query_hash 999)") {
		t.Errorf("expected a no-match findings warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_FindingsInputErrorDegradesNotFatal(t *testing.T) {
	// A required analysis read (dimension counts) failing must NOT fail the
	// drilldown: the findings fan-out degrades to a warning, exit 0.
	const selHash = 777
	src, _ := findingsTraceSource(t, selHash)
	src.dimensionErr = errors.New("ACCESS_DENIED")

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", findingsTraceOptions(), "json", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("findings analysis-input failure must be non-fatal, got %d; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(report.Findings) != 0 {
		t.Errorf("findings should be empty when the analysis input failed, got %+v", report.Findings)
	}
	if !containsSubstring(report.Warnings, "findings fan-out unavailable") {
		t.Errorf("expected a findings-unavailable warning, got %v", report.Warnings)
	}
}

func TestAnalyzeTrace_FindingsTableOutput(t *testing.T) {
	// The compact table view must render each finding's severity/id/title.
	const selHash = 777
	src, _ := findingsTraceSource(t, selHash)

	var out, errOut bytes.Buffer
	code := analyzeTraceWithSource(src, testTraceConfig(), "", findingsTraceOptions(), "table", "", &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	output := out.String()
	if !strings.Contains(output, "Findings (") {
		t.Errorf("table output missing a Findings section:\n%s", output)
	}
	// The skew finding's severity, analyzer-prefixed id, and title must appear.
	if !strings.Contains(output, "[info]") || !strings.Contains(output, "skew:user:") {
		t.Errorf("findings row should show severity and id:\n%s", output)
	}
	if !strings.Contains(output, "One user dominates query family executions") {
		t.Errorf("findings row should show the title:\n%s", output)
	}
	// Other families' findings must not leak into the table.
	if strings.Contains(output, "fam-other") {
		t.Errorf("table leaked a non-selected family:\n%s", output)
	}
}

func TestFilterFindingsToFamily_Table(t *testing.T) {
	const selHash = 777
	hashStr := strconv.FormatUint(selHash, 10)
	family := &analysis.FamilySummary{FamilyID: "fam-sel", MemberHashes: []string{hashStr}}

	findings := []analysis.Finding{
		{ID: "by-family", FamilyID: "fam-sel"},                                              // matches by family id
		{ID: "by-hash", FamilyID: "fam-merged", NormalizedQueryHashes: []string{hashStr}},   // matches by member hash
		{ID: "coverage", FamilyID: "", NormalizedQueryHashes: nil},                          // window-scoped: excluded (strict family-only)
		{ID: "other-family", FamilyID: "fam-other", NormalizedQueryHashes: []string{"111"}}, // excluded
	}

	got := filterFindingsToFamily(findings, selHash, family)
	gotIDs := make([]string, 0, len(got))
	for _, f := range got {
		gotIDs = append(gotIDs, f.ID)
	}
	want := map[string]bool{"by-family": true, "by-hash": true}
	if len(gotIDs) != len(want) {
		t.Fatalf("kept findings = %v, want exactly %v", gotIDs, want)
	}
	for _, id := range gotIDs {
		if !want[id] {
			t.Errorf("unexpected finding kept: %s", id)
		}
	}
}

func TestBuildTraceDrilldownReport_FindingsJSONGolden(t *testing.T) {
	// The Phase 5 golden exercises a populated findings array under the stable
	// analysis.trace_drilldown.v1 contract. A single skew-tripping selected
	// family keeps the golden deterministic.
	traceID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	base := uint64(time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC).UnixMicro())
	sec := uint64(time.Second.Microseconds())
	const selHash = 777
	src := &fakeTraceSource{
		normalized: true,
		traceIDs:   []string{traceID.String()},
		spans: []model.OpenTelemetrySpan{
			makeSpan(traceID, 100, 0, "Query", base+1*sec, base+5*sec), // 4000ms root
		},
		queryLog: map[string]model.QueryLog{
			"q-sel": {
				QueryID:             "q-sel",
				QueryKind:           "QueryFinish",
				EventTime:           time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
				QueryDurationMs:     4200,
				NormalizedQueryHash: selHash,
				NormalizedQuery:     "SELECT ? FROM events",
			},
		},
		families: []model.QueryFamilyRollup{
			skewFamily("fam-sel", selHash, "SELECT ? FROM events"),
		},
		dimensionCounts: skewDimCounts(map[uint64]string{selHash: "etl_user"}),
	}

	opts := defaultTraceOptions()
	opts.QueryID = "q-sel"
	opts.NormalizedQueryHash = strconv.FormatUint(selHash, 10)
	opts.Fanout = fanoutSet{Trace: true, Stats: true, Findings: true}

	// Pin the command-start clock so the window — and therefore the analysis
	// registry's window-hashed finding IDs — are deterministic for the golden.
	fixedEnd := time.Date(2026, 6, 15, 1, 0, 0, 0, time.UTC)
	prevNow := traceNowFunc
	traceNowFunc = func() time.Time { return fixedEnd }
	defer func() { traceNowFunc = prevNow }()

	report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts)
	if err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}

	got, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}

	want := `{
  "schema_version": "analysis.trace_drilldown.v1",
  "generated_at": "2026-06-15T01:00:00Z",
  "window": {
    "start": "2026-06-15T00:00:00Z",
    "end": "2026-06-15T01:00:00Z"
  },
  "source": "other",
  "supplied_identity": {
    "query_id": "q-sel",
    "normalized_query_hash": "777"
  },
  "selected_candidate": {
    "source": "other",
    "query_id": "q-sel",
    "trace_ids": [
      "11111111-2222-3333-4444-555555555555"
    ],
    "event_time": "2026-06-15T00:00:00Z",
    "query_duration_ms": 4200,
    "query_kind": "QueryFinish",
    "normalized_query_hash": 777,
    "normalized_query": "SELECT ? FROM events"
  },
  "trace": {
    "trace_ids": [
      "11111111-2222-3333-4444-555555555555"
    ],
    "span_count": 1,
    "earliest_start": "2026-06-15T00:00:01Z",
    "latest_finish": "2026-06-15T00:00:05Z",
    "root_operation": "Query",
    "slowest_spans": [
      {
        "trace_id": "11111111-2222-3333-4444-555555555555",
        "span_id": "100",
        "operation_name": "Query",
        "kind": "server",
        "duration_ms": 4000,
        "hostname": "host-1"
      }
    ]
  },
  "query_log": {
    "query_id": "q-sel",
    "query_kind": "QueryFinish",
    "event_time": "2026-06-15T00:00:00Z",
    "query_duration_ms": 4200,
    "normalized_query_hash": 777,
    "normalized_query": "SELECT ? FROM events"
  },
  "findings": [
    {
      "schema_version": "analysis.finding.v1",
      "id": "skew:user:41d74ab389c5",
      "analyzer": "skew",
      "severity": "info",
      "confidence": 1,
      "title": "One user dominates query family executions",
      "summary": "user \"etl_user\" accounts for 90% of 100 executions in this window.",
      "family_id": "fam-sel",
      "normalized_query_hashes": [
        "777"
      ],
      "representative_query": "SELECT ? FROM events",
      "window_start": "2026-06-15T00:00:00Z",
      "window_end": "2026-06-15T01:00:00Z",
      "evidence": {
        "dimension": "user",
        "family_execution_count": 100,
        "ratio": 0.9,
        "value": "etl_user",
        "value_execution_count": 90
      },
      "recommendation": "Verify ownership and workload routing: confirm the dominating user is expected for this family. Concentration is not bad by itself."
    }
  ]
}`
	if string(got) != want {
		t.Errorf("trace drilldown findings JSON drifted from golden:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func containsSubstring(haystack []string, needle string) bool {
	for _, h := range haystack {
		if strings.Contains(h, needle) {
			return true
		}
	}
	return false
}

// A drilldown names its query or trace directly, so the report must still
// omit what the filters exclude: the trace's spans by the per-trace decision
// and whitelist_operations, and the query_log row by the row filters.
func TestBuildTraceDrilldownReport_HonorsFilters(t *testing.T) {
	traceID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	root := makeSpan(traceID, 100, 0, "query", 1_000_000, 5_000_000)
	root.Attributes = map[string]string{"clickhouse.query_id": "q-123", "db.statement": "SELECT * FROM patients"}
	child := makeSpan(traceID, 200, 100, "ReadData", 2_000_000, 3_000_000)
	newSource := func() *fakeTraceSource {
		return &fakeTraceSource{
			traceIDs: []string{traceID.String()},
			spans:    []model.OpenTelemetrySpan{root, child},
			queryLog: map[string]model.QueryLog{
				"q-123": {
					QueryID: "q-123", QueryKind: "QueryFinish", Query: "SELECT * FROM patients",
					User: "etl_user", InitialUser: "etl_user",
					ClientAddress: "10.0.0.5", InitialAddress: "::ffff:10.0.0.5",
					QueryDurationMs: 4200,
				},
			},
		}
	}

	tests := []struct {
		name      string
		filters   config.FiltersConfig
		lookupErr error
		spans     int  // spans in the reported trace; 0 means no trace
		queryLog  bool // whether the query_log section is reported
		warning   string
	}{
		{"no filters", config.FiltersConfig{}, nil, 2, true, ""},
		{"admitting filters", config.FiltersConfig{
			WhitelistUsers: []string{"etl_user"}, WhitelistIPs: []string{"10.0.0.0/8"}, BlacklistQueries: []string{"orders"},
		}, nil, 2, true, ""},
		{"blacklist_users", config.FiltersConfig{BlacklistUsers: []string{"etl_user"}}, nil, 0, false, "a filter rejected it"},
		{"whitelist_users", config.FiltersConfig{WhitelistUsers: []string{"web"}}, nil, 0, false, "a filter rejected it"},
		{"blacklist_queries", config.FiltersConfig{BlacklistQueries: []string{"patients"}}, nil, 0, false, "a filter rejected it"},
		{"whitelist_ips", config.FiltersConfig{WhitelistIPs: []string{"192.0.2.0/24"}}, nil, 0, false, "a filter rejected it"},
		{"whitelist_operations", config.FiltersConfig{WhitelistOperations: []string{"query"}}, nil, 1, true, ""},
		{"lookup error fails closed", config.FiltersConfig{BlacklistQueries: []string{"orders"}}, errors.New("boom"), 0, true, "could not resolve"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := newSource()
			src.traceQueriesErr = tt.lookupErr
			cfg := testTraceConfig()
			cfg.Filters.WhitelistUsers = tt.filters.WhitelistUsers
			cfg.Filters.BlacklistUsers = tt.filters.BlacklistUsers
			cfg.Filters.BlacklistQueries = tt.filters.BlacklistQueries
			cfg.Filters.WhitelistIPs = tt.filters.WhitelistIPs
			cfg.Filters.WhitelistOperations = tt.filters.WhitelistOperations

			report, err := buildTraceDrilldownReport(context.Background(), src, cfg, "", defaultTraceOptions())
			if err != nil {
				t.Fatalf("buildTraceDrilldownReport: %v", err)
			}
			gotSpans := 0
			if report.Trace != nil {
				gotSpans = report.Trace.SpanCount
			}
			if gotSpans != tt.spans {
				t.Errorf("trace spans = %d, want %d", gotSpans, tt.spans)
			}
			if (report.QueryLog != nil) != tt.queryLog {
				t.Errorf("query_log reported = %v, want %v", report.QueryLog != nil, tt.queryLog)
			}
			if !tt.queryLog && report.SelectedCandidate != nil && report.SelectedCandidate.User != "" {
				t.Errorf("an excluded query_log row leaked into the candidate: user %q", report.SelectedCandidate.User)
			}
			if tt.warning != "" && !strings.Contains(strings.Join(report.Warnings, "\n"), tt.warning) {
				t.Errorf("warnings %q do not mention %q", report.Warnings, tt.warning)
			}
		})
	}
}

// The named query's section holds only a row the filters admit. A client can
// reuse an ID, and the warning tells a rejected row from no row at all.
func TestBuildTraceDrilldownReport_NamedQueryRows(t *testing.T) {
	allowed := model.QueryLog{QueryID: "q-123", Query: "SELECT 1", NormalizedQuery: "SELECT ?", User: "app", InitialUser: "app", IsInitialQuery: true}
	rejected := model.QueryLog{QueryID: "q-123", Query: "SELECT ssn FROM patients WHERE id = 7", NormalizedQuery: "SELECT ssn FROM patients WHERE id = ?", User: "ops", InitialUser: "ops", IsInitialQuery: true}
	remote := model.QueryLog{QueryID: "q-123", Query: "SELECT remote", NormalizedQuery: "SELECT remote", User: "default", InitialUser: "app"}
	ddl := model.QueryLog{QueryID: "q-123", Query: "SELECT ddl", NormalizedQuery: "SELECT ddl"}
	sent := model.QueryLog{QueryID: "q-123", Query: "SELECT sent", NormalizedQuery: "SELECT sent", User: "app", InitialUser: "app", IsInitialQuery: true, HTTPUserAgent: "ClickHouse/26.8.59.1"}
	tests := []struct {
		name    string
		rows    []model.QueryLog
		filters config.FiltersConfig
		want    string // the reported normalized query; empty when no row is
		warning string
	}{
		{"newest without filters", []model.QueryLog{rejected, allowed}, config.FiltersConfig{}, rejected.NormalizedQuery, ""},
		{"blacklist_queries skips the newest", []model.QueryLog{rejected, allowed}, config.FiltersConfig{BlacklistQueries: []string{"id = 7"}}, "SELECT ?", ""},
		{"blacklist_users skips the newest", []model.QueryLog{rejected, allowed}, config.FiltersConfig{BlacklistUsers: []string{"ops"}}, "SELECT ?", ""},
		{"blacklist_queries rejects all", []model.QueryLog{rejected}, config.FiltersConfig{BlacklistQueries: []string{"patients"}}, "", "configured filters exclude"},
		{"whitelist_users rejects all", []model.QueryLog{rejected}, config.FiltersConfig{WhitelistUsers: []string{"app"}}, "", "configured filters exclude"},
		{"no row", []model.QueryLog{}, config.FiltersConfig{WhitelistUsers: []string{"app"}}, "", "no query_log row found"},
		{"remote work without filters", []model.QueryLog{remote}, config.FiltersConfig{}, "SELECT remote", ""},
		{"blacklist_queries cannot check remote work", []model.QueryLog{remote}, config.FiltersConfig{BlacklistQueries: []string{"patients"}}, "", "the blacklists cannot check"},
		{"blacklist_queries skips remote work", []model.QueryLog{remote, allowed}, config.FiltersConfig{BlacklistQueries: []string{"patients"}}, "SELECT ?", ""},
		{"blacklist_queries cannot check a query another server sent", []model.QueryLog{sent}, config.FiltersConfig{BlacklistQueries: []string{"patients"}}, "", "the blacklists cannot check"},
		{"blacklist_users checks remote work that records its user", []model.QueryLog{remote}, config.FiltersConfig{BlacklistUsers: []string{"ops"}}, "SELECT remote", ""},
		{"blacklist_users cannot check remote work that records none", []model.QueryLog{ddl}, config.FiltersConfig{BlacklistUsers: []string{"ops"}}, "", "the blacklists cannot check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeTraceSource{queryLogRows: tt.rows}
			cfg := testTraceConfig()
			cfg.Filters.BlacklistQueries = tt.filters.BlacklistQueries
			cfg.Filters.BlacklistUsers = tt.filters.BlacklistUsers
			cfg.Filters.WhitelistUsers = tt.filters.WhitelistUsers
			report, err := buildTraceDrilldownReport(context.Background(), src, cfg, "", defaultTraceOptions())
			if err != nil {
				t.Fatalf("buildTraceDrilldownReport: %v", err)
			}
			got := ""
			if report.QueryLog != nil {
				got = report.QueryLog.NormalizedQuery
			}
			if got != tt.want || report.SelectedCandidate.NormalizedQuery != tt.want {
				t.Errorf("query_log section %q, candidate %q, want %q", got, report.SelectedCandidate.NormalizedQuery, tt.want)
			}
			if tt.warning != "" && !strings.Contains(strings.Join(report.Warnings, "\n"), tt.warning) {
				t.Errorf("warnings %q do not mention %q", report.Warnings, tt.warning)
			}
		})
	}
}

// A search picks one query, and the report must show that one, although a later
// query used the same ID.
func TestAnalyzeTrace_ReportsTheSelectedQueryOfAReusedID(t *testing.T) {
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	row := func(hash uint64, text string, finished time.Time) model.QueryLog {
		return model.QueryLog{QueryID: "q-123", QueryKind: "QueryFinish", EventTime: finished, QueryDurationMs: 1500,
			NormalizedQueryHash: hash, NormalizedQuery: text, IsInitialQuery: true}
	}
	selected, later := row(100, "SELECT selected", at), row(200, "SELECT later", at.Add(time.Minute))
	src := &fakeTraceSource{normalized: true, candidates: []model.QueryLog{selected}, queryLogRows: []model.QueryLog{later, selected}}
	opts := defaultTraceOptions()
	opts.QueryID, opts.Source, opts.NormalizedQueryHash = "", "recent", "100"

	subject, err := selectTraceSubject(context.Background(), src, opts, analysis.AnalysisWindow{})
	if err != nil {
		t.Fatalf("selectTraceSubject: %v", err)
	}
	report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", subject.opts)
	if err != nil {
		t.Fatalf("buildTraceDrilldownReport: %v", err)
	}
	if report.QueryLog == nil || report.QueryLog.NormalizedQuery != "SELECT selected" || report.SelectedCandidate.NormalizedQueryHash != 100 {
		t.Errorf("query_log section %+v, candidate %+v, want the selected query", report.QueryLog, report.SelectedCandidate)
	}
	// The read returns only the newest rows of the ID, so it must end at the
	// selected one.
	if !src.queryLogUntil.Equal(at) {
		t.Errorf("the lookup reads rows until %v, want the selected query's %v", src.queryLogUntil, at)
	}
}

// A drilldown of a distributed query leaves out the remote work the blacklists
// cannot judge, keeps the rest of the trace, and warns once with the count. It
// says the trace is omitted only when something else left out spans too.
func TestBuildTraceDrilldownReport_WithholdsUnjudgedRemoteWork(t *testing.T) {
	traceID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	query := func(id uint64, qid string) model.OpenTelemetrySpan {
		s := makeSpan(traceID, id, 0, "query", 1_000_000, 5_000_000)
		s.Attributes = map[string]string{"clickhouse.query_id": qid, "db.statement": "SELECT * FROM patients"}
		return s
	}
	client := query(100, "q-123")
	shard := []model.OpenTelemetrySpan{query(300, "q-shard"), makeSpan(traceID, 400, 300, "ReadData", 2_000_000, 3_000_000)}
	whole := append([]model.OpenTelemetrySpan{client}, shard...)
	// A span whose query is still running has no query span above it yet.
	running := makeSpan(traceID, 500, 499, "ReadData", 2_000_000, 3_000_000)
	fromUser := model.QueryOrigin{User: "etl_user", InitialUser: "etl_user"}
	ddl := model.QueryOrigin{}
	byQuery := config.FiltersConfig{BlacklistQueries: []string{"orders"}}
	byUser := config.FiltersConfig{BlacklistUsers: []string{"intern"}}
	byQueryAndOperation := config.FiltersConfig{BlacklistQueries: []string{"orders"}, WhitelistOperations: []string{"none"}}
	for _, tt := range []struct {
		name    string
		filters config.FiltersConfig
		spans   []model.OpenTelemetrySpan
		origin  model.QueryOrigin
		want    int
		warning string
		omitted bool // whether the report says the trace is omitted
	}{
		{"no blacklist", config.FiltersConfig{}, whole, fromUser, 3, "", false},
		{"blacklist_queries", byQuery, whole, fromUser, 1, "2 of 3 spans left out", false},
		{"blacklist_queries, every span", byQuery, shard, fromUser, 0, "2 of 2 spans left out", false},
		{"blacklist_users, initial user recorded", byUser, whole, fromUser, 3, "", false},
		{"blacklist_users, no initial user", byUser, whole, ddl, 1, "2 of 3 spans left out", false},
		{"blacklist_users, every span", byUser, shard, ddl, 0, "2 of 2 spans left out", false},
		{"the rest rejected by operation", byQueryAndOperation, whole, fromUser, 0, "2 of 3 spans left out", true},
		{"the rest from a running query", byQuery, append(slices.Clone(shard), running), fromUser, 0, "2 of 3 spans left out", true},
		{"a running query alone", byQuery, []model.OpenTelemetrySpan{running}, fromUser, 0, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeTraceSource{
				traceIDs: []string{traceID.String()},
				spans:    slices.Clone(tt.spans),
				queryLog: map[string]model.QueryLog{"q-123": {QueryID: "q-123", QueryKind: "QueryFinish", User: "etl_user", InitialUser: "etl_user"}},
				origins:  map[string][]model.QueryOrigin{"q-shard": {tt.origin}},
			}
			cfg := testTraceConfig()
			cfg.Filters.BlacklistQueries = tt.filters.BlacklistQueries
			cfg.Filters.BlacklistUsers = tt.filters.BlacklistUsers
			cfg.Filters.WhitelistOperations = tt.filters.WhitelistOperations
			report, err := buildTraceDrilldownReport(context.Background(), src, cfg, "", defaultTraceOptions())
			if err != nil {
				t.Fatalf("buildTraceDrilldownReport: %v", err)
			}
			got := 0
			if report.Trace != nil {
				got = report.Trace.SpanCount
			}
			if got != tt.want {
				t.Errorf("trace spans = %d, want %d", got, tt.want)
			}
			var leftOut, omitted []string
			for _, w := range report.Warnings {
				if strings.Contains(w, "spans left out") {
					leftOut = append(leftOut, w)
				}
				if strings.Contains(w, "trace omitted") {
					omitted = append(omitted, w)
				}
			}
			if tt.warning == "" && len(leftOut) != 0 || tt.warning != "" && (len(leftOut) != 1 || !strings.Contains(leftOut[0], tt.warning)) {
				t.Errorf("warnings = %q, want %q once", report.Warnings, tt.warning)
			}
			if (len(omitted) == 1) != tt.omitted || len(omitted) > 1 {
				t.Errorf("warnings = %q, want the trace reported as omitted: %v", report.Warnings, tt.omitted)
			}
		})
	}
}

// The report warns in both formats when there are more spans or traces than
// --span-limit. Exactly the limit gives no warning. The limit covers all the
// traces together.
func TestAnalyzeTrace_WarnsWhenSpanLimitCutsTheTrace(t *testing.T) {
	for _, tt := range []struct {
		name   string
		traces int
		spans  int
		want   int
		more   string // What the warning says there is more of; empty for no warning.
	}{
		{"below the limit", 1, 2, 2, ""},
		{"at the limit", 1, 3, 3, ""},
		{"one above the limit", 1, 4, 3, "spans"},
		{"far above the limit", 1, 9, 3, "spans"},
		{"two traces at the limit together", 2, 3, 3, ""},
		{"two traces above the limit together", 2, 4, 3, "spans"},
		{"as many traces as the limit", 3, 3, 3, ""},
		{"more traces than the limit", 4, 3, 3, "traces"},
		{"more traces and more spans than the limit", 4, 4, 3, "spans"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			warning := "there are more than 3 " + tt.more + ", so this report is incomplete. Raise --span-limit to read more"
			src := &fakeTraceSource{
				queryLog: map[string]model.QueryLog{"q-123": {QueryID: "q-123"}},
			}
			ids := make([]uuid.UUID, tt.traces)
			for i := range ids {
				ids[i] = uuid.New()
				src.traceIDs = append(src.traceIDs, ids[i].String())
			}
			for i := range tt.spans {
				src.spans = append(src.spans, makeSpan(ids[i%tt.traces], uint64(i+1), 0, "Query", 1_000_000, 2_000_000))
			}
			opts := defaultTraceOptions()
			opts.SpanLimit = 3

			var out, errOut bytes.Buffer
			if code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut); code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
			}
			var report analysis.TraceDrilldownReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, out.String())
			}
			if report.Trace == nil || report.Trace.SpanCount != tt.want {
				t.Errorf("trace = %+v, want %d spans", report.Trace, tt.want)
			}
			var want []string
			if tt.more != "" {
				want = []string{warning}
			}
			if !slices.Equal(report.Warnings, want) {
				t.Errorf("warnings = %q, want %q", report.Warnings, want)
			}

			out.Reset()
			if code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "table", "", &out, &errOut); code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
			}
			if got := strings.Contains(out.String(), "  warning: "+warning+"\n"); got != (tt.more != "") {
				t.Errorf("table shows the warning = %v, want %v:\n%s", got, tt.more != "", out.String())
			}
		})
	}
}

// The limit counts spans before the filters run. Filters that remove spans
// neither hide the warning nor cause it.
func TestBuildTraceDrilldownReport_SpanLimitWarningWithFilters(t *testing.T) {
	traceID := uuid.New()
	// The last span is the one past the limit in the cut trace.
	spans := []model.OpenTelemetrySpan{
		makeSpan(traceID, 1, 0, "Keep", 1_000_000, 2_000_000),
		makeSpan(traceID, 2, 1, "Drop", 1_000_000, 2_000_000),
		makeSpan(traceID, 3, 1, "Drop", 1_000_000, 2_000_000),
		makeSpan(traceID, 4, 1, "Extra", 1_000_000, 2_000_000),
	}
	for _, tt := range []struct {
		name      string
		spans     []model.OpenTelemetrySpan
		whitelist string
		filterErr error
		want      int
		cut       bool
		omitted   bool
	}{
		{"cut, some removed", spans, "Keep", nil, 1, true, false},
		{"cut, only the span past the limit allowed", spans, "Extra", nil, 0, true, true},
		{"cut, filters failed", spans, "", errors.New("TIMEOUT_EXCEEDED"), 0, true, true},
		{"at the limit, some removed", spans[:3], "Keep", nil, 1, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeTraceSource{
				traceIDs:        []string{traceID.String()},
				spans:           tt.spans,
				queryLog:        map[string]model.QueryLog{"q-123": {QueryID: "q-123"}},
				traceQueriesErr: tt.filterErr,
			}
			cfg := testTraceConfig()
			if tt.whitelist != "" {
				cfg.Filters.WhitelistOperations = []string{tt.whitelist}
			}
			if tt.filterErr != nil {
				cfg.Filters.BlacklistQueries = []string{"patients"}
			}
			opts := defaultTraceOptions()
			opts.SpanLimit = 3
			report, err := buildTraceDrilldownReport(context.Background(), src, cfg, "", opts)
			if err != nil {
				t.Fatalf("buildTraceDrilldownReport: %v", err)
			}
			got := 0
			if report.Trace != nil {
				got = report.Trace.SpanCount
			}
			if got != tt.want {
				t.Errorf("trace spans = %d, want %d", got, tt.want)
			}
			warnings := strings.Join(report.Warnings, "\n")
			if strings.Contains(warnings, "--span-limit") != tt.cut {
				t.Errorf("warnings = %q, want the --span-limit warning: %v", report.Warnings, tt.cut)
			}
			if strings.Contains(warnings, "trace omitted") != tt.omitted {
				t.Errorf("warnings = %q, want the trace reported as omitted: %v", report.Warnings, tt.omitted)
			}
		})
	}
}

// A report reads at most MaxSpanQueryLimit spans, so the warning at that size
// names it and does not suggest a higher --span-limit.
func TestBuildTraceDrilldownReport_SpanLimitCeiling(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    slices.Repeat([]model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)}, clickhouse.MaxSpanQueryLimit+1),
		queryLog: map[string]model.QueryLog{"q-123": {QueryID: "q-123"}},
	}
	for _, limit := range []int{clickhouse.MaxSpanQueryLimit, 2 * clickhouse.MaxSpanQueryLimit} {
		opts := defaultTraceOptions()
		opts.SpanLimit = limit
		report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts)
		if err != nil {
			t.Fatalf("buildTraceDrilldownReport: %v", err)
		}
		if src.spanLimit != clickhouse.MaxSpanQueryLimit+1 || report.Trace == nil || report.Trace.SpanCount != clickhouse.MaxSpanQueryLimit {
			t.Errorf("--span-limit %d: read limit %d, trace %+v", limit, src.spanLimit, report.Trace)
		}
		want := []string{"there are more than 100000 spans, the most --span-limit allows, so this report is incomplete"}
		if !slices.Equal(report.Warnings, want) {
			t.Errorf("--span-limit %d: warnings = %q, want %q", limit, report.Warnings, want)
		}
	}
}

// The lookup reads one trace past the limit, and the report must not show it.
func TestBuildTraceDrilldownReport_TraceIDsStopAtTheSpanLimit(t *testing.T) {
	src := &fakeTraceSource{queryLog: map[string]model.QueryLog{"q-123": {QueryID: "q-123"}}}
	for range 5 {
		src.traceIDs = append(src.traceIDs, uuid.New().String())
	}
	opts := defaultTraceOptions()
	opts.SpanLimit = 3
	report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := src.traceIDs[:3]; !slices.Equal(src.spanTraceIDs, want) || !slices.Equal(report.SelectedCandidate.TraceIDs, want) {
		t.Errorf("fetched spans of %v and reported %v, want %v", src.spanTraceIDs, report.SelectedCandidate.TraceIDs, want)
	}
	// No span came back, as when the operation blacklist excludes them all, so
	// the warning must not say that there are more spans.
	if warnings := strings.Join(report.Warnings, "\n"); !strings.Contains(warnings, "more than 3 traces") || strings.Contains(warnings, "more than 3 spans") {
		t.Errorf("warnings = %q, want one about traces and none about spans", report.Warnings)
	}
}

// ClickHouse errors can quote users and hosts. A redacted report keeps only
// the error code, and stderr gets the full text.
func TestAnalyzeTrace_RedactsClickHouseErrors(t *testing.T) {
	serverErr := &chgo.Exception{Code: 201, Message: "Quota for user `secret_user` exceeded on secret_host:9000"}
	for name, breakRead := range map[string]func(*fakeTraceSource, *config.Config, *analyzeTraceOptions){
		"trace filters": func(src *fakeTraceSource, cfg *config.Config, _ *analyzeTraceOptions) {
			src.traceQueriesErr = fmt.Errorf("read queries: %w", serverErr)
			cfg.Filters.BlacklistQueries = []string{"patients"}
		},
		"query_log": func(src *fakeTraceSource, _ *config.Config, _ *analyzeTraceOptions) { src.queryLogErr = serverErr },
		"similar": func(src *fakeTraceSource, _ *config.Config, opts *analyzeTraceOptions) {
			src.familiesErr = serverErr
			opts.Fanout.Similar = true
		},
		"findings": func(src *fakeTraceSource, _ *config.Config, opts *analyzeTraceOptions) {
			src.dimensionErr = serverErr
			opts.Fanout.Findings = true
		},
		"findings span sample": func(src *fakeTraceSource, _ *config.Config, opts *analyzeTraceOptions) {
			src.analysisSpansErr = serverErr
			opts.Fanout.Findings = true
		},
	} {
		for _, format := range []string{"table", "json"} {
			for _, redact := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/redact=%t", name, format, redact), func(t *testing.T) {
					traceID := uuid.New()
					src := &fakeTraceSource{
						traceIDs:   []string{traceID.String()},
						spans:      []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
						queryLog:   map[string]model.QueryLog{"q-123": {QueryID: "q-123", NormalizedQueryHash: 101}},
						normalized: true,
						families:   []model.QueryFamilyRollup{{FamilyID: "qf_1", MemberHashesSorted: []uint64{101}}},
					}
					cfg, opts := testTraceConfig(), defaultTraceOptions()
					opts.RedactDimensions = redact
					breakRead(src, cfg, &opts)

					var out, errOut bytes.Buffer
					if code := analyzeTraceWithSource(src, cfg, "", opts, format, "", &out, &errOut); code != 0 {
						t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
					}
					if got := strings.Contains(out.String(), "secret_user"); got == redact {
						t.Errorf("report quotes the ClickHouse error = %v, want %v:\n%s", got, !redact, out.String())
					}
					if got := strings.Contains(out.String(), "ClickHouse error code 201 (details redacted)"); got != redact {
						t.Errorf("report gives only the error code = %v, want %v:\n%s", got, redact, out.String())
					}
					if got := strings.Contains(errOut.String(), "secret_user"); got != redact {
						t.Errorf("stderr has the full error = %v, want %v:\n%s", got, redact, errOut.String())
					}
				})
			}
		}
	}
}

// hostileName is a client name that clears the terminal and adds a line that
// looks like the report's own.
const (
	hostileName      = "app\x1b[2J\nWarnings:\n  warning: forged\u202e"
	hostileNameShown = `app\u001b[2J\nWarnings:\n  warning: forged\u202e`
)

func checkHostileNameShown(t *testing.T, out string, fields ...string) {
	t.Helper()
	if strings.ContainsAny(out, "\x1b\u202e") {
		t.Errorf("output holds a control or text-direction character:\n%q", out)
	}
	if strings.Contains(out, "\n  warning: forged") {
		t.Errorf("output holds a forged line:\n%s", out)
	}
	for _, field := range fields {
		if !strings.Contains(out, field+hostileNameShown) {
			t.Errorf("output lacks %q:\n%s", field+hostileNameShown, out)
		}
	}
}

func TestAnalyzeTrace_TableShowsControlCharactersAsCodes(t *testing.T) {
	traceID := uuid.New()
	span := makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)
	span.Hostname = hostileName
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{span},
		queryLog: map[string]model.QueryLog{"q-123": {
			QueryID: "q-123", User: hostileName, ClientName: hostileName,
			NormalizedQuery: hostileName, TablesVisited: []string{hostileName},
		}},
	}
	var out, errOut bytes.Buffer
	if code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "table", "", &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	checkHostileNameShown(t, out.String(), "server=", "  user: ", "client_name: ", "normalized_query: ", "tables: ")

	// JSON has its own escapes and must keep the value.
	out.Reset()
	if code := analyzeTraceWithSource(src, testTraceConfig(), "", defaultTraceOptions(), "json", "", &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.QueryLog == nil || report.QueryLog.ClientName != hostileName {
		t.Errorf("JSON query_log = %+v, want the client name unchanged", report.QueryLog)
	}
}

func TestTraceCandidates_ShowControlCharactersAsCodes(t *testing.T) {
	candidates := []analysis.QueryCandidate{{QueryID: hostileName, User: hostileName, NormalizedQuery: hostileName}, {QueryID: "q-2"}}
	list, err := renderTraceCandidateList(traceCandidateList{Candidates: candidates, Warnings: []string{hostileName}}, "table")
	if err != nil {
		t.Fatal(err)
	}
	checkHostileNameShown(t, list, "query_id=", "user=", "    ", "  warning: ")

	var out, errOut bytes.Buffer
	w := &wizPrompter{r: bufio.NewReader(strings.NewReader("1\n"))}
	if _, ok := promptTraceCandidatePick(w, &out, &errOut, candidates); !ok {
		t.Fatalf("no candidate picked; stderr:\n%s", errOut.String())
	}
	checkHostileNameShown(t, out.String(), "query_id=", "user=", "      ")
}

// Each slow span keeps the server that recorded it.
func TestBuildTraceDrilldownReport_SpansFromSeveralServers(t *testing.T) {
	traceID := uuid.New()
	first, second := makeSpan(traceID, 1, 0, "Query", 1_000_000, 3_000_000), makeSpan(traceID, 2, 1, "Query", 1_000_000, 2_000_000)
	second.Hostname = "host-2"
	src := &fakeTraceSource{
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{first, second},
		queryLog: map[string]model.QueryLog{"q-123": {QueryID: "q-123"}},
	}
	report, err := buildTraceDrilldownReport(context.Background(), src, testTraceConfig(), "", defaultTraceOptions())
	if err != nil {
		t.Fatal(err)
	}
	servers := make(map[string]string)
	for _, span := range report.Trace.SlowestSpans {
		servers[span.SpanID] = span.Hostname
	}
	if servers["1"] != "host-1" || servers["2"] != "host-2" {
		t.Errorf("servers by span = %v, want 1 on host-1 and 2 on host-2", servers)
	}
}

func TestRenderTraceTable_FamilyStats(t *testing.T) {
	report := analysis.TraceDrilldownReport{
		SchemaVersion: analysis.TraceDrilldownSchemaVersion,
		Family: &analysis.FamilySummary{
			FamilyID: "fam-1",
			Stats: &analysis.FamilyStatsSummary{
				ExecutionCount: 40, FailedCount: 2, FailureRate: 0.05,
				P95DurationMs: 4100, P99DurationMs: 4800,
				MaxMemoryUsage: 1048576, P95ReadRows: 250000, P95ReadBytes: 8000000,
			},
		},
	}
	out, err := renderTraceDrilldownReport(report, "table")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"executions: 40  failed: 2 (5.0%)  p95_ms: 4100  p99_ms: 4800",
		"max_memory: 1048576  p95_read_rows: 250000  p95_read_bytes: 8000000",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestRenderTraceTable_SlowestSpansShowServer(t *testing.T) {
	tests := []struct {
		name  string
		spans []analysis.TraceSpanBrief
		want  string
	}{
		{
			name: "long, short, and missing server names",
			spans: []analysis.TraceSpanBrief{
				{SpanID: "1", OperationName: "query", DurationMs: 4000, Hostname: "ch-1"},
				{SpanID: "2", ParentSpanID: "1", OperationName: "query", DurationMs: 3900, Hostname: "clickhouse-shard-03-replica-1.db.example"},
				{SpanID: "3", ParentSpanID: "1", OperationName: "query", DurationMs: 12},
			},
			want: "  slowest spans:\n" +
				"        4000ms  query                        server=ch-1                                     span=1 parent=-\n" +
				"        3900ms  query                        server=clickhouse-shard-03-replica-1.db.example span=2 parent=1\n" +
				"          12ms  query                        server=-                                        span=3 parent=1\n",
		},
		{
			name: "non-ASCII server name",
			spans: []analysis.TraceSpanBrief{
				{SpanID: "1", OperationName: "query", DurationMs: 5, Hostname: "zürich-2"},
				{SpanID: "2", ParentSpanID: "1", OperationName: "query", DurationMs: 4, Hostname: "ch-1"},
			},
			want: "  slowest spans:\n" +
				"           5ms  query                        server=zürich-2 span=1 parent=-\n" +
				"           4ms  query                        server=ch-1     span=2 parent=1\n",
		},
		{
			name: "no span names a server",
			spans: []analysis.TraceSpanBrief{
				{SpanID: "1", OperationName: "query", DurationMs: 5},
				{SpanID: "2", ParentSpanID: "1", OperationName: "query", DurationMs: 4},
			},
			want: "  slowest spans:\n" +
				"           5ms  query                        server=- span=1 parent=-\n" +
				"           4ms  query                        server=- span=2 parent=1\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := renderTraceDrilldownReport(analysis.TraceDrilldownReport{
				Trace: &analysis.TraceSummary{SpanCount: len(tt.spans), SlowestSpans: tt.spans},
			}, "table")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tt.want) {
				t.Errorf("table output:\n%s\nwant it to contain:\n%s", out, tt.want)
			}
		})
	}
}

// TestAnalyzeTrace_RedactionKeepsSpanServers pins that --redact-dimensions
// leaves the servers' names in both formats: they are not client dimensions.
func TestAnalyzeTrace_RedactionKeepsSpanServers(t *testing.T) {
	for format, want := range map[string]string{
		"table": "server=host-1 span=1",
		"json":  `"hostname": "host-1"`,
	} {
		t.Run(format, func(t *testing.T) {
			traceID := uuid.New()
			src := &fakeTraceSource{
				traceIDs: []string{traceID.String()},
				spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
				queryLog: map[string]model.QueryLog{
					"q-123": {QueryID: "q-123", User: "secret_etl_user"},
				},
			}
			opts := defaultTraceOptions()
			opts.RedactDimensions = true

			var out, errOut bytes.Buffer
			if code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, format, "", &out, &errOut); code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
			}
			if !strings.Contains(out.String(), want) {
				t.Errorf("redacted %s report should contain %q:\n%s", format, want, out.String())
			}
			if strings.Contains(out.String(), "secret_etl_user") {
				t.Errorf("redacted %s report leaked the user:\n%s", format, out.String())
			}
		})
	}
}

// TestAnalyzeTrace_RedactedCandidateListNumbersInListOrder pins redaction on
// the multi-candidate list: values are numbered in list order, a repeat keeps
// its label, and no raw value appears.
func TestAnalyzeTrace_RedactedCandidateListNumbersInListOrder(t *testing.T) {
	src := &fakeTraceSource{
		normalized: true,
		candidates: []model.QueryLog{
			{QueryID: "q-a", NormalizedQuery: "SELECT ? FROM events a", User: "alice_secret", ClientName: "cli_secret", ClientAddress: "10.9.9.9"},
			{QueryID: "q-b", NormalizedQuery: "SELECT ? FROM events b", User: "bob_secret", ClientName: "cli_secret"},
			{QueryID: "q-c", NormalizedQuery: "SELECT ? FROM events c", User: "alice_secret"},
		},
	}
	opts := recentSearchOptions("events")
	opts.RedactDimensions = true

	var out, errOut bytes.Buffer
	if code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var list traceCandidateList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("want a candidate list: %v\n%s", err, out.String())
	}
	var users []string
	for _, c := range list.Candidates {
		users = append(users, c.User)
	}
	if want := []string{"user_1", "user_2", "user_1"}; strings.Join(users, ",") != strings.Join(want, ",") {
		t.Errorf("candidate users = %v, want %v", users, want)
	}
	if list.Candidates[0].ClientName != "client_name_1" || list.Candidates[1].ClientName != "client_name_1" || list.Candidates[0].ClientAddress != "client_address_1" {
		t.Errorf("client labels = %+v", list.Candidates)
	}
	for _, raw := range []string{"alice_secret", "bob_secret", "cli_secret", "10.9.9.9"} {
		if strings.Contains(out.String(), raw) {
			t.Errorf("redacted candidate list leaked %q:\n%s", raw, out.String())
		}
	}
}

// TestAnalyzeTrace_RedactedCurrentCandidate pins redaction on a running query
// drilled from system.processes, which has no query-log row yet.
func TestAnalyzeTrace_RedactedCurrentCandidate(t *testing.T) {
	traceID := uuid.New()
	src := &fakeTraceSource{
		normalized: true,
		currentCandidates: []model.QueryLog{
			{QueryID: "run-1", ElapsedMs: 4200, User: "etl_secret", ClientHostname: "host_secret", NormalizedQuery: "SELECT ? FROM events"},
		},
		traceIDs: []string{traceID.String()},
		spans:    []model.OpenTelemetrySpan{makeSpan(traceID, 1, 0, "Query", 1_000_000, 2_000_000)},
		queryLog: map[string]model.QueryLog{},
	}
	opts := currentSearchOptions("events")
	opts.RedactDimensions = true

	var out, errOut bytes.Buffer
	if code := analyzeTraceWithSource(src, testTraceConfig(), "", opts, "json", "", &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, errOut.String())
	}
	var report analysis.TraceDrilldownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if c := report.SelectedCandidate; c == nil || c.User != "user_1" || c.ClientHostname != "client_hostname_1" {
		t.Fatalf("selected candidate = %+v, want user_1 and client_hostname_1", report.SelectedCandidate)
	}
	for _, raw := range []string{"etl_secret", "host_secret"} {
		if strings.Contains(out.String(), raw) {
			t.Errorf("redacted current drill leaked %q:\n%s", raw, out.String())
		}
	}
}

// TestRedactDimensionBreakdowns_NilLabelerStillRedacts pins that the function
// redacts even when no labeler is passed, since a nil labeler leaves values raw.
func TestRedactDimensionBreakdowns_NilLabelerStillRedacts(t *testing.T) {
	byFamily := map[string]analysis.FamilyDimensionBreakdown{
		"f1": {Values: map[string][]analysis.DimensionHit{
			"user": {{Value: "bob_secret", ExecutionCount: 9}, {Value: "alice_secret", ExecutionCount: 3}},
		}},
	}
	redactDimensionBreakdowns(byFamily, nil)
	got := map[string]bool{}
	for _, hit := range byFamily["f1"].Values["user"] {
		got[hit.Value] = true
	}
	if !got["user_1"] || !got["user_2"] || got["bob_secret"] || got["alice_secret"] {
		t.Errorf("labels = %v, want user_1 and user_2 and no raw values", got)
	}
}
