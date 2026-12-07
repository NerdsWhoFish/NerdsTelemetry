// Package telemetry configures tracing and correlated logs for Go services.
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Init configures process-wide tracing and correlated JSON logging.
func Init(ctx context.Context, serviceName, version string) (func(context.Context) error, error) {
	if strings.TrimSpace(serviceName) == "" {
		return nil, errors.New("telemetry service name is required")
	}
	slog.SetDefault(slog.New(correlated{slog.NewJSONHandler(os.Stdout, nil)}))
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { slog.Error("telemetry_export_failed") }))
	otel.SetLogger(logr.Discard())
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	var exporter sdktrace.SpanExporter
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" {
		exportOptions, err := exporterOptions()
		if err != nil {
			return nil, err
		}
		httpExporter, err := otlptracehttp.New(ctx, exportOptions...)
		if err != nil {
			return nil, errors.New("invalid telemetry configuration")
		}
		exporter = httpExporter
	}
	p := newTracerProvider(serviceName, version, exporter)
	otel.SetTracerProvider(p)
	return p.Shutdown, nil
}

func newTracerProvider(serviceName, version string, exporter sdktrace.SpanExporter) *sdktrace.TracerProvider {
	r := resource.NewSchemaless(resourceAttributes(serviceName, version)...)
	opts := []sdktrace.TracerProviderOption{sdktrace.WithResource(r)}
	if exporter != nil {
		// WithResource merges environment attributes. Replace that resource at export.
		opts = append(opts, sdktrace.WithBatcher(resourceExporter{SpanExporter: exporter, resource: r}))
	}
	return sdktrace.NewTracerProvider(opts...)
}

type resourceExporter struct {
	sdktrace.SpanExporter
	resource *resource.Resource
}

func (e resourceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	outbound := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, span := range spans {
		outbound[i] = spanWithResource{ReadOnlySpan: span, resource: e.resource}
	}
	return e.SpanExporter.ExportSpans(ctx, outbound)
}

type spanWithResource struct {
	sdktrace.ReadOnlySpan
	resource *resource.Resource
}

func (s spanWithResource) Resource() *resource.Resource {
	return s.resource
}

func resourceAttributes(serviceName, version string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String("service.name", serviceName), attribute.String("service.version", version)}
	for _, entry := range strings.Split(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), ",") {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || len(value) > 100 {
			continue
		}
		switch key {
		case "deployment.environment.name", "k8s.cluster.name", "k8s.namespace.name":
			attrs = append(attrs, attribute.String(key, value))
		}
	}
	return attrs
}

func exporterOptions() ([]otlptracehttp.Option, error) {
	endpoint, err := exporterEndpoint()
	if err != nil {
		return nil, err
	}
	headers, err := exporterHeaders()
	if err != nil {
		return nil, err
	}
	return []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(endpoint),
		otlptracehttp.WithHeaders(headers),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithHTTPClient(exporterHTTPClient()),
	}, nil
}

func exporterEndpoint() (string, error) {
	raw := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	if raw == "" {
		raw = strings.TrimRight(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "/") + "/v1/traces"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid telemetry endpoint")
	}
	loopback := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !(loopback || clusterLocal(u.Hostname()))) {
		return "", errors.New("telemetry endpoint requires HTTPS")
	}
	return u.String(), nil
}

func exporterHeaders() (map[string]string, error) {
	headers := map[string]string{}
	headerConfig := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS")
	if headerConfig == "" {
		headerConfig = os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")
	}
	if headerConfig != "" {
		for _, entry := range strings.Split(headerConfig, ",") {
			key, value, ok := strings.Cut(entry, "=")
			key = strings.TrimSpace(key)
			value, decodeErr := url.PathUnescape(strings.TrimSpace(value))
			if !ok || key == "" || decodeErr != nil || strings.ContainsAny(key, " \t\r\n:") || strings.ContainsAny(value, "\r\n") {
				return nil, errors.New("invalid telemetry headers")
			}
			headers[key] = value
		}
	}
	return headers, nil
}

func exporterHTTPClient() *http.Client {
	// Use a direct transport with Go's standard TLS certificate verification.
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("telemetry redirects are disabled")
		},
	}
}

// clusterLocal allows plain HTTP to in-cluster collectors, which never leave the cluster network.
func clusterLocal(host string) bool {
	host = strings.ToLower(host)
	return host != "" && net.ParseIP(host) == nil && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster.local"))
}

// Start opens a span for a bounded operation name.
func Start(ctx context.Context, operation string) (context.Context, trace.Span) {
	return otel.Tracer("github.com/NerdsWhoFish/NerdsTelemetry").Start(ctx, operation)
}

// Failed marks the current span and emits a correlated error log.
func Failed(ctx context.Context, operation string) {
	trace.SpanFromContext(ctx).SetStatus(codes.Error, "operation_failed")
	slog.ErrorContext(ctx, "operation_failed", "operation", operation)
}

type correlated struct{ slog.Handler }

func (h correlated) Handle(ctx context.Context, r slog.Record) error {
	s := trace.SpanContextFromContext(ctx)
	if s.IsValid() {
		r.AddAttrs(slog.String("trace_id", s.TraceID().String()), slog.String("span_id", s.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}
func (h correlated) WithAttrs(a []slog.Attr) slog.Handler { return correlated{h.Handler.WithAttrs(a)} }
func (h correlated) WithGroup(n string) slog.Handler      { return correlated{h.Handler.WithGroup(n)} }

// HTTP traces requests and logs bounded route patterns and response details.
func HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := Start(ctx, "http.request")
		defer span.End()
		r = r.WithContext(ctx)
		defer func() {
			if recover() != nil {
				Failed(ctx, "http_panic")
				http.Error(w, "Internal server error", 500)
			}
		}()
		m := httpsnoop.CaptureMetrics(next, w, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		span.SetName(route)
		span.SetAttributes(attribute.String("http.route", route), attribute.Int("http.response.status_code", m.Code))
		if m.Code >= 500 {
			span.SetStatus(codes.Error, "http_failed")
		}
		if route != "GET /healthz" && route != "GET /readyz" {
			slog.InfoContext(ctx, "http_request", "route", route, "status", m.Code, "duration_ms", m.Duration.Milliseconds())
		}
	})
}

// QueryTracer traces pgx queries without recording SQL or arguments.
type QueryTracer struct{}

func (QueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	ctx, _ = Start(ctx, "db.query")
	return ctx
}
func (QueryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	s := trace.SpanFromContext(ctx)
	defer s.End()
	if d.Err != nil {
		s.SetStatus(codes.Error, "query_failed")
	}
}
