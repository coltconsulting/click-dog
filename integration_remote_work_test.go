//go:build integration

package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	oteltrace "go.opentelemetry.io/otel/trace"

	chreader "github.com/coltconsulting/click-dog/internal/clickhouse"
	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/metrics"
	"github.com/coltconsulting/click-dog/internal/model"
	"github.com/coltconsulting/click-dog/internal/processor"
)

// remoteWorkSuite runs traced queries on node 1 of the three-shard cluster and
// reads back what each topology would export: a sidecar on each node, and
// cluster mode.
type remoteWorkSuite struct {
	t        *testing.T
	conns    []driver.Conn
	sidecars []*chreader.ClickHouseReader // by node, from node 1
	cluster  *chreader.ClickHouseReader
	marker   string
	since    time.Time
}

func newRemoteWorkSuite(t *testing.T) *remoteWorkSuite {
	t.Helper()
	s := &remoteWorkSuite{t: t, conns: waitForAllClickHouse(t, 60*time.Second), marker: newIntegrationFixtureMarker(), since: time.Now().Add(-clockSkewMargin)}
	t.Cleanup(func() {
		for _, c := range s.conns {
			_ = c.Close()
		}
	})
	for node := 1; node <= 3; node++ {
		// The span log exists on a node once it has recorded a span.
		seedTracedQueries(t, s.conns[node-1], 1)
		s.sidecars = append(s.sidecars, newCHReader(t, node))
	}
	s.cluster = newClusterCHReader(t, 1, "test_cluster")
	t.Cleanup(func() {
		for _, r := range append(slices.Clone(s.sidecars), s.cluster) {
			_ = r.Close()
		}
	})
	return s
}

// exec runs a setup statement on node 1.
func (s *remoteWorkSuite) exec(format string, args ...any) {
	s.t.Helper()
	if err := s.conns[0].Exec(context.Background(), fmt.Sprintf(format, args...)); err != nil {
		s.t.Fatalf("%s: %v", fmt.Sprintf(format, args...), err)
	}
}

// table creates a local table on every node and a Distributed table over it on
// node 1, and fills it with rows on every shard.
func (s *remoteWorkSuite) table(name string) (local, distributed string) {
	s.t.Helper()
	local, distributed = fmt.Sprintf("default.%s_local_%s", name, s.marker), fmt.Sprintf("default.%s_dist_%s", name, s.marker)
	s.exec("CREATE TABLE %s ON CLUSTER test_cluster (value UInt64) ENGINE = MergeTree ORDER BY value", local)
	s.exec("CREATE TABLE %s AS %s ENGINE = Distributed('test_cluster', default, %s, value)", distributed, local, strings.TrimPrefix(local, "default."))
	s.t.Cleanup(func() {
		_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+distributed+" SYNC")
		_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+local+" ON CLUSTER test_cluster SYNC")
	})
	s.exec("INSERT INTO %s SELECT number FROM numbers(30) SETTINGS distributed_foreground_insert = 1", distributed)
	return local, distributed
}

// run sends a traced query to node 1 and returns its trace.
func (s *remoteWorkSuite) run(query string) uuid.UUID {
	s.t.Helper()
	trace := uuid.New()
	var spanID oteltrace.SpanID
	binary.BigEndian.PutUint64(spanID[:], newIntegrationSpanID())
	ctx := clickhouse.Context(context.Background(), clickhouse.WithSpan(oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: oteltrace.TraceID(trace), SpanID: spanID, TraceFlags: oteltrace.FlagsSampled,
	})))
	if err := s.conns[0].Exec(ctx, query); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
	return trace
}

