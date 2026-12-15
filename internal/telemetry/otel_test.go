package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/telemetry/oteltest"
)

type logRecord struct {
	Level    string `json:"level"`
	Msg      string `json:"msg"`
	Exporter string `json:"exporter"`
	Protocol string `json:"protocol"`
	Error    string `json:"error"`
}

func captureDefaultLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func resetOTelGlobals(t *testing.T) {
	t.Helper()
	oteltest.ClearEnv(t)
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
}

func decodeLogRecords(t *testing.T, buf *bytes.Buffer) []logRecord {
	t.Helper()
	var records []logRecord
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec logRecord
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		records = append(records, rec)
	}
	return records
}

func resourceAttrs(t *testing.T, tp *sdktrace.TracerProvider) map[attribute.Key]string {
	t.Helper()
	_, span := tp.Tracer("test").Start(t.Context(), "op")
	defer span.End()
	ro, ok := span.(sdktrace.ReadOnlySpan)
	require.True(t, ok, "expected ReadOnlySpan from SDK TracerProvider")
	out := make(map[attribute.Key]string)
	for _, kv := range ro.Resource().Attributes() {
		out[kv.Key] = kv.Value.AsString()
	}
	return out
}

func TestInitTraceProvider_DefaultResourceAndNoEndpoint(t *testing.T) {
	resetOTelGlobals(t)
	logBuf := captureDefaultLogger(t)

	tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
	require.NoError(t, err)
	require.NotNil(t, tp)
	t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })

	attrs := resourceAttrs(t, tp)
	assert.Equal(t, "hyperfleet-desire-store", attrs[semconv.ServiceNameKey])
	assert.Equal(t, "1.2.3", attrs[semconv.ServiceVersionKey])

	_, span := otel.Tracer("test").Start(t.Context(), "no-exporter-span")
	assert.True(t, span.SpanContext().IsValid(), "spans must still get valid trace_id/span_id without an exporter")
	span.End()

	records := decodeLogRecords(t, logBuf)
	require.NotEmpty(t, records)
	assert.Equal(t, "INFO", records[0].Level)
	assert.Equal(t, "none", records[0].Exporter)
}

func TestInitTraceProvider_EnvOverridesResource(t *testing.T) {
	resetOTelGlobals(t)
	captureDefaultLogger(t)
	t.Setenv("OTEL_SERVICE_NAME", "custom-service")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=staging,team=core")

	tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
	require.NoError(t, err)
	require.NotNil(t, tp)
	t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })

	attrs := resourceAttrs(t, tp)
	assert.Equal(t, "custom-service", attrs[semconv.ServiceNameKey])
	assert.Equal(t, "staging", attrs[attribute.Key("deployment.environment.name")])
	assert.Equal(t, "core", attrs[attribute.Key("team")])
}

func TestInitTraceProvider_TracingDisabled(t *testing.T) {
	resetOTelGlobals(t)
	otel.SetTracerProvider(noop.NewTracerProvider())
	endpoint, receiver := oteltest.StartGRPCServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)

	tp, err := InitTraceProvider(t.Context(), false, "hyperfleet-desire-store", "1.2.3")
	require.NoError(t, err)
	assert.Nil(t, tp)
	_, span := otel.Tracer("test").Start(t.Context(), "disabled")
	assert.False(t, span.SpanContext().IsValid())
	span.End()
	assert.Empty(t, receiver.SpanNames())

	// The propagator is still installed, so an incoming traceparent is read.
	assert.Contains(t, otel.GetTextMapPropagator().Fields(), "traceparent")
}

func TestInitTraceProvider_PropagatorsNone(t *testing.T) {
	resetOTelGlobals(t)
	captureDefaultLogger(t)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	headers := http.Header{}
	headers.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	preCtx := otel.GetTextMapPropagator().Extract(t.Context(), propagation.HeaderCarrier(headers))
	require.True(t, trace.SpanContextFromContext(preCtx).IsValid(),
		"precondition: TraceContext propagator must extract sample header")

	t.Setenv("OTEL_PROPAGATORS", "none")

	tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
	require.NoError(t, err)
	require.NotNil(t, tp)
	t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })

	postCtx := otel.GetTextMapPropagator().Extract(t.Context(), propagation.HeaderCarrier(headers))
	assert.Empty(t, otel.GetTextMapPropagator().Fields())
	assert.False(t, trace.SpanContextFromContext(postCtx).IsValid(),
		"OTEL_PROPAGATORS=none must replace active propagator so incoming traceparent is ignored")
}

