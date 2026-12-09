// Package storage implements gstor's use cases on top of the core
// interfaces: bucket management, object upload, download, copy, move,
// delete and listing, under the versioning rules of docs/domain.md §4.
//
// Every metadata change runs in one transaction that also enqueues its jobs
// (webhooks, deletion of bytes no row references any more, CDN purges), so
// they are never lost or sent for a change that rolled back. Writes check
// the caller's row-level security policies with a probe before the service
// role applies them.
package storage
