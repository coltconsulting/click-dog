# Click-Dog demo

A query regression on a local 3-shard ClickHouse cluster: how Click-Dog reports
it, how to find the slow shard, and how to check the fix. It takes about a
minute once the images are pulled.

```bash
make run-demo
```

The command builds `click-dog`, starts the stack, loads the data, and plays
the six steps below. On a terminal it waits for Enter between steps;
`DEMO_PAUSE=0 make run-demo` runs straight through.

Requirements: Docker with Compose v2, Go (to build the binary), `curl`, and
`perl`. The containers idle at about 1.2 GB of memory and are capped at 6.5 GB
in total. The data is 20 million generated rows.

## The story

A revenue dashboard runs one query per tenant. Release `2026.12.2` changes
the dashboard's default range from 7 days to two years. The query keeps its
shape and only a number in it changes, so it looks the same in a list of
normalized queries. For the largest tenant it now reads 14 million rows
instead of 180,000.

| Step | What happens | Command shown |
|---|---|---|
| 1 | Three services send normal traffic. That window becomes the known-good baseline. | `click-dog analyze queries --save-baseline` |
| 2 | Release `2026.12.2` ships and the same traffic runs again. | |
| 3 | The comparison reports a latency regression and a resource outlier for one query family, and exits `3`. | `click-dog analyze queries --baseline ... --fail-on warning` |
| 4 | The finding names a query hash. The drilldown lists its slowest executions, then shows one execution's trace, `query_log` row, and family. Each slow span names its server. | `click-dog analyze trace` |
| 5 | The same trace is in Jaeger under the calling service's request span, because Click-Dog exports ClickHouse's spans with the trace ID the service sent. | |
| 6 | Release `2026.12.3` restores the 7-day default. The comparison passes and exits `0`. | `click-dog analyze queries --baseline ... --fail-on warning` |

The script stops if a `click-dog` command does not exit as expected or the
trace does not reach Jaeger. Step 6 gets a second try, because one stalled
query on a busy machine is enough for a finding.

## What is running

| Piece | Where | Notes |
|---|---|---|
| ClickHouse, 3 shards | `click-dog-demo-ch1` to `ch3` | Node 1 listens on `localhost:29000` (native) and `localhost:28123` (HTTP) |
| Jaeger | `click-dog-demo-jaeger` | UI at <http://localhost:26686> |
| Click-Dog | A process on the host, for the length of the script | Config in [`demo.yaml`](demo.yaml); log in `demo/out/click-dog.log` |

Every port binds to loopback only. The stack is its own Compose project, so it
runs beside the integration-test cluster without touching it.

Click-Dog connects as `click_dog_monitor`, a read-only user with four grants
([`clickhouse/users.xml`](clickhouse/users.xml)). It connects to one node and
reads every shard's `system.query_log` and `system.opentelemetry_span_log`
through `cluster()`. The only server setting the demo adds for Click-Dog is
`opentelemetry_span_log` ([`clickhouse/config.xml`](clickhouse/config.xml)).

The workload is `curl` in a loop ([`run.sh`](run.sh)). Each request sends a
W3C `traceparent` header and a `log_comment` naming the service, the query,
and the release. Those two things are all a service needs to send for its
queries to show up attributed and linked to its own traces.

The data is two years of events in `demo.events`, a `Distributed` table
sharded by tenant. Each shard holds 200 small tenants. Tenant `1001` has 14
million rows, all on the third shard, so the slow query's time lands on
`clickhouse3`.

## Things to try afterwards

The stack stays up when the script ends.

- Open the trace link from step 5 and expand a span named `query`. Its
  `hostname`, `query_log.read_rows`, and `log_comment.release` attributes say
  which server did the work, how much it read, and which release sent it.
- Run the analysis as JSON, the form meant for tooling:

  ```bash
  CLICKHOUSE_PASSWORD=click-dog-demo ./click-dog analyze queries \
    --config demo/demo.yaml --lookback 10m --format json
  ```

- Rerun `make run-demo`. The data is kept, so a second run starts in seconds.

## Clean up

```bash
make run-demo-down
```

This stops the containers and deletes their data and `demo/out/`.
