//go:build integration

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	chreader "github.com/coltconsulting/click-dog/internal/clickhouse"
	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/processor"
)

// The row filters are SQL, so only a real ClickHouse proves that match(),
// isIPAddressInRange(), and the originating-address expression behave as the
// Go filters do. Each run seeds three queries of a family shape unique to the
// run, tagged <marker>-0..2, then reads them back through readers carrying
// each filter: as rows (backfill, trace-drilldown candidates) and as the
// family rollup and dimension counts analyze reports and notifies from.
func TestIntegration_RowFilters_MatchGoFilters(t *testing.T) {
	conn := waitForClickHouse(t, 1, 30*time.Second)
	defer conn.Close()

	marker := newIntegrationFixtureMarker()
	shape := normalizedShapeExpression(marker)
	windowStart := time.Now().Add(-clockSkewMargin)
	var queryIDs []string
	for i := 0; i < 3; i++ {
		queryID := integrationFixtureQueryID(marker, i)
		query := fmt.Sprintf("SELECT sleep(0.02), %s AS family_fixture, '%s-%d' AS tag SETTINGS max_execution_time=30", shape, marker, i)
		if err := conn.Exec(clickhouse.Context(context.Background(), clickhouse.WithQueryID(queryID)), query); err != nil {
			t.Fatalf("seed query %d: %v", i, err)
		}
		queryIDs = append(queryIDs, queryID)
	}
	if err := conn.Exec(context.Background(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}
	waitForRowCount(t, conn, "row-filter fixture rows", fmt.Sprintf(
		"SELECT count() FROM system.query_log WHERE query_id IN (%s) AND type = 'QueryFinish'", sqlStringList(queryIDs),
	), 3, 5*time.Second)
	windowEnd := time.Now().Add(clockSkewMargin)

	ctx := context.Background()
	// The fixture's own originating address, as the Go filter resolves it.
	reader := newCHReader(t, 1)
	logs, err := reader.FetchQueryLogByQueryIDs(ctx, queryIDs[:1], 1, 0)
	_ = reader.Close()
	if err != nil {
		t.Fatalf("FetchQueryLogByQueryIDs: %v", err)
	}
	row := onlyRow(t, logs, queryIDs[0])
	if row.NormalizedQueryHash == 0 {
		t.Fatalf("fixture query %s has no normalized hash", queryIDs[0])
	}
	origin := processor.OriginatingAddress(row)
	prefix, err := config.ClientPrefix(origin)
	if err != nil {
		t.Fatalf("fixture origin %q: %v", origin, err)
	}
	t.Logf("fixture originating address %q, prefix %s", origin, prefix)
	familyHash := row.NormalizedQueryHash

	// fixtureRows returns which fixture tags a reader's row and aggregate
	// paths admit; every path must agree.
	fixtureRows := func(t *testing.T, filters config.FiltersConfig) []string {
		t.Helper()
		reader := newFilteredCHReader(t, 1, filters)
		defer reader.Close()

		rows, err := reader.FetchSlowQueriesInRangePage(ctx, 0, 0, 0, windowStart, windowEnd, nil, 100000)
		if err != nil {
			t.Fatalf("FetchSlowQueriesInRangePage: %v", err)
		}
		var tags []string
		for _, row := range rows {
			for i, id := range queryIDs {
				if row.QueryID == id {
					tags = append(tags, fmt.Sprintf("%d", i))
				}
			}
		}
		sort.Strings(tags)

		candidates, err := reader.FetchRecentQueryCandidates(ctx, chreader.RecentQueryCandidateOptions{
			StartTime: windowStart, EndTime: windowEnd, Match: marker, Limit: 100,
		})
		if err != nil {
			t.Fatalf("FetchRecentQueryCandidates: %v", err)
		}
		var candidateCount int
		for _, c := range candidates {
			for _, id := range queryIDs {
				if c.QueryID == id {
					candidateCount++
				}
			}
		}
		if candidateCount != len(tags) {
			t.Errorf("recent candidates admitted %d fixture queries, rows admitted %v", candidateCount, tags)
		}

		// No fixture is running, but the candidate query itself is, so this
		// proves the system.processes SQL is valid with the filters attached.
		if _, err := reader.FetchCurrentQueryCandidates(ctx, chreader.CurrentQueryCandidateOptions{Limit: 10}); err != nil {
			t.Fatalf("FetchCurrentQueryCandidates: %v", err)
		}

		var executions uint64
		rollups, err := reader.FetchQueryFamilyRollups(ctx, chreader.QueryFamilyRollupOptions{
			StartTime: windowStart, EndTime: windowEnd, MinExecutionCount: 1, ExactGroupLimit: 1000,
			SimilarityThreshold: 1, MaxPreviewLength: 4000,
		})
		if err != nil {
			t.Fatalf("FetchQueryFamilyRollups: %v", err)
		}
		for _, rollup := range rollups {
			for _, member := range rollup.Members {
				if member.NormalizedQueryHash == familyHash {
					executions += member.ExecutionCount
				}
			}
		}
		if executions != uint64(len(tags)) {
			t.Errorf("family rollup counted %d fixture executions, rows admitted %v", executions, tags)
		}

		counts, err := reader.FetchQueryFamilyDimensionCounts(ctx, chreader.QueryFamilyDimensionCountOptions{
			StartTime: windowStart, EndTime: windowEnd, MinExecutionCount: 1, ExactGroupLimit: 1000,
		})
		if err != nil {
			t.Fatalf("FetchQueryFamilyDimensionCounts: %v", err)
		}
		var userCount uint64
		for _, c := range counts {
			if c.NormalizedQueryHash == familyHash && c.Dimension == chreader.QueryFamilyDimensionUser {
				userCount += c.ExecutionCount
			}
		}
		if userCount != uint64(len(tags)) {
			t.Errorf("dimension counts covered %d fixture executions, rows admitted %v", userCount, tags)
		}
		return tags
	}

	all := fixtureRows(t, config.FiltersConfig{})
	if strings.Join(all, ",") != "0,1,2" {
		t.Fatalf("unfiltered reader admitted %v, want all three fixtures", all)
	}

	tests := []struct {
		name    string
		filters config.FiltersConfig
		want    string
	}{
		{"blacklist_queries drops the matching query", config.FiltersConfig{BlacklistQueries: []string{marker + "-1"}}, "0,2"},
		{"blacklist_queries honors RE2 flags", config.FiltersConfig{BlacklistQueries: []string{"(?i)" + strings.ToUpper(marker) + "-[02]"}}, "1"},
		{"whitelist_ips admits the client as ClickHouse spells it", config.FiltersConfig{WhitelistIPs: []string{origin}}, "0,1,2"},
		{"whitelist_ips admits the client's prefix", config.FiltersConfig{WhitelistIPs: []string{prefix.String()}}, "0,1,2"},
		{"whitelist_ips excludes another network", config.FiltersConfig{WhitelistIPs: []string{"192.0.2.0/24", "2001:db8::/32"}}, ""},
		{"blacklist_queries and whitelist_ips together", config.FiltersConfig{
			BlacklistQueries: []string{marker + "-0"},
			WhitelistIPs:     []string{"192.0.2.1", prefix.String()},
		}, "1,2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(fixtureRows(t, tt.filters), ","); got != tt.want {
				t.Errorf("admitted fixtures %q, want %q", got, tt.want)
			}
		})
	}
}

