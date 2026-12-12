# Telemetry

Cerberus emits OpenTelemetry through the shared bootstrap, `hotel`
(`github.com/hollis-labs/libs/core/util/otel`). The code is `internal/telemetry`; `cerberus serve`
starts it before the gate and the HTTP handler are built and flushes it last, after the drain.

## Turning it on

Off by default. Set either variable in the service environment:

| Variable | Effect |
|---|---|
| `HOLLIS_OTEL_ENABLED` | When set (non-blank) it decides alone: `1`/`true`/`yes`/`on` enables, anything else disables. |
| `CERBERUS_OTEL_ENABLED` | Consulted only when `HOLLIS_OTEL_ENABLED` is unset. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP HTTP endpoint (default `localhost:4318`, a local OpenTelemetry Collector). |
| `CERBERUS_ENV` | `deployment.environment` (default `development`; `HOLLIS_ENV` wins). |

A failure to initialize is logged once and leaves telemetry off; it never stops the daemon.

## What is emitted

| Signal | Name | Labels |
|---|---|---|
| Trace | one server span per HTTP request, `<METHOD> <route pattern>` | `http.route`, `http.request.method`, `http.response.status_code`; incoming W3C `traceparent` is continued |
| Metric | `hollis.http.request.count` / `.duration` | `app`, `route` (the ServeMux pattern; unrouted host paths use their first segment), `status_code` |
| Metric | `hollis.tool.call.count` / `.duration` | `app`, `tool_name` = `<connector>.<operation>`, `result` = outcome code (`ok`, `denied`, ...) |
| Metric | Go runtime (`go.*`, `process.runtime.*`) | |

Every label is bounded: no resource, session, operation or principal id is ever a label (they
stay in the audit log). Logs are not exported over OTLP: the host collector already ships the
log files, so export would duplicate every line.

## Where to look

Any OTLP backend. With a Collector feeding a Prometheus-compatible store, the series are
`hollis_http_request_*`, `hollis_tool_call_*` and the Go runtime set, with
`service_name="cerberus"`; the spans go to the trace store the Collector exports to. A
Collector `span_metrics` connector also turns the spans into request, error and latency series
per route.
