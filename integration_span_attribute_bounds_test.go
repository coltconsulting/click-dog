//go:build integration

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	chreader "github.com/coltconsulting/click-dog/internal/clickhouse"
	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/export"
	"github.com/coltconsulting/click-dog/internal/filter"
	"github.com/coltconsulting/click-dog/internal/model"
	"github.com/coltconsulting/click-dog/internal/processor"
)

// runHTTPRequest sends one traced query over HTTP with the given headers and
// returns the status, for requests ClickHouse may reject after recording
// their HTTPHandler span.
func runHTTPRequest(t *testing.T, traceID uuid.UUID, params url.Values, headers map[string]string, sql string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, integrationCHHTTPURL(1)+"/?"+params.Encode(), strings.NewReader(sql))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("traceparent", fmt.Sprintf("00-%s-%016x-01", hex.EncodeToString(traceID[:]), newIntegrationSpanID()))
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP query: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// hecCapture collects the attributes of every span event posted to it, keyed
// by trace ID and operation name.
type hecCapture struct {
	mu     sync.Mutex
	events map[string]map[string]interface{}
}

func (c *hecCapture) handler(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		var ev struct {
			Event map[string]interface{} `json:"event"`
		}
		if err := dec.Decode(&ev); err != nil {
			break
		}
		attrs, _ := ev.Event["attributes"].(map[string]interface{})
		c.events[fmt.Sprintf("%v/%v", ev.Event["trace_id"], ev.Event["operation_name"])] = attrs
	}
	w.WriteHeader(http.StatusOK)
}

