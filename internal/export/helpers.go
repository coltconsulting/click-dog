package export

import (
	"strings"
	"unicode/utf8"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/coltconsulting/click-dog/internal/model"
)

const (
	liveSpanSourceKey     = "click_dog.source"
	liveSpanDefaultSource = "span_log"
	liveSpanQueryKey      = model.StatementAttribute
	// liveSpanUserAgentKey is where ClickHouse records the whole User-Agent
	// header of an HTTP request, on the query's HTTPHandler span.
	liveSpanUserAgentKey = "http.user.agent"
)

func liveSpanSource(attributes map[string]string) string {
	if source, ok := attributes[liveSpanSourceKey]; ok {
		return source
	}
	return liveSpanDefaultSource
}

// boundLiveSpanAttribute returns the exported form of one string attribute of
// a native span, or false when the attribute is not exported. SQL text is cut
// to the exporter's max_query_length, the user agent to
// model.MaxHTTPUserAgentLength, and every other value to
// model.MaxSpanAttributeLength: a client sets most of them, at any length. An
// attribute whose key is longer than model.MaxSpanAttributeKeyLength is
// dropped. Every exporter of native spans calls it, so a bound added here
// holds on all of them.
func boundLiveSpanAttribute(key, value string, maxQueryLength int) (string, bool) {
	if len(key) > model.MaxSpanAttributeKeyLength {
		return "", false
	}
	switch {
	case key == model.EnrichedNormalizedQueryAttribute && cutByEnrichment(value, maxQueryLength):
		return value, true
	case model.IsStatementAttribute(key):
		return TruncateQuery(value, maxQueryLength), true
	case key == liveSpanUserAgentKey:
		return TruncateUserAgent(value), true
	}
	return TruncateAttribute(value), true
}

// cutByEnrichment reports a normalized query that enrichment already cut to a
// limit no larger than this exporter's. Enrichment appends "..." after its
// cut, so the value is up to three bytes over that limit, and a second cut at
// maxQueryLength would land inside the dots and export four of them.
func cutByEnrichment(value string, maxQueryLength int) bool {
	return maxQueryLength > 0 && len(value) > maxQueryLength && len(value) <= maxQueryLength+len("...") && strings.HasSuffix(value, "...")
}

// liveSpanAttributesForHEC returns the nested attributes serialized by Splunk
// HEC: string attributes as strings and string-array attributes as JSON arrays.
// An array replaces a string attribute of the same name, as in the OTLP exporter.
// The effective source is promoted to click_dog_source on the event, so it is
// omitted here to avoid two representations that can disagree. Copying also lets
// the exporter bound each value without mutating the span shared by other
// exporters in a MultiExporter fan-out.
func liveSpanAttributesForHEC(span model.OpenTelemetrySpan, maxQueryLength int) map[string]interface{} {
	if span.Attributes == nil && span.StringSliceAttributes == nil {
		return nil
	}

	exported := make(map[string]interface{}, len(span.Attributes)+len(span.StringSliceAttributes))
	for key, value := range span.Attributes {
		if key == liveSpanSourceKey {
			continue
		}
		if bounded, ok := boundLiveSpanAttribute(key, value, maxQueryLength); ok {
			exported[key] = bounded
		}
	}
	for key, values := range span.StringSliceAttributes {
		if key == liveSpanSourceKey {
			continue
		}
		exported[key] = values
	}
	return exported
}

// TruncateUserAgent bounds a client-supplied HTTP user agent to
// model.MaxHTTPUserAgentLength bytes of whole UTF-8 characters and appends
// "..." when it cut anything. The length is judged before trimming: the
// query_log reader hands over only a prefix, so a prefix that ends in
// whitespace at the limit is still a cut value and must say so. The span
// read hands over a native span's http.user.agent the same way, and it takes
// the same cut, so the two attributes of one query agree.
func TruncateUserAgent(userAgent string) string {
	if len(userAgent) <= model.MaxHTTPUserAgentLength {
		return strings.TrimSpace(userAgent)
	}
	return strings.TrimSpace(userAgent[:characterCut(userAgent, model.MaxHTTPUserAgentLength)]) + "..."
}

// TruncateAttribute bounds a span attribute that has no bound of its own to
// model.MaxSpanAttributeLength bytes of whole UTF-8 characters and appends
// "..." when it cut anything. A value within the limit is returned as it is,
// whitespace included.
func TruncateAttribute(value string) string {
	if len(value) <= model.MaxSpanAttributeLength {
		return value
	}
	return value[:characterCut(value, model.MaxSpanAttributeLength)] + "..."
}

// TruncateQuery trims whitespace and truncates the query to at most maxLen
// bytes, then appends "...". It keeps whole UTF-8 characters only, so the cut
// never splits a multibyte character; invalid bytes count as one byte each and
// are left for the exporter's UTF-8 repair. If maxLen <= 0, no truncation is
// applied.
func TruncateQuery(query string, maxLen int) string {
	query = strings.TrimSpace(query)
	if maxLen <= 0 || len(query) <= maxLen {
		return query
	}
	return query[:characterCut(query, maxLen)] + "..."
}

// characterCut returns the largest cut <= maxLen that does not split a valid
// UTF-8 character of s, where len(s) > maxLen. Only a valid character can
// cross the cut, and its lead byte is at most utf8.UTFMax-1 bytes before it,
// so the search looks back no further than that.
func characterCut(s string, maxLen int) int {
	if utf8.RuneStart(s[maxLen]) {
		return maxLen
	}
	for start := maxLen - 1; start >= 0 && start > maxLen-utf8.UTFMax; start-- {
		if !utf8.RuneStart(s[start]) {
			continue
		}
		r, size := utf8.DecodeRuneInString(s[start:])
		if (r != utf8.RuneError || size != 1) && start+size > maxLen {
			return start
		}
		break
	}
	return maxLen
}

// Attribute helpers

func StringAttr(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   key,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}},
	}
}

func IntAttr(key string, value int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   key,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: value}},
	}
}

func BoolAttr(key string, value bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   key,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: value}},
	}
}

func StringSliceAttr(key string, values []string) *commonpb.KeyValue {
	vals := make([]*commonpb.AnyValue, len(values))
	for i, v := range values {
		vals[i] = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}
	}
	return &commonpb.KeyValue{
		Key: key,
		Value: &commonpb.AnyValue{
			Value: &commonpb.AnyValue_ArrayValue{
				ArrayValue: &commonpb.ArrayValue{Values: vals},
			},
		},
	}
}
