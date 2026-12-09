package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/caredai/gstor/libs/core"
)

// Queue names.
const (
	QueueWebhooks     = "webhooks"
	QueueObjectDelete = "object-delete"
	QueueCDNPurge     = "cdn-purge"
	QueueLifecycle    = "lifecycle"
)

// Tenants opens tenants for the workers.
type Tenants interface {
	// Open returns the tenant and its store. The workers use only the
	// store's service transactions.
	Open(ctx context.Context, tenantID string) (core.Tenant, core.Store, error)
}

// Sender delivers a webhook event.
type Sender interface {
	Send(ctx context.Context, job core.WebhookJob) error
}

// Purger purges a CDN cache.
type Purger interface {
	// Purge purges an object, a bucket when name is empty, or the tenant
	// when bucketID is empty too.
	Purge(ctx context.Context, tenantID, bucketID, name string) error
}

// Waker wakes the lifecycle scheduler of a tenant.
type Waker interface {
	Wake(ctx context.Context, tenantID string) error
}

// Deps are what the workers act on. Sender, Purger and Waker may be nil:
// their jobs are then dropped, as when no webhook URL is configured.
type Deps struct {
	Tenants Tenants
	Backend core.Backend
	Sender  Sender
	Purger  Purger
	Waker   Waker
}

// Config holds the queue settings.
type Config struct {
	// Workers is how many jobs of each queue run at once in this process;
	// zero means 10.
	Workers int
	// PollInterval is how often idle queues look for jobs; zero means
	// River's default.
	PollInterval time.Duration
	// DeleteAllBeforeBatch is how many rows one batch of
	// object_delete_all_before deletes; zero means 1000.
	DeleteAllBeforeBatch int
	// DeleteAllBeforeBudget bounds one run of object_delete_all_before;
	// zero means 10s.
	DeleteAllBeforeBudget time.Duration
	// Insert, when true, makes a client that only inserts jobs and runs
	// none, for processes that relay outboxes without working.
	Insert bool
	Logger *slog.Logger
}

// Queue is the River client of the control database.
type Queue struct {
	client *river.Client[pgx.Tx]
	logger *slog.Logger
}

// Migrate creates or upgrades River's tables in the control database.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return fmt.Errorf("jobs: migrate: %w", err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("jobs: migrate: %w", err)
	}
	return nil
}

// New returns the queue on pool, a control database migrated with Migrate.
func New(pool *pgxpool.Pool, deps Deps, cfg Config) (*Queue, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	workers := cmp.Or(cfg.Workers, 10)
	rc := &river.Config{
		Logger:            cfg.Logger,
		FetchPollInterval: cfg.PollInterval,
		Workers:           river.NewWorkers(),
	}
	if cfg.PollInterval > 0 {
		// River refuses a cooldown longer than the poll interval.
		rc.FetchCooldown = min(cfg.PollInterval, river.FetchCooldownDefault)
	}
	if deps.Tenants == nil || deps.Backend == nil {
		return nil, errors.New("jobs: Deps.Tenants and Deps.Backend are required")
	}
	river.AddWorker(rc.Workers, &webhookWorker{deps: deps, logger: cfg.Logger})
	river.AddWorker(rc.Workers, &objectDeleteWorker{deps: deps})
	river.AddWorker(rc.Workers, &deleteAllBeforeWorker{
		deps:   deps,
		batch:  cmp.Or(cfg.DeleteAllBeforeBatch, 1000),
		budget: cmp.Or(cfg.DeleteAllBeforeBudget, 10*time.Second),
	})
	river.AddWorker(rc.Workers, &purgeWorker{deps: deps, logger: cfg.Logger})
	river.AddWorker(rc.Workers, &wakeWorker{deps: deps, logger: cfg.Logger})
	if !cfg.Insert {
		rc.Queues = map[string]river.QueueConfig{
			QueueWebhooks:     {MaxWorkers: workers},
			QueueObjectDelete: {MaxWorkers: workers},
			QueueCDNPurge:     {MaxWorkers: workers},
			QueueLifecycle:    {MaxWorkers: workers},
		}
	}
	client, err := river.NewClient(riverpgxv5.New(pool), rc)
	if err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	return &Queue{client: client, logger: cfg.Logger}, nil
}

// Start starts working the queues. A queue made with Config.Insert does
// not start.
func (q *Queue) Start(ctx context.Context) error {
	if err := q.client.Start(ctx); err != nil {
		return fmt.Errorf("jobs: start: %w", err)
	}
	return nil
}

// Stop stops fetching jobs and waits for running ones to finish, or for
// ctx to end.
func (q *Queue) Stop(ctx context.Context) error {
	if err := q.client.Stop(ctx); err != nil {
		return fmt.Errorf("jobs: stop: %w", err)
	}
	return nil
}

// Client returns the River client, for inspecting and retrying jobs.
func (q *Queue) Client() *river.Client[pgx.Tx] { return q.client }

// Insert inserts jobs directly, for work that does not follow a tenant
// metadata change.
func (q *Queue) Insert(ctx context.Context, jobs ...core.Job) error {
	params := make([]river.InsertManyParams, len(jobs))
	for i, j := range jobs {
		a, err := argsOf(j)
		if err != nil {
			return err
		}
		params[i] = river.InsertManyParams{Args: a}
	}
	if _, err := q.client.InsertMany(ctx, params); err != nil {
		return fmt.Errorf("jobs: insert: %w", err)
	}
	return nil
}
