package jobs

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/core/coretest"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/store"
)

type storeTenants struct{ db *store.DB }

func (s storeTenants) Open(_ context.Context, id string) (core.Tenant, core.Store, error) {
	return core.Tenant{ID: id}, s.db.Scoped(core.Scope{Principal: core.Principal{Role: core.RoleService}}), nil
}

type syncSender struct {
	mu   sync.Mutex
	sent []core.WebhookJob
}

func (s *syncSender) Send(_ context.Context, j core.WebhookJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, j)
	return nil
}

func TestRelayAndRiver(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	pool := srv.Database(t)
	// River shares the tenant database here; in production it lives in the
	// control database.
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	db := store.New(pool, "t", store.Config{})
	backend := coretest.NewBackend()
	sender := &syncSender{}
	q, err := New(pool, Deps{Tenants: storeTenants{db}, Backend: backend, Sender: sender}, Config{PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	svc := db.Scoped(core.Scope{Principal: core.Principal{Role: core.RoleService}})
	version := core.NewUUID()
	l := naming.Location{Tenant: "t", Bucket: "b", Key: "k", Version: version}
	if _, err := backend.Put(ctx, l, strings.NewReader("abc"), core.PutOptions{Size: 3}); err != nil {
		t.Fatal(err)
	}
	err = svc.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.CreateBucket(ctx, core.Bucket{ID: "b", Name: "b"}); err != nil {
			return err
		}
		return tx.Enqueue(ctx,
			core.WebhookJob{Event: core.EventObjectRemoved, Tenant: "t", BucketID: "b", Name: "k", Version: version},
			core.ObjectDeleteJob{Tenant: "t", BucketID: "b", Name: "k", Version: version})
	})
	if err != nil {
		t.Fatal(err)
	}

	events, cancel := q.Client().Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer cancel()
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Stop(context.WithoutCancel(ctx)) }()

	relay := NewRelay(q)
	relay.Batch = 1
	n, err := relay.Drain(ctx, db)
	if err != nil || n != 2 {
		t.Fatalf("Drain = %d, %v, want = 2", n, err)
	}
	if n, err := relay.Drain(ctx, db); err != nil || n != 0 {
		t.Fatalf("second Drain = %d, %v, want = 0", n, err)
	}

	timeout := time.After(30 * time.Second)
	for done := 0; done < 2; {
		select {
		case ev := <-events:
			if ev.Kind != river.EventKindJobCompleted {
				t.Fatalf("job %s failed: %+v", ev.Job.Kind, ev.Job.Errors)
			}
			done++
		case <-timeout:
			t.Fatal("jobs did not complete")
		}
	}
	if _, ok := backend.Bytes(l); ok {
		t.Error("object bytes were not deleted")
	}
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if len(sender.sent) != 1 || sender.sent[0].Version != version {
		t.Errorf("sent = %+v", sender.sent)
	}
}
