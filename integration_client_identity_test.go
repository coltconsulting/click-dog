//go:build integration

package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/export"
	"github.com/coltconsulting/click-dog/internal/model"
	"github.com/coltconsulting/click-dog/internal/processor"
)

func integrationCHHTTPURL(node int) string {
	if addr := os.Getenv(fmt.Sprintf("CLICKHOUSE%d_HTTP_ADDR", node)); addr != "" {
		return "http://" + addr
	}
	// Ports 18123, 18124, 18125 for nodes 1, 2, 3
	return fmt.Sprintf("http://%s:%d", integrationCHHost(node), 18122+node)
}

// runHTTPQuery sends one query over HTTP. A trace ID other than uuid.Nil is
// sent as a sampled traceparent, which makes ClickHouse write the request's
// HTTPHandler span.
func runHTTPQuery(t *testing.T, node int, queryID, userAgent string, traceID uuid.UUID, sql string, settings url.Values) {
	t.Helper()
	params := url.Values{"query_id": {queryID}}
	for key, values := range settings {
		params[key] = values
	}
	req, err := http.NewRequest(http.MethodPost, integrationCHHTTPURL(node)+"/?"+params.Encode(), strings.NewReader(sql))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", userAgent)
	if traceID != uuid.Nil {
		req.Header.Set("traceparent", fmt.Sprintf("00-%s-%016x-01", hex.EncodeToString(traceID[:]), newIntegrationSpanID()))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP query %s: %v", queryID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP query %s: status %d: %s", queryID, resp.StatusCode, body)
	}
}

