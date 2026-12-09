package app

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/apps/server/internal/config"
	s3proto "github.com/caredai/gstor/apps/server/internal/s3"
	"github.com/caredai/gstor/libs/backend"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/store/control"
)

// reclaimTimeout bounds each upstream check of a shard slot reclaim.
const reclaimTimeout = 3 * time.Second

// wireIceberg builds the upstream catalog client and the warehouse shards:
// the warehouse for a single tenant, the shards, seeded into the control
// database's catalog, for many. A multi-tenant server without catalog
// credentials serves no Iceberg catalog.
func (a *App) wireIceberg(ctx context.Context, now func() time.Time) error {
	cfg := a.cfg
	if !cfg.IcebergEnabled && !cfg.TenancyMultiTenant {
		return nil
	}
	rc := backend.IcebergRESTConfig{
		URL: cfg.IcebergCatalogURL, Region: cmp.Or(cfg.IcebergCatalogRegion, cfg.BackendS3Region),
		AccessKeyID: cfg.IcebergCatalogAccessKeyID, SecretAccessKey: cfg.IcebergCatalogSecretAccessKey,
		Timeout: cfg.IcebergCatalogTimeout, Now: now,
	}
	if cfg.IcebergCatalogAuthType == config.IcebergAuthToken {
		rc.Token = cfg.IcebergCatalogToken
	} else if rc.AccessKeyID == "" {
		rc.AccessKeyID, rc.SecretAccessKey = cfg.BackendS3AccessKeyID, cfg.BackendS3SecretAccessKey
	}
	if rc.Token == "" && rc.AccessKeyID == "" && !cfg.IcebergEnabled {
		a.logger.InfoContext(ctx, "iceberg: no catalog credentials; the Iceberg catalog is not served")
		return nil
	}
	c, err := backend.NewIcebergREST(rc)
	if err != nil {
		return fmt.Errorf("app: iceberg: %w", err)
	}
	a.icebergCatalog = c
	if !cfg.TenancyMultiTenant {
		a.icebergSharder = storage.FixedShard{Key: cfg.IcebergWarehouse}
		return nil
	}
	shards := control.NewShards(a.controlPool)
	if len(cfg.IcebergShards) > 0 {
		if err := shards.Seed(ctx, core.ShardIcebergTable, cfg.IcebergShards); err != nil {
			return fmt.Errorf("app: %w", err)
		}
	}
	a.icebergSharder, a.icebergShards = shards, shards
	return nil
}

// icebergJobs deletes catalogs and reclaims shard slots for the workers,
// with a strict catalog client, so that only a structured 404 counts as
// absence.
type icebergJobs struct {
	a *App
}

func (j icebergJobs) service(ctx context.Context, tenantID string) (*storage.Iceberg, error) {
	t, err := j.a.tenants.Tenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return storage.NewIceberg(storage.IcebergConfig{
		Tenant: t.ID, DB: t.DB, Catalog: j.a.icebergCatalog.With(true, 0), Sharder: j.a.icebergSharder, Logger: j.a.logger,
	}), nil
}

func (j icebergJobs) DeleteCatalog(ctx context.Context, tenantID, catalogID string) error {
	svc, err := j.service(ctx, tenantID)
	if err != nil {
		return err
	}
	return svc.DeleteCatalog(ctx, catalogID)
}

func (j icebergJobs) Reclaim(ctx context.Context, job core.IcebergReclaimJob) (string, error) {
	if j.a.icebergShards == nil {
		return "", nil
	}
	res, err := storage.ReclaimIcebergSlots(ctx, storage.IcebergReclaimConfig{
		Shards:  j.a.icebergShards,
		Catalog: j.a.icebergCatalog.With(true, reclaimTimeout),
		Tenant:  j.tenantDB,
		Logger:  j.a.logger,
	}, job)
	j.a.logger.InfoContext(ctx, "iceberg: reclaim shard slots", "run_id", job.RunID, "dry_run", job.DryRun,
		"scanned", res.Scanned, "reclaimed", res.Reclaimed, "reclaimable", res.Reclaimable,
		"local_table", res.LocalTable, "upstream_table", res.UpstreamTable, "changed", res.Changed,
		"unsupported", res.Unsupported, "skipped", res.Skipped, "reclaimed_ids", res.ReclaimedIDs, "next", res.Next)
	return res.Next, err
}

// tenantDB returns a tenant's database, or nil for a tenant that no
// longer exists.
func (j icebergJobs) tenantDB(ctx context.Context, tenantID string) (core.IcebergDB, error) {
	t, err := j.a.tenants.Tenant(ctx, tenantID)
	if core.HasCode(err, core.CodeTenantNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t.DB, nil
}

// icebergTables serves the objects of Iceberg tables over the S3 protocol
// when the backend is S3, whose client reaches the warehouse buckets.
func (a *App) icebergTables() *s3proto.IcebergTables {
	b, ok := a.backend.(*backend.S3)
	if a.icebergCatalog == nil || !ok {
		return nil
	}
	return &s3proto.IcebergTables{
		Warehouse: func(ctx context.Context, req *api.Request, location string) (string, error) {
			svc := storage.NewIceberg(storage.IcebergConfig{Tenant: req.Tenant.ID, DB: req.Tenant.DB, Logger: a.logger})
			t, err := svc.FindTableByLocation(ctx, location)
			if err != nil || t == nil {
				return "", err
			}
			bucket, _, _ := strings.Cut(strings.TrimPrefix(t.Location, "s3://"), "/")
			return bucket, nil
		},
		Backend:       func(bucket string) core.Backend { return b.Raw(bucket) },
		FullPath:      a.cfg.IcebergBucketDetectionMode == config.IcebergDetectPath,
		DeleteEnabled: a.cfg.IcebergS3DeleteEnabled,
	}
}
