# NerdsTelemetry

Shared Go telemetry for Nerds Who Fish services. The module provides OTLP/HTTP
trace export, JSON logs correlated with spans, HTTP route instrumentation and a
pgx query tracer that omits SQL and query arguments.

From your Go module, run the following command to pin v0.1.0 in `go.mod`.

```sh
go get github.com/NerdsWhoFish/NerdsTelemetry@v0.1.0
```

Import `github.com/NerdsWhoFish/NerdsTelemetry` in your Go code. The default Go
module proxy serves this public release without credentials or a `GOPRIVATE`
entry for the module, both locally and in CI.

Call `telemetry.Init(ctx, serviceName, version)` once at process startup. Pass
the deployed service name and build version. This configures the global
OpenTelemetry tracer provider, propagator and default slog logger. Call the
returned shutdown function with a bounded context on exit to flush spans.

An OTLP/HTTP exporter is attached when either endpoint variable has a non-empty
value. `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` takes precedence and defaults to
`/` when its path is omitted. Otherwise, the module appends `/v1/traces` to
`OTEL_EXPORTER_OTLP_ENDPOINT` after trimming trailing slashes. The OpenTelemetry
HTTP exporter decodes the endpoint path before building the request, so an
escaped slash (`%2F`) becomes a path separator. Use a collector ingestion route
that works with the decoded path.

For a local collector with an OTLP/HTTP receiver listening on port 4318, set
`OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`. Spans are sent to
`http://localhost:4318/v1/traces`. The equivalent trace-specific setting is
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://localhost:4318/v1/traces`. Use HTTPS
for endpoints outside loopback and cluster-local hosts.

For optional request headers, set `OTEL_EXPORTER_OTLP_TRACES_HEADERS` or use
`OTEL_EXPORTER_OTLP_HEADERS` as a fallback when the trace-specific value is
empty. Use comma-separated `key=value` pairs and percent-encode commas in
values as `%2C`.

Wrap the HTTP router with `telemetry.HTTP`, call `telemetry.Start` for
application spans, and use `telemetry.QueryTracer{}` for pgx when applicable.
Pass the span context to slog calls for trace and span IDs in JSON logs.
