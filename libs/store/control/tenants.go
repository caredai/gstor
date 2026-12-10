package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
)

// Migration statuses of a tenant database.
const (
	MigrationsCompleted   = "COMPLETED"
	MigrationsFailed      = "FAILED"
	MigrationsFailedStale = "FAILED_STALE"
)

// Tenant is a tenant's registry entry, its secrets in clear.
type Tenant struct {
	ID string
	// DatabaseURL connects to the tenant database. DatabasePoolURL, when
	// set, is used for request traffic instead, through a pooler.
	DatabaseURL     string
	DatabasePoolURL string
	// MaxConnections bounds the tenant's pool; zero means the server's
	// default.
	MaxConnections int
	JWTSecret      string
	// JWKS is the JSON Web Key Set that verifies user JWTs, or nil.
	JWKS       []byte
	AnonKey    string
	ServiceKey string
	Features   core.Features
	// Quotas of the analytics and vector features; zero takes the
	// server's.
	IcebergMaxCatalogs   int
	IcebergMaxNamespaces int
	IcebergMaxTables     int
	VectorMaxBuckets     int
	VectorMaxIndexes     int
	// MigrationsVersion and MigrationsStatus record the schema state of
	// the tenant database.
	MigrationsVersion int
	MigrationsStatus  string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Registry is the tenant registry of a control database.
type Registry struct {
	pool   *pgxpool.Pool
	cipher *Cipher
}

// NewRegistry returns the registry of pool, a database migrated with
// Migrate.
func NewRegistry(pool *pgxpool.Pool, cipher *Cipher) *Registry {
	return &Registry{pool: pool, cipher: cipher}
}

const tenantColumns = `id, database_url, database_pool_url, max_connections, jwt_secret, jwks,
	anon_key, service_key, file_size_limit, delete_objects_limit,
	feature_image_transformation, image_transformation_max_resolution, feature_s3_protocol,
	feature_purge_cache, feature_object_versioning, feature_iceberg_catalog,
	feature_iceberg_catalog_max_catalogs, feature_iceberg_catalog_max_namespaces,
	feature_iceberg_catalog_max_tables, feature_vector_buckets,
	feature_vector_buckets_max_buckets, feature_vector_buckets_max_indexes, disable_events,
	migrations_version, migrations_status, created_at, updated_at`

type tenantRow struct {
	ID                   string    `db:"id"`
	DatabaseURL          []byte    `db:"database_url"`
	DatabasePoolURL      []byte    `db:"database_pool_url"`
	MaxConnections       *int      `db:"max_connections"`
	JWTSecret            []byte    `db:"jwt_secret"`
	JWKS                 []byte    `db:"jwks"`
	AnonKey              []byte    `db:"anon_key"`
	ServiceKey           []byte    `db:"service_key"`
	FileSizeLimit        int64     `db:"file_size_limit"`
	DeleteObjectsLimit   int       `db:"delete_objects_limit"`
	ImageTransformation  bool      `db:"feature_image_transformation"`
	MaxResolution        *float64  `db:"image_transformation_max_resolution"`
	S3Protocol           bool      `db:"feature_s3_protocol"`
	PurgeCache           bool      `db:"feature_purge_cache"`
	ObjectVersioning     bool      `db:"feature_object_versioning"`
	IcebergCatalog       bool      `db:"feature_iceberg_catalog"`
	IcebergMaxCatalogs   *int      `db:"feature_iceberg_catalog_max_catalogs"`
	IcebergMaxNamespaces *int      `db:"feature_iceberg_catalog_max_namespaces"`
	IcebergMaxTables     *int      `db:"feature_iceberg_catalog_max_tables"`
	VectorBuckets        bool      `db:"feature_vector_buckets"`
	VectorMaxBuckets     *int      `db:"feature_vector_buckets_max_buckets"`
	VectorMaxIndexes     *int      `db:"feature_vector_buckets_max_indexes"`
	DisableEvents        []string  `db:"disable_events"`
	MigrationsVersion    *int      `db:"migrations_version"`
	MigrationsStatus     *string   `db:"migrations_status"`
	CreatedAt            time.Time `db:"created_at"`
	UpdatedAt            time.Time `db:"updated_at"`
}

func (r *Registry) decode(row tenantRow) (Tenant, error) {
	t := Tenant{
		ID:             row.ID,
		MaxConnections: deref(row.MaxConnections),
		Features: core.Features{
			ImageTransformation: row.ImageTransformation,
			MaxResolution:       row.MaxResolution,
			S3Protocol:          row.S3Protocol,
			PurgeCache:          row.PurgeCache,
			ObjectVersioning:    row.ObjectVersioning,
			// The lifecycle API comes with object versioning.
			LifecycleAPIAvailable: row.ObjectVersioning,
			IcebergCatalog:        row.IcebergCatalog,
			VectorBuckets:         row.VectorBuckets,
			DeleteObjectsLimit:    row.DeleteObjectsLimit,
			FileSizeLimit:         row.FileSizeLimit,
			DisabledEvents:        row.DisableEvents,
		},
		IcebergMaxCatalogs:   deref(row.IcebergMaxCatalogs),
		IcebergMaxNamespaces: deref(row.IcebergMaxNamespaces),
		IcebergMaxTables:     deref(row.IcebergMaxTables),
		VectorMaxBuckets:     deref(row.VectorMaxBuckets),
		VectorMaxIndexes:     deref(row.VectorMaxIndexes),
		MigrationsVersion:    deref(row.MigrationsVersion),
		MigrationsStatus:     deref(row.MigrationsStatus),
		CreatedAt:            row.CreatedAt.UTC(),
		UpdatedAt:            row.UpdatedAt.UTC(),
	}
	for _, f := range []struct {
		column string
		sealed []byte
		into   *string
	}{
		{"database_url", row.DatabaseURL, &t.DatabaseURL},
		{"database_pool_url", row.DatabasePoolURL, &t.DatabasePoolURL},
		{"jwt_secret", row.JWTSecret, &t.JWTSecret},
		{"anon_key", row.AnonKey, &t.AnonKey},
		{"service_key", row.ServiceKey, &t.ServiceKey},
	} {
		if f.sealed == nil {
			continue
		}
		b, err := r.cipher.Open(row.ID, f.column, f.sealed)
		if err != nil {
			return Tenant{}, err
		}
		*f.into = string(b)
	}
	if row.JWKS != nil {
		b, err := r.cipher.Open(row.ID, "jwks", row.JWKS)
		if err != nil {
			return Tenant{}, err
		}
		t.JWKS = b
	}
	return t, nil
}

// seal returns the encrypted value of a column, or nil for an empty value.
func (r *Registry) seal(tenant, column string, v []byte) []byte {
	if len(v) == 0 {
		return nil
	}
	return r.cipher.Seal(tenant, column, v)
}

// PutTenant creates or replaces a tenant's entry, keeping its migration
// state, and returns it.
func (r *Registry) PutTenant(ctx context.Context, t Tenant) (Tenant, error) {
	if t.DatabaseURL == "" || t.JWTSecret == "" || t.AnonKey == "" || t.ServiceKey == "" {
		return Tenant{}, core.InvalidRequest("database_url, jwt_secret, anon_key and service_key are required")
	}
	f := t.Features
	disabled := f.DisabledEvents
	if disabled == nil {
		disabled = []string{}
	}
	rows, err := r.pool.Query(ctx, `INSERT INTO control.tenants (`+tenantColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
			$19, $20, $21, $22, $23, NULL, NULL, now(), now())
		ON CONFLICT (id) DO UPDATE SET
			database_url = EXCLUDED.database_url, database_pool_url = EXCLUDED.database_pool_url,
			max_connections = EXCLUDED.max_connections, jwt_secret = EXCLUDED.jwt_secret,
			jwks = EXCLUDED.jwks, anon_key = EXCLUDED.anon_key, service_key = EXCLUDED.service_key,
			file_size_limit = EXCLUDED.file_size_limit,
			delete_objects_limit = EXCLUDED.delete_objects_limit,
			feature_image_transformation = EXCLUDED.feature_image_transformation,
			image_transformation_max_resolution = EXCLUDED.image_transformation_max_resolution,
			feature_s3_protocol = EXCLUDED.feature_s3_protocol,
			feature_purge_cache = EXCLUDED.feature_purge_cache,
			feature_object_versioning = EXCLUDED.feature_object_versioning,
			feature_iceberg_catalog = EXCLUDED.feature_iceberg_catalog,
			feature_iceberg_catalog_max_catalogs = EXCLUDED.feature_iceberg_catalog_max_catalogs,
			feature_iceberg_catalog_max_namespaces = EXCLUDED.feature_iceberg_catalog_max_namespaces,
			feature_iceberg_catalog_max_tables = EXCLUDED.feature_iceberg_catalog_max_tables,
			feature_vector_buckets = EXCLUDED.feature_vector_buckets,
			feature_vector_buckets_max_buckets = EXCLUDED.feature_vector_buckets_max_buckets,
			feature_vector_buckets_max_indexes = EXCLUDED.feature_vector_buckets_max_indexes,
			disable_events = EXCLUDED.disable_events
		RETURNING `+tenantColumns,
		t.ID, r.seal(t.ID, "database_url", []byte(t.DatabaseURL)),
		r.seal(t.ID, "database_pool_url", []byte(t.DatabasePoolURL)), ptr(t.MaxConnections),
		r.seal(t.ID, "jwt_secret", []byte(t.JWTSecret)), r.seal(t.ID, "jwks", t.JWKS),
		r.seal(t.ID, "anon_key", []byte(t.AnonKey)), r.seal(t.ID, "service_key", []byte(t.ServiceKey)),
		cmp.Or(f.FileSizeLimit, core.DefaultFileSizeLimit), cmp.Or(f.DeleteObjectsLimit, core.DefaultDeleteObjectsLimit),
		f.ImageTransformation, f.MaxResolution, f.S3Protocol, f.PurgeCache, f.ObjectVersioning,
		f.IcebergCatalog, ptr(t.IcebergMaxCatalogs), ptr(t.IcebergMaxNamespaces), ptr(t.IcebergMaxTables),
		f.VectorBuckets, ptr(t.VectorMaxBuckets), ptr(t.VectorMaxIndexes), disabled)
	if err != nil {
		return Tenant{}, mapError(err)
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[tenantRow])
	if err != nil {
		return Tenant{}, mapError(err)
	}
	return r.decode(row)
}

// Tenant returns a tenant's entry; it fails with TenantNotFound.
func (r *Registry) Tenant(ctx context.Context, id string) (Tenant, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+tenantColumns+` FROM control.tenants WHERE id = $1`, id)
	if err != nil {
		return Tenant{}, mapError(err)
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[tenantRow])
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, core.TenantNotFound(fmt.Sprintf("tenant %s not found", id))
	}
	if err != nil {
		return Tenant{}, mapError(err)
	}
	return r.decode(row)
}

// ListTenants returns up to limit tenants with IDs after after, in ID
// order.
func (r *Registry) ListTenants(ctx context.Context, after string, limit int) ([]Tenant, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+tenantColumns+` FROM control.tenants
		WHERE id > $1 ORDER BY id LIMIT $2`, after, limit)
	if err != nil {
		return nil, mapError(err)
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByName[tenantRow])
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]Tenant, len(list))
	for i, row := range list {
		if out[i], err = r.decode(row); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// DeleteTenant deletes a tenant with its credentials and keys, and reports
// whether it existed. The tenant database and its bytes are left alone.
func (r *Registry) DeleteTenant(ctx context.Context, id string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM control.tenants WHERE id = $1`, id)
	if err != nil {
		return false, mapError(err)
	}
	return tag.RowsAffected() > 0, nil
}

// SetMigrations records the schema state of a tenant database. It records
// nothing, and reports false, when the tenant is unknown or a newer release
// recorded a later version: an older release never overwrites it.
func (r *Registry) SetMigrations(ctx context.Context, id string, version int, status string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE control.tenants SET migrations_version = $2, migrations_status = $3
		WHERE id = $1 AND coalesce(migrations_version, 0) <= $2`, id, version, status)
	if err != nil {
		return false, mapError(err)
	}
	return tag.RowsAffected() > 0, nil
}

func pgError(err error) *pgconn.PgError {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23514" && pe.ConstraintName == "tenants_id_check" {
		return core.InvalidParameter("id", "a tenant ID is 1 to 63 lowercase letters, digits and hyphens")
	}
	return fmt.Errorf("control: %w", err)
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func ptr[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}
