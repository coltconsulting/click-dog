package processor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/metrics"
	"github.com/coltconsulting/click-dog/internal/model"
)

// ddlSpanName is the name 26.8 logs for the span ON CLUSTER DDL runs under.
const ddlSpanName = "void DB::DDLWorker::processTask(DDLTaskBase &, const ZooKeeperPtr &, bool)"

const sec = uint64(1_000_000)

// logRow is a query_log row with its event_time.
type logRow struct {
	model.QueryOrigin
	eventUs uint64
}

// fakeLogs answers the trace filters' reads from a span log and a query_log,
// with the bounds the SQL has.
type fakeLogs struct {
	spans []model.OpenTelemetrySpan
	rows  map[string][]logRow
	// onNodes and onOrigins, when set, run before the nth read (from 0) and
	// can fail it.
	onNodes, onOrigins func(n int) error

	nodeReads   []nodeRead
	originReads []originRead
}

type nodeRead struct {
	traces     []uuid.UUID
	earliestUs uint64
	ancestors  model.AncestorRead
}

type originRead struct {
	ids        []string
	earliestUs uint64
}

func (l *fakeLogs) FetchTraceNodes(_ context.Context, traceIDs []uuid.UUID, _ int, earliestUs uint64, ancestors model.AncestorRead) (map[uuid.UUID][]model.TraceNode, error) {
	n := len(l.nodeReads)
	l.nodeReads = append(l.nodeReads, nodeRead{traceIDs, earliestUs, ancestors})
	if l.onNodes != nil {
		if err := l.onNodes(n); err != nil {
			return nil, err
		}
	}
	floor := earliestUs - 60*sec
	parents := map[model.SpanKey]bool{}
	for _, s := range l.spans {
		if s.FinishTimeUs >= floor && slices.Contains(ancestors.Traces, s.TraceID) {
			parents[model.SpanKey{TraceID: s.TraceID, SpanID: s.ParentSpanID}] = true
		}
	}
	out := map[uuid.UUID][]model.TraceNode{}
	for _, s := range l.spans {
		qid := s.Attributes["clickhouse.query_id"]
		ancestor := parents[model.KeyOf(s)] && s.StartTimeUs <= ancestors.StartedByUs
		if s.FinishTimeUs < floor || !slices.Contains(traceIDs, s.TraceID) || (qid == "" && !ancestor) {
			continue
		}
		node := model.TraceNode{
			Hostname: s.Hostname, SpanID: s.SpanID, ParentSpanID: s.ParentSpanID, OperationName: s.OperationName, Kind: s.Kind,
			StartTimeUs: s.StartTimeUs, FinishTimeUs: s.FinishTimeUs, QueryID: qid,
		}
		if qid != "" {
			node.Statement = s.Attributes["db.statement"]
		}
		out[s.TraceID] = append(out[s.TraceID], node)
	}
	return out, nil
}

func (l *fakeLogs) FetchQueryOrigins(_ context.Context, queryIDs []string, _ int, earliestUs uint64) (map[string][]model.QueryOrigin, error) {
	n := len(l.originReads)
	l.originReads = append(l.originReads, originRead{queryIDs, earliestUs})
	if l.onOrigins != nil {
		if err := l.onOrigins(n); err != nil {
			return nil, err
		}
	}
	out := map[string][]model.QueryOrigin{}
	for _, id := range queryIDs {
		for _, r := range l.rows[id] {
			if r.eventUs >= earliestUs-61*sec {
				out[id] = append(out[id], r.QueryOrigin)
			}
		}
	}
	return out, nil
}

// span is a span of trace A that ran from start to finish, in seconds.
func span(id, parent uint64, operation string, start, finish uint64) model.OpenTelemetrySpan {
	kind := "INTERNAL"
	switch operation {
	case "TCPHandler", "HTTPHandler", "GRPCServer", "DistributedPlanTask::execute":
		kind = "SERVER"
	case ddlSpanName:
		kind = "CONSUMER"
	}
	return model.OpenTelemetrySpan{
		TraceID: traceA, SpanID: id, ParentSpanID: parent, OperationName: operation, Kind: kind,
		StartTimeUs: start * sec, FinishTimeUs: finish * sec, Attributes: map[string]string{},
	}
}

