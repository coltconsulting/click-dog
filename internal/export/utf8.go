package export

import (
	"strings"
	"unicode/utf8"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// OTLP string fields are protobuf `string`s, which must be valid UTF-8. The
// Go protobuf runtime refuses to marshal a message that breaks this rule, so
// one bad byte in one attribute fails the whole gRPC export chunk. ClickHouse
// String columns hold arbitrary bytes (query text, exception messages, client
// names), so the exporter repairs every string before it is sized and sent.

// repairUTF8 returns s with each invalid UTF-8 byte replaced by U+FFFD, and
// whether anything was replaced. Valid input is returned as is. One U+FFFD per
// byte matches encoding/json, so the Splunk HEC exporter shows the same text
// for the same input.
func repairUTF8(s string) (string, bool) {
	if utf8.ValidString(s) {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s) + 2*utf8.UTFMax)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String(), true
}

// repairStringUTF8 repairs *s in place and returns 1 if it changed.
func repairStringUTF8(s *string) int {
	repaired, changed := repairUTF8(*s)
	if !changed {
		return 0
	}
	*s = repaired
	return 1
}

// repairSpanUTF8 repairs every string field of an OTLP span in place and
// returns how many string values it changed.
func repairSpanUTF8(span *tracepb.Span) int {
	if span == nil {
		return 0
	}
	n := repairStringUTF8(&span.Name)
	n += repairStringUTF8(&span.TraceState)
	n += repairKeyValuesUTF8(span.Attributes)
	if span.Status != nil {
		n += repairStringUTF8(&span.Status.Message)
	}
	for _, event := range span.Events {
		if event == nil {
			continue
		}
		n += repairStringUTF8(&event.Name)
		n += repairKeyValuesUTF8(event.Attributes)
	}
	for _, link := range span.Links {
		if link == nil {
			continue
		}
		n += repairStringUTF8(&link.TraceState)
		n += repairKeyValuesUTF8(link.Attributes)
	}
	return n
}

// repairKeyValuesUTF8 repairs attribute keys and values in place and returns
// how many string values it changed.
func repairKeyValuesUTF8(kvs []*commonpb.KeyValue) int {
	n := 0
	for _, kv := range kvs {
		if kv == nil {
			continue
		}
		n += repairStringUTF8(&kv.Key)
		n += repairAnyValueUTF8(kv.Value)
	}
	return n
}

// repairAnyValueUTF8 repairs a string value, or the strings inside an array
// or key-value list, in place and returns how many it changed.
func repairAnyValueUTF8(v *commonpb.AnyValue) int {
	if v == nil {
		return 0
	}
	switch value := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return repairStringUTF8(&value.StringValue)
	case *commonpb.AnyValue_ArrayValue:
		if value.ArrayValue == nil {
			return 0
		}
		n := 0
		for _, item := range value.ArrayValue.Values {
			n += repairAnyValueUTF8(item)
		}
		return n
	case *commonpb.AnyValue_KvlistValue:
		if value.KvlistValue == nil {
			return 0
		}
		return repairKeyValuesUTF8(value.KvlistValue.Values)
	}
	return 0
}
