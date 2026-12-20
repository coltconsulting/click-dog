//go:build integration

package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/model"
	"github.com/coltconsulting/click-dog/internal/processor"
)

// onlyRow returns the single query_log row read for an ID no other query used.
func onlyRow(t *testing.T, rows map[string][]model.QueryLog, queryID string) model.QueryLog {
	t.Helper()
	if len(rows[queryID]) != 1 {
		t.Fatalf("query %s has %d query_log rows, want 1", queryID, len(rows[queryID]))
	}
	return rows[queryID][0]
}

// TestIntegration_QueryLogRowMatchesSpan pins what MatchQueryLog relies on: the
// start ClickHouse logs for a query falls within the query's own span. So a
// reused ID gives each span its own query's row, and every server's part of a
// distributed query finds its row too.
func TestIntegration_QueryLogRowMatchesSpan(t *testing.T) {
	s := newRemoteWorkSuite(t)
	ctx := context.Background()

	rowsOf := func(t *testing.T, spans []model.OpenTelemetrySpan) map[string][]model.QueryLog {
		t.Helper()
		rows, err := s.cluster.FetchQueryLogByQueryIDs(ctx, processor.UniqueQueryIDs(spans), 1, processor.EarliestQueryStartUs(spans))
		if err != nil {
			t.Fatalf("FetchQueryLogByQueryIDs: %v", err)
		}
		return rows
	}

	t.Run("one ID used by two queries", func(t *testing.T) {
		s := s.in(t)
		queryID := "reused-" + s.marker
		statements := []string{"SELECT 'allowed', sleep(0.1)", "SELECT 'patients' AS secret, sleep(0.1) FROM numbers(1)"}
		traces := make([]uuid.UUID, len(statements))
		for i, statement := range statements {
			traces[i] = uuid.New()
			traced := clickhouse.Context(ctx, clickhouse.WithQueryID(queryID), clickhouse.WithSpan(
				oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
					TraceID: oteltrace.TraceID(traces[i]), SpanID: oteltrace.SpanID{7: byte(i + 1)}, TraceFlags: oteltrace.FlagsSampled,
				})))
			if err := s.conns[0].Exec(traced, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		var spans []model.OpenTelemetrySpan
		for _, trace := range traces {
			spans = append(spans, s.spans(trace, 1)...)
		}
		rows := rowsOf(t, spans)
		if len(rows[queryID]) != 2 {
			t.Fatalf("read %d rows of the reused ID, want 2", len(rows[queryID]))
		}
		bySpan, matched := processor.MatchQueryLogs(spans, rows)
		if matched != 1 {
			t.Errorf("matched %d IDs, want 1", matched)
		}
		for i, trace := range traces {
			at := slices.IndexFunc(spans, func(sp model.OpenTelemetrySpan) bool {
				return sp.TraceID == trace && sp.OperationName == "query"
			})
			ql, ok := bySpan[model.KeyOf(spans[at])]
			if !ok || strings.Contains(ql.NormalizedQuery, "secret") != (i == 1) {
				t.Errorf("query %d got the row %q (matched %v)", i, ql.NormalizedQuery, ok)
			}
		}

		// The trace drilldown reads the text, so blacklist_queries holds for the
		// row it names.
		named, err := s.sidecars[0].FetchQueryLogRows(ctx, queryID, 1, s.since, time.Time{})
		if err != nil || len(named) != 2 {
			t.Fatalf("FetchQueryLogRows returned %d rows, want 2: %v", len(named), err)
		}
		f, err := filter.NewQueryFilter(config.FiltersConfig{BlacklistQueries: []string{"'patients'"}})
		if err != nil {
			t.Fatal(err)
		}
		ql, ok, _ := newestAdmittedRow(named, f)
		if !ok || !strings.Contains(ql.Query, "'allowed'") {
			t.Errorf("admitted row = %q (%v), want the allowed query's", ql.Query, ok)
		}
	})

	userFilter := config.FiltersConfig{WhitelistUsers: []string{"default"}}

	// ClickHouse writes the client query's start on the row of a query that
	// failed before it started, so a shard's row starts before the shard's span.
	t.Run("a shard refuses its part", func(t *testing.T) {
		s := s.in(t)
		local, dist := s.table("refused_part")
		s.exec("ALTER TABLE %s ON CLUSTER test_cluster ADD COLUMN extra UInt64 SETTINGS alter_sync = 2", local)
		s.exec("ALTER TABLE %s ADD COLUMN extra UInt64", dist)
		if err := s.conns[1].Exec(ctx, "ALTER TABLE "+local+" DROP COLUMN extra"); err != nil {
			t.Fatal(err)
		}
		trace := uuid.New()
		traced := clickhouse.Context(ctx, clickhouse.WithSpan(oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
			TraceID: oteltrace.TraceID(trace), SpanID: oteltrace.SpanID{7: 1}, TraceFlags: oteltrace.FlagsSampled,
		})))
		// Node 1 waits for its own rows, so node 2 gets its part before it fails.
		if err := s.conns[0].Exec(traced, "SELECT sum(extra), sum(sleepEachRow(0.01)) FROM "+dist); err == nil {
			t.Fatal("the query succeeded, want node 2 to refuse its part")
		}
		spans := s.spans(trace, 1, 2)
		at := slices.IndexFunc(spans, func(sp model.OpenTelemetrySpan) bool {
			return sp.Hostname == nodeHostname(2) && sp.OperationName == "query"
		})
		var early uint64
		if err := s.conns[1].QueryRow(ctx, "SELECT countIf(toUnixTimestamp64Micro(query_start_time_microseconds) < ?) FROM system.query_log WHERE type = 'ExceptionBeforeStart' AND query_id = ?",
			int64(spans[at].StartTimeUs), spans[at].Attributes["clickhouse.query_id"]).Scan(&early); err != nil || early != 1 {
			t.Fatalf("node 2 logged %d refusals that start before their span (%v), want 1, so this case proves nothing", early, err)
		}
		s.wantAll("cluster mode", s.decide(s.cluster, userFilter, trace), len(spans))
	})

	t.Run("every server of a distributed query", func(t *testing.T) {
		s := s.in(t)
		_, dist := s.table("row_match")
		trace := s.run(fmt.Sprintf("SELECT count() FROM %s WHERE value > 1", dist))
		spans := s.spans(trace, 1, 2, 3)
		var queries []model.OpenTelemetrySpan
		for _, sp := range spans {
			if sp.Attributes["clickhouse.query_id"] != "" {
				queries = append(queries, sp)
			}
		}
		var bySpan map[model.SpanKey]model.QueryLog
		if !pollUntil(30*time.Second, func() bool {
			flushAllLogs(t, s.conns)
			bySpan, _ = processor.MatchQueryLogs(queries, rowsOf(t, queries))
			return len(bySpan) == len(queries)
		}) {
			t.Fatalf("%d of %d spans with a query ID found their query_log row:\n%s", len(bySpan), len(queries), renderSpans(queries))
		}
	})
}
