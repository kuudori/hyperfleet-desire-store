package main

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/metrics"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/telemetry/oteltest"
)

func testServeConfig(shutdownTimeout time.Duration) config.Config {
	const listenAddr = "127.0.0.1:0"
	cfg := config.Default()
	cfg.ServerAddr = listenAddr
	cfg.HealthAddr = listenAddr
	cfg.MetricsAddr = listenAddr
	cfg.ShutdownTimeout = shutdownTimeout
	cfg.PartitionClaim = "partition"
	cfg.SweeperIdentity = "system:serviceaccount:hyperfleet:sweeper"
	cfg.WristbandIssuer = "https://issuer.example.com"
	cfg.WristbandAudience = "hyperfleet-desire-store"
	cfg.WristbandJWKSURL = "https://issuer.example.com/jwks.json"
	cfg.DB.Host = "db.example.com"
	cfg.DB.Name = "desire_store"
	cfg.DB.User = "runtime"
	cfg.DB.SSLMode = "verify-full"
	cfg.DB.CAFile = "/dev/null"
	cfg.DBMaxConcurrency = 2
	return cfg
}

func resetServeOTelGlobals(t *testing.T) {
	t.Helper()
	oteltest.ClearEnv(t)
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
}

func TestServeWith_FlushesQueuedSpansOverOTLPOnShutdown(t *testing.T) {
	resetServeOTelGlobals(t)
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	endpoint, receiver := oteltest.StartHTTPServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")

	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- serveWith(ctx, testServeConfig(2*time.Second), func(
			context.Context, config.Config, *metrics.Metrics, *slog.Logger,
		) (http.Handler, func(), error) {
			_, span := otel.Tracer("test").Start(t.Context(), "serve-queued-span")
			span.End()
			close(ready)
			return http.NewServeMux(), func() {}, nil
		})
	}()

	<-ready
	cancel()
	require.NoError(t, <-done)
	assert.Contains(t, receiver.SpanNames(), "serve-queued-span")
}

func TestServeWith_TracingDisabledExportsNoSpans(t *testing.T) {
	resetServeOTelGlobals(t)
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	endpoint, receiver := oteltest.StartHTTPServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")
	cfg := testServeConfig(2 * time.Second)
	cfg.TracingEnabled = false

	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- serveWith(ctx, cfg, func(
			context.Context, config.Config, *metrics.Metrics, *slog.Logger,
		) (http.Handler, func(), error) {
			_, span := otel.Tracer("test").Start(t.Context(), "disabled-span")
			span.End()
			close(ready)
			return http.NewServeMux(), func() {}, nil
		})
	}()

	<-ready
	cancel()
	require.NoError(t, <-done)
	assert.Empty(t, receiver.SpanNames())
}

func TestServeWith_ExhaustedShutdownBudgetBoundsFlushAndSkipsDefer(t *testing.T) {
	resetServeOTelGlobals(t)
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	r, w, err := os.Pipe()
	require.NoError(t, err)
	origStdout := os.Stdout
	os.Stdout = w

	type logEntry struct {
		Level   string `json:"level"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	flushLogs := make(chan logEntry, 4)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			var entry logEntry
			if json.Unmarshal(scanner.Bytes(), &entry) == nil && entry.Message == "flushing OpenTelemetry spans" {
				flushLogs <- entry
			}
		}
	}()
	t.Cleanup(func() {
		os.Stdout = origStdout
		_ = w.Close()
		<-scanDone
		_ = r.Close()
	})

	endpoint, receiver := oteltest.StartHTTPServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")

	const shutdownTimeout = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	releaseCleanup := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseCleanup) })
	t.Cleanup(release)
	cleanupEntered := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- serveWith(ctx, testServeConfig(shutdownTimeout), func(
			context.Context, config.Config, *metrics.Metrics, *slog.Logger,
		) (http.Handler, func(), error) {
			_, span := otel.Tracer("test").Start(t.Context(), "exhausted-budget-span")
			span.End()
			close(ready)
			return http.NewServeMux(), func() {
				close(cleanupEntered)
				<-releaseCleanup
			}, nil
		})
	}()

	<-ready
	start := time.Now()
	cancel()
	<-cleanupEntered

	runErr := <-done
	elapsed := time.Since(start)

	require.ErrorIs(t, runErr, context.DeadlineExceeded)
	assert.Less(t, elapsed, shutdownTimeout+500*time.Millisecond)
	assert.Empty(t, receiver.SpanNames(), "defer must not flush spans after Server.shutdown returns")

	// Release the API cleanup. The cleanup then calls tp.Shutdown with the expired shutdown context.
	release()
	select {
	case entry := <-flushLogs:
		assert.Equal(t, "warn", entry.Level)
		assert.Equal(t, context.DeadlineExceeded.Error(), entry.Error)
	case <-time.After(time.Second):
		t.Fatal("tp.Shutdown was not called with expired shutdown context")
	}
	_, afterSpan := otel.Tracer("test").Start(t.Context(), "after-shutdown")
	assert.False(t, afterSpan.SpanContext().IsValid(), "TracerProvider must be shut down after expired flush")
	afterSpan.End()
}
