package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
)

// Iceberg quota defaults of a single-tenant server.
const (
	DefaultIcebergMaxCatalogs   = 2
	DefaultIcebergMaxNamespaces = 25
	DefaultIcebergMaxTables     = 10
)

// IcebergFormat is the table format of analytics buckets.
const IcebergFormat = "ICEBERG"

// Lock keys of Iceberg metadata.
const (
	icebergCatalogCreationLock   = "iceberg:catalog:creation"
	icebergCatalogLock           = "iceberg:catalog:"
	icebergNamespaceCreationLock = "iceberg:namespace:creation"
	icebergNamespaceLock         = "iceberg:namespace:"
)

// icebergPageSize bounds the pages of namespaces and tables, and the
// pages cleanup reads.
const icebergPageSize = 1000

// IcebergConfig configures the Iceberg catalog of one tenant.
type IcebergConfig struct {
	Tenant string
	DB     core.IcebergDB
	// Catalog is the upstream REST catalog; its warehouses are the shards.
	Catalog core.IcebergCatalog
	Sharder core.Sharder
	// MaxCatalogs bounds the tenant's analytics buckets, MaxNamespaces
	// the namespaces of each and MaxTables the tables of each namespace.
	MaxCatalogs   int
	MaxNamespaces int
	MaxTables     int
	Logger        *slog.Logger
}

// Iceberg runs the analytics bucket and Iceberg catalog use cases of one
// tenant. Namespaces live only in the tenant database; tables are created
// upstream, on a shard, and recorded locally.
type Iceberg struct {
	cfg IcebergConfig
}

// NewIceberg returns the Iceberg service.
func NewIceberg(cfg IcebergConfig) *Iceberg {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Iceberg{cfg: cfg}
}

// RemoteNamespace is the upstream name of a namespace: the tenant and the
// namespace ID, with what the upstream refuses replaced by underscores.
func (s *Iceberg) RemoteNamespace(namespaceID string) string {
	return remoteNamespace(s.cfg.Tenant, namespaceID)
}

func remoteNamespace(tenant, namespaceID string) string {
	return remoteName(tenant) + "_" + strings.ReplaceAll(namespaceID, "-", "_")
}

var remoteUnsafe = regexp.MustCompile(`[^a-z0-9_]`)

func remoteName(s string) string { return remoteUnsafe.ReplaceAllString(strings.ToLower(s), "_") }

func (s *Iceberg) resource(catalogID, namespaceID, table string) core.ShardResource {
	return core.ShardResource{Kind: core.ShardIcebergTable, Tenant: s.cfg.Tenant, Bucket: catalogID, Name: namespaceID + "/" + table}
}

var icebergName = regexp.MustCompile(`^[a-z0-9][a-z0-9_]*[a-z0-9]$|^[a-z0-9]$`)

// ValidateIcebergName checks a namespace or table name.
func ValidateIcebergName(name string) error {
	const charset = "Resource name must contain only lowercase letters, numbers, and underscores, and must begin and end with a letter or number"
	switch {
	case len(name) < 1 || len(name) > 255:
		return core.InvalidParameter("namespace", "Resource name must be between 1 and 255 characters long")
	case !icebergName.MatchString(name), strings.ContainsAny(name, "-."):
		return core.InvalidParameter("namespace", charset)
	case strings.HasPrefix(name, "aws"):
		return core.InvalidParameter("namespace", `Resource name must not start with the reserved prefix "aws"`)
	}
	for _, suffix := range []string{"--iceberg", "--s3-table", IcebergBucketSuffix} {
		if strings.HasSuffix(name, suffix) {
			return core.InvalidParameter("namespace", `Resource name must not end with the reserved suffix "`+suffix+`"`)
		}
	}
	return nil
}

