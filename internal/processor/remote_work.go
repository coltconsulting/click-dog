package processor

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/metrics"
	"github.com/coltconsulting/click-dog/internal/model"
)

// remoteWork finds the spans that run under a query the query and user
// blacklists cannot judge.
//
// ClickHouse logs a distributed query as several: the client query, and the
// remote work other servers run for it, whose SQL it rewrites. A pattern
// written for the client's SQL rarely matches the rewritten text, so remote work
// is withheld, whatever its client query was. Each query is judged on its own
// query_log row alone, and each span with the nearest query it runs under.
type remoteWork struct {
	// queryBlacklist is set under blacklist_queries. Otherwise only
	// blacklist_users applies, which judges remote work whose row records an
	// initial user.
	queryBlacklist bool
	tree           *spanTree
	rows           map[serverQuery]*serverRows
	// verdicts holds the reason each unjudged query span is withheld for, and
	// memo holds under's results: metrics.KnownWithheldReasons, or empty.
	verdicts map[model.SpanKey]string
	memo     map[model.SpanKey]string
}

// serverQuery names the rows one server logged for one query ID.
type serverQuery struct{ queryID, host string }

// serverRows holds the rows one server logged for one query ID, so that a query
// span finds its own in time that grows with the log rather than with the
// product of spans and rows: an application can give every query one ID.
type serverRows struct {
	// starts holds the queries' starts in order, and unjudgedBefore[i] counts
	// the rows among the first i that the blacklists cannot judge.
	starts         []uint64
	unjudgedBefore []int
	// neverBegan and neverBeganUnjudged are the earliest starts of remote work
	// that failed before it began, of any row and of one the blacklists cannot
	// judge, or math.MaxUint64 when there is none.
	neverBegan, neverBeganUnjudged uint64
}

func newRemoteWork(tree *spanTree, rows map[string][]model.QueryOrigin, queryBlacklist bool) *remoteWork {
	w := &remoteWork{
		queryBlacklist: queryBlacklist,
		tree:           tree,
		rows:           make(map[serverQuery]*serverRows),
		verdicts:       make(map[model.SpanKey]string),
		memo:           make(map[model.SpanKey]string),
	}
	byServer := make(map[serverQuery][]*model.QueryOrigin)
	for id, list := range rows {
		for i := range list {
			key := serverQuery{id, list[i].Hostname}
			byServer[key] = append(byServer[key], &list[i])
		}
	}
	for key, list := range byServer {
		slices.SortFunc(list, func(a, b *model.QueryOrigin) int { return cmp.Compare(a.QueryStartUs, b.QueryStartUs) })
		s := &serverRows{
			starts:         make([]uint64, len(list)),
			unjudgedBefore: make([]int, len(list)+1),
			neverBegan:     math.MaxUint64, neverBeganUnjudged: math.MaxUint64,
		}
		for i, o := range list {
			unjudged := w.unjudged(o)
			s.starts[i] = o.QueryStartUs
			s.unjudgedBefore[i+1] = s.unjudgedBefore[i]
			if unjudged {
				s.unjudgedBefore[i+1]++
			}
			if !o.IsInitialQuery && o.QueryStartUs == o.InitialQueryStartUs {
				s.neverBegan = min(s.neverBegan, o.QueryStartUs)
				if unjudged {
					s.neverBeganUnjudged = min(s.neverBeganUnjudged, o.QueryStartUs)
				}
			}
		}
		w.rows[key] = s
	}
	return w
}

// ownRows reports whether the query span's own query has a query_log row, and
// whether the blacklists cannot judge one of its rows. A client can reuse a
// query ID, so the ID alone can name another query. The same server logs a
// query's span and its row, and the query starts while the span is open. The
// row of remote work that failed before it began names the client query's
// start instead, which can be earlier.
func (w *remoteWork) ownRows(q model.SpanKey) (found, unjudged bool) {
	n := w.tree.nodes[q]
	s := w.rows[serverQuery{n.queryID, n.host}]
	if n.queryID == "" || s == nil {
		return false, false
	}
	from, _ := slices.BinarySearch(s.starts, n.startUs)
	to, _ := slices.BinarySearch(s.starts, n.finishUs+1)
	if n.finishUs == math.MaxUint64 {
		to = len(s.starts)
	}
	before := func(start uint64) bool { return start < n.startUs && start <= n.finishUs }
	found = to > from || before(s.neverBegan)
	unjudged = s.unjudgedBefore[to] > s.unjudgedBefore[from] || before(s.neverBeganUnjudged)
	return found, unjudged
}

// decide sets the verdict of every query span of the traces.
func (w *remoteWork) decide(traces []uuid.UUID) {
	for _, trace := range traces {
		for _, q := range w.tree.queries[trace] {
			found, unjudged := w.ownRows(q)
			switch {
			case unjudged:
				w.verdicts[q] = metrics.WithheldReasonRemoteWork
			case w.queryBlacklist && !found:
				w.verdicts[q] = metrics.WithheldReasonNoQueryRow
			}
		}
	}
}

func (w *remoteWork) unjudged(o *model.QueryOrigin) bool {
	if w.queryBlacklist {
		return !o.IsInitialQuery || o.SentByServer
	}
	return !o.IsInitialQuery && o.InitialUser == ""
}

// UnjudgedRow reports whether the blacklists cannot judge a query_log row read
// with its query text, such as one that names a query on its own.
func UnjudgedRow(ql model.QueryLog, f *filter.QueryFilter) bool {
	w := remoteWork{queryBlacklist: f.HasQueryBlacklist()}
	return (w.queryBlacklist || f.HasUserBlacklist()) && w.unjudged(&model.QueryOrigin{
		IsInitialQuery: ql.IsInitialQuery,
		InitialUser:    ql.InitialUser,
		SentByServer:   strings.HasPrefix(ql.HTTPUserAgent, model.ClickHouseAgentPrefix),
	})
}

// under returns why a span is withheld, or nothing. The nearest `query` span
// above it decides, itself included, and for a span outside any query of its
// request, such as the connection span, the queries directly under the nearest
// server span. Under blacklist_queries, the spans of a CACHE dictionary's load
// are withheld too, because the load can be another query's.
func (w *remoteWork) under(key model.SpanKey) string {
	path, reason := chainAbove(w.tree, key, w.memo)
	for _, k := range slices.Backward(path) {
		n := w.tree.nodes[k]
		switch {
		case n.isQuery():
			if verdict := w.verdicts[k]; verdict != "" || n.anchors() {
				reason = verdict
			}
		case w.queryBlacklist && n.operation == updQueueOperation:
			reason = metrics.WithheldReasonRemoteWork
		case n.isServer():
			for _, q := range w.tree.queriesUnder[k] {
				if w.tree.nodes[q].anchors() {
					if reason = w.verdicts[q]; reason != "" {
						break
					}
				}
			}
		}
		w.memo[k] = reason
	}
	return reason
}
