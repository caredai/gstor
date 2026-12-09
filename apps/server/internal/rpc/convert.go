package rpc

import (
	"encoding/json"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	storagev1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1"
)

func timestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

var bucketTypes = map[core.BucketType]storagev1.BucketType{
	core.BucketStandard:  storagev1.BucketType_BUCKET_TYPE_STANDARD,
	core.BucketAnalytics: storagev1.BucketType_BUCKET_TYPE_ANALYTICS,
	core.BucketVector:    storagev1.BucketType_BUCKET_TYPE_VECTOR,
}

func coreBucketType(t storagev1.BucketType) core.BucketType {
	for k, v := range bucketTypes {
		if v == t {
			return k
		}
	}
	return core.BucketStandard
}

var versionings = map[core.VersioningStatus]storagev1.Versioning{
	core.VersioningDisabled:  storagev1.Versioning_VERSIONING_DISABLED,
	core.VersioningEnabled:   storagev1.Versioning_VERSIONING_ENABLED,
	core.VersioningSuspended: storagev1.Versioning_VERSIONING_SUSPENDED,
}

func coreVersioning(v storagev1.Versioning) core.VersioningStatus {
	for k, pv := range versionings {
		if pv == v {
			return k
		}
	}
	return ""
}

func bucketProto(b core.Bucket) *storagev1.Bucket {
	out := storagev1.Bucket_builder{
		Id:               &b.ID,
		OwnerId:          &b.OwnerID,
		Public:           &b.Public,
		FileSizeLimit:    b.FileSizeLimit,
		AllowedMimeTypes: b.AllowedMimeTypes,
		CreateTime:       timestamp(b.CreatedAt),
		UpdateTime:       timestamp(b.UpdatedAt),
	}
	if t, ok := bucketTypes[b.Type]; ok {
		out.Type = &t
	}
	if v, ok := versionings[b.Versioning]; ok {
		out.Versioning = &v
	}
	return out.Build()
}

// ObjectProto converts an object row to its Protobuf message.
func ObjectProto(o core.Object) *storagev1.Object {
	current, marker := o.Current(), o.IsDeleteMarker
	out := storagev1.Object_builder{
		Id:             &o.ID,
		BucketId:       &o.BucketID,
		Name:           &o.Name,
		Version:        &o.Version,
		OwnerId:        &o.OwnerID,
		DeleteMarker:   &marker,
		Current:        &current,
		CreateTime:     timestamp(o.CreatedAt),
		UpdateTime:     timestamp(o.UpdatedAt),
		LastAccessTime: timestamp(o.LastAccessedAt),
	}
	if md := o.Metadata; md != nil {
		size := md.Size
		out.Size = &size
		out.ContentType = &md.Mimetype
		out.CacheControl = &md.CacheControl
		out.ContentEncoding = &md.ContentEncoding
		out.Etag = &md.ETag
	}
	if len(o.UserMetadata) > 0 {
		out.UserMetadata = structOf(o.UserMetadata)
	}
	return out.Build()
}

// structOf converts a JSON object to a Struct, dropping what JSON cannot
// carry.
func structOf(m map[string]any) *structpb.Struct {
	s, err := structpb.NewStruct(m)
	if err == nil {
		return s
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	var clean map[string]any
	if json.Unmarshal(b, &clean) != nil {
		return nil
	}
	s, _ = structpb.NewStruct(clean)
	return s
}

func lifecycleProto(c lifecycle.Configuration) *storagev1.Lifecycle {
	rules := make([]*storagev1.LifecycleRule, len(c.Rules))
	for i, r := range c.Rules {
		enabled := r.Status == lifecycle.StatusEnabled
		exp := storagev1.NoncurrentVersionExpiration_builder{NoncurrentDays: &r.NoncurrentDays}
		if r.NewerNoncurrentVersions > 0 {
			exp.NewerNoncurrentVersions = &r.NewerNoncurrentVersions
		}
		rules[i] = storagev1.LifecycleRule_builder{
			Id: &r.ID, Enabled: &enabled, Filter: &storagev1.LifecycleFilter{},
			NoncurrentVersionExpiration: exp.Build(),
		}.Build()
	}
	return storagev1.Lifecycle_builder{Rules: rules}.Build()
}

func lifecycleInput(l *storagev1.Lifecycle) []lifecycle.RuleInput {
	out := make([]lifecycle.RuleInput, 0, len(l.GetRules()))
	for _, r := range l.GetRules() {
		in := lifecycle.RuleInput{ID: r.GetId(), Status: string(lifecycle.StatusDisabled)}
		if r.GetEnabled() {
			in.Status = string(lifecycle.StatusEnabled)
		}
		if r.HasFilter() {
			in.Filter = &lifecycle.FilterInput{Prefix: r.GetFilter().GetPrefix()}
		}
		if r.HasNoncurrentVersionExpiration() {
			e := r.GetNoncurrentVersionExpiration()
			in.Expiration = &lifecycle.ExpirationInput{}
			if e.HasNoncurrentDays() {
				n := e.GetNoncurrentDays()
				in.Expiration.NoncurrentDays = &n
			}
			if e.HasNewerNoncurrentVersions() {
				n := e.GetNewerNoncurrentVersions()
				in.Expiration.NewerNoncurrentVersions = &n
			}
		}
		out = append(out, in)
	}
	return out
}
