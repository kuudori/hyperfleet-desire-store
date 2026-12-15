// Package postgres implements the shared Desire Store interfaces on PostgreSQL.
package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
)

const table = `desire_store.desires`
const identityFilter = `management_cluster = $1 AND type = $2 AND "group" = $3
	AND resource = $4 AND namespace = $5 AND name = $6`

var (
	_ desire.SpecStore    = (*Store)(nil)
	_ desire.StatusStore  = (*Store)(nil)
	_ desire.SweeperStore = sweeper{}
)

type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

type connectionKey struct{}

// WithConnection attaches a checked-out connection for the caller's sequential
// store operations. The caller remains responsible for releasing it.
func WithConnection(ctx context.Context, conn *pgxpool.Conn) context.Context {
	return context.WithValue(ctx, connectionKey{}, conn)
}

type dbConn interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Store) db(ctx context.Context) dbConn {
	if conn, ok := ctx.Value(connectionKey{}).(*pgxpool.Conn); ok {
		return conn
	}
	return s.pool
}

func argsFor(id desire.Identity) []any {
	return []any{id.ManagementCluster, string(id.Type), id.Group, id.Resource, id.Namespace, []byte(id.Name)}
}

func validLookup(id desire.Identity, typ desire.DesireType) bool {
	return id.Type == typ && fitsText(id.ManagementCluster) &&
		fitsText(id.Group) && fitsText(id.Resource) && fitsText(id.Namespace)
}

func selectRecord(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id desire.Identity) (_ record, retErr error) {
	ctx, span := startSpan(ctx, opSelect)
	defer func() { endSpan(span, retErr) }()

	r, err := scanRecord(db.QueryRow(ctx, `SELECT `+columns+` FROM `+table+` WHERE `+identityFilter, argsFor(id)...))
	if errors.Is(err, pgx.ErrNoRows) {
		return record{}, desire.ErrNotFound
	}
	return r, storeError(err)
}

func (s *Store) get(ctx context.Context, id desire.Identity, typ desire.DesireType) (record, error) {
	if !validLookup(id, typ) {
		return record{}, desire.ErrNotFound
	}
	return selectRecord(ctx, s.db(ctx), id)
}

func (s *Store) GetApplyDesire(ctx context.Context, id desire.Identity) (desire.ApplyDesire, error) {
	r, err := s.get(ctx, id, desire.TypeApply)
	return r.apply(), err
}

func (s *Store) GetDeleteDesire(ctx context.Context, id desire.Identity) (desire.DeleteDesire, error) {
	r, err := s.get(ctx, id, desire.TypeDelete)
	return r.deletion(), err
}

func (s *Store) GetReadDesire(ctx context.Context, id desire.Identity) (desire.ReadDesire, error) {
	r, err := s.get(ctx, id, desire.TypeRead)
	return r.read(), err
}

func list[T any](ctx context.Context, db dbConn, partition string, typ desire.DesireType,
	project func(record) T,
) (_ []T, retErr error) {
	out := []T{}
	if !fitsText(partition) {
		return out, nil
	}
	ctx, span := startSpan(ctx, opSelect)
	defer func() { endSpan(span, retErr) }()

	const query = `SELECT ` + columns + ` FROM ` + table + ` WHERE management_cluster = $1 AND type = $2`
	rows, err := db.Query(ctx, query, partition, string(typ))
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, storeError(err)
		}
		out = append(out, project(r))
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

func (s *Store) ListApplyDesires(ctx context.Context, partition string) ([]desire.ApplyDesire, error) {
	return list(ctx, s.db(ctx), partition, desire.TypeApply, record.apply)
}

func (s *Store) ListDeleteDesires(ctx context.Context, partition string) ([]desire.DeleteDesire, error) {
	return list(ctx, s.db(ctx), partition, desire.TypeDelete, record.deletion)
}

func (s *Store) ListReadDesires(ctx context.Context, partition string) ([]desire.ReadDesire, error) {
	return list(ctx, s.db(ctx), partition, desire.TypeRead, record.read)
}

