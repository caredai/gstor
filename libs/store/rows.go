package store

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
)

const bucketColumns = `id, name, owner_id, public, file_size_limit, allowed_mime_types, type,
	versioning_status, created_at, updated_at`

type bucketRow struct {
	ID               string    `db:"id"`
	Name             string    `db:"name"`
	OwnerID          *string   `db:"owner_id"`
	Public           bool      `db:"public"`
	FileSizeLimit    *int64    `db:"file_size_limit"`
	AllowedMimeTypes []string  `db:"allowed_mime_types"`
	Type             string    `db:"type"`
	Versioning       string    `db:"versioning_status"`
	CreatedAt        time.Time `db:"created_at"`
	UpdatedAt        time.Time `db:"updated_at"`
}

func (r bucketRow) bucket() core.Bucket {
	return core.Bucket{
		ID: r.ID, Name: r.Name, OwnerID: deref(r.OwnerID), Public: r.Public,
		FileSizeLimit: r.FileSizeLimit, AllowedMimeTypes: r.AllowedMimeTypes,
		Type: core.BucketType(r.Type), Versioning: core.VersioningStatus(r.Versioning),
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

const objectColumns = `id, bucket_id, name, version, owner_id, metadata, user_metadata, archived_at,
	is_delete_marker, is_versioned, created_at, updated_at, last_accessed_at`

type objectRow struct {
	ID             string     `db:"id"`
	BucketID       string     `db:"bucket_id"`
	Name           string     `db:"name"`
	Version        string     `db:"version"`
	OwnerID        *string    `db:"owner_id"`
	Metadata       []byte     `db:"metadata"`
	UserMetadata   []byte     `db:"user_metadata"`
	ArchivedAt     *time.Time `db:"archived_at"`
	IsDeleteMarker bool       `db:"is_delete_marker"`
	IsVersioned    bool       `db:"is_versioned"`
	CreatedAt      time.Time  `db:"created_at"`
	UpdatedAt      time.Time  `db:"updated_at"`
	LastAccessedAt time.Time  `db:"last_accessed_at"`
}

// listRow is a row of a listing function: an object row, or a folded
// common prefix.
type listRow struct {
	IsPrefix bool `db:"is_prefix"`
	objectRow
}

func (r objectRow) object() (core.Object, error) {
	o := core.Object{
		ID: r.ID, BucketID: r.BucketID, Name: r.Name, Version: r.Version, OwnerID: deref(r.OwnerID),
		IsDeleteMarker: r.IsDeleteMarker, IsVersioned: r.IsVersioned,
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(), LastAccessedAt: r.LastAccessedAt.UTC(),
	}
	if r.ArchivedAt != nil {
		at := r.ArchivedAt.UTC()
		o.ArchivedAt = &at
	}
	var err error
	if o.Metadata, err = decodeMetadata(r.Metadata); err != nil {
		return core.Object{}, fmt.Errorf("object %s/%s: %w", r.BucketID, r.Name, err)
	}
	if o.UserMetadata, err = decodeUserMetadata(r.UserMetadata); err != nil {
		return core.Object{}, fmt.Errorf("object %s/%s: %w", r.BucketID, r.Name, err)
	}
	return o, nil
}

func objects(rows []objectRow) ([]core.Object, error) {
	out := make([]core.Object, 0, len(rows))
	for _, r := range rows {
		o, err := r.object()
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

func (r objectRow) replaced() (*core.ReplacedRow, error) {
	md, err := decodeMetadata(r.Metadata)
	if err != nil {
		return nil, err
	}
	return &core.ReplacedRow{ID: r.ID, Version: r.Version, IsDeleteMarker: r.IsDeleteMarker, Metadata: md}, nil
}

const uploadColumns = `id, bucket_id, key, version, owner_id, in_progress_size, metadata, user_metadata, created_at`

type uploadRow struct {
	ID             string    `db:"id"`
	BucketID       string    `db:"bucket_id"`
	Key            string    `db:"key"`
	Version        string    `db:"version"`
	OwnerID        *string   `db:"owner_id"`
	InProgressSize int64     `db:"in_progress_size"`
	Metadata       []byte    `db:"metadata"`
	UserMetadata   []byte    `db:"user_metadata"`
	CreatedAt      time.Time `db:"created_at"`
}

func (r uploadRow) upload() (core.MultipartUpload, error) {
	u := core.MultipartUpload{
		ID: r.ID, BucketID: r.BucketID, Key: r.Key, Version: r.Version, OwnerID: deref(r.OwnerID),
		InProgressSize: r.InProgressSize, CreatedAt: r.CreatedAt.UTC(),
	}
	var err error
	if u.Metadata, err = decodeMetadata(r.Metadata); err != nil {
		return core.MultipartUpload{}, err
	}
	if u.UserMetadata, err = decodeUserMetadata(r.UserMetadata); err != nil {
		return core.MultipartUpload{}, err
	}
	return u, nil
}

const partColumns = `upload_id, bucket_id, key, version, part_number, size, etag, owner_id, created_at`

type partRow struct {
	UploadID   string    `db:"upload_id"`
	BucketID   string    `db:"bucket_id"`
	Key        string    `db:"key"`
	Version    string    `db:"version"`
	PartNumber int32     `db:"part_number"`
	Size       int64     `db:"size"`
	ETag       string    `db:"etag"`
	OwnerID    *string   `db:"owner_id"`
	CreatedAt  time.Time `db:"created_at"`
}

func (r partRow) part() core.Part {
	return core.Part{
		UploadID: r.UploadID, BucketID: r.BucketID, Key: r.Key, Version: r.Version,
		PartNumber: int(r.PartNumber), Size: r.Size, ETag: r.ETag, OwnerID: deref(r.OwnerID),
		CreatedAt: r.CreatedAt.UTC(),
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// nullable returns nil for "", so that empty strings are stored as NULL.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func decodeMetadata(b []byte) (*core.ObjectMetadata, error) {
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	var md core.ObjectMetadata
	if err := json.Unmarshal(b, &md); err != nil {
		return nil, fmt.Errorf("decode metadata: %w", err)
	}
	return &md, nil
}

func encodeMetadata(md *core.ObjectMetadata) ([]byte, error) {
	if md == nil {
		return nil, nil
	}
	b, err := json.Marshal(md)
	if err != nil {
		return nil, fmt.Errorf("encode metadata: %w", err)
	}
	return b, nil
}

func decodeUserMetadata(b []byte) (map[string]any, error) {
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("decode user metadata: %w", err)
	}
	return m, nil
}

func encodeUserMetadata(m map[string]any) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode user metadata: %w", err)
	}
	return b, nil
}

// lifecycleJSON is the stored form of a lifecycle configuration.
type lifecycleJSON struct {
	Rules []lifecycleRuleJSON `json:"rules"`
}

type lifecycleRuleJSON struct {
	ID                      string `json:"id,omitempty"`
	Status                  string `json:"status"`
	NoncurrentDays          int64  `json:"noncurrent_days"`
	NewerNoncurrentVersions int64  `json:"newer_noncurrent_versions,omitempty"`
}

func encodeLifecycle(c lifecycle.Configuration) ([]byte, error) {
	j := lifecycleJSON{Rules: make([]lifecycleRuleJSON, len(c.Rules))}
	for i, r := range c.Rules {
		j.Rules[i] = lifecycleRuleJSON{ID: r.ID, Status: string(r.Status), NoncurrentDays: r.NoncurrentDays, NewerNoncurrentVersions: r.NewerNoncurrentVersions}
	}
	b, err := json.Marshal(j)
	if err != nil {
		return nil, fmt.Errorf("encode lifecycle configuration: %w", err)
	}
	return b, nil
}

func decodeLifecycle(b []byte) (*lifecycle.Configuration, error) {
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	var j lifecycleJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, fmt.Errorf("decode lifecycle configuration: %w", err)
	}
	c := lifecycle.Configuration{Rules: make([]lifecycle.Rule, len(j.Rules))}
	for i, r := range j.Rules {
		c.Rules[i] = lifecycle.Rule{ID: r.ID, Status: lifecycle.Status(r.Status), NoncurrentDays: r.NoncurrentDays, NewerNoncurrentVersions: r.NewerNoncurrentVersions}
	}
	return &c, nil
}
