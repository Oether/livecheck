# Livecheck

Livecheck runs scheduled HTTP requests against endpoints configured in Helm values. By default, the chart probes `https://example.com/` as a basic smoke test, so a first install works without custom values in clusters with outbound HTTPS access. Replace it with endpoints relevant to your environment. It is not a Kubernetes pod liveness or readiness probe.

Each invocation performs one run and exits. Individual endpoint results are written to standard output as structured JSON Lines records (see [Logging](#logging)), including the endpoint name, URL, actual and expected status, result, latency, exact response body size in bytes, and a human-readable size. The final JSON line is a summary with the number of endpoints attempted and combined response-body size. If a run is interrupted (for example by SIGTERM), endpoints that were never attempted are reported with `result: skipped` and counted in `endpoints_skipped`, and the run exits nonzero. Response bodies are streamed and discarded rather than retained. A request error, body-read error, or unexpected status makes the process exit nonzero, so Kubernetes marks the Job as failed.

## Configure and install

Helm renders `endpoints` values into a ConfigMap, mounts it into the container, and the container reads `/etc/livecheck/endpoints.json` at startup. The default endpoint is intentionally a public smoke test, not a claim about your own services. If your cluster has no outbound HTTPS, replace it with an accessible endpoint. An explicitly empty `endpoints` list still fails chart rendering.

```yaml
schedule: "0 3 * * *"

endpoints:
  - name: backup-server
    url: https://backup.example.net/health
  - name: removed-company-page
    url: https://www.example.org/old-page
    expectedStatus: 404
```

The `expectedStatus` field is optional. When omitted, any `2xx` response passes; when set, it requires that exact status. For example, use `expectedStatus: 404` to verify a page was removed.

Redirects are not followed: the first response's status is what counts. A `301` or `302` therefore fails the default `2xx` expectation, because the endpoint is not live at the configured URL, and the failure and the output record include the redirect target (`redirect_location`). Set `expectedStatus: 301` (or `302`) to assert a redirect. The chart's [`examples/values.yaml`](examples/values.yaml) demonstrates availability and expected-removal endpoints. Install with:

```sh
helm upgrade --install livecheck ./charts/livecheck \
  --namespace livecheck --create-namespace \
  --values my-livecheck-values.yaml
```

The default schedule is daily at 03:00 according to the Kubernetes CronJob controller's time zone. Set `schedule` to any valid Kubernetes cron expression. `concurrencyPolicy` defaults to `Forbid`, preventing a new run from overlapping an unfinished run.

Other chart settings include `image.repository`, `image.tag`, `image.pullPolicy`, `image.pullSecrets`, `checker.timeout`, `checker.concurrency`, `logging.level`, `logging.format`, `job.backoffLimit`, `job.activeDeadlineSeconds`, `job.ttlSecondsAfterFinished`, and `resources`.

## Metrics (daemon mode)

By default the chart renders a CronJob. Set `mode: daemon` to render a single-replica Deployment that repeats the checks every `interval` (default `5m`, passes never overlap) and serves Prometheus metrics at `/metrics` plus `/healthz` on `metrics.port` (default `9090`). `schedule` and `job.*` apply only to `cronjob` mode. Set `metrics.serviceMonitor.enabled: true` to create a Prometheus Operator `ServiceMonitor` (optionally with `.interval`, `.namespace`, and `.labels`); see [`examples/values-daemon.yaml`](examples/values-daemon.yaml). Endpoint changes restart the pod, because the ConfigMap checksum is part of the pod template.

The binary is the same in both modes; the flags are `--interval` (0 runs once and exits) and `--metrics-addr` (requires `--interval`). In daemon mode a failing endpoint does not stop the process; it is reported through the metrics and the JSON Lines log.

| Metric | Type | Labels |
| --- | --- | --- |
| `livecheck_endpoint_up` | gauge | `name`, `url` |
| `livecheck_endpoint_status_code` | gauge | `name`, `url` |
| `livecheck_endpoint_response_size_bytes` | gauge | `name`, `url` |
| `livecheck_endpoint_last_check_timestamp_seconds` | gauge | `name`, `url` |
| `livecheck_endpoint_duration_seconds` | histogram | `name`, `url` |
| `livecheck_endpoint_checks_total` | counter | `name`, `url`, `result` |
| `livecheck_runs_total` | counter | `result` |
| `livecheck_last_run_duration_seconds` | gauge | none |

`name` falls back to the URL when not set. Go runtime and process metrics are also exposed. Example alerts: `livecheck_endpoint_up == 0`, or a change in `livecheck_endpoint_response_size_bytes` over time.

## Logging

Everything livecheck reports is a structured record ([`log/slog`](https://pkg.go.dev/log/slog)) written to a single stream, standard output, with `time` (RFC 3339, UTC), `level`, `msg`, and attributes. Record kinds:

- `msg: endpoint check` (`type: endpoint`): one per endpoint, `info` when it passes and `warn` when it fails or is skipped.
- `msg: run summary` (`type: summary`): one per run with `ok`, `endpoints_checked`, `endpoints_failed`, `endpoints_skipped`, response size, and `duration_ms`; `info` when the run passes and `warn` otherwise.
- `msg: starting`, `serving metrics`, and `shutting down` at `info`, and failures to load endpoints or start the metrics server at `error`.

Configure them with environment variables (the chart sets them from `logging.level` and `logging.format`):

| Variable | Values | Default |
| --- | --- | --- |
| `LIVECHECK_LOG_LEVEL` | `debug`, `info`, `warn`, `error`, `off` | `info` |
| `LIVECHECK_LOG_FORMAT` | `json`, `text` | `json` |

`warn` keeps only failures, `error` keeps only startup errors, and `off` prints nothing; the exit code and metrics still report failures. Invalid values and invalid flags exit with status 2 and an error message on standard error. For an OpenTelemetry Collector, parse the records with the `filelog` receiver:

```yaml
receivers:
  filelog:
    include: [/var/log/pods/*/livecheck/*.log]
    operators:
      - type: container
      - type: json_parser
        parse_from: body
        timestamp: { parse_from: attributes.time, layout_type: gotime, layout: "2006-01-02T15:04:05.999999999Z" }
        severity: { parse_from: attributes.level }
```

Filter records with `type` (`endpoint` or `summary`) or `msg` when you need only one kind.

## Run locally

Create an `endpoints.json` file using the same structure as the ConfigMap data:

```json
[
  {"name":"homepage","url":"https://example.org/"},
  {"name":"removed-page","url":"https://example.org/old-page","expectedStatus":404}
]
```

Then run the checker:

```sh
go run ./cmd/livecheck --endpoints-file=endpoints.json --timeout=10s --concurrency=32
```

Add `--interval=1m --metrics-addr=:9090` to keep running and serve metrics.

Build the container image from this directory with `docker build -t livecheck:local .`.

## Response size

The response body is counted while streaming, so large bodies do not need to be held in memory. Each output record includes the exact byte count and a binary-unit display (`B`, `KiB`, `MiB`, `GiB`, or `TiB`). Livecheck does not store previous results or automatically compare sizes between runs; in daemon mode, `livecheck_endpoint_response_size_bytes` lets your monitoring system track changes over time, and in CronJob mode use your log system.

## Development

Run the unit tests with `go test ./...`. Validate and render the chart with:

```sh
helm lint charts/livecheck -f examples/values.yaml
helm template livecheck charts/livecheck -f examples/values.yaml
```

The workflows in `.github/workflows/` separate pull-request validation, main-branch publication, and tagged releases:

- Pull requests run Helm linting and Go tests in parallel, followed by a multi-architecture container build without publishing.
- Pushes to `main` run Helm linting and Go tests in parallel, then build and publish a multi-architecture image tagged `latest` and with the full commit SHA. They create an incremented patch release when files under `cmd/`, `go.mod`, `go.sum`, or `Dockerfile` change.
- `v*` tags run the full validation and build gates before publishing semver, `v`-prefixed, and full-SHA image tags plus a Helm chart to GHCR.

## Releases

Create release tags with `vMAJOR.MINOR.PATCH`, for example `v0.2.0`. Before creating the tag, set both `version` and `appVersion` in `charts/livecheck/Chart.yaml` to `0.2.0`, and update `charts/livecheck/values.yaml` only if an image tag override is needed. CI rejects release tags unless the tag and both Chart.yaml versions agree.

The default chart image tag is derived from `Chart.appVersion`. Set `image.tag` only when an explicit image tag is required; the chart's default remains reproducible across releases.