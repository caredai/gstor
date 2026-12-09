package coretest

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	"github.com/caredai/gstor/libs/listing"
)

// Action is what a policy is asked about.
type Action string

// Policy actions, as in CREATE POLICY ... FOR.
const (
	Select Action = "SELECT"
	Insert Action = "INSERT"
	Update Action = "UPDATE"
	Delete Action = "DELETE"
)

// Policy decides whether a principal may act on a row. Exactly one of b and
// o is set. A nil Policy allows everything.
type Policy func(scope core.Scope, a Action, b *core.Bucket, o *core.Object) bool

// Store is an in-memory core.Store shared by every scope of a tenant.
type Store struct {
	mu     sync.Mutex
	tenant string
	policy Policy
	st     *state
	now    time.Time
	ids    int
}

type state struct {
	buckets    map[string]core.Bucket
	lifecycles map[string]core.BucketLifecycle
	objects    []core.Object
	uploads    map[string]core.MultipartUpload
	parts      map[string]map[int]core.Part
	jobs       []core.Job
	states     map[string]LifecycleState
}

func (s *state) clone() *state {
	c := &state{
		buckets:    maps.Clone(s.buckets),
		lifecycles: maps.Clone(s.lifecycles),
		objects:    slices.Clone(s.objects),
		uploads:    maps.Clone(s.uploads),
		parts:      make(map[string]map[int]core.Part, len(s.parts)),
		jobs:       slices.Clone(s.jobs),
		states:     maps.Clone(s.states),
	}
	for k, v := range s.parts {
		c.parts[k] = maps.Clone(v)
	}
	return c
}

// NewStore returns an empty store for tenant.
func NewStore(tenant string, policy Policy) *Store {
	return &Store{
		tenant: tenant,
		policy: policy,
		now:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		st: &state{
			buckets:    map[string]core.Bucket{},
			lifecycles: map[string]core.BucketLifecycle{},
			uploads:    map[string]core.MultipartUpload{},
			parts:      map[string]map[int]core.Part{},
			states:     map[string]LifecycleState{},
		},
	}
}

// Scoped returns the core.Store of one request.
func (s *Store) Scoped(scope core.Scope) core.Store { return &scoped{s: s, scope: scope} }

// Objects returns every object row, current or not, in name then creation
// order.
func (s *Store) Objects() []core.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := slices.Clone(s.st.objects)
	slices.SortStableFunc(rows, func(a, b core.Object) int {
		return cmp.Or(cmp.Compare(a.BucketID, b.BucketID), cmp.Compare(a.Name, b.Name), a.CreatedAt.Compare(b.CreatedAt))
	})
	return rows
}

// Jobs returns the jobs committed so far and forgets them.
func (s *Store) Jobs() []core.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.st.jobs
	s.st.jobs = nil
	return j
}

func (s *Store) tick() time.Time {
	s.now = s.now.Add(time.Millisecond)
	return s.now
}

func (s *Store) newID() string {
	s.ids++
	return fmt.Sprintf("00000000-0000-7000-8000-%012d", s.ids)
}

type scoped struct {
	s     *Store
	scope core.Scope
}

func (c *scoped) TenantID() string { return c.s.tenant }

func (c *scoped) Caller(ctx context.Context, fn func(context.Context, core.Tx) error) error {
	return c.run(ctx, false, fn)
}

func (c *scoped) Service(ctx context.Context, fn func(context.Context, core.Tx) error) error {
	return c.run(ctx, true, fn)
}

func (c *scoped) ScanVersions(_ context.Context, bucketID string) iter.Seq2[core.VersionKey, error] {
	c.s.mu.Lock()
	var out []core.VersionKey
	for _, o := range c.s.st.objects {
		if o.BucketID == bucketID && !o.IsDeleteMarker {
			out = append(out, core.VersionKey{Name: o.Name, Version: o.Version, Size: o.Size(), CreatedAt: o.CreatedAt})
		}
	}
	c.s.mu.Unlock()
	slices.SortFunc(out, func(a, b core.VersionKey) int {
		return strings.Compare(a.Name+"/"+a.Version, b.Name+"/"+b.Version)
	})
	return func(yield func(core.VersionKey, error) bool) {
		for _, k := range out {
			if !yield(k, nil) {
				return
			}
		}
	}
}

