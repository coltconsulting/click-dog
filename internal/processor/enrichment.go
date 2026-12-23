package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/export"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/model"
)

// maxLogCommentSize caps the size of a single log_comment value processed by
// ExtractLogComment. Above this size the value is dropped (no JSON parse, no
// attribute write) to bound per-span memory in the face of a malformed or
// hostile log_comment from a misbehaving ClickHouse client. A URI longer than
// it is not scanned for a log_comment parameter either: the span read hands
// over only its start, and a comment cut there would be promoted as a broken
// value.
const maxLogCommentSize = model.MaxLogCommentLength

// ExtractLogComment finds ClickHouse log_comment values and promotes JSON
// keys to top-level span attributes prefixed with "log_comment.".
//
// Two sources are checked, in order:
//
//  1. Direct attributes whose key is "log_comment" or ends with ".log_comment"
//     (e.g. "clickhouse.setting.log_comment" on query-kind spans). The value
//     is expected to be JSON or a plain string.
//
//  2. URI attributes (http.url, http.target, then any other attribute
//     filter.IsURIAttribute recognizes) on HTTP-kind spans. The log_comment
//     query parameter is URL-decoded and then treated the same as case (1).
//     Statement attributes are never scanned: a SQL literal containing
//     "log_comment=" must not become exported metadata.
//
// Non-JSON values are set as a single "log_comment" attribute.
// A copy of the Attributes map is made to avoid mutating the original.
func ExtractLogComment(span *model.OpenTelemetrySpan) {
	var raw string

	// 1. Direct attribute check (preferred — no URL decoding needed).
	// Preferred keys are checked in explicit order to keep behavior
	// deterministic when multiple are present.
	for _, key := range []string{"log_comment", "clickhouse.setting.log_comment"} {
		if v, ok := span.Attributes[key]; ok {
			raw = v
			break
		}
	}
	// Fall back to any other *.log_comment attribute (map order is
	// non-deterministic, but this is the rare case).
	if raw == "" {
		for k, v := range span.Attributes {
			if strings.HasSuffix(k, ".log_comment") {
				raw = v
				break
			}
		}
	}

	// 2. URI-encoded fallback (for HTTP-kind spans without direct attribute)
	if raw == "" {
		for _, key := range []string{"http.url", "http.target"} {
			if v, ok := span.Attributes[key]; ok && len(v) <= maxLogCommentSize {
				if lc := extractLogCommentFromURI(v); lc != "" {
					raw = lc
					break
				}
			}
		}
	}

	// 3. Last resort: any other URI attribute containing log_comment=. Only
	// URI attributes are scanned; db.statement and clickhouse.query hold SQL,
	// and a literal there is query text, not a log_comment.
	if raw == "" {
		for k, v := range span.Attributes {
			if filter.IsURIAttribute(k) && len(v) <= maxLogCommentSize && strings.Contains(v, "log_comment=") {
				if lc := extractLogCommentFromURI(v); lc != "" {
					raw = lc
					break
				}
			}
		}
	}

	if raw == "" {
		return
	}

	// Bound per-span memory: a hostile or buggy ClickHouse client could
	// stuff arbitrarily large/deeply-nested JSON into log_comment. Skip
	// enrichment entirely above the cap rather than spending memory on
	// either Unmarshal or storing the raw string as an attribute.
	if len(raw) > maxLogCommentSize {
		return
	}

	// Copy attributes to avoid mutating shared map
	newAttrs := make(map[string]string, len(span.Attributes)+4)
	for k, v := range span.Attributes {
		newAttrs[k] = v
	}

	// Try to parse as JSON and promote keys
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &obj); err == nil {
		for k, v := range obj {
			switch val := v.(type) {
			case string:
				newAttrs["log_comment."+k] = val
			case bool, float64:
				newAttrs["log_comment."+k] = fmt.Sprintf("%v", val)
			default:
				if b, err := json.Marshal(val); err == nil {
					newAttrs["log_comment."+k] = string(b)
				}
			}
		}
	} else {
		newAttrs["log_comment"] = raw
	}

	span.Attributes = newAttrs
}

// extractLogCommentFromURI extracts and URL-decodes the log_comment parameter from a URI string.
func extractLogCommentFromURI(uri string) string {
	// Find log_comment= in the query string
	idx := strings.Index(uri, "log_comment=")
	if idx < 0 {
		return ""
	}

	// Parse just the query portion to properly URL-decode
	qMark := strings.LastIndex(uri[:idx], "?")
	queryStr := uri
	if qMark >= 0 {
		queryStr = uri[qMark+1:]
	}

	vals, err := url.ParseQuery(queryStr)
	if err != nil {
		return ""
	}
	return vals.Get("log_comment")
}

