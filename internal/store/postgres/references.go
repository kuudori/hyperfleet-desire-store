package postgres

import (
	"context"
	"strings"

	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/services"
)

// ListReferences uses the primary-key order without reading payloads or status.
func (s *Store) ListReferences(ctx context.Context, partition string, typ desire.DesireType,
	after *services.ListKey, count int,
) (_ []services.Reference, retErr error) {
	if count <= 0 || !fitsText(partition) {
		return nil, nil
	}
	ctx, span := startSpan(ctx, opSelect)
	defer func() { endSpan(span, retErr) }()
	const selectRefs = `SELECT "group", resource, namespace, name, version, target_version
		FROM ` + table + ` WHERE management_cluster = $1 AND type = $2`
	const orderRefs = ` ORDER BY "group", resource, namespace, name LIMIT $3`
	query := selectRefs
	args := []any{partition, string(typ), count}
	if after != nil {
		// No stored text field contains NUL. At the first NUL, comparing
		// strictly beyond the prefix gives the same bound and stays indexed.
		group, _, groupNUL := strings.Cut(after[1], "\x00")
		resource, _, resourceNUL := strings.Cut(after[2], "\x00")
		namespace, _, namespaceNUL := strings.Cut(after[3], "\x00")
		switch {
		case groupNUL:
			query += ` AND "group" > $4`
			args = append(args, group)
		case resourceNUL:
			query += ` AND ("group", resource) > ($4, $5)`
			args = append(args, group, resource)
		case namespaceNUL:
			query += ` AND ("group", resource, namespace) > ($4, $5, $6)`
			args = append(args, group, resource, namespace)
		default:
			query += ` AND ("group", resource, namespace, name) > ($4, $5, $6, $7)`
			args = append(args, group, resource, namespace, []byte(after[4]))
		}
	}
	rows, err := s.db(ctx).Query(ctx, query+orderRefs, args...)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	refs := make([]services.Reference, 0, count)
	for rows.Next() {
		id := desire.Identity{ManagementCluster: partition, Type: typ}
		var name, target []byte
		var version int64
		if err := rows.Scan(&id.Group, &id.Resource, &id.Namespace, &name, &version, &target); err != nil {
			return nil, storeError(err)
		}
		id.Name = string(name)
		refs = append(refs, services.Reference{Identity: id, Version: version, TargetVersion: string(target)})
	}
	return refs, storeError(rows.Err())
}