// query is a `query` span of trace A.
func query(id, parent uint64, qid, statement string, start, finish uint64) model.OpenTelemetrySpan {
	s := span(id, parent, "query", start, finish)
	if qid != "" {
		s.Attributes["clickhouse.query_id"] = qid
	}
	s.Attributes["db.statement"] = statement
	return s
}

func inTrace(trace uuid.UUID, s model.OpenTelemetrySpan) model.OpenTelemetrySpan {
	s.TraceID = trace
	return s
}

// The row constructors take the query's start in seconds. Each row is stamped
// a second later unless at moves it.

// client is a client query's row.
func client(user string, start uint64) logRow {
	return logRow{model.QueryOrigin{
		User: user, InitialUser: user, Address: "10.0.0.1", InitialAddress: "10.0.0.1", IsInitialQuery: true,
		InitialQueryStartUs: start * sec, QueryStartUs: start * sec,
	}, (start + 1) * sec}
}

// remote is the row of remote work run for user, whose client query started at
// clientStart.
func remote(user string, clientStart, start uint64) logRow {
	return logRow{model.QueryOrigin{
		User: "default", InitialUser: user, Address: "10.0.0.2", InitialAddress: "10.0.0.1",
		InitialQueryStartUs: clientStart * sec, QueryStartUs: start * sec,
	}, (start + 1) * sec}
}

// ddl is the row of ON CLUSTER DDL's remote work: no user, its own start.
func ddl(start uint64) logRow {
	r := remote("", start, start)
	r.User = ""
	return r
}

func (r logRow) on(host string) logRow { r.Hostname = host; return r }
func (r logRow) byServer() logRow      { r.SentByServer = true; return r }
func (r logRow) at(event uint64) logRow {
	r.eventUs = event * sec
	return r
}

const (
	rw = metrics.WithheldReasonRemoteWork
	nr = metrics.WithheldReasonNoQueryRow
	// un marks a span withheld because it runs under no query span read.
	un = "unattributed"
)

// verdicts renders a decision on trace A's page: "dropped", or each withheld
// span with its reason.
func verdicts(d TraceDecision, page []model.OpenTelemetrySpan) string {
	if d.Dropped[traceA] {
		return "dropped"
	}
	var out []string
	for _, s := range page {
		key := model.KeyOf(s)
		switch {
		case d.Unjudged[key] != "":
			out = append(out, fmt.Sprintf("%d:%s", s.SpanID, d.Unjudged[key]))
		case d.Unattributed[key]:
			out = append(out, fmt.Sprintf("%d:%s", s.SpanID, un))
		}
	}
	return strings.Join(out, " ")
}

func withheld(reason string, ids ...uint64) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = fmt.Sprintf("%d:%s", id, reason)
	}
	return strings.Join(out, " ")
}

var (
	byQuery = config.FiltersConfig{BlacklistQueries: []string{"billing-export"}}
	byUser  = config.FiltersConfig{BlacklistUsers: []string{"ops"}}
)

func mustFilter(t *testing.T, cfg config.FiltersConfig) *filter.QueryFilter {
	t.Helper()
	f, err := filter.NewQueryFilter(cfg)
	if err != nil {
		t.Fatalf("NewQueryFilter: %v", err)
	}
	return f
}

func decideOn(t *testing.T, logs *fakeLogs, page []model.OpenTelemetrySpan, cfg config.FiltersConfig) TraceDecision {
	t.Helper()
	d, err := FilteredTraces(context.Background(), logs, page, mustFilter(t, cfg), 1)
	if err != nil {
		t.Fatalf("FilteredTraces: %v", err)
	}
	return d
}