// CreateBucket creates an analytics bucket.
func (s *Iceberg) CreateBucket(ctx context.Context, name string) (core.AnalyticsBucket, error) {
	if strings.TrimSpace(name) != name {
		return core.AnalyticsBucket{}, core.InvalidBucketName(name)
	}
	if err := naming.CheckBucketName(name, IcebergBucketSuffix); err != nil {
		return core.AnalyticsBucket{}, core.InvalidBucketName(name).Wrap(err)
	}
	var b core.AnalyticsBucket
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		if err := tx.Lock(ctx, icebergCatalogCreationLock); err != nil {
			return err
		}
		n, err := tx.CountAnalyticsBuckets(ctx)
		if err != nil {
			return err
		}
		if n >= s.cfg.MaxCatalogs {
			cur, err := tx.FindAnalyticsBucket(ctx, name)
			if err != nil {
				return err
			}
			if cur != nil {
				return core.ResourceAlreadyExists().WithResource(name)
			}
			return core.IcebergMaximumResourceLimit("catalog", s.cfg.MaxCatalogs)
		}
		b, err = tx.CreateAnalyticsBucket(ctx, name)
		return err
	})
	return b, err
}

// ListBuckets lists analytics buckets.
func (s *Iceberg) ListBuckets(ctx context.Context, opts core.AnalyticsListOptions) ([]core.AnalyticsBucket, error) {
	var out []core.AnalyticsBucket
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		var err error
		out, err = tx.ListAnalyticsBuckets(ctx, opts)
		return err
	})
	return out, err
}

// DeleteBucket deletes an analytics bucket. The bucket is marked deleted
// at once, so that its name is free again, and a job drops its tables.
func (s *Iceberg) DeleteBucket(ctx context.Context, name string) error {
	return s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		b, err := tx.FindAnalyticsBucket(ctx, name)
		if err != nil {
			return err
		}
		if b == nil {
			return core.NoSuchBucket(name)
		}
		ok, err := tx.MarkAnalyticsBucketDeleted(ctx, b.ID)
		if err != nil {
			return err
		}
		if !ok {
			return core.NoSuchBucket(name)
		}
		return tx.Enqueue(ctx, core.IcebergCatalogDeleteJob{Tenant: s.cfg.Tenant, CatalogID: b.ID})
	})
}

func findCatalog(ctx context.Context, tx core.IcebergTx, warehouse string) (core.AnalyticsBucket, error) {
	b, err := tx.FindAnalyticsBucket(ctx, warehouse)
	if err != nil {
		return core.AnalyticsBucket{}, err
	}
	if b == nil {
		return core.AnalyticsBucket{}, core.NoSuchCatalog(warehouse)
	}
	return *b, nil
}

func findNamespace(ctx context.Context, tx core.IcebergTx, warehouse, namespace string) (core.AnalyticsBucket, core.IcebergNamespace, error) {
	cat, err := findCatalog(ctx, tx, warehouse)
	if err != nil {
		return cat, core.IcebergNamespace{}, err
	}
	ns, err := tx.FindNamespace(ctx, cat.ID, namespace)
	if err != nil {
		return cat, core.IcebergNamespace{}, err
	}
	if ns == nil {
		return cat, core.IcebergNamespace{}, core.NoSuchNamespace(namespace)
	}
	return cat, *ns, nil
}

// Catalog returns the analytics bucket a warehouse names.
func (s *Iceberg) Catalog(ctx context.Context, warehouse string) (core.AnalyticsBucket, error) {
	var b core.AnalyticsBucket
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		var err error
		b, err = findCatalog(ctx, tx, warehouse)
		return err
	})
	return b, err
}

// CreateNamespace creates a namespace, or merges properties into the one
// that exists. The upstream catalog is not involved.
func (s *Iceberg) CreateNamespace(ctx context.Context, warehouse, name string, properties map[string]string) (core.IcebergNamespace, error) {
	if err := ValidateIcebergName(name); err != nil {
		return core.IcebergNamespace{}, err
	}
	var ns core.IcebergNamespace
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		cat, err := findCatalog(ctx, tx, warehouse)
		if err != nil {
			return err
		}
		if err := tx.Lock(ctx, icebergNamespaceCreationLock); err != nil {
			return err
		}
		n, err := tx.CountNamespaces(ctx, cat.ID)
		if err != nil {
			return err
		}
		if n >= s.cfg.MaxNamespaces {
			cur, err := tx.FindNamespace(ctx, cat.ID, name)
			if err != nil {
				return err
			}
			if cur == nil {
				return core.IcebergMaximumResourceLimit("namespace", s.cfg.MaxNamespaces)
			}
		}
		ns, err = tx.UpsertNamespace(ctx, cat.ID, name, properties)
		return err
	})
	return ns, err
}