// spans waits until each of nodes has written a `query` span of the trace, and
// returns every span of it, read in cluster mode.
func (s *remoteWorkSuite) spans(trace uuid.UUID, nodes ...int) []model.OpenTelemetrySpan {
	s.t.Helper()
	var spans []model.OpenTelemetrySpan
	missing := nodes
	if !pollUntil(60*time.Second, func() bool {
		flushAllLogs(s.t, s.conns)
		spans = s.read(s.cluster, trace)
		missing = nil
		for _, node := range nodes {
			if !slices.ContainsFunc(spans, func(sp model.OpenTelemetrySpan) bool {
				return sp.Hostname == nodeHostname(node) && sp.OperationName == "query"
			}) {
				missing = append(missing, node)
			}
		}
		return len(missing) == 0
	}) {
		s.t.Fatalf("trace %s has no query span from nodes %v:\n%s", trace, missing, renderSpans(spans))
	}
	return spans
}

// rowsRead returns how many of the trace's `query` spans on a node have their
// query_log row in a backfill page read there under filters.
func (s *remoteWorkSuite) rowsRead(node int, filters config.FiltersConfig, spans []model.OpenTelemetrySpan) int {
	s.t.Helper()
	reader := newFilteredCHReader(s.t, node, filters)
	defer func() { _ = reader.Close() }()
	page, err := reader.FetchSlowQueriesInRangePage(context.Background(), 0, 0, 0, s.since, time.Now().Add(clockSkewMargin), nil, 100_000)
	if err != nil {
		s.t.Fatalf("FetchSlowQueriesInRangePage: %v", err)
	}
	n := 0
	for _, sp := range spans {
		if sp.Hostname == nodeHostname(node) && sp.OperationName == "query" && slices.ContainsFunc(page, func(ql model.QueryLog) bool {
			return ql.QueryID == sp.Attributes["clickhouse.query_id"]
		}) {
			n++
		}
	}
	return n
}

// wantRowsLeftOut fails unless a backfill on node 2 reads the rows of the
// trace's work there without filters and leaves them out under
// blacklist_queries, which cannot see the client's SQL.
func (s *remoteWorkSuite) wantRowsLeftOut(filters config.FiltersConfig, spans []model.OpenTelemetrySpan) {
	s.t.Helper()
	if s.rowsRead(2, config.FiltersConfig{}, spans) == 0 {
		s.t.Error("a backfill on node 2 reads no row of the work there, so this case proves nothing")
	}
	if n := s.rowsRead(2, filters, spans); n != 0 {
		s.t.Errorf("a backfill on node 2 reads %d rows of the work there under blacklist_queries, want none", n)
	}
}

func (s *remoteWorkSuite) read(reader *chreader.ClickHouseReader, trace uuid.UUID) []model.OpenTelemetrySpan {
	s.t.Helper()
	spans, err := reader.FetchSpansForTraceIDs(context.Background(), []string{trace.String()}, 1, s.since, 10_000, nil)
	if err != nil {
		s.t.Fatalf("FetchSpansForTraceIDs: %v", err)
	}
	return spans
}

// decided is a trace's spans as one topology reads them, split by whether it
// exports them, with the reasons of the withheld ones.
type decided struct {
	exported, withheld []model.OpenTelemetrySpan
	reasons            map[string]int
	dropped            bool
}

func (s *remoteWorkSuite) decide(reader *chreader.ClickHouseReader, filters config.FiltersConfig, trace uuid.UUID) decided {
	s.t.Helper()
	f, err := filter.NewQueryFilter(filters)
	if err != nil {
		s.t.Fatalf("NewQueryFilter: %v", err)
	}
	spans := s.read(reader, trace)
	decision, err := processor.FilteredTraces(context.Background(), reader, spans, f, 1)
	if err != nil {
		s.t.Fatalf("FilteredTraces: %v", err)
	}
	d := decided{reasons: map[string]int{}, dropped: decision.Dropped[trace]}
	for i := range spans {
		if !decision.Withholds(&spans[i]) {
			d.exported = append(d.exported, spans[i])
			continue
		}
		d.withheld = append(d.withheld, spans[i])
		if reason, ok := decision.Unjudged[model.KeyOf(spans[i])]; ok {
			d.reasons[reason]++
		}
	}
	return d
}

