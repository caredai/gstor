package core

import "time"

// Job is work queued with a metadata change, run by a worker once the
// transaction commits. Kind names the worker.
type Job interface {
	Kind() string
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
	Event     EventType
	Tenant    string
	BucketID  string
	Name      string
	Version   string
	Metadata  *ObjectMetadata
	OldObject *ObjectTarget
	// BytesChanged and ObjectsChanged are the tenant usage deltas.
	BytesChanged   int64
	ObjectsChanged int64
	UploadType     UploadType
	RequestID      string
	At             time.Time
}

// Kind implements Job.
func (WebhookJob) Kind() string { return JobWebhook }

// ObjectDeleteJob deletes the bytes of object versions no row references.
type ObjectDeleteJob struct {
	Tenant   string
	BucketID string
	Name     string
	// Versions lists the versions whose bytes go.
	Versions []string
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
