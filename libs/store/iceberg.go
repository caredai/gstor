package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
)

var _ core.IcebergDB = (*DB)(nil)

// Iceberg runs fn in a transaction as the service role.
func (d *DB) Iceberg(ctx context.Context, fn func(context.Context, core.IcebergTx) error) error {
	s := &scoped{db: d, scope: core.Scope{Principal: core.Principal{Role: core.RoleService}}}
	return s.run(ctx, core.RoleService, func(ctx context.Context, tx core.Tx) error {
		return fn(ctx, &icebergTx{v: tx.(*view)})
	})
}

// icebergTx is a core.IcebergTx on a service view.
type icebergTx struct {
	v *view
}

func (t *icebergTx) Lock(ctx context.Context, key string) error {
	_, err := t.v.exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
	return err
}

func (t *icebergTx) Enqueue(ctx context.Context, jobs ...core.Job) error {
	return t.v.Enqueue(ctx, jobs...)
}

func (t *icebergTx) count(ctx context.Context, sql string, args ...any) (int, error) {
	rows, err := collect[struct{ N int }](ctx, t.v, sql, args...)
	if err != nil {
		return 0, err
	}
	return rows[0].N, nil
}

type analyticsRow struct {
	ID        string     `db:"id"`
	Name      string     `db:"name"`
	Format    string     `db:"format"`
	CreatedAt time.Time  `db:"created_at"`
	UpdatedAt time.Time  `db:"updated_at"`
	DeletedAt *time.Time `db:"deleted_at"`
}

