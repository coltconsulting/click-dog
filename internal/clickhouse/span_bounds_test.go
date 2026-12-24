package clickhouse

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/coltconsulting/click-dog/internal/model"
)

// The SQL cuts are spelled as strings, so nothing but this test ties them to
// the limits they serve.
func TestBoundedSpanAttributeSQL_CutsSitPastTheirLimits(t *testing.T) {
	for _, c := range []struct {
		name, got string
		limit     int
	}{
		{"spanAttributeFetchBytes", spanAttributeFetchBytes, model.MaxSpanAttributeLength},
		{"spanAttributeKeyFetchBytes", spanAttributeKeyFetchBytes, model.MaxSpanAttributeKeyLength},
		{"logCommentSourceFetchBytes", logCommentSourceFetchBytes, model.MaxLogCommentLength},
		{"httpUserAgentFetchBytes", httpUserAgentFetchBytes, model.MaxHTTPUserAgentLength},
	} {
		if want := strconv.Itoa(c.limit + utf8.UTFMax); c.got != want {
			t.Errorf("%s = %s, want %s: a character crossing the limit must arrive whole, and a value over the limit must arrive longer than it", c.name, c.got, want)
		}
	}

	// The whole expression is pinned: which keys get which cut is otherwise
	// checked only against a real server, in the integration suite.
	const want = `mapApply((k, v) -> (left(k, 260),
					if(k IN ('db.statement', 'clickhouse.query', 'db.normalized_query'), v, left(v, multiIf(
						k = 'http.user.agent', 260,
						endsWith(k, 'log_comment') OR multiSearchAnyCaseInsensitive(k, ['url', 'uri', 'referer', 'referrer', 'target', 'query_string', 'http.query']), 65540,
						4100)))), attribute)`
	if boundedSpanAttributeSQL != want {
		t.Errorf("boundedSpanAttributeSQL =\n%s\nwant\n%s", boundedSpanAttributeSQL, want)
	}
	// The keys read whole are the statement attributes a span log row can
	// carry; query_log.normalized_query is added after the read.
	for _, key := range []string{model.StatementAttribute, model.RemoteStatementAttribute, model.NormalizedStatementAttribute} {
		if !model.IsStatementAttribute(key) {
			t.Errorf("%s is read whole but the exporters do not cut it to max_query_length", key)
		}
	}
	for name, sql := range map[string]string{"spanSelectSQL": spanSelectSQL, "spanPageSelectSQL": spanPageSelectSQL} {
		if !strings.Contains(sql, boundedSpanAttributeSQL+" AS bounded_attribute") {
			t.Errorf("%s does not read the bounded attribute map:\n%s", name, sql)
		}
	}
	if !strings.Contains(traceNodesSelectSQL, "left(attribute['clickhouse.query_id'], 4100) AS query_id") {
		t.Errorf("the trace-node read does not cut the query ID:\n%s", traceNodesSelectSQL)
	}
}

func TestBuildSpanPageSQL_ClusterReadsTheKeysOnce(t *testing.T) {
	local := buildSpanPageSQL("system.opentelemetry_span_log", false)
	if !strings.Contains(local, "(finish_time_us, trace_id, span_id) IN (") || strings.Contains(local, "GLOBAL") {
		t.Errorf("single-node span page:\n%s", local)
	}
	// A plain IN would run the cluster() subquery on every shard.
	spanLog := buildTableRef("system.opentelemetry_span_log", "prod", true)
	cluster := buildSpanPageSQL(spanLog, true)
	if !strings.Contains(cluster, "(finish_time_us, trace_id, span_id) GLOBAL IN (") {
		t.Errorf("cluster span page does not use GLOBAL IN:\n%s", cluster)
	}
	for _, sql := range []string{local, cluster} {
		if strings.Contains(sql, "{") {
			t.Errorf("span page keeps a placeholder:\n%s", sql)
		}
	}
	if got := strings.Count(cluster, "cluster('prod', system.opentelemetry_span_log)"); got != 2 {
		t.Errorf("cluster span page reads the span log %d times, want the rows and the keys", got)
	}
}