// OriginatingAddress returns the address of the client that started the
// query a query_log row belongs to. A distributed query fans out to other
// servers as secondary queries whose own `address` is the initiating server,
// not the client; `initial_address` names the client on every row of the
// query, so it is the value client-scoped decisions must use. Rows that carry
// no initial address (an unset or zero value) fall back to their own address.
func OriginatingAddress(ql model.QueryLog) string {
	return originatingAddress(ql.InitialAddress, ql.ClientAddress)
}

func originatingAddress(initial, own string) string {
	switch initial {
	case "", "::", "0.0.0.0", "::ffff:0.0.0.0":
		return own
	}
	return initial
}

// TraceDecision is FilteredTraces' verdict on a span page. The zero value
// withholds nothing.
type TraceDecision struct {
	// Dropped holds the traces none of whose spans in the page are exported.
	Dropped map[uuid.UUID]bool
	// Unjudged holds the spans of the other traces that run under a query the
	// blacklists cannot judge, such as a distributed query's work on another
	// server, each with its reason: one of metrics.KnownWithheldReasons.
	Unjudged map[model.SpanKey]string
	// Unattributed holds the remaining spans that run under no query span
	// read: their query has not finished, so it cannot be judged.
	Unattributed map[model.SpanKey]bool
}

// Withholds reports whether span is not exported.
func (d TraceDecision) Withholds(span *model.OpenTelemetrySpan) bool {
	key := model.KeyOf(*span)
	_, unjudged := d.Unjudged[key]
	return d.Dropped[span.TraceID] || unjudged || d.Unattributed[key]
}

