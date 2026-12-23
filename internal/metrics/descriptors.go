package metrics

import (
	"fmt"
	"strings"
)

// MetricKind is the canonical instrument kind for a click-dog self-metric.
type MetricKind string

const (
	MetricKindCounter MetricKind = "counter"
	MetricKindGauge   MetricKind = "gauge"
)

// MetricValueType is the OTLP number representation used by a descriptor.
type MetricValueType string

const (
	MetricValueTypeInt64   MetricValueType = "int64"
	MetricValueTypeFloat64 MetricValueType = "float64"
)

// MetricDescriptor defines one canonical click-dog self-metric. The Key is the
// stable snake_case name without the click_dog prefix or Prometheus _total
// suffix.
type MetricDescriptor struct {
	Key       string
	Kind      MetricKind
	ValueType MetricValueType
	Unit      string
	Labels    []string
	Help      string
}

const (
	MetricSpansExported                = "spans_exported"
	MetricSpansFiltered                = "spans_filtered"
	MetricRemoteWorkSpansWithheld      = "remote_work_spans_withheld"
	MetricSpansDuplicates              = "spans_duplicates"
	MetricExportAttempts               = "export_attempts"
	MetricExportAccepted               = "export_accepted"
	MetricExportErrors                 = "export_errors"
	MetricExportRepairedStrings        = "export_repaired_strings"
	MetricCycleResults                 = "cycle_results"
	MetricCircuitBreakerState          = "circuit_breaker_state"
	MetricLeader                       = "leader"
	MetricTopologyWarning              = "topology_warning"
	MetricBackoffIntervalSeconds       = "backoff_interval_seconds"
	MetricLastSuccessTimestampSeconds  = "last_success_timestamp_seconds"
	MetricUptimeSeconds                = "uptime_seconds"
	MetricLastCycleDurationSeconds     = "last_cycle_duration_seconds"
	MetricLastCycleExportedSpans       = "last_cycle_exported_spans"
	MetricLastCycleFilteredSpans       = "last_cycle_filtered_spans"
	MetricLastCycleDuplicateSpans      = "last_cycle_duplicate_spans"
	MetricSpanLogLastPollTimestamp     = "span_log_last_poll_timestamp_seconds"
	MetricSpanLogNewestRowAgeSeconds   = "span_log_newest_row_age_seconds"
	MetricSpanLogRowsLastCycle         = "span_log_rows_last_cycle"
	MetricQueryLogEnrichmentAttempts   = "query_log_enrichment_attempts"
	MetricQueryLogEnrichmentSuccesses  = "query_log_enrichment_successes"
	MetricQueryLogEnrichmentFailures   = "query_log_enrichment_failures"
	MetricQueryLogEnrichmentMatchRatio = "query_log_enrichment_match_ratio"
	MetricSpansWithQueryIDRatio        = "spans_with_query_id_ratio"
	MetricNormalizedQuerySupported     = "normalized_query_supported"
	MetricQueryOperationSupported      = "query_operation_supported"
)

