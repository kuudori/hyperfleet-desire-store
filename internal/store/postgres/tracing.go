package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	hfl "github.com/openshift-hyperfleet/hyperfleet-logger"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	tracerName   = "github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
	dbCollection = "desires"

	opSelect = "SELECT"
	opInsert = "INSERT"
	opUpdate = "UPDATE"
	opDelete = "DELETE"
)

func startSpan(ctx context.Context, op string) (context.Context, trace.Span) {
	ctx, span := otel.Tracer(tracerName).Start(
		ctx,
		op+" "+dbCollection,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			semconv.DBSystemNamePostgreSQL,
			semconv.DBOperationName(op),
			semconv.DBCollectionName(dbCollection),
		),
	)
	if sc := span.SpanContext(); sc.IsValid() {
		ctx = hfl.WithTraceID(ctx, sc.TraceID().String())
		ctx = hfl.WithSpanID(ctx, sc.SpanID().String())
	}
	return ctx, span
}

func endSpan(span trace.Span, err error) {
	if err != nil && !errors.Is(err, desire.ErrNotFound) && !errors.Is(err, pgx.ErrNoRows) {
		safeErr := storeError(err)
		span.RecordError(safeErr)
		span.SetStatus(codes.Error, safeErr.Error())
	}
	span.End()
}
