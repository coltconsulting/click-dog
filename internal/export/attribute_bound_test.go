package export

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/coltconsulting/click-dog/internal/config"
	"github.com/coltconsulting/click-dog/internal/model"
)

// liveAttributeBoundSpan is a native span carrying, at the lengths ClickHouse
// records them, the attributes a client controls, and what every exporter
// must send for each under the given max_query_length. A key missing from
// want must not be exported.
func liveAttributeBoundSpan(maxQueryLength int) (model.OpenTelemetrySpan, map[string]string) {
	const limit = model.MaxSpanAttributeLength
	x := func(ch string, n int) string { return strings.Repeat(ch, n) }
	statement := "SELECT " + x("s", 3*limit)
	wantStatement := statement
	if maxQueryLength > 0 {
		wantStatement = statement[:maxQueryLength] + "..."
	}
	longKey := x("k", model.MaxSpanAttributeKeyLength+1)
	keyAtLimit := x("k", model.MaxSpanAttributeKeyLength)

	in := map[string]string{
		// As long as ClickHouse records a tracestate header.
		"clickhouse.tracestate":          x("t", 131072),
		"clickhouse.setting.log_comment": x("c", 50000),
		"log_comment.note":               x("n", limit+1),
		"clickhouse.query_id":            x("q", limit+utf8Max),
		"at.the.limit":                   x("a", limit),
		"kept.whole":                     "  padded, short, and not trimmed\n",
		"crossing":                       x("b", limit-1) + "€tail",
		"invalid":                        x("\xff", limit+10),
		"empty":                          "",
		longKey:                          "dropped",
		keyAtLimit:                       "kept",
		// SQL text keeps the exporter's max_query_length on every attribute
		// that carries it, and the user agent its own limit.
		model.StatementAttribute:                " " + statement + " ",
		model.RemoteStatementAttribute:          statement,
		model.NormalizedStatementAttribute:      statement,
		model.EnrichedNormalizedQueryAttribute:  statement,
		liveSpanUserAgentKey:                    x("u", limit),
		"query_log.read_rows":                   "42",
		"http.referer":                          "http://example.invalid/?" + x("r", 131072),
		"clickhouse.setting.custom_long_string": x("v", 2*limit),
	}
	want := map[string]string{
		"clickhouse.tracestate":                 x("t", limit) + "...",
		"clickhouse.setting.log_comment":        x("c", limit) + "...",
		"log_comment.note":                      x("n", limit) + "...",
		"clickhouse.query_id":                   x("q", limit) + "...",
		"at.the.limit":                          x("a", limit),
		"kept.whole":                            "  padded, short, and not trimmed\n",
		"crossing":                              x("b", limit-1) + "...",
		"empty":                                 "",
		keyAtLimit:                              "kept",
		model.StatementAttribute:                wantStatement,
		model.RemoteStatementAttribute:          wantStatement,
		model.NormalizedStatementAttribute:      wantStatement,
		model.EnrichedNormalizedQueryAttribute:  wantStatement,
		liveSpanUserAgentKey:                    x("u", model.MaxHTTPUserAgentLength) + "...",
		"http.referer":                          ("http://example.invalid/?" + x("r", limit))[:limit] + "...",
		"clickhouse.setting.custom_long_string": x("v", limit) + "...",
		// Cut before the exporter repairs it: each invalid byte becomes a
		// three-byte U+FFFD.
		"invalid": x("�", limit) + "...",
	}
	span := model.OpenTelemetrySpan{
		SpanID:        42,
		TraceID:       testTraceID,
		OperationName: "query",
		StartTimeUs:   1_000_000,
		FinishTimeUs:  2_000_000,
		Attributes:    in,
		// Set by Click-Dog from query_log, never by a span's client.
		StringSliceAttributes: map[string][]string{"query_log.tables": {x("d", limit) + ".events", "default.other"}},
	}
	return span, want
}

const utf8Max = 4