// TestFilteredTraces_RemoteWork covers the "Remote work is withheld under the
// blacklists" requirement. The span log holds the page and, besides it, the
// spans in log. Span IDs: 1x is the client query's server, 2x another server's
// remote work, 3x a query nested in either.
func TestFilteredTraces_RemoteWork(t *testing.T) {
	type spans = []model.OpenTelemetrySpan
	type rows = map[string][]logRow

	clientSide := spans{
		span(10, 99, "TCPHandler", 1000, 1010), query(11, 10, "c", "SELECT * FROM invoices", 1000, 1010),
		span(12, 11, "Connection::sendQuery()", 1001, 1002),
	}
	remoteSide := spans{
		span(20, 12, "TCPHandler", 1001, 1009), query(21, 20, "r", "SELECT * FROM invoices_local", 1001, 1009),
		span(22, 21, "MergeTreeSelect", 1002, 1008),
	}
	both := slices.Concat(clientSide, remoteSide)
	onCluster := spans{span(20, 0, ddlSpanName, 1001, 1009), query(21, 20, "r", "CREATE TABLE t", 1001, 1009), remoteSide[2]}
	// A query another server's query sends, under span 12.
	nested := spans{span(30, 12, "HTTPHandler", 1003, 1006), query(31, 30, "n", "SELECT 1", 1003, 1006)}
	// A CACHE dictionary's load, whose spans ClickHouse records under UpdQueue
	// in some query's trace.
	cacheLoad := spans{
		span(50, 12, "UpdQueue", 1003, 1007), span(51, 50, "RemoteQueryExecutor::execute", 1003, 1006),
		span(30, 51, "TCPHandler", 1003, 1006), query(31, 30, "d", "SELECT k, v FROM src", 1003, 1006),
	}

	tests := []struct {
		name    string
		filters config.FiltersConfig
		page    spans
		log     spans
		rows    rows
		want    string
	}{
		// Remote work under blacklist_queries.
		{
			name: "remote work is withheld beside its client query", filters: byQuery, page: both,
			rows: rows{"c": {client("app", 1000)}, "r": {remote("app", 1000, 1001)}}, want: withheld(rw, 20, 21, 22),
		},
		{
			name: "remote work is withheld without its client query", filters: byQuery, page: remoteSide,
			rows: rows{"r": {remote("app", 1000, 1001)}}, want: withheld(rw, 20, 21, 22),
		},
		{
			name: "a span whose query span only the span log holds", filters: byQuery, page: remoteSide[2:], log: remoteSide[:2],
			rows: rows{"r": {remote("app", 1000, 1001)}}, want: withheld(rw, 22),
		},
		{
			name: "a connection span whose query span only the span log holds", filters: byQuery, page: spans{remoteSide[0], span(23, 20, "TCPHandler::sendTail", 1008, 1009)},
			log: remoteSide[1:], rows: rows{"r": {remote("app", 1000, 1001)}}, want: withheld(rw, 20, 23),
		},
		{
			name: "ON CLUSTER DDL is withheld", filters: byQuery, page: slices.Concat(clientSide, onCluster),
			rows: rows{"c": {client("app", 1000)}, "r": {ddl(1002)}}, want: withheld(rw, 20, 21, 22),
		},
		{
			name: "remote work whose text matches a pattern drops the trace", filters: byQuery,
			page: slices.Concat(clientSide, spans{query(21, 99, "r", "SELECT 1 /* billing-export */", 1001, 1009)}),
			rows: rows{"c": {client("app", 1000)}, "r": {remote("app", 1000, 1001)}}, want: "dropped",
		},
		{
			name: "an ID with a client row and a remote row of its own is remote work", filters: byQuery, page: clientSide,
			rows: rows{"c": {client("app", 1000), remote("app", 900, 1000)}}, want: withheld(rw, 10, 11, 12),
		},
		{
			name: "an earlier remote query with the client query's ID", filters: byQuery, page: clientSide,
			rows: rows{"c": {client("app", 1000), remote("app", 900, 950).at(1000)}},
		},

		// Under blacklist_users alone, only remote work with no initial user.
		{
			name: "under the user blacklist alone remote work is judged on its initial user", filters: byUser, page: both,
			rows: rows{"c": {client("app", 1000)}, "r": {remote("app", 1000, 1001)}},
		},
		{
			name: "under the user blacklist alone remote work of a blacklisted user drops the trace", filters: byUser, page: remoteSide,
			rows: rows{"r": {remote("ops", 1000, 1001)}}, want: "dropped",
		},
		{
			name: "under the user blacklist alone ON CLUSTER DDL is withheld", filters: byUser, page: slices.Concat(clientSide, onCluster),
			rows: rows{"c": {client("app", 1000)}, "r": {ddl(1002)}}, want: withheld(rw, 20, 21, 22),
		},
		{
			name: "under the user blacklist alone a nested HTTP query is judged on its account", filters: byUser, page: slices.Concat(clientSide, nested),
			rows: rows{"c": {client("app", 1000)}, "n": {client("default", 1003).byServer()}},
		},
		{
			name: "under the user blacklist alone a CACHE dictionary's load is judged on its account", filters: byUser, page: slices.Concat(clientSide, cacheLoad),
			rows: rows{"c": {client("app", 1000)}, "d": {remote("default", 1003, 1003)}},
		},

		// The whitelists judge remote work on its own row.
		{
			name: "the user whitelist alone", filters: config.FiltersConfig{WhitelistUsers: []string{"app"}}, page: remoteSide,
			rows: rows{"r": {remote("app", 1000, 1001)}},
		},
		{
			name: "the user whitelist rejects ON CLUSTER DDL", filters: config.FiltersConfig{WhitelistUsers: []string{"app"}}, page: onCluster,
			rows: rows{"r": {ddl(1002)}}, want: "dropped",
		},

		// Queries nested in another query.
		{
			name: "a query another server sent over HTTP is withheld", filters: byQuery, page: slices.Concat(clientSide, nested),
			rows: rows{"c": {client("app", 1000)}, "n": {client("default", 1003).byServer()}}, want: withheld(rw, 30, 31),
		},
		{
			name: "a nested query with its own User-Agent is judged on its text", filters: byQuery, page: slices.Concat(clientSide, nested),
			rows: rows{"c": {client("app", 1000)}, "n": {client("default", 1003)}},
		},
		{
			// The verdict must not depend on whether the query above is read.
			name: "a nested client query in remote work follows its own row", filters: byQuery,
			page: slices.Concat(remoteSide, spans{span(30, 22, "HTTPHandler", 1003, 1006), nested[1]}),
			rows: rows{"r": {remote("app", 1000, 1001)}, "n": {client("app", 1003)}}, want: withheld(rw, 20, 21, 22),
		},
		{
			name: "a dictionary load is withheld", filters: byQuery,
			page: slices.Concat(clientSide, spans{span(32, 12, "ExternalLoader", 1003, 1007), span(30, 32, "TCPHandler", 1003, 1006), nested[1]}),
			rows: rows{"c": {client("app", 1000)}, "n": {remote("default", 1003, 1003)}}, want: withheld(rw, 30, 31),
		},
		{
			name: "a CACHE dictionary's load is withheld with the spans that sent it", filters: byQuery, page: slices.Concat(clientSide, cacheLoad),
			rows: rows{"c": {client("app", 1000)}, "d": {remote("default", 1003, 1003)}}, want: withheld(rw, 50, 51, 30, 31),
		},
		{
			name: "a span in an in-process task follows the query above it", filters: byQuery,
			page: slices.Concat(remoteSide, spans{span(14, 22, "DistributedPlanTask::execute", 1003, 1006), span(15, 14, "MergeTreeSelect", 1003, 1005)}),
			rows: rows{"r": {remote("app", 1000, 1001)}}, want: withheld(rw, 20, 21, 22, 14, 15),
		},
		{
			name: "a query span with no query ID follows the query above it", filters: byUser,
			page: slices.Concat(onCluster, spans{query(31, 22, "", "", 1003, 1006), span(33, 31, "MergeTreeSelect", 1004, 1005)}),
			rows: rows{"r": {ddl(1002)}}, want: withheld(rw, 20, 21, 22, 31, 33),
		},

		// Missing rows.
		{
			name: "a query with no row is withheld and the trace's other query is not", filters: byQuery, page: slices.Concat(clientSide, nested),
			rows: rows{"c": {client("app", 1000)}}, want: withheld(nr, 30, 31),
		},
		{
			name: "under the query blacklist a query span with no query ID has no row", filters: byQuery,
			page: slices.Concat(clientSide, spans{query(31, 12, "", "", 1003, 1006), span(33, 31, "MergeTreeSelect", 1004, 1005)}),
			rows: rows{"c": {client("app", 1000)}}, want: withheld(nr, 31, 33),
		},
		{
			name: "a span that is not a query span needs no row", filters: byQuery,
			page: slices.Concat(clientSide, spans{func() model.OpenTelemetrySpan {
				s := query(14, 12, "task", "", 1003, 1006)
				s.OperationName, s.Kind = "DistributedPlanTask::execute", "SERVER"
				return s
			}()}),
			rows: rows{"c": {client("app", 1000)}},
		},
		{
			name: "a span under no query read", filters: byQuery, page: slices.Concat(clientSide, spans{span(34, 77, "MergeTreeSelect", 1002, 1008)}),
			rows: rows{"c": {client("app", 1000)}}, want: withheld(un, 34),
		},

		// The SQL a server records when it sends work to another server.
		{
			name: "a blacklisted statement sent to another server drops the trace", filters: byQuery,
			page: slices.Concat(clientSide[:2], spans{sent(12, 11, "SELECT 1 /* billing-export */", 1001, 1002)}),
			rows: rows{"c": {client("app", 1000)}}, want: "dropped",
		},
		{
			name: "another statement sent to another server", filters: byQuery, page: slices.Concat(clientSide[:2], spans{sent(12, 11, "SELECT 1", 1001, 1002)}),
			rows: rows{"c": {client("app", 1000)}},
		},
		{
			name: "a statement sent, without the query blacklist", filters: byUser,
			page: slices.Concat(clientSide[:2], spans{sent(12, 11, "SELECT 1 /* billing-export */", 1001, 1002)}), rows: rows{"c": {client("app", 1000)}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &fakeLogs{spans: slices.Concat(tt.page, tt.log), rows: tt.rows}
			if v := verdicts(decideOn(t, logs, tt.page, tt.filters), tt.page); v != tt.want {
				t.Errorf("withheld %q, want %q", v, tt.want)
			}
		})
	}
}

