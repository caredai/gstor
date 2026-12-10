package app_test

// Ports of src/test/rls.test.ts and its spec src/test/rls_tests.yaml: each
// case creates the named policies, runs operations as an authenticated user
// and checks their outcome. Upstream answers most errors with 400 and the
// real status in the body; gstor answers with the real status, so the
// expectations here are those statuses.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
)

// rlsPolicy is a policy of the spec; {{uid}} stands for the user's ID and
// {{sub}} for the request's subject, which upstream reads with Supabase
// Auth's auth.uid().
type rlsPolicy struct {
	table, permission, content string
}

var rlsPolicies = map[string]rlsPolicy{
	"read_only_all_buckets":      {"storage.buckets", "select", "USING(owner_id = '{{uid}}')"},
	"read_only_all_objects":      {"storage.objects", "select", "USING(owner_id = '{{uid}}')"},
	"insert_only_all_objects":    {"storage.objects", "insert", "WITH CHECK({{sub}} = '{{uid}}')"},
	"insert_only_all_buckets":    {"storage.buckets", "insert", "WITH CHECK({{sub}} = '{{uid}}')"},
	"update_only_all_objects":    {"storage.objects", "update", "USING(owner_id = '{{uid}}')"},
	"update_only_all_buckets":    {"storage.buckets", "update", "USING(owner_id = '{{uid}}')"},
	"delete_only_all_buckets":    {"storage.buckets", "delete", "USING(owner_id = '{{uid}}')"},
	"delete_only_all_objects":    {"storage.objects", "delete", "USING(owner_id = '{{uid}}')"},
	"insert_with_metadata_check": {"storage.objects", "insert", "WITH CHECK(user_metadata->>'department' = 'engineering')"},
	"insert_only_images":         {"storage.objects", "insert", "WITH CHECK(metadata->>'mimetype' LIKE 'image/%')"},
	"insert_max_size_limit":      {"storage.objects", "insert", "WITH CHECK((metadata->>'contentLength')::int <= 100000)"},
	"read_only_list_objects": {
		"storage.objects", "select",
		"USING(storage.allow_only_operation('object.list') AND owner_id = '{{uid}}')",
	},
	"read_list_or_get_objects": {
		"storage.objects", "select",
		"USING(storage.allow_any_operation(ARRAY['object.list', 'storage.object.get_authenticated']) AND owner_id = '{{uid}}')",
	},
}

// rlsAssert is one operation of a case. Bucket creates a bucket owned by the
// user for this operation only; UseBucket uses one created earlier. Object
// names persist to later operations, as upstream's do.
type rlsAssert struct {
	op        string
	service   bool
	bucket    string
	useBucket string
	object    string
	dest      string
	policies  []string
	meta      map[string]any
	mime      string
	size      int
	copyMeta  *bool
	want      int
	err       string
}

type rlsCase struct {
	name     string
	policies []string
	noBucket bool
	asserts  []rlsAssert
}

const rlsViolation = "new row violates row-level security policy"

func ptr[T any](v T) *T { return &v }

