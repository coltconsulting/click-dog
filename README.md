<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://click-dog.com/assets/click-dog-logo-light.svg">
    <img alt="Click-Dog" src="https://click-dog.com/assets/click-dog-logo.svg" width="140">
  </picture>
</p>

# Click-Dog

An open-source project from [Futureproof.dev](https://futureproof.dev/), created and maintained by [Colin Taylor](https://futureproof.dev/profile).

Click-Dog exports ClickHouse query traces to an observability backend.
ClickHouse records each step of a query as a span in
`system.opentelemetry_span_log`, such as reading table parts or running part of
the query on a shard. Click-Dog reads those spans and `system.query_log` over a
read-only connection and sends each slow query's spans over OTLP/gRPC or to Splunk HEC.
When the application passes its `traceparent` to ClickHouse, the spans appear
inside the application's trace
([trace context propagation](https://click-dog.com/span-attributes/#trace-context-propagation)).

Tempo, Jaeger, and other receivers that need no auth headers take OTLP
directly; Datadog and Honeycomb need a Collector or Agent in between.
`click-dog analyze` builds local query-family and regression reports from the
same logs.

It needs no DDL and only read grants (`SELECT`, plus `REMOTE` in cluster
mode), and bounds its load on ClickHouse
with SQL-level filtering, a per-cycle span cap, a circuit breaker, and adaptive
backoff.

## What ships

| Capability | What it provides |
|---|---|
| **Native tracing and smoke tests** | Export ClickHouse parent-child spans, then validate source readiness, exporter acceptance, and native trace topology before go-live. |
| **Query families and regression analysis** | Group queries by normalized hash, capture an explicit known-good baseline, and detect conservative latency regressions and failure spikes. |
| **Finding policy and notifications** | Gate automation with `--fail-on warning` or `--fail-on critical`; explicitly send eligible new or critical findings to webhooks and Datadog Events with `--notify`. |
| **Query-text privacy modes** | Select `raw`, `redacted`, `normalized_only`, or `none` at the final export boundary. |
| **Dashboards, health, and resilience** | Provision Datadog dashboards, monitor each sink independently, and protect ClickHouse with bounded polling, a circuit breaker, and adaptive backoff. |

## Install

### Recommended: standard guided install

The standard single-node install is guided and creates a systemd service:

```bash
curl -fsSL https://github.com/coltconsulting/click-dog/releases/latest/download/install.sh -o install.sh &&
sudo bash install.sh
```

The installer always checks its downloaded binary archive against the release
SHA-256 manifest. If `cosign` is on the host, it also authenticates that
manifest against Click-Dog's release workflow; without `cosign`, it warns and
continues with checksum-only verification. `cosign` is recommended, not
required. If an installed `cosign` check fails, installation stops; it never
silently falls back.
Only an explicit rerun with `--dangerously-ignore-cosign` skips publisher
authentication, and the archive SHA-256 must still match.

To authenticate `install.sh` itself before giving it root privileges, follow
the optional [bootstrap verification](https://click-dog.com/verify-releases/#authenticate-installsh-before-sudo).

For an unattended host install, pass the password through the environment:

```bash
IFS= read -rs CLICKHOUSE_PASSWORD && export CLICKHOUSE_PASSWORD && \
  sudo --preserve-env=CLICKHOUSE_PASSWORD bash install.sh install -c <collector-host>:4317 --systemd
```

A collector that is not on this host gets TLS; add `--otel-secure=false` if it
serves plaintext, as a Collector or Datadog Agent on 4317 does by default.
The [Install Guide](https://click-dog.com/install/) covers the standard host
path and links to focused Ansible, Kubernetes, Docker, update, and verification
guides.

For a pre-verified binary, use `-b /path/to/click-dog` to skip the automatic
download.

### Manual download and verification

For hosts that cannot use the installer, follow the verified manual recipe at
[Verifying releases manually](https://click-dog.com/verify-releases/#verifying-releases-manually).
It walks through fetching the archive plus the signed `checksums.txt`,
verifying the signature against the pinned release-workflow identity, and
verifying the archive's SHA-256 against the signed manifest before extraction.

Do not skip the verification steps. Without the signature and checksum checks,
installation trusts whatever controls the TLS connection and release
distribution path.

### Build from source

```bash
git clone https://github.com/coltconsulting/click-dog.git
cd click-dog
make build
```

## Quick Start

Copy one of the starter configs from `examples/` (also included in every
binary archive), or create `click-dog.yaml`:

```yaml
clickhouse:
  host: localhost
  password: ${CLICKHOUSE_PASSWORD}

exporters:
  otel:
    - collector_address: localhost:4317

filters:
  query_text_mode: normalized_only

monitor:
  min_trace_duration_ms: 1000
```

With `secure` omitted, the exporter uses plaintext only for a collector on this
host (`localhost`, `127.0.0.0/8`, `::1`, or a `unix:` socket) and TLS for any
other. Set `secure: false` for a remote collector that serves plaintext, such
as an OpenTelemetry Collector or Datadog Agent on 4317 without TLS configured.

Run it. `read -rs` waits for the password and Enter, shows nothing, and keeps
the password out of shell history:

```bash
IFS= read -rs CLICKHOUSE_PASSWORD && export CLICKHOUSE_PASSWORD && \
  click-dog --config ./click-dog.yaml
```

Validate config without running:

```bash
click-dog validate --config ./click-dog.yaml
```

`--config click-dog.yaml` counts as no `--config`, so it reads
`/etc/click-dog/click-dog.yaml` first when that file exists; `./click-dog.yaml`
always names the file in the current directory.

> **Datadog dashboards:** the config above exports traces, which is enough for the
> **Application Query Analysis** and **User Activity** dashboards
> (`click-dog create-dashboards --dashboard query` / `--dashboard activity`).
> The **Health** dashboard reads Click-Dog's own metrics.
> For the OTLP path, enable `metrics.otlp.enabled: true`. The
> installer-generated / `click-dog init --profile production` configs enable the
> Prometheus `/metrics` endpoint for a Datadog Agent OpenMetrics check. See
> [Datadog Self-Monitoring](https://click-dog.com/integrations/datadog/self-monitoring/).

## Demo

`make run-demo` runs a query regression on a local 3-shard ClickHouse cluster
with Jaeger. It saves a baseline, reports the regression, shows the slow query's
trace, and checks the fix against the baseline. It needs a source checkout,
Docker with Compose v2, Go, `curl`, and `perl`. See
[demo/README.md](demo/README.md).

## Modes

| Mode | Usage |
|------|-------|
| **Scheduled** (default) | Continuous polling with circuit breaker + adaptive backoff |
| **Backfill** | One-shot historical export over an RFC 3339 range: `backfill --start YYYY-MM-DDT00:00:00Z --end YYYY-MM-DDT00:00:00Z` |
| **Validate** | Check config offline and exit: `validate` |
| **Check** | Validate config, then check ClickHouse, grants, recent spans, and exporter reachability: `check` |
| **Init** | Render a starter config: `init` or `init --wizard` |
| **Dry-run** | Read real data, discard exports, print a one-shot summary and exit: `--dry-run` |
| **Test** | Exercise exporter acceptance, OTLP receiver TLS, or native ClickHouse tracing without starting the scheduled service: `test export` / `test tls` / `test tracing` |
| **Analyze** | Local read-only query reports: `analyze queries` and `analyze trace` |

`click-dog deploy <kubernetes\|docker\|status\|uninstall>` is a separate
subcommand family that generates deployment files or manages installed state.
See [Operation Modes](https://click-dog.com/modes/#click-dog-deploy-deployment-management).

## Documentation

- [Install Guide](https://click-dog.com/install/): guided single-node install, verification, first value, and the post-install `click-dog` workflow
- [Ansible](https://click-dog.com/ansible/) / [Kubernetes](https://click-dog.com/kubernetes/) / [Docker](https://click-dog.com/docker/): self-contained deployment guides
- [Updating](https://click-dog.com/updating/) / [Verify Releases](https://click-dog.com/verify-releases/): lifecycle and supply-chain verification
- [Configuration Reference](https://click-dog.com/configuration/): narrative reference; [config.yaml.example](config.yaml.example) is the fully commented YAML companion
- [Operation Modes](https://click-dog.com/modes/): scheduled, backfill, validate, dry-run, test, analyze, and deploy
- [Query Analysis](https://click-dog.com/query-analysis/): query families, known-good baselines, regression findings, policy gates, and notifications
- [Security and Privacy](https://click-dog.com/security/): query-text modes, secret handling, and privacy boundaries
- [Observability](https://click-dog.com/observability/): `/metrics`, `/healthz`, `/readyz`, `/status`, webhooks, per-sink export counters
- [Operating Contract](https://click-dog.com/operating/): delivery guarantees and loss windows, compatibility policy, performance tuning, cost estimation, cluster/sidecar topology, config at scale
- [Span Attributes](https://click-dog.com/span-attributes/): live spans, backfill query attributes, normalized query hash and preview
- [Datadog](https://click-dog.com/integrations/datadog/) / [Honeycomb](https://click-dog.com/integrations/honeycomb/) / [Generic OTLP](https://click-dog.com/integrations/generic-otlp/) / [Splunk HEC](https://click-dog.com/integrations/splunk-hec/): backend integration guides
- [Architecture](https://click-dog.com/architecture/): source, processing pipeline, sinks, and deployment topology
- [Production Support](https://click-dog.com/support/): community help and direct deployment, integration, and troubleshooting support from Click-Dog's maintainer

## Building

Every target is prefixed by what it does: `test-` runs tests, `check-` runs
tests plus linting and analysis, `build-` produces artifacts, `release-` ships
something, and `print-` only reports information. `make help` lists them all.

| Target | Does |
|---|---|
| `make help` | List available targets |
| `make doctor` | Diagnose branch, remote, toolchain, and caches |
| `make fmt` | Format every Go file with gofmt |
| `make build` | Build the binary for this platform, version injected |
| `make run` | Run locally against `config.yaml` |
| `make clean` | Remove built binaries and site output |
| `make test` | Run unit tests |
| `make test-race` | Run unit tests with the race detector |
| `make check-fast` | Formatting + unit tests |
| `make check` | The full PR gate — run this before pushing (needs `make dev-setup` once) |
| `make check-lint` | golangci-lint on its own, for iterating on failures |

Less common: `make build-all` cross-compiles linux amd64 and arm64,
`make test-integration` runs the full suite against a ClickHouse cluster
(requires Docker), and `make check-deep` adds race, vulnerability, and
integration coverage on top of `make check`.

## Security

To report a vulnerability, see [SECURITY.md](SECURITY.md). Please do not open a public GitHub issue for security reports.

## Contributing

Contributions are welcome under the [Apache 2.0 License](LICENSE) and require a [DCO](https://developercertificate.org/) `Signed-off-by` trailer on every commit (`git commit -s`). See [CONTRIBUTING.md](CONTRIBUTING.md).

## License & Trademarks

Source code is licensed under [Apache 2.0](LICENSE).

"Click-Dog" is an unregistered trademark of Colt Consulting Ltd. Apache 2.0 does not grant rights to use the trademark; see [TRADEMARKS.md](TRADEMARKS.md) for the policy. Third-party attributions are in [NOTICE](NOTICE).