// sent is a span of the server that sends a statement to another one.
func sent(id, parent uint64, sql string, start, finish uint64) model.OpenTelemetrySpan {
	s := span(id, parent, "Connection::sendQuery()", start, finish)
	s.Attributes[model.RemoteStatementAttribute] = sql
	return s
}

// TestFilteredTraces_QueryNeedsItsOwnRow covers a query ID that several queries
// used. The rows another query logged say nothing about this one, so without a
// row of its own a query counts as having none. Every row of the ID must still
// pass, because a query span does not say which row the filters should trust.
func TestFilteredTraces_QueryNeedsItsOwnRow(t *testing.T) {
	type rows = []logRow
	filters := map[string]config.FiltersConfig{
		"blacklist_users":   byUser,
		"whitelist_users":   {WhitelistUsers: []string{"app"}},
		"whitelist_ips":     {WhitelistIPs: []string{"10.0.0.1"}},
		"blacklist_queries": byQuery,
	}
	other := client("ops", 1100)
	other.Address, other.InitialAddress = "10.9.9.9", "10.9.9.9"
	// A shard's refused part of a query: its row has the client query's start.
	refused := remote("app", 990, 990).at(1003)
	noRow, remoteWork := withheld(nr, 10, 11), withheld(rw, 10, 11)
	for _, tt := range []struct {
		name string
		rows rows
		// want is the verdict under the user and IP filters, and byQuery the
		// one under blacklist_queries.
		want, byQuery string
	}{
		{"its own row", rows{client("app", 1000).on("ch-1")}, "", ""},
		{"no row", nil, "dropped", noRow},
		{"an earlier query's row", rows{client("app", 990).on("ch-1")}, "dropped", noRow},
		{"a later query's row", rows{client("app", 1100).on("ch-1")}, "dropped", noRow},
		{"a row another server logged at the same time", rows{client("app", 1000).on("ch-2")}, "dropped", noRow},
		{"its own row and one that passes", rows{client("app", 1000).on("ch-1"), client("app", 1100).on("ch-2")}, "", ""},
		{"its own row and one that fails", rows{client("app", 1000).on("ch-1"), other.on("ch-1")}, "dropped", ""},
		{"remote work refused before it began", rows{refused.on("ch-1")}, "", remoteWork},
		{"another server's refused remote work", rows{refused.on("ch-2")}, "dropped", noRow},
		{"later refused remote work", rows{remote("app", 1100, 1100).on("ch-1")}, "dropped", noRow},
		{"an earlier remote query's row", rows{remote("app", 980, 990).on("ch-1")}, "dropped", noRow},
	} {
		for name, cfg := range filters {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				page := []model.OpenTelemetrySpan{span(10, 0, "TCPHandler", 1000, 1010), query(11, 10, "x", "SELECT 1", 1000, 1010)}
				for i := range page {
					page[i].Hostname = "ch-1"
				}
				want := tt.want
				if name == "blacklist_queries" {
					want = tt.byQuery
				}
				logs := &fakeLogs{spans: page, rows: map[string][]logRow{"x": tt.rows}}
				if got := verdicts(decideOn(t, logs, page, cfg), page); got != want {
					t.Errorf("verdict %q, want %q", got, want)
				}
			})
		}
	}
}

