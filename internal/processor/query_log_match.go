package processor

import (
	"slices"

	"github.com/coltconsulting/click-dog/internal/model"
)

// MatchQueryLog returns the query_log row of the query span belongs to. rows
// are the rows read for the span's query ID. A client can reuse an ID, so the
// ID alone can name another query, one the filters reject included. It returns
// false when no row, or more than one query, fits the span.
func MatchQueryLog(span *model.OpenTelemetrySpan, rows []model.QueryLog) (model.QueryLog, bool) {
	var fits []model.QueryLog
	for _, r := range rows {
		if ranDuring(span, r) {
			fits = append(fits, r)
		}
	}
	// A stage of a distributed query plan can log its own row under the client
	// query's ID. It names the client query's start, so it gives way to it.
	fits = slices.DeleteFunc(slices.Clone(fits), func(r model.QueryLog) bool {
		return r.InitialQueryID == r.QueryID && slices.ContainsFunc(fits, func(client model.QueryLog) bool {
			return client.QueryStartUs == r.InitialQueryStartUs && client.QueryStartUs != r.QueryStartUs
		})
	})
	if len(fits) == 0 {
		return model.QueryLog{}, false
	}
	match := fits[0]
	for _, r := range fits[1:] {
		if r.QueryStartUs != match.QueryStartUs {
			return model.QueryLog{}, false
		}
		if r.QueryKind == "ExceptionWhileProcessing" {
			match = r
		}
	}
	return match, true
}

// ranDuring reports whether the row's query can be the span's. A server logs its
// own spans and rows, so both name the same server. ClickHouse opens the `query`
// span just before it stamps the query's start and closes it when the query
// finishes, so that start falls within the span. Any other span that carries a
// query ID starts while the query runs.
func ranDuring(span *model.OpenTelemetrySpan, r model.QueryLog) bool {
	if r.QueryStartUs == 0 || r.Hostname != span.Hostname {
		return false
	}
	if span.OperationName == "query" {
		return span.StartTimeUs <= r.QueryStartUs && r.QueryStartUs <= span.FinishTimeUs
	}
	// query_duration_ms is cut to whole milliseconds.
	finishUs := r.QueryStartUs + (r.QueryDurationMs+1)*1000
	return r.QueryStartUs <= span.StartTimeUs && span.StartTimeUs <= finishUs
}

// MatchQueryLogs returns the query_log row of each span that has one
// (MatchQueryLog), and how many of the spans' query IDs matched a row.
func MatchQueryLogs(spans []model.OpenTelemetrySpan, rows map[string][]model.QueryLog) (bySpan map[model.SpanKey]model.QueryLog, matchedIDs int) {
	bySpan = make(map[model.SpanKey]model.QueryLog)
	matched := make(map[string]bool)
	for i := range spans {
		id := spans[i].Attributes["clickhouse.query_id"]
		if id == "" {
			continue
		}
		if ql, ok := MatchQueryLog(&spans[i], rows[id]); ok {
			bySpan[model.KeyOf(spans[i])] = ql
			matched[id] = true
		}
	}
	return bySpan, len(matched)
}
