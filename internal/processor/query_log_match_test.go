package processor

import (
	"context"
	"testing"

	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/metrics"
	"github.com/coltconsulting/click-dog/internal/model"
)

func TestMatchQueryLog(t *testing.T) {
	row := func(user string, startUs uint64) model.QueryLog {
		return model.QueryLog{QueryID: "x", QueryKind: "QueryFinish", User: user, QueryStartUs: startUs, InitialQueryID: "x", InitialQueryStartUs: startUs}
	}
	under := func(r model.QueryLog, initialID string, initialStartUs uint64) model.QueryLog {
		r.InitialQueryID, r.InitialQueryStartUs = initialID, initialStartUs
		return r
	}
	failed := row("failed", 1_000_005)
	failed.QueryKind = "ExceptionWhileProcessing"
	long := row("app", 500_000)
	long.QueryDurationMs = 600
	elsewhere := row("elsewhere", 1_000_005)
	elsewhere.Hostname = "ch-2"

	// The span runs from 1 s to 2 s.
	tests := []struct {
		name      string
		operation string
		rows      []model.QueryLog
		want      string // the matched row's user; empty when none
	}{
		{"no row", "query", nil, ""},
		{"own row", "query", []model.QueryLog{row("app", 1_000_005)}, "app"},
		{"starts with the span", "query", []model.QueryLog{row("app", 1_000_000)}, "app"},
		{"later query with the ID", "query", []model.QueryLog{row("later", 2_000_001), row("app", 1_000_005)}, "app"},
		{"earlier query with the ID", "query", []model.QueryLog{row("app", 1_000_005), row("earlier", 999_999)}, "app"},
		{"only another query's row", "query", []model.QueryLog{row("later", 5_000_000)}, ""},
		{"another server's row", "query", []model.QueryLog{elsewhere}, ""},
		{"own row and another server's", "query", []model.QueryLog{elsewhere, row("app", 1_000_005)}, "app"},
		{"unknown start", "query", []model.QueryLog{row("app", 0)}, ""},
		{"overlapping queries with one ID", "query", []model.QueryLog{row("app", 1_000_005), row("other", 1_500_000)}, ""},
		{"stage of the client query's plan", "query", []model.QueryLog{under(row("stage", 1_500_000), "x", 1_000_005), row("app", 1_000_005)}, "app"},
		{"remote work under another ID", "query", []model.QueryLog{under(row("shard", 1_000_005), "client", 900_000)}, "shard"},
		{"exception row wins at one start", "query", []model.QueryLog{row("finished", 1_000_005), failed}, "failed"},
		{"span under a running query", "RemoteQueryExecutor::execute", []model.QueryLog{long}, "app"},
		{"span after the query finished", "RemoteQueryExecutor::execute", []model.QueryLog{row("app", 500_000)}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := model.OpenTelemetrySpan{OperationName: tt.operation, StartTimeUs: 1_000_000, FinishTimeUs: 2_000_000}
			got, ok := MatchQueryLog(&span, tt.rows)
			if ok != (tt.want != "") || got.User != tt.want {
				t.Errorf("matched %q (%v), want %q", got.User, ok, tt.want)
			}
		})
	}
}

// An allowed query's span must never carry the metadata of a query the filters
// reject, although a client gave both one ID.
func TestProcess_ReusedQueryIDKeepsRejectedMetadataOut(t *testing.T) {
	rejected := model.QueryLog{QueryID: "x", User: "ops", InitialUser: "ops", NormalizedQuery: "SELECT ssn FROM patients WHERE id = ?"}
	allowed := model.QueryLog{QueryID: "x", QueryKind: "QueryFinish", User: "app", InitialUser: "app", NormalizedQuery: "SELECT ?", QueryStartUs: 11_799_000_010}

	span := querySpan(traceA, 1, "x", "SELECT 1")
	span.StartTimeUs, span.FinishTimeUs = 11_799_000_000, 11_800_000_000

	tests := []struct {
		name    string
		filters config.FiltersConfig
		other   model.OpenTelemetrySpan
		startUs uint64 // the rejected query's start
		kind    string
	}{
		{"a later query in another trace", config.FiltersConfig{BlacklistQueries: []string{"patients"}},
			querySpan(traceB, 2, "x", "SELECT ssn FROM patients WHERE id = 7"), 11_802_000_000, "QueryFinish"},
		// The long query widens the enrichment read past the users' check.
		{"an earlier failed query", config.FiltersConfig{BlacklistUsers: []string{"ops"}},
			withUser(querySpan(traceB, 2, "long", "SELECT sleep"), "ops"), 2_000_000_000, "ExceptionWhileProcessing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			other := tt.other
			other.StartTimeUs, other.FinishTimeUs = 1_000_000_000, 11_800_000_000
			if tt.startUs > span.FinishTimeUs {
				other.StartTimeUs, other.FinishTimeUs = tt.startUs-5, tt.startUs+1_000_000
			}
			bad := rejected
			bad.QueryStartUs, bad.QueryKind = tt.startUs, tt.kind
			client := model.QueryOrigin{User: "app", InitialUser: "app", IsInitialQuery: true,
				InitialQueryStartUs: allowed.QueryStartUs, QueryStartUs: allowed.QueryStartUs}
			reader := &mockLiveReader{
				healthy:      true,
				spans:        []model.OpenTelemetrySpan{span, other},
				origins:      map[string][]model.QueryOrigin{"x": {client}},
				queryLogRows: map[string][]model.QueryLog{"x": {bad, allowed}},
			}
			enrich := true
			cfg := &config.Config{
				Monitor: config.MonitorConfig{Enabled: true, CheckIntervalS: 30, MaxSpansPerCycle: 100, EnrichFromQueryLog: &enrich, MaxQueryLength: 1000},
				Filters: tt.filters,
			}
			var got []model.OpenTelemetrySpan
			exporter := &mockExporter{exportSpansFunc: func(_ context.Context, spans []model.OpenTelemetrySpan) ([]model.SpanKey, error) {
				var keys []model.SpanKey
				for _, s := range spans {
					got = append(got, s)
					keys = append(keys, model.KeyOf(s))
				}
				return keys, nil
			}}
			if err := mustLivePipeline(t, reader, exporter, cfg, nil, metrics.NewMetrics()).Process(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].SpanID != span.SpanID {
				t.Fatalf("exported %d spans, want only the allowed query's", len(got))
			}
			if u, q := got[0].Attributes["query_log.user"], got[0].Attributes["query_log.normalized_query"]; u != "app" || q != "SELECT ?" {
				t.Errorf("exported metadata user=%q normalized=%q, want the span's own query's", u, q)
			}
		})
	}
}