// TestFilteredTraces_LoopedChain covers parent links that loop, as corrupt rows
// could: every span on the loop runs under the remote work on it, in whatever
// order the page holds them.
func TestFilteredTraces_LoopedChain(t *testing.T) {
	one, two := span(1, 2, "x", 1000, 1003), span(2, 3, "x", 1000, 1003)
	three, below := query(3, 1, "r", "SELECT", 1000, 1003), span(4, 1, "x", 1000, 1003)
	for _, cfg := range []config.FiltersConfig{byQuery, byUser} {
		for _, page := range [][]model.OpenTelemetrySpan{
			{one, two, three}, {two, one, three}, {three, one, two},
			{one, two, three, below}, {two, one, three, below}, {three, one, two, below}, {below, two, three, one},
		} {
			logs := &fakeLogs{spans: page, rows: map[string][]logRow{"r": {ddl(1000)}}}
			d := decideOn(t, logs, page, cfg)
			for i := range page {
				if reason := d.Unjudged[model.KeyOf(page[i])]; reason != rw {
					t.Errorf("page from span %d: span %d withheld as %q, want %q", page[0].SpanID, page[i].SpanID, reason, rw)
				}
			}
			logs.rows["r"] = []logRow{client("app", 1000)}
			if v := verdicts(decideOn(t, logs, page, cfg), page); v != "" {
				t.Errorf("page from span %d: withheld %q of a client query, want nothing", page[0].SpanID, v)
			}
		}
	}
}

