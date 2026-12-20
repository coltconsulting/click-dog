//go:build integration

package clickhouse

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
)

// TestIntegration_RemoteWorkProbe runs the remote work probe over a table of
// made-up query_log rows. A shared server's own query_log holds other tests'
// remote work, so it cannot show that the probe counts none.
func TestIntegration_RemoteWorkProbe(t *testing.T) {
	addr := os.Getenv("CLICKHOUSE1_ADDR")
	if addr == "" {
		addr = "localhost:19000"
	}
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: "default", Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx := context.Background()
	table := "default.query_log_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	exec := func(query string) {
		t.Helper()
		if err := conn.Exec(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec("SYSTEM FLUSH LOGS")
	exec("CREATE TABLE " + table + " AS system.query_log ENGINE = MergeTree ORDER BY event_time")
	t.Cleanup(func() { _ = conn.Exec(ctx, "DROP TABLE IF EXISTS "+table+" SYNC") })
	reader := &ClickHouseReader{conn: conn, queryTimeout: 30 * time.Second, queryLogRef: table, spanLogRef: "system.opentelemetry_span_log"}

	// Each row: type, seconds since it was stamped, is_initial_query, query ID,
	// initial query ID, seconds since the initial start (-1 for none), initial
	// user.
	type row struct {
		kind       string
		age        int
		initial    uint8
		id, client string
		start      int
		user       string
	}
	for _, tt := range []struct {
		name        string
		rows        []row
		all, noUser uint64
	}{
		{"none", nil, 0, 0},
		{"two legs of one query and DDL", []row{
			{"QueryFinish", 60, 0, "r1", "c", 61, "app"}, {"QueryFinish", 59, 0, "r2", "c", 61, "app"}, {"QueryFinish", 59, 0, "r3", "d", 61, ""},
		}, 2, 1},
		{"a client query of this server's", []row{{"QueryFinish", 60, 0, "r", "c", 61, "app"}, {"QueryFinish", 60, 1, "c", "c", 61, "app"}}, 1, 0},
		{"only client queries", []row{{"QueryFinish", 60, 1, "c", "c", 61, "app"}}, 0, 0},
		{"a dictionary load, which names no client query", []row{{"QueryFinish", 60, 0, "r", "", 61, "default"}}, 1, 0},
		{"a distributed plan's task", []row{{"QueryFinish", 60, 0, "r", "c", -1, ""}}, 0, 0},
		{"finished over an hour ago", []row{{"QueryFinish", 4000, 0, "r", "c", 4001, ""}}, 0, 0},
		{"still running", []row{{"QueryStart", 60, 0, "r", "c", 61, ""}}, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exec("TRUNCATE TABLE " + table)
			for _, r := range tt.rows {
				start := "toDateTime(0)"
				if r.start >= 0 {
					start = fmt.Sprintf("now() - %d", r.start)
				}
				exec(fmt.Sprintf("INSERT INTO %s (event_date, event_time, type, is_initial_query, query_id, initial_query_id, initial_query_start_time, initial_user)"+
					" SELECT toDate(now() - %d), now() - %d, '%s', %d, '%s', '%s', %s, '%s'",
					table, r.age, r.age, r.kind, r.initial, r.id, r.client, start, r.user))
			}
			for _, opts := range []struct {
				ReadinessOptions
				want uint64
			}{{ReadinessOptions{QueryBlacklist: true, UserBlacklist: true}, tt.all}, {ReadinessOptions{UserBlacklist: true}, tt.noUser}} {
				obs := reader.gatherReadiness(ctx, opts.ReadinessOptions)
				if obs.remoteWorkErr != nil || obs.remoteWorkQueries != opts.want {
					t.Errorf("query blacklist %v: counted %d, %v; want %d", opts.QueryBlacklist, obs.remoteWorkQueries, obs.remoteWorkErr, opts.want)
				}
			}
		})
	}
}
