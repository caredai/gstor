package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// source: src/test/object-delete-commit.test.ts:117
func TestDeleteCommitFailure(t *testing.T) {
	f := newS3Fix(t)
	ctx := t.Context()
	for _, tc := range []struct{ mode, status string }{
		{"single", "DISABLED"},
		{"bulk", "DISABLED"},
		{"single", "SUSPENDED"},
		{"bulk", "SUSPENDED"},
		{"single", "ENABLED"},
		{"bulk", "ENABLED"},
	} {
		t.Run(tc.mode+"/"+tc.status, func(t *testing.T) {
			b := f.bucket(t, "delete-commit", false)
			if tc.status != "DISABLED" {
				f.setVersioning(t, b, "VERSIONING_ENABLED")
			}
			var kept string
			if tc.status == "ENABLED" {
				f.put(t, b, "key.txt", "retained version")
				kept = f.current(t, b, "key.txt")
			}
			if tc.status == "SUSPENDED" {
				f.setVersioning(t, b, "VERSIONING_SUSPENDED")
			}
			f.put(t, b, "key.txt", "keep these bytes")
			version := f.current(t, b, "key.txt")
			f.jobKinds(t, b) // drop the upload's jobs

			fn := "test_delete_commit_failure_" + strings.ReplaceAll(uid(), "-", "")
			for _, q := range []string{
				`CREATE FUNCTION public.` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF OLD.bucket_id = TG_ARGV[0] THEN
						RAISE EXCEPTION 'delete cleanup commit failure';
					END IF;
					RETURN NULL;
				END $$`,
				`CREATE CONSTRAINT TRIGGER ` + fn + ` AFTER DELETE OR UPDATE ON storage.objects
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.` + fn + `('` + b + `')`,
			} {
				if _, err := f.db.Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				if _, err := f.db.Exec(context.Background(), `DROP TRIGGER `+fn+` ON storage.objects; DROP FUNCTION public.`+fn+`()`); err != nil {
					t.Error(err)
				}
			})

			target := ""
			if tc.status == "ENABLED" {
				target = version
			}
			// gstor deletes one object through S3; the REST API deletes in bulk.
			if tc.mode == "single" {
				in := &s3.DeleteObjectInput{Bucket: aws.String(b), Key: aws.String("key.txt")}
				if target != "" {
					in.VersionId = aws.String(target)
				}
				if _, err := f.c.DeleteObject(ctx, in); err == nil {
					t.Error("delete succeeded, want an error")
				}
			} else {
				payload, _ := json.Marshal(map[string]any{"objects": []map[string]any{{"name": "key.txt", "version": target}}})
				resp, body := f.svc.do(http.MethodPost, "/v1/buckets/"+b+"/objects:delete", strings.NewReader(string(payload)), map[string]string{"Content-Type": "application/json"})
				if resp.StatusCode < 500 {
					t.Errorf("delete = %d %s, want a server error", resp.StatusCode, body)
				}
			}

			if got := f.current(t, b, "key.txt"); got != version {
				t.Errorf("current version = %q, want = %q", got, version)
			}
			if got := f.read(t, b, "key.txt"); got != "keep these bytes" {
				t.Errorf("current bytes = %q", got)
			}
			if kept != "" {
				if resp, got := f.svc.do(http.MethodGet, "/v1/objects/"+b+"/key.txt?version="+kept, nil, nil); resp.StatusCode != http.StatusOK || got != "retained version" {
					t.Errorf("retained version = %d %q", resp.StatusCode, got)
				}
			}
			if kinds := f.jobKinds(t, b); len(kinds) != 0 {
				t.Errorf("jobs = %v, want none", kinds)
			}
		})
	}
}

// source: src/test/object-delete-commit.test.ts:167
func TestDeleteSparesReplacement(t *testing.T) {
	f := newS3Fix(t)
	b := f.bucket(t, "delete-replace", false)
	f.put(t, b, "key.txt", "original")
	original := f.current(t, b, "key.txt")
	f.jobKinds(t, b)
	if _, err := f.c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(b), Key: aws.String("key.txt")}); err != nil {
		t.Fatal(err)
	}
	// The row is gone once the delete answers; its bytes go later, by
	// version, so a replacement uploaded meanwhile keeps its own.
	f.put(t, b, "key.txt", "replacement bytes")
	replacement := f.current(t, b, "key.txt")
	if replacement == original {
		t.Fatalf("replacement reused version %s", original)
	}
	deletes := f.deleteJobs(t, b)
	if !slices.Contains(deletes, "key.txt@"+original) || slices.Contains(deletes, "key.txt@"+replacement) {
		t.Errorf("byte deletions = %v, want %s and not %s", deletes, original, replacement)
	}
	if got := f.read(t, b, "key.txt"); got != "replacement bytes" {
		t.Errorf("bytes = %q", got)
	}
}
