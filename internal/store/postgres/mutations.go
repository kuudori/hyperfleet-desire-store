package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
)

func newRecord(id desire.Identity, owner, origin string) record {
	return record{id: id, owner: owner, originID: origin, generation: desire.InitialGeneration, version: 1}
}

func (s *Store) CreateApplyDesire(ctx context.Context, d desire.ApplyDesire) (desire.ApplyDesire, error) {
	if err := d.Validate(); err != nil {
		return desire.ApplyDesire{}, err
	}
	r := newRecord(d.Identity, d.Owner, d.OriginID)
	r.applyContent = desire.CloneApplySpec(d.Spec).KubeContent
	if err := s.create(ctx, r, false); err != nil {
		return desire.ApplyDesire{}, err
	}
	return r.apply(), nil
}

func (s *Store) CreateDeleteDesire(ctx context.Context, d desire.DeleteDesire) (desire.DeleteDesire, error) {
	return s.createDeletion(ctx, d, false)
}

func (s *Store) createDeletion(ctx context.Context, d desire.DeleteDesire, sweeper bool) (desire.DeleteDesire, error) {
	if err := d.Validate(); err != nil {
		return desire.DeleteDesire{}, err
	}
	r := newRecord(d.Identity, d.Owner, d.OriginID)
	if err := s.create(ctx, r, sweeper); err != nil {
		return desire.DeleteDesire{}, err
	}
	return r.deletion(), nil
}

func (s *Store) CreateReadDesire(ctx context.Context, d desire.ReadDesire) (desire.ReadDesire, error) {
	if err := d.Validate(); err != nil {
		return desire.ReadDesire{}, err
	}
	r := newRecord(d.Identity, d.Owner, d.OriginID)
	r.targetVersion = d.TargetVersion
	if err := s.create(ctx, r, false); err != nil {
		return desire.ReadDesire{}, err
	}
	return r.read(), nil
}

type sibling struct {
	owner, status []byte
	version       int64
}

func siblings(ctx context.Context, tx pgx.Tx, id desire.Identity) (_ map[desire.DesireType]sibling, retErr error) {
	ctx, span := startSpan(ctx, opSelect)
	defer func() { endSpan(span, retErr) }()

	// The type predicate matches every desire type, so it changes no result.
	// It lets the planner probe the primary key once per type: without a
	// condition on type, the index cannot skip that column and the read
	// degrades to a scan of the partition's rows.
	types := desire.AllTypes()
	names := make([]string, len(types))
	for i, typ := range types {
		names[i] = string(typ)
	}
	rows, err := tx.Query(ctx, `SELECT type, owner, version, CASE WHEN type = 'delete' THEN status END
		FROM `+table+` WHERE management_cluster = $1 AND "group" = $2 AND resource = $3 AND namespace = $4 AND name = $5
		AND type = ANY($6)`,
		id.ManagementCluster, id.Group, id.Resource, id.Namespace, []byte(id.Name), names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[desire.DesireType]sibling, len(desire.AllTypes()))
	for rows.Next() {
		var typ string
		var r sibling
		if err := rows.Scan(&typ, &r.owner, &r.version, &r.status); err != nil {
			return nil, err
		}
		out[desire.DesireType(typ)] = r
	}
	return out, rows.Err()
}

func (s *Store) create(ctx context.Context, r record, sweeper bool) error {
	return s.transaction(ctx, r.id, false, func(tx pgx.Tx) error {
		existing, readErr := siblings(ctx, tx, r.id)
		if readErr != nil {
			return readErr
		}
		if !sweeper {
			if err := checkSiblingOwners(ctx, r, existing); err != nil {
				return err
			}
		}
		if r.id.Type == desire.TypeApply {
			if old, ok := existing[desire.TypeDelete]; ok {
				var status desire.Status
				if err := decodeStatus(old.status, &status); err != nil {
					return err
				}
				if !desire.IsDeleted(status) {
					return desire.ErrDeletePending
				}
				deleteID := r.id
				deleteID.Type = desire.TypeDelete
				if err := deleteAtVersion(ctx, tx, deleteID, old.version); err != nil {
					return err
				}
			}
		}
		if _, ok := existing[r.id.Type]; ok {
			return desire.ErrAlreadyExists
		}
		if r.id.Type == desire.TypeDelete {
			if old, ok := existing[desire.TypeApply]; ok {
				applyID := r.id
				applyID.Type = desire.TypeApply
				if err := deleteAtVersion(ctx, tx, applyID, old.version); err != nil {
					return err
				}
			}
		}
		return insertRecord(ctx, tx, r)
	})
}