func TestInitTraceProvider_ResourceErrorStillInstallsPropagator(t *testing.T) {
	resetOTelGlobals(t)
	captureDefaultLogger(t)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())

	headers := http.Header{}
	headers.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	preCtx := otel.GetTextMapPropagator().Extract(t.Context(), propagation.HeaderCarrier(headers))
	require.False(t, trace.SpanContextFromContext(preCtx).IsValid(),
		"precondition: no-op propagator must not extract sample header")

	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "malformed_pair_without_equals")
	t.Setenv("OTEL_PROPAGATORS", "")

	tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
	require.Error(t, err)
	assert.Nil(t, tp)

	ctx := otel.GetTextMapPropagator().Extract(t.Context(), propagation.HeaderCarrier(headers))
	sc := trace.SpanContextFromContext(ctx)
	assert.True(t, sc.IsValid())
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", sc.TraceID().String())
}

func TestInitTraceProvider_Exporters(t *testing.T) {
	t.Run("console_flushes_on_shutdown", func(t *testing.T) {
		resetOTelGlobals(t)
		logBuf := captureDefaultLogger(t)
		t.Setenv("OTEL_TRACES_EXPORTER", "console")

		r, w, err := os.Pipe()
		require.NoError(t, err)
		origStdout := os.Stdout
		os.Stdout = w
		t.Cleanup(func() { os.Stdout = origStdout })

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "console-export-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))
		require.NoError(t, w.Close())
		os.Stdout = origStdout

		out, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		assert.Contains(t, string(out), "console-export-span")

		records := decodeLogRecords(t, logBuf)
		require.NotEmpty(t, records)
		assert.Equal(t, "console", records[0].Exporter)
	})

	t.Run("otlp_grpc_default_flushes_on_shutdown", func(t *testing.T) {
		resetOTelGlobals(t)
		logBuf := captureDefaultLogger(t)

		endpoint, receiver := oteltest.StartGRPCServer(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "grpc-export-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))

		assert.Contains(t, receiver.SpanNames(), "grpc-export-span")

		records := decodeLogRecords(t, logBuf)
		require.NotEmpty(t, records)
		assert.Equal(t, "otlp", records[0].Exporter)
		assert.Equal(t, "grpc", records[0].Protocol)
	})

	t.Run("otlp_http_protobuf_flushes_on_shutdown", func(t *testing.T) {
		resetOTelGlobals(t)
		logBuf := captureDefaultLogger(t)

		endpoint, receiver := oteltest.StartHTTPServer(t)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "http-export-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))

		assert.Contains(t, receiver.SpanNames(), "http-export-span")

		records := decodeLogRecords(t, logBuf)
		require.NotEmpty(t, records)
		assert.Equal(t, "otlp", records[0].Exporter)
		assert.Equal(t, "http/protobuf", records[0].Protocol)
	})

	t.Run("otlp_unknown_protocol_falls_back_to_grpc", func(t *testing.T) {
		resetOTelGlobals(t)
		logBuf := captureDefaultLogger(t)

		endpoint, receiver := oteltest.StartGRPCServer(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "bogus")

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "fallback-grpc-export-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))

		assert.Contains(t, receiver.SpanNames(), "fallback-grpc-export-span")

		records := decodeLogRecords(t, logBuf)
		require.Len(t, records, 2)
		assert.Equal(t, "WARN", records[0].Level)
		assert.Equal(t, "INFO", records[1].Level)
		assert.Equal(t, "grpc", records[1].Protocol)
	})

	t.Run("exporter_none_ignores_endpoint", func(t *testing.T) {
		resetOTelGlobals(t)
		logBuf := captureDefaultLogger(t)

		endpoint, receiver := oteltest.StartGRPCServer(t)
		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "none-export-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))

		assert.Empty(t, receiver.SpanNames())
		records := decodeLogRecords(t, logBuf)
		require.NotEmpty(t, records)
		assert.Equal(t, "none", records[0].Exporter)
	})

	t.Run("traces_endpoint_overrides_generic_endpoint", func(t *testing.T) {
		resetOTelGlobals(t)

		genericEndpoint, genericReceiver := oteltest.StartGRPCServer(t)
		tracesEndpoint, tracesReceiver := oteltest.StartGRPCServer(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", genericEndpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tracesEndpoint)

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "traces-endpoint-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))

		assert.Contains(t, tracesReceiver.SpanNames(), "traces-endpoint-span")
		assert.Empty(t, genericReceiver.SpanNames())
	})

	t.Run("traces_protocol_overrides_generic_protocol", func(t *testing.T) {
		resetOTelGlobals(t)
		logBuf := captureDefaultLogger(t)

		endpoint, receiver := oteltest.StartHTTPServer(t)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")

		tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
		require.NoError(t, err)
		require.NotNil(t, tp)

		_, span := otel.Tracer("test").Start(t.Context(), "traces-protocol-span")
		span.End()
		require.NoError(t, tp.Shutdown(t.Context()))

		assert.Contains(t, receiver.SpanNames(), "traces-protocol-span")
		records := decodeLogRecords(t, logBuf)
		require.NotEmpty(t, records)
		assert.Equal(t, "http/protobuf", records[0].Protocol)
	})
}

func TestInitTraceProvider_RoutesSDKErrorsToSlog(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_TRACES_EXPORTER", "none")

	tp, err := InitTraceProvider(t.Context(), true, "hyperfleet-desire-store", "1.2.3")
	require.NoError(t, err)
	require.NotNil(t, tp)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	logBuf := captureDefaultLogger(t)
	otel.Handle(errors.New("export failed"))

	records := decodeLogRecords(t, logBuf)
	require.Len(t, records, 1)
	assert.Equal(t, "WARN", records[0].Level)
	assert.Equal(t, "OpenTelemetry error", records[0].Msg)
	assert.Equal(t, "export failed", records[0].Error)
}

func TestSelectSampler(t *testing.T) {
	tests := []struct {
		name        string
		sampler     string
		arg         string
		wantSampled bool
		wantWarnLog bool
	}{
		{name: "default_parentbased_always_on", wantSampled: true},
		{name: "always_on", sampler: "always_on", wantSampled: true},
		{name: "always_off", sampler: "always_off", wantSampled: false},
		{name: "parentbased_always_off", sampler: "parentbased_always_off", wantSampled: false},
		{name: "traceidratio_zero", sampler: samplerTraceIDRatio, arg: "0.0", wantSampled: false},
		{name: "parentbased_traceidratio_one", sampler: samplerParentBasedTraceIDRatio, arg: "1.0", wantSampled: true},
		{
			name:        "invalid_arg_falls_back_to_one",
			sampler:     samplerTraceIDRatio,
			arg:         "not-a-float",
			wantSampled: true,
			wantWarnLog: true,
		},
		{
			name:        "negative_arg_falls_back_to_one",
			sampler:     samplerTraceIDRatio,
			arg:         "-0.1",
			wantSampled: true,
			wantWarnLog: true,
		},
		{
			name:        "nan_arg_falls_back_to_one",
			sampler:     samplerTraceIDRatio,
			arg:         "NaN",
			wantSampled: true,
			wantWarnLog: true,
		},
		{
			name:        "out_of_range_arg_falls_back_to_one",
			sampler:     samplerTraceIDRatio,
			arg:         "1.5",
			wantSampled: true,
			wantWarnLog: true,
		},
		{name: "unknown_sampler_falls_back_to_default", sampler: "bogus", wantSampled: true, wantWarnLog: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureDefaultLogger(t)
			t.Setenv("OTEL_TRACES_SAMPLER", tc.sampler)
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tc.arg)

			sampler := selectSampler(t.Context())
			res := sampler.ShouldSample(sdktrace.SamplingParameters{
				ParentContext: t.Context(),
				Name:          "op",
			})
			if tc.wantSampled {
				assert.Equal(t, sdktrace.RecordAndSample, res.Decision)
			} else {
				assert.Equal(t, sdktrace.Drop, res.Decision)
			}
			records := decodeLogRecords(t, logBuf)
			if tc.wantWarnLog {
				require.NotEmpty(t, records)
				assert.Equal(t, "WARN", records[0].Level)
			} else {
				assert.Empty(t, records)
			}
		})
	}
}