// wantAll fails unless the topology exports every span it reads, want or more.
func (s *remoteWorkSuite) wantAll(who string, d decided, want int) {
	s.t.Helper()
	if len(d.withheld) > 0 || len(d.exported) < want {
		s.t.Errorf("%s exports %d spans, want all and at least %d; withheld (%v, dropped %v):\n%s",
			who, len(d.exported), want, d.reasons, d.dropped, renderSpans(d.withheld))
	}
}

// wantNone fails unless the topology reads spans of the trace and exports none.
func (s *remoteWorkSuite) wantNone(who string, d decided) {
	s.t.Helper()
	if len(d.exported) > 0 || len(d.withheld) == 0 {
		s.t.Errorf("%s withholds %d spans, want every one and at least one; exported:\n%s", who, len(d.withheld), renderSpans(d.exported))
	}
}

// wantClientQuery fails unless cluster mode and node 1's sidecar both export
// spans of the client query on node 1, withhold remote work, and export nothing
// from another server, and the sidecars on nodes export nothing.
func (s *remoteWorkSuite) wantClientQuery(filters config.FiltersConfig, trace uuid.UUID, nodes ...int) {
	s.t.Helper()
	for who, reader := range map[string]*chreader.ClickHouseReader{"cluster mode": s.cluster, "sidecar 1": s.sidecars[0]} {
		d := s.decide(reader, filters, trace)
		if !slices.ContainsFunc(d.exported, func(sp model.OpenTelemetrySpan) bool { return sp.OperationName == "query" }) {
			s.t.Errorf("%s exports no query span; withheld (%v, dropped %v):\n%s", who, d.reasons, d.dropped, renderSpans(d.withheld))
		}
		for _, sp := range d.exported {
			if sp.Hostname != nodeHostname(1) {
				s.t.Errorf("%s exports a span of %s: %s %q", who, sp.Hostname, sp.OperationName, sp.Attributes["db.statement"])
			}
		}
		if who == "cluster mode" && d.reasons[metrics.WithheldReasonRemoteWork] == 0 {
			s.t.Errorf("%s withholds no remote work: %v", who, d.reasons)
		}
	}
	for _, node := range nodes {
		s.wantNone(fmt.Sprintf("sidecar %d", node), s.decide(s.sidecars[node-1], filters, trace))
	}
}

func renderSpans(spans []model.OpenTelemetrySpan) string {
	var b strings.Builder
	for _, s := range spans {
		fmt.Fprintf(&b, "  %s %d<-%d %s %s %s %q\n", s.Hostname, s.SpanID, s.ParentSpanID, s.Kind, s.OperationName,
			s.Attributes["clickhouse.query_id"], s.Attributes["db.statement"])
	}
	return b.String()
}

// captureExporter accepts and keeps every span.
type captureExporter struct {
	model.SpanExporter
	spans []model.OpenTelemetrySpan
}

func (e *captureExporter) ExportSpans(_ context.Context, spans []model.OpenTelemetrySpan) (model.ExportResult, error) {
	keys := make([]model.SpanKey, len(spans))
	for i := range spans {
		keys[i] = model.KeyOf(spans[i])
	}
	e.spans = append(e.spans, spans...)
	return model.ExportResult{Accepted: keys, TotalSent: len(keys), TotalAccepted: len(keys)}, nil
}

// counter returns a Prometheus series' value from m's scrape.
func counter(t *testing.T, m *metrics.Metrics, series string) int {
	t.Helper()
	w := httptest.NewRecorder()
	m.Handler()(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if value, ok := strings.CutPrefix(line, series+" "); ok {
			n, err := strconv.Atoi(value)
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			return n
		}
	}
	t.Fatalf("no series %s", series)
	return 0
}

