package core

import "time"

// Job is work queued with a metadata change, run by a worker once the
// transaction commits. Kind names the worker.
type Job interface {
	Kind() string
}

// OutboxEntry is a job as it sits in a tenant's outbox: its kind and its
// JSON encoding.
type OutboxEntry struct {
	ID      int64
	Kind    string
	Payload []byte
}

// Job kinds.
const (
	JobWebhook               = "webhook"
	JobObjectDelete          = "object_delete"
	JobObjectDeleteAllBefore = "object_delete_all_before"
	JobPurgeCache            = "purge_cdn_cache"
	JobLifecycleTenantWake   = "lifecycle_tenant_wake"
)

// EventType is a webhook event type.
type EventType string

// Webhook event types.
const (
	EventObjectCreatedPut   EventType = "ObjectCreated:Put"
	EventObjectCreatedPost  EventType = "ObjectCreated:Post"
	EventObjectCreatedCopy  EventType = "ObjectCreated:Copy"
	EventObjectCreatedMove  EventType = "ObjectCreated:Move"
	EventObjectRemoved      EventType = "ObjectRemoved:Delete"
	EventObjectRemovedMove  EventType = "ObjectRemoved:Move"
	EventObjectPromoted     EventType = "ObjectPromoted:Delete"
	EventObjectPromotedMove EventType = "ObjectPromoted:Move"
)

// UploadType is how an object was uploaded.
type UploadType string

// Upload types.
const (
	UploadStandard  UploadType = "standard"
	UploadS3        UploadType = "s3"
	UploadResumable UploadType = "resumable"
)

// WebhookJob delivers one object event.
type WebhookJob struct {
	Event    EventType
	Tenant   string
	BucketID string
	Name     string
	Version  string
	Metadata *ObjectMetadata
	// OldObject is the source of a move.
	OldObject *ObjectTarget
	// OldBucketID is the bucket of OldObject.
	OldBucketID string
	// Replaced is the row the change replaced in place, if any.
	Replaced *ReplacedRow
	// BytesChanged and ObjectsChanged are the tenant usage deltas.
	BytesChanged   int64
	ObjectsChanged int64
	UploadType     UploadType
	RequestID      string
	// At orders the events of one key; a later event wins.
	At time.Time
}

// Kind implements Job.
func (WebhookJob) Kind() string { return JobWebhook }

// ObjectDeleteJob deletes the bytes of an object version no row
// references. The worker first checks that no row has come to reference it.
type ObjectDeleteJob struct {
	Tenant   string
	BucketID string
	Name     string
	Version  string
}

// Kind implements Job.
func (ObjectDeleteJob) Kind() string { return JobObjectDelete }

// ObjectDeleteAllBeforeJob empties a bucket of rows created before a time.
type ObjectDeleteAllBeforeJob struct {
	Tenant   string
	BucketID string
	Before   time.Time
}

// Kind implements Job.
func (ObjectDeleteAllBeforeJob) Kind() string { return JobObjectDeleteAllBefore }

// PurgeCacheJob purges the CDN cache of an object, a bucket or the tenant.
type PurgeCacheJob struct {
	Tenant   string
	BucketID string
	// Name is empty to purge the whole bucket.
	Name string
}

// Kind implements Job.
func (PurgeCacheJob) Kind() string { return JobPurgeCache }

// LifecycleWakeJob asks the lifecycle scheduler to look at a tenant now.
type LifecycleWakeJob struct {
	Tenant string
}

// Kind implements Job.
func (LifecycleWakeJob) Kind() string { return JobLifecycleTenantWake }
