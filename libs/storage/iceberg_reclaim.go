package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"

	"github.com/caredai/gstor/libs/core"
)

// ReclaimBatchSize is how many allocations one reclaim batch looks at.
const ReclaimBatchSize = 100

// ShardAllocations lists and reclaims the confirmed slots of a shard
// catalog.
type ShardAllocations interface {
	// Allocations returns up to limit allocations of kind after the
	// reservation ID after; empty tenant and zero shard match all.
	Allocations(ctx context.Context, kind, tenant string, shard int64, after string, limit int) ([]core.ShardAllocation, error)
	// Reclaim locks an allocation and frees its slot when check says so.
	// It reports false when the allocation is gone, and fails with a
	// LockTimeout error when the locks are busy.
	Reclaim(ctx context.Context, kind, reservationID string,
		check func(ctx context.Context, a core.ShardAllocation) (bool, error)) (bool, error)
}

// IcebergReclaimConfig configures ReclaimIcebergSlots.
type IcebergReclaimConfig struct {
	Shards ShardAllocations
	// Catalog should be strict, so that only a structured 404 counts as a
	// missing table.
	Catalog core.IcebergCatalog
	// Tenant returns a tenant's Iceberg metadata, or nil for a tenant that
	// no longer exists.
	Tenant func(ctx context.Context, tenantID string) (core.IcebergDB, error)
	Logger *slog.Logger
}

// ReclaimResult counts what a reclaim batch found.
type ReclaimResult struct {
	Scanned, Reclaimed, Reclaimable int
	// LocalTable and UpstreamTable count slots kept because the table
	// exists locally or upstream.
	LocalTable, UpstreamTable int
	// Changed counts allocations that changed meanwhile, Unsupported those
	// whose resource ID does not name a table, and Skipped those whose
	// locks were busy.
	Changed, Unsupported, Skipped int
	ReclaimedIDs                  []string
	// Next is where the next batch starts; empty after the last.
	Next string
}

var icebergResourceID = regexp.MustCompile(`(?i)^iceberg-table::.+::([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/([^/]+)$`)

// ReclaimIcebergSlots looks at one batch of Iceberg table allocations and
// frees the slots of tables that exist neither locally nor upstream; a dry
// run only counts them. It stops at the first unexpected error.
func ReclaimIcebergSlots(ctx context.Context, cfg IcebergReclaimConfig, job core.IcebergReclaimJob) (ReclaimResult, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	var out ReclaimResult
	batch, err := cfg.Shards.Allocations(ctx, core.ShardIcebergTable, job.Tenant, job.Shard, job.After, ReclaimBatchSize)
	if err != nil {
		return out, err
	}
	// A missing warehouse must not pass for missing tables: check each
	// shard before anything is freed.
	verified := map[string]bool{}
	for _, a := range batch {
		if verified[a.Shard.Key] {
			continue
		}
		if _, _, err := cfg.Catalog.ListNamespaces(ctx, a.Shard.Key, "", 1); err != nil {
			return out, fmt.Errorf("iceberg: verify warehouse %s: %w", a.Shard.Key, err)
		}
		verified[a.Shard.Key] = true
	}
	for _, a := range batch {
		out.Scanned++
		m := icebergResourceID.FindStringSubmatch(a.ResourceID)
		if m == nil || a.Tenant == "" {
			out.Unsupported++
			continue
		}
		namespaceID, table := m[1], m[2]
		var outcome *int
		found, err := cfg.Shards.Reclaim(ctx, core.ShardIcebergTable, a.ReservationID, func(ctx context.Context, a core.ShardAllocation) (bool, error) {
			local, err := localTable(ctx, cfg, a.Tenant, namespaceID, table)
			if err != nil {
				return false, err
			}
			if local {
				outcome = &out.LocalTable
				return false, nil
			}
			_, err = cfg.Catalog.LoadTable(ctx, a.Shard.Key, remoteNamespace(a.Tenant, namespaceID), table, "")
			switch {
			case err == nil:
				outcome = &out.UpstreamTable
				return false, nil
			case !absent(err):
				return false, err
			case job.DryRun:
				outcome = &out.Reclaimable
				return false, nil
			}
			outcome = &out.Reclaimed
			return true, nil
		})
		switch {
		case errors.Is(err, core.ErrLockTimeout):
			out.Skipped++
			continue
		case err != nil:
			cfg.Logger.ErrorContext(ctx, "iceberg: reclaim shard slot", "run_id", job.RunID, "reservation", a.ReservationID,
				"tenant", a.Tenant, "shard", a.Shard.ID, "error", err)
			return out, err
		case !found:
			out.Changed++
			continue
		}
		*outcome++
		if outcome == &out.Reclaimed {
			out.ReclaimedIDs = append(out.ReclaimedIDs, a.ReservationID)
		}
	}
	if len(batch) == ReclaimBatchSize {
		out.Next = batch[len(batch)-1].ReservationID
	}
	return out, nil
}

// localTable reports whether a tenant still records a table, waiting for
// a creation or deletion of the namespace's tables in progress.
func localTable(ctx context.Context, cfg IcebergReclaimConfig, tenant, namespaceID, table string) (bool, error) {
	db, err := cfg.Tenant(ctx, tenant)
	if err != nil || db == nil {
		return false, err
	}
	found := false
	err = db.Iceberg(ctx, func(ctx context.Context, tx core.IcebergTx) error {
		if err := tx.Lock(ctx, icebergNamespaceLock+namespaceID); err != nil {
			return err
		}
		t, err := tx.FindTable(ctx, namespaceID, table)
		found = t != nil
		return err
	})
	return found, err
}