// checkBoundedAttributes compares the string attributes one exporter sent
// with want.
func checkBoundedAttributes(t *testing.T, got, want map[string]string) {
	t.Helper()
	for key, wantValue := range want {
		gotValue, ok := got[key]
		if !ok {
			t.Errorf("%.40s (%d-byte key) was not exported", key, len(key))
			continue
		}
		if gotValue != wantValue {
			t.Errorf("%.40s = %d bytes ending %q, want %d bytes ending %q", key, len(gotValue), tail(gotValue), len(wantValue), tail(wantValue))
		}
	}
	for key := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("%.40s (%d-byte key) was exported", key, len(key))
		}
	}
}

func tail(s string) string { return s[max(0, len(s)-8):] }

func TestExportSpans_LiveAttributeBound(t *testing.T) {
	for _, maxQueryLength := range []int{0, 100, 2 * model.MaxSpanAttributeLength} {
		mock := &mockTraceClient{}
		exp := newTestExporter(mock)
		exp.maxQueryLength = maxQueryLength
		span, want := liveAttributeBoundSpan(maxQueryLength)
		tracestate := span.Attributes["clickhouse.tracestate"]

		if _, err := exp.ExportSpans(context.Background(), []model.OpenTelemetrySpan{span}); err != nil {
			t.Fatalf("ExportSpans returned err: %v", err)
		}

		got := map[string]string{}
		var tables *commonpb.AnyValue
		for _, attr := range firstExportedSpan(t, mock).Attributes {
			switch value := attr.Value.Value.(type) {
			case *commonpb.AnyValue_StringValue:
				// The exporter adds attributes of its own; only the span's
				// are under test.
				if _, fromSpan := span.Attributes[attr.Key]; fromSpan {
					got[attr.Key] = value.StringValue
				}
			case *commonpb.AnyValue_IntValue:
				if attr.Key == "query_log.read_rows" && value.IntValue != 42 {
					t.Errorf("query_log.read_rows = %d, want 42", value.IntValue)
				}
			case *commonpb.AnyValue_ArrayValue:
				if attr.Key == "query_log.tables" {
					tables = attr.Value
				}
			}
		}
		checkBoundedAttributes(t, got, want)
		if tables == nil || len(tables.GetArrayValue().Values[0].GetStringValue()) != model.MaxSpanAttributeLength+len(".events") {
			t.Errorf("query_log.tables = %v, want its values whole", tables)
		}
		if span.Attributes["clickhouse.tracestate"] != tracestate || len(span.Attributes) != 19 {
			t.Error("the exporter changed the span it was given")
		}
	}
}

func TestSplunkHEC_ExportSpans_LiveAttributeBound(t *testing.T) {
	for _, maxQueryLength := range []int{0, 100, 2 * model.MaxSpanAttributeLength} {
		var receivedBody string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			buf, _ := io.ReadAll(r.Body)
			receivedBody = string(buf)
			w.WriteHeader(http.StatusOK)
		}))
		exp, err := NewSplunkHECExporter(config.SplunkHECConfig{Endpoint: server.URL, Token: "test"})
		if err != nil {
			t.Fatalf("NewSplunkHECExporter returned err: %v", err)
		}
		exp.maxQueryLength = maxQueryLength
		span, want := liveAttributeBoundSpan(maxQueryLength)
		tracestate := span.Attributes["clickhouse.tracestate"]

		_, err = exp.ExportSpans(context.Background(), []model.OpenTelemetrySpan{span})
		server.Close()
		if err != nil {
			t.Fatalf("ExportSpans returned err: %v", err)
		}

		var ev struct {
			Event struct {
				Attributes map[string]interface{} `json:"attributes"`
			} `json:"event"`
		}
		if err := json.Unmarshal([]byte(receivedBody), &ev); err != nil {
			t.Fatalf("failed to parse HEC event: %v", err)
		}
		got := map[string]string{}
		for key, value := range ev.Event.Attributes {
			if s, ok := value.(string); ok {
				got[key] = s
			}
		}
		// Splunk HEC sends every string attribute as a string.
		want["query_log.read_rows"] = "42"
		checkBoundedAttributes(t, got, want)
		tables, _ := ev.Event.Attributes["query_log.tables"].([]interface{})
		if len(tables) != 2 || len(tables[0].(string)) != model.MaxSpanAttributeLength+len(".events") {
			t.Errorf("query_log.tables = %v, want its values whole", tables)
		}
		if span.Attributes["clickhouse.tracestate"] != tracestate || len(span.Attributes) != 19 {
			t.Error("the exporter changed the span it was given")
		}
	}
}