func (c *scoped) run(ctx context.Context, service bool, fn func(context.Context, core.Tx) error) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	work := c.s.st.clone()
	tx := &tx{s: c.s, st: &work, scope: c.scope, service: service}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	c.s.st = work
	return nil
}

type tx struct {
	s       *Store
	st      **state
	scope   core.Scope
	service bool
}

func (t *tx) state() *state { return *t.st }

func (t *tx) allowed(a Action, b *core.Bucket, o *core.Object) bool {
	if t.service || t.s.policy == nil {
		return true
	}
	return t.s.policy(t.scope, a, b, o)
}

func (t *tx) Probe(ctx context.Context, fn func(ctx context.Context, caller, service core.Tx) error) error {
	saved := t.state()
	probe := saved.clone()
	st := &probe
	caller := &tx{s: t.s, st: st, scope: t.scope}
	service := &tx{s: t.s, st: st, scope: t.scope, service: true}
	return fn(ctx, caller, service)
}

func (t *tx) Enqueue(_ context.Context, jobs ...core.Job) error {
	t.state().jobs = append(t.state().jobs, jobs...)
	return nil
}

// Buckets.

func (t *tx) CreateBucket(_ context.Context, b core.Bucket) (core.Bucket, error) {
	if b.ID == "" {
		b.ID = b.Name
	}
	if _, ok := t.state().buckets[b.ID]; ok {
		return core.Bucket{}, core.BucketAlreadyExists(b.ID)
	}
	b.CreatedAt = t.s.tick()
	b.UpdatedAt = b.CreatedAt
	if b.Type == "" {
		b.Type = core.BucketStandard
	}
	if b.Versioning == "" {
		b.Versioning = core.VersioningDisabled
	}
	if !t.allowed(Insert, &b, nil) {
		return core.Bucket{}, core.RowLevelSecurity()
	}
	t.state().buckets[b.ID] = b
	return b, nil
}

func (t *tx) FindBucket(_ context.Context, id string, _ core.Lock) (core.Bucket, error) {
	b, ok := t.state().buckets[id]
	if !ok || !t.allowed(Select, &b, nil) {
		return core.Bucket{}, core.NoSuchBucket(id)
	}
	return b, nil
}

