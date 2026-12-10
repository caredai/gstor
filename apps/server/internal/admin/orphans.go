package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

// OrphanAge is how old an orphan must be by default: writes in flight are
// younger.
const OrphanAge = time.Hour

// orphanPing is how often an orphan stream sends a ping while it scans.
const orphanPing = 10 * time.Second

// StorageOpener returns the storage service of a tenant, as the service
// role.
type StorageOpener func(ctx context.Context, tenantID string) (*storage.Service, error)

// Orphans serves the orphan scan of a bucket:
//
//	GET    /v1/tenants/{tenant}/buckets/{bucket}/orphan-objects?before=<RFC 3339>
//	DELETE /v1/tenants/{tenant}/buckets/{bucket}/orphan-objects
//
// The DELETE body is {"rows": bool, "bytes": bool, "before": <RFC 3339>}.
// Both stream NDJSON: {"event":"data","orphans":[…]} for each batch,
// {"event":"ping"} while scanning, then {"event":"done"}, or
// {"event":"error","error":{…}} when the scan fails after the stream began.
type Orphans struct {
	Open   StorageOpener
	Logger *slog.Logger
	Now    func() time.Time
}

// Register adds the routes to mux.
func (o *Orphans) Register(mux *http.ServeMux) {
	const path = "/v1/tenants/{tenant}/buckets/{bucket}/orphan-objects"
	mux.HandleFunc("GET "+path, o.list)
	mux.HandleFunc("DELETE "+path, o.delete)
}

type orphanJSON struct {
	Kind    storage.OrphanKind `json:"kind"`
	Name    string             `json:"name"`
	Version string             `json:"version"`
	Size    int64              `json:"size"`
}

type orphanEvent struct {
	Event   string         `json:"event"`
	Orphans []orphanJSON   `json:"orphans,omitempty"`
	Error   *api.ErrorBody `json:"error,omitempty"`
}

func (o *Orphans) before(s string) (time.Time, error) {
	if s == "" {
		return o.Now().Add(-OrphanAge), nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, core.InvalidParameter("before", "before must be an RFC 3339 time")
	}
	return t, nil
}

func (o *Orphans) list(w http.ResponseWriter, r *http.Request) {
	before, err := o.before(r.URL.Query().Get("before"))
	if err != nil {
		o.fail(w, r, err)
		return
	}
	o.stream(w, r, func(ctx context.Context, s *storage.Service, fn func([]storage.Orphan) error) error {
		return s.ScanOrphans(ctx, r.PathValue("bucket"), before, fn)
	})
}

func (o *Orphans) delete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rows   bool   `json:"rows"`
		Bytes  bool   `json:"bytes"`
		Before string `json:"before"`
	}
	if err := decodeBody(r.Body, &body); err != nil {
		o.fail(w, r, core.InvalidParameter("", "the body must be a JSON object with rows, bytes and before only"))
		return
	}
	if !body.Rows && !body.Bytes {
		o.fail(w, r, core.InvalidParameter("", "set rows, bytes or both"))
		return
	}
	before, err := o.before(body.Before)
	if err != nil {
		o.fail(w, r, err)
		return
	}
	req := storage.DeleteOrphansRequest{Before: before, Rows: body.Rows, Bytes: body.Bytes}
	o.stream(w, r, func(ctx context.Context, s *storage.Service, fn func([]storage.Orphan) error) error {
		return s.DeleteOrphans(ctx, r.PathValue("bucket"), req, fn)
	})
}

// stream opens the tenant and runs scan, writing its batches as NDJSON.
// Errors before the first line get an error status; later ones an error
// event.
func (o *Orphans) stream(w http.ResponseWriter, r *http.Request, scan func(context.Context, *storage.Service, func([]storage.Orphan) error) error) {
	ctx := r.Context()
	s, err := o.Open(ctx, r.PathValue("tenant"))
	if err != nil {
		o.fail(w, r, err)
		return
	}
	var (
		mu      sync.Mutex
		started bool
	)
	rc := http.NewResponseController(w)
	write := func(ev orphanEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if !started {
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			started = true
		}
		if err := json.NewEncoder(w).Encode(ev); err != nil {
			return err
		}
		return rc.Flush()
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(orphanPing)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if write(orphanEvent{Event: "ping"}) != nil {
					return
				}
			}
		}
	}()
	err = scan(ctx, s, func(batch []storage.Orphan) error {
		ev := orphanEvent{Event: "data", Orphans: make([]orphanJSON, len(batch))}
		for i, b := range batch {
			ev.Orphans[i] = orphanJSON{Kind: b.Kind, Name: b.Name, Version: b.Version, Size: b.Size}
		}
		return write(ev)
	})
	mu.Lock()
	begun := started
	mu.Unlock()
	switch {
	case err == nil:
		_ = write(orphanEvent{Event: "done"})
	case !begun:
		o.fail(w, r, err)
	default:
		ce := api.AsCoreError(err)
		o.Logger.ErrorContext(ctx, "orphan scan failed", "tenant", r.PathValue("tenant"), "bucket", r.PathValue("bucket"), "error", err)
		_ = write(orphanEvent{Event: "error", Error: &api.ErrorBody{Code: ce.Code, Message: ce.Message, Resource: ce.Resource}})
	}
}

func (o *Orphans) fail(w http.ResponseWriter, r *http.Request, err error) {
	ce := *api.AsCoreError(err)
	if ce.Code == core.CodeTenantNotFound {
		ce.Status = http.StatusNotFound
	}
	if ce.Status >= 500 {
		o.Logger.ErrorContext(r.Context(), "orphan scan failed", "path", r.URL.Path, "error", err)
	}
	api.WriteJSON(w, ce.Status, api.ErrorBody{Code: ce.Code, Message: ce.Message, Resource: ce.Resource})
}

// decodeBody decodes an optional JSON object into v, refusing unknown
// fields and anything after the object.
func decodeBody(r io.Reader, v any) error {
	dec := json.NewDecoder(io.LimitReader(r, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the JSON object")
	}
	return nil
}
