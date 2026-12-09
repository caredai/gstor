package webhooks

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
)

// Version is the envelope version, the event's "$version".
const Version = "v1"

// Timeout bounds one delivery: upstream's 4s response timeout plus 2s to
// connect.
const Timeout = 6 * time.Second

// Config holds the sender settings.
type Config struct {
	// URL receives the events. It is required.
	URL string
	// APIKey, when set, is sent as a bearer token.
	APIKey string
	// Region is the event's region.
	Region string
	// Host returns a tenant's host for the envelope; nil sends "".
	Host func(tenantID string) string
	// HTTPClient sends the requests; nil uses a client with Timeout.
	HTTPClient *http.Client
	// Now returns the sending time; nil means time.Now.
	Now func() time.Time
}

// Sender POSTs object events.
type Sender struct {
	cfg Config
}

// New returns a sender.
func New(cfg Config) (*Sender, error) {
	if cfg.URL == "" {
		return nil, errors.New("webhooks: URL is required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: Timeout}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Sender{cfg: cfg}, nil
}

// Send delivers one event.
func (s *Sender) Send(ctx context.Context, j core.WebhookJob) error {
	host := ""
	if s.cfg.Host != nil {
		host = s.cfg.Host(j.Tenant)
	}
	body, err := json.Marshal(Envelope(j, s.cfg.Region, host, s.cfg.Now()))
	if err != nil {
		return fmt.Errorf("webhooks: encode %s event: %w", j.Event, err)
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("webhooks: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.APIKey)
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("webhooks: post %s event: %w", j.Event, err)
	}
	defer resp.Body.Close()
	// Drain the body so that the connection is reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhooks: post %s event: request failed with status code %d", j.Event, resp.StatusCode)
	}
	return nil
}

// Request is the body of a webhook POST.
type Request struct {
	Type   string `json:"type"`
	Event  Event  `json:"event"`
	SentAt string `json:"sentAt"`
	Tenant Tenant `json:"tenant"`
}

// Event is one object event.
type Event struct {
	Type      string  `json:"type"`
	Region    string  `json:"region"`
	Version   string  `json:"$version"`
	ApplyTime int64   `json:"applyTime"`
	Payload   Payload `json:"payload"`
}

// Tenant names the tenant of an event.
type Tenant struct {
	Ref  string `json:"ref"`
	Host string `json:"host"`
}

// Payload describes the object an event is about.
type Payload struct {
	Tenant         Tenant               `json:"tenant"`
	Name           string               `json:"name"`
	Version        *string              `json:"version"`
	BucketID       string               `json:"bucketId"`
	Metadata       *core.ObjectMetadata `json:"metadata"`
	UploadType     core.UploadType      `json:"uploadType,omitempty"`
	BytesChanged   int64                `json:"bytesChanged"`
	ObjectsChanged int64                `json:"objectsChanged"`
	ReplacedObject *Replaced            `json:"replacedObject,omitempty"`
	OldObject      *OldObject           `json:"oldObject,omitempty"`
	ReqID          string               `json:"reqId,omitempty"`
}

// Replaced is a row a write or delete replaced in place.
type Replaced struct {
	Version  *string              `json:"version"`
	Metadata *core.ObjectMetadata `json:"metadata"`
}

// OldObject is the source of a move.
type OldObject struct {
	Name     string               `json:"name"`
	BucketID string               `json:"bucketId"`
	Version  *string              `json:"version"`
	Metadata *core.ObjectMetadata `json:"metadata"`
}

// Envelope returns the POST body of an event.
func Envelope(j core.WebhookJob, region, host string, sentAt time.Time) Request {
	tenant := Tenant{Ref: j.Tenant, Host: host}
	p := Payload{
		Tenant:         tenant,
		Name:           j.Name,
		Version:        nullable(j.Version),
		BucketID:       j.BucketID,
		Metadata:       j.Metadata,
		BytesChanged:   j.BytesChanged,
		ObjectsChanged: j.ObjectsChanged,
		ReqID:          j.RequestID,
	}
	if strings.HasPrefix(string(j.Event), "ObjectCreated:") {
		p.UploadType = cmp.Or(j.UploadType, core.UploadStandard)
	}
	if j.Replaced != nil {
		p.ReplacedObject = &Replaced{Version: nullable(j.Replaced.Version), Metadata: j.Replaced.Metadata}
	}
	if j.OldObject != nil {
		// A move keeps the bytes, so the source's metadata is the object's.
		p.OldObject = &OldObject{
			Name: j.OldObject.Name, BucketID: cmp.Or(j.OldBucketID, j.BucketID),
			Version: nullable(j.OldObject.Version), Metadata: j.Metadata,
		}
	}
	return Request{
		Type: "Webhook",
		Event: Event{
			Type: string(j.Event), Region: region, Version: Version,
			ApplyTime: j.At.UnixMilli(), Payload: p,
		},
		SentAt: sentAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		Tenant: tenant,
	}
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