// mapReader answers every read with the same maps.
type mapReader struct {
	TraceQueryReader
	rows map[string][]model.QueryOrigin
}

func (mapReader) FetchTraceNodes(context.Context, []uuid.UUID, int, uint64, model.AncestorRead) (map[uuid.UUID][]model.TraceNode, error) {
	return nil, nil
}

func (r mapReader) FetchQueryOrigins(context.Context, []string, int, uint64) (map[string][]model.QueryOrigin, error) {
	return r.rows, nil
}

// TestFilteredTraces_OneIDForEveryQuery holds a full page whose queries an
// application gave one ID in one trace. Deciding it must not stall the export.
func TestFilteredTraces_OneIDForEveryQuery(t *testing.T) {
	const queries = 5000
	var page []model.OpenTelemetrySpan
	rows := make(map[string][]model.QueryOrigin)
	for i := range uint64(queries) {
		start, id := 1000+i*2, i*10+1
		page = append(page, span(id, 1<<40, "TCPHandler", start, start+1), query(id+1, id, "x", fmt.Sprint("SELECT ", i), start, start+1))
		rows["x"] = append(rows["x"], client("app", start).QueryOrigin)
	}
	began := time.Now()
	d, err := FilteredTraces(context.Background(), mapReader{rows: rows}, page, mustFilter(t, config.FiltersConfig{
		BlacklistQueries: byQuery.BlacklistQueries, WhitelistUsers: []string{"app"},
	}), 1)
	if err != nil {
		t.Fatal(err)
	}
	if v := verdicts(d, page); v != "" {
		t.Errorf("withheld %.80q, want every query exported", v)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("deciding %d spans took %s", len(page), took)
	} else {
		t.Logf("deciding %d spans took %s", len(page), took)
	}
}

