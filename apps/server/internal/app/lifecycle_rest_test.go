package app_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// lifecycleRules mirrors upstream's two-rule test policy.
var lifecycleRules = []map[string]any{
	{
		"id": "expire-history", "enabled": true, "filter": map[string]any{},
		"noncurrent_version_expiration": map[string]any{"noncurrent_days": 30, "newer_noncurrent_versions": 2},
	},
	{
		"id": "keep-short-history", "enabled": false, "filter": map[string]any{},
		"noncurrent_version_expiration": map[string]any{"noncurrent_days": 7},
	},
}

// lifecycleRow is a bucket's stored lifecycle pair and update time.
type lifecycleRow struct {
	Config     *string
	Generation *string
	UpdatedAt  time.Time
}

func (f *s3fix) lifecycleRow(t *testing.T, bucket string) lifecycleRow {
	t.Helper()
	var r lifecycleRow
	if err := f.db.QueryRow(t.Context(), `SELECT lifecycle_configuration::text, lifecycle_configuration_generation::text, updated_at
		FROM storage.buckets WHERE id = $1`, bucket).Scan(&r.Config, &r.Generation, &r.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	return r
}

// reason returns the error reason of a REST error body.
func reason(body string) string {
	var e struct {
		Details []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	}
	if json.Unmarshal([]byte(body), &e) != nil || len(e.Details) == 0 {
		return ""
	}
	return e.Details[0].Reason
}

// ruleIDs returns the rule IDs of a lifecycle answer, in order.
func ruleIDs(t *testing.T, body string) []string {
	t.Helper()
	var out struct {
		Lifecycle struct {
			Rules []struct {
				ID string `json:"id"`
			} `json:"rules"`
		} `json:"lifecycle"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("lifecycle %s: %v", body, err)
	}
	var ids []string
	for _, r := range out.Lifecycle.Rules {
		ids = append(ids, r.ID)
	}
	return ids
}

func (f *s3fix) putLifecycle(c *client, bucket string, rules []map[string]any) (int, string) {
	b, _ := json.Marshal(map[string]any{"rules": rules})
	resp, body := c.do(http.MethodPut, "/v1/buckets/"+bucket+"/lifecycle", strings.NewReader(string(b)), map[string]string{"Content-Type": "application/json"})
	return resp.StatusCode, body
}

// source: src/test/bucket-lifecycle-rest.test.ts:114
func TestLifecycleS3RoundTrip(t *testing.T) {
	f := newS3Fix(t)
	ctx := t.Context()
	b := f.bucket(t, "s3-lifecycle", false)
	put := func(prefix string) error {
		_, err := f.c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
			Bucket: aws.String(b),
			LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
				ID: aws.String("expire-history"), Status: types.ExpirationStatusEnabled,
				Filter:                      &types.LifecycleRuleFilter{Prefix: aws.String(prefix)},
				NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(30)},
			}}},
		})
		return err
	}
	if err := put(""); err != nil {
		t.Fatal(err)
	}
	if r := f.lifecycleRow(t, b); r.Config == nil || !strings.Contains(*r.Config, `"expire-history"`) || r.Generation == nil {
		t.Errorf("stored = %+v", r)
	}
	out, err := f.c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(b)})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Rules) != 1 || aws.ToString(out.Rules[0].ID) != "expire-history" || out.Rules[0].Status != types.ExpirationStatusEnabled ||
		aws.ToInt32(out.Rules[0].NoncurrentVersionExpiration.NoncurrentDays) != 30 {
		t.Errorf("rules = %+v", out.Rules)
	}
	if err := put("logs/"); apiCode(err) != "InvalidRequest" {
		t.Errorf("put with a prefix = %v, want InvalidRequest", err)
	}
	if _, err := f.c.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String(b)}); err != nil {
		t.Fatal(err)
	}
	if r := f.lifecycleRow(t, b); r.Config != nil || r.Generation != nil {
		t.Errorf("stored after delete = %+v, want none", r)
	}
	if _, err := f.c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(b)}); apiCode(err) != "NoSuchLifecycleConfiguration" {
		t.Errorf("get after delete = %v, want NoSuchLifecycleConfiguration", err)
	}

	// source: src/test/bucket-lifecycle-rest.test.ts:196
	missing := aws.String("missing-" + uid())
	for name, op := range map[string]func() error{
		"put": func() error {
			_, err := f.c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
				Bucket: missing,
				LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
					ID: aws.String("expire-history"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{},
					NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(30)},
				}}},
			})
			return err
		},
		"get": func() error {
			_, err := f.c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: missing})
			return err
		},
		"delete": func() error {
			_, err := f.c.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: missing})
			return err
		},
	} {
		if err := op(); apiCode(err) != "NoSuchBucket" {
			t.Errorf("%s on a missing bucket = %v, want NoSuchBucket", name, err)
		}
	}
}

// source: src/test/bucket-lifecycle-rest.test.ts:227
func TestLifecycleREST(t *testing.T) {
	f := newS3Fix(t)
	b := f.bucket(t, "rest-lifecycle", false)
	resp, body := f.svc.do(http.MethodGet, "/v1/buckets/"+b, nil, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(body, `"lifecycle"`) {
		t.Errorf("bucket = %d %s, want no lifecycle", resp.StatusCode, body)
	}
	if code, body := f.putLifecycle(f.svc, b, lifecycleRules); code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	created := f.lifecycleRow(t, b)
	if created.Generation == nil || uuid.Validate(*created.Generation) != nil {
		t.Fatalf("generation = %v, want a UUID", created.Generation)
	}
	want := []string{"expire-history", "keep-short-history"}
	resp, body = f.svc.do(http.MethodGet, "/v1/buckets/"+b+"/lifecycle", nil, nil)
	if got := ruleIDs(t, body); resp.StatusCode != http.StatusOK || !slices.Equal(got, want) {
		t.Errorf("get = %d %v, want %v", resp.StatusCode, got, want)
	}
	for _, path := range []string{"/v1/buckets/" + b, "/v1/buckets"} {
		if resp, body := f.svc.do(http.MethodGet, path, nil, nil); resp.StatusCode != http.StatusOK || strings.Contains(body, `"lifecycle"`) {
			t.Errorf("GET %s = %d %s, want no lifecycle", path, resp.StatusCode, body)
		}
	}

	// A reordered policy is the same policy.
	if code, body := f.putLifecycle(f.svc, b, []map[string]any{lifecycleRules[1], lifecycleRules[0]}); code != http.StatusOK {
		t.Fatalf("reordered put = %d %s", code, body)
	}
	if r := f.lifecycleRow(t, b); *r.Generation != *created.Generation || !r.UpdatedAt.Equal(created.UpdatedAt) {
		t.Errorf("after a reordered put = %+v, want = %+v", r, created)
	}
	if _, body := f.svc.do(http.MethodGet, "/v1/buckets/"+b+"/lifecycle", nil, nil); !slices.Equal(ruleIDs(t, body), want) {
		t.Errorf("order after a reordered put = %v, want %v", ruleIDs(t, body), want)
	}

	// An ordinary bucket update leaves the policy alone.
	if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+b+"?update_mask=public", map[string]any{"public": true}, nil); code != http.StatusOK {
		t.Fatalf("update = %d", code)
	}
	if r := f.lifecycleRow(t, b); *r.Generation != *created.Generation {
		t.Errorf("generation after a bucket update = %s, want %s", *r.Generation, *created.Generation)
	}

	// A changed policy rotates the generation.
	replacement := map[string]any{
		"id": "expire-history", "enabled": true, "filter": map[string]any{},
		"noncurrent_version_expiration": map[string]any{"noncurrent_days": 60},
	}
	if code, body := f.putLifecycle(f.svc, b, []map[string]any{replacement}); code != http.StatusOK {
		t.Fatalf("replacement put = %d %s", code, body)
	}
	if r := f.lifecycleRow(t, b); *r.Generation == *created.Generation {
		t.Error("a replaced policy kept its generation")
	}

	// Deletion is idempotent.
	for range 2 {
		if resp, body := f.svc.do(http.MethodDelete, "/v1/buckets/"+b+"/lifecycle", nil, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("delete = %d %s", resp.StatusCode, body)
		}
	}
	if r := f.lifecycleRow(t, b); r.Config != nil || r.Generation != nil {
		t.Errorf("stored after delete = %+v, want none", r)
	}
	if resp, body := f.svc.do(http.MethodGet, "/v1/buckets/"+b+"/lifecycle", nil, nil); resp.StatusCode != http.StatusNotFound || reason(body) != "NoSuchLifecycleConfiguration" {
		t.Errorf("get after delete = %d %s, want 404 NoSuchLifecycleConfiguration", resp.StatusCode, body)
	}
}

// source: src/test/bucket-lifecycle-rest.test.ts:367
func TestLifecycleRESTRejects(t *testing.T) {
	f := newS3Fix(t)
	name := "rest-lifecycle-invalid-" + uid()
	if code := f.svc.json(http.MethodPost, "/v1/buckets", map[string]any{"id": name, "lifecycle": map[string]any{"rules": lifecycleRules}}, nil); code != http.StatusBadRequest {
		t.Errorf("create with a lifecycle = %d, want 400", code)
	}
	if resp, _ := f.svc.do(http.MethodGet, "/v1/buckets/"+name, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("bucket after a rejected create = %d, want 404", resp.StatusCode)
	}
	b := f.bucket(t, "rest-lifecycle-invalid", false)
	if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+b+"?update_mask=public,lifecycle", map[string]any{"public": true, "lifecycle": map[string]any{"rules": lifecycleRules}}, nil); code != http.StatusBadRequest {
		t.Errorf("update with a lifecycle = %d, want 400", code)
	}
	var public bool
	if err := f.db.QueryRow(t.Context(), `SELECT public FROM storage.buckets WHERE id = $1`, b).Scan(&public); err != nil || public {
		t.Errorf("public after a rejected update = %v, %v", public, err)
	}
	expiring := map[string]any{
		"id": "expire-history", "enabled": true, "filter": map[string]any{},
		"noncurrent_version_expiration": map[string]any{"noncurrent_days": 30}, "expiration": map[string]any{"days": 1},
	}
	for name, rules := range map[string][]map[string]any{"unsupported action": {expiring}, "no rules": {}} {
		if code, body := f.putLifecycle(f.svc, b, rules); code != http.StatusBadRequest {
			t.Errorf("put with %s = %d %s, want 400", name, code, body)
		}
	}
	if r := f.lifecycleRow(t, b); r.Config != nil || r.Generation != nil {
		t.Errorf("stored = %+v, want none", r)
	}
}

// lifecycleRLS is a bucket, a caller no policy lets see it, and helpers to
// grant that caller access.
type lifecycleRLS struct {
	*s3fix
	b    string
	user *client
}

func newLifecycleRLS(t *testing.T) *lifecycleRLS {
	t.Helper()
	f := &lifecycleRLS{s3fix: newS3Fix(t)}
	f.b = f.bucket(t, "rest-lifecycle-rls", false)
	f.user = &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "authenticated", "sub": uuid.NewString()})}
	return f
}

func (f *lifecycleRLS) allowSelect(t *testing.T) {
	t.Helper()
	f.createPolicy(t, `CREATE POLICY %s ON storage.buckets FOR SELECT TO authenticated USING (id = '`+f.b+`')`)
}

// allowUpdate lets the caller update the bucket to rows passing check, and
// returns the policy name.
func (f *lifecycleRLS) allowUpdate(t *testing.T, check string) string {
	t.Helper()
	name := "lifecycle_update_" + strings.ReplaceAll(uuid.NewString(), "-", "_")
	if _, err := f.db.Exec(t.Context(), fmt.Sprintf(`CREATE POLICY %s ON storage.buckets FOR UPDATE TO authenticated
		USING (id = '%s') WITH CHECK (%s)`, name, f.b, check)); err != nil {
		t.Fatal(err)
	}
	return name
}

func (f *lifecycleRLS) seed(t *testing.T) lifecycleRow {
	t.Helper()
	if code, body := f.putLifecycle(f.svc, f.b, lifecycleRules); code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	return f.lifecycleRow(t, f.b)
}

// source: src/test/bucket-lifecycle-rest.test.ts:432
func TestLifecycleRESTDenied(t *testing.T) {
	f := newLifecycleRLS(t)
	if code, body := f.putLifecycle(f.user, f.b, lifecycleRules); code != http.StatusNotFound || reason(body) != "NoSuchBucket" {
		t.Errorf("put on an invisible bucket = %d %s, want 404 NoSuchBucket", code, body)
	}
	f.allowSelect(t)
	if resp, body := f.user.do(http.MethodGet, "/v1/buckets/"+f.b, nil, nil); resp.StatusCode != http.StatusOK || strings.Contains(body, `"lifecycle"`) {
		t.Errorf("bucket = %d %s", resp.StatusCode, body)
	}
	before := f.lifecycleRow(t, f.b)
	if code, body := f.putLifecycle(f.user, f.b, lifecycleRules); code != http.StatusForbidden || reason(body) != "AccessDenied" {
		t.Errorf("put without an update policy = %d %s, want 403 AccessDenied", code, body)
	}
	f.allowUpdate(t, "false")
	if code, body := f.putLifecycle(f.user, f.b, lifecycleRules); code != http.StatusForbidden || reason(body) != "AccessDenied" {
		t.Errorf("put failing the check = %d %s, want 403 AccessDenied", code, body)
	}
	if r := f.lifecycleRow(t, f.b); r.Config != nil || r.Generation != nil || !r.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("stored = %+v, want = %+v", r, before)
	}
}

// source: src/test/bucket-lifecycle-rest.test.ts:505
func TestLifecycleRESTWithCheck(t *testing.T) {
	t.Run("PUT", func(t *testing.T) {
		f := newLifecycleRLS(t)
		f.allowSelect(t)
		policy := f.allowUpdate(t, "lifecycle_configuration IS NULL")
		if code, body := f.putLifecycle(f.user, f.b, lifecycleRules); code != http.StatusForbidden || reason(body) != "AccessDenied" {
			t.Errorf("put = %d %s, want 403 AccessDenied", code, body)
		}
		if r := f.lifecycleRow(t, f.b); r.Config != nil {
			t.Errorf("stored = %+v, want none", r)
		}
		if _, err := f.db.Exec(t.Context(), `ALTER POLICY `+policy+` ON storage.buckets WITH CHECK (lifecycle_configuration IS NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		if code, body := f.putLifecycle(f.user, f.b, lifecycleRules); code != http.StatusOK {
			t.Errorf("allowed put = %d %s", code, body)
		}
		if r := f.lifecycleRow(t, f.b); r.Config == nil || r.Generation == nil {
			t.Errorf("stored = %+v, want the policy", r)
		}
	})
	t.Run("DELETE", func(t *testing.T) {
		f := newLifecycleRLS(t)
		f.seed(t)
		f.allowSelect(t)
		f.allowUpdate(t, "lifecycle_configuration IS NULL")
		if resp, body := f.user.do(http.MethodDelete, "/v1/buckets/"+f.b+"/lifecycle", nil, nil); resp.StatusCode != http.StatusOK {
			t.Errorf("delete = %d %s", resp.StatusCode, body)
		}
		if r := f.lifecycleRow(t, f.b); r.Config != nil || r.Generation != nil {
			t.Errorf("stored = %+v, want none", r)
		}
	})
}

// source: src/test/bucket-lifecycle-rest.test.ts:568
func TestLifecycleRESTUnchangedPut(t *testing.T) {
	f := newLifecycleRLS(t)
	initial := f.seed(t)
	f.allowSelect(t)
	policy := f.allowUpdate(t, "lifecycle_configuration = '"+*initial.Config+"'::jsonb AND lifecycle_configuration_generation = '"+*initial.Generation+"'::uuid")
	reordered := []map[string]any{lifecycleRules[1], lifecycleRules[0]}
	for _, rules := range [][]map[string]any{lifecycleRules, reordered} {
		if code, body := f.putLifecycle(f.user, f.b, rules); code != http.StatusOK {
			t.Errorf("put = %d %s", code, body)
		}
		if r := f.lifecycleRow(t, f.b); *r.Config != *initial.Config || *r.Generation != *initial.Generation || !r.UpdatedAt.Equal(initial.UpdatedAt) {
			t.Errorf("stored = %+v, want = %+v", r, initial)
		}
	}
	if _, err := f.db.Exec(t.Context(), `ALTER POLICY `+policy+` ON storage.buckets WITH CHECK (false)`); err != nil {
		t.Fatal(err)
	}
	for _, rules := range [][]map[string]any{lifecycleRules, reordered} {
		if code, body := f.putLifecycle(f.user, f.b, rules); code != http.StatusForbidden || reason(body) != "AccessDenied" {
			t.Errorf("denied put = %d %s, want 403 AccessDenied", code, body)
		}
		if r := f.lifecycleRow(t, f.b); *r.Generation != *initial.Generation || !r.UpdatedAt.Equal(initial.UpdatedAt) {
			t.Errorf("stored = %+v, want = %+v", r, initial)
		}
	}
}

// source: src/test/bucket-lifecycle-rest.test.ts:627
func TestLifecycleRESTNonStandardBucket(t *testing.T) {
	f := newS3Fix(t)
	for _, typ := range []string{"ANALYTICS", "VECTOR"} {
		t.Run(typ, func(t *testing.T) {
			b := f.bucket(t, "rest-lifecycle-"+strings.ToLower(typ), false)
			if _, err := f.db.Exec(t.Context(), `UPDATE storage.buckets SET type = $2 WHERE id = $1`, b, typ); err != nil {
				t.Fatal(err)
			}
			code, body := f.putLifecycle(f.svc, b, lifecycleRules)
			if code != http.StatusBadRequest || reason(body) != "InvalidRequest" || message(body) != "Versioning and lifecycle are only supported for Standard buckets" {
				t.Errorf("put = %d %s", code, body)
			}
			if resp, body := f.svc.do(http.MethodGet, "/v1/buckets/"+b+"/lifecycle", nil, nil); resp.StatusCode != http.StatusBadRequest || reason(body) != "InvalidRequest" {
				t.Errorf("get = %d %s, want 400 InvalidRequest", resp.StatusCode, body)
			}
		})
	}
}

// source: src/test/bucket-lifecycle-configuration.test.ts:316, :364, :575, :613
func TestLifecycleSchema(t *testing.T) {
	f := newS3Fix(t)
	ctx := t.Context()
	policy := `{"rules":[{"id":"expire-history","status":"Enabled","noncurrentDays":30}]}`
	b := f.bucket(t, "lifecycle-schema", false)
	if r := f.lifecycleRow(t, b); r.Config != nil || r.Generation != nil {
		t.Errorf("new bucket lifecycle = %+v, want none", r)
	}

	// The table owner bypasses policies but not the checks.
	for _, tc := range []struct {
		name, typ, config string
		gen               any
		constraint        string
	}{
		{"missing generation", "STANDARD", policy, nil, "buckets_lifecycle_pair"},
		{"no rules", "STANDARD", `{"rules":[]}`, uuid.NewString(), "buckets_lifecycle_shape"},
		{"rules not an array", "STANDARD", `{"rules":{}}`, uuid.NewString(), "buckets_lifecycle_shape"},
		{"analytics bucket", "ANALYTICS", policy, uuid.NewString(), "buckets_lifecycle_standard"},
	} {
		_, err := f.db.Exec(ctx, `INSERT INTO storage.buckets (id, name, type, lifecycle_configuration, lifecycle_configuration_generation)
			VALUES ($1, $1, $2, $3::jsonb, $4::uuid)`, "invalid-"+uid(), tc.typ, tc.config, tc.gen)
		if e, ok := errors.AsType[*pgconn.PgError](err); !ok || e.Code != "23514" || e.ConstraintName != tc.constraint {
			t.Errorf("%s: insert = %v, want check %s", tc.name, err, tc.constraint)
		}
	}

	// Other roles may not write the lifecycle columns directly.
	asRole := func(t *testing.T, role, query string, args ...any) error {
		t.Helper()
		tx, err := f.db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, q := range []string{
			`CREATE POLICY lifecycle_insert ON storage.buckets FOR INSERT TO ` + role + ` WITH CHECK (true)`,
			`CREATE POLICY lifecycle_select ON storage.buckets FOR SELECT TO ` + role + ` USING (true)`,
			`CREATE POLICY lifecycle_update ON storage.buckets FOR UPDATE TO ` + role + ` USING (true) WITH CHECK (true)`,
			`SET LOCAL ROLE ` + role,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		_, err = tx.Exec(ctx, query, args...)
		return err
	}
	for _, role := range []string{"anon", "authenticated"} {
		t.Run(role, func(t *testing.T) {
			if err := asRole(t, role, `INSERT INTO storage.buckets (id, name) VALUES ($1, $1)`, "plain-"+uid()); err != nil {
				t.Errorf("insert without a lifecycle = %v", err)
			}
			err := asRole(t, role, `INSERT INTO storage.buckets (id, name, lifecycle_configuration, lifecycle_configuration_generation)
				VALUES ($1, $1, $2::jsonb, $3::uuid)`, "protected-"+uid(), policy, uuid.NewString())
			if e, ok := errors.AsType[*pgconn.PgError](err); !ok || e.Code != "PST01" {
				t.Errorf("insert with a lifecycle = %v, want PST01", err)
			}
			err = asRole(t, role, `UPDATE storage.buckets SET lifecycle_configuration = $2::jsonb, lifecycle_configuration_generation = $3::uuid
				WHERE id = $1`, b, policy, uuid.NewString())
			if e, ok := errors.AsType[*pgconn.PgError](err); !ok || e.Code != "PST01" {
				t.Errorf("update of the lifecycle = %v, want PST01", err)
			}
		})
	}

	// source: src/test/bucket-lifecycle-configuration.test.ts:655
	for _, typ := range []string{"ANALYTICS", "VECTOR"} {
		nb := f.bucket(t, "lifecycle-"+strings.ToLower(typ), false)
		if _, err := f.db.Exec(ctx, `UPDATE storage.buckets SET type = $2 WHERE id = $1`, nb, typ); err != nil {
			t.Fatal(err)
		}
		if resp, body := f.svc.do(http.MethodDelete, "/v1/buckets/"+nb+"/lifecycle", nil, nil); resp.StatusCode != http.StatusBadRequest || reason(body) != "InvalidRequest" {
			t.Errorf("%s delete = %d %s, want 400 InvalidRequest", typ, resp.StatusCode, body)
		}
	}
}

// source: src/test/bucket-lifecycle.test.ts:86, :101, :120
func TestLifecycleScheduling(t *testing.T) {
	f := newS3Fix(t)
	ctx := t.Context()
	due := func(t *testing.T, b string) *bool {
		t.Helper()
		var d *bool
		err := f.db.QueryRow(ctx, `SELECT next_run_at <= clock_timestamp() FROM storage.bucket_lifecycle_states WHERE bucket_id = $1`, b).Scan(&d)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		if d == nil {
			d = new(bool)
		}
		return d
	}

	// A policy on a bucket without versioning stays dormant, until
	// versioning is enabled.
	b := f.bucket(t, "lifecycle-dormant", false)
	if code, body := f.putLifecycle(f.svc, b, lifecycleRules); code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	if d := due(t, b); d != nil && *d {
		t.Errorf("state of a bucket without versioning is due")
	}
	gen := *f.lifecycleRow(t, b).Generation
	f.setVersioning(t, b, "VERSIONING_ENABLED")
	if d := due(t, b); d == nil || !*d {
		t.Errorf("state after enabling versioning = %v, want due", d)
	}
	if code, body := f.putLifecycle(f.svc, b, lifecycleRules); code != http.StatusOK || *f.lifecycleRow(t, b).Generation != gen {
		t.Errorf("retried put = %d %s, rotated generation", code, body)
	}
	if d := due(t, b); d == nil || !*d {
		t.Errorf("state after a retried put = %v, want due", d)
	}

	// Lifecycle state goes with its bucket.
	for _, status := range []string{"VERSIONING_DISABLED", "VERSIONING_ENABLED"} {
		nb := f.bucket(t, "lifecycle-delete", false)
		if status != "VERSIONING_DISABLED" {
			f.setVersioning(t, nb, status)
		}
		if code, body := f.putLifecycle(f.svc, nb, lifecycleRules); code != http.StatusOK {
			t.Fatalf("put = %d %s", code, body)
		}
		if resp, body := f.svc.do(http.MethodDelete, "/v1/buckets/"+nb, nil, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("delete bucket = %d %s", resp.StatusCode, body)
		}
		var n int
		if err := f.db.QueryRow(ctx, `SELECT count(*) FROM storage.bucket_lifecycle_states WHERE bucket_id = $1`, nb).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: states left = %d, %v", status, n, err)
		}
	}
}
