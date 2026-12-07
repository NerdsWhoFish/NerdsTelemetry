package telemetry

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collecttrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestInitExportsAllowlistedResource(t *testing.T) {
	const resourceEnv = "deployment.environment.name=production,k8s.cluster.name=talos-home,k8s.namespace.name=pressroom,service.version=stale,user.email=private@example.test"
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", resourceEnv)
	t.Setenv("OTEL_SERVICE_NAME", "stale")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "none")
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

	seen := make(chan map[string]string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var payload collecttrace.ExportTraceServiceRequest
		if err != nil || proto.Unmarshal(body, &payload) != nil || len(payload.GetResourceSpans()) != 1 {
			t.Error("expected one OTLP resource in the request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		attributes := map[string]string{}
		for _, kv := range payload.GetResourceSpans()[0].GetResource().GetAttributes() {
			attributes[kv.GetKey()] = kv.GetValue().GetStringValue()
		}
		seen <- attributes
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL+"/v1/traces")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdown, err := Init(ctx, "sample-service", "tested-build")
	if err != nil {
		t.Fatal(err)
	}
	assertResourceEnv()
	_, span := Start(ctx, "resource_probe")
	span.End()
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"service.name": "sample-service", "service.version": "tested-build",
		"deployment.environment.name": "production", "k8s.cluster.name": "talos-home", "k8s.namespace.name": "pressroom",
	}
	select {
	case got := <-seen:
		if !maps.Equal(got, want) {
			t.Errorf("exported resource = %v, want %v", got, want)
		}
	default:
		t.Fatal("export not delivered")
	}
}

func TestConcurrentResourceDetectionDuringProviderConstruction(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "custom.attribute=ambient-value")
	t.Setenv("OTEL_SERVICE_NAME", "ambient-service")
	t.Setenv("OTEL_TRACES_SAMPLER", "invalid-sampler")

	previousErrorHandler := otel.GetErrorHandler()
	t.Cleanup(func() { otel.SetErrorHandler(previousErrorHandler) })
	var detected *resource.Resource
	// The SDK reports the invalid sampler while constructing the provider.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
		result := make(chan *resource.Resource)
		go func() { result <- resource.Environment() }()
		detected = <-result
	}))
	provider := newTracerProvider("sample-service", "tested-build", nil)
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	if detected == nil {
		t.Fatal("resource detection did not run during provider construction")
	}
	for key, want := range map[attribute.Key]string{
		"custom.attribute": "ambient-value",
		"service.name":     "ambient-service",
	} {
		value, _ := detected.Set().Value(key)
		if got := value.AsString(); got != want {
			t.Errorf("concurrently detected %s = %q, want %q", key, got, want)
		}
	}
}

func TestExporterPinsTLSAndProtobuf(t *testing.T) {
	seen := make(chan bool, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var payload collecttrace.ExportTraceServiceRequest
		valid := err == nil && r.TLS != nil && r.URL.Path == "/v1/traces" && r.Header.Get("Content-Type") == "application/x-protobuf" && proto.Unmarshal(body, &payload) == nil && len(payload.ResourceSpans) == 1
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
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	_, span := provider.Tracer("test").Start(context.Background(), "probe")
	span.End()
	if err = provider.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case valid := <-seen:
		if !valid {
			t.Fatal("expected an OTLP protobuf request over TLS")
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