// Two cases the single-shape fixture above cannot reach. ClickHouse's match()
// lets . span a line break, so the Go filter must too, or live export would
// ship a statement analyze hides. And a distributed query's remote work
// carries the shard's rewritten text, not the client's; the analyze and
// backfill reads keep client queries only, so remote work is never read and
// blacklist_queries judges the client's own text. prefer_localhost_replica = 0
// makes remote() to this node run as logged remote work.
func TestIntegration_RowFilters_BlacklistAcrossLinesAndShards(t *testing.T) {
	conn := waitForClickHouse(t, 1, 30*time.Second)
	defer conn.Close()

	marker := newIntegrationFixtureMarker()
	windowStart := time.Now().Add(-clockSkewMargin)
	multiLineID := integrationFixtureQueryID(marker, 0)
	distributedID := integrationFixtureQueryID(marker, 1)
	seeds := map[string]string{
		multiLineID:   fmt.Sprintf("SELECT 1 AS first,\n  '%s-ml' AS tag SETTINGS max_execution_time=30", marker),
		distributedID: fmt.Sprintf("SELECT '%s-rm' AS tag FROM remote('127.0.0.1', system.one) SETTINGS prefer_localhost_replica = 0, max_execution_time=30", marker),
	}
	for id, query := range seeds {
		if err := conn.Exec(clickhouse.Context(context.Background(), clickhouse.WithQueryID(id)), query); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := conn.Exec(context.Background(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}
	waitForRowCount(t, conn, "secondary query row", fmt.Sprintf(
		"SELECT count() FROM system.query_log WHERE initial_query_id = '%s' AND NOT is_initial_query AND type = 'QueryFinish'", distributedID,
	), 1, 5*time.Second)
	waitForRowCount(t, conn, "multi-line query row", fmt.Sprintf(
		"SELECT count() FROM system.query_log WHERE query_id = '%s' AND type = 'QueryFinish'", multiLineID,
	), 1, 5*time.Second)
	var secondaryID, secondaryText string
	if err := conn.QueryRow(context.Background(), fmt.Sprintf(
		"SELECT query_id, query FROM system.query_log WHERE initial_query_id = '%s' AND NOT is_initial_query AND type = 'QueryFinish' LIMIT 1", distributedID,
	)).Scan(&secondaryID, &secondaryText); err != nil {
		t.Fatalf("read secondary query: %v", err)
	}
	windowEnd := time.Now().Add(clockSkewMargin)

	ctx := context.Background()
	admitted := func(t *testing.T, filters config.FiltersConfig) map[string]bool {
		t.Helper()
		reader := newFilteredCHReader(t, 1, filters)
		defer reader.Close()
		rows, err := reader.FetchSlowQueriesInRangePage(ctx, 0, 0, 0, windowStart, windowEnd, nil, 100000)
		if err != nil {
			t.Fatalf("FetchSlowQueriesInRangePage: %v", err)
		}
		got := make(map[string]bool)
		for _, row := range rows {
			switch row.QueryID {
			case multiLineID, distributedID, secondaryID:
				got[row.QueryID] = true
			}
		}
		return got
	}

	if got := admitted(t, config.FiltersConfig{}); !got[multiLineID] || !got[distributedID] || got[secondaryID] {
		t.Fatalf("unfiltered reader admitted %v, want the multi-line and client rows and not the remote work", got)
	}

	t.Run("a pattern spanning a line break", func(t *testing.T) {
		filters := config.FiltersConfig{BlacklistQueries: []string{"AS first,.*" + marker + "-ml"}}
		f, err := filter.NewQueryFilter(filters)
		if err != nil {
			t.Fatal(err)
		}
		if !f.IsBlacklistedQuery(seeds[multiLineID]) {
			t.Error("the Go filter admits the multi-line statement")
		}
		if admitted(t, filters)[multiLineID] {
			t.Error("ClickHouse admitted the multi-line statement")
		}
	})

	t.Run("blacklist_queries judges the client query", func(t *testing.T) {
		filters := config.FiltersConfig{BlacklistQueries: []string{marker + `-rm' AS tag FROM remote\(`}}
		f, err := filter.NewQueryFilter(filters)
		if err != nil {
			t.Fatal(err)
		}
		if f.IsBlacklistedQuery(secondaryText) {
			t.Fatalf("the pattern matches the secondary's own text %q, so this case proves nothing", secondaryText)
		}
		got := admitted(t, filters)
		if got[distributedID] || got[secondaryID] {
			t.Errorf("admitted %v, want neither the client row nor its remote work", got)
		}
		if !got[multiLineID] {
			t.Error("an unrelated query was dropped")
		}
	})
}

// TestIntegration_RowFilters_SkipAsyncInsertFlushes pins that an async INSERT
// is read once: the client's INSERT row, not the flush ClickHouse logs later
// as an initial query of its own.
func TestIntegration_RowFilters_SkipAsyncInsertFlushes(t *testing.T) {
	ctx := context.Background()
	conn := waitForClickHouse(t, 1, 30*time.Second)
	t.Cleanup(func() { _ = conn.Close() })

	marker := newIntegrationFixtureMarker()
	table := "default.async_" + marker
	if err := conn.Exec(ctx, "CREATE TABLE "+table+" (value UInt64) ENGINE = MergeTree ORDER BY value"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Errorf("remove fixture table: %v", err)
		}
	})
	windowStart := time.Now().Add(-clockSkewMargin)
	insertID := integrationFixtureQueryID(marker, 0)
	insertCtx := clickhouse.Context(ctx, clickhouse.WithQueryID(insertID), clickhouse.WithSettings(clickhouse.Settings{
		"async_insert":          1,
		"wait_for_async_insert": 1,
	}))
	if err := conn.Exec(insertCtx, "INSERT INTO "+table+" VALUES (1)"); err != nil {
		t.Fatalf("async insert: %v", err)
	}
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}
	waitForRowCount(t, conn, "client INSERT row", fmt.Sprintf(
		"SELECT count() FROM system.query_log WHERE query_id = '%s' AND type = 'QueryFinish'", insertID,
	), 1, 5*time.Second)
	flushQuery := fmt.Sprintf("SELECT query_id FROM system.query_log WHERE query_kind = 'AsyncInsertFlush'"+
		" AND has(tables, '%s') AND type = 'QueryFinish' LIMIT 1", table)
	var flushID string
	deadline := time.Now().Add(10 * time.Second)
	for flushID == "" && time.Now().Before(deadline) {
		if err := conn.QueryRow(ctx, flushQuery).Scan(&flushID); err != nil {
			_ = conn.Exec(ctx, "SYSTEM FLUSH LOGS")
			time.Sleep(250 * time.Millisecond)
		}
	}
	if flushID == "" {
		// 26.8 and 26.10, the versions CI runs, log every flush; a miss there
		// means the fixture broke, not that the server cannot log one.
		var major uint32
		if err := conn.QueryRow(ctx, "SELECT toUInt32(splitByChar('.', version())[1])").Scan(&major); err == nil && major >= 26 {
			t.Fatalf("ClickHouse %d logged no async insert flush for %s", major, table)
		}
		t.Skip("this ClickHouse logs no async insert flush in query_log")
	}
	windowEnd := time.Now().Add(clockSkewMargin)

	reader := newCHReader(t, 1)
	defer func() { _ = reader.Close() }()
	if !reader.QueryLogOperationSupported() {
		// The flush was just found by its query_kind, so the column exists
		// and the probe should have passed.
		t.Fatal("the query_kind probe failed although query_log has query_kind")
	}
	rows, err := reader.FetchSlowQueriesInRangePage(ctx, 0, 0, 0, windowStart, windowEnd, nil, 100000)
	if err != nil {
		t.Fatalf("FetchSlowQueriesInRangePage: %v", err)
	}
	var sawInsert, sawFlush bool
	for _, row := range rows {
		sawInsert = sawInsert || row.QueryID == insertID
		sawFlush = sawFlush || row.QueryID == flushID
	}
	if !sawInsert || sawFlush {
		t.Errorf("read the client INSERT: %v, the flush %s: %v; want only the INSERT", sawInsert, flushID, sawFlush)
	}
}

// TestIntegration_ReaderTakesIDListsAtTheCeiling pins that a cycle at the
// max_spans_per_cycle ceiling can look up its queries: with ClickHouse's
// default 256 KiB max_query_size an IN list of about 6,500 IDs failed, so the
// reader's connection raises it.
func TestIntegration_ReaderTakesIDListsAtTheCeiling(t *testing.T) {
	ctx := context.Background()
	reader := newCHReader(t, 1)
	defer func() { _ = reader.Close() }()
	ids := make([]string, config.MaxSpansPerCycleCeiling)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	if _, err := reader.FetchQueryLogByQueryIDs(ctx, ids, 1, 0); err != nil {
		t.Fatalf("FetchQueryLogByQueryIDs with %d IDs: %v", len(ids), err)
	}
	if _, err := reader.FetchQueryOrigins(ctx, ids, 1, 0); err != nil {
		t.Fatalf("FetchQueryOrigins with %d IDs: %v", len(ids), err)
	}
}
