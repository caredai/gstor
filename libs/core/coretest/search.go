package coretest

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
)

func (t *tx) SearchObjects(_ context.Context, bucketID string, q core.SearchQuery) ([]core.Object, error) {
	match := strings.ToLower(q.Prefix + q.Search)
	var files []core.Object
	folders := map[string]core.Object{}
	for _, o := range t.state().objects {
		if o.BucketID != bucketID || !t.allowed(Select, nil, &o) {
			continue
		}
		if !keep(q.NoncurrentVersions, !o.Current()) || !keep(q.DeleteMarkers, o.IsDeleteMarker) {
			continue
		}
		if q.ExactMatch {
			if o.Name == q.Prefix && strings.Contains(strings.ToLower(o.Name), strings.ToLower(q.Search)) {
				files = append(files, o)
			}
			continue
		}
		if !strings.HasPrefix(strings.ToLower(o.Name), match) {
			continue
		}
		rel := o.Name[len(q.Prefix):]
		slash := strings.IndexByte(o.Name[len(q.Prefix)+len(q.Search):], '/')
		if slash < 0 {
			o.Name = rel
			files = append(files, o)
			continue
		}
		name := rel[:len(q.Search)+slash]
		key := strings.ToLower(name)
		f, ok := folders[key]
		if !ok || name < f.Name {
			f.Name = name
		}
		if !ok || o.CreatedAt.Before(f.CreatedAt) {
			f.CreatedAt = o.CreatedAt
		}
		f.BucketID, f.IsPrefix = bucketID, true
		f.UpdatedAt, f.LastAccessedAt = f.CreatedAt, f.CreatedAt
		folders[key] = f
	}
	out := append(files, slices.Collect(maps.Values(folders))...)
	sortKey := func(o core.Object) string {
		if o.IsPrefix {
			return strings.ToLower(o.Name) + "/"
		}
		return strings.ToLower(o.Name)
	}
	dir := func(c int) int {
		if q.Descending {
			return -c
		}
		return c
	}
	slices.SortFunc(out, func(a, b core.Object) int {
		var c int
		if q.SortColumn == core.SearchByName || q.SortColumn == "" {
			c = dir(cmp.Or(cmp.Compare(sortKey(a), sortKey(b)), cmp.Compare(a.Name, b.Name)))
		} else {
			switch {
			case a.IsPrefix != b.IsPrefix:
				if a.IsPrefix {
					return -1
				}
				return 1
			case a.IsPrefix:
				c = dir(cmp.Compare(sortKey(a), sortKey(b)))
			default:
				c = dir(cmp.Or(searchColumn(a, q.SortColumn).Compare(searchColumn(b, q.SortColumn)),
					cmp.Compare(a.Name, b.Name)))
			}
		}
		return cmp.Or(c, compareArchived(a, b), cmp.Compare(a.Version, b.Version))
	})
	out = out[min(q.Offset, len(out)):]
	return out[:min(q.Limit, len(out))], nil
}

func searchColumn(o core.Object, c core.SearchColumn) time.Time {
	switch c {
	case core.SearchByCreatedAt:
		return o.CreatedAt
	case core.SearchByUpdatedAt:
		return o.UpdatedAt
	default:
		return o.LastAccessedAt
	}
}

func (t *tx) BucketSizes(_ context.Context, noncurrent, deleteMarkers listing.FilterMode) ([]core.BucketSize, error) {
	if noncurrent == "" {
		noncurrent = listing.Include
	}
	if deleteMarkers == "" {
		deleteMarkers = listing.Include
	}
	sizes := map[string]int64{}
	for _, o := range t.state().objects {
		if !t.allowed(Select, nil, &o) || !keep(noncurrent, !o.Current()) || !keep(deleteMarkers, o.IsDeleteMarker) {
			continue
		}
		sizes[o.BucketID] += o.Size()
	}
	out := make([]core.BucketSize, 0, len(sizes))
	for _, id := range slices.Sorted(maps.Keys(sizes)) {
		out = append(out, core.BucketSize{BucketID: id, Size: sizes[id]})
	}
	return out, nil
}
