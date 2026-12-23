# Click-Dog Dashboards

Pre-built dashboard templates for Datadog.

## Dashboards

| File | Dashboard | Data source |
|------|-----------|-------------|
| `datadog-query-analysis.json` | **Click-Dog: Application Query Analysis** | Live APM spans from `system.opentelemetry_span_log` |
| `datadog-user-activity.json` | **Click-Dog: User Activity** | Live query spans with `query_log` details |
| `datadog-clickdog-health.json` | **Click-Dog: Health** | OTLP self-metrics |

## Import

### Option 1: click-dog command (recommended)

`read -rs` waits for the API key and Enter, then the application key and Enter,
shows neither, and keeps both out of shell history:

```bash
IFS= read -rs DD_API_KEY && IFS= read -rs DD_APP_KEY && export DD_API_KEY DD_APP_KEY && \
  click-dog create-dashboards
```

The command uses the `datadoghq.com` site. For another
[Datadog site](https://docs.datadoghq.com/getting_started/site/), set `DD_SITE`
to its site parameter, such as
`DD_SITE=datadoghq.eu click-dog create-dashboards`.

Creates all three dashboards. Use `--dashboard query`, `--dashboard activity`,
or `--dashboard health` for just one.

**Re-running is safe.** Each dashboard is stamped with a version marker (the
click-dog version + a content hash) appended to its description: it shows as a
small `<!-- clickdog: … -->` line at the end of the description in Datadog, and
lets a later run know whether the live dashboard matches this build:

- not present → created;
- present and identical → left untouched ("already up to date");
- present but a different version → the command offers to **overwrite** it in
  place, create a **new** copy, or **skip**.

On a terminal the command prompts; for scripted/CI use, force the action with
`--on-exists=skip|overwrite|new` (default `skip` when not a terminal, so a
re-run never hangs or silently overwrites). If several dashboards share a title
(e.g. earlier duplicate imports), pass `--id <dashboard_id>` to choose one.

```bash
# headless update of the query dashboard, overwriting in place, with both
# keys already in the environment
click-dog create-dashboards --dashboard query --on-exists overwrite
```

### Option 2: Datadog API

Read both keys into the shell. `read -rs` waits for the API key and Enter,
then the application key and Enter, and shows neither:

```bash
IFS= read -rs DD_API_KEY && IFS= read -rs DD_APP_KEY
```

Then, from the repository root, import each shipped JSON definition. The keys
go to curl on its standard input from `printf`, a shell builtin. In curl's
arguments, `ps` would show them to every user on the host. `-H @-` needs curl
7.55 or later:

```bash
for dashboard in \
  datadog-query-analysis.json \
  datadog-user-activity.json \
  datadog-clickdog-health.json
do
  printf 'DD-API-KEY: %s\nDD-APPLICATION-KEY: %s\n' "$DD_API_KEY" "$DD_APP_KEY" |
    curl -X POST "https://api.datadoghq.com/api/v1/dashboard" \
      -H "Content-Type: application/json" \
      -H @- \
      -d "@dashboards/${dashboard}"
done
```

For another Datadog site, replace `datadoghq.com` with its site parameter, such
as `datadoghq.eu`.

## Application Query Analysis

This dashboard is intentionally live-span focused. It filters to root query
spans from `system.opentelemetry_span_log` using
`resource_name:query @click_dog.source:span_log`. The dashboard is laid out so
the first screen shows counts and latency, with failures below. Automatic
`query_log.*` sections come next, followed by optional
`log_comment.*` attribution. Exact Query Families is a detailed drilldown at
the bottom, above the collapsible Help group. Template variables: `service`,
`env`, `app` (`log_comment.app`), `user` and `client` (`query_log.*`
enrichment), `host` (the ClickHouse server), and `client_host` (the host the
query came from).

> [!NOTE]
> Counts cover only the queries Click-Dog sent to Datadog, not all ClickHouse
> traffic. `monitor.min_trace_duration_ms` and the configured filters decide
> which queries are sent. With the quickstart default of 1000, that is traces
> with a span of at least one second. For total ClickHouse query volume, use the official Datadog ClickHouse
> integration.

Historical backfill is a separate data contract: backfill spans come from
`system.query_log`, are named `clickhouse.query`, carry
`click_dog.source=query_log`, and use `db.*` attributes such as `db.user`,
`db.read_rows`, and `db.memory_usage`. Use Datadog trace search or custom
widgets with those backfill fields for historical workflows; this shipped
dashboard will not populate from backfill-only imports.

| Section | Widgets | Out of box? |
|---------|---------|-------------|
| **Summary** | Queries, p95/p99 latency (with sparkline), slow query count | Yes: `query_log.*` enrichment + duration |
| **Summary charts** | Queries over time, p50/p95/p99 latency | Yes |
| **Failures** | Failed query count, and the top failing query families with their error codes | Yes: `query_log.exception_code` (blank until a query fails) |
| **By User and Client** | Users with the most queries, slowest users by p95 latency, top clients (HTTP queries are not included, because ClickHouse records no client name for them) | Yes: `query_log.initial_user`, `query_log.client_name` |
| **By Host** | Exported queries per ClickHouse server | Yes: `hostname` |
| **Time, Rows, and Memory** | Top query families by total query time, rows read and peak memory, plus the tables and databases used together | Yes: `@duration` plus numeric `query_log.read_rows` / `query_log.memory_usage`, plus `query_log.tables` and `query_log.databases` (family widgets need `query_log.normalized_query_hash`) |
| **By Application** | Apps with the most queries, slowest apps by p95 latency, slow query count | No: requires `log_comment.app` tagging |
| **By Named Query** | Slowest named queries by p95 latency, named queries run most often | No: requires `log_comment.query_name` tagging |
| **Exact Query Families** | Slowest query families, grouped by `query_log.normalized_query_hash`, with a preview of the SQL from `query_log.normalized_query` | Yes: preferred over raw SQL grouping |

### Reading and drilling into the dashboard

Query and activity widgets follow the dashboard time picker, including the
summary counts. The counts have no color. 0 failed queries can also mean missing
data, so check that **Queries** is above 0 and the user list is not empty.

Query-family tables separate the normalized SQL preview, stable family hash,
and metric. Their search bars stay visible. Click a row and choose **View query
family traces** to open APM with the family hash, dashboard filters, and time
range; the SQL preview is not embedded in that link. Double-click a widget
title for full screen. Search filters the returned top 10 family rows; narrow
the dashboard filters or use APM to investigate beyond those rows.

SQL previews may already have been shortened by `max_query_length` before
export. Expanding a widget cannot recover text that was never exported.
The Help group at the bottom says what to check when a widget is empty.

### Out-of-box vs. `log_comment` enhancement

The main overview sections and the bottom **Exact query families** drilldown work without client-side changes: click-dog's `query_log` enrichment populates the user, client, host, table, rows-read, memory, total-query-time, and exception dimensions automatically. Normalized-query dimensions appear when `click_dog.normalized_query_supported` is `1`; in cluster mode that means every replica passed the startup compatibility probe. The first screen shows whether query traces are arriving and the current p95 and p99.

The **By application** and **By named query** sections require the client to set
`log_comment` (for example, `SET log_comment='{"app":"my-app","query_name":"home_dashboard"}'`).
Those widgets remain blank until tagging is in place.

### Tuning latency thresholds (optional)

The **p95 latency** and **p99 latency** tiles ship with a sparkline but **no
color thresholds**: what counts as "slow" depends entirely on the workload,
and the dashboard makes no assumption about the target. To reflect an SLO,
add a `conditional_formats` block to those tiles to color them.

`@duration` is stored in **nanoseconds**, so thresholds are `seconds × 1e9`
(e.g. `2s = 2000000000`). Datadog applies the **first** matching rule, so order
green → yellow → red as `< low`, `< high`, `>= high`. Example for p95 (green < 2s, yellow 2–5s, red ≥ 5s):

```json
"conditional_formats": [
  {"comparator": "<",  "value": 2000000000, "palette": "white_on_green"},
  {"comparator": "<",  "value": 5000000000, "palette": "white_on_yellow"},
  {"comparator": ">=", "value": 5000000000, "palette": "white_on_red"}
]
```

Paste it into the `requests[0]` object of the p95/p99 tile (alongside
`"response_format": "scalar"`), in the dashboard JSON or via **Edit** on the
widget in Datadog, and adjust the second/third values to the target.

## User Activity

This live-span dashboard uses automatic `query_log.*` enrichment to answer four
related questions without displaying raw SQL:

| Table | Facets |
|---|---|
| **By user and access type** | `query_log.initial_user`, `query_log.access_type` |
| **By user and databases** | `query_log.initial_user`, `query_log.databases`, `query_log.access_type` |
| **By user and tables** | `query_log.initial_user`, `query_log.tables`, `query_log.operation` |
| **By user and operation** | `query_log.initial_user`, `query_log.operation`, `query_log.access_type` |

Each relationship table keeps its search bar visible. Dashboard template
variables provide searchable filters for user, database, table, operation,
access type, service, environment, and host; a selection applies across the
whole dashboard.

The user filter and tables use `query_log.initial_user`, the user that started
the query. `query_log.user` is the account it ran as. On a shard's part of a
distributed query that is usually the account the servers use between
themselves, so it does not show who ran the query. Each part is a query span of
its own, so a distributed query can count more than once.

Work with no recorded starting user, such as what each server does for
`ON CLUSTER` DDL, can count in **Queries** but is not in the user tables.

Datadog stores the databases or tables of a query as one value, such as
`["my_db.a","my_db.b"]`. A table row shows one combination, and a
filter needs stars around the name: `*my_db.a*`.

`query_log.operation` comes from ClickHouse's `system.query_log.query_kind`.
Click-dog normalizes it to lowercase and derives `query_log.access_type` as
`read`, `write`, `ddl`, `admin`, or `other`. In cluster mode the operation
column is enabled only when every replica passes the startup capability probe.
Use `click_dog.query_operation_supported` to distinguish an unsupported
`query_kind` capability from a time range with no exported activity.

> [!WARNING]
> This is not an audit log. Scheduled mode only
> exports traces selected by `monitor.min_trace_duration_ms` and the configured
> query/operation/IP/user filters. Use a dedicated, retention-controlled
> `system.query_log` pipeline when complete activity history is required.

## Health

OTLP self-monitoring for the click-dog exporter. Enable
`metrics.otlp.enabled: true`; by default click-dog reuses
`exporters.otel[0]` and pushes self-metrics to the same collector as spans. Set
`metrics.otlp.host` in containers for a stable host name instead of the
pod/container hostname. The Datadog Agent turns the OTLP `host.name` attribute
into its `host` tag, which the dashboard's `host` template variable reads.

Standalone `metrics.otlp` connections currently expose plaintext/TLS settings
only; use `inherit_otel_connection: true` when the collector requires the
span exporter's CA or mTLS client certificate settings.

The tiles at the top show the worst value of all active instances: the highest
circuit breaker state, the longest wait between checks, and the oldest last good
check. One failing instance therefore shows even when the others are healthy. The
**Hosts, worst first** table below them says which one it is.

In cluster mode with more than one instance, only one is active. A standby keeps
reporting the last values it had, with the tag `role:standby`, so the tiles and
charts of these gauges read `role:active`. A standby still has a row in the table, with `0` in the
**sending (1) or standby (0)** column and no value for pauses, good checks, and
waits.

Widgets that show the current state are fixed to the past hour
(`"live_span": "1h"`). Datadog averages gauges inside each time slot, and the
slots get longer with the range. On a one-week range, the last good check on a
healthy server would look hours old. A host that has sent no metrics for an hour
is therefore no longer in the table. The
[recommended monitors](https://click-dog.com/integrations/datadog/monitors/) alert
when a host stops sending metrics.

| Section | Widgets |
|---------|---------|
| **Is Click-Dog working?** | Time since last good check, paused (circuit breaker: `0` closed, `1` half-open, `2` open), failed checks, spans sent, wait between checks |
| **What to do** | The next step for each tile that is not green |
| **Hosts, worst first** | The same signals per host, plus duplicate readers; paused hosts first |
| **Trends** | Spans per second (sent, filtered out, withheld by the blacklists, already sent), checks by result, wait between checks, paused over time |
| **Is ClickHouse providing the data?** | Time since last slow query, `query_log` lookups |

A check is one poll cycle. Green is working, orange may need a look, and red
needs fixing. **Spans sent** is gray when nothing was sent. **Time since last slow
query** has no color. The colors of **Time since last good check** and **Wait
between checks** are for a `monitor.check_interval_s` of 60 or less; with a longer
interval they can show orange or red when nothing is wrong. The **Setup** group at the
bottom says what the dashboard needs and links to the docs. An empty tile means
that there is no data, not that everything is healthy.

### Datadog Agent OpenMetrics scrape config

To read `/metrics` with the Datadog Agent instead of the OTLP push, put this in
`/etc/datadog-agent/conf.d/openmetrics.d/conf.yaml` and restart the Agent. Each
entry renames a Prometheus metric to its OTLP name. The Agent prefixes the
`click_dog` namespace and appends `.count` to counters
(`click_dog.spans_exported.count`), so on this path the Health dashboard's gauge
widgets work as they are and its counter widgets need `.count` added to each
metric name. A wildcard such as `- click_dog_*` keeps the
full Prometheus names, which the dashboard does not query.

```yaml
init_config:

instances:
  - openmetrics_endpoint: http://localhost:9090/metrics
    namespace: click_dog
    metrics:
      # Counters
      - click_dog_spans_exported_total: spans_exported
      - click_dog_spans_filtered_total: spans_filtered
      - click_dog_remote_work_spans_withheld_total: remote_work_spans_withheld
      - click_dog_spans_duplicates_total: spans_duplicates
      - click_dog_export_attempts_total: export_attempts
      - click_dog_export_accepted_total: export_accepted
      - click_dog_export_errors_total: export_errors
      - click_dog_export_repaired_strings_total: export_repaired_strings
      - click_dog_cycle_results_total: cycle_results
      - click_dog_query_log_enrichment_attempts_total: query_log_enrichment_attempts
      - click_dog_query_log_enrichment_successes_total: query_log_enrichment_successes
      - click_dog_query_log_enrichment_failures_total: query_log_enrichment_failures
      # Gauges
      - click_dog_circuit_breaker_state: circuit_breaker_state
      - click_dog_leader: leader
      - click_dog_backoff_interval_seconds: backoff_interval_seconds
      - click_dog_last_success_timestamp_seconds: last_success_timestamp_seconds
      - click_dog_uptime_seconds: uptime_seconds
      - click_dog_last_cycle_duration_seconds: last_cycle_duration_seconds
      - click_dog_last_cycle_exported_spans: last_cycle_exported_spans
      - click_dog_last_cycle_filtered_spans: last_cycle_filtered_spans
      - click_dog_last_cycle_duplicate_spans: last_cycle_duplicate_spans
      # ClickHouse data-plane health.
      - click_dog_span_log_last_poll_timestamp_seconds: span_log_last_poll_timestamp_seconds
      - click_dog_span_log_newest_row_age_seconds: span_log_newest_row_age_seconds
      - click_dog_span_log_rows_last_cycle: span_log_rows_last_cycle
      - click_dog_query_log_enrichment_match_ratio: query_log_enrichment_match_ratio
      - click_dog_spans_with_query_id_ratio: spans_with_query_id_ratio
      - click_dog_normalized_query_supported: normalized_query_supported
      - click_dog_query_operation_supported: query_operation_supported
      # Topology self-audit: detects the sidecar + use_cluster_queries anti-pattern.
      - click_dog_topology_warning: topology_warning
```

Datadog metric names on the OTLP push:

| Prometheus metric (`/metrics`)                   | Type    | Datadog metric                                                 |
|--------------------------------------------------|---------|----------------------------------------------------------------|
| `click_dog_spans_exported_total`                 | counter | `click_dog.spans_exported`                                     |
| `click_dog_spans_filtered_total`                 | counter | `click_dog.spans_filtered`                                     |
| `click_dog_remote_work_spans_withheld_total`     | counter | `click_dog.remote_work_spans_withheld` (tag: `reason`)         |
| `click_dog_spans_duplicates_total`               | counter | `click_dog.spans_duplicates`                                   |
| `click_dog_export_attempts_total`                | counter | `click_dog.export_attempts` (tag: `sink`)                      |
| `click_dog_export_accepted_total`                | counter | `click_dog.export_accepted` (tag: `sink`)                      |
| `click_dog_export_errors_total`                  | counter | `click_dog.export_errors` (tag: `sink`)                        |
| `click_dog_export_repaired_strings_total`        | counter | `click_dog.export_repaired_strings` (tag: `sink`)              |
| `click_dog_cycle_results_total`                  | counter | `click_dog.cycle_results` (tag: `result`)                      |
| `click_dog_circuit_breaker_state`                | gauge   | `click_dog.circuit_breaker_state` (tag: `role`)                |
| `click_dog_leader`                               | gauge   | `click_dog.leader`                                             |
| `click_dog_backoff_interval_seconds`             | gauge   | `click_dog.backoff_interval_seconds` (tag: `role`)             |
| `click_dog_last_success_timestamp_seconds`       | gauge   | `click_dog.last_success_timestamp_seconds` (tag: `role`)       |
| `click_dog_uptime_seconds`                       | gauge   | `click_dog.uptime_seconds`                                     |
| `click_dog_last_cycle_duration_seconds`          | gauge   | `click_dog.last_cycle_duration_seconds`                        |
| `click_dog_last_cycle_exported_spans`            | gauge   | `click_dog.last_cycle_exported_spans`                          |
| `click_dog_last_cycle_filtered_spans`            | gauge   | `click_dog.last_cycle_filtered_spans`                          |
| `click_dog_last_cycle_duplicate_spans`           | gauge   | `click_dog.last_cycle_duplicate_spans`                         |
| `click_dog_span_log_last_poll_timestamp_seconds` | gauge   | `click_dog.span_log_last_poll_timestamp_seconds` (tag: `role`) |
| `click_dog_span_log_newest_row_age_seconds`      | gauge   | `click_dog.span_log_newest_row_age_seconds` (tag: `role`)      |
| `click_dog_span_log_rows_last_cycle`             | gauge   | `click_dog.span_log_rows_last_cycle` (tag: `role`)             |
| `click_dog_query_log_enrichment_attempts_total`  | counter | `click_dog.query_log_enrichment_attempts`                      |
| `click_dog_query_log_enrichment_successes_total` | counter | `click_dog.query_log_enrichment_successes`                     |
| `click_dog_query_log_enrichment_failures_total`  | counter | `click_dog.query_log_enrichment_failures`                      |
| `click_dog_query_log_enrichment_match_ratio`     | gauge   | `click_dog.query_log_enrichment_match_ratio` (tag: `role`)     |
| `click_dog_spans_with_query_id_ratio`            | gauge   | `click_dog.spans_with_query_id_ratio` (tag: `role`)            |
| `click_dog_normalized_query_supported`           | gauge   | `click_dog.normalized_query_supported`                         |
| `click_dog_query_operation_supported`            | gauge   | `click_dog.query_operation_supported`                          |
| `click_dog_topology_warning`                     | gauge   | `click_dog.topology_warning` (tag: `reason`)                   |

The bottom block carries ClickHouse data-plane health signals. See
[Datadog Self-Monitoring: ClickHouse data-plane health signals](https://click-dog.com/integrations/datadog/self-monitoring/#clickhouse-data-plane-health-signals).

### Recommended monitors

Once the Health dashboard is rendering data, the canonical alerting tiers
(stale exports, circuit breaker not closed, cycle error ratio, OTLP self-metrics
no-data, plus the optional webhook events) are documented in
[Datadog: Recommended Monitors](https://click-dog.com/integrations/datadog/monitors/).

### Troubleshooting

If health-dashboard widgets show "No data" after import:

1. Confirm `metrics.otlp.enabled: true`.
2. Confirm the Datadog Agent or collector OTLP gRPC receiver is reachable from
   click-dog.
3. In containers, set `metrics.otlp.host` to the stable node/instance identity
   to use for the `host` template variable.
4. On the scrape path, search Metrics Explorer for
   `click_dog.click_dog_spans_exported_total`; that means the explicit
   OpenMetrics `metrics:` rename list above is not being applied.

## Prerequisites

- Click-dog running and exporting spans
- Datadog Agent receiving OTLP traces (for query analysis)
- `metrics.otlp.enabled: true` for the health dashboard
- Scrape path only: the Datadog Agent OpenMetrics check above