// FilteredTraces decides the trace-scoped filters for a live span page:
// whitelist_ips, whitelist_users, blacklist_users, and blacklist_queries. Each
// needs a query's client, user, or statement, which only a trace's query
// spans carry, so a per-span check would export or drop a query's child spans
// regardless of the query.
//
// Every trace is decided from the query spans the span log records for it,
// whichever page each landed in, and from the query_log rows of each query's
// ID, read without the user whitelist splice the enrichment SQL carries. Both
// logs are read from shortly before the earliest start of the page's spans,
// which holds the query span each of those spans runs under and that query's
// query_log rows. A trace is dropped when any of its queries matches
// blacklist_queries, or when a row is from a client outside whitelist_ips or
// one that fails AllowsQueryUsers. It fails closed: a trace with no query span
// yet is dropped, and under the user and IP filters so is one with a query that
// has no query_log row of its own (remoteWork.ownRows).
//
// Under the two blacklists, a span of a trace that is kept is withheld when it
// runs under a query they cannot judge (remoteWork).
//
// A span of a trace that is kept is exported only when it is attributed: its
// parent chain reaches a `query` span read, or it is the connection span a
// query span read runs directly under. The spans of a query that has not
// finished have no query span yet, so they are withheld rather than exported
// on the verdict of the trace's other queries. ClickHouse logs the query span
// when the query finishes, which moves the trace past the live walk's
// watermark, so it is read and decided again then. An error from either read
// returns err and no decision, so the caller can withhold the page and fail the
// cycle.
func FilteredTraces(
	ctx context.Context,
	reader TraceQueryReader,
	spans []model.OpenTelemetrySpan,
	f *filter.QueryFilter,
	lookbackDays int,
) (TraceDecision, error) {
	if !f.HasTraceScopedFilter() {
		return TraceDecision{}, nil
	}
	dropped := make(map[uuid.UUID]bool)
	var order []uuid.UUID
	seen := make(map[uuid.UUID]bool)
	for i := range spans {
		id := spans[i].TraceID
		if !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
		// A blacklisted user stamped on the span or the page's own statement
		// can decide the trace early. Only the blacklist applies here: from
		// 25.8 a distributed query's work on another server stamps the
		// interserver account, and the whitelist judges the client's account,
		// which only query_log carries.
		if u := spans[i].Attributes["clickhouse.user"]; u != "" && f.IsBlacklistedUser(u) {
			dropped[id] = true
		}
		// The server that sends a distributed query's work to another one stamps
		// the SQL it sent on its own span.
		if f.IsBlacklistedQuery(spans[i].Attributes[model.StatementAttribute]) ||
			f.IsBlacklistedQuery(spans[i].Attributes[model.RemoteStatementAttribute]) {
			dropped[id] = true
		}
	}
	var traceIDs []uuid.UUID
	for _, id := range order {
		if !dropped[id] {
			traceIDs = append(traceIDs, id)
		}
	}
	if len(traceIDs) == 0 {
		return TraceDecision{Dropped: dropped}, nil
	}

	// Attribute what the page can on its own, and ask the span log for the
	// ancestors of the rest.
	tree := newSpanTree(spans)
	earliestStartUs := EarliestStartUs(spans, traceIDs)
	byTrace, err := reader.FetchTraceNodes(ctx, traceIDs, lookbackDays, earliestStartUs, tree.ancestorRead(spans, dropped))
	if err != nil {
		return TraceDecision{}, fmt.Errorf("reading the traces' queries: %w", err)
	}
	tree.add(byTrace)

	// The page's own query spans are judged too: in cluster mode the span log
	// read can land on another replica than the page did, and a query span
	// that anchors spans must never go unjudged.
	type traceQuery struct{ id, statement string }
	queriesOf := make(map[uuid.UUID][]traceQuery, len(traceIDs))
	distinct := make(map[uuid.UUID]map[traceQuery]bool, len(traceIDs))
	addQuery := func(trace uuid.UUID, q traceQuery) {
		if q.id == "" || dropped[trace] {
			return
		}
		if distinct[trace] == nil {
			distinct[trace] = make(map[traceQuery]bool)
		}
		if !distinct[trace][q] {
			distinct[trace][q] = true
			queriesOf[trace] = append(queriesOf[trace], q)
		}
	}
	for i := range spans {
		addQuery(spans[i].TraceID, traceQuery{spans[i].Attributes["clickhouse.query_id"], spans[i].Attributes["db.statement"]})
	}
	for id, nodes := range byTrace {
		for _, n := range nodes {
			addQuery(id, traceQuery{n.QueryID, n.Statement})
		}
	}

	// The user and IP filters judge each query on its rows, so one with no row
	// fails them. The query blacklist needs the rows only to tell client
	// queries from remote work; remoteWork withholds a query with none.
	needRows := f.HasIPWhitelist() || f.HasUserFilter()
	var origins map[string][]model.QueryOrigin
	if needRows || f.HasQueryBlacklist() {
		var queryIDs []string
		asked := make(map[string]bool)
		for _, queries := range queriesOf {
			for _, q := range queries {
				if !asked[q.id] {
					asked[q.id] = true
					queryIDs = append(queryIDs, q.id)
				}
			}
		}
		if len(queryIDs) > 0 {
			origins, err = reader.FetchQueryOrigins(ctx, queryIDs, lookbackDays, earliestStartUs)
			if err != nil {
				return TraceDecision{}, fmt.Errorf("reading the queries' users and clients: %w", err)
			}
		}
	}

	// rejected holds the IDs with a row that fails the user or IP filters. A
	// client can reuse an ID, and one rejected query fails every query with it.
	rejected := make(map[string]bool)
	for id, rows := range origins {
		rejected[id] = slices.ContainsFunc(rows, func(o model.QueryOrigin) bool {
			return !f.AllowsQueryUsers(o.User, o.InitialUser) || !f.AllowsClient(originatingAddress(o.InitialAddress, o.Address))
		})
	}
	remote := newRemoteWork(tree, origins, f.HasQueryBlacklist())
	for _, id := range traceIDs {
		fails := slices.ContainsFunc(queriesOf[id], func(q traceQuery) bool {
			return f.IsBlacklistedQuery(q.statement) || rejected[q.id] || (needRows && len(origins[q.id]) == 0)
		})
		noOwnRow := needRows && slices.ContainsFunc(tree.queries[id], func(q model.SpanKey) bool {
			found, _ := remote.ownRows(q)
			return tree.nodes[q].anchors() && !found
		})
		if len(queriesOf[id]) == 0 || fails || noOwnRow {
			dropped[id] = true
		}
	}
	if f.HasQueryBlacklist() || f.HasUserBlacklist() {
		remote.decide(slices.DeleteFunc(traceIDs, func(id uuid.UUID) bool { return dropped[id] }))
	}

	decision := TraceDecision{Dropped: dropped}
	for i := range spans {
		key := model.KeyOf(spans[i])
		if dropped[key.TraceID] {
			continue
		}
		if reason := remote.under(key); reason != "" {
			if decision.Unjudged == nil {
				decision.Unjudged = make(map[model.SpanKey]string)
			}
			decision.Unjudged[key] = reason
		} else if !tree.attributed(key) {
			if decision.Unattributed == nil {
				decision.Unattributed = make(map[model.SpanKey]bool)
			}
			decision.Unattributed[key] = true
		}
	}
	return decision, nil
}