func (r analyticsRow) bucket() core.AnalyticsBucket {
	b := core.AnalyticsBucket{
		ID: r.ID, Name: r.Name, Format: r.Format,
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
	if r.DeletedAt != nil {
		d := r.DeletedAt.UTC()
		b.DeletedAt = &d
	}
	return b
}

const analyticsColumns = `id::text, name, format, created_at, updated_at, deleted_at`

func (t *icebergTx) findBucket(ctx context.Context, sql string, args ...any) (*core.AnalyticsBucket, error) {
	r, err := one[analyticsRow](ctx, t.v, sql, args...)
	if err != nil || r == nil {
		return nil, err
	}
	b := r.bucket()
	return &b, nil
}

func (t *icebergTx) CountAnalyticsBuckets(ctx context.Context) (int, error) {
	return t.count(ctx, `SELECT count(*) AS n FROM storage.buckets_analytics WHERE deleted_at IS NULL`)
}

func (t *icebergTx) CreateAnalyticsBucket(ctx context.Context, name string) (core.AnalyticsBucket, error) {
	b, err := t.findBucket(ctx, `INSERT INTO storage.buckets_analytics (name) VALUES ($1)
		ON CONFLICT (name) WHERE deleted_at IS NULL DO NOTHING
		RETURNING `+analyticsColumns, name)
	if err != nil {
		return core.AnalyticsBucket{}, err
	}
	if b == nil {
		return core.AnalyticsBucket{}, core.ResourceAlreadyExists().WithResource(name)
	}
	return *b, nil
}

func (t *icebergTx) FindAnalyticsBucket(ctx context.Context, name string) (*core.AnalyticsBucket, error) {
	return t.findBucket(ctx, `SELECT `+analyticsColumns+` FROM storage.buckets_analytics
		WHERE name = $1 AND deleted_at IS NULL`, name)
}

func (t *icebergTx) FindAnalyticsBucketByID(ctx context.Context, id string) (*core.AnalyticsBucket, error) {
	if !core.IsUUID(id) {
		return nil, nil
	}
	return t.findBucket(ctx, `SELECT `+analyticsColumns+` FROM storage.buckets_analytics WHERE id = $1`, id)
}

// analyticsSort maps the sort columns of ListAnalyticsBuckets.
var analyticsSort = map[string]string{
	"": "name", "id": "name", "name": "name", "created_at": "created_at", "updated_at": "updated_at",
}

func (t *icebergTx) ListAnalyticsBuckets(ctx context.Context, opts core.AnalyticsListOptions) ([]core.AnalyticsBucket, error) {
	col, ok := analyticsSort[opts.SortColumn]
	if !ok {
		return nil, core.InvalidRequest("sortColumn must be one of id, name, created_at, updated_at")
	}
	dir := "ASC"
	if opts.Descending {
		dir = "DESC"
	}
	sql := `SELECT ` + analyticsColumns + ` FROM storage.buckets_analytics WHERE deleted_at IS NULL`
	var args []any
	if opts.Search != "" {
		args = append(args, "%"+likeEscape(opts.Search)+"%")
		sql += ` AND name ILIKE $1`
	}
	sql += fmt.Sprintf(` ORDER BY %s %s, name %s`, col, dir, dir)
	if opts.Limit > 0 {
		args = append(args, opts.Limit)
		sql += fmt.Sprintf(` LIMIT $%d`, len(args))
	}
	if opts.Offset > 0 {
		args = append(args, opts.Offset)
		sql += fmt.Sprintf(` OFFSET $%d`, len(args))
	}
	rows, err := collect[analyticsRow](ctx, t.v, sql, args...)
	if err != nil {
		return nil, err
	}
	out := make([]core.AnalyticsBucket, len(rows))
	for i, r := range rows {
		out[i] = r.bucket()
	}
	return out, nil
}

// likeEscape escapes the LIKE wildcards of s.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (t *icebergTx) MarkAnalyticsBucketDeleted(ctx context.Context, id string) (bool, error) {
	tag, err := t.v.exec(ctx, `UPDATE storage.buckets_analytics SET deleted_at = now(), updated_at = now()
		WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (t *icebergTx) DeleteAnalyticsBucket(ctx context.Context, id string) error {
	_, err := t.v.exec(ctx, `DELETE FROM storage.buckets_analytics WHERE id = $1`, id)
	return err
}

type namespaceRow struct {
	ID        string          `db:"id"`
	CatalogID string          `db:"catalog_id"`
	Name      string          `db:"name"`
	Metadata  json.RawMessage `db:"metadata"`
	CreatedAt time.Time       `db:"created_at"`
}

func (r namespaceRow) namespace() (core.IcebergNamespace, error) {
	ns := core.IcebergNamespace{ID: r.ID, CatalogID: r.CatalogID, Name: r.Name, CreatedAt: r.CreatedAt.UTC()}
	if err := json.Unmarshal(r.Metadata, &ns.Properties); err != nil {
		return core.IcebergNamespace{}, fmt.Errorf("decode properties of namespace %s: %w", r.Name, err)
	}
	if ns.Properties == nil {
		ns.Properties = map[string]string{}
	}
	return ns, nil
}

const namespaceColumns = `id::text, catalog_id::text, name, metadata, created_at`

func (t *icebergTx) findNamespace(ctx context.Context, sql string, args ...any) (*core.IcebergNamespace, error) {
	r, err := one[namespaceRow](ctx, t.v, sql, args...)
	if err != nil || r == nil {
		return nil, err
	}
	ns, err := r.namespace()
	return &ns, err
}

func (t *icebergTx) CountNamespaces(ctx context.Context, catalogID string) (int, error) {
	return t.count(ctx, `SELECT count(*) AS n FROM storage.iceberg_namespaces WHERE catalog_id = $1`, catalogID)
}

func (t *icebergTx) UpsertNamespace(ctx context.Context, catalogID, name string, properties map[string]string) (core.IcebergNamespace, error) {
	if properties == nil {
		properties = map[string]string{}
	}
	props, err := json.Marshal(properties)
	if err != nil {
		return core.IcebergNamespace{}, fmt.Errorf("encode properties of namespace %s: %w", name, err)
	}
	ns, err := t.findNamespace(ctx, `INSERT INTO storage.iceberg_namespaces (catalog_id, name, metadata)
		VALUES ($1, $2, $3)
		ON CONFLICT (catalog_id, name) DO UPDATE
		SET updated_at = now(), metadata = iceberg_namespaces.metadata || EXCLUDED.metadata
		RETURNING `+namespaceColumns, catalogID, name, props)
	if err != nil {
		return core.IcebergNamespace{}, err
	}
	if ns == nil {
		return core.IcebergNamespace{}, core.DatabaseError("upsert of namespace " + name + " returned no row")
	}
	return *ns, nil
}

func (t *icebergTx) FindNamespace(ctx context.Context, catalogID, name string) (*core.IcebergNamespace, error) {
	return t.findNamespace(ctx, `SELECT `+namespaceColumns+` FROM storage.iceberg_namespaces
		WHERE catalog_id = $1 AND name = $2 FOR KEY SHARE`, catalogID, name)
}

func (t *icebergTx) ListNamespaces(ctx context.Context, catalogID, after string, limit int) ([]core.IcebergNamespace, error) {
	rows, err := collect[namespaceRow](ctx, t.v, `SELECT `+namespaceColumns+` FROM storage.iceberg_namespaces
		WHERE catalog_id = $1 AND name > $2 ORDER BY name LIMIT $3`, catalogID, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]core.IcebergNamespace, len(rows))
	for i, r := range rows {
		if out[i], err = r.namespace(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (t *icebergTx) DeleteNamespace(ctx context.Context, ns core.IcebergNamespace) error {
	return t.v.attempt(ctx, func(v *view) error {
		_, err := v.exec(ctx, `DELETE FROM storage.iceberg_namespaces WHERE id = $1`, ns.ID)
		if constraint(err, codeForeignKeyViolation) != "" {
			return core.IcebergResourceNotEmpty("namespace", ns.Name)
		}
		return err
	})
}

type tableRow struct {
	ID            string    `db:"id"`
	CatalogID     string    `db:"catalog_id"`
	NamespaceID   string    `db:"namespace_id"`
	Name          string    `db:"name"`
	Location      string    `db:"location"`
	RemoteTableID *string   `db:"remote_table_id"`
	ShardKey      string    `db:"shard_key"`
	ShardID       int64     `db:"shard_id"`
	CreatedAt     time.Time `db:"created_at"`
}

func (r tableRow) table() core.IcebergTable {
	t := core.IcebergTable{
		ID: r.ID, CatalogID: r.CatalogID, NamespaceID: r.NamespaceID, Name: r.Name, Location: r.Location,
		ShardKey: r.ShardKey, ShardID: r.ShardID, CreatedAt: r.CreatedAt.UTC(),
	}
	if r.RemoteTableID != nil {
		t.RemoteTableID = *r.RemoteTableID
	}
	return t
}

const tableColumns = `id::text, catalog_id::text, namespace_id::text, name, location, remote_table_id,
	shard_key, shard_id, created_at`

func (t *icebergTx) findTable(ctx context.Context, sql string, args ...any) (*core.IcebergTable, error) {
	r, err := one[tableRow](ctx, t.v, sql, args...)
	if err != nil || r == nil {
		return nil, err
	}
	tb := r.table()
	return &tb, nil
}

func (t *icebergTx) CountTables(ctx context.Context, namespaceID string) (int, error) {
	return t.count(ctx, `SELECT count(*) AS n FROM storage.iceberg_tables WHERE namespace_id = $1`, namespaceID)
}

func (t *icebergTx) CreateTable(ctx context.Context, tb core.IcebergTable) (core.IcebergTable, error) {
	var out core.IcebergTable
	err := t.v.attempt(ctx, func(v *view) error {
		var remote *string
		if tb.RemoteTableID != "" {
			remote = &tb.RemoteTableID
		}
		r, err := one[tableRow](ctx, v, `INSERT INTO storage.iceberg_tables
			(catalog_id, namespace_id, name, location, remote_table_id, shard_key, shard_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING `+tableColumns,
			tb.CatalogID, tb.NamespaceID, tb.Name, tb.Location, remote, tb.ShardKey, tb.ShardID)
		switch constraint(err, codeUniqueViolation) {
		case "":
		case "iceberg_tables_location":
			return core.InvalidRequest("Table location " + tb.Location + " is already in use")
		default:
			return core.IcebergTableExists(tb.Name)
		}
		if err != nil {
			return err
		}
		if r == nil {
			return core.DatabaseError("insert of table " + tb.Name + " returned no row")
		}
		out = r.table()
		return nil
	})
	return out, err
}

func (t *icebergTx) FindTable(ctx context.Context, namespaceID, name string) (*core.IcebergTable, error) {
	return t.findTable(ctx, `SELECT `+tableColumns+` FROM storage.iceberg_tables
		WHERE namespace_id = $1 AND name = $2`, namespaceID, name)
}

func (t *icebergTx) FindTableByLocation(ctx context.Context, location string) (*core.IcebergTable, error) {
	return t.findTable(ctx, `SELECT `+tableColumns+` FROM storage.iceberg_tables WHERE location = $1`, location)
}

func (t *icebergTx) ListTables(ctx context.Context, namespaceID, after string, limit int) ([]core.IcebergTable, error) {
	rows, err := collect[tableRow](ctx, t.v, `SELECT `+tableColumns+` FROM storage.iceberg_tables
		WHERE namespace_id = $1 AND name > $2 ORDER BY name LIMIT $3`, namespaceID, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]core.IcebergTable, len(rows))
	for i, r := range rows {
		out[i] = r.table()
	}
	return out, nil
}

func (t *icebergTx) DeleteTable(ctx context.Context, id string) error {
	_, err := t.v.exec(ctx, `DELETE FROM storage.iceberg_tables WHERE id = $1`, id)
	return err
}
