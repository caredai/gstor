// Package cdn purges cached objects through a CDN purge endpoint: it
// POSTs {"type", "tenant": {"ref"}, "bucketId", "objectName"} to the
// endpoint's /purge path.
package cdn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Timeout bounds one purge request.
const Timeout = 10 * time.Second

// Purger calls the purge endpoint.
type Purger struct {
	url    string
	key    string
	client *http.Client
}

// New returns a purger for the endpoint base URL; key, when set, is sent
// as a bearer token.
func New(endpoint, key string, client *http.Client) (*Purger, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("cdn: invalid purge endpoint %q", endpoint)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/purge"
	u.RawQuery, u.Fragment = "", ""
	if client == nil {
		client = &http.Client{Timeout: Timeout}
	}
	return &Purger{url: u.String(), key: key, client: client}, nil
}

type tenantRef struct {
	Ref string `json:"ref"`
}

type purgeRequest struct {
	Type       string    `json:"type"`
	Tenant     tenantRef `json:"tenant"`
	BucketID   string    `json:"bucketId,omitempty"`
	ObjectName string    `json:"objectName,omitempty"`
}

// Purge purges an object, a bucket when name is empty, or the tenant when
// bucketID is empty too.
func (p *Purger) Purge(ctx context.Context, tenantID, bucketID, name string) error {
	return p.purge(ctx, tenantID, bucketID, name, false)
}

// PurgeTransforms purges the image transformations of an object, a
// bucket or the tenant, like Purge.
func (p *Purger) PurgeTransforms(ctx context.Context, tenantID, bucketID, name string) error {
	return p.purge(ctx, tenantID, bucketID, name, true)
}

func (p *Purger) purge(ctx context.Context, tenantID, bucketID, name string, transforms bool) error {
	r := purgeRequest{Type: "tenant", Tenant: tenantRef{tenantID}}
	switch {
	case name != "":
		r.Type, r.BucketID, r.ObjectName = "object", bucketID, name
	case bucketID != "":
		r.Type, r.BucketID = "bucket", bucketID
	}
	if transforms {
		r.Type += "-transforms"
	}
	body, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("cdn: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("cdn: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("cdn: purge: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("cdn: purge failed with status code %d", resp.StatusCode)
	}
	return nil
}