// EarliestStartUs returns the earliest start_time_us among the spans of the
// given traces, or 0 when spans holds none of them.
func EarliestStartUs(spans []model.OpenTelemetrySpan, traceIDs []uuid.UUID) uint64 {
	want := make(map[uuid.UUID]bool, len(traceIDs))
	for _, id := range traceIDs {
		want[id] = true
	}
	return earliestStartWhere(spans, func(s *model.OpenTelemetrySpan) bool { return want[s.TraceID] })
}

// earliestStartWhere returns the earliest start_time_us among the spans keep
// accepts, or 0 when it accepts none.
func earliestStartWhere(spans []model.OpenTelemetrySpan, keep func(*model.OpenTelemetrySpan) bool) uint64 {
	var earliest uint64
	found := false
	for i := range spans {
		if keep(&spans[i]) && (!found || spans[i].StartTimeUs < earliest) {
			earliest, found = spans[i].StartTimeUs, true
		}
	}
	return earliest
}

// AllowedSpans returns the spans scheduled export would keep: those
// FilteredTraces does not withhold and whose operation passes
// whitelist_operations. unjudged counts the spans left out because the
// blacklists could not check the query they run under
// (TraceDecision.Unjudged).
// Readers that sample the span log outside the live walk, such as analyze,
// use it so their output describes only what the filters admit. It fails
// closed: a lookup error returns err and no spans.
func AllowedSpans(
	ctx context.Context,
	reader TraceQueryReader,
	spans []model.OpenTelemetrySpan,
	f *filter.QueryFilter,
	lookbackDays int,
) (allowed []model.OpenTelemetrySpan, unjudged int, err error) {
	decision, err := FilteredTraces(ctx, reader, spans, f, lookbackDays)
	if err != nil {
		return nil, 0, err
	}
	allowed = make([]model.OpenTelemetrySpan, 0, len(spans))
	for i := range spans {
		if _, ok := decision.Unjudged[model.KeyOf(spans[i])]; ok {
			unjudged++
		}
		if decision.Withholds(&spans[i]) || !f.AllowsOperation(spans[i].OperationName) {
			continue
		}
		allowed = append(allowed, spans[i])
	}
	return allowed, unjudged, nil
}

// UniqueQueryIDs returns the deduplicated set of ClickHouse query IDs
// from a slice of spans. Query IDs come from the clickhouse.query_id
// attribute; spans without this attribute are skipped.
func UniqueQueryIDs(spans []model.OpenTelemetrySpan) []string {
	seen := make(map[string]struct{}, len(spans))
	var ids []string
	for i := range spans {
		qid := spans[i].Attributes["clickhouse.query_id"]
		if qid == "" {
			continue
		}
		if _, ok := seen[qid]; !ok {
			seen[qid] = struct{}{}
			ids = append(ids, qid)
		}
	}
	return ids
}

// EarliestQueryStartUs returns the earliest start_time_us among the spans
// that carry a clickhouse.query_id, the spans UniqueQueryIDs reads, or 0 when
// none does. FetchQueryLogByQueryIDs reads query_log from shortly before it.
func EarliestQueryStartUs(spans []model.OpenTelemetrySpan) uint64 {
	return earliestStartWhere(spans, func(s *model.OpenTelemetrySpan) bool { return s.Attributes["clickhouse.query_id"] != "" })
}

