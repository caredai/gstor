// Package webhooks delivers object events to the configured webhook URL.
//
// Each event is POSTed as JSON in upstream's v1 envelope:
//
//	{
//	  "type": "Webhook",
//	  "event": {"type": "ObjectCreated:Put", "region": "...", "$version": "v1",
//	            "applyTime": 1767225600000, "payload": {...}},
//	  "sentAt": "2026-01-01T00:00:00.000Z",
//	  "tenant": {"ref": "...", "host": "..."}
//	}
//
// The payload carries the object's name, version, bucket and metadata, the
// tenant usage deltas, and, depending on the event, the upload type, the
// row replaced in place and the source of a move. A response other than
// 2xx, or no response within the timeout, fails the delivery, which the job
// queue retries.
package webhooks
