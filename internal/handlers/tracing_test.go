package handlers

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	hfl "github.com/openshift-hyperfleet/hyperfleet-logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/propagators/autoprop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const traceparentHeader = "traceparent"

type tracedLogRecord struct {
	Level   string `json:"level"`
	Msg     string `json:"msg"`
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
}

func setupTracingTest(t *testing.T, prop propagation.TextMapPropagator) (*tracetest.InMemoryExporter, *bytes.Buffer) {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(prop)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	return exporter, &bytes.Buffer{}
}

func newTracedTestAPI(t *testing.T, logBuf *bytes.Buffer) *testAPI {
	t.Helper()
	logger := slog.New(hfl.NewHandler(
		"hyperfleet-desire-store",
		"test",
		hfl.WithLevel(slog.LevelDebug),
		hfl.WithFormat(hfl.FormatJSON),
		hfl.WithOutput(logBuf),
	))
	return newTestAPI(t, func(o *apiOptions) {
		o.logger = logger
	})
}

func decodeTracedLogs(t *testing.T, buf *bytes.Buffer) []tracedLogRecord {
	t.Helper()
	var records []tracedLogRecord
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec tracedLogRecord
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		records = append(records, rec)
	}
	return records
}

func spanAttr(span tracetest.SpanStub, key attribute.Key) (string, bool) {
	i := slices.IndexFunc(span.Attributes, func(kv attribute.KeyValue) bool { return kv.Key == key })
	if i < 0 {
		return "", false
	}
	return span.Attributes[i].Value.AsString(), true
}

func TestTraceRequests_AllRoutesAndRejections(t *testing.T) {
	exporter, logBuf := setupTracingTest(t, propagation.TraceContext{})
	a := newTracedTestAPI(t, logBuf)
	adapter := a.adapter(t)
	applier := a.applier(t)

	// Seed an apply desire so GET, PUT status, and DELETE exercise matched routes.
	res := a.do(t, http.MethodPut, desirePath(applyID), adapter, applyBody("coredns"))
	res.expect(t, http.StatusCreated, "")
	created := res.object(t)
	ver := numberField(t, created, fieldVersion)

	exporter.Reset()

	tests := []struct {
		name      string
		method    string
		path      string
		token     string
		body      string
		wantName  string
		wantRoute string
	}{
		{
			name:      "list_desires",
			method:    http.MethodGet,
			path:      listPath(),
			token:     adapter,
			wantName:  "GET " + desiresPath,
			wantRoute: desiresPath,
		},
		{
			name:      "get_desire",
			method:    http.MethodGet,
			path:      desirePath(applyID),
			token:     adapter,
			wantName:  "GET " + desiresPath + "/{id}",
			wantRoute: desiresPath + "/{id}",
		},
		{
			name:      "put_desire",
			method:    http.MethodPut,
			path:      desirePath(applyID),
			token:     adapter,
			body:      withVersion(applyBody("coredns"), ver),
			wantName:  "PUT " + desiresPath + "/{id}",
			wantRoute: desiresPath + "/{id}",
		},
		{
			name:      "put_desire_status",
			method:    http.MethodPut,
			path:      statusPath(applyID),
			token:     applier,
			body:      appliedStatus(ver + 1),
			wantName:  "PUT " + desiresPath + "/{id}/status",
			wantRoute: desiresPath + "/{id}/status",
		},
		{
			name:      "delete_desire",
			method:    http.MethodDelete,
			path:      desirePath(applyID),
			token:     adapter,
			wantName:  "DELETE " + desiresPath + "/{id}",
			wantRoute: desiresPath + "/{id}",
		},
		{
			name:      "unauthenticated_401_on_matched_route",
			method:    http.MethodGet,
			path:      desirePath(applyID),
			token:     "",
			wantName:  "GET " + desiresPath + "/{id}",
			wantRoute: desiresPath + "/{id}",
		},
		{
			name:      "validation_400_on_matched_route",
			method:    http.MethodPut,
			path:      desirePath(applyID),
			token:     adapter,
			body:      `{"kubeContent":{}}`,
			wantName:  "PUT " + desiresPath + "/{id}",
			wantRoute: desiresPath + "/{id}",
		},
		{
			name:     "unknown_404_never_uses_raw_path",
			method:   http.MethodGet,
			path:     "/api/hyperfleet/desire-store/v2/partitions/mc-01/secret-raw-path",
			token:    adapter,
			wantName: "GET",
		},
		{
			name:     "method_not_allowed_405_never_uses_raw_path",
			method:   http.MethodPost,
			path:     listPath(),
			token:    adapter,
			wantName: "POST",
		},
		{
			name:     "unknown_method_uses_bounded_http_name",
			method:   "BREW",
			path:     listPath(),
			token:    adapter,
			wantName: "HTTP",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			exporter.Reset()
			a.do(t, tc.method, tc.path, tc.token, tc.body)

			spans := exporter.GetSpans()
			require.Len(t, spans, 1)
			span := spans[0]
			assert.Equal(t, trace.SpanKindServer, span.SpanKind)
			assert.Equal(t, tc.wantName, span.Name)
			assert.NotContains(t, span.Name, testPartition)
			assert.NotContains(t, span.Name, applyID)
			assert.NotContains(t, span.Name, "secret-raw-path")

			route, hasRoute := spanAttr(span, semconv.HTTPRouteKey)
			if tc.wantRoute != "" {
				assert.True(t, hasRoute)
				assert.Equal(t, tc.wantRoute, route)
			} else {
				assert.False(t, hasRoute)
			}
		})
	}
}

