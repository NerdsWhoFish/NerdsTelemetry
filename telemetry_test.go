package telemetry

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collecttrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestConfiguredDeploymentResourceReachesSpans(t *testing.T) {
	const resourceEnv = "deployment.environment.name=production,k8s.cluster.name=talos-home,k8s.namespace.name=pressroom,service.version=stale,user.email=private@example.test"
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", resourceEnv)
	t.Setenv("OTEL_SERVICE_NAME", "stale")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	previousProvider, previousLogger := otel.GetTracerProvider(), slog.Default()
	previousPropagator, previousErrorHandler := otel.GetTextMapPropagator(), otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
		otel.SetErrorHandler(previousErrorHandler)
		slog.SetDefault(previousLogger)
	})
	assertResourceEnv := func() {
		t.Helper()
		if got := os.Getenv("OTEL_RESOURCE_ATTRIBUTES"); got != resourceEnv {
			t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q, want %q", got, resourceEnv)
		}
		if got := os.Getenv("OTEL_SERVICE_NAME"); got != "stale" {
			t.Errorf("OTEL_SERVICE_NAME = %q, want stale", got)
		}
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "invalid-endpoint")
	if _, err := Init(context.Background(), "sample-service", "tested-build"); err == nil {
		t.Fatal("Init accepted an invalid endpoint")
	}
	assertResourceEnv()

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	shutdown, err := Init(context.Background(), "sample-service", "tested-build")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })
	assertResourceEnv()
	recorder := tracetest.NewSpanRecorder()
	otel.GetTracerProvider().(*sdktrace.TracerProvider).RegisterSpanProcessor(recorder)
	_, span := Start(context.Background(), "resource_probe")
	span.End()
	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want one", len(spans))
	}
	attributes := map[string]string{}
	for _, value := range spans[0].Resource().Attributes() {
		attributes[string(value.Key)] = value.Value.AsString()
	}
	for key, want := range map[string]string{
		"service.name": "sample-service", "service.version": "tested-build",
		"deployment.environment.name": "production", "k8s.cluster.name": "talos-home", "k8s.namespace.name": "pressroom",
	} {
		if got := attributes[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if _, exists := attributes["user.email"]; exists {
		t.Fatal("ambient identity leaked into resource")
	}
}

func TestExporterPinsTLSProtobufAndResourcePrivacy(t *testing.T) {
	seen := make(chan bool, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var payload collecttrace.ExportTraceServiceRequest
		valid := err == nil && r.TLS != nil && r.URL.Path == "/v1/traces" && r.Header.Get("Content-Type") == "application/x-protobuf" && proto.Unmarshal(body, &payload) == nil && len(payload.ResourceSpans) == 1
		if valid {
			for _, kv := range payload.ResourceSpans[0].Resource.Attributes {
				if kv.Key == "user.email" {
					valid = false
				}
			}
		}
		seen <- valid
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(200)
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "user.email=private@example.test")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	previousTransport := http.DefaultTransport
	http.DefaultTransport = struct{ http.RoundTripper }{previousTransport}
	t.Cleanup(func() { http.DefaultTransport = previousTransport })

	opts, err := exporterOptions()
	if err != nil {
		t.Fatal(err)
	}
	opts = append(opts, otlptracehttp.WithHTTPClient(server.Client()))
	exporter, err := otlptracehttp.New(context.Background(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	_, span := provider.Tracer("test").Start(context.Background(), "probe")
	span.End()
	if err = provider.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case valid := <-seen:
		if !valid {
			t.Fatal("transport or privacy contract violated")
		}
	default:
		t.Fatal("export not delivered")
	}
}

func TestExporterHTTPClientIgnoresApplicationTLSSettings(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()

	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })

	client := exporterHTTPClient()
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get(server.URL)
	if resp != nil {
		resp.Body.Close()
	}
	var unknownAuthority x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuthority) {
		t.Fatalf("got %v, want an unknown certificate authority error", err)
	}
}

func TestExporterEndpointSchemes(t *testing.T) {
	cases := map[string]bool{
		"http://alloy.monitoring.svc.cluster.local:4318": true,
		"http://alloy.monitoring.svc:4318":               true,
		"http://alloy:4318":                              true,
		"http://127.0.0.1:4318":                          true,
		"https://otlp.example.com":                       true,
		"http://otlp.example.com":                        false,
		"http://10.0.0.5:4318":                           false,
	}
	for endpoint, ok := range cases {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
		if _, err := exporterOptions(); (err == nil) != ok {
			t.Errorf("%s: got err %v, want ok=%v", endpoint, err, ok)
		}
	}
}

func TestInitRequiresServiceName(t *testing.T) {
	_, err := Init(context.Background(), " ", "tested-build")
	if err == nil {
		t.Fatal("Init accepted a blank service name")
	}
}

func TestLogCorrelatesWithCurrentSpan(t *testing.T) {
	provider := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	ctx, span := provider.Tracer("test").Start(context.Background(), "probe")
	defer span.End()

	var output bytes.Buffer
	logger := slog.New(correlated{slog.NewJSONHandler(&output, nil)})
	logger.InfoContext(ctx, "probe")
	var entry map[string]string
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	spanContext := trace.SpanContextFromContext(ctx)
	if entry["trace_id"] != spanContext.TraceID().String() || entry["span_id"] != spanContext.SpanID().String() {
		t.Fatalf("log does not match span: %s", output.String())
	}
}
