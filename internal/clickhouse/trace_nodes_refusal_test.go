package clickhouse

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/model"
)

// readNodes reads one trace's nodes, with and without ancestors, from a server
// that fails the reads refuse returns an error for.
func readNodes(t *testing.T, refuse func(sql string) error, check func(r *ClickHouseReader, conn *captureConn, err error)) {
	t.Helper()
	id := uuid.New()
	for name, ancestors := range map[string]model.AncestorRead{
		"queries": {}, "queries and ancestors": {Traces: []uuid.UUID{id}, StartedByUs: 1_793_642_800_000_000},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &captureConn{fakeConn: &fakeConn{}, rowsFn: func(sql string) (driver.Rows, error) {
				if err := refuse(sql); err != nil {
					return nil, err
				}
				return newFakeRows(), nil
			}}
			r := newTraceNodesReader(conn)
			r.traceNodeKeys = strings.ReplaceAll(traceNodeKeysSQL, tblSpanLog, "system.opentelemetry_span_log")
			_, err := r.FetchTraceNodes(context.Background(), []uuid.UUID{id}, 1, 1_793_642_769_881_118, ancestors)
			check(r, conn, err)
		})
	}
}

// TestFetchTraceNodes_RefusedReadsUseSmallerBlocks pins that a read ClickHouse
// refuses for memory is read again in smaller blocks, down to one row. Without
// it one client's wide span attributes stop the trace filters, and so all export.
// The narrow reads name their keys in a subquery, because without a PREWHERE
// they would load every wide attribute of the window, and the subquery keeps the
// default block size, which the statement's setting would otherwise replace.
func TestFetchTraceNodes_RefusedReadsUseSmallerBlocks(t *testing.T) {
	refused := &clickhouse.Exception{Code: clickhouseMemoryLimitExceeded, Message: "Query memory limit exceeded"}
	readNodes(t, func(sql string) error {
		if strings.Contains(sql, "max_block_size = 1,") {
			return nil
		}
		return refused
	}, func(_ *ClickHouseReader, conn *captureConn, err error) {
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		want := []string{"", "max_block_size = 64,", "max_block_size = 8,", "max_block_size = 1,"}
		if len(conn.sqls) != len(want) {
			t.Fatalf("ran %d reads, want %d", len(conn.sqls), len(want))
		}
		for i, sql := range conn.sqls {
			if strings.Contains(sql, "SETTINGS") != (i > 0) || !strings.Contains(sql, want[i]) {
				t.Errorf("read %d lacks %q, or has settings before a refusal:\n%s", i, want[i], sql)
			}
			if got := strings.Count(sql, "?"); got != len(conn.queries[i]) {
				t.Errorf("read %d has %d placeholders for %d args:\n%s", i, got, len(conn.queries[i]), sql)
			}
			if strings.Count(sql, "(") != strings.Count(sql, ")") {
				t.Errorf("read %d has unbalanced parentheses:\n%s", i, sql)
			}
			keyed := strings.Contains(sql, "(finish_time_us, trace_id, span_id) GLOBAL IN (")
			if keyed != (i > 0) || (i > 0 && strings.Count(sql, spanKeyBlockSettingsSQL) != strings.Count(sql, "GLOBAL IN (")) {
				t.Errorf("read %d: keys = %v, or a subquery lacks its block size:\n%s", i, keyed, sql)
			}
		}
	})
	readNodes(t, func(string) error { return refused }, func(_ *ClickHouseReader, _ *captureConn, err error) {
		if !isMemoryLimitExceeded(err) {
			t.Errorf("err = %v when one row is too large, want the memory refusal", err)
		}
	})
}

// TestFetchTraceNodes_WithoutTheConditionCacheSetting covers a server from before
// 25.8, which refuses a read that names the setting.
func TestFetchTraceNodes_WithoutTheConditionCacheSetting(t *testing.T) {
	readNodes(t, func(sql string) error {
		switch {
		case !strings.Contains(sql, "max_block_size = "):
			return &clickhouse.Exception{Code: clickhouseMemoryLimitExceeded}
		case strings.Contains(sql, "use_query_condition_cache"):
			return &clickhouse.Exception{Code: clickhouseUnknownSetting}
		}
		return nil
	}, func(r *ClickHouseReader, conn *captureConn, err error) {
		if err != nil || len(conn.sqls) != 3 || !strings.Contains(conn.sqls[2], "max_block_size = 64,") || !r.noConditionCacheSetting.Load() {
			t.Errorf("err = %v after %d reads, remembered the missing setting = %v", err, len(conn.sqls), r.noConditionCacheSetting.Load())
		}
	})
}

// TestFetchTraceNodes_OtherErrorsAreNotRetried pins that only a memory refusal is
// read again.
func TestFetchTraceNodes_OtherErrorsAreNotRetried(t *testing.T) {
	lost := errors.New("connection reset")
	readNodes(t, func(string) error { return lost }, func(_ *ClickHouseReader, conn *captureConn, err error) {
		if !errors.Is(err, lost) || len(conn.sqls) != 1 {
			t.Errorf("err = %v after %d reads, want the first read's error", err, len(conn.sqls))
		}
	})
}
