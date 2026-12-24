package processor

import (
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/model"
)

// updQueueOperation names the span ClickHouse runs a CACHE dictionary's loads
// under. It can record one query's load in another query's trace.
const updQueueOperation = "UpdQueue"

// ddlOperation is part of the name of the span a distributed DDL task runs
// under. ClickHouse logs the full function signature.
const ddlOperation = "DDLWorker::processTask"

// isConnectionOperation reports whether name is a span ClickHouse opens for a
// connection or a distributed DDL task before it starts the query span under
// it. Such a span belongs to the query it runs. A span of another kind that a
// query span runs under is inside some other query, such as one that loads a
// dictionary, and is attributed only through its own chain: it may belong to a
// query that has not finished yet.
func isConnectionOperation(name string) bool {
	return name == "TCPHandler" || name == "HTTPHandler" || strings.Contains(name, ddlOperation)
}

// spanNode is one span in a spanTree.
type spanNode struct {
	host              string
	parent            uint64
	operation         string
	kind              string
	startUs, finishUs uint64
	queryID           string
}

func (n spanNode) isQuery() bool { return n.operation == "query" }

// anchors reports whether the span is a `query` span with a query ID, the only
// kind FilteredTraces judges and so the only kind that attributes spans.
func (n spanNode) anchors() bool { return n.isQuery() && n.queryID != "" }

// isServer reports whether the span is one a server opens for a request, under
// which the request's query span runs.
func (n spanNode) isServer() bool { return n.kind == "SERVER" || isConnectionOperation(n.operation) }

// spanTree links the spans of a page's traces, from the page itself and from
// the span log, so each span can be traced to the query span it runs under.
// Span IDs are unique within a trace, so a trace's spans from every server
// share one index.
type spanTree struct {
	nodes map[model.SpanKey]spanNode
	// queries lists each trace's `query` spans, and queriesUnder those that
	// run directly under a span.
	queries      map[uuid.UUID][]model.SpanKey
	queriesUnder map[model.SpanKey][]model.SpanKey
	// anchored holds whether each span's parent chain, itself included,
	// reaches a query span that anchors.
	anchored map[model.SpanKey]bool
}

func newSpanTree(spans []model.OpenTelemetrySpan) *spanTree {
	t := &spanTree{
		nodes:        make(map[model.SpanKey]spanNode, len(spans)),
		queries:      make(map[uuid.UUID][]model.SpanKey),
		queriesUnder: make(map[model.SpanKey][]model.SpanKey),
		anchored:     make(map[model.SpanKey]bool),
	}
	for i := range spans {
		s := &spans[i]
		t.link(model.KeyOf(*s), spanNode{
			host: s.Hostname, parent: s.ParentSpanID, operation: s.OperationName, kind: s.Kind,
			startUs: s.StartTimeUs, finishUs: s.FinishTimeUs, queryID: s.Attributes["clickhouse.query_id"],
		})
	}
	return t
}

// link adds a span the tree does not hold yet.
func (t *spanTree) link(key model.SpanKey, n spanNode) {
	if _, ok := t.nodes[key]; ok {
		return
	}
	t.nodes[key] = n
	if n.isQuery() {
		t.queries[key.TraceID] = append(t.queries[key.TraceID], key)
		parent := model.SpanKey{TraceID: key.TraceID, SpanID: n.parent}
		t.queriesUnder[parent] = append(t.queriesUnder[parent], key)
	}
	clear(t.anchored)
}

func (t *spanTree) add(byTrace map[uuid.UUID][]model.TraceNode) {
	for trace, nodes := range byTrace {
		for _, n := range nodes {
			t.link(model.SpanKey{TraceID: trace, SpanID: n.SpanID}, spanNode{
				host: n.Hostname, parent: n.ParentSpanID, operation: n.OperationName, kind: n.Kind,
				startUs: n.StartTimeUs, finishUs: n.FinishTimeUs, queryID: n.QueryID,
			})
		}
	}
}

// chainAbove walks key's parent chain, itself included, up to the first span
// memo holds, whose value it returns, or to the end of what the tree holds. path
// has the spans walked, nearest first. A chain that loops is walked twice round,
// so that a caller going through path from its end sees the whole loop on every
// span of it.
func chainAbove[T any](t *spanTree, key model.SpanKey, memo map[model.SpanKey]T) (path []model.SpanKey, above T) {
	for len(path) <= 2*len(t.nodes) {
		if known, ok := memo[key]; ok {
			return path, known
		}
		n, ok := t.nodes[key]
		if !ok {
			break
		}
		path = append(path, key)
		key.SpanID = n.parent
	}
	return path, above
}

// attributed reports whether the span is the connection span a query span
// runs under, or its parent chain, itself included, reaches a query span.
func (t *spanTree) attributed(key model.SpanKey) bool {
	if isConnectionOperation(t.nodes[key].operation) {
		for _, q := range t.queriesUnder[key] {
			if t.nodes[q].anchors() {
				return true
			}
		}
	}
	path, anchored := chainAbove(t, key, t.anchored)
	for _, k := range slices.Backward(path) {
		anchored = anchored || t.nodes[k].anchors()
		t.anchored[k] = anchored
	}
	return anchored
}

// ancestorRead asks for the ancestors of the page spans the page cannot
// attribute, in traces not already dropped: every one of them started no
// later than the latest such span.
func (t *spanTree) ancestorRead(spans []model.OpenTelemetrySpan, dropped map[uuid.UUID]bool) model.AncestorRead {
	var read model.AncestorRead
	asked := make(map[uuid.UUID]bool)
	for i := range spans {
		s := &spans[i]
		if dropped[s.TraceID] || t.attributed(model.KeyOf(*s)) {
			continue
		}
		if !asked[s.TraceID] {
			asked[s.TraceID] = true
			read.Traces = append(read.Traces, s.TraceID)
		}
		read.StartedByUs = max(read.StartedByUs, s.StartTimeUs)
	}
	return read
}