// cycle runs one scheduled export cycle and returns the exported spans of the
// traces, and the spans withheld as remote work.
func (s *remoteWorkSuite) cycle(reader *chreader.ClickHouseReader, filters config.FiltersConfig, traces ...uuid.UUID) (map[uuid.UUID][]model.OpenTelemetrySpan, int) {
	s.t.Helper()
	f, err := filter.NewQueryFilter(filters)
	if err != nil {
		s.t.Fatalf("NewQueryFilter: %v", err)
	}
	enrich := false
	exporter, m := &captureExporter{}, metrics.NewMetrics()
	pipeline, err := processor.NewPipeline(processor.Pipeline{
		Reader: reader, Exporter: exporter, Filter: f, SeenSpans: mustLRU(s.t, 100_000), Metrics: m,
		Config: &config.Config{Monitor: config.MonitorConfig{
			LookbackS: 600, MaxSpansPerCycle: 100_000, ExportTimeoutS: 30, EnrichFromQueryLog: &enrich,
		}, Filters: filters},
	})
	if err != nil {
		s.t.Fatalf("NewPipeline: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := pipeline.Process(ctx); err != nil {
		s.t.Fatalf("Process: %v", err)
	}
	out := make(map[uuid.UUID][]model.OpenTelemetrySpan)
	for _, span := range exporter.spans {
		if slices.Contains(traces, span.TraceID) {
			out[span.TraceID] = append(out[span.TraceID], span)
		}
	}
	return out, counter(s.t, m, `click_dog_remote_work_spans_withheld_total{reason="remote_work"}`)
}

// TestIntegration_RemoteWork covers the "Remote work is withheld under the
// blacklists" requirement against real distributed queries, DDL, dictionary
// loads, Buffer flushes, and url() reads. Every query is sent to node 1.
func TestIntegration_RemoteWork(t *testing.T) {
	s := newRemoteWorkSuite(t)
	local, allowed := s.table("allowed")
	_, blocked := s.table("blocked")
	// The shards run the query against the local table, so this pattern
	// matches only the client's SQL.
	byQuery := config.FiltersConfig{BlacklistQueries: []string{"blocked_dist_" + s.marker}}

	t.Run("scheduled export of distributed queries", func(t *testing.T) {
		s := s.in(t)
		good := s.run("SELECT sum(value) FROM " + allowed)
		bad := s.run("SELECT sum(value) FROM " + blocked)
		read := map[uuid.UUID][]model.OpenTelemetrySpan{good: s.spans(good, 1, 2, 3), bad: s.spans(bad, 1, 2, 3)}
		for _, span := range read[bad] {
			if span.Hostname != nodeHostname(1) && strings.Contains(span.Attributes["db.statement"], "blocked_dist_") {
				t.Fatalf("a shard's own SQL matches the blacklist, so this case proves nothing: %q", span.Attributes["db.statement"])
			}
		}
		on := func(trace uuid.UUID, node int) (n int) {
			for _, span := range read[trace] {
				if span.Hostname == nodeHostname(node) {
					n++
				}
			}
			return n
		}
		waitForLiveSettle()

		for node := 1; node <= 3; node++ {
			exported, withheld := s.cycle(s.sidecars[node-1], byQuery, good, bad)
			if len(exported[bad]) > 0 {
				t.Errorf("sidecar %d exported the blacklisted query's spans:\n%s", node, renderSpans(exported[bad]))
			}
			if node == 1 {
				if len(exported[good]) != on(good, 1) {
					t.Errorf("sidecar 1 exported %d of %d spans of the allowed query", len(exported[good]), on(good, 1))
				}
				continue
			}
			if len(exported[good]) > 0 {
				t.Errorf("sidecar %d exported remote work of the allowed query:\n%s", node, renderSpans(exported[good]))
			}
			if want := on(good, node) + on(bad, node); withheld < want {
				t.Errorf("sidecar %d counted %d spans withheld as remote work, want at least %d", node, withheld, want)
			}
		}
		exported, _ := s.cycle(s.cluster, byQuery, good, bad)
		if len(exported[bad]) > 0 {
			t.Errorf("cluster mode exported the blacklisted query's spans:\n%s", renderSpans(exported[bad]))
		}
		if len(exported[good]) != on(good, 1) || slices.ContainsFunc(exported[good], func(sp model.OpenTelemetrySpan) bool { return sp.Hostname != nodeHostname(1) }) {
			t.Errorf("cluster mode exported %d spans of the allowed query, want the %d of the server the client sent it to", len(exported[good]), on(good, 1))
		}
	})

	t.Run("the SQL sent to the shards", func(t *testing.T) {
		s := s.in(t)
		// Before 26.8, ClickHouse writes no span for a query it sends to the
		// shards in parallel, which is the default.
		trace := s.run("SELECT sum(value) FROM " + allowed + " SETTINGS async_query_sending_for_remote = 0, async_socket_for_remote = 0")
		s.spans(trace, 1, 2, 3)
		// Only the shards' own SQL names the local table. A sidecar on the
		// client query's server sees it on the spans that sent it.
		table := strings.TrimPrefix(local, "default.")
		sent := 0
		for _, span := range s.read(s.sidecars[0], trace) {
			if strings.Contains(span.Attributes["db.statement"], table) {
				t.Fatalf("a statement node 1 ran names the local table, so this case proves nothing: %q", span.Attributes["db.statement"])
			}
			if strings.Contains(span.Attributes[model.RemoteStatementAttribute], table) {
				sent++
			}
		}
		if sent == 0 {
			t.Fatal("no span of node 1 carries the SQL it sent")
		}
		if d := s.decide(s.sidecars[0], config.FiltersConfig{BlacklistQueries: []string{table}}, trace); !d.dropped {
			t.Errorf("sidecar 1 exports SQL that blacklist_queries matches:\n%s", renderSpans(d.exported))
		}
	})

	t.Run("ON CLUSTER DDL under blacklist_users", func(t *testing.T) {
		s := s.in(t)
		trace := s.run(fmt.Sprintf("ALTER TABLE %s ON CLUSTER test_cluster MODIFY COMMENT 'x'", local))
		s.spans(trace, 1, 2, 3)
		// The client ran it as default; its remote work records no user.
		byUser := config.FiltersConfig{BlacklistUsers: []string{"default"}}
		for node := 1; node <= 3; node++ {
			s.wantNone(fmt.Sprintf("sidecar %d", node), s.decide(s.sidecars[node-1], byUser, trace))
		}
		s.wantNone("cluster mode", s.decide(s.cluster, byUser, trace))
		s.wantClientQuery(config.FiltersConfig{BlacklistUsers: []string{"nobody"}}, trace, 2, 3)
	})

	t.Run("shard reads of ON CLUSTER DDL", func(t *testing.T) {
		s := s.in(t)
		copied := "default.copied_" + s.marker
		t.Cleanup(func() {
			_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+copied+" ON CLUSTER test_cluster SYNC")
		})
		// The Distributed table must be on every node that runs the DDL.
		everywhere := "default.everywhere_" + s.marker
		s.exec("CREATE TABLE %s ON CLUSTER test_cluster AS %s ENGINE = Distributed('test_cluster', default, %s)", everywhere, local, strings.TrimPrefix(local, "default."))
		t.Cleanup(func() {
			_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+everywhere+" ON CLUSTER test_cluster SYNC")
		})
		trace := s.run(fmt.Sprintf("CREATE TABLE %s ON CLUSTER test_cluster ENGINE = MergeTree ORDER BY value AS SELECT value FROM %s", copied, everywhere))
		spans := s.spans(trace, 1, 2, 3)
		reads := 0
		for _, span := range spans {
			if span.OperationName == "query" && strings.HasPrefix(span.Attributes["db.statement"], "SELECT") {
				reads++
			}
		}
		if reads == 0 {
			t.Fatalf("the DDL started no shard read:\n%s", renderSpans(spans))
		}
		s.wantClientQuery(byQuery, trace, 2, 3)
	})

	t.Run("a dictionary load from another server", func(t *testing.T) {
		s := s.in(t)
		dict := "default.dict_" + s.marker
		s.exec("CREATE DICTIONARY %s (value UInt64, twice UInt64 EXPRESSION value * 2) PRIMARY KEY value "+
			"SOURCE(CLICKHOUSE(HOST 'clickhouse2' PORT 9000 USER 'default' DB 'default' TABLE '%s')) LAYOUT(HASHED()) LIFETIME(0)",
			dict, strings.TrimPrefix(local, "default."))
		t.Cleanup(func() {
			_ = s.conns[0].Exec(context.Background(), "DROP DICTIONARY IF EXISTS "+dict)
		})
		trace := s.run(fmt.Sprintf("SELECT dictGet('%s', 'twice', toUInt64(1))", dict))
		spans := s.spans(trace, 1, 2)
		s.wantRowsLeftOut(byQuery, spans)
		s.wantClientQuery(byQuery, trace, 2)
	})

	t.Run("a Buffer flush under an allowed INSERT", func(t *testing.T) {
		s := s.in(t)
		// Every row of the Distributed table goes to node 2, and the Buffer
		// table flushes what it holds when an INSERT would pass 10 rows.
		onNode2, buffer := "default.onnode2_"+s.marker, "default.buffer_"+s.marker
		s.exec("CREATE TABLE %s AS %s ENGINE = Distributed('test_cluster', default, %s, 1)", onNode2, local, strings.TrimPrefix(local, "default."))
		s.exec("CREATE TABLE %s AS %s ENGINE = Buffer(default, %s, 1, 3600, 3600, 1000000, 10, 1000000000, 1000000000)", buffer, local, strings.TrimPrefix(onNode2, "default."))
		t.Cleanup(func() {
			_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+buffer+" SYNC")
			_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+onNode2+" SYNC")
		})
		s.exec("INSERT INTO %s SELECT number AS blocked_dist_%s FROM numbers(8)", buffer, s.marker)
		trace := s.run(fmt.Sprintf("INSERT INTO %s SELECT 100 + number FROM numbers(8)", buffer))
		flushRows := 0
		spans := s.spans(trace, 1, 2)
		s.wantRowsLeftOut(byQuery, spans)
		for _, span := range spans {
			if span.Hostname != nodeHostname(2) || span.OperationName != "query" {
				continue
			}
			// The Filtering page says which user a flush records.
			origins, err := s.cluster.FetchQueryOrigins(context.Background(), []string{span.Attributes["clickhouse.query_id"]}, 1, span.StartTimeUs)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range origins[span.Attributes["clickhouse.query_id"]] {
				flushRows++
				if o.InitialUser != "default" || o.User != "default" || o.IsInitialQuery {
					t.Errorf("flush records user %q, initial user %q, and a client query = %v; want default, default, and remote work", o.User, o.InitialUser, o.IsInitialQuery)
				}
			}
		}
		if flushRows == 0 {
			t.Error("read no query_log row of the flush")
		}
		s.wantClientQuery(byQuery, trace, 2)
	})

	t.Run("a query url() on another server sent", func(t *testing.T) {
		s := s.in(t)
		trace := s.run("SELECT * FROM url('http://clickhouse2:8123/?query=SELECT+1', 'TSV', 'x UInt8')")
		spans := s.spans(trace, 1, 2)
		s.wantRowsLeftOut(byQuery, spans)
		s.wantClientQuery(byQuery, trace, 2)
	})

	t.Run("a urlCluster() read", func(t *testing.T) {
		s := s.in(t)
		trace := s.run("SELECT count() FROM urlCluster('test_cluster', 'http://clickhouse{1,2,3}:8123/?query=SELECT+1', 'TSV', 'x UInt8')")
		s.spans(trace, 1, 2, 3)
		s.wantClientQuery(byQuery, trace, 2, 3)
	})

	t.Run("a sampled refresh of a view over shards", func(t *testing.T) {
		s := s.in(t)
		refreshed, dist := s.table("refreshed")
		view := "default.view_" + s.marker
		if err := s.conns[0].Exec(context.Background(), fmt.Sprintf("CREATE MATERIALIZED VIEW %s REFRESH EVERY 2 SECOND (total UInt64) ENGINE = MergeTree ORDER BY total "+
			"AS SELECT sum(value) AS total FROM %s SETTINGS opentelemetry_start_trace_probability = 1", view, dist)); err != nil {
			t.Skipf("this ClickHouse has no refreshable views: %v", err)
		}
		t.Cleanup(func() {
			_ = s.conns[0].Exec(context.Background(), "DROP TABLE IF EXISTS "+view+" SYNC")
		})
		// Nothing else reads the local table, so a SELECT of it is the refresh's.
		var id string
		if !pollUntil(60*time.Second, func() bool {
			flushAllLogs(t, s.conns)
			return s.conns[1].QueryRow(context.Background(), fmt.Sprintf(
				"SELECT toString(trace_id) FROM system.opentelemetry_span_log WHERE operation_name = 'query'"+
					" AND startsWith(attribute['db.statement'], 'SELECT') AND position(attribute['db.statement'], '%s') > 0 LIMIT 1",
				strings.TrimPrefix(refreshed, "default."))).Scan(&id) == nil
		}) {
			t.Skip("this ClickHouse records no span for the shard reads of a view refresh")
		}
		trace := uuid.MustParse(id)
		s.wantNone("sidecar 2", s.decide(s.sidecars[1], byQuery, trace))
		s.wantNone("cluster mode", s.decide(s.cluster, byQuery, trace))
	})

	t.Run("RemoteQueryExecutor spans keep their shard", func(t *testing.T) {
		s := s.in(t)
		var version string
		if err := s.conns[0].QueryRow(context.Background(), "SELECT version()").Scan(&version); err != nil {
			t.Fatal(err)
		}
		var major, minor int
		if _, err := fmt.Sscanf(version, "%d.%d", &major, &minor); err != nil {
			t.Fatalf("version %q: %v", version, err)
		}
		if major < 26 || (major == 26 && minor < 10) {
			t.Skipf("ClickHouse %s puts no shard number on RemoteQueryExecutor::execute", version)
		}
		trace := s.run("SELECT sum(value) FROM " + allowed)
		s.spans(trace, 1, 2, 3)
		shards := map[string]bool{}
		for _, span := range s.decide(s.sidecars[0], byQuery, trace).exported {
			if span.OperationName == "RemoteQueryExecutor::execute" {
				shards[span.Attributes["clickhouse.shard_num"]] = true
				if span.Attributes["clickhouse.target_host"] == "" {
					t.Errorf("a RemoteQueryExecutor::execute span names no target host: %v", span.Attributes)
				}
			}
		}
		if delete(shards, ""); len(shards) < 2 {
			t.Errorf("exported RemoteQueryExecutor::execute spans name shards %v, want the two other servers'", shards)
		}
	})

	t.Run("check", func(t *testing.T) {
		s := s.in(t)
		reader, err := chreader.NewClickHouseReader(config.ClickHouseConfig{
			Host: integrationCHHost(2), Port: integrationCHPort(2), Database: "default", Username: "default",
			Cluster: "test_cluster", MaxOpenConns: 2, MaxIdleConns: 1, QueryTimeoutS: 30,
		}, config.FiltersConfig{})
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		flushAllLogs(t, s.conns)
		checks := reader.RunReadinessChecks(context.Background(), chreader.ReadinessOptions{
			Lookback: time.Hour, EnrichmentNeeded: true, QueryBlacklist: true,
		})
		i := slices.IndexFunc(checks, func(c chreader.ReadinessCheck) bool { return strings.HasPrefix(c.Name, "remote work") })
		if i < 0 || checks[i].Status != chreader.ReadinessWarn {
			t.Errorf("node 2 ran remote work for node 1's queries; want a warning, got %s", formatReadinessChecks(checks))
		}
	})
}

// in returns the suite reporting to a subtest.
func (s *remoteWorkSuite) in(t *testing.T) *remoteWorkSuite {
	sub := *s
	sub.t = t
	return &sub
}