func TestQueryIDLists(t *testing.T) {
	atLimit := strings.Repeat("a", model.MaxSpanAttributeLength)
	cut := strings.Repeat("b", model.MaxSpanAttributeLength+utf8.UTFMax)

	got := queryIDLists([]string{"q1", cut, atLimit, cut, "q2"})
	if len(got) != 1 || strings.Join(got[0], ",") != strings.Join([]string{"q1", atLimit, "q2"}, ",") {
		t.Errorf("lists = %d, want one of q1, the ID at the limit, and q2", len(got))
	}
	for _, none := range [][]string{nil, {}, {cut}} {
		if got := queryIDLists(none); len(got) != 0 {
			t.Errorf("%d IDs to leave out made %d lists, want none", len(none), len(got))
		}
	}

	// Together these are a little over four times what one lookup sends. Each
	// ID is in one list, in order, so no query loses its row to another's ID.
	crowd := []string{"generated-1"}
	for len(crowd) < 2+4*maxQueryIDListBytes/model.MaxSpanAttributeLength {
		crowd = append(crowd, atLimit)
	}
	crowd = append(crowd, "generated-2")
	lists := queryIDLists(crowd)
	if len(lists) != 5 {
		t.Errorf("made %d lists, want 5", len(lists))
	}
	var sent []string
	for i, list := range lists {
		size := 0
		for _, id := range list {
			size += len(id)
		}
		if size > maxQueryIDListBytes {
			t.Errorf("list %d holds %d bytes of IDs, over %d", i, size, maxQueryIDListBytes)
		}
		sent = append(sent, list...)
	}
	if !slices.Equal(sent, crowd) {
		t.Errorf("the lists hold %d IDs, want all %d in order", len(sent), len(crowd))
	}
}

// The lookups must leave out a cut ID: nothing else ties queryIDLists to
// the two queries that take a client's query ID.
func TestQueryLogLookups_LeaveOutCutQueryIDs(t *testing.T) {
	cut := strings.Repeat("b", model.MaxSpanAttributeLength+utf8.UTFMax)
	sent := func(t *testing.T, conn *fakeConn) []string {
		t.Helper()
		if conn.queryCalls != 1 {
			t.Fatalf("issued %d queries, want one lookup", conn.queryCalls)
		}
		for _, arg := range conn.lastArgs {
			if ids, ok := arg.([]string); ok {
				return ids
			}
		}
		t.Fatalf("the lookup bound no ID list: %v", conn.lastArgs)
		return nil
	}

	t.Run("enrichment", func(t *testing.T) {
		conn := &fakeConn{rows: newFakeRows()}
		reader := &ClickHouseReader{conn: conn, queryTimeout: time.Second}
		if _, err := reader.FetchQueryLogByQueryIDs(context.Background(), []string{"q1", cut, "q2"}, 1, 0); err != nil {
			t.Fatalf("FetchQueryLogByQueryIDs: %v", err)
		}
		if got := sent(t, conn); strings.Join(got, ",") != "q1,q2" {
			t.Errorf("enrichment looked up %d IDs, want q1 and q2", len(got))
		}
	})
	t.Run("origins", func(t *testing.T) {
		conn := &fakeConn{rows: newFakeRows()}
		reader := &ClickHouseReader{conn: conn, queryTimeout: time.Second}
		if _, err := reader.FetchQueryOrigins(context.Background(), []string{"q1", cut, "q2"}, 1, 0); err != nil {
			t.Fatalf("FetchQueryOrigins: %v", err)
		}
		if got := sent(t, conn); strings.Join(got, ",") != "q1,q2" {
			t.Errorf("the origin lookup sent %d IDs, want q1 and q2", len(got))
		}
	})
}

// heavySpanBytes is what spanRowBytes counts for a fake row with a statement
// of n bytes.
func heavySpanBytes(n int) int {
	return spanRowOverheadBytes + len("host-a") + len("SELECT") + len("internal") + len("db.statement") + n
}

func (l *liveSpanLog) addHeavy(trace uuid.UUID, span, finish uint64, statement int) {
	l.rows = append(l.rows, liveSpanRow{trace: trace, span: span, start: finish - 1000, finish: finish, statement: statement})
}

// fetchBytes is what the fetch budget counts for spans.
func fetchBytes(spans []model.OpenTelemetrySpan) int {
	n := 0
	for i := range spans {
		n += spanRowBytes(&spans[i])
	}
	return n
}