// pageSize bounds a page size.
func pageSize(n int) int {
	if n <= 0 || n > icebergPageSize {
		return icebergPageSize
	}
	return n
}

// ListNamespaces returns a page of namespaces and the token of the next.
func (s *Iceberg) ListNamespaces(ctx context.Context, warehouse, pageToken string, size int) ([]core.IcebergNamespace, string, error) {
	size = pageSize(size)
	var out []core.IcebergNamespace
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		cat, err := findCatalog(ctx, tx, warehouse)
		if err != nil {
			return err
		}
		out, err = tx.ListNamespaces(ctx, cat.ID, pageToken, size+1)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if len(out) > size {
		out = out[:size]
		return out, out[size-1].Name, nil
	}
	return out, "", nil
}

// Namespace returns a namespace.
func (s *Iceberg) Namespace(ctx context.Context, warehouse, name string) (core.IcebergNamespace, error) {
	var ns core.IcebergNamespace
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		var err error
		_, ns, err = findNamespace(ctx, tx, warehouse, name)
		return err
	})
	return ns, err
}

// DropNamespace deletes an empty namespace.
func (s *Iceberg) DropNamespace(ctx context.Context, warehouse, name string) error {
	return s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		_, ns, err := findNamespace(ctx, tx, warehouse, name)
		if err != nil {
			return err
		}
		if err := tx.Lock(ctx, icebergNamespaceLock+ns.ID); err != nil {
			return err
		}
		n, err := tx.CountTables(ctx, ns.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return core.IcebergResourceNotEmpty("namespace", name)
		}
		return tx.DeleteNamespace(ctx, ns)
	})
}

// ListTables returns a page of a namespace's tables and the token of the
// next.
func (s *Iceberg) ListTables(ctx context.Context, warehouse, namespace, pageToken string, size int) ([]core.IcebergTable, string, error) {
	size = pageSize(size)
	var out []core.IcebergTable
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		_, ns, err := findNamespace(ctx, tx, warehouse, namespace)
		if err != nil {
			return err
		}
		out, err = tx.ListTables(ctx, ns.ID, pageToken, size+1)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if len(out) > size {
		out = out[:size]
		return out, out[size-1].Name, nil
	}
	return out, "", nil
}

// CreateTableRequest is an Iceberg CreateTableRequest.
type CreateTableRequest struct {
	Name        string
	StageCreate bool
	// Body is the request as the client sent it; it goes upstream as is.
	Body json.RawMessage
}

// createdTable is what CreateTable reads of a LoadTableResult.
type createdTable struct {
	Metadata struct {
		Location string `json:"location"`
		UUID     string `json:"table-uuid"`
	} `json:"metadata"`
}