var metricDescriptors = []MetricDescriptor{
	{Key: MetricSpansExported, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Help: "Total spans exported to backends."},
	{Key: MetricSpansFiltered, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Help: "Total spans filtered out."},
	{Key: MetricRemoteWorkSpansWithheld, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Labels: []string{"reason"}, Help: "Total spans withheld because blacklist_queries or blacklist_users could not check their query. Reasons: remote_work (the span runs under remote work) | no_query_row (its query has no query_log row of its own). Also counted in spans_filtered. A span withheld in two cycles counts twice."},
	{Key: MetricSpansDuplicates, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Help: "Total duplicate spans skipped."},
	{Key: MetricExportAttempts, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Labels: []string{"sink"}, Help: "Total export items submitted by sink, including retries."},
	{Key: MetricExportAccepted, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Labels: []string{"sink"}, Help: "Total export items accepted by sink."},
	{Key: MetricExportErrors, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Labels: []string{"sink"}, Help: "Total export attempts that returned an error by sink."},
	{Key: MetricExportRepairedStrings, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Labels: []string{"sink"}, Help: "Total span string values with invalid UTF-8 that a sink repaired for export, by sink, including retries. Resource attributes are repaired but not counted. Only the OTLP exporter reports repairs."},
	{Key: MetricCycleResults, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Labels: []string{"result"}, Help: "Total processing cycles by outcome (success, error, skipped)."},
	{Key: MetricCircuitBreakerState, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Labels: []string{"role"}, Help: "Circuit breaker state (0=closed, 1=half_open, 2=open)."},
	{Key: MetricLeader, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Help: "Whether this instance is the active exporter/leader (1) or a leader-gated standby (0)."},
	{Key: MetricTopologyWarning, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Labels: []string{"reason"}, Help: "Topology self-audit warning (1=detected, 0=clean) by reason: sidecar_cluster_queries (per-node sidecars each going cluster-wide) | multi_instance_cluster_queries (separate readers not sharing an election)."},
	{Key: MetricBackoffIntervalSeconds, Kind: MetricKindGauge, ValueType: MetricValueTypeFloat64, Unit: "s", Labels: []string{"role"}, Help: "Current polling interval in seconds."},
	{Key: MetricLastSuccessTimestampSeconds, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Unit: "s", Labels: []string{"role"}, Help: "Unix timestamp of the last successful span-fetch cycle (a successful canary does not advance it); role is active for an exporting instance and standby for a leader-gated standby."},
	{Key: MetricUptimeSeconds, Kind: MetricKindGauge, ValueType: MetricValueTypeFloat64, Unit: "s", Help: "Seconds since click-dog started."},
	{Key: MetricLastCycleDurationSeconds, Kind: MetricKindGauge, ValueType: MetricValueTypeFloat64, Unit: "s", Help: "Duration of the most recent recorded cycle in seconds (a successful canary is not recorded)."},
	{Key: MetricLastCycleExportedSpans, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Help: "Spans exported in the most recent recorded cycle (a successful canary is not recorded)."},
	{Key: MetricLastCycleFilteredSpans, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Help: "Spans filtered in the most recent recorded cycle (a successful canary is not recorded)."},
	{Key: MetricLastCycleDuplicateSpans, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Help: "Duplicate spans skipped in the most recent recorded cycle (a successful canary is not recorded)."},
	{Key: MetricSpanLogLastPollTimestamp, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Unit: "s", Labels: []string{"role"}, Help: "Unix timestamp of the last span-log fetch that completed without error (zero rows still counts)."},
	{Key: MetricSpanLogNewestRowAgeSeconds, Kind: MetricKindGauge, ValueType: MetricValueTypeFloat64, Unit: "s", Labels: []string{"role"}, Help: "Age in seconds of the newest span-log row observed in the most recent non-empty fetch. 0 is ambiguous (no observation yet OR age rounded below 1s); alert on > threshold."},
	{Key: MetricSpanLogRowsLastCycle, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Labels: []string{"role"}, Help: "Raw row count returned by the last span-log fetch, before filter/dedup."},
	{Key: MetricQueryLogEnrichmentAttempts, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Help: "Total cycles that attempted query_log enrichment (had at least one query_id to look up)."},
	{Key: MetricQueryLogEnrichmentSuccesses, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Help: "Total enrichment attempts that returned without error."},
	{Key: MetricQueryLogEnrichmentFailures, Kind: MetricKindCounter, ValueType: MetricValueTypeInt64, Help: "Total enrichment attempts that returned an error."},
	{Key: MetricQueryLogEnrichmentMatchRatio, Kind: MetricKindGauge, ValueType: MetricValueTypeFloat64, Labels: []string{"role"}, Help: "Match ratio of the last successful query_log lookup (matched query_ids / requested query_ids). Absent before the first one."},
	{Key: MetricSpansWithQueryIDRatio, Kind: MetricKindGauge, ValueType: MetricValueTypeFloat64, Labels: []string{"role"}, Help: "Last cycle's ratio of fetched spans carrying clickhouse.query_id (0 before first observation)."},
	{Key: MetricNormalizedQuerySupported, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Help: "Whether system.query_log.normalized_query_hash is available and in use (1=yes, 0=no). In cluster mode this requires all cluster replicas to support it. Set once at startup."},
	{Key: MetricQueryOperationSupported, Kind: MetricKindGauge, ValueType: MetricValueTypeInt64, Help: "Whether system.query_log.query_kind is available and query operation enrichment is in use (1=yes, 0=no); at 0, analyze and backfill cannot tell async insert flushes apart and count them. In cluster mode this requires all cluster replicas to support it. Set once at startup."},
}

var descriptorByKey = func() map[string]MetricDescriptor {
	out := make(map[string]MetricDescriptor, len(metricDescriptors))
	for _, d := range metricDescriptors {
		out[d.Key] = d
	}
	return out
}()

// CanonicalDescriptors returns the self-metric registry in stable render order.
func CanonicalDescriptors() []MetricDescriptor {
	out := make([]MetricDescriptor, len(metricDescriptors))
	copy(out, metricDescriptors)
	return out
}

func mustDescriptor(key string) MetricDescriptor {
	d, ok := descriptorByKey[key]
	if !ok {
		panic(fmt.Sprintf("unknown metric descriptor %q", key))
	}
	return d
}

// PrometheusName renders a descriptor with the Prometheus profile.
func PrometheusName(d MetricDescriptor) string {
	name := "click_dog_" + d.Key
	if d.Kind == MetricKindCounter {
		name += "_total"
	}
	return name
}

// OTLPName renders a descriptor with the default OTLP profile plus optional
// per-metric rename overrides.
func OTLPName(d MetricDescriptor, rename map[string]string) string {
	if rename != nil {
		if override := strings.TrimSpace(rename[d.Key]); override != "" {
			return override
		}
	}
	return "click_dog." + d.Key
}
