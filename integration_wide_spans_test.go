//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/model"
)

// Real ClickHouse is essential here: the failure is the server's own memory
// accounting. A client chooses attributes such as the tracestate and the query
// ID, and ClickHouse logs up to about 131,000 bytes of each. 1,000 such spans in
// one block put a plain read of the traces' queries over the reader's 100 MB
// max_memory_usage. The trace filters then had nothing to decide on, so nothing
// was exported.
func TestIntegration_TraceNodesOfWideSpansAreRead(t *testing.T) {
	ctx := context.Background()
	conn := waitForClickHouse(t, 1, 30*time.Second)
	t.Cleanup(func() { _ = conn.Close() })
	// The span log must exist before rows are added to it.
	seedTracedQueries(t, conn, 1)
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}
	for _, wide := range []string{"clickhouse.tracestate", "clickhouse.query_id"} {
		t.Run(wide, func(t *testing.T) { readWideTraceNodes(t, conn, wide) })
	}
}

// readWideTraceNodes seeds a trace whose query spans each carry about 131,000
// bytes in the attribute wide, and reads the trace's queries.
func readWideTraceNodes(t *testing.T, conn clickhouse.Conn, wide string) {
	ctx := context.Background()
	const rows = 1000
	idPad, statePad := "0", "131000"
	if wide == "clickhouse.query_id" {
		idPad, statePad = statePad, idPad
	}
	marker := newIntegrationFixtureMarker()
	hostname, trace := "wide-"+marker, uuid.New()
	start := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	if err := conn.Exec(ctx, fmt.Sprintf(`INSERT INTO system.opentelemetry_span_log
		(hostname, trace_id, span_id, parent_span_id, operation_name, kind, start_time_us, finish_time_us, %s, attribute)
		SELECT '%s', if(number < %d, toUUID('%s'), generateUUIDv4(number)), number + 1, 0, 'query', 'SERVER', %d, %d, toDate(toDateTime(%d)),
			map('clickhouse.query_id', concat('%s-', toString(number), repeat('q', if(number < %d, %s, 0))), 'db.statement', 'SELECT 1',
				'clickhouse.tracestate', repeat('s', if(number < %d, %s, 0)))
		FROM numbers(10000) SETTINGS max_block_size = 1000000, min_insert_block_size_bytes = 0, max_threads = 1, max_insert_threads = 1`,
		spanLogDateColumn(t, conn), hostname, rows, trace, start.UnixMicro(), start.UnixMicro()+1, start.Unix(), marker, rows, idPad, rows, statePad)); err != nil {
		t.Fatalf("seed the span log: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Exec(ctx, "ALTER TABLE system.opentelemetry_span_log DELETE WHERE hostname = '"+hostname+"' SETTINGS mutations_sync = 2"); err != nil {
			t.Errorf("remove the rows of %s: %v", hostname, err)
		}
	})

	var refused *clickhouse.Exception
	if err := conn.Exec(ctx, "SELECT attribute['clickhouse.query_id'] FROM system.opentelemetry_span_log WHERE trace_id = '"+trace.String()+
		"' FORMAT Null SETTINGS max_memory_usage = 104857600"); !errors.As(err, &refused) || refused.Code != 241 {
		t.Fatalf("a plain read returned %v, want it refused for memory, so this case proves nothing", err)
	}

	reader := newCHReader(t, 1)
	defer func() { _ = reader.Close() }()
	for name, ancestors := range map[string]model.AncestorRead{
		"queries": {}, "queries and ancestors": {Traces: []uuid.UUID{trace}, StartedByUs: uint64(start.UnixMicro()) + 1},
	} {
		got, err := reader.FetchTraceNodes(ctx, []uuid.UUID{trace}, 1, uint64(start.UnixMicro()), ancestors)
		if err != nil || len(got[trace]) != rows {
			t.Errorf("%s: read %d spans, want %d: %v", name, len(got[trace]), rows, err)
		}
	}
}
