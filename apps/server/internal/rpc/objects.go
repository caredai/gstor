package rpc

import (
	"context"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
	storagev1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1"
	"github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1/storagev1connect"
	"github.com/caredai/gstor/libs/storage"
)

// Objects implements ObjectService.
type Objects struct {
	// UploadExpiresIn is the lifetime of signed upload URLs, in seconds,
	// when the request sets none.
	UploadExpiresIn int64
}

var _ storagev1connect.ObjectServiceHandler = Objects{}

// GetObject implements ObjectService.
func (Objects) GetObject(ctx context.Context, req *storagev1.GetObjectRequest) (*storagev1.GetObjectResponse, error) {
	s, _, err := service(ctx, core.OpObjectInfoAuth)
	if err != nil {
		return nil, err
	}
	o, err := s.FindObject(ctx, req.GetBucketId(), req.GetName(), req.GetVersion())
	if err != nil {
		return nil, err
	}
	return storagev1.GetObjectResponse_builder{Object: ObjectProto(o)}.Build(), nil
}

var filters = map[storagev1.Filter]listing.FilterMode{
	storagev1.Filter_FILTER_EXCLUDE: listing.Exclude,
	storagev1.Filter_FILTER_INCLUDE: listing.Include,
	storagev1.Filter_FILTER_ONLY:    listing.Only,
}

// ListObjects implements ObjectService.
func (Objects) ListObjects(ctx context.Context, req *storagev1.ListObjectsRequest) (*storagev1.ListObjectsResponse, error) {
	s, _, err := service(ctx, core.OpObjectListV2)
	if err != nil {
		return nil, err
	}
	lr := listing.Request{
		Delimiter: req.GetDelimiter(), Token: req.GetPageToken(), StartAfter: req.GetStartAfter(),
		MaxKeys: int(req.GetPageSize()), SortColumn: listing.SortColumn(req.GetSortColumn()),
		NoncurrentVersions: filters[req.GetNoncurrentVersions()], DeleteMarkers: filters[req.GetDeleteMarkers()],
	}
	if lr.SortColumn == "" {
		lr.SortColumn = listing.SortByName
	}
	lr.SortOrder = listing.Ascending
	if req.GetDescending() {
		lr.SortOrder = listing.Descending
	}
	if req.HasPrefix() {
		prefix := req.GetPrefix()
		lr.Prefix = &prefix
	}
	if req.HasExactMatch() {
		exact := req.GetExactMatch()
		lr.ExactMatch = &exact
	}
	page, err := s.List(ctx, req.GetBucketId(), lr)
	if err != nil {
		return nil, err
	}
	out := storagev1.ListObjectsResponse_builder{NextPageToken: &page.NextToken}
	for _, f := range page.Folders {
		out.Folders = append(out.Folders, f.Folder)
	}
	for _, o := range page.Objects {
		out.Objects = append(out.Objects, ObjectProto(o.Item))
	}
	return out.Build(), nil
}

// SearchObjects implements ObjectService.
func (Objects) SearchObjects(ctx context.Context, req *storagev1.SearchObjectsRequest) (*storagev1.SearchObjectsResponse, error) {
	s, _, err := service(ctx, core.OpObjectList)
	if err != nil {
		return nil, err
	}
	entries, err := s.Search(ctx, req.GetBucketId(), storage.SearchRequest{
		Prefix: req.GetPrefix(), Search: req.GetSearch(),
		Limit: int(req.GetLimit()), Offset: int(req.GetOffset()),
		SortColumn: core.SearchColumn(req.GetSortColumn()), Descending: req.GetDescending(),
		NoncurrentVersions: filters[req.GetNoncurrentVersions()], DeleteMarkers: filters[req.GetDeleteMarkers()],
		ExactMatch: req.GetExactMatch(),
	})
	if err != nil {
		return nil, err
	}
	out := storagev1.SearchObjectsResponse_builder{}
	for _, e := range entries {
		b := storagev1.SearchEntry_builder{Name: &e.Name}
		if e.Object != nil {
			b.Object = ObjectProto(*e.Object)
		}
		out.Entries = append(out.Entries, b.Build())
	}
	return out.Build(), nil
}

// CopyObject implements ObjectService.
func (Objects) CopyObject(ctx context.Context, req *storagev1.CopyObjectRequest) (*storagev1.CopyObjectResponse, error) {
	s, p, err := service(ctx, core.OpObjectCopy)
	if err != nil {
		return nil, err
	}
	cr := storage.CopyRequest{
		BucketID: req.GetBucketId(), Name: req.GetName(), Version: req.GetVersion(),
		DestBucketID: req.GetDestinationBucketId(), DestName: req.GetDestinationName(),
		OwnerID: p.Sub, Upsert: req.GetUpsert(), UploadType: core.UploadStandard,
		CopyMetadata: !req.HasCopyMetadata() || req.GetCopyMetadata(), PreserveUnset: true,
	}
	if cr.DestBucketID == "" {
		cr.DestBucketID = cr.BucketID
	}
	if req.HasContentType() {
		v := req.GetContentType()
		cr.ContentType = &v
	}
	if req.HasCacheControl() {
		v := req.GetCacheControl()
		cr.CacheControl = &v
	}
	if req.HasUserMetadata() {
		cr.UserMetadata = req.GetUserMetadata().AsMap()
	}
	out, err := s.Copy(ctx, cr)
	if err != nil {
		return nil, err
	}
	return storagev1.CopyObjectResponse_builder{Object: ObjectProto(out.Object)}.Build(), nil
}