func (t *tx) FindBuckets(_ context.Context, ids []string, _ core.Lock) ([]core.Bucket, error) {
	var out []core.Bucket
	for _, id := range slices.Sorted(slices.Values(ids)) {
		if b, ok := t.state().buckets[id]; ok && t.allowed(Select, &b, nil) && !slices.ContainsFunc(out, func(x core.Bucket) bool { return x.ID == id }) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (t *tx) ListBuckets(_ context.Context, opts core.BucketListOptions) ([]core.Bucket, error) {
	types := opts.Types
	if len(types) == 0 {
		types = []core.BucketType{core.BucketStandard}
	}
	var out []core.Bucket
	for _, b := range t.state().buckets {
		if !slices.Contains(types, b.Type) || !t.allowed(Select, &b, nil) {
			continue
		}
		if opts.Search != "" && !strings.Contains(strings.ToLower(b.Name), strings.ToLower(opts.Search)) {
			continue
		}
		if opts.Prefix != nil && !strings.HasPrefix(b.Name, *opts.Prefix) {
			continue
		}
		if opts.StartAfter != "" && b.Name <= opts.StartAfter {
			continue
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b core.Bucket) int {
		c := cmp.Compare(a.Name, b.Name)
		switch opts.SortColumn {
		case "id":
			c = cmp.Compare(a.ID, b.ID)
		case "created_at":
			c = a.CreatedAt.Compare(b.CreatedAt)
		case "updated_at":
			c = a.UpdatedAt.Compare(b.UpdatedAt)
		}
		if opts.Descending {
			c = -c
		}
		return c
	})
	if opts.Offset > 0 {
		out = out[min(opts.Offset, len(out)):]
	}
	if opts.Limit > 0 && len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	return out, nil
}

func (t *tx) UpdateBucket(_ context.Context, id string, u core.BucketUpdate) (core.Bucket, core.Bucket, error) {
	b, ok := t.state().buckets[id]
	if !ok || !t.allowed(Update, &b, nil) {
		return core.Bucket{}, core.Bucket{}, core.NoSuchBucket(id)
	}
	before := b
	if u.Public != nil {
		b.Public = *u.Public
	}
	if u.FileSizeLimit != nil {
		b.FileSizeLimit = u.FileSizeLimit
	}
	if u.ClearFileSizeLimit {
		b.FileSizeLimit = nil
	}
	if u.AllowedMimeTypes != nil {
		b.AllowedMimeTypes = u.AllowedMimeTypes
	}
	if u.ClearAllowedMimeTypes {
		b.AllowedMimeTypes = nil
	}
	if u.Versioning != nil {
		if *u.Versioning == core.VersioningDisabled && b.Versioning != core.VersioningDisabled {
			return core.Bucket{}, core.Bucket{}, core.IllegalVersioningConfiguration("Versioning cannot be disabled once enabled")
		}
		if *u.Versioning == core.VersioningSuspended && b.Versioning == core.VersioningDisabled {
			return core.Bucket{}, core.Bucket{}, core.IllegalVersioningConfiguration("Versioning cannot be suspended before it is enabled")
		}
		b.Versioning = *u.Versioning
	}
	b.UpdatedAt = t.s.tick()
	t.state().buckets[id] = b
	if b.Versioning != before.Versioning {
		t.wakeLifecycle(id)
	}
	return before, b, nil
}

func (t *tx) DeleteBucket(_ context.Context, id string) (bool, error) {
	b, ok := t.state().buckets[id]
	if !ok || !t.allowed(Delete, &b, nil) {
		return false, nil
	}
	delete(t.state().buckets, id)
	delete(t.state().lifecycles, id)
	delete(t.state().states, id)
	return true, nil
}

func (t *tx) CountObjects(_ context.Context, bucketID string, limit int) (int, error) {
	n := 0
	for _, o := range t.state().objects {
		if o.BucketID == bucketID {
			n++
			if n >= limit {
				break
			}
		}
	}
	return n, nil
}

// Lifecycle.

func (t *tx) FindLifecycle(ctx context.Context, bucketID string) (core.BucketLifecycle, error) {
	b, err := t.FindBucket(ctx, bucketID, core.LockNone)
	if err != nil {
		return core.BucketLifecycle{}, err
	}
	l := t.state().lifecycles[bucketID]
	l.BucketID, l.Type, l.Versioning = b.ID, b.Type, b.Versioning
	return l, nil
}

func (t *tx) PutLifecycle(ctx context.Context, bucketID string, c lifecycle.Configuration) (core.BucketLifecycle, error) {
	l, err := t.FindLifecycle(ctx, bucketID)
	if err != nil {
		return l, err
	}
	l.Configuration = &c
	l.Generation = t.s.newID()
	t.state().lifecycles[bucketID] = l
	t.wakeLifecycle(bucketID)
	return l, nil
}

func (t *tx) DeleteLifecycle(ctx context.Context, bucketID string) (core.BucketLifecycle, error) {
	l, err := t.FindLifecycle(ctx, bucketID)
	if err != nil {
		return l, err
	}
	delete(t.state().lifecycles, bucketID)
	l.Configuration, l.Generation = nil, ""
	return l, nil
}

// Objects.

func (t *tx) LockObjects(context.Context, []core.ObjectKey, time.Duration) error { return nil }

func (t *tx) rows(bucketID, name string) []int {
	var idx []int
	for i, o := range t.state().objects {
		if o.BucketID == bucketID && o.Name == name {
			idx = append(idx, i)
		}
	}
	return idx
}

func (t *tx) current(bucketID, name string) int {
	for _, i := range t.rows(bucketID, name) {
		if t.state().objects[i].Current() {
			return i
		}
	}
	return -1
}

func (t *tx) FindObject(_ context.Context, bucketID, name string, opts core.FindObjectOptions) (*core.Object, error) {
	for _, i := range t.rows(bucketID, name) {
		o := t.state().objects[i]
		if opts.Version != "" && o.Version != opts.Version || opts.Version == "" && !o.Current() {
			continue
		}
		if o.IsDeleteMarker && !opts.IncludeDeleteMarkers {
			return nil, nil
		}
		if !t.allowed(Select, nil, &o) {
			return nil, nil
		}
		return &o, nil
	}
	return nil, nil
}

func (t *tx) FindCurrent(_ context.Context, bucketID string, names []string, _ core.Lock) ([]core.Object, error) {
	var out []core.Object
	for _, name := range names {
		if i := t.current(bucketID, name); i >= 0 && t.allowed(Select, nil, &t.state().objects[i]) {
			out = append(out, t.state().objects[i])
		}
	}
	return out, nil
}

func (t *tx) FindVersions(_ context.Context, bucketID string, targets []core.ObjectTarget, _ core.Lock) ([]core.Object, error) {
	var out []core.Object
	for _, tg := range targets {
		for _, i := range t.rows(bucketID, tg.Name) {
			if o := t.state().objects[i]; o.Version == tg.Version && t.allowed(Select, nil, &o) {
				out = append(out, o)
			}
		}
	}
	return out, nil
}

func (t *tx) newRow(w core.ObjectWrite, versioned bool) core.Object {
	now := t.s.tick()
	md := w.Metadata
	return core.Object{
		ID: t.s.newID(), BucketID: w.BucketID, Name: w.Name, Version: w.Version, OwnerID: w.OwnerID,
		Metadata: &md, UserMetadata: w.UserMetadata, IsVersioned: versioned,
		CreatedAt: now, UpdatedAt: now, LastAccessedAt: now,
	}
}

func (t *tx) insert(o core.Object) error {
	if !t.allowed(Insert, nil, &o) {
		return core.RowLevelSecurity()
	}
	t.state().objects = append(t.state().objects, o)
	return nil
}

func (t *tx) InsertObject(_ context.Context, w core.ObjectWrite) (core.Object, error) {
	if t.current(w.BucketID, w.Name) >= 0 {
		return core.Object{}, core.KeyAlreadyExists(w.Name)
	}
	o := t.newRow(w, false)
	return o, t.insert(o)
}

func (t *tx) UpsertCurrent(ctx context.Context, w core.ObjectWrite) (core.Object, error) {
	i := t.current(w.BucketID, w.Name)
	if i < 0 {
		return t.InsertObject(ctx, w)
	}
	old := t.state().objects[i]
	if !t.allowed(Update, nil, &old) {
		return core.Object{}, core.RowLevelSecurity()
	}
	o := t.newRow(w, old.IsVersioned)
	o.ID, o.CreatedAt = old.ID, old.CreatedAt
	if !t.allowed(Update, nil, &o) {
		return core.Object{}, core.RowLevelSecurity()
	}
	t.state().objects[i] = o
	return o, nil
}

func replacedRow(o core.Object) *core.ReplacedRow {
	return &core.ReplacedRow{ID: o.ID, Version: o.Version, IsDeleteMarker: o.IsDeleteMarker, Metadata: o.Metadata}
}

// nullVersion returns the index of the key's null-version row, current or
// not, in a bucket that has been versioned.
func (t *tx) nullVersion(bucketID, name string) int {
	for _, i := range t.rows(bucketID, name) {
		if !t.state().objects[i].IsVersioned {
			return i
		}
	}
	return -1
}

func (t *tx) archive(i int) {
	at := t.s.tick()
	t.state().objects[i].ArchivedAt = &at
}

func (t *tx) remove(i int) {
	t.state().objects = slices.Delete(t.state().objects, i, i+1)
}

func (t *tx) WriteObject(_ context.Context, w core.ObjectWrite, status core.VersioningStatus) (core.Written, error) {
	var res core.Written
	cur := t.current(w.BucketID, w.Name)
	switch status {
	case core.VersioningEnabled:
		o := t.newRow(w, true)
		if !t.allowed(Insert, nil, &o) {
			return res, core.RowLevelSecurity()
		}
		if cur >= 0 {
			t.archive(cur)
			res.Archived = true
		}
		t.state().objects = append(t.state().objects, o)
		res.Object = o
	case core.VersioningSuspended:
		o := t.newRow(w, false)
		if !t.allowed(Insert, nil, &o) {
			return res, core.RowLevelSecurity()
		}
		if cur >= 0 && t.state().objects[cur].IsVersioned {
			t.archive(cur)
			res.Archived = true
		}
		if n := t.nullVersion(w.BucketID, w.Name); n >= 0 {
			res.Replaced = replacedRow(t.state().objects[n])
			t.remove(n)
		}
		t.state().objects = append(t.state().objects, o)
		res.Object = o
	default:
		o := t.newRow(w, false)
		if !t.allowed(Insert, nil, &o) {
			return res, core.RowLevelSecurity()
		}
		if cur >= 0 {
			old := t.state().objects[cur]
			res.Replaced = replacedRow(old)
			o.ID, o.CreatedAt = old.ID, old.CreatedAt
			t.state().objects[cur] = o
		} else {
			t.state().objects = append(t.state().objects, o)
		}
		res.Object = o
	}
	return res, nil
}

func (t *tx) RenameObject(_ context.Context, bucketID, name, version string, w core.ObjectWrite) (core.Object, error) {
	for _, i := range t.rows(bucketID, name) {
		o := t.state().objects[i]
		if o.Version != version {
			continue
		}
		if !t.allowed(Update, nil, &o) {
			return core.Object{}, core.NoSuchKey(name)
		}
		o.BucketID, o.Name, o.Version, o.OwnerID = w.BucketID, w.Name, w.Version, w.OwnerID
		md := w.Metadata
		o.Metadata, o.UserMetadata = &md, w.UserMetadata
		o.UpdatedAt = t.s.tick()
		if !t.allowed(Update, nil, &o) {
			return core.Object{}, core.RowLevelSecurity()
		}
		t.state().objects[i] = o
		return o, nil
	}
	return core.Object{}, core.NoSuchKey(name)
}

func (t *tx) DeleteCurrent(_ context.Context, bucketID string, names []string, opts core.DeleteOptions) ([]core.DeletedRow, error) {
	var out []core.DeletedRow
	for _, name := range names {
		cur := t.current(bucketID, name)
		if !opts.Status.Versioned() {
			if cur < 0 {
				continue
			}
			o := t.state().objects[cur]
			if !t.allowed(Delete, nil, &o) {
				continue
			}
			t.remove(cur)
			out = append(out, core.DeletedRow{Object: o})
			continue
		}
		marker := core.Object{
			ID: t.s.newID(), BucketID: bucketID, Name: name, Version: t.s.newID(), OwnerID: opts.OwnerID,
			IsDeleteMarker: true, IsVersioned: opts.Status == core.VersioningEnabled,
		}
		marker.CreatedAt = t.s.tick()
		marker.UpdatedAt, marker.LastAccessedAt = marker.CreatedAt, marker.CreatedAt
		if cur >= 0 && !t.allowed(Delete, nil, &t.state().objects[cur]) {
			continue
		}
		var d core.DeletedRow
		if cur >= 0 && (opts.Status == core.VersioningEnabled || t.state().objects[cur].IsVersioned) {
			t.archive(cur)
		}
		if opts.Status == core.VersioningSuspended {
			if n := t.nullVersion(bucketID, name); n >= 0 {
				d.Replaced = replacedRow(t.state().objects[n])
				t.remove(n)
			}
		}
		t.state().objects = append(t.state().objects, marker)
		d.Object = marker
		out = append(out, d)
	}
	return out, nil
}

func (t *tx) DeleteVersions(_ context.Context, bucketID string, targets []core.ObjectTarget, skipPromotion bool) ([]core.Object, []core.Object, error) {
	var deleted, promoted []core.Object
	for _, tg := range targets {
		for _, i := range t.rows(bucketID, tg.Name) {
			o := t.state().objects[i]
			if o.Version != tg.Version || !t.allowed(Delete, nil, &o) {
				continue
			}
			t.remove(i)
			deleted = append(deleted, o)
			if !o.Current() || skipPromotion {
				break
			}
			newest := -1
			for _, j := range t.rows(bucketID, tg.Name) {
				if newest < 0 || t.state().objects[j].ArchivedAt.After(*t.state().objects[newest].ArchivedAt) {
					newest = j
				}
			}
			if newest >= 0 {
				t.state().objects[newest].ArchivedAt = nil
				promoted = append(promoted, t.state().objects[newest])
			}
			break
		}
	}
	return deleted, promoted, nil
}

func (t *tx) UpdateObjectOwner(_ context.Context, bucketID, name, ownerID string) (core.Object, error) {
	i := t.current(bucketID, name)
	if i < 0 || !t.allowed(Update, nil, &t.state().objects[i]) {
		return core.Object{}, core.NoSuchKey(name)
	}
	t.state().objects[i].OwnerID = ownerID
	return t.state().objects[i], nil
}

func (t *tx) ListObjects(_ context.Context, bucketID string, q listing.Query) ([]core.Object, error) {
	var out []core.Object
	for _, o := range t.state().objects {
		if o.BucketID != bucketID || !strings.HasPrefix(o.Name, q.Prefix) || !t.allowed(Select, nil, &o) {
			continue
		}
		if q.ExactMatch && o.Name != q.Prefix {
			continue
		}
		if !keep(q.NoncurrentVersions, !o.Current()) || !keep(q.DeleteMarkers, o.IsDeleteMarker) {
			continue
		}
		out = append(out, o)
	}
	// As the SQL listing: by name, then the current row, then the newest
	// archived rows, then version.
	slices.SortFunc(out, func(a, b core.Object) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), compareArchived(a, b), cmp.Compare(a.Version, b.Version))
	})
	out = slices.DeleteFunc(out, func(o core.Object) bool {
		if q.StartAfter == "" {
			return false
		}
		if q.MultiRow() && q.AfterVersion != "" && q.AfterArchivedAt != "" && o.Name == q.StartAfter {
			return compareCursor(o, q.AfterArchivedAt, q.AfterVersion) <= 0
		}
		return o.Name <= q.StartAfter
	})
	if q.Folding() {
		// One row per common prefix, and none inside the prefix a page
		// resumes after, as the SQL listing returns them.
		seen := map[string]bool{}
		out = slices.DeleteFunc(out, func(o core.Object) bool {
			if strings.HasSuffix(q.StartAfter, q.Delimiter) && strings.HasPrefix(o.Name, q.StartAfter) {
				return true
			}
			p, ok := listing.CommonPrefix(o.Name, q.Prefix, q.Delimiter)
			if !ok {
				return false
			}
			dup := seen[p]
			seen[p] = true
			return dup
		})
	}
	if len(out) > q.Limit+1 {
		out = out[:q.Limit+1]
	}
	return out, nil
}

