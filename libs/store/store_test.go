package store_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store"
	"github.com/caredai/gstor/libs/store/pgtest"
)

var srv *pgtest.Server

func TestMain(m *testing.M) {
	os.Exit(pgtest.Main(m, func(s *pgtest.Server) { srv = s }))
}

// env is a migrated tenant database with the test policies.
type env struct {
	pool *pgxpool.Pool
	db   *store.DB
}

// policies let authenticated users read every bucket and own their
// objects; user u1 may also update bucket "owned".
const policies = `
CREATE POLICY read_buckets ON storage.buckets FOR SELECT TO authenticated USING (true);
CREATE POLICY update_owned ON storage.buckets FOR UPDATE TO authenticated
	USING (id = 'owned' AND current_setting('request.jwt.claim.sub', true) = 'u1');
CREATE POLICY own_objects ON storage.objects FOR ALL TO authenticated
	USING (owner_id = current_setting('request.jwt.claim.sub', true))
	WITH CHECK (owner_id = current_setting('request.jwt.claim.sub', true));
`

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := srv.Database(t)
	if _, err := pool.Exec(t.Context(), policies); err != nil {
		t.Fatalf("create policies: %v", err)
	}
	return &env{pool: pool, db: store.New(pool, "tenant", store.Config{StatementTimeout: 10 * time.Second})}
}

var (
	service = core.Scope{Principal: core.Principal{Role: core.RoleService}}
	user1   = core.Scope{Principal: core.Principal{Role: core.RoleAuthenticated, Sub: "u1"}}
	user2   = core.Scope{Principal: core.Principal{Role: core.RoleAuthenticated, Sub: "u2"}}
)

// caller runs fn as scope's principal and returns its error.
func (e *env) caller(t *testing.T, scope core.Scope, fn func(ctx context.Context, tx core.Tx) error) error {
	t.Helper()
	return e.db.Scoped(scope).Caller(t.Context(), fn)
}

// must runs fn as the service role and fails the test on error.
func (e *env) must(t *testing.T, fn func(ctx context.Context, tx core.Tx) error) {
	t.Helper()
	if err := e.db.Scoped(service).Service(t.Context(), fn); err != nil {
		t.Fatalf("service transaction: %v", err)
	}
}

func (e *env) bucket(t *testing.T, id string, versioning core.VersioningStatus) {
	t.Helper()
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.CreateBucket(ctx, core.Bucket{ID: id, Name: id})
		if err != nil || versioning == core.VersioningDisabled {
			return err
		}
		_, _, err = tx.UpdateBucket(ctx, id, core.BucketUpdate{Versioning: &versioning})
		return err
	})
}

func write(bucket, name, owner string) core.ObjectWrite {
	return core.ObjectWrite{
		BucketID: bucket, Name: name, Version: core.NewUUID(), OwnerID: owner,
		Metadata: core.ObjectMetadata{ETag: `"e"`, Size: 1, Mimetype: "text/plain"},
	}
}

func wantCode(t *testing.T, err error, code core.Code) {
	t.Helper()
	if got := core.CodeOf(err); got != code {
		t.Fatalf("error = %v (code %q), want code %q", err, got, code)
	}
}

