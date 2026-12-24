package export

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/coltconsulting/click-dog/internal/model"
)

// marshalingClient returns a mock client that encodes every request the way
// the gRPC proto codec does, so invalid UTF-8 fails the export as it would on
// the wire.
func marshalingClient() *mockTraceClient {
	return &mockTraceClient{errFunc: func(req *collectorpb.ExportTraceServiceRequest) error {
		_, err := proto.Marshal(req)
		return err
	}}
}

func TestTruncateQuery_NeverSplitsCharacters(t *testing.T) {
	tests := []struct {
		name   string
		query  string
		maxLen int
		want   string
	}{
		{"ascii", "SELECT 1234", 8, "SELECT 1..."},
		{"cut inside two-byte character", "SELECT 'привет'", 13, "SELECT 'пр..."},
		{"cut on character boundary", "SELECT 'привет'", 12, "SELECT 'пр..."},
		{"cut inside four-byte character", "SELECT '🙂🙂'", 10, "SELECT '..."},
		{"under limit", "SELECT 'привет'", 100, "SELECT 'привет'"},
		{"no limit", "SELECT 'привет'", 0, "SELECT 'привет'"},
		{"limit below one character", "привет", 1, "..."},
		// Invalid bytes count as one byte each; repair handles them later.
		{"stray bytes after a character", "a€\x80\x80\x80\x80\x80", 6, "a€\x80\x80..."},
		{"stray byte before the cut", "ab\xffcd", 3, "ab\xff..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TruncateQuery(tt.query, tt.maxLen)
			if got != tt.want {
				t.Fatalf("TruncateQuery(%q, %d) = %q, want %q", tt.query, tt.maxLen, got, tt.want)
			}
			if utf8.ValidString(tt.query) && !utf8.ValidString(got) {
				t.Fatalf("TruncateQuery(%q, %d) = %q, not valid UTF-8", tt.query, tt.maxLen, got)
			}
		})
	}
}

// truncateForward is the plain reference for TruncateQuery: decode from the
// start and stop before the first character that would cross maxLen.
func truncateForward(query string, maxLen int) string {
	query = strings.TrimSpace(query)
	if maxLen <= 0 || len(query) <= maxLen {
		return query
	}
	cut := 0
	for cut < maxLen {
		_, size := utf8.DecodeRuneInString(query[cut:])
		if cut+size > maxLen {
			break
		}
		cut += size
	}
	return query[:cut] + "..."
}

// TestTruncateQuery_MatchesForwardDecoding checks every cut position of
// mixed valid and invalid input against the forward-decoding reference.
func TestTruncateQuery_MatchesForwardDecoding(t *testing.T) {
	inputs := []string{
		"SELECT 'привет' -- 🙂 €",
		"a€\x80\x80\x80\x80\x80b",
		"\x80\x80\x80\x80🙂",
		"ab\xffcd\xe2\x82x\xf0\x9f\x99",
		"\xf0\x9f\x99\x82\x80\xc3\xa9\xc3",
		"\xef\xbf\xbd\xed\xa0\x80z",
	}
	for _, in := range inputs {
		for maxLen := 0; maxLen <= len(in); maxLen++ {
			if got, want := TruncateQuery(in, maxLen), truncateForward(in, maxLen); got != want {
				t.Errorf("TruncateQuery(%q, %d) = %q, want %q", in, maxLen, got, want)
			}
		}
	}
}