// compareArchived orders the current row first, then archived rows newest
// first.
func compareArchived(a, b core.Object) int {
	switch {
	case a.ArchivedAt == nil && b.ArchivedAt == nil:
		return 0
	case a.ArchivedAt == nil:
		return -1
	case b.ArchivedAt == nil:
		return 1
	}
	return b.ArchivedAt.Compare(*a.ArchivedAt)
}

// compareCursor orders o against a resume cursor within its name: the
// archive time ("infinity" for the current row) at millisecond precision,
// then the version.
func compareCursor(o core.Object, archivedAt, version string) int {
	c := core.Object{}
	if archivedAt != "infinity" {
		at, err := time.Parse(time.RFC3339Nano, archivedAt)
		if err != nil {
			return 1
		}
		at = at.Truncate(time.Millisecond)
		c.ArchivedAt = &at
	}
	if o.ArchivedAt != nil {
		at := o.ArchivedAt.Truncate(time.Millisecond)
		o.ArchivedAt = &at
	}
	return cmp.Or(compareArchived(o, c), cmp.Compare(o.Version, version))
}

func keep(mode listing.FilterMode, flagged bool) bool {
	switch mode {
	case listing.Only:
		return flagged
	case listing.Include:
		return true
	default:
		return !flagged
	}
}