// TestFetchLiveSpans_ReadsAPageOverTheBudgetInParts covers a page whose spans
// together exceed what one fetch holds: statements arrive whole, so the SQL
// cut does not bound them. Every span is delivered once, in order, no fetch
// holds more than the budget, and each fetch spends most of it.
func TestFetchLiveSpans_ReadsAPageOverTheBudgetInParts(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	const budget, rowBytes, rows = 10_000, 1000, 25
	reader.fetchByteBudget = budget
	big := testTraceID(1)
	var want []spanIdentity
	for span := uint64(1); span <= rows; span++ {
		log.addHeavy(big, span, seconds(5)+span, rowBytes-heavySpanBytes(0))
		want = append(want, spanIdentity{big, span})
	}
	log.nowUs = seconds(25) // past the settle for every row

	var got []spanIdentity
	var perFetch []int
	for len(got) < rows && len(perFetch) < 10 {
		spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
		if err != nil {
			t.Fatalf("FetchLiveSpans: %v", err)
		}
		if n := fetchBytes(spans); n > budget {
			t.Fatalf("fetch %d holds %d bytes, want at most the %d-byte budget", len(perFetch)+1, n, budget)
		}
		got = append(got, identities(spans)...)
		perFetch = append(perFetch, len(spans))
		reader.CommitLiveSpans()
	}
	if !equalIdentities(got, want) {
		t.Fatalf("delivered %v, want each span once in finish order", got)
	}
	// Each fetch reads on until less than an eighth of its budget is left,
	// so a fetch with spans still to read holds nine of the ten that fit.
	if want := []int{9, 9, 7}; !equalInts(perFetch, want) {
		t.Errorf("spans per fetch = %v, want %v", perFetch, want)
	}
	// Only the first read runs over the budget: it asks for the cap, and the
	// later ones for what the weight of the last read says will fit.
	if want := []int{100, 5, 3, 1, 7, 2, 7, 2}; !equalInts(log.spanLimits, want) {
		t.Errorf("span page limits = %v, want %v", log.spanLimits, want)
	}
}

// A page read in parts must not stay slow once its heavy spans are behind
// it: the next read is sized from the lighter spans, in the same fetch.
func TestFetchLiveSpans_ReadsOnOnceThePageIsLightAgain(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	const budget = 10_000
	reader.fetchByteBudget = budget
	trace := testTraceID(1)
	for span := uint64(1); span <= 12; span++ {
		log.addHeavy(trace, span, seconds(5)+span, 1000-heavySpanBytes(0))
	}
	for span := uint64(13); span <= 40; span++ {
		log.add(trace, span, seconds(5)+span, 0)
	}
	log.nowUs = seconds(25)

	var perFetch []int
	delivered := 0
	for delivered < 40 && len(perFetch) < 10 {
		spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
		if err != nil {
			t.Fatalf("FetchLiveSpans: %v", err)
		}
		if n := fetchBytes(spans); n > budget {
			t.Fatalf("fetch %d holds %d bytes, want at most the %d-byte budget", len(perFetch)+1, n, budget)
		}
		delivered += len(spans)
		perFetch = append(perFetch, len(spans))
		reader.CommitLiveSpans()
	}
	// The first fetch holds nine heavy spans; the second reads the other
	// three and all 28 light ones.
	if want := []int{9, 31}; !equalInts(perFetch, want) {
		t.Errorf("spans per fetch = %v, want %v", perFetch, want)
	}
}

// One span larger than the whole budget is still read: nothing smaller than
// a span can be asked for, and skipping it would lose it. It is read alone,
// so no fetch holds it on top of other spans.
func TestFetchLiveSpans_ReadsASpanLargerThanTheBudgetAlone(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	reader.fetchByteBudget = 10_000
	trace := testTraceID(1)
	log.add(trace, 1, seconds(5)+1, 0)
	log.addHeavy(trace, 2, seconds(5)+2, 50_000)
	log.add(trace, 3, seconds(5)+3, 0)
	log.nowUs = seconds(25)

	var fetches [][]spanIdentity
	for i := 0; i < 5 && len(fetches) < 3; i++ {
		spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
		if err != nil {
			t.Fatalf("FetchLiveSpans: %v", err)
		}
		fetches = append(fetches, identities(spans))
		reader.CommitLiveSpans()
	}
	for i, want := range [][]spanIdentity{{{trace, 1}}, {{trace, 2}}, {{trace, 3}}} {
		if !equalIdentities(fetches[i], want) {
			t.Fatalf("fetch %d delivered %v, want %v: the oversized span is read alone", i+1, fetches[i], want)
		}
	}
}

