package app_test

// Ports of src/test/bucket.test.ts against the bucket management API.

import (
	"net/http"
	"strings"
	"testing"
)

// jobKinds returns the kinds of the queued jobs naming bucket, and removes
// them.
func (f *s3fix) jobKinds(t *testing.T, bucket string) []string {
	t.Helper()
	rows, err := f.db.Query(t.Context(), `DELETE FROM storage.job_outbox WHERE payload->>'BucketID' = $1 RETURNING kind`, bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	return kinds
}

func TestBuckets(t *testing.T) {
	f := newS3Fix(t)
	user := &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "authenticated", "sub": sessionSub})}
	anon := &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "anon"})}
	none := &client{t: t, base: f.base}
	create := func(t *testing.T, c *client, id string) int {
		t.Helper()
		return c.json(http.MethodPost, "/v1/buckets", map[string]any{"id": id}, nil)
	}
	for _, cmd := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
		using := "USING (true)"
		if cmd == "INSERT" {
			using = "WITH CHECK (true)"
		}
		name := "buckets_" + strings.ToLower(cmd) + "_" + uid()
		if _, err := f.db.Exec(t.Context(), `CREATE POLICY "`+name+`" ON storage.buckets FOR `+cmd+` TO authenticated `+using); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.db.Exec(t.Context(), `DROP POLICY "`+name+`" ON storage.buckets`) })
	}

	// source: src/test/bucket.test.ts:304
	// source: src/test/bucket.test.ts:109
	t.Run("an authenticated user creates and reads a bucket", func(t *testing.T) {
		id := "user-" + uid()
		if code := create(t, user, id); code != http.StatusOK {
			t.Fatalf("create = %d", code)
		}
		var out struct {
			Bucket struct {
				ID     string `json:"id"`
				Public bool   `json:"public"`
				Owner  string `json:"owner_id"`
			} `json:"bucket"`
		}
		if code := user.json(http.MethodGet, "/v1/buckets/"+id, nil, &out); code != http.StatusOK || out.Bucket.ID != id || out.Bucket.Public {
			t.Errorf("get = %d %+v", code, out)
		}
	})

	// source: src/test/bucket.test.ts:129
	// source: src/test/bucket.test.ts:141
	// source: src/test/bucket.test.ts:149
	// source: src/test/bucket.test.ts:346
	// source: src/test/bucket.test.ts:360
	t.Run("anonymous and unauthenticated callers", func(t *testing.T) {
		id := f.bucket(t, "rls", false)
		if code := anon.json(http.MethodGet, "/v1/buckets/"+id, nil, nil); code != http.StatusNotFound {
			t.Errorf("anon get = %d, want = 404", code)
		}
		if code := none.json(http.MethodGet, "/v1/buckets/"+id, nil, nil); code < 400 || code >= 500 {
			t.Errorf("get without auth = %d, want a client error", code)
		}
		if code := user.json(http.MethodGet, "/v1/buckets/missing-"+uid(), nil, nil); code != http.StatusNotFound {
			t.Errorf("get missing = %d, want = 404", code)
		}
		if code := create(t, anon, "anon-"+uid()); code != http.StatusForbidden {
			t.Errorf("anon create = %d, want = 403", code)
		}
		if code := create(t, none, "none-"+uid()); code < 400 || code >= 500 {
			t.Errorf("create without auth = %d, want a client error", code)
		}
	})

	// source: src/test/bucket.test.ts:243
	t.Run("lists with limit, offset, search and sorting", func(t *testing.T) {
		prefix := "list-" + uid()
		for _, s := range []string{"c", "a", "d", "b"} {
			if code := create(t, f.svc, prefix+"-"+s); code != http.StatusOK {
				t.Fatalf("create = %d", code)
			}
		}
		var out struct {
			Buckets []struct {
				ID string `json:"id"`
			} `json:"buckets"`
		}
		if code := user.json(http.MethodGet, "/v1/buckets?limit=1&offset=3&sort_column=name&search="+prefix, nil, &out); code != http.StatusOK ||
			len(out.Buckets) != 1 || out.Buckets[0].ID != prefix+"-d" {
			t.Errorf("list = %d %+v, want = [%s-d]", code, out, prefix)
		}
		if code := user.json(http.MethodGet, "/v1/buckets?offset=-1", nil, nil); code != http.StatusBadRequest {
			t.Errorf("offset=-1 = %d, want = 400", code)
		}
	})

	// source: src/test/bucket.test.ts:326
	// source: src/test/bucket.test.ts:371
	// source: src/test/bucket.test.ts:385
	// source: src/test/bucket.test.ts:400
	t.Run("rejects invalid and duplicate names", func(t *testing.T) {
		for _, id := range []string{"a/b-" + uid(), strings.Repeat("x", 101), " lead-" + uid(), "trail-" + uid() + " "} {
			if code := create(t, user, id); code != http.StatusBadRequest {
				t.Errorf("create %q = %d, want = 400", id, code)
			}
		}
		id := f.bucket(t, "dup", false)
		if code := create(t, user, id); code != http.StatusConflict {
			t.Errorf("create duplicate = %d, want = 409", code)
		}
	})

	// source: src/test/bucket.test.ts:422
	// source: src/test/bucket.test.ts:504
	// source: src/test/bucket.test.ts:529
	t.Run("only making a bucket private purges the CDN cache", func(t *testing.T) {
		id := f.bucket(t, "pub", false)
		f.jobKinds(t, id)
		update := func(field string, value any) {
			t.Helper()
			if code := user.json(http.MethodPatch, "/v1/buckets/"+id+"?update_mask="+field, map[string]any{field: value}, nil); code != http.StatusOK {
				t.Fatalf("update %s = %d", field, code)
			}
		}
		update("public", true)
		// An empty PATCH body is refused rather than making the bucket private.
		if resp, body := user.do(http.MethodPatch, "/v1/buckets/"+id+"?update_mask=public", nil, map[string]string{"Content-Type": "application/json"}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("update with an empty body = %d %s, want = 400", resp.StatusCode, body)
		}
		if got := f.jobKinds(t, id); len(got) != 0 {
			t.Errorf("jobs after making public = %v, want none", got)
		}
		update("fileSizeLimit", 1000)
		if got := f.jobKinds(t, id); len(got) != 0 {
			t.Errorf("jobs after an unrelated update = %v, want none", got)
		}
		update("public", false)
		if got := strings.Join(f.jobKinds(t, id), " "); got != "purge_cdn_cache" {
			t.Errorf("jobs after making private = %q, want = purge_cdn_cache", got)
		}
	})

	// source: src/test/bucket.test.ts:594
	// source: src/test/bucket.test.ts:621
	t.Run("update is refused to anon and for a missing bucket", func(t *testing.T) {
		id := f.bucket(t, "upd", false)
		if code := anon.json(http.MethodPatch, "/v1/buckets/"+id+"?update_mask=public", map[string]any{"public": true}, nil); code != http.StatusNotFound && code != http.StatusForbidden {
			t.Errorf("anon update = %d, want = 403 or 404", code)
		}
		if code := user.json(http.MethodPatch, "/v1/buckets/missing-"+uid()+"?update_mask=public", map[string]any{"public": true}, nil); code != http.StatusNotFound {
			t.Errorf("update missing = %d, want = 404", code)
		}
	})

	// source: src/test/bucket.test.ts:719
	// source: src/test/bucket.test.ts:788
	// source: src/test/bucket.test.ts:809
	// source: src/test/bucket.test.ts:830
	t.Run("deletes only empty buckets", func(t *testing.T) {
		id := f.bucket(t, "del", false)
		f.put(t, id, "k", "v")
		if code := user.json(http.MethodDelete, "/v1/buckets/"+id, nil, nil); code != http.StatusConflict {
			t.Errorf("delete non-empty = %d, want = 409", code)
		}
		empty := f.bucket(t, "del", false)
		f.jobKinds(t, empty)
		if code := anon.json(http.MethodDelete, "/v1/buckets/"+empty, nil, nil); code != http.StatusNotFound {
			t.Errorf("anon delete = %d, want = 404", code)
		}
		if code := user.json(http.MethodDelete, "/v1/buckets/"+empty, nil, nil); code != http.StatusOK {
			t.Errorf("delete = %d, want = 200", code)
		}
		if got := strings.Join(f.jobKinds(t, empty), " "); got != "purge_cdn_cache" {
			t.Errorf("jobs after delete = %q, want = purge_cdn_cache", got)
		}
		if code := user.json(http.MethodDelete, "/v1/buckets/missing-"+uid(), nil, nil); code != http.StatusNotFound {
			t.Errorf("delete missing = %d, want = 404", code)
		}
	})

	// source: src/test/bucket.test.ts:917
	// source: src/test/bucket.test.ts:988
	// source: src/test/bucket.test.ts:1037
	// source: src/test/bucket.test.ts:1092
	// source: src/test/bucket.test.ts:1144
	t.Run("only the service role empties a bucket", func(t *testing.T) {
		id := f.bucket(t, "empty", false)
		f.put(t, id, "a", "1")
		f.put(t, id, "b", "2")
		f.jobKinds(t, id)
		for name, c := range map[string]*client{"authenticated": user, "anon": anon} {
			if code := c.json(http.MethodPost, "/v1/buckets/"+id+":empty", nil, nil); code != http.StatusForbidden {
				t.Errorf("%s empty = %d, want = 403", name, code)
			}
		}
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+id+":empty", nil, nil); code != http.StatusOK {
			t.Errorf("service empty = %d, want = 200", code)
		}
		if got := strings.Join(f.jobKinds(t, id), " "); got != "object_delete_all_before" {
			t.Errorf("jobs = %q, want = object_delete_all_before", got)
		}
		if code := f.svc.json(http.MethodPost, "/v1/buckets/missing-"+uid()+":empty", nil, nil); code != http.StatusNotFound {
			t.Errorf("empty missing = %d, want = 404", code)
		}
		already := f.bucket(t, "empty", false)
		f.jobKinds(t, already)
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+already+":empty", nil, nil); code != http.StatusOK || len(f.jobKinds(t, already)) != 0 {
			t.Errorf("empty an empty bucket = %d, want = 200 with no job", code)
		}
	})
}