// The span read hands TruncateAttribute a byte prefix up to utf8.UTFMax bytes
// past the limit, not the whole value.
func TestTruncateAttribute(t *testing.T) {
	const limit = model.MaxSpanAttributeLength
	x := func(n int) string { return strings.Repeat("x", n) }
	for _, tt := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"short and padded is not trimmed", " a b \n", " a b \n"},
		{"at the limit", x(limit), x(limit)},
		{"one byte over", x(limit + 1), x(limit) + "..."},
		{"the prefix the read hands over", x(limit + utf8Max), x(limit) + "..."},
		{"character ending at the limit kept", x(limit-3) + "€" + "tail", x(limit-3) + "€..."},
		{"character crossing the limit dropped whole", x(limit-1) + "€", x(limit-1) + "..."},
		// The read's cut sits utf8.UTFMax past the limit, so a character it
		// splits starts past the limit too.
		{"character the read cut in two", x(limit+1) + "\U0001F600"[:3], x(limit) + "..."},
		{"invalid bytes count one each", strings.Repeat("\xff", limit+5), strings.Repeat("\xff", limit) + "..."},
		{"whitespace at the cut is kept", x(limit-1) + "  ", x(limit-1) + " ..."},
	} {
		if got := TruncateAttribute(tt.in); got != tt.want {
			t.Errorf("%s: TruncateAttribute = %d bytes ending %q, want %d bytes ending %q", tt.name, len(got), tail(got), len(tt.want), tail(tt.want))
		}
	}
}

func TestBoundLiveSpanAttribute_DropsALongKey(t *testing.T) {
	for _, tt := range []struct {
		key  string
		kept bool
	}{
		{"", true},
		{strings.Repeat("k", model.MaxSpanAttributeKeyLength), true},
		{strings.Repeat("k", model.MaxSpanAttributeKeyLength+1), false},
		// The span read cuts a key this far past the limit.
		{strings.Repeat("k", model.MaxSpanAttributeKeyLength+utf8Max), false},
	} {
		if _, ok := boundLiveSpanAttribute(tt.key, "v", 0); ok != tt.kept {
			t.Errorf("a %d-byte key: kept = %t, want %t", len(tt.key), ok, tt.kept)
		}
	}
}

// Enrichment cuts query_log.normalized_query to monitor.max_query_length and
// appends "...". An exporter with the same limit must not cut inside those
// dots; a smaller limit still cuts.
func TestBoundLiveSpanAttribute_DoesNotCutAnEnrichedQueryTwice(t *testing.T) {
	const limit = 100
	x := func(n int) string { return strings.Repeat("x", n) }
	// A three-byte character crosses the limit, so enrichment keeps one byte
	// less and its result is two bytes over.
	enriched := TruncateQuery(x(limit-1)+"€tail", limit)
	if want := x(limit-1) + "..."; enriched != want {
		t.Fatalf("enrichment cut = %d bytes ending %q, want %d bytes ending in three dots", len(enriched), enriched[len(enriched)-5:], len(want))
	}
	if got, ok := boundLiveSpanAttribute(model.EnrichedNormalizedQueryAttribute, enriched, limit); !ok || got != enriched {
		t.Errorf("an enriched query cut at the exporter's limit was exported as %d bytes ending %q, want it unchanged", len(got), got[len(got)-5:])
	}
	if got, _ := boundLiveSpanAttribute(model.EnrichedNormalizedQueryAttribute, enriched, 10); got != x(10)+"..." {
		t.Errorf("a smaller exporter limit exported %q, want ten bytes and three dots", got)
	}
	// A statement ClickHouse recorded is not cut by enrichment: one that ends
	// in dots just over the limit is cut like any other.
	statement := x(limit-1) + "..."
	if got, _ := boundLiveSpanAttribute(model.StatementAttribute, statement, limit); got != x(limit-1)+"."+"..." {
		t.Errorf("db.statement exported as %q, want it cut at the limit", got[len(got)-6:])
	}
}
