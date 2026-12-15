// Package telemetry sets up OpenTelemetry tracing from OTEL_* environment variables.
package telemetry

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/contrib/propagators/autoprop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

const (
	envOtelTracesExporter          = "OTEL_TRACES_EXPORTER"
	envOtelExporterOtlpEndpoint    = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envOtelExporterOtlpTracesEndpt = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	envOtelExporterOtlpProtocol    = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envOtelExporterOtlpTracesProto = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	envOtelTracesSampler           = "OTEL_TRACES_SAMPLER"
	envOtelTracesSamplerArg        = "OTEL_TRACES_SAMPLER_ARG"
	defaultOtlpProtocol            = "grpc"
	protocolHTTPProtobuf           = "http/protobuf"
	defaultSamplingRate            = 1.0
	samplerAlwaysOn                = "always_on"
	samplerAlwaysOff               = "always_off"
	samplerTraceIDRatio            = "traceidratio"
	samplerParentBasedAlwaysOn     = "parentbased_always_on"
	samplerParentBasedAlwaysOff    = "parentbased_always_off"
	samplerParentBasedTraceIDRatio = "parentbased_traceidratio"
)

// InitTraceProvider sets the global TracerProvider and propagator from OTEL_*
// variables. It returns nil when enabled is false.
// Without an exporter, spans still get IDs for log correlation.
func InitTraceProvider(
	ctx context.Context, enabled bool, serviceName, serviceVersion string,
) (*sdktrace.TracerProvider, error) {
	// Install the propagator first so traceparent extraction works if setup fails.
	otel.SetTextMapPropagator(autoprop.NewTextMapPropagator())

	if !enabled {
		slog.InfoContext(ctx, "OpenTelemetry tracing disabled", "tracing_enabled", false)
		return nil, nil
	}

	// Without this, the SDK writes export failures to stderr through the log package.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Warn("OpenTelemetry error", "error", err)
	}))

	exporter, err := createExporter(ctx)
	if err != nil {
		return nil, fmt.Errorf("create trace exporter: %w", err)
	}

	// WithFromEnv comes last, so OTEL_* variables override these defaults.
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
		),
		resource.WithFromEnv(),
	)
	if err != nil {
		if exporter != nil {
			if shutdownErr := exporter.Shutdown(ctx); shutdownErr != nil {
				slog.WarnContext(ctx, "shutting down trace exporter after resource error", "error", shutdownErr)
			}
		}
		return nil, fmt.Errorf("create OpenTelemetry resource: %w", err)
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(selectSampler(ctx)),
	}
	if exporter != nil {
		opts = append(opts, sdktrace.WithBatcher(exporter))
	}

	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)

	return tp, nil
}

func createExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envOtelTracesExporter))) {
	case "none":
		slog.InfoContext(ctx, "OpenTelemetry trace export disabled", "exporter", "none")
		return nil, nil
	case "console":
		exporter, err := stdouttrace.New(stdouttrace.WithWriter(os.Stdout))
		if err != nil {
			return nil, fmt.Errorf("create stdout trace exporter: %w", err)
		}
		slog.InfoContext(ctx, "OpenTelemetry trace exporter configured", "exporter", "console")
		return exporter, nil
	}

	endpoint := cmp.Or(
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpTracesEndpt)),
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpEndpoint)),
	)
	if endpoint == "" {
		slog.InfoContext(ctx, "OpenTelemetry OTLP endpoint not configured; spans will not be exported",
			"exporter", "none")
		return nil, nil
	}

	protocol := strings.ToLower(cmp.Or(
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpTracesProto)),
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpProtocol)),
	))

	var (
		exporter sdktrace.SpanExporter
		err      error
	)
	switch protocol {
	case protocolHTTPProtobuf:
		exporter, err = otlptracehttp.New(ctx)
	case defaultOtlpProtocol, "":
		protocol = defaultOtlpProtocol
		exporter, err = otlptracegrpc.New(ctx)
	default:
		slog.WarnContext(ctx, "unrecognized OTLP protocol, falling back to grpc",
			"protocol", protocol, "default", defaultOtlpProtocol)
		protocol = defaultOtlpProtocol
		exporter, err = otlptracegrpc.New(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("create OTLP exporter (protocol=%s): %w", protocol, err)
	}

	slog.InfoContext(ctx, "OpenTelemetry trace exporter configured", "exporter", "otlp", "protocol", protocol)
	return exporter, nil
}

func selectSampler(ctx context.Context) sdktrace.Sampler {
	samplerType := strings.ToLower(strings.TrimSpace(os.Getenv(envOtelTracesSampler)))
	switch samplerType {
	case samplerAlwaysOn:
		return sdktrace.AlwaysSample()
	case samplerAlwaysOff:
		return sdktrace.NeverSample()
	case samplerTraceIDRatio:
		return sdktrace.TraceIDRatioBased(parseSamplingRate(ctx))
	case samplerParentBasedAlwaysOn, "":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case samplerParentBasedAlwaysOff:
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case samplerParentBasedTraceIDRatio:
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(parseSamplingRate(ctx)))
	default:
		slog.WarnContext(ctx, "unrecognized OpenTelemetry sampler, falling back to default",
			"sampler", samplerType, "default", samplerParentBasedAlwaysOn)
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func parseSamplingRate(ctx context.Context) float64 {
	raw := strings.TrimSpace(os.Getenv(envOtelTracesSamplerArg))
	if raw == "" {
		return defaultSamplingRate
	}
	rate, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(rate >= 0.0 && rate <= 1.0) {
		slog.WarnContext(ctx, "invalid OTEL_TRACES_SAMPLER_ARG value, falling back to default",
			"value", raw, "default", defaultSamplingRate)
		return defaultSamplingRate
	}
	return rate
}