// Inflow below the budget must be read in full once a burst has passed. A
// fetch that stopped at three quarters of its budget never drained a burst
// while inflow stayed above that.
func TestFetchLiveSpans_DrainsABurstWhileInflowStaysBelowTheBudget(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	const budget, rowBytes = 100_000, 1000
	const burst, perCycle, cycles = 300, 80, 60 // 80 spans a cycle is 80% of the budget
	reader.fetchByteBudget = budget
	interval := uint64(30 * time.Second / time.Microsecond)
	lookback := 10 * time.Minute

	delivered := map[spanIdentity]int{}
	written := 0
	write := func(cycle uint64, n int) {
		trace := testTraceID(cycle + 1)
		for i := 0; i < n; i++ {
			// Spread over the cycle, a minute behind the fetch that follows.
			finish := cycle*interval + uint64(i)*interval/uint64(n) + 1
			log.addHeavy(trace, uint64(written+1), finish, rowBytes-heavySpanBytes(0))
			written++
		}
	}
	write(0, burst)
	behindAt := -1
	for cycle := uint64(1); cycle <= cycles; cycle++ {
		write(cycle, perCycle)
		log.nowUs = (cycle+2)*interval + seconds(15)
		spans, err := reader.FetchLiveSpans(context.Background(), 1, lookback, 5000, FetchOpts{})
		if err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
		if n := fetchBytes(spans); n > budget {
			t.Fatalf("cycle %d holds %d bytes, want at most the %d-byte budget", cycle, n, budget)
		}
		for _, id := range identities(spans) {
			delivered[id]++
		}
		reader.CommitLiveSpans()
		// Everything written a cycle ago has settled: a walk that keeps up
		// has delivered it.
		if len(delivered) < written-perCycle {
			behindAt = int(cycle)
		}
	}
	if len(delivered) != written {
		t.Fatalf("delivered %d of %d spans", len(delivered), written)
	}
	// 300 spans of backlog drain at seven or more a cycle.
	if behindAt > 45 {
		t.Errorf("the walk was still behind at cycle %d of %d", behindAt, cycles)
	}
}

// ClickHouse refuses a page when a granule's spans are too wide to hold at
// once, before any cut applies, and a smaller page does not help. The whole
// page is read again fewer rows at a time until it is returned, and the next
// page starts one step wider.
func TestFetchLiveSpans_ReadsAPageClickHouseRefusesAFewRowsAtATime(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	log.refuseBlocksOver = 8
	first, second := testTraceID(1), testTraceID(2)
	var want []spanIdentity
	for span := uint64(1); span <= 30; span++ {
		log.add(first, span, seconds(5)+span, 0)
		want = append(want, spanIdentity{first, span})
	}
	log.nowUs = seconds(25)

	spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
	if err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	if !equalIdentities(identities(spans), want) {
		t.Fatalf("delivered %v, want each span once in finish order", identities(spans))
	}
	// The read with no block size and the one at 64 rows are refused.
	if want := []int{0, 64, 8}; !equalInts(log.spanBlocks, want) {
		t.Errorf("span page block sizes = %v, want %v", log.spanBlocks, want)
	}
	// The page is not made smaller: every read asks for the cap.
	if want := []int{100, 100, 100}; !equalInts(log.spanLimits, want) {
		t.Errorf("span page limits = %v, want %v", log.spanLimits, want)
	}
	reader.CommitLiveSpans()

	// The next page starts one step wider, so the block size does not
	// outlast the wide spans.
	for span := uint64(31); span <= 40; span++ {
		log.add(second, span, seconds(30)+span, 0)
	}
	log.nowUs = seconds(50)
	log.spanBlocks = nil
	spans, err = reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
	if err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	if len(spans) < 10 || len(log.spanBlocks) == 0 || log.spanBlocks[0] != 64 {
		t.Errorf("the next page delivered %d spans with block sizes %v, want its first read at 64 rows", len(spans), log.spanBlocks)
	}
}

// A block size learned from wide spans is dropped once pages are read at 64
// rows again: the page after that is read with no block size.
func TestFetchLiveSpans_ReadsWithNoBlockSizeOnceWideSpansPass(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	log.refuseBlocksOver = 64
	log.add(testTraceID(1), 1, seconds(5), 0)
	log.nowUs = seconds(25)
	if _, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{}); err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	reader.CommitLiveSpans()

	log.refuseBlocksOver = 0
	log.add(testTraceID(2), 2, seconds(30), 0)
	log.nowUs = seconds(50)
	log.spanBlocks = nil
	spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
	if err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	if len(spans) == 0 || len(log.spanBlocks) == 0 || log.spanBlocks[0] != 0 {
		t.Errorf("the next page delivered %d spans with block sizes %v, want its first read with no block size", len(spans), log.spanBlocks)
	}
}

// A row ClickHouse will not read alone cannot be read in a smaller part: the
// fetch fails with ClickHouse's error instead of skipping the span.
func TestFetchLiveSpans_FailsOnASpanClickHouseRefusesOneRowAtATime(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	trace := testTraceID(1)
	log.add(trace, 1, seconds(5)+1, 0)
	log.nowUs = seconds(25)
	log.refuseAll = true

	_, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
	if !isMemoryLimitExceeded(err) {
		t.Fatalf("FetchLiveSpans = %v, want ClickHouse's memory error", err)
	}
	if want := []int{0, 64, 8, 1}; !equalInts(log.spanBlocks, want) {
		t.Errorf("span page block sizes = %v, want %v", log.spanBlocks, want)
	}
}

