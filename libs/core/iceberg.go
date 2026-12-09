package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// Iceberg error codes. Those of an upstream catalog are its exception
// types, such as NoSuchTableException.
const (
	CodeNoSuchCatalog               Code = "NoSuchCatalog"
	CodeNoSuchNamespace             Code = "NoSuchNamespaceException"
	CodeNoSuchTable                 Code = "NoSuchTableException"
	CodeIcebergAlreadyExists        Code = "AlreadyExistsException"
	CodeIcebergMaximumResourceLimit Code = "IcebergMaximumResourceLimit"
	CodeIcebergResourceNotEmpty     Code = "IcebergResourceNotEmpty"
	CodeShardNotFound               Code = "ShardNotFound"
)

// NoSuchCatalog reports an unknown analytics bucket addressed as an
// Iceberg warehouse.
func NoSuchCatalog(name string) *Error {
	return newErr(CodeNoSuchCatalog, http.StatusNotFound, "Catalog name \""+name+"\" not found").WithResource(name)
}

// NoSuchNamespace reports an unknown Iceberg namespace.
func NoSuchNamespace(name string) *Error {
	return newErr(CodeNoSuchNamespace, http.StatusNotFound, "Namespace not found").WithResource(name)
}

// NoSuchTable reports an unknown Iceberg table.
func NoSuchTable(name string) *Error {
	return newErr(CodeNoSuchTable, http.StatusNotFound, "Table not found").WithResource(name)
}

// IcebergTableExists reports a table that already exists.
func IcebergTableExists(name string) *Error {
	return newErr(CodeIcebergAlreadyExists, http.StatusConflict, "Table already exists").WithResource(name)
}

// IcebergMaximumResourceLimit reports a catalog, namespace or table quota.
func IcebergMaximumResourceLimit(resource string, limit int) *Error {
	return newErr(CodeIcebergMaximumResourceLimit, http.StatusConflict,
		"The maximum number of this resource ("+resource+") "+strconv.Itoa(limit)+" is reached").WithResource(resource)
}

// IcebergResourceNotEmpty reports a namespace that still has tables.
func IcebergResourceNotEmpty(resource, name string) *Error {
	return newErr(CodeIcebergResourceNotEmpty, http.StatusBadRequest,
		"The resource "+resource+" "+name+" is not empty").WithResource(name)
}

// ShardNotFound reports a table whose shard is not recorded.
func ShardNotFound(name string) *Error {
	return newErr(CodeShardNotFound, http.StatusNotFound, "Shard not found for "+name).WithResource(name)
}

// AnalyticsBucket is an analytics bucket: an Iceberg catalog.
type AnalyticsBucket struct {
	ID        string
	Name      string
	Format    string
	CreatedAt time.Time
	UpdatedAt time.Time
	// DeletedAt is set once the bucket is deleted and its tables are
	// being dropped.
	DeletedAt *time.Time
}

// AnalyticsListOptions selects analytics buckets.
type AnalyticsListOptions struct {
	Limit  int
	Offset int
	// SortColumn is name, created_at or updated_at; id sorts by name.
	SortColumn string
	Descending bool
	Search     string
}

// IcebergNamespace is a namespace of a catalog. Its properties are kept
// locally; the upstream namespaces have none.
type IcebergNamespace struct {
	ID         string
	CatalogID  string
	Name       string
	Properties map[string]string
	CreatedAt  time.Time
}

// IcebergTable is a table of a namespace, on a shard of the upstream
// catalog.
type IcebergTable struct {
	ID            string
	CatalogID     string
	NamespaceID   string
	Name          string
	Location      string
	RemoteTableID string
	ShardKey      string
	ShardID       int64
	CreatedAt     time.Time
}

