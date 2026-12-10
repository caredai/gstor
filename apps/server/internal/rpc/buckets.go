package rpc

import (
	"context"
	"errors"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	storagev1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1"
	"github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1/storagev1connect"
	"github.com/caredai/gstor/libs/storage"
)

// Buckets implements BucketService.
type Buckets struct{}

var _ storagev1connect.BucketServiceHandler = Buckets{}

var errNoRequest = errors.New("rpc: no request state; api.Middleware is not installed")

// service returns the storage services of the request's caller.
func service(ctx context.Context, op core.Operation) (*storage.Service, core.Principal, error) {
	r := api.FromContext(ctx)
	if r == nil {
		return nil, core.Principal{}, errNoRequest
	}
	p, err := r.Principal()
	if err != nil {
		return nil, p, err
	}
	return r.ServiceAs(p, op), p, nil
}

// CreateBucket implements BucketService.
func (Buckets) CreateBucket(ctx context.Context, req *storagev1.CreateBucketRequest) (*storagev1.CreateBucketResponse, error) {
	s, p, err := service(ctx, core.OpBucketCreate)
	if err != nil {
		return nil, err
	}
	b := req.GetBucket()
	cr := storage.CreateBucketRequest{
		ID: b.GetId(), Name: b.GetId(), OwnerID: p.Sub, Public: b.GetPublic(),
		AllowedMimeTypes: b.GetAllowedMimeTypes(), Type: coreBucketType(b.GetType()),
		Versioning: coreVersioning(b.GetVersioning()),
	}
	if b.HasFileSizeLimit() {
		n := b.GetFileSizeLimit()
		cr.FileSizeLimit.Bytes = &n
	}
	out, err := s.CreateBucket(ctx, cr)
	if err != nil {
		return nil, err
	}
	return storagev1.CreateBucketResponse_builder{Bucket: bucketProto(out)}.Build(), nil
}

// GetBucket implements BucketService.
func (Buckets) GetBucket(ctx context.Context, req *storagev1.GetBucketRequest) (*storagev1.GetBucketResponse, error) {
	s, _, err := service(ctx, core.OpBucketGet)
	if err != nil {
		return nil, err
	}
	b, err := s.GetBucket(ctx, req.GetBucketId())
	if err != nil {
		return nil, err
	}
	return storagev1.GetBucketResponse_builder{Bucket: bucketProto(b)}.Build(), nil
}

// GetBucketSizes implements BucketService.
func (Buckets) GetBucketSizes(ctx context.Context, req *storagev1.GetBucketSizesRequest) (*storagev1.GetBucketSizesResponse, error) {
	s, _, err := service(ctx, core.OpBucketSizes)
	if err != nil {
		return nil, err
	}
	sizes, err := s.BucketSizes(ctx, filters[req.GetNoncurrentVersions()], filters[req.GetDeleteMarkers()])
	if err != nil {
		return nil, err
	}
	out := make([]*storagev1.BucketSize, len(sizes))
	for i, z := range sizes {
		out[i] = storagev1.BucketSize_builder{BucketId: &z.BucketID, Size: &z.Size}.Build()
	}
	return storagev1.GetBucketSizesResponse_builder{Sizes: out}.Build(), nil
}

// ListBuckets implements BucketService.
func (Buckets) ListBuckets(ctx context.Context, req *storagev1.ListBucketsRequest) (*storagev1.ListBucketsResponse, error) {
	s, _, err := service(ctx, core.OpBucketList)
	if err != nil {
		return nil, err
	}
	opts := core.BucketListOptions{
		Search: req.GetSearch(), SortColumn: req.GetSortColumn(), Descending: req.GetDescending(),
		Limit: int(req.GetLimit()), Offset: int(req.GetOffset()),
	}
	if req.HasPrefix() {
		prefix := req.GetPrefix()
		opts.Prefix = &prefix
	}
	for _, t := range req.GetTypes() {
		opts.Types = append(opts.Types, coreBucketType(t))
	}
	buckets, err := s.ListBuckets(ctx, opts)
	if err != nil {
		return nil, err
	}
	out := make([]*storagev1.Bucket, len(buckets))
	for i, b := range buckets {
		out[i] = bucketProto(b)
	}
	return storagev1.ListBucketsResponse_builder{Buckets: out}.Build(), nil
}