func TestTraceRequests_CorrelationWithoutTraceparent(t *testing.T) {
	exporter, logBuf := setupTracingTest(t, propagation.TraceContext{})
	a := newTracedTestAPI(t, logBuf)

	res := a.do(t, http.MethodGet, desirePath(applyID), a.adapter(t), "")
	problem := res.problem(t)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	sc := spans[0].SpanContext
	require.True(t, sc.IsValid())
	assert.Equal(t, sc.TraceID().String(), problem.TraceID)

	records := decodeTracedLogs(t, logBuf)
	require.NotEmpty(t, records)
	for _, rec := range records {
		assert.Equal(t, sc.TraceID().String(), rec.TraceID)
		assert.Equal(t, sc.SpanID().String(), rec.SpanID)
	}
}

func TestTraceRequests_CorrelationWithTraceparent(t *testing.T) {
	exporter, logBuf := setupTracingTest(t, propagation.TraceContext{})
	a := newTracedTestAPI(t, logBuf)

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const incomingSpanID = "00f067aa0ba902b7"

	res := a.do(t, http.MethodGet, desirePath(applyID), a.adapter(t), "", [2]string{traceparentHeader, traceparent})
	problem := res.problem(t)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	sc := spans[0].SpanContext
	assert.Equal(t, incomingTraceID, sc.TraceID().String())
	assert.NotEqual(t, incomingSpanID, sc.SpanID().String())
	assert.Equal(t, incomingSpanID, spans[0].Parent.SpanID().String())
	assert.Equal(t, incomingTraceID, problem.TraceID)

	records := decodeTracedLogs(t, logBuf)
	require.NotEmpty(t, records)
	for _, rec := range records {
		assert.Equal(t, incomingTraceID, rec.TraceID)
		assert.Equal(t, sc.SpanID().String(), rec.SpanID)
	}
}

func TestTraceRequests_TracingDisabledKeepsIncomingTraceID(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(noop.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	logBuf := &bytes.Buffer{}
	a := newTracedTestAPI(t, logBuf)

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	res := a.do(t, http.MethodGet, desirePath(applyID), a.adapter(t), "", [2]string{traceparentHeader, traceparent})
	assert.Equal(t, incomingTraceID, res.problem(t).TraceID)

	records := decodeTracedLogs(t, logBuf)
	require.NotEmpty(t, records)
	for _, rec := range records {
		assert.Equal(t, incomingTraceID, rec.TraceID)
	}
}

func TestTraceRequests_PropagatorsNone(t *testing.T) {
	t.Setenv("OTEL_PROPAGATORS", "none")
	exporter, logBuf := setupTracingTest(t, autoprop.NewTextMapPropagator())
	a := newTracedTestAPI(t, logBuf)

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"

	res := a.do(t, http.MethodGet, desirePath(applyID), a.adapter(t), "", [2]string{traceparentHeader, traceparent})
	problem := res.problem(t)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	sc := spans[0].SpanContext
	require.True(t, sc.IsValid())
	assert.NotEqual(t, incomingTraceID, sc.TraceID().String())
	assert.Equal(t, sc.TraceID().String(), problem.TraceID)

	records := decodeTracedLogs(t, logBuf)
	require.NotEmpty(t, records)
	for _, rec := range records {
		assert.Equal(t, sc.TraceID().String(), rec.TraceID)
		assert.Equal(t, sc.SpanID().String(), rec.SpanID)
	}
}
