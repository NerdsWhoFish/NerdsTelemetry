# NerdsTelemetry

Shared Go telemetry for Nerds Who Fish services. The module provides OTLP/HTTP
trace export, JSON logs correlated with spans, HTTP route instrumentation and a
pgx query tracer that omits SQL and query arguments.

Import `github.com/NerdsWhoFish/NerdsTelemetry` and pin a published version in
`go.mod`. Configure private module access in development and CI before fetching
the module.

Call `telemetry.Init(ctx, serviceName, version)` once at process startup. Pass
the deployed service name and build version. This configures the global
OpenTelemetry tracer provider, propagator and default slog logger. Call the
returned shutdown function with a bounded context on exit to flush spans.
Configure the trace exporter through the existing OTLP endpoint and header
environment variables.

Wrap the HTTP router with `telemetry.HTTP`, call `telemetry.Start` for
application spans, and use `telemetry.QueryTracer{}` for pgx when applicable.
Pass the span context to slog calls for trace and span IDs in JSON logs.