// Real ClickHouse is essential here: which values a client can put on a span,
// and at what length, is the server's behavior. It records a tracestate header
// and a Referer at up to 131,072 bytes, a log_comment and a query ID at any
// length, and a statement past its own cut when the query raises
// log_queries_cut_to_length. The test sends each, then follows the spans
// through the read, log_comment extraction, the query-text boundary, and both
// exporters.
func TestIntegration_ClientControlledSpanAttributesAreBounded(t *testing.T) {
	ctx := context.Background()
	conn := waitForClickHouse(t, 1, 30*time.Second)
	t.Cleanup(func() { _ = conn.Close() })
	reader := newCHReader(t, 1)
	defer func() { _ = reader.Close() }()

	const limit = model.MaxSpanAttributeLength
	x := func(ch string, n int) string { return strings.Repeat(ch, n) }
	marker := newIntegrationFixtureMarker()
	start := time.Now().Add(-clockSkewMargin)

	tracestate := "k=" + x("s", 100_000)
	plainComment := x("c", 50_000)
	longQueryID := "bounds-" + marker + "-" + x("q", 20_000)
	jsonComment := fmt.Sprintf(`{"app":"bounds-%s","note":"%s","%s":"dropped"}`, marker, x("n", limit+500), x("k", model.MaxSpanAttributeKeyLength+1))

	traces := map[string]uuid.UUID{}
	send := func(name string, params url.Values, headers map[string]string, sql string) {
		t.Helper()
		traces[name] = uuid.New()
		if params == nil {
			params = url.Values{}
		}
		if params.Get("query_id") == "" {
			params.Set("query_id", "bounds-"+marker+"-"+name)
		}
		if status := runHTTPRequest(t, traces[name], params, headers, sql); status != http.StatusOK {
			t.Fatalf("%s: HTTP status %d", name, status)
		}
	}
	send("tracestate", nil, map[string]string{"tracestate": tracestate}, "SELECT sleep(0.01)")
	send("plain-comment", nil, nil, "SELECT sleep(0.01) SETTINGS log_comment='"+plainComment+"'")
	send("json-comment", url.Values{"log_comment": {jsonComment}}, nil, "SELECT sleep(0.01)")
	send("query-id", url.Values{"query_id": {longQueryID}}, map[string]string{"Referer": "http://bounds.invalid/?r=" + x("r", 100_000)}, "SELECT sleep(0.01)")
	send("statement", url.Values{"log_queries_cut_to_length": {"1000000"}, "max_query_size": {"1000000"}}, nil,
		"SELECT sleep(0.01) /* "+x("t", 300_000)+" */")

	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	traceIDs := make([]string, 0, len(traces))
	for _, id := range traces {
		traceIDs = append(traceIDs, id.String())
	}
	waitForRowCount(t, conn, "bounds fixture spans", fmt.Sprintf(
		"SELECT count() FROM system.opentelemetry_span_log WHERE trace_id IN ('%s') AND operation_name IN ('query', 'HTTPHandler')",
		strings.Join(traceIDs, "','")), uint64(2*len(traces)), 5*time.Second)

	// The fixture must be what the test claims: recorded by ClickHouse at the
	// lengths sent. Read around the reader, which cuts them.
	recorded := func(name, operation, key string) uint64 {
		t.Helper()
		var n uint64
		if err := conn.QueryRow(ctx, "SELECT max(length(attribute[?])) FROM system.opentelemetry_span_log WHERE trace_id = ? AND operation_name = ?",
			key, traces[name], operation).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, f := range []struct {
		name, operation, key string
		min                  int
	}{
		{"tracestate", "query", "clickhouse.tracestate", 100_000},
		{"plain-comment", "query", "clickhouse.setting.log_comment", 50_000},
		{"query-id", "query", "clickhouse.query_id", 20_000},
		{"query-id", "HTTPHandler", "http.referer", 100_000},
		{"query-id", "HTTPHandler", "clickhouse.uri", 20_000},
		{"statement", "query", "db.statement", 300_000},
	} {
		if got := recorded(f.name, f.operation, f.key); got < uint64(f.min) {
			t.Fatalf("%s: ClickHouse recorded %d bytes of %s, want at least %d: the fixture no longer exercises the bound", f.name, got, f.key, f.min)
		}
	}

	spans, err := reader.FetchSpansForTraceIDs(ctx, traceIDs, 1, start, 10_000, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[uuid.UUID]string{}
	for name, id := range traces {
		byName[id] = name
	}
	read := map[string]model.OpenTelemetrySpan{}
	for _, span := range spans {
		if span.OperationName == "query" || span.OperationName == "HTTPHandler" {
			read[byName[span.TraceID]+"/"+span.OperationName] = span
		}
	}

	t.Run("the read transfers bounded values", func(t *testing.T) {
		for _, tt := range []struct {
			span, key string
			want      int
		}{
			{"tracestate/query", "clickhouse.tracestate", limit + utf8.UTFMax},
			{"query-id/query", "clickhouse.query_id", limit + utf8.UTFMax},
			// A log_comment and a URI arrive at what the extraction accepts.
			{"plain-comment/query", "clickhouse.setting.log_comment", len(plainComment)},
			{"query-id/HTTPHandler", "http.referer", model.MaxLogCommentLength + utf8.UTFMax},
			// Statements are read as ClickHouse recorded them.
			{"statement/query", "db.statement", int(recorded("statement", "query", "db.statement"))},
		} {
			span, ok := read[tt.span]
			if !ok {
				t.Errorf("%s: span not read", tt.span)
				continue
			}
			if got := len(span.Attributes[tt.key]); got != tt.want {
				t.Errorf("%s: read %d bytes of %s, want %d", tt.span, got, tt.key, tt.want)
			}
		}
	})

	// The scheduled cycle's steps between the read and the exporters.
	for i := range spans {
		processor.ExtractLogComment(&spans[i])
	}

	collector, addr, cleanup := startMockOTELServer(t)
	defer cleanup()
	otlp, err := export.NewOTELExporter(config.OTELConfig{CollectorAddress: addr, ServiceName: "test-service", MaxQueryLength: 100_000})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otlp.Close(ctx) }()
	waitForOTELExporter(t, otlp)

	for _, mode := range []config.QueryTextMode{config.QueryTextModeNormalizedOnly, config.QueryTextModeRaw} {
		t.Run("exported under "+string(mode), func(t *testing.T) {
			f, err := filter.NewQueryFilter(config.FiltersConfig{QueryTextMode: mode})
			if err != nil {
				t.Fatal(err)
			}
			shaped := f.ShapeSpansForExport(spans)

			collector.Reset()
			if _, err := otlp.ExportSpans(ctx, shaped); err != nil {
				t.Fatal(err)
			}
			hec := &hecCapture{events: map[string]map[string]interface{}{}}
			server := httptest.NewServer(http.HandlerFunc(hec.handler))
			defer server.Close()
			splunk, err := export.NewSplunkHECExporter(config.SplunkHECConfig{Endpoint: server.URL, Token: "test", MaxQueryLength: 100_000})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := splunk.ExportSpans(ctx, shaped); err != nil {
				t.Fatal(err)
			}

			exported := map[string]map[string]map[string]interface{}{"otlp": {}, "splunk_hec": hec.events}
			for _, span := range waitForReceivedSpans(t, collector, len(shaped)) {
				var traceID uuid.UUID
				copy(traceID[:], span.TraceId)
				exported["otlp"][traceID.String()+"/"+span.Name] = attributesToMap(span.Attributes)
			}

			for sink, events := range exported {
				// No attribute of any span of these traces is longer than its
				// bound, whatever the client sent.
				for id, attrs := range events {
					for key, raw := range attrs {
						value, ok := raw.(string)
						if !ok {
							continue
						}
						max := limit + len("...")
						switch {
						case model.IsStatementAttribute(key):
							max = 100_000 + len("...")
						case key == "http.user.agent":
							max = model.MaxHTTPUserAgentLength + len("...")
						}
						if len(value) > max {
							t.Errorf("%s %s: exported %d bytes of %s, want at most %d", sink, id, len(value), key, max)
						}
						if len(key) > model.MaxSpanAttributeKeyLength {
							t.Errorf("%s %s: exported an attribute key of %d bytes, want at most %d", sink, id, len(key), model.MaxSpanAttributeKeyLength)
						}
					}
				}

				attr := func(name, operation, key string) (string, bool) {
					value, ok := events[traces[name].String()+"/"+operation][key].(string)
					return value, ok
				}
				for _, tt := range []struct{ name, operation, key, want string }{
					{"tracestate", "query", "clickhouse.tracestate", tracestate[:limit] + "..."},
					{"query-id", "query", "clickhouse.query_id", longQueryID[:limit] + "..."},
					// Not JSON, so promoted whole as log_comment, then cut.
					{"plain-comment", "query", "log_comment", plainComment[:limit] + "..."},
					{"plain-comment", "query", "clickhouse.setting.log_comment", plainComment[:limit] + "..."},
					// The cut comes after the extraction, which read the whole JSON.
					{"json-comment", "query", "log_comment.app", "bounds-" + marker},
					{"json-comment", "query", "log_comment.note", x("n", limit) + "..."},
					{"json-comment", "HTTPHandler", "log_comment.app", "bounds-" + marker},
				} {
					if got, ok := attr(tt.name, tt.operation, tt.key); !ok || got != tt.want {
						t.Errorf("%s %s/%s: %s = %d bytes (present=%v), want the %d bytes %q...", sink, tt.name, tt.operation, tt.key, len(got), ok, len(tt.want), tt.want[:min(len(tt.want), 24)])
					}
				}
				for key := range events[traces["json-comment"].String()+"/query"] {
					if strings.HasPrefix(key, "log_comment.kkk") {
						t.Errorf("%s: the log_comment key of %d bytes was exported", sink, len(key)-len("log_comment."))
					}
				}

				statement, ok := attr("statement", "query", "db.statement")
				if mode == config.QueryTextModeRaw {
					if !ok || len(statement) != 100_000+len("...") || !strings.HasSuffix(statement, "...") {
						t.Errorf("%s: db.statement = %d bytes (present=%v), want it cut to max_query_length", sink, len(statement), ok)
					}
				} else if ok {
					t.Errorf("%s: db.statement exported under %s", sink, mode)
				}
			}
		})
	}
}

// spanPageFixture seeds span-log rows that finished 25 to 35 minutes ago,
// outside every other test's lookback, and removes them afterwards. Each row
// is its own trace and lasts durationMs, so the trace duration filters select
// one fixture's rows and nothing else.
func seedSpanPageFixture(t *testing.T, conn driver.Conn, hostname, operation string, rows int, durationMs uint64, attributeSQL string) {
	t.Helper()
	ctx := context.Background()
	seed := fmt.Sprintf(`
		INSERT INTO system.opentelemetry_span_log
			(hostname, trace_id, span_id, parent_span_id, operation_name, kind, start_time_us, finish_time_us, %s, attribute)
		SELECT '%s', generateUUIDv4(number), number + 1, 0, '%s', 'SERVER',
			finish_us - %d, finish_us, toDate(toDateTime(intDiv(finish_us, 1000000))), %s
		FROM (
			SELECT number, toUnixTimestamp64Micro(now64(6)) - 1500000000 - intDiv(number * 600000000, %d) AS finish_us
			FROM numbers(%d)
		)`, spanLogDateColumn(t, conn), hostname, operation, durationMs*1000, attributeSQL, rows, rows)
	if err := conn.Exec(ctx, seed); err != nil {
		t.Fatalf("seed %s: %v", hostname, err)
	}
	t.Cleanup(func() {
		if err := conn.Exec(ctx, "ALTER TABLE system.opentelemetry_span_log DELETE WHERE hostname = '"+hostname+"' SETTINGS mutations_sync = 2"); err != nil {
			t.Errorf("remove %s: %v", hostname, err)
		}
	})
}

// Real ClickHouse is essential here: the failure is the server's own memory
// accounting of a span page. One query that sorts and returns 1,500 spans with
// a 131,000-byte attribute exceeds the reader's 100 MB max_memory_usage on
// every version tried from 24.8 to 26.10, whether or not the select list cuts
// the attribute, and fails every cycle that reads the page. An unsorted read
// of 5,000 such spans exceeds it too unless it runs on one thread, and so
// does a page of 1,500 written among ordinary spans, which is read only a few
// rows at a time.
func TestIntegration_SpanPagesOfLargeAttributesAreRead(t *testing.T) {
	ctx := context.Background()
	conn := waitForClickHouse(t, 1, 30*time.Second)
	t.Cleanup(func() { _ = conn.Close() })

	const rows = 1500
	const headerRows = 5000 // a whole page at the default max_spans_per_cycle
	const lookback = 50 * time.Minute
	marker := newIntegrationFixtureMarker()

	// Values a client sets in a header, cut by the read: the whole page fits
	// one fetch.
	t.Run("client-set headers", func(t *testing.T) {
		const durationMs = 7_200_000
		hostname := "bounds-headers-" + marker
		seedSpanPageFixture(t, conn, hostname, "HTTPHandler", headerRows, durationMs,
			"map('http.user.agent', repeat('u', 131000), 'clickhouse.tracestate', repeat('s', 131000), 'http.method', 'POST')")
		reader := newCHReader(t, 1)
		defer func() { _ = reader.Close() }()

		spans, err := reader.FetchOpenTelemetrySpansWithOpts(ctx, durationMs, lookback, 5000, chreader.FetchOpts{MaxTraceDurationMs: durationMs})
		if err != nil {
			t.Fatalf("span page read: %v", err)
		}
		if len(spans) != headerRows {
			t.Fatalf("read %d spans, want all %d in one page", len(spans), headerRows)
		}
		for _, span := range spans {
			if got := len(span.Attributes["http.user.agent"]); got != model.MaxHTTPUserAgentLength+utf8.UTFMax {
				t.Fatalf("read %d bytes of http.user.agent, want %d", got, model.MaxHTTPUserAgentLength+utf8.UTFMax)
			}
			if got := len(span.Attributes["clickhouse.tracestate"]); got != model.MaxSpanAttributeLength+utf8.UTFMax {
				t.Fatalf("read %d bytes of clickhouse.tracestate, want %d", got, model.MaxSpanAttributeLength+utf8.UTFMax)
			}
		}
	})

	// Statements arrive whole, so 150 MB of them cannot be one page. The
	// scheduled walk reads them over several fetches and delivers each once.
	t.Run("statements", func(t *testing.T) {
		const durationMs = 10_800_000
		hostname := "bounds-statements-" + marker
		seedSpanPageFixture(t, conn, hostname, "query", rows, durationMs,
			"map('db.statement', repeat('q', 100000), 'clickhouse.query_id', toString(number))")
		reader := newCHReader(t, 1)
		defer func() { _ = reader.Close() }()

		delivered := map[uint64]int{}
		opts := chreader.FetchOpts{MaxTraceDurationMs: durationMs}
		fetches := 0
		var lastFinish uint64
		for ; fetches < 20 && len(delivered) < rows; fetches++ {
			spans, err := reader.FetchLiveSpans(ctx, durationMs, lookback, 5000, opts)
			if err != nil {
				t.Fatalf("fetch %d: %v", fetches+1, err)
			}
			held := 0
			for _, span := range spans {
				if span.Hostname != hostname {
					t.Fatalf("fetch %d returned a span of %s", fetches+1, span.Hostname)
				}
				if got := len(span.Attributes["db.statement"]); got != 100_000 {
					t.Fatalf("read %d bytes of db.statement, want the 100000 recorded", got)
				}
				if span.FinishTimeUs < lastFinish {
					t.Fatalf("fetch %d returned a span that finished at %d after one at %d, want finish order", fetches+1, span.FinishTimeUs, lastFinish)
				}
				lastFinish = span.FinishTimeUs
				delivered[span.SpanID]++
				held += len(span.Attributes["db.statement"])
			}
			if held > 64<<20 {
				t.Fatalf("fetch %d holds %d bytes of statements, want at most the 64 MiB a fetch holds", fetches+1, held)
			}
			// A fetch with more to read spends most of its budget, so inflow
			// below the budget is read in full.
			if len(delivered) < rows && held < 48<<20 {
				t.Fatalf("fetch %d holds %d bytes of statements with %d spans still to read, want at least three quarters of the budget", fetches+1, held, rows-len(delivered))
			}
			if len(spans) == 0 {
				t.Fatalf("fetch %d returned no spans with %d of %d delivered", fetches+1, len(delivered), rows)
			}
			reader.CommitLiveSpans()
		}
		if len(delivered) != rows {
			t.Fatalf("delivered %d of %d spans in %d fetches", len(delivered), rows, fetches)
		}
		for id, n := range delivered {
			if n != 1 {
				t.Fatalf("span %d delivered %d times, want once", id, n)
			}
		}
		if fetches < 2 {
			t.Fatalf("150 MB of statements arrived in %d fetch, want the page split", fetches)
		}
		t.Logf("%d spans delivered in %d fetches", rows, fetches)
	})

	// A flush writes wide spans among ordinary ones, and ClickHouse then reads
	// a granule's spans together at the size it stored them, whichever of
	// them the page takes: the cut in the select list comes too late, and it
	// refuses the page at any size. The reader reads a refused page a few
	// rows at a time, with cluster queries too, where the shard does the read.
	t.Run("wide spans among ordinary ones", func(t *testing.T) {
		const durationMs = 9_000_000
		const total, bandStart, bandRows, every = 300_000, 150_000, 15_000, 10
		const wide = bandRows / every
		hostname, noise := "bounds-mixed-"+marker, "bounds-noise-"+marker
		started := time.Now().Add(-2 * time.Second)
		seed := fmt.Sprintf(`
			INSERT INTO system.opentelemetry_span_log
				(hostname, trace_id, span_id, parent_span_id, operation_name, kind, start_time_us, finish_time_us, %s, attribute)
			SELECT if(wide, '%s', '%s'), generateUUIDv4(number), number + 1, 0,
				if(wide, 'HTTPHandler', 'ExpressionTransform'), if(wide, 'SERVER', 'INTERNAL'),
				finish_us - if(wide, %d, 1500), finish_us, toDate(toDateTime(intDiv(finish_us, 1000000))),
				if(wide,
					map('http.user.agent', repeat('u', 131000), 'clickhouse.tracestate', repeat('s', 131000)),
					map('clickhouse.thread_id', toString(number %% 512)))
			FROM (
				SELECT number, number %% %d = 0 AND number >= %d AND number < %d AS wide,
					toUnixTimestamp64Micro(now64(6)) - 2100000000 + intDiv(number * 600000000, %d) AS finish_us
				FROM numbers(%d)
			)
			SETTINGS max_block_size = 8192, max_threads = 1, max_insert_threads = 1`,
			spanLogDateColumn(t, conn), hostname, noise, durationMs*1000, every, bandStart, bandStart+bandRows, total, total)
		if err := conn.Exec(ctx, seed); err != nil {
			t.Fatalf("seed %s: %v", hostname, err)
		}
		t.Cleanup(func() {
			if err := conn.Exec(ctx, "ALTER TABLE system.opentelemetry_span_log DELETE WHERE hostname IN ('"+hostname+"', '"+noise+"') SETTINGS mutations_sync = 2"); err != nil {
				t.Errorf("remove %s: %v", hostname, err)
			}
		})
		// refusedPages counts the span pages ClickHouse has refused for
		// memory since the fixture was written.
		refusedPages := func() uint64 {
			t.Helper()
			if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
				t.Fatalf("flush logs: %v", err)
			}
			var refused uint64
			if err := conn.QueryRow(ctx, `
				SELECT count() FROM system.query_log
				WHERE event_time >= ? AND exception_code = 241 AND query LIKE '%bounded_attribute%' AND query LIKE '%SETTINGS max_threads = 1%'`,
				started).Scan(&refused); err != nil {
				t.Fatalf("count refused span pages: %v", err)
			}
			return refused
		}

		// The cluster read fans out to every shard, and a node creates its
		// span log with its first span.
		for _, node := range waitForAllClickHouse(t, 30*time.Second) {
			seedTracedQueries(t, node, 1)
			_ = node.Close()
		}

		for _, mode := range []struct {
			name   string
			reader func() *chreader.ClickHouseReader
		}{
			{"one node", func() *chreader.ClickHouseReader { return newCHReader(t, 1) }},
			{"cluster queries", func() *chreader.ClickHouseReader { return newClusterCHReader(t, 1, "test_cluster") }},
		} {
			reader := mode.reader()
			before := refusedPages()
			delivered := map[uint64]int{}
			opts := chreader.FetchOpts{MaxTraceDurationMs: durationMs}
			fetches := 0
			for ; fetches < 10 && len(delivered) < wide; fetches++ {
				spans, err := reader.FetchLiveSpans(ctx, durationMs, lookback, 5000, opts)
				if err != nil {
					t.Fatalf("%s: fetch %d: %v", mode.name, fetches+1, err)
				}
				for _, span := range spans {
					if span.Hostname != hostname {
						t.Fatalf("%s: fetch %d returned a span of %s", mode.name, fetches+1, span.Hostname)
					}
					if got := len(span.Attributes["clickhouse.tracestate"]); got != model.MaxSpanAttributeLength+utf8.UTFMax {
						t.Fatalf("%s: read %d bytes of clickhouse.tracestate, want %d", mode.name, got, model.MaxSpanAttributeLength+utf8.UTFMax)
					}
					delivered[span.SpanID]++
				}
				if len(spans) == 0 {
					t.Fatalf("%s: fetch %d returned no spans with %d of %d delivered", mode.name, fetches+1, len(delivered), wide)
				}
				reader.CommitLiveSpans()
			}
			_ = reader.Close()
			if len(delivered) != wide {
				t.Fatalf("%s: delivered %d of %d spans in %d fetches", mode.name, len(delivered), wide, fetches)
			}
			for id, n := range delivered {
				if n != 1 {
					t.Fatalf("%s: span %d delivered %d times, want once", mode.name, id, n)
				}
			}
			// The fixture must still make ClickHouse refuse the page, or
			// this subtest shows nothing.
			refused := refusedPages() - before
			if refused == 0 {
				t.Fatalf("%s: ClickHouse refused no span page: the fixture no longer reproduces the failure this subtest covers", mode.name)
			}
			t.Logf("%s: %d spans delivered in %d fetches after ClickHouse refused %d pages", mode.name, wide, fetches, refused)
		}
	})

	// The page's rows come back unordered and Click-Dog sorts them, so its
	// order must be the one the key subquery's cursor uses. ClickHouse does
	// not order a UUID by its bytes, which is why both sides order its text:
	// spans of several traces that finish in the same microsecond are told
	// apart by trace ID alone.
	t.Run("spans finishing together", func(t *testing.T) {
		const durationMs = 18_000_000
		// Fewer traces than the span cap, so one trace page holds them all
		// and every fetch but the first continues it behind a cursor.
		const traces, spansPerTrace, spanCap = 6, 12, 7
		hostname := "bounds-ties-" + marker
		seed := fmt.Sprintf(`
			INSERT INTO system.opentelemetry_span_log
				(hostname, trace_id, span_id, parent_span_id, operation_name, kind, start_time_us, finish_time_us, %s, attribute)
			SELECT '%s', reinterpretAsUUID(sipHash128(intDiv(number, %d), '%s')), number + 1, 0, 'query', 'SERVER',
				finish_us - %d, finish_us, toDate(toDateTime(intDiv(finish_us, 1000000))), map('clickhouse.query_id', toString(number))
			FROM (SELECT number, toUnixTimestamp64Micro(now64(6)) - 1800000000 AS finish_us FROM numbers(%d))`,
			spanLogDateColumn(t, conn), hostname, spansPerTrace, marker, durationMs*1000, traces*spansPerTrace)
		if err := conn.Exec(ctx, seed); err != nil {
			t.Fatalf("seed %s: %v", hostname, err)
		}
		t.Cleanup(func() {
			if err := conn.Exec(ctx, "ALTER TABLE system.opentelemetry_span_log DELETE WHERE hostname = '"+hostname+"' SETTINGS mutations_sync = 2"); err != nil {
				t.Errorf("remove %s: %v", hostname, err)
			}
		})
		var finishes uint64
		if err := conn.QueryRow(ctx, "SELECT uniqExact(finish_time_us) FROM system.opentelemetry_span_log WHERE hostname = ?", hostname).Scan(&finishes); err != nil {
			t.Fatal(err)
		}
		if finishes != 1 {
			t.Fatalf("the fixture's spans finish at %d different times, want one", finishes)
		}
		reader := newCHReader(t, 1)
		defer func() { _ = reader.Close() }()

		delivered := map[uint64]int{}
		opts := chreader.FetchOpts{MaxTraceDurationMs: durationMs}
		var last *model.OpenTelemetrySpan
		for fetch := 1; fetch <= 40 && len(delivered) < traces*spansPerTrace; fetch++ {
			spans, err := reader.FetchLiveSpans(ctx, durationMs, lookback, spanCap, opts)
			if err != nil {
				t.Fatalf("fetch %d: %v", fetch, err)
			}
			for i := range spans {
				span := &spans[i]
				if span.Hostname != hostname {
					t.Fatalf("fetch %d returned a span of %s", fetch, span.Hostname)
				}
				if last != nil && (span.TraceID.String() < last.TraceID.String() ||
					(span.TraceID == last.TraceID && span.SpanID <= last.SpanID)) {
					t.Fatalf("fetch %d: span %d of trace %s follows span %d of trace %s", fetch, span.SpanID, span.TraceID, last.SpanID, last.TraceID)
				}
				delivered[span.SpanID]++
				last = span
			}
			reader.CommitLiveSpans()
		}
		if len(delivered) != traces*spansPerTrace {
			t.Fatalf("delivered %d of %d spans", len(delivered), traces*spansPerTrace)
		}
		for id, n := range delivered {
			if n != 1 {
				t.Fatalf("span %d delivered %d times, want once", id, n)
			}
		}
	})

	// The larger cut the read gives a log_comment and a URI must reach every
	// attribute ExtractLogComment reads, or a comment the extraction accepts
	// would arrive cut and be promoted as broken JSON.
	t.Run("log_comment sources", func(t *testing.T) {
		const durationMs = 14_400_000
		hostname := "bounds-sources-" + marker
		wide := []string{
			"log_comment", "clickhouse.setting.log_comment", "custom.log_comment",
			"clickhouse.uri", "http.referer", "http.referrer", "http.url", "http.urls", "http.target", "http.targets",
			"url.full", "url.query", "http.query", "http.query_string",
			"request.target", "request.uri", "request.url", "request.query_string",
			"Custom-URI", "upstream_urls", "a/b/uris",
		}
		pairs := make([]string, 0, 2*len(wide)+4)
		for _, key := range wide {
			if !strings.HasSuffix(key, "log_comment") && !filter.IsURIAttribute(key) {
				t.Fatalf("%s is not an attribute the extraction reads", key)
			}
			pairs = append(pairs, "'"+key+"'", "repeat('w', 60000)")
		}
		pairs = append(pairs, "'custom.note'", "repeat('n', 60000)", "repeat('k', 300)", "'long key'")
		seedSpanPageFixture(t, conn, hostname, "HTTPHandler", 1, durationMs, "map("+strings.Join(pairs, ", ")+")")
		reader := newCHReader(t, 1)
		defer func() { _ = reader.Close() }()

		spans, err := reader.FetchOpenTelemetrySpansWithOpts(ctx, durationMs, lookback, 100, chreader.FetchOpts{MaxTraceDurationMs: durationMs})
		if err != nil {
			t.Fatal(err)
		}
		if len(spans) != 1 {
			t.Fatalf("read %d spans, want 1", len(spans))
		}
		attrs := spans[0].Attributes
		for _, key := range wide {
			if got := len(attrs[key]); got != 60_000 {
				t.Errorf("read %d bytes of %s, want the 60000 recorded", got, key)
			}
		}
		if got := len(attrs["custom.note"]); got != model.MaxSpanAttributeLength+utf8.UTFMax {
			t.Errorf("read %d bytes of custom.note, want %d", got, model.MaxSpanAttributeLength+utf8.UTFMax)
		}
		if _, ok := attrs[strings.Repeat("k", model.MaxSpanAttributeKeyLength+utf8.UTFMax)]; !ok {
			t.Errorf("the 300-byte key did not arrive cut to %d bytes", model.MaxSpanAttributeKeyLength+utf8.UTFMax)
		}
	})
}