// TestRemoteWork_OwnRowsMatchesEachRow checks the index ownRows reads against
// the rule it stands for, row by row: a row is a query span's own when the same
// server logged it with the span's query ID and its query started while the span
// ran, or it is remote work that failed before it began and names a start no
// later than the span's finish.
func TestRemoteWork_OwnRowsMatchesEachRow(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(values ...string) string { return values[rng.IntN(len(values))] }
	at := func() uint64 { return uint64(rng.IntN(30)) }
	for round := range 200 {
		trace := uuid.New()
		var page []model.OpenTelemetrySpan
		for i := range 20 {
			start, finish := at(), at()
			switch rng.IntN(10) {
			case 0:
				finish = math.MaxUint64
			case 1, 2, 3, 4, 5, 6:
				start, finish = min(start, finish), max(start, finish)
			}
			page = append(page, model.OpenTelemetrySpan{
				TraceID: trace, SpanID: uint64(i + 1), OperationName: "query", Hostname: pick("ch-1", "ch-2"),
				StartTimeUs: start, FinishTimeUs: finish, Attributes: map[string]string{"clickhouse.query_id": pick("x", "y", "")},
			})
		}
		rows := make(map[string][]model.QueryOrigin)
		for range rng.IntN(40) {
			o := model.QueryOrigin{
				Hostname: pick("ch-1", "ch-2"), IsInitialQuery: rng.IntN(2) == 0, InitialUser: pick("", "app"),
				SentByServer: rng.IntN(5) == 0, QueryStartUs: at(), InitialQueryStartUs: at(),
			}
			if rng.IntN(3) == 0 {
				o.InitialQueryStartUs = o.QueryStartUs
			}
			id := pick("x", "y")
			rows[id] = append(rows[id], o)
		}
		for _, queryBlacklist := range []bool{true, false} {
			w := newRemoteWork(newSpanTree(page), rows, queryBlacklist)
			for i := range page {
				q := model.KeyOf(page[i])
				n := w.tree.nodes[q]
				var wantFound, wantUnjudged bool
				for _, o := range rows[n.queryID] {
					neverBegan := !o.IsInitialQuery && o.QueryStartUs == o.InitialQueryStartUs
					if n.queryID == "" || o.Hostname != n.host || o.QueryStartUs > n.finishUs || (o.QueryStartUs < n.startUs && !neverBegan) {
						continue
					}
					wantFound = true
					wantUnjudged = wantUnjudged || w.unjudged(&o)
				}
				if found, unjudged := w.ownRows(q); found != wantFound || unjudged != wantUnjudged {
					t.Fatalf("round %d, query_blacklist %v, span %+v: ownRows = (%v, %v), want (%v, %v); rows %+v",
						round, queryBlacklist, n, found, unjudged, wantFound, wantUnjudged, rows[n.queryID])
				}
			}
		}
	}
}

// TestFilteredTraces_ReadsEachLogOnce pins the cost of a decision: one read of
// each log, even when the page leaves out the queries its spans run under, and an
// error from either fails the decision.
func TestFilteredTraces_ReadsEachLogOnce(t *testing.T) {
	log := []model.OpenTelemetrySpan{
		span(10, 99, "TCPHandler", 1000, 1300), query(11, 10, "c", "SELECT 1", 1000, 1300), span(12, 11, "MergeTreeSelect", 1200, 1201),
	}
	lost := func(int) error { return errors.New("no grant") }
	for _, cfg := range []config.FiltersConfig{byQuery, byUser} {
		logs := &fakeLogs{spans: log, rows: map[string][]logRow{"c": {client("app", 1000).at(1300)}}}
		if v := verdicts(decideOn(t, logs, log[2:], cfg), log[2:]); v != "" {
			t.Errorf("withheld %q, want nothing", v)
		}
		if len(logs.nodeReads) != 1 || len(logs.originReads) != 1 {
			t.Errorf("reads = %d span log, %d query_log; want one of each", len(logs.nodeReads), len(logs.originReads))
		}
		for _, failing := range []*fakeLogs{{spans: log, onNodes: lost}, {spans: log, rows: logs.rows, onOrigins: lost}} {
			if _, err := FilteredTraces(context.Background(), failing, log[2:], mustFilter(t, cfg), 1); err == nil {
				t.Error("a failed read returned no error")
			}
			if spans, _, err := AllowedSpans(context.Background(), failing, log[2:], mustFilter(t, cfg), 1); err == nil || spans != nil {
				t.Errorf("AllowedSpans = %v, %v; want only an error", spans, err)
			}
		}
	}
}

