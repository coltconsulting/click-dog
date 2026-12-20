package clickhouse

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestQueryLogReadFloor_OneMinuteBeforeInWholeSeconds(t *testing.T) {
	tests := []struct {
		name            string
		earliestStartUs uint64
		want            uint64
	}{
		{"unknown start bounds nothing", 0, 0},
		{"start inside the margin saturates", 59_999_999, 0},
		{"start at the margin saturates", 60_000_000, 0},
		{"one second past the margin", 61_000_000, 1},
		{"sub-second start truncates down", 100_999_999, 40},
		{"live page", 1_793_650_721_080_900, 1_793_650_661},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := queryLogReadFloor(tt.earliestStartUs); got != tt.want {
				t.Errorf("queryLogReadFloor(%d) = %d, want %d", tt.earliestStartUs, got, tt.want)
			}
		})
	}
}

// TestFetchQueryLogByQueryIDs_BoundsEventTime pins the enrichment read's
// granule bound: query_log is sorted by (event_date, event_time), so the read
// keeps the day-rounded event_date filter and adds an event_time floor a
// minute before the earliest span start, bound before the user whitelist.
func TestFetchQueryLogByQueryIDs_BoundsEventTime(t *testing.T) {
	conn := &captureConn{fakeConn: &fakeConn{}}
	r := &ClickHouseReader{
		conn:         conn,
		queryTimeout: time.Second,
		enrichSelect: buildQueryLogSQLWithCapabilities(queryLogEnrichSelectSQL, "system.query_log", true, true),
	}
	r.setUserFilter([]string{"app"}, nil)

	queryIDs := []string{"q-1", "q-2"}
	if _, err := r.FetchQueryLogByQueryIDs(context.Background(), queryIDs, 2, 1_793_650_721_080_900); err != nil {
		t.Fatalf("FetchQueryLogByQueryIDs: %v", err)
	}

	sql := conn.sqls[0]
	dateAt := strings.Index(sql, "AND event_date >= today() - ?")
	timeAt := strings.Index(sql, "AND event_time >= toDateTime(?)")
	userAt := strings.Index(sql, "AND if(initial_user != '', initial_user, user) IN ?")
	if dateAt < 0 || timeAt < 0 || userAt < 0 {
		t.Fatalf("enrichment SQL lacks the day floor, the event_time floor, or the user splice:\n%s", sql)
	}
	if dateAt > timeAt || timeAt > userAt {
		t.Errorf("predicates out of bind order (event_date, event_time, user):\n%s", sql)
	}
	args := conn.queries[0]
	want := []any{queryIDs, 2, uint64(1_793_650_661), []string{"app"}}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %#v, want %#v", args, want)
	}
	if got := strings.Count(sql, "?"); got != len(args) {
		t.Errorf("SQL has %d placeholders for %d args:\n%s", got, len(args), sql)
	}
}

// TestFetchQueryLogByQueryIDs_KeepsEveryRow pins that a reused ID keeps each
// query's row, with the starts that tell them apart.
func TestFetchQueryLogByQueryIDs_KeepsEveryRow(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	row := func(user string, startUs int64) []any {
		return []any{"x", "QueryFinish", now, uint64(1500), user, user, "", "", "", "", "::", "::",
			[]string{}, []string{}, int32(0), uint64(0), uint64(0), uint64(0), uint64(0), uint64(0), uint64(0), uint64(0),
			"ch-1", startUs, "x", startUs}
	}
	r := &ClickHouseReader{
		conn:         &fakeConn{rows: newFakeRows(row("ops", 5_000_000), row("app", 1_000_000))},
		queryTimeout: time.Second,
		enrichSelect: buildQueryLogSQL(queryLogEnrichSelectSQL, "system.query_log", false),
	}
	r.setUserFilter(nil, nil)
	logs, err := r.FetchQueryLogByQueryIDs(context.Background(), []string{"x"}, 1, 0)
	if err != nil {
		t.Fatalf("FetchQueryLogByQueryIDs: %v", err)
	}
	rows := logs["x"]
	if len(rows) != 2 || rows[0].User != "ops" || rows[0].Hostname != "ch-1" || rows[0].QueryStartUs != 5_000_000 ||
		rows[1].User != "app" || rows[1].QueryStartUs != 1_000_000 || rows[1].InitialQueryID != "x" || rows[1].InitialQueryStartUs != 1_000_000 {
		t.Errorf("rows = %+v, want both queries' rows with their starts", rows)
	}
}

// TestFetchQueryLogRows_ReadsTextUnfiltered pins the trace drilldown's read: it
// returns the query text and carries no filter, so the caller can judge every
// row and tell a rejected row from a missing one.
func TestFetchQueryLogRows_ReadsTextUnfiltered(t *testing.T) {
	conn := &captureConn{fakeConn: &fakeConn{}}
	r := &ClickHouseReader{
		conn:           conn,
		queryTimeout:   time.Second,
		enrichSelect:   buildQueryLogSQL(queryLogEnrichSelectSQL, "system.query_log", false),
		queryLogSelect: buildQueryLogSQL(queryLogSelectSQL, "system.query_log", false),
	}
	r.setUserFilter([]string{"app"}, []string{"ops"})
	if err := r.setRowFilters([]string{"patients"}, []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FetchQueryLogRows(context.Background(), "q-1", 2, time.UnixMicro(1_793_650_721_080_900), time.Time{}); err != nil {
		t.Fatalf("FetchQueryLogRows: %v", err)
	}
	sql := conn.sqls[0]
	if !strings.Contains(sql, "\t\t\tquery,\n") || !strings.Contains(sql, "ORDER BY event_time DESC") {
		t.Errorf("read lacks the query text or newest-first order:\n%s", sql)
	}
	if want := []any{"q-1", 2, uint64(1_793_650_661), maxNamedQueryLogRows}; !reflect.DeepEqual(conn.queries[0], want) {
		t.Errorf("args = %#v, want only the ID, the bounds, and the limit %#v", conn.queries[0], want)
	}

	if _, err := r.FetchQueryLogRows(context.Background(), "q-1", 2, time.UnixMicro(1_793_650_721_080_900), time.Unix(1_793_650_800, 0)); err != nil {
		t.Fatalf("FetchQueryLogRows: %v", err)
	}
	if want := []any{"q-1", 2, uint64(1_793_650_661), int64(1_793_650_800), maxNamedQueryLogRows}; !strings.Contains(conn.sqls[1], "event_time <= toDateTime(?)") || !reflect.DeepEqual(conn.queries[1], want) {
		t.Errorf("read until a given second has args %#v, want %#v:\n%s", conn.queries[1], want, conn.sqls[1])
	}
}

func TestFetchQueryLogByQueryIDs_UnknownStartReadsToDayFloor(t *testing.T) {
	conn := &captureConn{fakeConn: &fakeConn{}}
	r := &ClickHouseReader{
		conn:         conn,
		queryTimeout: time.Second,
		enrichSelect: buildQueryLogSQLWithCapabilities(queryLogEnrichSelectSQL, "system.query_log", false, false),
	}
	r.setUserFilter(nil, nil)

	if _, err := r.FetchQueryLogByQueryIDs(context.Background(), []string{"q-1"}, 1, 0); err != nil {
		t.Fatalf("FetchQueryLogByQueryIDs: %v", err)
	}
	if args := conn.queries[0]; len(args) != 3 || args[2] != uint64(0) {
		t.Errorf("args = %#v, want an event_time floor of 0", args)
	}
}