// Real ClickHouse is essential here: it is the server that holds a lookup's ID
// list in the query's memory and refuses the query when the list is too long.
// One list of 2,000 IDs of 4,096 bytes each fails both lookups with "Query
// memory limit exceeded". Split into several lists, they find every ID.
func TestIntegration_QueryIDLookupsSplitTheirList(t *testing.T) {
	ctx := context.Background()
	conn := waitForClickHouse(t, 1, 30*time.Second)
	t.Cleanup(func() { _ = conn.Close() })

	// Two real queries, one at each end of the IDs, so the lookups have a row
	// to find in the first list and in the last.
	marker := newIntegrationFixtureMarker()
	known := []string{integrationFixtureQueryID(marker, 0), integrationFixtureQueryID(marker, 1)}
	for _, id := range known {
		if err := conn.Exec(clickhouse.Context(ctx, clickhouse.WithQueryID(id)), "SELECT 1"); err != nil {
			t.Fatalf("run the known query: %v", err)
		}
	}
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}

	ids := []string{known[0]}
	for i := 0; i < 2000; i++ {
		ids = append(ids, fmt.Sprintf("%04d", i)+strings.Repeat("q", model.MaxSpanAttributeLength-4))
	}
	ids = append(ids, known[1])

	reader := newCHReader(t, 1)
	defer func() { _ = reader.Close() }()
	enriched, err := reader.FetchQueryLogByQueryIDs(ctx, ids, 1, 0)
	if err != nil {
		t.Fatalf("enrichment lookup of %d IDs: %v", len(ids), err)
	}
	origins, err := reader.FetchQueryOrigins(ctx, ids, 1, 0)
	if err != nil {
		t.Fatalf("origin lookup of %d IDs: %v", len(ids), err)
	}
	for i, id := range known {
		if len(enriched[id]) == 0 || len(origins[id]) == 0 {
			t.Errorf("known ID %d: the enrichment lookup found %d rows and the origin lookup %d, want both to find it", i, len(enriched[id]), len(origins[id]))
		}
	}
}