func checkSiblingOwners(ctx context.Context, r record, existing map[desire.DesireType]sibling) error {
	for _, typ := range desire.AllTypes() {
		if old, ok := existing[typ]; ok {
			if err := desire.CheckOwner(ctx, r.id, string(old.owner), r.owner); err != nil {
				return err
			}
		}
	}
	return nil
}

func insertRecord(ctx context.Context, tx pgx.Tx, r record) (retErr error) {
	ctx, span := startSpan(ctx, opInsert)
	defer func() { endSpan(span, retErr) }()

	var target []byte
	if r.id.Type == desire.TypeRead {
		target = []byte(r.targetVersion)
	}
	// The current Apply payload has no structured fields beside the raw
	// manifest; Read's target version has its own column.
	args := append(argsFor(r.id), []byte(r.owner), []byte(r.originID), target,
		r.generation, r.version, []byte(r.applyContent))
	_, err := tx.Exec(ctx, `INSERT INTO `+table+` (management_cluster, type, "group", resource, namespace, name,
		owner, origin_id, target_version, generation, version, apply_kube_content)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`, args...)
	return err
}

func deleteAtVersion(ctx context.Context, tx pgx.Tx, id desire.Identity, version int64) (retErr error) {
	ctx, span := startSpan(ctx, opDelete)
	defer func() { endSpan(span, retErr) }()

	const query = `DELETE FROM ` + table + ` WHERE ` + identityFilter + ` AND version = $7`
	n, err := tx.Exec(ctx, query, append(argsFor(id), version)...)
	if err == nil && n.RowsAffected() != 1 {
		// A cooperating writer cannot change the row under the target lock.
		return desire.ErrAborted
	}
	return err
}

// updateRow runs one UPDATE in a span and returns noRow when it changes no row.
func updateRow(ctx context.Context, tx pgx.Tx, query string, args []any, noRow error) (retErr error) {
	ctx, span := startSpan(ctx, opUpdate)
	defer func() { endSpan(span, retErr) }()

	n, err := tx.Exec(ctx, query, args...)
	if err == nil && n.RowsAffected() != 1 {
		// A cooperating writer cannot change the row under the target lock.
		return noRow
	}
	return err
}

type versionConflict struct{ actual int64 }

func (e versionConflict) Error() string        { return desire.ErrVersionConflict.Error() }
func (e versionConflict) Unwrap() error        { return desire.ErrVersionConflict }
func (e versionConflict) ActualVersion() int64 { return e.actual }

func checkVersion(actual, expected int64) error {
	if actual != expected {
		return versionConflict{actual: actual}
	}
	return nil
}

func (s *Store) DeleteApplyDesire(ctx context.Context, id desire.Identity, owner string, version int64) error {
	return s.delete(ctx, id, desire.TypeApply, &owner, version)
}

func (s *Store) DeleteDeleteDesire(ctx context.Context, id desire.Identity, owner string, version int64) error {
	return s.delete(ctx, id, desire.TypeDelete, &owner, version)
}

func (s *Store) DeleteReadDesire(ctx context.Context, id desire.Identity, owner string, version int64) error {
	return s.delete(ctx, id, desire.TypeRead, &owner, version)
}

func (s *Store) delete(ctx context.Context, id desire.Identity, typ desire.DesireType,
	owner *string, version int64,
) error {
	if !validLookup(id, typ) {
		return desire.ErrNotFound
	}
	return s.transaction(ctx, id, false, func(tx pgx.Tx) error {
		var currentVersion int64
		var currentOwner []byte
		const query = `SELECT version, owner FROM ` + table + ` WHERE ` + identityFilter
		selectCtx, span := startSpan(ctx, opSelect)
		err := tx.QueryRow(selectCtx, query, argsFor(id)...).Scan(&currentVersion, &currentOwner)
		endSpan(span, err)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return desire.ErrNotFound
			}
			return err
		}
		if err := checkVersion(currentVersion, version); err != nil {
			return err
		}
		if owner != nil {
			if err := desire.CheckOwner(ctx, id, string(currentOwner), *owner); err != nil {
				return err
			}
		}
		return deleteAtVersion(ctx, tx, id, version)
	})
}