// CreateTable creates a table upstream, on a shard, and records it. A
// failure after the upstream table was made drops it again, unless the
// creation was only staged.
func (s *Iceberg) CreateTable(ctx context.Context, warehouse, namespace string, r CreateTableRequest) (json.RawMessage, error) {
	if err := ValidateIcebergName(r.Name); err != nil {
		return nil, err
	}
	var (
		result      json.RawMessage
		reservation *core.Reservation
		res         core.ShardResource
		remote      struct{ warehouse, namespace string }
		confirmed   bool
		done        bool
	)
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		cat, ns, err := findNamespace(ctx, tx, warehouse, namespace)
		if err != nil {
			return err
		}
		if err := tx.Lock(ctx, icebergNamespaceLock+ns.ID); err != nil {
			return err
		}
		cur, err := tx.FindTable(ctx, ns.ID, r.Name)
		if err != nil {
			return err
		}
		if cur != nil {
			return core.IcebergTableExists(r.Name)
		}
		n, err := tx.CountTables(ctx, ns.ID)
		if err != nil {
			return err
		}
		if n >= s.cfg.MaxTables {
			return core.IcebergMaximumResourceLimit("table", s.cfg.MaxTables)
		}
		res = s.resource(cat.ID, ns.ID, r.Name)
		rv, err := s.cfg.Sharder.Reserve(ctx, res)
		if err != nil {
			return err
		}
		reservation = &rv
		remoteNS := s.RemoteNamespace(ns.ID)
		err = s.cfg.Catalog.CreateNamespace(ctx, rv.Key, remoteNS)
		if err != nil && !core.HasCode(err, core.CodeIcebergAlreadyExists) {
			return err
		}
		if result, err = s.cfg.Catalog.CreateTable(ctx, rv.Key, remoteNS, r.Body); err != nil {
			return err
		}
		remote.warehouse, remote.namespace = rv.Key, remoteNS
		var created createdTable
		if err := json.Unmarshal(result, &created); err != nil || created.Metadata.Location == "" {
			return core.InternalError("Iceberg catalog returned a table without a location").Wrap(err)
		}
		_, err = tx.CreateTable(ctx, core.IcebergTable{
			CatalogID: cat.ID, NamespaceID: ns.ID, Name: r.Name, Location: created.Metadata.Location,
			RemoteTableID: created.Metadata.UUID, ShardKey: rv.Key, ShardID: rv.Shard.ID,
		})
		if err != nil {
			return err
		}
		if err := s.cfg.Sharder.Confirm(ctx, rv.ID, res); err != nil {
			return err
		}
		confirmed, done = true, true
		return nil
	})
	if err == nil {
		return result, nil
	}
	if done {
		// The commit failed: whether the row was written is unknown, so
		// the upstream table and its slot stay.
		return nil, err
	}
	cleanup := context.WithoutCancel(ctx)
	if remote.warehouse != "" && !r.StageCreate {
		derr := s.cfg.Catalog.DropTable(cleanup, remote.warehouse, remote.namespace, r.Name, true)
		if derr != nil && !absent(derr) {
			s.cfg.Logger.ErrorContext(ctx, "[Iceberg] Failed to drop remote table after local create failed",
				"tenant", s.cfg.Tenant, "warehouse", remote.warehouse, "namespace", remote.namespace, "table", r.Name, "error", derr)
		}
	}
	if reservation != nil {
		var rerr error
		if confirmed {
			rerr = s.cfg.Sharder.Free(cleanup, reservation.Shard.ID, res)
		} else {
			rerr = s.cfg.Sharder.Cancel(cleanup, reservation.ID)
		}
		if rerr != nil {
			s.cfg.Logger.WarnContext(ctx, "iceberg: release shard slot", "tenant", s.cfg.Tenant, "table", r.Name, "error", rerr)
		}
	}
	return nil, err
}

// absent reports whether an upstream error says the table or namespace is
// not there.
func absent(err error) bool {
	ce := core.AsError(err)
	return ce != nil && ce.Status == 404 && (ce.Code == core.CodeNoSuchTable || ce.Code == core.CodeNoSuchNamespace)
}

// findTable looks up a table locally.
func (s *Iceberg) findTable(ctx context.Context, warehouse, namespace, name string) (core.IcebergTable, error) {
	var t core.IcebergTable
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		_, ns, err := findNamespace(ctx, tx, warehouse, namespace)
		if err != nil {
			return err
		}
		cur, err := tx.FindTable(ctx, ns.ID, name)
		if err != nil {
			return err
		}
		if cur == nil {
			return core.NoSuchTable(name)
		}
		if cur.ShardKey == "" {
			return core.ShardNotFound(name)
		}
		t = *cur
		return nil
	})
	return t, err
}

// LoadTable returns the upstream LoadTableResult of a table; snapshots
// defaults to all.
func (s *Iceberg) LoadTable(ctx context.Context, warehouse, namespace, name, snapshots string) (json.RawMessage, error) {
	t, err := s.findTable(ctx, warehouse, namespace, name)
	if err != nil {
		return nil, err
	}
	if snapshots == "" {
		snapshots = "all"
	}
	return s.cfg.Catalog.LoadTable(ctx, t.ShardKey, s.RemoteNamespace(t.NamespaceID), name, snapshots)
}

// TableExists checks a table locally and upstream.
func (s *Iceberg) TableExists(ctx context.Context, warehouse, namespace, name string) error {
	t, err := s.findTable(ctx, warehouse, namespace, name)
	if err != nil {
		return err
	}
	return s.cfg.Catalog.TableExists(ctx, t.ShardKey, s.RemoteNamespace(t.NamespaceID), name)
}