func (t *tx) HasObjectsBefore(_ context.Context, bucketID string, before time.Time) (bool, error) {
	for _, o := range t.state().objects {
		if o.BucketID == bucketID && o.CreatedAt.Before(before) {
			return true, nil
		}
	}
	return false, nil
}

func (t *tx) DeleteObjectsBefore(_ context.Context, bucketID string, before time.Time, limit int) ([]core.Object, error) {
	var out []core.Object
	for _, o := range t.state().objects {
		if o.BucketID == bucketID && o.CreatedAt.Before(before) {
			out = append(out, o)
		}
	}
	slices.SortStableFunc(out, func(a, b core.Object) int { return a.CreatedAt.Compare(b.CreatedAt) })
	out = out[:min(len(out), limit)]
	t.state().objects = slices.DeleteFunc(t.state().objects, func(o core.Object) bool {
		return slices.ContainsFunc(out, func(d core.Object) bool { return d.ID == o.ID })
	})
	return out, nil
}

// Multipart uploads.

func (t *tx) CreateMultipartUpload(_ context.Context, u core.MultipartUpload) (core.MultipartUpload, error) {
	u.CreatedAt = t.s.tick()
	t.state().uploads[u.ID] = u
	return u, nil
}

func (t *tx) FindMultipartUpload(_ context.Context, bucketID, key, id string, _ core.Lock) (core.MultipartUpload, error) {
	u, ok := t.state().uploads[id]
	if !ok || u.BucketID != bucketID || u.Key != key {
		return core.MultipartUpload{}, core.NoSuchUpload(id)
	}
	return u, nil
}

