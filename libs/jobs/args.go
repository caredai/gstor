package jobs

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/riverqueue/river"

	"github.com/caredai/gstor/libs/core"
)

// maxAttempts is how often a job runs before River discards it: upstream's
// 20 retries.
const maxAttempts = 21

// queues maps each job kind to its queue.
var queues = map[string]string{
	core.JobWebhook:               QueueWebhooks,
	core.JobObjectDelete:          QueueObjectDelete,
	core.JobObjectDeleteAllBefore: QueueObjectDelete,
	core.JobObjectBackup:          QueueObjectDelete,
	core.JobTenantMigrate:         QueueTenantMigrations,
	core.JobPurgeCache:            QueueCDNPurge,
	core.JobLifecycleTenantWake:   QueueLifecycle,
	core.JobLifecycleBucketRun:    QueueLifecycle,
	jobLifecycleScan:              QueueLifecycle,
	core.JobIcebergCatalogDelete:  QueueIceberg,
	core.JobIcebergReclaim:        QueueIceberg,
}

// rawArgs is a job in its JSON encoding, as the outbox holds it.
type rawArgs struct {
	kind    string
	payload json.RawMessage
}

func (a rawArgs) Kind() string { return a.kind }

func (a rawArgs) MarshalJSON() ([]byte, error) { return a.payload, nil }

func (a rawArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: queues[a.kind], MaxAttempts: maxAttempts}
}

// newArgs returns the River arguments of an encoded job; it fails on a
// kind no worker handles.
func newArgs(kind string, payload []byte) (rawArgs, error) {
	if _, ok := queues[kind]; !ok {
		return rawArgs{}, fmt.Errorf("jobs: unknown job kind %q", kind)
	}
	if !json.Valid(payload) {
		return rawArgs{}, fmt.Errorf("jobs: %s job: invalid JSON payload", kind)
	}
	return rawArgs{kind: kind, payload: payload}, nil
}

func argsOf(j core.Job) (rawArgs, error) {
	b, err := json.Marshal(j)
	if err != nil {
		return rawArgs{}, fmt.Errorf("jobs: encode %s job: %w", j.Kind(), err)
	}
	return newArgs(j.Kind(), b)
}

// backoff is an exponential retry delay: base after the first attempt,
// doubling up to limit. With jitter, the delay is drawn from its upper half
// so that jobs failed together do not come back together.
type backoff struct {
	base, limit time.Duration
	jitter      bool
}

var (
	// defaultBackoff rides out a receiver or object store outage: 1s
	// doubling to about 9 hours, some 2.3 days over 21 attempts.
	defaultBackoff = backoff{base: time.Second, limit: 32768 * time.Second}
	// cleanupBackoff waits out object store throttling, which takes minutes
	// to clear: 30s doubling to 6 hours, jittered.
	cleanupBackoff = backoff{base: 30 * time.Second, limit: 6 * time.Hour, jitter: true}
)

// next returns when the job, after its attempt-th failed attempt, runs
// again.
func (b backoff) next(now time.Time, attempt int) time.Time {
	d := b.limit
	if shift := attempt - 1; shift < 40 {
		d = min(b.base<<max(shift, 0), b.limit)
	}
	if b.jitter && d > 1 {
		d = d/2 + rand.N(d/2) //nolint:gosec // jitter needs no cryptographic randomness
	}
	return now.Add(d)
}