// UpdateTable commits a CommitTableRequest upstream.
func (s *Iceberg) UpdateTable(ctx context.Context, warehouse, namespace, name string, body json.RawMessage) (json.RawMessage, error) {
	t, err := s.findTable(ctx, warehouse, namespace, name)
	if err != nil {
		return nil, err
	}
	return s.cfg.Catalog.UpdateTable(ctx, t.ShardKey, s.RemoteNamespace(t.NamespaceID), name, body)
}

// DropTable drops a table upstream and locally, frees its slot, and drops
// the upstream namespace once it is empty.
func (s *Iceberg) DropTable(ctx context.Context, warehouse, namespace, name string, purge bool) error {
	return s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		cat, ns, err := findNamespace(ctx, tx, warehouse, namespace)
		if err != nil {
			return err
		}
		if err := tx.Lock(ctx, icebergNamespaceLock+ns.ID); err != nil {
			return err
		}
		t, err := tx.FindTable(ctx, ns.ID, name)
		if err != nil {
			return err
		}
		if t == nil {
			return core.NoSuchTable(name)
		}
		if t.ShardKey == "" {
			return core.ShardNotFound(name)
		}
		if err := tx.DeleteTable(ctx, t.ID); err != nil {
			return err
		}
		remoteNS := s.RemoteNamespace(ns.ID)
		if err := s.cfg.Catalog.DropTable(ctx, t.ShardKey, remoteNS, name, purge); err != nil && !absent(err) {
			return err
		}
		if err := s.dropRemoteNamespaceIfEmpty(ctx, t.ShardKey, remoteNS); err != nil {
			return err
		}
		return s.cfg.Sharder.Free(ctx, t.ShardID, s.resource(cat.ID, ns.ID, name))
	})
}

func (s *Iceberg) dropRemoteNamespaceIfEmpty(ctx context.Context, warehouse, namespace string) error {
	names, _, err := s.cfg.Catalog.ListTables(ctx, warehouse, namespace, "", 1)
	if absent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return nil
	}
	if err := s.cfg.Catalog.DropNamespace(ctx, warehouse, namespace); err != nil && !absent(err) {
		return err
	}
	return nil
}

// FindTableByLocation returns the table whose data lives at location, or
// nil.
func (s *Iceberg) FindTableByLocation(ctx context.Context, location string) (*core.IcebergTable, error) {
	var t *core.IcebergTable
	err := s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		var err error
		t, err = tx.FindTableByLocation(ctx, location)
		return err
	})
	return t, err
}

// DeleteCatalog drops the tables of a deleted analytics bucket upstream
// and locally, frees their slots, and removes the bucket. The catalog
// should be strict, so that only a structured 404 counts as absence. A
// bucket already removed is done.
func (s *Iceberg) DeleteCatalog(ctx context.Context, catalogID string) error {
	return s.cfg.DB.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		if err := tx.Lock(ctx, icebergCatalogLock+catalogID); err != nil {
			return err
		}
		cat, err := tx.FindAnalyticsBucketByID(ctx, catalogID)
		if err != nil || cat == nil {
			return err
		}
		if cat.DeletedAt == nil {
			return &core.Error{Code: core.CodeInvalidRequest, Status: 409, Message: "Catalog " + catalogID + " is not marked for deletion"}
		}
		verified := map[string]bool{}
		after := ""
		for {
			page, err := tx.ListNamespaces(ctx, cat.ID, after, icebergPageSize)
			if err != nil {
				return err
			}
			for _, ns := range page {
				if err := s.deleteNamespace(ctx, tx, cat.ID, ns, verified); err != nil {
					return fmt.Errorf("iceberg: delete namespace %s of catalog %s: %w", ns.Name, cat.ID, err)
				}
			}
			if len(page) < icebergPageSize {
				break
			}
			after = page[len(page)-1].Name
		}
		return tx.DeleteAnalyticsBucket(ctx, cat.ID)
	})
}