// EnrichSpanFromQueryLog adds query_log metadata as span attributes.
// Makes a copy of the Attributes map to avoid mutating the original.
func EnrichSpanFromQueryLog(span *model.OpenTelemetrySpan, ql model.QueryLog, maxQueryLength int) {
	newAttrs := make(map[string]string, len(span.Attributes)+21)
	for k, v := range span.Attributes {
		newAttrs[k] = v
	}
	newStringSliceAttrs := copyStringSliceAttributes(span.StringSliceAttributes)

	newAttrs["query_log.query_id"] = ql.QueryID
	newAttrs["query_log.query_duration_ms"] = strconv.FormatUint(ql.QueryDurationMs, 10)
	newAttrs["query_log.read_rows"] = strconv.FormatUint(ql.ReadRows, 10)
	newAttrs["query_log.read_bytes"] = strconv.FormatUint(ql.ReadBytes, 10)
	newAttrs["query_log.written_rows"] = strconv.FormatUint(ql.WrittenRows, 10)
	newAttrs["query_log.written_bytes"] = strconv.FormatUint(ql.WrittenBytes, 10)
	newAttrs["query_log.result_rows"] = strconv.FormatUint(ql.ResultRows, 10)
	newAttrs["query_log.result_bytes"] = strconv.FormatUint(ql.ResultBytes, 10)
	newAttrs["query_log.memory_usage"] = strconv.FormatUint(ql.MemoryUsage, 10)
	if operation := normalizeQueryOperation(ql.QueryOperation); operation != "" {
		newAttrs["query_log.operation"] = operation
		newAttrs["query_log.access_type"] = classifyQueryAccess(operation)
	}

	if ql.NormalizedQueryHash != 0 {
		newAttrs["query_log.normalized_query_hash"] = strconv.FormatUint(ql.NormalizedQueryHash, 10)
	}
	if ql.NormalizedQuery != "" {
		newAttrs["query_log.normalized_query"] = truncateNormalizedQuery(ql.NormalizedQuery, maxQueryLength)
	}
	if ql.User != "" {
		newAttrs["query_log.user"] = ql.User
	}
	// On a shard's part of a distributed query, user is usually the interserver
	// account, so also name the user who started the query. Do not fall back to
	// user when this is empty: user can then be the interserver account, which
	// is not who started the query.
	if ql.InitialUser != "" {
		newAttrs["query_log.initial_user"] = ql.InitialUser
	}
	if ql.ClientName != "" {
		newAttrs["query_log.client_name"] = ql.ClientName
	}
	if ql.ClientVersion != "" {
		newAttrs["query_log.client_version"] = ql.ClientVersion
	}
	if userAgent := export.TruncateUserAgent(ql.HTTPUserAgent); userAgent != "" {
		newAttrs["query_log.http_user_agent"] = userAgent
	}
	if ql.ClientHostname != "" {
		newAttrs["query_log.client_hostname"] = ql.ClientHostname
	}
	if ql.ClientAddress != "" {
		newAttrs["query_log.client_address"] = ql.ClientAddress
	}
	if ql.ExceptionCode != 0 {
		newAttrs["query_log.exception_code"] = strconv.FormatInt(int64(ql.ExceptionCode), 10)
	}
	if len(ql.DatabasesVisited) > 0 {
		setStringSliceAttribute(&newStringSliceAttrs, "query_log.databases", ql.DatabasesVisited)
	}
	if len(ql.TablesVisited) > 0 {
		setStringSliceAttribute(&newStringSliceAttrs, "query_log.tables", ql.TablesVisited)
	}

	span.Attributes = newAttrs
	span.StringSliceAttributes = newStringSliceAttrs
}

func normalizeQueryOperation(operation string) string {
	return strings.ToLower(strings.TrimSpace(operation))
}

func classifyQueryAccess(operation string) string {
	// Current ClickHouse folds TRUNCATE/DETACH into Drop, ATTACH into Create,
	// and KILL MUTATION into KillQuery. Retain their direct spellings as
	// defensive compatibility aliases for older or vendor-modified emitters.
	switch normalizeQueryOperation(operation) {
	case "select", "show", "describe", "exists", "explain", "check":
		return "read"
	case "insert", "asyncinsertflush", "delete", "update", "optimize":
		return "write"
	case "create", "alter", "drop", "undrop", "rename", "externalddl",
		"truncate", "attach", "detach":
		return "ddl"
	case "system", "killquery", "killmutation", "grant", "revoke", "move", "set", "use",
		"backup", "restore", "begin", "commit", "rollback", "settransactionsnapshot", "snapshot":
		return "admin"
	default:
		// None/empty, ParallelWithQuery, and Copy intentionally remain other:
		// the wrapper or COPY direction does not identify one stable access type.
		return "other"
	}
}

func copyStringSliceAttributes(attrs map[string][]string) map[string][]string {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string][]string, len(attrs))
	for k, values := range attrs {
		out[k] = append([]string(nil), values...)
	}
	return out
}

func setStringSliceAttribute(attrs *map[string][]string, key string, values []string) {
	if len(values) == 0 {
		return
	}
	if *attrs == nil {
		*attrs = make(map[string][]string, 1)
	}
	(*attrs)[key] = append([]string(nil), values...)
}

func truncateNormalizedQuery(query string, maxLen int) string {
	return export.TruncateQuery(strings.TrimSpace(query), maxLen)
}