func TestMigrateIdempotent(t *testing.T) {
	pool := srv.Database(t)
	if err := store.Migrate(t.Context(), pool); err != nil {
		t.Fatalf("Migrate on a migrated database: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE storage.migrations SET checksum = 'x'`); err != nil {
		t.Fatal(err)
	}
	wantCode(t, store.Migrate(t.Context(), pool), core.CodeDatabaseSchemaMismatch)
}

// source: src/test/database-protection.test.ts:22, :52, :91, :111
func TestDeleteNeedsStore(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.bucket(t, "b", core.VersioningDisabled)
	if _, err := e.pool.Exec(ctx, `INSERT INTO storage.objects (bucket_id, name, version) VALUES ('b', 'o', 'v')`); err != nil {
		t.Fatal(err)
	}
	// A DELETE outside the store's transactions is refused by the
	// protect_delete trigger, unless the transaction allows it.
	for _, table := range []string{"objects", "buckets"} {
		if _, err := e.pool.Exec(ctx, `DELETE FROM storage.`+table); err == nil {
			t.Errorf("raw DELETE FROM %s succeeded, want an error", table)
		}
	}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		for _, q := range []string{
			`SELECT set_config('storage.allow_delete_query', 'true', true)`,
			`DELETE FROM storage.objects`,
			`DELETE FROM storage.buckets`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("allowed DELETE: %v", err)
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM storage.objects) + (SELECT count(*) FROM storage.buckets)`).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows left = %d, %v", n, err)
	}
}

// source: src/test/database-protection.test.ts:179, :194
func TestTablePrivileges(t *testing.T) {
	e := newEnv(t)
	privileges := []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER", "MAINTAIN"}
	want := map[string][]string{
		"buckets": {"SELECT", "INSERT", "UPDATE", "DELETE"},
		"objects": {"SELECT", "INSERT", "UPDATE", "DELETE"},
		// Multipart uploads are listed through RLS; vectors and Iceberg
		// metadata are the service's alone.
		"s3_multipart_uploads":       {"SELECT"},
		"s3_multipart_uploads_parts": {"SELECT"},
		"buckets_analytics":          nil,
		"iceberg_namespaces":         nil,
		"iceberg_tables":             nil,
		"buckets_vectors":            nil,
		"vector_indexes":             nil,
		"job_outbox":                 nil,
		"bucket_lifecycle_states":    nil,
	}
	for _, role := range []string{core.RoleAnon, core.RoleAuthenticated} {
		for table, w := range want {
			rows, err := e.pool.Query(t.Context(), `SELECT p FROM unnest($1::text[]) WITH ORDINALITY AS u(p, i)
				WHERE has_table_privilege($2, $3, p) ORDER BY i`, privileges, role, "storage."+table)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, w) {
				t.Errorf("%s on storage.%s = %v, want = %v", role, table, got, w)
			}
		}
	}
}

func TestEnqueue(t *testing.T) {
	e := newEnv(t)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		return tx.Enqueue(ctx, core.ObjectDeleteJob{}, core.PurgeCacheJob{})
	})
	// The outbox is written as the service role even from a caller
	// transaction.
	if err := e.caller(t, user1, func(ctx context.Context, tx core.Tx) error {
		return tx.Enqueue(ctx, core.PurgeCacheJob{})
	}); err != nil {
		t.Fatalf("Enqueue as caller: %v", err)
	}
	var kinds []string
	rows, err := e.pool.Query(t.Context(), `SELECT kind FROM storage.job_outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	want := []string{core.JobObjectDelete, core.JobPurgeCache, core.JobPurgeCache}
	if len(kinds) != len(want) {
		t.Fatalf("kinds = %v, want = %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds = %v, want = %v", kinds, want)
		}
	}
}

func TestRollback(t *testing.T) {
	e := newEnv(t)
	boom := errors.New("boom")
	err := e.db.Scoped(service).Service(t.Context(), func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.CreateBucket(ctx, core.Bucket{ID: "b", Name: "b"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want = %v", err, boom)
	}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.FindBucket(ctx, "b", core.LockNone)
		wantCode(t, err, core.CodeNoSuchBucket)
		return nil
	})
}

func TestLockObjects(t *testing.T) {
	e := newEnv(t)
	keys := []core.ObjectKey{{BucketID: "b", Name: "x"}, {BucketID: "b", Name: "a"}}
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
			if err := tx.LockObjects(ctx, keys, 0); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	released := false
	defer func() {
		if !released {
			close(release)
			<-done
		}
	}()
	<-held
	err := e.db.Scoped(service).Service(t.Context(), func(ctx context.Context, tx core.Tx) error {
		return tx.LockObjects(ctx, keys[1:], 50*time.Millisecond)
	})
	wantCode(t, err, core.CodeLockTimeout)
	close(release)
	released = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		return tx.LockObjects(ctx, keys, 50*time.Millisecond)
	})
}