// liveLogs drives the pipeline from fakeLogs: one page per cycle.
type liveLogs struct {
	mockLiveReader
	logs fakeLogs
}

func (l *liveLogs) FetchTraceNodes(ctx context.Context, ids []uuid.UUID, days int, earliestUs uint64, a model.AncestorRead) (map[uuid.UUID][]model.TraceNode, error) {
	return l.logs.FetchTraceNodes(ctx, ids, days, earliestUs, a)
}

func (l *liveLogs) FetchQueryOrigins(ctx context.Context, ids []string, days int, earliestUs uint64) (map[string][]model.QueryOrigin, error) {
	return l.logs.FetchQueryOrigins(ctx, ids, days, earliestUs)
}

// TestProcess_CountsWithheldRemoteWork pins the counter: each reason, a span
// withheld in two cycles counted twice, and a dropped trace counted only as
// filtered.
func TestProcess_CountsWithheldRemoteWork(t *testing.T) {
	page := []model.OpenTelemetrySpan{
		query(11, 0, "c", "SELECT FROM dist", 1000, 1010),
		span(20, 99, "TCPHandler", 1001, 1009), query(21, 20, "r", "SELECT FROM local", 1001, 1009),
		query(41, 0, "fast", "SELECT 1", 1001, 1002),
		inTrace(traceB, query(61, 0, "bad", "SELECT 1 /* billing-export */", 1001, 1002)), inTrace(traceB, query(62, 0, "r", "SELECT FROM local", 1001, 1002)),
	}
	reader := &liveLogs{mockLiveReader: mockLiveReader{healthy: true, pages: [][]model.OpenTelemetrySpan{page}}}
	reader.logs = fakeLogs{spans: page, rows: map[string][]logRow{"r": {remote("app", 1000, 1001)}, "c": {client("app", 1000)}}}
	enrich := false
	cfg := &config.Config{
		Monitor: config.MonitorConfig{Enabled: true, CheckIntervalS: 30, MaxSpansPerCycle: 100, EnrichFromQueryLog: &enrich},
		Filters: byQuery,
	}
	var exported []uint64
	exporter := &mockExporter{exportSpansFunc: func(_ context.Context, spans []model.OpenTelemetrySpan) ([]model.SpanKey, error) {
		var keys []model.SpanKey
		for _, s := range spans {
			exported = append(exported, s.SpanID)
			keys = append(keys, model.KeyOf(s))
		}
		return keys, nil
	}}
	m := metrics.NewMetrics()
	pipeline := mustLivePipeline(t, reader, exporter, cfg, nil, m)

	const name = "click_dog_remote_work_spans_withheld_total"
	for cycle, want := range [][]string{
		{name + `{reason="remote_work"} 2`, name + `{reason="no_query_row"} 1`, "click_dog_spans_filtered_total 5"},
		{name + `{reason="remote_work"} 4`, name + `{reason="no_query_row"} 2`, "click_dog_spans_filtered_total 10"},
	} {
		if err := pipeline.Process(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", cycle+1, err)
		}
		scrape := scrapeMetrics(t, m)
		for _, w := range want {
			if !strings.Contains(scrape, w+"\n") {
				t.Errorf("cycle %d: scrape lacks %q", cycle+1, w)
			}
		}
	}
	if !slices.Equal(exported, []uint64{11}) {
		t.Errorf("exported %v, want the client query once", exported)
	}
}