// A narrow read turns off the query condition cache, which a server from
// before it does not know. The reader reads without the setting, and does not
// send it again.
func TestFetchLiveSpans_NarrowReadDropsASettingTheServerDoesNotKnow(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	log.refuseBlocksOver = 64
	log.noConditionCache = true
	trace := testTraceID(1)
	log.add(trace, 1, seconds(5)+1, 0)
	log.nowUs = seconds(25)

	spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{})
	if err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("delivered %d spans, want 1", len(spans))
	}
	// Refused for memory, refused for the setting, then read without it.
	if want := []int{0, 64, 64}; !equalInts(log.spanBlocks, want) {
		t.Errorf("span page block sizes = %v, want %v", log.spanBlocks, want)
	}
	reader.CommitLiveSpans()

	log.add(testTraceID(2), 2, seconds(30), 0)
	log.nowUs = seconds(50)
	log.spanBlocks = nil
	if _, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 100, FetchOpts{}); err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	// The next page is read narrow again, and no read names the setting.
	if len(log.spanBlocks) < 2 || log.spanBlocks[1] != 64 || log.settingRefusals != 1 {
		t.Errorf("the next page was read at block sizes %v with %d reads refused for the setting, want a narrow read and 1", log.spanBlocks, log.settingRefusals)
	}
}

// A narrow read keeps the key subquery at the default block size, turns off
// PREWHERE and the query condition cache, and sets the block size the outer
// read takes.
func TestQuerySpanPage_NarrowReadSettings(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	trace := testTraceID(1)
	log.add(trace, 1, seconds(5)+1, 0)
	log.nowUs = seconds(25)
	conn := &captureConn{fakeConn: &fakeConn{}}
	conn.rowsFn = func(query string) (driver.Rows, error) {
		return log.Query(context.Background(), query, conn.queries[len(conn.queries)-1]...)
	}
	reader.conn = conn

	sel := newSpanSelection(1, time.Minute, FetchOpts{})
	if _, _, err := reader.querySpanPage(context.Background(), sel, []uuid.UUID{trace}, 0, nil, true, 10, 8, 1<<20, true); err != nil {
		t.Fatalf("querySpanPage: %v", err)
	}
	const want = "LIMIT ? SETTINGS max_block_size = 65409) SETTINGS max_threads = 1, max_block_size = 8, optimize_move_to_prewhere = 0, use_query_condition_cache = 0"
	if got := conn.sqls[len(conn.sqls)-1]; !strings.HasSuffix(got, want) {
		t.Errorf("narrow span read ends\n%s\nwant it to end\n%s", got[max(0, len(got)-len(want)-40):], want)
	}
}

// Rows that share a key all come back with it, past the limit the key
// subquery applied. The page is cut to the limit, so no fetch exceeds the cap.
func TestFetchLiveSpans_RowsSharingAKeyDoNotExceedTheCap(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	trace := testTraceID(1)
	log.add(trace, 1, seconds(5), 0)
	log.add(trace, 1, seconds(5), 0) // the same key twice
	log.add(trace, 2, seconds(5)+1, 0)
	log.nowUs = seconds(25)

	spans, err := reader.FetchLiveSpans(context.Background(), 1, time.Minute, 1, FetchOpts{})
	if err != nil {
		t.Fatalf("FetchLiveSpans: %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("a cap of one span returned %d", len(spans))
	}
}

// The one-shot read keeps no position, so a page over the budget returns its
// newest spans that fit.
func TestFetchOpenTelemetrySpansWithOpts_PageOverTheBudgetReturnsTheNewestThatFit(t *testing.T) {
	log, reader := newLiveSpanLog(t)
	reader.fetchByteBudget = 10_000
	trace := testTraceID(1)
	for span := uint64(1); span <= 25; span++ {
		log.addHeavy(trace, span, seconds(5)+span, 1000-heavySpanBytes(0))
	}
	log.nowUs = seconds(25)

	spans, err := reader.FetchOpenTelemetrySpansWithOpts(context.Background(), 1, time.Minute, 100, FetchOpts{})
	if err != nil {
		t.Fatalf("FetchOpenTelemetrySpansWithOpts: %v", err)
	}
	want := []spanIdentity{{trace, 25}, {trace, 24}, {trace, 23}, {trace, 22}, {trace, 21}}
	if !equalIdentities(identities(spans), want) {
		t.Fatalf("spans = %v, want the newest five, newest first", identities(spans))
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