// MoveObject implements ObjectService.
func (Objects) MoveObject(ctx context.Context, req *storagev1.MoveObjectRequest) (*storagev1.MoveObjectResponse, error) {
	s, p, err := service(ctx, core.OpObjectMove)
	if err != nil {
		return nil, err
	}
	mr := storage.MoveRequest{
		BucketID: req.GetBucketId(), Name: req.GetName(), Version: req.GetVersion(),
		DestBucketID: req.GetDestinationBucketId(), DestName: req.GetDestinationName(),
		OwnerID: p.Sub, UploadType: core.UploadStandard,
	}
	if mr.DestBucketID == "" {
		mr.DestBucketID = mr.BucketID
	}
	out, err := s.Move(ctx, mr)
	if err != nil {
		return nil, err
	}
	return storagev1.MoveObjectResponse_builder{Object: ObjectProto(out)}.Build(), nil
}

// DeleteObjects implements ObjectService.
func (Objects) DeleteObjects(ctx context.Context, req *storagev1.DeleteObjectsRequest) (*storagev1.DeleteObjectsResponse, error) {
	s, p, err := service(ctx, core.OpObjectDeleteMany)
	if err != nil {
		return nil, err
	}
	targets := make([]storage.DeleteTarget, len(req.GetObjects()))
	for i, t := range req.GetObjects() {
		targets[i] = storage.DeleteTarget{Name: t.GetName(), Version: t.GetVersion()}
	}
	deleted, err := s.DeleteMany(ctx, req.GetBucketId(), targets, p.Sub)
	if core.CodeOf(err) == core.CodeNoSuchBucket {
		// Like a missing key, a missing bucket deletes nothing.
		return &storagev1.DeleteObjectsResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]*storagev1.Object, len(deleted))
	for i, d := range deleted {
		out[i] = ObjectProto(d.Object)
	}
	return storagev1.DeleteObjectsResponse_builder{Objects: out}.Build(), nil
}

// SignDownloadURLs implements ObjectService.
func (Objects) SignDownloadURLs(ctx context.Context, req *storagev1.SignDownloadURLsRequest) (*storagev1.SignDownloadURLsResponse, error) {
	op := core.OpObjectSignMany
	if len(req.GetObjects()) == 1 {
		op = core.OpObjectSign
	}
	s, _, err := service(ctx, op)
	if err != nil {
		return nil, err
	}
	bucket := req.GetBucketId()
	urls := make([]*storagev1.SignedURL, 0, len(req.GetObjects()))
	prefix := api.SignedPath
	if req.GetTransformations() != "" {
		prefix = api.RenderSignedPath
	}
	add := func(name, tok, msg string) {
		u := storagev1.SignedURL_builder{Name: &name}
		if tok != "" {
			path := api.SignedURL(prefix, bucket, name, tok)
			u.SignedUrl = &path
		} else {
			u.Error = &msg
		}
		urls = append(urls, u.Build())
	}
	// Pinned versions and transformations are signed one by one; plain
	// keys in one lookup.
	if op == core.OpObjectSign || req.GetTransformations() != "" || hasVersion(req.GetObjects()) {
		for _, t := range req.GetObjects() {
			tok, err := s.SignURL(ctx, storage.SignURLRequest{
				BucketID: bucket, Name: t.GetName(), Version: t.GetVersion(),
				Transformations: req.GetTransformations(), ExpiresIn: req.GetExpiresIn(),
			})
			if err != nil {
				if op == core.OpObjectSign {
					return nil, err
				}
				add(t.GetName(), "", api.AsCoreError(err).Message)
				continue
			}
			add(t.GetName(), tok, "")
		}
		return storagev1.SignDownloadURLsResponse_builder{Urls: urls}.Build(), nil
	}
	names := make([]string, len(req.GetObjects()))
	for i, t := range req.GetObjects() {
		names[i] = t.GetName()
	}
	res, err := s.SignURLs(ctx, bucket, names, req.GetExpiresIn())
	if err != nil {
		return nil, err
	}
	for _, r := range res {
		add(r.Name, r.Token, r.Error)
	}
	return storagev1.SignDownloadURLsResponse_builder{Urls: urls}.Build(), nil
}

func hasVersion(targets []*storagev1.ObjectTarget) bool {
	for _, t := range targets {
		if t.GetVersion() != "" {
			return true
		}
	}
	return false
}

// SignUploadURL implements ObjectService.
func (o Objects) SignUploadURL(ctx context.Context, req *storagev1.SignUploadURLRequest) (*storagev1.SignUploadURLResponse, error) {
	s, p, err := service(ctx, core.OpObjectSignUploadURL)
	if err != nil {
		return nil, err
	}
	expiresIn := req.GetExpiresIn()
	if expiresIn == 0 {
		expiresIn = o.UploadExpiresIn
	}
	sr := storage.SignUploadRequest{
		BucketID: req.GetBucketId(), Name: req.GetName(), OwnerID: p.Sub, Upsert: req.GetUpsert(), ExpiresIn: expiresIn,
		ContentType: req.GetContentType(), ContentLength: req.GetContentLength(),
	}
	if req.HasUserMetadata() {
		sr.UserMetadata = req.GetUserMetadata().AsMap()
	}
	tok, err := s.SignUploadURL(ctx, sr)
	if err != nil {
		return nil, err
	}
	path := api.SignedURL(api.SignedUploadPath, req.GetBucketId(), req.GetName(), tok)
	return storagev1.SignUploadURLResponse_builder{SignedUrl: &path, Token: &tok}.Build(), nil
}