var rlsCases = []rlsCase{
	{
		name: "Will only able to read objects", policies: []string{"read_only_all_objects"},
		asserts: []rlsAssert{
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
			{op: "bucket.update", want: 404, err: "Bucket not found"},
			{op: "bucket.get", want: 404, err: "Bucket not found"},
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.get", want: 200},
			{op: "object.delete", want: 403, err: "Access denied"},
			{op: "upload", bucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.copy", useBucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", want: 403},
			// Without an update policy the source row cannot be locked.
			{op: "object.move", useBucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", want: 404},
		},
	},
	{
		name: "Will only able to read buckets", policies: []string{"read_only_all_buckets"},
		asserts: []rlsAssert{
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
			{op: "bucket.update", want: 404, err: "Bucket not found"},
			{op: "bucket.get", want: 200},
			{op: "bucket.list", want: 200},
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.get", want: 404},
			{op: "object.delete", want: 403},
		},
	},
	{
		name: "Will not empty a bucket without service role",
		policies: []string{
			"read_only_all_buckets", "read_only_all_objects",
			"update_only_all_buckets", "delete_only_all_objects",
		},
		asserts: []rlsAssert{
			{op: "object.seed", want: 200},
			{op: "bucket.empty", want: 403},
		},
	},
	{
		name: "Will empty a bucket with service role",
		asserts: []rlsAssert{
			{op: "object.seed", want: 200},
			{op: "bucket.empty", service: true, want: 200},
		},
	},
	{
		name: "Will only able to insert objects when authenticated", policies: []string{"insert_only_all_objects"},
		asserts: []rlsAssert{
			{op: "bucket.create", want: 403},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
			{op: "bucket.update", want: 404, err: "Bucket not found"},
			{op: "upload", want: 200},
			{op: "upload.upsert", want: 403},
			{op: "object.get", want: 404},
			{op: "object.delete", want: 403},
		},
	},
	{
		name: "Will only able to create buckets when authenticated", policies: []string{"insert_only_all_buckets"}, noBucket: true,
		asserts: []rlsAssert{
			{op: "bucket.create", want: 200},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
			{op: "bucket.update", want: 404, err: "Bucket not found"},
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.get", want: 404},
			{op: "object.delete", want: 403},
			{op: "upload", bucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", policies: []string{"insert_only_all_objects"}, want: 200},
			// The source is not visible.
			{op: "object.copy", useBucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", want: 404},
			{op: "object.move", useBucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", want: 404},
		},
	},
	{
		name: "Will only able to update buckets when authenticated", policies: []string{"update_only_all_buckets", "read_only_all_buckets"},
		asserts: []rlsAssert{
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.get", want: 404, err: "Object not found"},
			{op: "object.delete", want: 403, err: "Access denied"},
			{op: "bucket.update", want: 200},
			{op: "bucket.get", want: 200},
		},
	},
	{
		name:     "Will only able to update objects when authenticated",
		policies: []string{"insert_only_all_objects", "update_only_all_objects", "read_only_all_objects"},
		asserts: []rlsAssert{
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
			{op: "upload", bucket: "bucket_{{runId}}", object: "to_upsert.txt", want: 200},
			{op: "upload.upsert", object: "to_upsert.txt", want: 200},
			{op: "object.get", want: 200},
			{op: "object.delete", want: 403, err: "Access denied"},
			{op: "bucket.update", want: 404},
			{op: "bucket.get", want: 404},
		},
	},
	{
		name: "Will only able to delete buckets when authenticated", policies: []string{"delete_only_all_buckets", "read_only_all_buckets"},
		asserts: []rlsAssert{
			{op: "bucket.get", want: 200},
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.get", want: 404, err: "Object not found"},
			{op: "object.delete", want: 403, err: "Access denied"},
			{op: "object.delete", service: true, want: 200},
			{op: "bucket.delete", want: 200},
		},
	},
	{
		name: "Will only able to delete objects when authenticated", policies: []string{"delete_only_all_objects", "read_only_all_objects"},
		asserts: []rlsAssert{
			{op: "bucket.get", want: 404, err: "Bucket not found"},
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "upload", bucket: "bucket_delete_test_{{runId}}", object: "object_{{runId}}", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.delete", useBucket: "bucket_delete_test_{{runId}}", object: "object_{{runId}}", want: 200},
			{op: "object.get", useBucket: "bucket_delete_test_{{runId}}", object: "object_{{runId}}", want: 404, err: "Object not found"},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
		},
	},
	{
		name: "Will only able to move objects when authenticated", policies: []string{"read_only_all_objects", "update_only_all_objects"},
		asserts: []rlsAssert{
			{op: "bucket.get", want: 404, err: "Bucket not found"},
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.upsert", want: 403},
			{op: "upload", bucket: "bucket_to_move_{{runId}}", object: "object_to_move_{{runId}}.txt", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.move", useBucket: "bucket_to_move_{{runId}}", object: "object_to_move_{{runId}}.txt", want: 200},
			{op: "object.delete", want: 403},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
		},
	},
	{
		name: "Will only able to copy owned objects when authenticated", policies: []string{"read_only_all_objects", "insert_only_all_objects"},
		asserts: []rlsAssert{
			{op: "bucket.get", want: 404, err: "Bucket not found"},
			{op: "bucket.create", want: 403, err: rlsViolation},
			{op: "upload", bucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", want: 200},
			{op: "upload.upsert", useBucket: "bucket_{{runId}}", object: "object_{{runId}}.txt", want: 403},
			{op: "upload", bucket: "bucket_to_copy_{{runId}}", object: "object_to_copy_{{runId}}.txt", want: 200},
			{op: "object.copy", useBucket: "bucket_to_copy_{{runId}}", object: "object_to_copy_{{runId}}.txt", want: 200},
			{op: "object.delete", want: 403},
			{op: "bucket.delete", want: 404, err: "Bucket not found"},
		},
	},
	{
		name: "Will only upload files with correct user metadata", policies: []string{"insert_with_metadata_check", "read_only_all_objects"},
		asserts: []rlsAssert{
			{op: "upload", object: "test_file.jpg", meta: map[string]any{"department": "engineering"}, want: 200},
			{op: "upload", want: 403, err: rlsViolation},
			{op: "upload.tus", object: "test_file_tus.jpg", meta: map[string]any{"department": "engineering"}, want: 200},
			{op: "upload.tus", want: 403, err: rlsViolation},
			{op: "upload", object: "source_copy_meta.jpg", meta: map[string]any{"department": "engineering"}, want: 200},
			{op: "object.copy", object: "source_copy_meta.jpg", dest: "copied_source_copy_meta_1.jpg", copyMeta: ptr(true), want: 200},
			{op: "object.copy", object: "source_copy_meta.jpg", dest: "copied_source_copy_meta_2.jpg", copyMeta: ptr(false), meta: map[string]any{"department": "engineering"}, want: 200},
			{op: "object.copy", object: "source_copy_meta.jpg", dest: "copied_source_copy_meta_3.jpg", copyMeta: ptr(false), meta: map[string]any{"department": "marketing"}, want: 403, err: rlsViolation},
			{op: "upload.signed", object: "signed_file.jpg", meta: map[string]any{"department": "engineering"}, want: 200},
			{op: "upload.signed", object: "signed_file_no_meta.jpg", want: 403, err: rlsViolation},
			{op: "upload.s3.multipart", object: "s3_multi_file.jpg", meta: map[string]any{"department": "engineering"}, want: 200},
			{op: "upload.s3.multipart", object: "s3_multi_file_no_meta.jpg", want: 403},
		},
	},
	{
		name: "Will only upload image files based on mimetype", policies: []string{"insert_only_images"},
		asserts: []rlsAssert{
			{op: "upload", object: "test_image.jpg", mime: "image/jpeg", want: 200},
			{op: "upload", object: "test_file.txt", mime: "text/plain", want: 403, err: rlsViolation},
			{op: "upload.tus", object: "test_image_tus.jpg", mime: "image/jpeg", want: 200},
			{op: "upload.tus", object: "test_file_tus.txt", mime: "text/plain", want: 403, err: rlsViolation},
		},
	},
	{
		name: "Will only upload files under size limit based on contentLength", policies: []string{"insert_max_size_limit"},
		asserts: []rlsAssert{
			{op: "upload", object: "small_file.jpg", want: 200},
			{op: "upload", object: "large_file.jpg", size: 200000, want: 403, err: rlsViolation},
			{op: "upload.tus", object: "small_file_tus.jpg", want: 200},
			{op: "upload.tus", object: "large_file_tus.jpg", size: 200000, want: 403, err: rlsViolation},
		},
	},
	{
		name: "Operation helper list-only policies only allow object listing", policies: []string{"read_only_list_objects"},
		asserts: []rlsAssert{
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.list", want: 200},
			{op: "object.get", want: 404, err: "Object not found"},
			{op: "object.delete", want: 403, err: "Access denied"},
		},
	},
	{
		name: "Operation helper any-of policies allow both list and get", policies: []string{"read_list_or_get_objects"},
		asserts: []rlsAssert{
			{op: "upload", policies: []string{"insert_only_all_objects"}, want: 200},
			{op: "object.list", want: 200},
			{op: "object.get", want: 200},
			{op: "object.delete", want: 403, err: "Access denied"},
		},
	},
}

// rlsRun is the state of one case.
type rlsRun struct {
	f     *s3fix
	uid   string
	runID string
	user  *client
}

// render replaces the spec's template variables.
func (r *rlsRun) render(s string) string {
	return strings.NewReplacer("{{uid}}", r.uid, "{{runId}}", r.runID,
		"{{sub}}", "current_setting('request.jwt.claim.sub', true)").Replace(s)
}

// createPolicies creates the named policies and returns a function that drops
// them.
func (r *rlsRun) createPolicies(t *testing.T, names []string) func() {
	t.Helper()
	var drops []string
	for _, n := range names {
		p, ok := rlsPolicies[n]
		if !ok {
			t.Fatalf("policy %s not found", n)
		}
		name := n + "_" + p.permission
		if _, err := r.f.db.Exec(t.Context(), fmt.Sprintf(`CREATE POLICY %q ON %s AS PERMISSIVE FOR %s TO authenticated %s`,
			name, p.table, p.permission, r.render(p.content))); err != nil {
			t.Fatalf("create policy %s: %v", name, err)
		}
		drops = append(drops, fmt.Sprintf(`DROP POLICY IF EXISTS %q ON %s`, name, p.table))
	}
	return func() {
		for _, d := range drops {
			if _, err := r.f.db.Exec(context.Background(), d); err != nil {
				t.Errorf("%s: %v", d, err)
			}
		}
	}
}

// createBucket creates a private bucket owned by the user.
func (r *rlsRun) createBucket(t *testing.T, id string) {
	t.Helper()
	if code := r.f.svc.json(http.MethodPost, "/v1/buckets", map[string]any{"id": id}, nil); code != http.StatusOK {
		t.Fatalf("create bucket %s = %d", id, code)
	}
	if _, err := r.f.db.Exec(t.Context(), `UPDATE storage.buckets SET owner_id = $1 WHERE id = $2`, r.uid, id); err != nil {
		t.Fatal(err)
	}
}

// rlsFile stands for upstream's sadcat.jpg.
var rlsFile = bytes.Repeat([]byte("sadcat"), 1000)

// message returns the message of an error body.
func message(body string) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &e) != nil {
		return strings.TrimSpace(body)
	}
	return e.Message
}

// run performs a's operation and returns its status and error message.
func (r *rlsRun) run(t *testing.T, a rlsAssert, bucket, object string) (int, string) {
	t.Helper()
	c := r.user
	if a.service {
		c = r.f.svc
	}
	file := rlsFile
	if a.size > 0 {
		file = bytes.Repeat([]byte{'x'}, a.size)
	}
	metaJSON := func() string {
		b, _ := json.Marshal(a.meta)
		return string(b)
	}
	jsonOp := func(method, path string, in any) (int, string) {
		var body []byte
		if in != nil {
			body, _ = json.Marshal(in)
		}
		resp, out := c.do(method, path, bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
		return resp.StatusCode, message(out)
	}
	switch a.op {
	case "upload", "upload.upsert":
		fields := map[string]string{}
		if a.meta != nil {
			fields["metadata"] = metaJSON()
		}
		if a.mime != "" {
			fields["contentType"] = a.mime
		}
		body, ct := multipartForm(t, file, fields)
		h := map[string]string{"Content-Type": ct}
		if a.op == "upload.upsert" {
			h["X-Upsert"] = "true"
		}
		resp, out := c.do(http.MethodPost, "/v1/objects/"+bucket+"/"+object, body, h)
		return resp.StatusCode, message(out)
	case "upload.tus":
		mime := a.mime
		if mime == "" {
			mime = "application/octet-stream"
		}
		md := tusMeta(bucket, object) + ",contentType " + b64(mime) + ",cacheControl " + b64("3600")
		if a.meta != nil {
			md += ",metadata " + b64(metaJSON())
		}
		resp := tusDo(t, http.MethodPost, r.f.base+"/upload/resumable", c.token, nil, map[string]string{
			"Upload-Length": strconv.Itoa(len(file)), "Upload-Metadata": md,
		})
		if resp.StatusCode != http.StatusCreated {
			return resp.StatusCode, strings.TrimSpace(text(resp))
		}
		resp = tusDo(t, http.MethodPatch, resp.Header.Get("Location"), c.token, file, map[string]string{
			"Upload-Offset": "0", "Content-Type": "application/offset+octet-stream",
		})
		if resp.StatusCode != http.StatusNoContent {
			return resp.StatusCode, strings.TrimSpace(text(resp))
		}
		return http.StatusOK, ""
	case "upload.signed":
		in := map[string]any{"name": object}
		if a.meta != nil {
			in["user_metadata"] = a.meta
		}
		return jsonOp(http.MethodPost, "/v1/buckets/"+bucket+"/objects:sign_upload", in)
	case "upload.s3.multipart":
		return r.s3Multipart(t, bucket, object, a.meta)
	case "bucket.list":
		return jsonOp(http.MethodGet, "/v1/buckets", nil)
	case "bucket.get":
		return jsonOp(http.MethodGet, "/v1/buckets/"+bucket, nil)
	case "bucket.create":
		return jsonOp(http.MethodPost, "/v1/buckets", map[string]any{"id": bucket})
	case "bucket.empty":
		return jsonOp(http.MethodPost, "/v1/buckets/"+bucket+":empty", nil)
	case "bucket.update":
		return jsonOp(http.MethodPatch, "/v1/buckets/"+bucket+"?update_mask=public", map[string]any{"public": true})
	case "bucket.delete":
		return jsonOp(http.MethodDelete, "/v1/buckets/"+bucket, nil)
	case "object.delete":
		// gstor deletes through the delete-many RPC, which skips objects
		// the caller cannot delete; upstream's single delete answers those
		// with Access denied.
		var out struct {
			Objects []json.RawMessage `json:"objects"`
		}
		code := c.json(http.MethodPost, "/v1/buckets/"+bucket+"/objects:delete", map[string]any{"objects": []map[string]any{{"name": object}}}, &out)
		if code == http.StatusOK && len(out.Objects) == 0 {
			return http.StatusForbidden, "Access denied"
		}
		return code, ""
	case "object.get":
		resp, out := c.do(http.MethodGet, "/v1/objects/"+bucket+"/"+object, nil, nil)
		return resp.StatusCode, message(out)
	case "object.list":
		return jsonOp(http.MethodGet, "/v1/buckets/"+bucket+"/objects", nil)
	case "object.seed":
		if _, err := r.f.db.Exec(t.Context(), `INSERT INTO storage.objects (bucket_id, name, version, owner_id, metadata)
			VALUES ($1, $2, $3, $4, '{"size": 1}')`, bucket, object, uuid.NewString(), r.uid); err != nil {
			t.Fatal(err)
		}
		return http.StatusOK, ""
	case "object.move":
		return jsonOp(http.MethodPost, "/v1/buckets/"+bucket+"/objects:move", map[string]any{"name": object, "destination_name": "moved_" + object})
	case "object.copy":
		dest := a.dest
		if dest == "" {
			dest = "copied_" + object
		}
		in := map[string]any{"name": object, "destination_name": dest, "copy_metadata": a.copyMeta == nil || *a.copyMeta}
		if a.meta != nil {
			in["user_metadata"] = a.meta
		}
		return jsonOp(http.MethodPost, "/v1/buckets/"+bucket+"/objects:copy", in)
	}
	t.Fatalf("operation %s not supported", a.op)
	return 0, ""
}

// s3Multipart uploads object in one part through the S3 protocol with the
// user's session.
func (r *rlsRun) s3Multipart(t *testing.T, bucket, object string, meta map[string]any) (int, string) {
	t.Helper()
	s3c := newS3(r.f.base, r.f.tenant, r.f.tenant, r.user.token)
	in := &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(object), ContentType: aws.String("image/jpg")}
	if meta != nil {
		in.Metadata = map[string]string{}
		for k, v := range meta {
			in.Metadata[k] = fmt.Sprint(v)
		}
	}
	fail := func(err error) (int, string) {
		var re interface{ HTTPStatusCode() int }
		var ae smithy.APIError
		if !errors.As(err, &re) {
			t.Fatal(err)
		}
		msg := ""
		if errors.As(err, &ae) {
			msg = ae.ErrorMessage()
		}
		return re.HTTPStatusCode(), msg
	}
	created, err := s3c.CreateMultipartUpload(t.Context(), in)
	if err != nil {
		return fail(err)
	}
	data := make([]byte, 5*1024)
	part, err := s3c.UploadPart(t.Context(), &s3.UploadPartInput{
		Bucket: aws.String(bucket), Key: aws.String(object), UploadId: created.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data))),
	})
	if err != nil {
		return fail(err)
	}
	if _, err := s3c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(bucket), Key: aws.String(object), UploadId: created.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}},
	}); err != nil {
		return fail(err)
	}
	return http.StatusOK, ""
}

// source: src/test/rls.test.ts:178
func TestRLSPolicies(t *testing.T) {
	for _, tc := range rlsCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newS3Fix(t)
			r := &rlsRun{f: f, uid: uuid.NewString(), runID: uid()}
			r.user = &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "authenticated", "sub": r.uid})}
			t.Cleanup(r.createPolicies(t, tc.policies))
			original := "b-" + uid()
			if !tc.noBucket {
				r.createBucket(t, original)
			}
			object := uuid.NewString()
			for i, a := range tc.asserts {
				bucket := original
				if a.bucket != "" {
					bucket = r.render(a.bucket)
					r.createBucket(t, bucket)
				}
				if a.useBucket != "" {
					bucket = r.render(a.useBucket)
				}
				if a.object != "" {
					object = r.render(a.object)
				}
				drop := r.createPolicies(t, a.policies)
				code, msg := r.run(t, a, bucket, object)
				drop()
				if code != a.want {
					t.Errorf("#%d %s (role service = %v) = %d %q, want = %d", i, a.op, a.service, code, msg, a.want)
				} else if a.err != "" && msg != a.err {
					t.Errorf("#%d %s message = %q, want = %q", i, a.op, msg, a.err)
				}
			}
		})
	}
}