func (s *Store) UpdateApplyDesireSpec(ctx context.Context, id desire.Identity, spec desire.ApplySpec,
	owner string, version int64,
) (desire.ApplyDesire, error) {
	if !validLookup(id, desire.TypeApply) {
		return desire.ApplyDesire{}, desire.ErrNotFound
	}
	if err := spec.Validate(); err != nil {
		return desire.ApplyDesire{}, err
	}
	var updated record
	err := s.transaction(ctx, id, false, func(tx pgx.Tx) error {
		r, readErr := selectRecord(ctx, tx, id)
		if readErr != nil {
			return readErr
		}
		if err := checkVersion(r.version, version); err != nil {
			return err
		}
		if err := desire.CheckOwner(ctx, id, r.owner, owner); err != nil {
			return err
		}
		if !equalSpec(spec.KubeContent, r.applyContent) {
			r.generation++
		}
		args := append(argsFor(id), version, []byte(spec.KubeContent), r.generation)
		if err := updateRow(ctx, tx, `UPDATE `+table+` SET apply_kube_content = $8, generation = $9, version = version + 1
			WHERE `+identityFilter+` AND version = $7`, args, desire.ErrAborted); err != nil {
			return err
		}
		r.applyContent = desire.CloneApplySpec(spec).KubeContent
		r.version++
		updated = r
		return nil
	})
	if err != nil {
		return desire.ApplyDesire{}, err
	}
	return updated.apply(), nil
}

func (s *Store) UpdateApplyDesireStatus(ctx context.Context, id desire.Identity, status desire.Status,
	version int64,
) (desire.ApplyDesire, error) {
	r, err := s.updateStatus(ctx, id, desire.TypeApply, desire.ReadStatus{Status: status}, &version)
	return r.apply(), err
}

func (s *Store) UpdateDeleteDesireStatus(ctx context.Context, id desire.Identity, status desire.Status,
	version int64,
) (desire.DeleteDesire, error) {
	r, err := s.updateStatus(ctx, id, desire.TypeDelete, desire.ReadStatus{Status: status}, &version)
	return r.deletion(), err
}

func (s *Store) UpdateReadDesireStatus(ctx context.Context, id desire.Identity,
	status desire.ReadStatus,
) (desire.ReadDesire, error) {
	r, err := s.updateStatus(ctx, id, desire.TypeRead, status, nil)
	return r.read(), err
}

func (s *Store) updateStatus(ctx context.Context, id desire.Identity, typ desire.DesireType,
	status desire.ReadStatus, version *int64,
) (record, error) {
	if !validLookup(id, typ) {
		return record{}, desire.ErrNotFound
	}
	var updated record
	err := s.transaction(ctx, id, false, func(tx pgx.Tx) error {
		r, readErr := selectRecord(ctx, tx, id)
		if readErr != nil {
			return readErr
		}
		if version != nil {
			if err := checkVersion(r.version, *version); err != nil {
				return err
			}
		}
		doc, err := encodeStatus(status.Status)
		if err != nil {
			return fmt.Errorf("encode desire status: %w", err)
		}
		query := `UPDATE ` + table + ` SET status = $7, read_kube_content = $8 WHERE ` + identityFilter
		args := append(argsFor(id), doc, []byte(status.KubeContent))
		if version != nil {
			query = `UPDATE ` + table + ` SET status = $7, version = version + 1 WHERE ` + identityFilter + ` AND version = $8`
			args = append(argsFor(id), doc, *version)
		}
		noRow := desire.ErrNotFound
		if version != nil {
			noRow = desire.ErrAborted
		}
		if err := updateRow(ctx, tx, query, args, noRow); err != nil {
			return err
		}
		if version != nil {
			r.version++
		}
		cloned := desire.CloneReadStatus(status)
		r.status, r.readContent = cloned.Status, cloned.KubeContent
		updated = r
		return nil
	})
	if err != nil {
		return record{}, err
	}
	return updated, nil
}

// Sweeper returns the separate owner-exempt view; a SpecStore or StatusStore
// holder cannot obtain that capability by type assertion to SweeperStore.
func (s *Store) Sweeper() desire.SweeperStore { return sweeper{s} }

type sweeper struct{ store *Store }

func (w sweeper) CreateDeleteDesire(ctx context.Context, d desire.DeleteDesire) (desire.DeleteDesire, error) {
	return w.store.createDeletion(ctx, d, true)
}

func (w sweeper) DeleteDeleteDesire(ctx context.Context, id desire.Identity, version int64) error {
	return w.store.delete(ctx, id, desire.TypeDelete, nil, version)
}

func (w sweeper) DeleteReadDesire(ctx context.Context, id desire.Identity, version int64) error {
	return w.store.delete(ctx, id, desire.TypeRead, nil, version)
}