// IcebergTx is a transaction on a tenant's Iceberg metadata, as the service
// role. Find methods return nil, nil when nothing matches.
type IcebergTx interface {
	// Lock takes a transaction-scoped advisory lock on key.
	Lock(ctx context.Context, key string) error
	// Enqueue inserts jobs that run once the transaction commits.
	Enqueue(ctx context.Context, jobs ...Job) error

	// CountAnalyticsBuckets counts the buckets not deleted.
	CountAnalyticsBuckets(ctx context.Context) (int, error)
	// CreateAnalyticsBucket fails with ResourceAlreadyExists when a bucket
	// of the name exists.
	CreateAnalyticsBucket(ctx context.Context, name string) (AnalyticsBucket, error)
	// FindAnalyticsBucket finds a bucket not deleted by name.
	FindAnalyticsBucket(ctx context.Context, name string) (*AnalyticsBucket, error)
	// FindAnalyticsBucketByID finds a bucket by ID, deleted or not.
	FindAnalyticsBucketByID(ctx context.Context, id string) (*AnalyticsBucket, error)
	ListAnalyticsBuckets(ctx context.Context, opts AnalyticsListOptions) ([]AnalyticsBucket, error)
	// MarkAnalyticsBucketDeleted sets deleted_at; it reports false when the
	// bucket was already deleted.
	MarkAnalyticsBucketDeleted(ctx context.Context, id string) (bool, error)
	// DeleteAnalyticsBucket removes the bucket with its namespaces and
	// tables.
	DeleteAnalyticsBucket(ctx context.Context, id string) error

	CountNamespaces(ctx context.Context, catalogID string) (int, error)
	// UpsertNamespace creates a namespace, or merges properties into the
	// one that exists.
	UpsertNamespace(ctx context.Context, catalogID, name string, properties map[string]string) (IcebergNamespace, error)
	// FindNamespace finds a namespace and locks it against deletion.
	FindNamespace(ctx context.Context, catalogID, name string) (*IcebergNamespace, error)
	// ListNamespaces returns up to limit namespaces named after after.
	ListNamespaces(ctx context.Context, catalogID, after string, limit int) ([]IcebergNamespace, error)
	// DeleteNamespace fails with IcebergResourceNotEmpty when it has tables.
	DeleteNamespace(ctx context.Context, ns IcebergNamespace) error

	CountTables(ctx context.Context, namespaceID string) (int, error)
	// CreateTable fails with AlreadyExistsException when the table exists.
	CreateTable(ctx context.Context, t IcebergTable) (IcebergTable, error)
	FindTable(ctx context.Context, namespaceID, name string) (*IcebergTable, error)
	FindTableByLocation(ctx context.Context, location string) (*IcebergTable, error)
	// ListTables returns up to limit tables named after after.
	ListTables(ctx context.Context, namespaceID, after string, limit int) ([]IcebergTable, error)
	DeleteTable(ctx context.Context, id string) error
}

// IcebergDB runs transactions on a tenant's Iceberg metadata.
type IcebergDB interface {
	// Iceberg runs fn in a transaction as the service role, retrying it on
	// serialization failures.
	Iceberg(ctx context.Context, fn func(ctx context.Context, tx IcebergTx) error) error
}

// IcebergCatalog is an upstream Iceberg REST catalog whose warehouses are
// the shards. Its errors are *Error with the catalog's exception type as
// the code and its HTTP status.
type IcebergCatalog interface {
	// ListNamespaces lists a page of a warehouse's namespaces; it checks
	// that a warehouse exists.
	ListNamespaces(ctx context.Context, warehouse, pageToken string, pageSize int) (names []string, next string, err error)
	// CreateNamespace creates a namespace without properties.
	CreateNamespace(ctx context.Context, warehouse, namespace string) error
	DropNamespace(ctx context.Context, warehouse, namespace string) error
	// ListTables lists a page of a namespace's tables.
	ListTables(ctx context.Context, warehouse, namespace, pageToken string, pageSize int) (names []string, next string, err error)
	// CreateTable sends a CreateTableRequest and returns the
	// LoadTableResult as received.
	CreateTable(ctx context.Context, warehouse, namespace string, body json.RawMessage) (json.RawMessage, error)
	// LoadTable returns the LoadTableResult as received; snapshots is
	// "all" or "refs".
	LoadTable(ctx context.Context, warehouse, namespace, table, snapshots string) (json.RawMessage, error)
	TableExists(ctx context.Context, warehouse, namespace, table string) error
	// UpdateTable sends a CommitTableRequest and returns the
	// CommitTableResponse as received.
	UpdateTable(ctx context.Context, warehouse, namespace, table string, body json.RawMessage) (json.RawMessage, error)
	DropTable(ctx context.Context, warehouse, namespace, table string, purge bool) error
}

// IcebergCatalogDeleteJob drops the tables of a deleted analytics bucket,
// upstream and locally, then removes the bucket.
type IcebergCatalogDeleteJob struct {
	Tenant    string
	CatalogID string
}

// Kind implements Job.
func (IcebergCatalogDeleteJob) Kind() string { return JobIcebergCatalogDelete }

// IcebergReclaimJob frees the shard slots of Iceberg tables that exist
// neither locally nor upstream, one batch per job.
type IcebergReclaimJob struct {
	RunID  string
	DryRun bool
	// Tenant and Shard narrow the scan; zero values scan everything.
	Tenant string `json:",omitzero"`
	Shard  int64  `json:",omitzero"`
	// After is the reservation the batch starts after.
	After string `json:",omitzero"`
}

// Kind implements Job.
func (IcebergReclaimJob) Kind() string { return JobIcebergReclaim }