// UpdateBucket implements BucketService.
func (Buckets) UpdateBucket(ctx context.Context, req *storagev1.UpdateBucketRequest) (*storagev1.UpdateBucketResponse, error) {
	s, _, err := service(ctx, core.OpBucketUpdate)
	if err != nil {
		return nil, err
	}
	b := req.GetBucket()
	var u storage.UpdateBucketRequest
	for _, path := range req.GetUpdateMask().GetPaths() {
		switch path {
		case "public":
			v := b.GetPublic()
			u.Public = &v
		case "file_size_limit":
			if b.HasFileSizeLimit() {
				n := b.GetFileSizeLimit()
				u.FileSizeLimit.Bytes = &n
			} else {
				u.ClearFileSizeLimit = true
			}
		case "allowed_mime_types":
			if len(b.GetAllowedMimeTypes()) > 0 {
				u.AllowedMimeTypes = b.GetAllowedMimeTypes()
			} else {
				u.ClearAllowedMimeTypes = true
			}
		case "versioning":
			v := coreVersioning(b.GetVersioning())
			if v == "" {
				return nil, core.InvalidParameter("bucket.versioning", "versioning must be set when it is in the update mask")
			}
			u.Versioning = &v
		default:
			return nil, core.InvalidParameter("update_mask", "field "+path+" cannot be updated")
		}
	}
	out, err := s.UpdateBucket(ctx, b.GetId(), u)
	if err != nil {
		return nil, err
	}
	return storagev1.UpdateBucketResponse_builder{Bucket: bucketProto(out)}.Build(), nil
}

// DeleteBucket implements BucketService.
func (Buckets) DeleteBucket(ctx context.Context, req *storagev1.DeleteBucketRequest) (*storagev1.DeleteBucketResponse, error) {
	s, _, err := service(ctx, core.OpBucketDelete)
	if err != nil {
		return nil, err
	}
	if err := s.DeleteBucket(ctx, req.GetBucketId()); err != nil {
		return nil, err
	}
	return &storagev1.DeleteBucketResponse{}, nil
}

// EmptyBucket implements BucketService.
func (Buckets) EmptyBucket(ctx context.Context, req *storagev1.EmptyBucketRequest) (*storagev1.EmptyBucketResponse, error) {
	s, p, err := service(ctx, core.OpBucketEmpty)
	if err != nil {
		return nil, err
	}
	if p.Role != core.RoleService {
		return nil, core.AccessDenied("Access denied: Invalid role")
	}
	if err := s.EmptyBucket(ctx, req.GetBucketId()); err != nil {
		return nil, err
	}
	return &storagev1.EmptyBucketResponse{}, nil
}

// GetBucketLifecycle implements BucketService.
func (Buckets) GetBucketLifecycle(ctx context.Context, req *storagev1.GetBucketLifecycleRequest) (*storagev1.GetBucketLifecycleResponse, error) {
	s, _, err := service(ctx, core.OpBucketGetLifecycle)
	if err != nil {
		return nil, err
	}
	c, err := s.GetLifecycle(ctx, req.GetBucketId())
	if err != nil {
		return nil, err
	}
	return storagev1.GetBucketLifecycleResponse_builder{Lifecycle: lifecycleProto(*c)}.Build(), nil
}

// PutBucketLifecycle implements BucketService.
func (Buckets) PutBucketLifecycle(ctx context.Context, req *storagev1.PutBucketLifecycleRequest) (*storagev1.PutBucketLifecycleResponse, error) {
	s, _, err := service(ctx, core.OpBucketPutLifecycle)
	if err != nil {
		return nil, err
	}
	c, err := lifecycle.Normalize(lifecycleInput(req.GetLifecycle()))
	if err != nil {
		return nil, lifecycleError(err)
	}
	if err := s.PutLifecycle(ctx, req.GetBucketId(), c); err != nil {
		return nil, err
	}
	return &storagev1.PutBucketLifecycleResponse{}, nil
}

// DeleteBucketLifecycle implements BucketService.
func (Buckets) DeleteBucketLifecycle(ctx context.Context, req *storagev1.DeleteBucketLifecycleRequest) (*storagev1.DeleteBucketLifecycleResponse, error) {
	s, _, err := service(ctx, core.OpBucketDeleteLifecycle)
	if err != nil {
		return nil, err
	}
	if err := s.DeleteLifecycle(ctx, req.GetBucketId()); err != nil {
		return nil, err
	}
	return &storagev1.DeleteBucketLifecycleResponse{}, nil
}

// lifecycleError maps a lifecycle validation error to the gstor error of
// its category.
func lifecycleError(err error) error {
	ve, ok := errors.AsType[*lifecycle.ValidationError](err)
	if !ok {
		return err
	}
	switch ve.Category {
	case lifecycle.CategoryMalformedXML:
		return core.MalformedXML(ve.Message).Wrap(err)
	case lifecycle.CategoryInvalidArgument:
		return core.InvalidArgument(ve.Message).Wrap(err)
	}
	return core.InvalidRequest(ve.Message).Wrap(err)
}
