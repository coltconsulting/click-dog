package processor

import (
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
	rows           map[string][]model.QueryOrigin
	// verdicts holds the reason each unjudged query span is withheld for, and
	// memo holds under's results: metrics.KnownWithheldReasons, or empty.
	verdicts map[model.SpanKey]string
	memo     map[model.SpanKey]string
}

func newRemoteWork(tree *spanTree, rows map[string][]model.QueryOrigin, queryBlacklist bool) *remoteWork {
	return &remoteWork{
		queryBlacklist: queryBlacklist,
		tree:           tree,
		rows:           rows,
		verdicts:       make(map[model.SpanKey]string),
		memo:           make(map[model.SpanKey]string),
	}
}

// ownRows returns the query_log rows of the query span's own query. A client
// can reuse a query ID, so the ID alone can name another query. The same server
// logs a query's span and its row, and the query starts while the span is open.
// The row of remote work that failed before it began names the client query's
// start instead.
func (w *remoteWork) ownRows(q model.SpanKey) []*model.QueryOrigin {
	n := w.tree.nodes[q]
	if n.queryID == "" {
		return nil
	}
	var own []*model.QueryOrigin
	rows := w.rows[n.queryID]
	for i := range rows {
		o := &rows[i]
		if o.Hostname != n.host || o.QueryStartUs > n.finishUs {
			continue
		}
		neverBegan := !o.IsInitialQuery && o.QueryStartUs == o.InitialQueryStartUs
		if n.startUs <= o.QueryStartUs || neverBegan {
			own = append(own, o)
		}
	}
	return own
}

// decide sets the verdict of every query span of the traces.
func (w *remoteWork) decide(traces []uuid.UUID) {
	for _, trace := range traces {
		for _, q := range w.tree.queries[trace] {
			rows := w.ownRows(q)
			switch {
			case slices.ContainsFunc(rows, w.unjudged):
				w.verdicts[q] = metrics.WithheldReasonRemoteWork
			case w.queryBlacklist && len(rows) == 0:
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