// Mutations take the shared partition lock before the exclusive target lock.
// A prefix delete takes only the exclusive partition lock. Read Committed and
// separate lock/read statements let a waiter see the preceding writer's commit.
func (s *Store) transaction(ctx context.Context, id desire.Identity, prefixDelete bool, run func(pgx.Tx) error) error {
	tx, err := s.db(ctx).BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return storeError(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := tx.Rollback(cleanup); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			// pgx discards the connection; preserve the operation's original result.
			slog.WarnContext(ctx, "PostgreSQL transaction cleanup failed")
		}
	}()
	lock := `SELECT pg_catalog.pg_advisory_xact_lock_shared($1)`
	if prefixDelete {
		lock = `SELECT pg_catalog.pg_advisory_xact_lock($1)`
	}
	if _, err := tx.Exec(ctx, lock, partitionKey(id.ManagementCluster)); err != nil {
		return storeError(err)
	}
	if !prefixDelete {
		if _, err := tx.Exec(ctx, `SELECT pg_catalog.pg_advisory_xact_lock($1)`, targetKey(id)); err != nil {
			return storeError(err)
		}
	}
	if err := run(tx); err != nil {
		return storeError(err)
	}
	return storeError(tx.Commit(ctx))
}

// Partition and target hashes are in disjoint halves of the bigint lock space.
// Migrations use PostgreSQL's separate two-int lock space.
func partitionKey(partition string) int64 { return ^lockHash(partition) }

func targetKey(id desire.Identity) int64 {
	return lockHash(id.ManagementCluster, id.Group, id.Resource, id.Namespace, id.Name)
}

func lockHash(parts ...string) int64 {
	var key []byte
	for _, part := range parts {
		key = binary.AppendUvarint(key, uint64(len(part)))
		key = append(key, part...)
	}
	digest := sha256.Sum256(key)
	return int64(binary.BigEndian.Uint64(digest[:8]) >> 1)
}

var escapeLike = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func (s *Store) DeleteByPrefix(ctx context.Context, partition string, sel desire.PrefixSelector) error {
	if !fitsText(partition) || !fitsText(sel.Group) || !fitsText(sel.Resource) ||
		!fitsText(sel.Namespace) || !fitsText(string(sel.Type)) {
		return nil
	}
	query := `DELETE FROM ` + table + ` WHERE management_cluster = $1`
	args := []any{partition}
	for _, filter := range []struct{ clause, value string }{
		{`type =`, string(sel.Type)}, {`"group" LIKE`, sel.Group}, {`resource LIKE`, sel.Resource},
		{`namespace =`, sel.Namespace}, {`name =`, sel.Name},
	} {
		if filter.value == "" {
			continue
		}
		query += fmt.Sprintf(" AND %s $%d", filter.clause, len(args)+1)
		switch filter.clause {
		case `"group" LIKE`, `resource LIKE`:
			args = append(args, escapeLike.Replace(filter.value)+"%")
		case `name =`:
			args = append(args, []byte(filter.value))
		default:
			args = append(args, filter.value)
		}
	}
	return s.transaction(ctx, desire.Identity{ManagementCluster: partition}, true, func(tx pgx.Tx) error {
		spanCtx, span := startSpan(ctx, opDelete)
		_, err := tx.Exec(spanCtx, query, args...)
		endSpan(span, err)
		return err
	})
}

func storeError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case "40001", "40P01": // serialization failure, deadlock
			return desire.ErrAborted
		case "23505": // the desires primary key
			return desire.ErrAlreadyExists
		}
		// PostgreSQL error detail can include row values or other server data.
		return fmt.Errorf("PostgreSQL operation failed (SQLSTATE %s)", pgErr.SQLState())
	}
	if connErr, ok := errors.AsType[*pgconn.ConnectError](err); ok && connErr != nil {
		return errors.New("PostgreSQL connection failed")
	}
	return err
}