// Real ClickHouse is essential here. The server writes its own version into
// client_version_* for HTTP queries and for work it starts itself, left() cuts
// the user agent by bytes, and the server records the whole User-Agent on the
// HTTPHandler span; no mocked scan row shows any of these.
func TestIntegration_ClientVersionAndUserAgentFromBothReaders(t *testing.T) {
	ctx := context.Background()
	conn := waitForClickHouse(t, 1, 30*time.Second)
	t.Cleanup(func() { _ = conn.Close() })
	reader := newCHReader(t, 1)
	defer func() { _ = reader.Close() }()

	const (
		limit       = model.MaxHTTPUserAgentLength
		driverAgent = "probe-driver/1.2.3 (lv:test; os:linux)"
	)
	x := func(n int) string { return strings.Repeat("x", n) }
	marker := newIntegrationFixtureMarker()
	table := "default.client_identity_" + marker
	if err := conn.Exec(ctx, "CREATE TABLE "+table+" (value UInt64) ENGINE=MergeTree ORDER BY value"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Errorf("remove fixture table: %v", err)
		}
	})

	nativeID := "client-identity-native-" + marker
	cases := []struct {
		id        string
		sent      string // User-Agent sent over HTTP
		wantAgent string // exported user agent
		trace     uuid.UUID
	}{
		{"client-identity-http-" + marker, driverAgent, driverAgent, uuid.New()},
		{"client-identity-long-" + marker, x(limit + 44), x(limit) + "...", uuid.New()},
		// A three-byte character that starts one byte before the limit.
		{"client-identity-euro-" + marker, x(limit-1) + "€tail", x(limit-1) + "...", uuid.New()},
		// Whitespace exactly at the cut must not hide that the value was cut.
		{"client-identity-space-" + marker, x(limit) + " tail-after-space", x(limit) + "...", uuid.New()},
	}
	insertID := "client-identity-insert-" + marker
	start := time.Now().Add(-clockSkewMargin)

	if err := conn.Exec(clickhouse.Context(ctx, clickhouse.WithQueryID(nativeID)), "SELECT sleep(0.01)"); err != nil {
		t.Fatal(err)
	}
	ids := []string{nativeID}
	for _, c := range cases {
		runHTTPQuery(t, 1, c.id, c.sent, c.trace, "SELECT sleep(0.01)", nil)
		ids = append(ids, c.id)
	}
	// The flush of an async insert is logged as its own query: native
	// interface, no client name, and the server's version in client_version_*.
	runHTTPQuery(t, 1, insertID, driverAgent, uuid.Nil, "INSERT INTO "+table+" VALUES (1)",
		url.Values{"async_insert": {"1"}, "wait_for_async_insert": {"1"}})
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	waitForRowCount(t, conn, "client identity fixture", fmt.Sprintf(
		"SELECT count() FROM system.query_log WHERE query_id IN ('%s') AND type = 'QueryFinish'", strings.Join(ids, "','")), uint64(len(ids)), 5*time.Second)
	flushFilter := "query_kind = 'AsyncInsertFlush' AND has(tables, '" + table + "') AND type = 'QueryFinish'"
	waitForRowCount(t, conn, "async insert flush row", "SELECT count() FROM system.query_log WHERE "+flushFilter, 1, 5*time.Second)

	// What the native client reported is whatever this driver build sends, so
	// read the expectation from the row instead of pinning a driver version.
	var major, minor, patch uint32
	if err := conn.QueryRow(ctx, "SELECT client_version_major, client_version_minor, client_version_patch FROM system.query_log WHERE query_id = ? AND type = 'QueryFinish'", nativeID).Scan(&major, &minor, &patch); err != nil {
		t.Fatal(err)
	}
	if major == 0 && minor == 0 && patch == 0 {
		t.Fatal("native driver reported no version, so the fixture cannot prove the attribute")
	}
	nativeVersion := fmt.Sprintf("%d.%d.%d", major, minor, patch)

	// Both rows must hold a version that is not the client's, or the guard
	// they exist to prove is not being exercised.
	var flushID, flushClient string
	var flushMajor, flushInterface, httpMajor uint32
	if err := conn.QueryRow(ctx, "SELECT query_id, client_name, client_version_major, toUInt32(interface) FROM system.query_log WHERE "+flushFilter+" LIMIT 1").Scan(&flushID, &flushClient, &flushMajor, &flushInterface); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, "SELECT client_version_major FROM system.query_log WHERE query_id = ? AND type = 'QueryFinish'", cases[0].id).Scan(&httpMajor); err != nil {
		t.Fatal(err)
	}
	if flushInterface != 1 || flushClient != "" || flushMajor == 0 || httpMajor == 0 {
		t.Fatalf("fixture rows do not carry a server-written version: flush interface=%d client=%q major=%d, http major=%d",
			flushInterface, flushClient, flushMajor, httpMajor)
	}
	ids = append(ids, flushID)

	read, err := reader.FetchQueryLogByQueryIDs(ctx, ids, 1, uint64(start.UnixMicro()))
	if err != nil {
		t.Fatal(err)
	}
	live := make(map[string]model.QueryLog, len(read))
	for id := range read {
		live[id] = onlyRow(t, read, id)
	}
	historical, err := reader.FetchSlowQueriesInRangePage(ctx, 0, 0, 100000, start, time.Now().Add(clockSkewMargin), nil, 10000)
	if err != nil {
		t.Fatal(err)
	}
	backfill := make(map[string]model.QueryLog, len(historical))
	for _, row := range historical {
		backfill[row.QueryID] = row
	}

	type expectation struct{ id, version, userAgent string }
	wants := []expectation{{nativeID, nativeVersion, ""}}
	for _, c := range cases {
		wants = append(wants, expectation{c.id, "", c.wantAgent})
	}

	for path, rows := range map[string]map[string]model.QueryLog{"live": live, "historical": backfill} {
		t.Run(path, func(t *testing.T) {
			for _, want := range wants {
				row, ok := rows[want.id]
				if !ok {
					t.Errorf("%s: row not read", want.id)
					continue
				}
				if row.ClientVersion != want.version {
					t.Errorf("%s: ClientVersion = %q, want %q", want.id, row.ClientVersion, want.version)
				}
				if len(row.HTTPUserAgent) > limit+utf8.UTFMax {
					t.Errorf("%s: read %d bytes of user agent, want at most %d", want.id, len(row.HTTPUserAgent), limit+utf8.UTFMax)
				}
				if got := export.TruncateUserAgent(row.HTTPUserAgent); got != want.userAgent || !utf8.ValidString(got) {
					t.Errorf("%s: exported user agent = %q (%d bytes, valid=%v), want %q", want.id, got, len(got), utf8.ValidString(got), want.userAgent)
				}
			}
		})
	}

	t.Run("enriched span attributes", func(t *testing.T) {
		for _, want := range wants {
			span := model.OpenTelemetrySpan{Attributes: map[string]string{}}
			processor.EnrichSpanFromQueryLog(&span, live[want.id], 100000)
			for key, value := range map[string]string{
				"query_log.client_version":  want.version,
				"query_log.http_user_agent": want.userAgent,
			} {
				if got, ok := span.Attributes[key]; got != value || ok != (value != "") {
					t.Errorf("%s: %s = %q (present=%v), want %q", want.id, key, got, ok, value)
				}
			}
		}
	})

	// The query's own span carries the bounded query_log value; the connection
	// span beside it must not carry the same header whole.
	t.Run("HTTPHandler span user agent", func(t *testing.T) {
		traceIDs := make([]string, len(cases))
		for i, c := range cases {
			traceIDs[i] = c.trace.String()
		}
		waitForRowCount(t, conn, "HTTPHandler spans", fmt.Sprintf(
			"SELECT count() FROM system.opentelemetry_span_log WHERE trace_id IN ('%s') AND operation_name = 'HTTPHandler'", strings.Join(traceIDs, "','")), uint64(len(cases)), 5*time.Second)
		spans, err := reader.FetchSpansForTraceIDs(ctx, traceIDs, 1, start, 1000, nil)
		if err != nil {
			t.Fatal(err)
		}
		var handlers []model.OpenTelemetrySpan
		sent := make(map[uuid.UUID]string, len(cases))
		for _, c := range cases {
			sent[c.trace] = c.sent
		}
		for _, span := range spans {
			if span.OperationName != "HTTPHandler" {
				continue
			}
			// ClickHouse records the header whole; anything shorter means the
			// fixture no longer exercises the cut.
			var recorded uint64
			if err := conn.QueryRow(ctx, "SELECT max(length(attribute['http.user.agent'])) FROM system.opentelemetry_span_log WHERE trace_id = ? AND operation_name = 'HTTPHandler'",
				span.TraceID).Scan(&recorded); err != nil {
				t.Fatal(err)
			}
			if recorded != uint64(len(sent[span.TraceID])) {
				t.Errorf("trace %s: ClickHouse recorded %d bytes of http.user.agent, want the %d sent", span.TraceID, recorded, len(sent[span.TraceID]))
			}
			// The read hands over its start, a few bytes past the limit, so
			// a longer value arrives longer than the limit and the exporter
			// can tell it was cut.
			want := sent[span.TraceID]
			if fetched := model.MaxHTTPUserAgentLength + utf8.UTFMax; len(want) > fetched {
				want = want[:fetched]
			}
			if got := span.Attributes["http.user.agent"]; got != want {
				t.Errorf("trace %s: read %d bytes of http.user.agent, want the first %d of the %d sent", span.TraceID, len(got), len(want), len(sent[span.TraceID]))
			}
			handlers = append(handlers, span)
		}
		if len(handlers) != len(cases) {
			t.Fatalf("read %d HTTPHandler spans, want %d", len(handlers), len(cases))
		}

		collector, addr, cleanup := startMockOTELServer(t)
		defer cleanup()
		exporter, err := export.NewOTELExporter(config.OTELConfig{CollectorAddress: addr, ServiceName: "test-service"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = exporter.Close(ctx) }()
		waitForOTELExporter(t, exporter)
		if _, err := exporter.ExportSpans(ctx, handlers); err != nil {
			t.Fatal(err)
		}
		exported := make(map[string]interface{}, len(cases))
		for _, span := range waitForReceivedSpans(t, collector, len(handlers)) {
			exported[hex.EncodeToString(span.TraceId)] = attributesToMap(span.Attributes)["http.user.agent"]
		}
		for _, c := range cases {
			if got := exported[hex.EncodeToString(c.trace[:])]; got != c.wantAgent {
				t.Errorf("%s: exported http.user.agent = %v, want %q", c.id, got, c.wantAgent)
			}
		}
	})

	// The flush is not a client query, so backfill may not read it; where a
	// reader does return it, it must not carry the server's version.
	t.Run("server-started work carries no client version", func(t *testing.T) {
		row, ok := live[flushID]
		if !ok {
			t.Fatalf("flush row %s not read by the enrichment reader", flushID)
		}
		if row.ClientVersion != "" {
			t.Errorf("enrichment ClientVersion = %q for an async-insert flush, want empty", row.ClientVersion)
		}
		if row, ok := backfill[flushID]; ok && row.ClientVersion != "" {
			t.Errorf("backfill ClientVersion = %q for an async-insert flush, want empty", row.ClientVersion)
		}
	})
}