func TestRepairSpanUTF8_RepairsEveryStringField(t *testing.T) {
	span := &tracepb.Span{
		Name:       "op\xff",
		TraceState: "k=\xfe",
		Attributes: []*commonpb.KeyValue{
			StringAttr("key\xff", "fine"),
			StringAttr("db.statement", "SELECT '\xc3\x28'"),
			StringSliceAttr("db.tables", []string{"ok", "t\xff\xfe\xfd"}),
			IntAttr("db.read_rows", 1),
			{Key: "nested", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{
				KvlistValue: &commonpb.KeyValueList{Values: []*commonpb.KeyValue{StringAttr("inner", "\x80")}},
			}}},
		},
		Status: &tracepb.Status{Message: "boom\xff"},
		Events: []*tracepb.Span_Event{{Name: "ev\xff", Attributes: []*commonpb.KeyValue{StringAttr("e", "\xff")}}},
		Links:  []*tracepb.Span_Link{{TraceState: "\xff", Attributes: []*commonpb.KeyValue{StringAttr("l", "\xff")}}},
	}

	if got, want := repairSpanUTF8(span), 11; got != want {
		t.Fatalf("repairSpanUTF8 repaired %d values, want %d", got, want)
	}
	if _, err := proto.Marshal(span); err != nil {
		t.Fatalf("proto.Marshal after repair: %v", err)
	}
	if span.Name != "op\uFFFD" {
		t.Fatalf("Name = %q, want %q", span.Name, "op\uFFFD")
	}
	// Each invalid byte becomes one replacement character.
	if got := stringSliceAttrValues(t, span.Attributes, "db.tables"); got[1] != "t\uFFFD\uFFFD\uFFFD" {
		t.Fatalf("db.tables[1] = %q, want %q", got[1], "t\uFFFD\uFFFD\uFFFD")
	}
	if got := stringAttrValue(t, span.Attributes, "key\uFFFD"); got != "fine" {
		t.Fatalf("repaired key holds %q, want %q", got, "fine")
	}
	if again := repairSpanUTF8(span); again != 0 {
		t.Fatalf("second repair changed %d values, want 0", again)
	}
}

func TestExportSpans_RepairsInvalidUTF8(t *testing.T) {
	mock := marshalingClient()
	exp := newTestExporter(mock)
	exp.maxQueryLength = 13

	spans := []model.OpenTelemetrySpan{
		{
			TraceID:       [16]byte{1},
			SpanID:        1,
			OperationName: "query",
			Kind:          "INTERNAL",
			Hostname:      "ch-1",
			Attributes: map[string]string{
				// Valid input that truncation used to split mid-character.
				liveSpanQueryKey: "SELECT 'привет'",
				"exception":      "bad byte \xff",
			},
		},
		{
			TraceID:       [16]byte{1},
			SpanID:        2,
			OperationName: "clean",
			Kind:          "INTERNAL",
		},
	}

	result, err := exp.ExportSpans(context.Background(), spans)
	if err != nil {
		t.Fatalf("ExportSpans: %v", err)
	}
	if result.TotalAccepted != 2 {
		t.Fatalf("TotalAccepted = %d, want 2", result.TotalAccepted)
	}
	if got := result.Sinks[0].RepairedStrings; got != 1 {
		t.Fatalf("RepairedStrings = %d, want 1", got)
	}
	got := mock.calls[0].ResourceSpans[0].ScopeSpans[0].Spans[0]
	requireStringAttr(t, got, "exception", "bad byte \uFFFD")
	requireStringAttr(t, got, liveSpanQueryKey, "SELECT 'пр...")
}

func TestExportQuery_RepairsInvalidUTF8(t *testing.T) {
	mock := marshalingClient()
	exp := newTestExporter(mock)

	result, err := exp.ExportQuery(context.Background(), model.QueryLog{
		QueryID:    "q1",
		EventTime:  time.Unix(1_700_000_000, 0),
		Query:      "INSERT INTO t VALUES ('\xff')",
		ClientName: "client\xfe",
	})
	if err != nil {
		t.Fatalf("ExportQuery: %v", err)
	}
	if got := result.Sinks[0].RepairedStrings; got != 2 {
		t.Fatalf("RepairedStrings = %d, want 2", got)
	}
}

func TestExportSpans_RepairsResourceAttributes(t *testing.T) {
	mock := marshalingClient()
	exp := newTestExporter(mock)
	exp.SetServerVersion("26.10\xff")

	result, err := exp.ExportSpans(context.Background(), []model.OpenTelemetrySpan{{TraceID: [16]byte{1}, SpanID: 1, OperationName: "op"}})
	if err != nil {
		t.Fatalf("ExportSpans: %v", err)
	}
	// Resource repairs are not counted: the Resource is rebuilt per chunk.
	if got := result.Sinks[0].RepairedStrings; got != 0 {
		t.Fatalf("RepairedStrings = %d, want 0", got)
	}
	if got := stringAttrValue(t, mock.calls[0].ResourceSpans[0].Resource.Attributes, "clickhouse.version"); got != "26.10\uFFFD" {
		t.Fatalf("clickhouse.version = %q, want %q", got, "26.10\uFFFD")
	}
}