func (t *tx) AddMultipartProgress(_ context.Context, id string, n int64) (int64, error) {
	u, ok := t.state().uploads[id]
	if !ok {
		return 0, core.NoSuchUpload(id)
	}
	u.InProgressSize += n
	t.state().uploads[id] = u
	return u.InProgressSize, nil
}

func (t *tx) DeleteMultipartUpload(_ context.Context, id string) error {
	delete(t.state().uploads, id)
	delete(t.state().parts, id)
	return nil
}

func (t *tx) PutPart(_ context.Context, p core.Part) (core.Part, error) {
	if _, ok := t.state().uploads[p.UploadID]; !ok {
		return core.Part{}, core.NoSuchUpload(p.UploadID)
	}
	p.CreatedAt = t.s.tick()
	if t.state().parts[p.UploadID] == nil {
		t.state().parts[p.UploadID] = map[int]core.Part{}
	}
	t.state().parts[p.UploadID][p.PartNumber] = p
	return p, nil
}

func (t *tx) ListParts(_ context.Context, uploadID string, after, limit int) ([]core.Part, error) {
	var out []core.Part
	for _, n := range slices.Sorted(maps.Keys(t.state().parts[uploadID])) {
		if n > after && len(out) < limit {
			out = append(out, t.state().parts[uploadID][n])
		}
	}
	return out, nil
}

func (t *tx) ListMultipartUploads(_ context.Context, bucketID string, opts core.MultipartListOptions) ([]core.MultipartUpload, error) {
	var out []core.MultipartUpload
	for _, u := range t.state().uploads {
		if u.BucketID != bucketID || !strings.HasPrefix(u.Key, opts.Prefix) {
			continue
		}
		if opts.KeyMarker != "" && (u.Key < opts.KeyMarker || u.Key == opts.KeyMarker && u.ID <= opts.UploadIDMarker) {
			continue
		}
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b core.MultipartUpload) int { return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.ID, b.ID)) })
	if opts.Limit > 0 && len(out) > opts.Limit+1 {
		out = out[:opts.Limit+1]
	}
	return out, nil
}

var _ core.Tx = (*tx)(nil)
