package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	hfl "github.com/openshift-hyperfleet/hyperfleet-logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
)

type stubRow struct {
	err error
}

func (r stubRow) Scan(...any) error { return r.err }

type stubRows struct {
	pgx.Rows
	err error
}

func (r stubRows) Close()            {}
func (r stubRows) Err() error        { return r.err }
func (r stubRows) Next() bool        { return false }
func (r stubRows) Scan(...any) error { return r.err }

type stubDB struct {
	rowErr   error
	queryErr error
	lastCtx  context.Context
}

func (d *stubDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return nil, errors.New("not implemented")
}

func (d *stubDB) Exec(ctx context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	d.lastCtx = ctx
	return pgconn.CommandTag{}, nil
}

func (d *stubDB) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	d.lastCtx = ctx
	if d.queryErr != nil {
		return nil, d.queryErr
	}
	return stubRows{}, nil
}

func (d *stubDB) QueryRow(ctx context.Context, _ string, _ ...any) pgx.Row {
	d.lastCtx = ctx
	return stubRow{err: d.rowErr}
}

type stubTx struct {
	pgx.Tx
	execTag pgconn.CommandTag
	execErr error
	lastCtx context.Context
}

func (tx *stubTx) Exec(ctx context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	tx.lastCtx = ctx
	return tx.execTag, tx.execErr
}

func setupPostgresTracingTest(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })
	return exporter
}

func assertDBSpanAttrs(t *testing.T, span tracetest.SpanStub, wantOp string) {
	t.Helper()
	assert.Equal(t, trace.SpanKindClient, span.SpanKind)
	assert.Equal(t, wantOp+" desires", span.Name)
	attrs := make(map[attribute.Key]string)
	for _, kv := range span.Attributes {
		attrs[kv.Key] = kv.Value.AsString()
	}
	assert.Equal(t, "postgresql", attrs[semconv.DBSystemNameKey])
	assert.Equal(t, wantOp, attrs[semconv.DBOperationNameKey])
	assert.Equal(t, "desires", attrs[semconv.DBCollectionNameKey])
}

func TestSelectRecord_Tracing(t *testing.T) {
	exporter := setupPostgresTracingTest(t)
	id := desire.Identity{
		ManagementCluster: "mc-01",
		Type:              desire.TypeApply,
		Group:             "apps",
		Resource:          "deployments",
		Namespace:         "default",
		Name:              "web",
	}

	t.Run("not_found_does_not_mark_span_error", func(t *testing.T) {
		exporter.Reset()
		db := &stubDB{rowErr: pgx.ErrNoRows}
		_, err := selectRecord(t.Context(), db, id)
		require.ErrorIs(t, err, desire.ErrNotFound)

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		assertDBSpanAttrs(t, spans[0], opSelect)
		assert.Equal(t, codes.Unset, spans[0].Status.Code)
		assert.Empty(t, spans[0].Events)
	})

	t.Run("db_error_records_error_and_sets_status", func(t *testing.T) {
		exporter.Reset()
		db := &stubDB{rowErr: errors.New("connection reset")}
		_, err := selectRecord(t.Context(), db, id)
		require.Error(t, err)

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		assertDBSpanAttrs(t, spans[0], opSelect)
		assert.Equal(t, codes.Error, spans[0].Status.Code)
		assert.NotEmpty(t, spans[0].Events)
	})
}

func TestList_TracingAndParentPropagation(t *testing.T) {
	exporter := setupPostgresTracingTest(t)
	parentCtx, parentSpan := otel.Tracer("test").Start(t.Context(), "http-parent")

	db := &stubDB{}
	got, err := list(parentCtx, db, "mc-01", desire.TypeApply, record.apply)
	require.NoError(t, err)
	assert.Empty(t, got)
	parentSpan.End()

	spans := exporter.GetSpans()
	require.Len(t, spans, 2)
	dbSpan := spans[0]
	assertDBSpanAttrs(t, dbSpan, opSelect)
	assert.Equal(t, parentSpan.SpanContext().TraceID(), dbSpan.SpanContext.TraceID())
	assert.Equal(t, parentSpan.SpanContext().SpanID(), dbSpan.Parent.SpanID())

	spanID, ok := hfl.SpanIDFromContext(db.lastCtx)
	assert.True(t, ok)
	assert.Equal(t, dbSpan.SpanContext.SpanID().String(), spanID)
}

