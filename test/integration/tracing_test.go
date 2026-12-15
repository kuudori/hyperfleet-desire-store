//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	hfl "github.com/openshift-hyperfleet/hyperfleet-logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	apierrors "github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/errors"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
)

func TestTracingEndToEnd(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	pool := f.runtime(t, 2)

	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	var logBuf bytes.Buffer
	logger := slog.New(hfl.NewHandler(
		"hyperfleet-desire-store",
		"test",
		hfl.WithLevel(slog.LevelDebug),
		hfl.WithFormat(hfl.FormatJSON),
		hfl.WithOutput(&logBuf),
	))

	api := mountAPI(t, pool, time.Second, 5*time.Second, withMountLogger(logger))
	adapterToken := api.token(t, auth.ClassFleetScoped, adapter, partition)
	applierToken := api.token(t, auth.ClassRemoteApplier, applier, partition)
	applyPath := base + "/apply::configmaps:default:demo"
	applyStatusPath := applyPath + "/status"
	updatedBody := fmtApplyUpdate(applyBody("demo"), 1)
	statusBody := `{"version":2,"status":{"conditions":[{"type":"Successful","status":"True",` +
		`"reason":"Applied","message":"applied","lastTransitionTime":"2026-11-12T10:00:00Z","observedGeneration":2}]}}`

	steps := []struct {
		name           string
		method         string
		path           string
		token          string
		body           string
		wantStatus     int
		wantServerName string
		wantDBOps      []string
	}{
		{
			name:           "put_create",
			method:         http.MethodPut,
			path:           applyPath,
			token:          adapterToken,
			body:           applyBody("demo"),
			wantStatus:     http.StatusCreated,
			wantServerName: "PUT /api/hyperfleet/desire-store/v1/partitions/{partition}/desires/{id}",
			wantDBOps:      []string{"SELECT", "INSERT"},
		},
		{
			name:           "get_one",
			method:         http.MethodGet,
			path:           applyPath,
			token:          adapterToken,
			wantStatus:     http.StatusOK,
			wantServerName: "GET /api/hyperfleet/desire-store/v1/partitions/{partition}/desires/{id}",
			wantDBOps:      []string{"SELECT"},
		},
		{
			name:           "put_update",
			method:         http.MethodPut,
			path:           applyPath,
			token:          adapterToken,
			body:           updatedBody,
			wantStatus:     http.StatusOK,
			wantServerName: "PUT /api/hyperfleet/desire-store/v1/partitions/{partition}/desires/{id}",
			wantDBOps:      []string{"SELECT", "UPDATE"},
		},
		{
			name:           "put_status",
			method:         http.MethodPut,
			path:           applyStatusPath,
			token:          applierToken,
			body:           statusBody,
			wantStatus:     http.StatusNoContent,
			wantServerName: "PUT /api/hyperfleet/desire-store/v1/partitions/{partition}/desires/{id}/status",
			wantDBOps:      []string{"SELECT", "UPDATE"},
		},
		{
			name:           "list_references",
			method:         http.MethodGet,
			path:           base,
			token:          adapterToken,
			wantStatus:     http.StatusOK,
			wantServerName: "GET /api/hyperfleet/desire-store/v1/partitions/{partition}/desires",
			wantDBOps:      []string{"SELECT"},
		},
		{
			name:           "delete_one",
			method:         http.MethodDelete,
			path:           applyPath + "?version=3",
			token:          adapterToken,
			wantStatus:     http.StatusNoContent,
			wantServerName: "DELETE /api/hyperfleet/desire-store/v1/partitions/{partition}/desires/{id}",
			wantDBOps:      []string{"SELECT", "DELETE"},
		},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			exporter.Reset()
			res := api.do(t.Context(), step.method, step.path, step.token, step.body)
			require.Equal(t, step.wantStatus, res.Code, res.Body.String())

			spans := exporter.GetSpans()
			serverSpan := findServerSpan(t, spans, step.wantServerName)
			for _, wantOp := range step.wantDBOps {
				assertChildDBSpan(t, spans, serverSpan.SpanContext, wantOp)
			}
		})
	}

	t.Run("missing_desire_correlates_problem_and_log_without_traceparent", func(t *testing.T) {
		exporter.Reset()
		logBuf.Reset()
		res := api.do(t.Context(), http.MethodGet, applyPath, adapterToken, "")
		doc := expect(t, res, http.StatusNotFound, apierrors.CodeNotFound)

		spans := exporter.GetSpans()
		serverSpan := findServerSpan(t, spans, "GET /api/hyperfleet/desire-store/v1/partitions/{partition}/desires/{id}")
		assertChildDBSpan(t, spans, serverSpan.SpanContext, "SELECT")

		assert.Equal(t, serverSpan.SpanContext.TraceID().String(), doc["trace_id"])

		var records []map[string]any
		for line := range strings.SplitSeq(strings.TrimSpace(logBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &rec))
			records = append(records, rec)
		}
		require.NotEmpty(t, records)
		for _, rec := range records {
			assert.Equal(t, serverSpan.SpanContext.TraceID().String(), rec["trace_id"])
			assert.Equal(t, serverSpan.SpanContext.SpanID().String(), rec["span_id"])
		}
	})

	t.Run("delete_by_prefix_emits_child_db_span", func(t *testing.T) {
		exporter.Reset()
		store := postgres.New(pool)
		parentCtx, parentSpan := otel.Tracer("test").Start(t.Context(), "sweeper-prefix-delete")
		err := store.DeleteByPrefix(parentCtx, partition, desire.PrefixSelector{Namespace: "default"})
		require.NoError(t, err)
		parentSpan.End()

		spans := exporter.GetSpans()
		assertChildDBSpan(t, spans, parentSpan.SpanContext(), "DELETE")
	})
}

func fmtApplyUpdate(body string, version int64) string {
	return `{"version":` + strconv.FormatInt(version, 10) + `,` + strings.TrimPrefix(body, "{")
}

func findServerSpan(t *testing.T, spans tracetest.SpanStubs, wantName string) tracetest.SpanStub {
	t.Helper()
	i := slices.IndexFunc(spans, func(s tracetest.SpanStub) bool {
		return s.SpanKind == trace.SpanKindServer && s.Name == wantName
	})
	if i < 0 {
		t.Fatalf("server span %q not found in %d spans", wantName, len(spans))
	}
	return spans[i]
}

func assertChildDBSpan(t *testing.T, spans tracetest.SpanStubs, parent trace.SpanContext, wantOp string) {
	t.Helper()
	wantName := wantOp + " desires"
	i := slices.IndexFunc(spans, func(s tracetest.SpanStub) bool {
		return s.SpanKind == trace.SpanKindClient && s.Name == wantName &&
			s.SpanContext.TraceID() == parent.TraceID() && s.Parent.SpanID() == parent.SpanID()
	})
	if i < 0 {
		t.Fatalf("child DB span %q under parent %s not found", wantName, parent.SpanID())
	}
	attrs := make(map[attribute.Key]string)
	for _, kv := range spans[i].Attributes {
		attrs[kv.Key] = kv.Value.AsString()
	}
	assert.Equal(t, "postgresql", attrs[semconv.DBSystemNameKey])
	assert.Equal(t, wantOp, attrs[semconv.DBOperationNameKey])
	assert.Equal(t, "desires", attrs[semconv.DBCollectionNameKey])
}