// TestRepairUTF8_MatchesJSONEncoding pins the OTLP repair to what encoding/json
// produces for Splunk HEC, so the same input reads the same in both backends.
func TestRepairUTF8_MatchesJSONEncoding(t *testing.T) {
	for _, in := range []string{"a\xff\xfe\xfdb", "\xc3\x28", "€\x80", "ok"} {
		got, _ := repairUTF8(in)
		encoded, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var want string
		if err := json.Unmarshal(encoded, &want); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("repairUTF8(%q) = %q, encoding/json gives %q", in, got, want)
		}
	}
}

// TestExportSpans_SizesChunksAfterRepair checks that chunks are sized after
// repair. Each invalid byte grows to three, so two spans that fit one request
// before repair need two after it.
func TestExportSpans_SizesChunksAfterRepair(t *testing.T) {
	mock := &mockTraceClient{errFunc: func(req *collectorpb.ExportTraceServiceRequest) error {
		if size := proto.Size(req); size > grpcMaxBytes {
			t.Errorf("request is %d bytes, over the %d-byte limit", size, grpcMaxBytes)
		}
		_, err := proto.Marshal(req)
		return err
	}}
	exp := newTestExporter(mock)

	// Each value is cut to its bound before repair, so a megabyte of invalid
	// bytes takes many attributes.
	bad := map[string]string{}
	for i := 0; i < 1_000_000/model.MaxSpanAttributeLength; i++ {
		bad[fmt.Sprintf("payload%d", i)] = strings.Repeat("\xff", model.MaxSpanAttributeLength)
	}
	spans := []model.OpenTelemetrySpan{
		{TraceID: [16]byte{1}, SpanID: 1, OperationName: "op", Attributes: bad},
		{TraceID: [16]byte{1}, SpanID: 2, OperationName: "op", Attributes: bad},
	}
	if _, err := exp.ExportSpans(context.Background(), spans); err != nil {
		t.Fatalf("ExportSpans: %v", err)
	}
	if got := len(mock.calls); got != 2 {
		t.Fatalf("export requests = %d, want 2", got)
	}
}

// The reader hands TruncateUserAgent a byte prefix a few bytes past the limit,
// so these inputs are prefixes of longer values, not the values themselves.
func TestTruncateUserAgent(t *testing.T) {
	const limit = model.MaxHTTPUserAgentLength
	x := func(n int) string { return strings.Repeat("x", n) }

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"driver user agent kept whole", "clickhouse-js/1.4.0 (lv:nodejs/v20.11.0; os:linux)", "clickhouse-js/1.4.0 (lv:nodejs/v20.11.0; os:linux)"},
		{"exactly at the limit is not marked", x(limit), x(limit)},
		{"one byte over is cut and marked", x(limit + 1), x(limit) + "..."},
		{"three-byte character crossing the limit is dropped whole", x(limit-1) + "\u20actail", x(limit-1) + "..."},
		{"four-byte character crossing the limit is dropped whole", x(limit-2) + "\U0001F600ab", x(limit-2) + "..."},
		{"character ending exactly at the limit is kept", x(limit-3) + "\u20actail", x(limit-3) + "\u20ac..."},
		{"whitespace at the cut still marks the cut", x(limit) + " tail", x(limit) + "..."},
		{"whitespace run across the cut still marks the cut", x(limit-6) + strings.Repeat(" ", 10), x(limit-6) + "..."},
		{"surrounding whitespace trimmed", "  agent/1.0  ", "agent/1.0"},
		{"whitespace only is empty", "   ", ""},
		{"empty is empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TruncateUserAgent(tt.in)
			if got != tt.want {
				t.Errorf("TruncateUserAgent(%d bytes) = %q (%d bytes), want %q", len(tt.in), got, len(got), tt.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("TruncateUserAgent(%d bytes) is not valid UTF-8: %q", len(tt.in), got)
			}
		})
	}
}