// deleteNamespace drops a namespace's tables on every shard, then the
// upstream namespaces it used, then the namespace when it had tables.
func (s *Iceberg) deleteNamespace(ctx context.Context, tx core.IcebergTx, catalogID string, ns core.IcebergNamespace, verified map[string]bool) error {
	remoteNS := s.RemoteNamespace(ns.ID)
	touched := map[string]bool{}
	after := ""
	for {
		page, err := tx.ListTables(ctx, ns.ID, after, icebergPageSize)
		if err != nil {
			return err
		}
		for _, t := range page {
			if t.ShardKey == "" {
				continue
			}
			if !verified[t.ShardKey] {
				// A missing warehouse must not pass for missing tables.
				if _, _, err := s.cfg.Catalog.ListNamespaces(ctx, t.ShardKey, "", 1); err != nil {
					return fmt.Errorf("verify warehouse %s: %w", t.ShardKey, err)
				}
				verified[t.ShardKey] = true
			}
			touched[t.ShardKey] = true
			if err := s.cfg.Catalog.DropTable(ctx, t.ShardKey, remoteNS, t.Name, true); err != nil && !absent(err) {
				return err
			}
			if err := tx.DeleteTable(ctx, t.ID); err != nil {
				return err
			}
			if err := s.cfg.Sharder.Free(ctx, t.ShardID, s.resource(catalogID, ns.ID, t.Name)); err != nil {
				return err
			}
		}
		if len(page) < icebergPageSize {
			break
		}
		after = page[len(page)-1].Name
	}
	for _, wh := range slices.Sorted(maps.Keys(touched)) {
		if err := s.purgeRemoteNamespace(ctx, wh, remoteNS); err != nil {
			return err
		}
	}
	if len(touched) == 0 {
		return nil
	}
	return tx.DeleteNamespace(ctx, ns)
}

// purgeRemoteNamespace drops every table of an upstream namespace, those
// without a local row included, then the namespace.
func (s *Iceberg) purgeRemoteNamespace(ctx context.Context, warehouse, namespace string) error {
	token := ""
	for {
		names, next, err := s.cfg.Catalog.ListTables(ctx, warehouse, namespace, token, icebergPageSize)
		if absent(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := s.cfg.Catalog.DropTable(ctx, warehouse, namespace, n, true); err != nil && !absent(err) {
				return err
			}
		}
		if next == "" || next == token {
			break
		}
		token = next
	}
	if err := s.cfg.Catalog.DropNamespace(ctx, warehouse, namespace); err != nil && !absent(err) {
		return err
	}
	return nil
}

// ParseCreateTable reads the name and stage-create flag of a
// CreateTableRequest and checks its required fields. The body is kept as
// sent, but for warehouse and namespace, which belong to the path.
//
// A location is refused: the catalog assigns it. Locations are unique only
// within a tenant's database, so a location chosen by the client could
// name another tenant's table data in a shared warehouse.
func ParseCreateTable(body []byte) (CreateTableRequest, error) {
	var fields map[string]json.RawMessage
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := d.Decode(&fields); err != nil || fields == nil {
		return CreateTableRequest{}, core.InvalidRequest("body must be object")
	}
	var r CreateTableRequest
	if raw, ok := fields["name"]; !ok {
		return r, core.InvalidRequest("body must have required property 'name'")
	} else if err := json.Unmarshal(raw, &r.Name); err != nil {
		return r, core.InvalidRequest("body/name must be string")
	}
	if raw, ok := fields["schema"]; !ok {
		return r, core.InvalidRequest("body must have required property 'schema'")
	} else if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return r, core.InvalidRequest("body/schema must be object")
	}
	if raw, ok := fields["location"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return r, core.InvalidRequest("body/location is not supported: the catalog assigns table locations")
	}
	if raw, ok := fields["stage-create"]; ok {
		if err := json.Unmarshal(raw, &r.StageCreate); err != nil {
			return r, core.InvalidRequest("body/stage-create must be boolean")
		}
	}
	delete(fields, "warehouse")
	delete(fields, "namespace")
	out, err := marshalNoEscape(fields)
	if err != nil {
		return r, fmt.Errorf("iceberg: encode create table request: %w", err)
	}
	r.Body = out
	return r, nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