func TestInsertAndDeleteAtVersion_Tracing(t *testing.T) {
	exporter := setupPostgresTracingTest(t)
	id := desire.Identity{
		ManagementCluster: "mc-01",
		Type:              desire.TypeApply,
		Group:             "apps",
		Resource:          "deployments",
		Namespace:         "default",
		Name:              "web",
	}

	t.Run("insertRecord", func(t *testing.T) {
		exporter.Reset()
		tx := &stubTx{}
		err := insertRecord(t.Context(), tx, newRecord(id, "owner", "origin"))
		require.NoError(t, err)

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		assertDBSpanAttrs(t, spans[0], opInsert)
		assert.Equal(t, codes.Unset, spans[0].Status.Code)
	})

	t.Run("deleteAtVersion", func(t *testing.T) {
		exporter.Reset()
		tx := &stubTx{execTag: pgconn.NewCommandTag("DELETE 1")}
		err := deleteAtVersion(t.Context(), tx, id, 1)
		require.NoError(t, err)

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		assertDBSpanAttrs(t, spans[0], opDelete)
		assert.Equal(t, codes.Unset, spans[0].Status.Code)
	})

	t.Run("deleteAtVersion_conflict_records_error", func(t *testing.T) {
		exporter.Reset()
		tx := &stubTx{execTag: pgconn.NewCommandTag("DELETE 0")}
		err := deleteAtVersion(t.Context(), tx, id, 1)
		require.ErrorIs(t, err, desire.ErrAborted)

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		assertDBSpanAttrs(t, spans[0], opDelete)
		assert.Equal(t, codes.Error, spans[0].Status.Code)
	})

	for _, tc := range []struct {
		name     string
		tag      string
		noRow    error
		wantErr  error
		wantCode codes.Code
	}{
		{"updateRow", "UPDATE 1", desire.ErrAborted, nil, codes.Unset},
		{"updateRow_stale_version_records_error", "UPDATE 0", desire.ErrAborted, desire.ErrAborted, codes.Error},
		{"updateRow_missing_row_does_not_mark_span_error", "UPDATE 0", desire.ErrNotFound, desire.ErrNotFound, codes.Unset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter.Reset()
			tx := &stubTx{execTag: pgconn.NewCommandTag(tc.tag)}
			err := updateRow(t.Context(), tx, "UPDATE", nil, tc.noRow)
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}

			spans := exporter.GetSpans()
			require.Len(t, spans, 1)
			assertDBSpanAttrs(t, spans[0], opUpdate)
			assert.Equal(t, tc.wantCode, spans[0].Status.Code)
			assert.Equal(t, spans[0].SpanContext.SpanID(), trace.SpanContextFromContext(tx.lastCtx).SpanID())
		})
	}

	t.Run("raw_pg_error_and_connect_error_are_redacted", func(t *testing.T) {
		const secretMsg = "secret row value leak"
		exporter.Reset()
		tx := &stubTx{execErr: &pgconn.PgError{Code: "42P01", Message: secretMsg}}
		err := insertRecord(t.Context(), tx, newRecord(id, "owner", "origin"))
		require.Error(t, err)

		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, codes.Error, spans[0].Status.Code)
		assert.NotContains(t, spans[0].Status.Description, secretMsg)
		assert.Contains(t, spans[0].Status.Description, "SQLSTATE 42P01")
		require.NotEmpty(t, spans[0].Events)
		for _, ev := range spans[0].Events {
			for _, kv := range ev.Attributes {
				assert.NotContains(t, kv.Value.AsString(), secretMsg)
			}
		}

		exporter.Reset()
		db := &stubDB{rowErr: &pgconn.ConnectError{}}
		_, err = selectRecord(t.Context(), db, id)
		require.Error(t, err)

		spans = exporter.GetSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, codes.Error, spans[0].Status.Code)
		assert.Equal(t, "PostgreSQL connection failed", spans[0].Status.Description)
	})
}
