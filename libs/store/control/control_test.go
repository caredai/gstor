package control_test

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store"
	"github.com/caredai/gstor/libs/store/control"
	"github.com/caredai/gstor/libs/store/pgtest"
	"github.com/caredai/gstor/libs/token"
)

var srv *pgtest.Server

func TestMain(m *testing.M) {
	os.Exit(pgtest.Main(m, func(s *pgtest.Server) { srv = s }))
}

var key = bytes.Repeat([]byte{7}, control.KeySize)

func newRegistry(t *testing.T) (*control.Registry, *pgxpool.Pool) {
	t.Helper()
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	pool := srv.Database(t)
	if err := control.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if err := control.Migrate(t.Context(), pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	c, err := control.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	return control.NewRegistry(pool, c), pool
}

func tenant(id, dbURL string) control.Tenant {
	return control.Tenant{
		ID: id, DatabaseURL: dbURL, JWTSecret: "secret-" + id, AnonKey: "anon", ServiceKey: "service",
		JWKS: []byte(`{"keys":[]}`),
	}
}

func TestCipher(t *testing.T) {
	c, err := control.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	sealed := c.Seal("t", "jwt_secret", []byte("s"))
	if got, err := c.Open("t", "jwt_secret", sealed); err != nil || string(got) != "s" {
		t.Errorf("Open = %q, %v", got, err)
	}
	for _, tc := range [][2]string{{"u", "jwt_secret"}, {"t", "anon_key"}} {
		if _, err := c.Open(tc[0], tc[1], sealed); err == nil {
			t.Errorf("Open as %v succeeded", tc)
		}
	}
	if _, err := c.Open("t", "jwt_secret", sealed[:5]); err == nil {
		t.Error("Open of a short ciphertext succeeded")
	}
	if _, err := control.NewCipher(key[:16]); err == nil {
		t.Error("NewCipher accepted a 16-byte key")
	}
}

func TestTenants(t *testing.T) {
	reg, pool := newRegistry(t)
	ctx := t.Context()
	in := tenant("t1", "postgres://db/t1")
	in.Features.ImageTransformation = true
	in.Features.DisabledEvents = []string{"Webhook:ObjectCreated:Put"}
	got, err := reg.PutTenant(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if got.DatabaseURL != in.DatabaseURL || got.JWTSecret != "secret-t1" || string(got.JWKS) != `{"keys":[]}` ||
		!got.Features.ImageTransformation || got.Features.FileSizeLimit != core.DefaultFileSizeLimit ||
		got.Features.DeleteObjectsLimit != core.DefaultDeleteObjectsLimit || !slices.Equal(got.Features.DisabledEvents, in.Features.DisabledEvents) {
		t.Errorf("PutTenant = %+v", got)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT jwt_secret FROM control.tenants WHERE id = 't1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("secret-t1")) {
		t.Error("jwt_secret is stored in clear")
	}

	if ok, err := reg.SetMigrations(ctx, "t1", 1, control.MigrationsCompleted); !ok || err != nil {
		t.Fatalf("SetMigrations = %v, %v", ok, err)
	}
	in.MaxConnections = 3
	got, err = reg.PutTenant(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxConnections != 3 || got.MigrationsVersion != 1 || got.MigrationsStatus != control.MigrationsCompleted {
		t.Errorf("replaced tenant = %+v", got)
	}

	if _, err := reg.PutTenant(ctx, tenant("t2", "postgres://db/t2")); err != nil {
		t.Fatal(err)
	}
	list, err := reg.ListTenants(ctx, "", 10)
	if err != nil || len(list) != 2 || list[0].ID != "t1" {
		t.Fatalf("ListTenants = %v, %v", list, err)
	}
	if list, _ := reg.ListTenants(ctx, "t1", 10); len(list) != 1 || list[0].ID != "t2" {
		t.Errorf("ListTenants after t1 = %v", list)
	}

	if _, err := reg.PutTenant(ctx, tenant("Bad_ID", "x")); core.CodeOf(err) != core.CodeInvalidParameter {
		t.Errorf("PutTenant with a bad ID error = %v", err)
	}
	if _, err := reg.PutTenant(ctx, control.Tenant{ID: "t3"}); core.CodeOf(err) != core.CodeInvalidRequest {
		t.Errorf("PutTenant without secrets error = %v", err)
	}
	if ok, err := reg.DeleteTenant(ctx, "t2"); !ok || err != nil {
		t.Errorf("DeleteTenant = %v, %v", ok, err)
	}
	if _, err := reg.Tenant(ctx, "t2"); core.CodeOf(err) != core.CodeTenantNotFound {
		t.Errorf("Tenant after delete error = %v", err)
	}
}

func TestCredentials(t *testing.T) {
	reg, _ := newRegistry(t)
	ctx := t.Context()
	if _, err := reg.PutTenant(ctx, tenant("t", "postgres://db/t")); err != nil {
		t.Fatal(err)
	}
	c, err := reg.CreateCredential(ctx, "t", "ci", map[string]any{"sub": "u1", "iss": "x", "exp": 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.AccessKey) != 32 || len(c.SecretKey) != 64 || c.Claims["role"] != core.RoleService ||
		c.Claims["sub"] != "u1" || c.Claims["iss"] != nil || c.Claims["exp"] != nil || c.Claims["issuer"] != "gstor.t" {
		t.Errorf("CreateCredential = %+v", c)
	}
	found, err := reg.FindCredential(ctx, "t", c.AccessKey)
	if err != nil || found.SecretKey != c.SecretKey || found.ID != c.ID {
		t.Errorf("FindCredential = %+v, %v", found, err)
	}
	if _, err := reg.FindCredential(ctx, "t", "nope"); core.CodeOf(err) != core.CodeInvalidAccessKeyID {
		t.Errorf("FindCredential of unknown key error = %v", err)
	}
	list, err := reg.ListCredentials(ctx, "t")
	if err != nil || len(list) != 1 || list[0].SecretKey != "" || list[0].Description != "ci" {
		t.Errorf("ListCredentials = %+v, %v", list, err)
	}
	for range control.MaxCredentials - 1 {
		if _, err := reg.CreateCredential(ctx, "t", "x", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reg.CreateCredential(ctx, "t", "x", nil); core.CodeOf(err) != core.CodeMaximumCredentialsLimit {
		t.Errorf("credential past the limit error = %v", err)
	}
	if _, err := reg.CreateCredential(ctx, "none", "x", nil); core.CodeOf(err) != core.CodeTenantNotFound {
		t.Errorf("credential of unknown tenant error = %v", err)
	}
	if ok, err := reg.DeleteCredential(ctx, "t", c.ID); !ok || err != nil {
		t.Errorf("DeleteCredential = %v, %v", ok, err)
	}
	if ok, _ := reg.DeleteCredential(ctx, "t", c.ID); ok {
		t.Error("second DeleteCredential found the credential")
	}
}

func TestSigningKeys(t *testing.T) {
	reg, _ := newRegistry(t)
	ctx := t.Context()
	if _, err := reg.PutTenant(ctx, tenant("t", "postgres://db/t")); err != nil {
		t.Fatal(err)
	}
	if keys, err := reg.SigningKeys(ctx, "t"); err != nil || len(keys) != 0 {
		t.Fatalf("SigningKeys = %v, %v", keys, err)
	}
	first, err := reg.RollSigningKey(ctx, "t", token.AlgHS512, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := reg.RollSigningKey(ctx, "t", token.AlgES256, 1)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := reg.SigningKeys(ctx, "t")
	if err != nil || len(keys) != 2 || keys[0].JWK.Kid != second.JWK.Kid || keys[0].State != control.KeyActive ||
		keys[1].JWK.Kid != first.JWK.Kid || keys[1].State != control.KeyRetired || keys[0].JWK.D == "" {
		t.Fatalf("SigningKeys = %+v, %v", keys, err)
	}
	if _, err := reg.RollSigningKey(ctx, "t", token.AlgHS512, 0); err != nil {
		t.Fatal(err)
	}
	if keys, _ := reg.SigningKeys(ctx, "t"); len(keys) != 1 {
		t.Errorf("keys after rolling with keep 0 = %d, want = 1", len(keys))
	}
	if _, err := reg.RollSigningKey(ctx, "t", "RS256", 0); core.CodeOf(err) != core.CodeInvalidParameter {
		t.Errorf("RollSigningKey RS256 error = %v", err)
	}
	if _, err := reg.RollSigningKey(ctx, "none", token.AlgHS512, 0); core.CodeOf(err) != core.CodeTenantNotFound {
		t.Errorf("RollSigningKey of unknown tenant error = %v", err)
	}
}

// source: src/test/tenant-jwks.test.ts:1375
// source: src/test/tenant-jwks.test.ts:1432
// source: src/test/tenant-jwks.test.ts:1496
// source: src/test/tenant-jwks.test.ts:1753
func TestStandbySigningKeys(t *testing.T) {
	reg, _ := newRegistry(t)
	ctx := t.Context()
	if _, err := reg.PutTenant(ctx, tenant("t", "postgres://db/t")); err != nil {
		t.Fatal(err)
	}
	states := func() string {
		t.Helper()
		keys, err := reg.SigningKeys(ctx, "t")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, k := range keys {
			out = append(out, k.JWK.Kid[:4]+":"+string(k.State))
		}
		return strings.Join(out, " ")
	}
	active, err := reg.RollSigningKey(ctx, "t", token.AlgES256, 2)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := reg.CreateStandbySigningKey(ctx, "t", token.AlgES256)
	if err != nil || stale.State != control.KeyStandby {
		t.Fatalf("CreateStandbySigningKey() = %+v, %v", stale, err)
	}
	// A second standby key replaces the first.
	standby, err := reg.CreateStandbySigningKey(ctx, "t", token.AlgES256)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := states(), active.JWK.Kid[:4]+":active "+standby.JWK.Kid[:4]+":standby"; got != want {
		t.Errorf("keys = %q, want = %q", got, want)
	}
	for _, kid := range []string{stale.JWK.Kid, active.JWK.Kid, "unknown"} {
		if _, ok, err := reg.PromoteSigningKey(ctx, "t", kid, 2); ok || err != nil {
			t.Errorf("PromoteSigningKey(%s) = %t, %v, want = not found", kid, ok, err)
		}
	}
	promoted, ok, err := reg.PromoteSigningKey(ctx, "t", standby.JWK.Kid, 2)
	if err != nil || !ok || promoted.State != control.KeyActive || promoted.JWK.D == "" {
		t.Fatalf("PromoteSigningKey() = %+v, %t, %v", promoted, ok, err)
	}
	if got, want := states(), standby.JWK.Kid[:4]+":active "+active.JWK.Kid[:4]+":retired"; got != want {
		t.Errorf("keys = %q, want = %q", got, want)
	}
	// Swapping again keeps one active and one standby key at a time.
	next, err := reg.CreateStandbySigningKey(ctx, "t", token.AlgHS512)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := reg.PromoteSigningKey(ctx, "t", next.JWK.Kid, 1); err != nil || !ok {
		t.Fatalf("PromoteSigningKey(again) = %t, %v", ok, err)
	}
	if got, want := states(), next.JWK.Kid[:4]+":active "+standby.JWK.Kid[:4]+":retired"; got != want {
		t.Errorf("keys = %q, want = %q", got, want)
	}
	// A roll leaves a standby key in place.
	if _, err := reg.CreateStandbySigningKey(ctx, "t", token.AlgES256); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RollSigningKey(ctx, "t", token.AlgHS512, 0); err != nil {
		t.Fatal(err)
	}
	if keys, _ := reg.SigningKeys(ctx, "t"); len(keys) != 2 || keys[1].State != control.KeyStandby {
		t.Errorf("keys after a roll = %+v, want active and standby", keys)
	}
	if _, err := reg.CreateStandbySigningKey(ctx, "none", token.AlgHS512); core.CodeOf(err) != core.CodeTenantNotFound {
		t.Errorf("CreateStandbySigningKey of unknown tenant error = %v", err)
	}
	if _, err := reg.CreateStandbySigningKey(ctx, "t", "RS256"); core.CodeOf(err) != core.CodeInvalidParameter {
		t.Errorf("CreateStandbySigningKey RS256 error = %v", err)
	}
}

func TestCacheAndPools(t *testing.T) {
	reg, pool := newRegistry(t)
	ctx := t.Context()
	tenantDB := srv.Database(t)
	url := tenantDB.Config().ConnString()
	if _, err := reg.PutTenant(ctx, tenant("t", url)); err != nil {
		t.Fatal(err)
	}
	cache := control.NewCache(reg)
	changed := make(chan string, 16)
	cache.OnChange(func(id string) { changed <- id })
	lctx, stop := context.WithCancel(ctx)
	defer stop()
	go cache.Listen(lctx, pool, 50*time.Millisecond, nil)
	// The listener announces itself by invalidating everything.
	waitFor(t, changed, "")

	got, err := cache.Tenant(ctx, "t")
	if err != nil || got.JWTSecret != "secret-t" {
		t.Fatalf("Tenant = %+v, %v", got, err)
	}

	pools := control.NewPools(cache, control.PoolsConfig{Migrate: true})
	p1, err := pools.Pool(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	if p2, _ := pools.Pool(ctx, "t"); p2 != p1 {
		t.Error("second Pool opened another pool")
	}
	rec, err := reg.Tenant(ctx, "t")
	if err != nil || rec.MigrationsVersion != store.SchemaVersion || rec.MigrationsStatus != control.MigrationsCompleted {
		t.Errorf("migration state = %d %q, %v", rec.MigrationsVersion, rec.MigrationsStatus, err)
	}
	waitFor(t, changed, "t") // SetMigrations notified

	upd := tenant("t", url)
	upd.JWTSecret = "rotated"
	if _, err := reg.PutTenant(ctx, upd); err != nil {
		t.Fatal(err)
	}
	waitFor(t, changed, "t")
	if got, _ := cache.Tenant(ctx, "t"); got.JWTSecret != "rotated" {
		t.Errorf("cached secret after change = %q", got.JWTSecret)
	}
	if p3, err := pools.Pool(ctx, "t"); err != nil || p3 != p1 {
		t.Errorf("Pool after a secret change = same pool %v, %v; want the same pool", p3 == p1, err)
	}
	upd.MaxConnections = 2
	if _, err := reg.PutTenant(ctx, upd); err != nil {
		t.Fatal(err)
	}
	waitFor(t, changed, "t")
	if p4, err := pools.Pool(ctx, "t"); err != nil || p4 == p1 {
		t.Errorf("Pool after a connection change = same pool %v, %v; want another pool", p4 == p1, err)
	}

	if _, err := pools.Pool(ctx, "none"); core.CodeOf(err) != core.CodeTenantNotFound {
		t.Errorf("Pool of unknown tenant error = %v", err)
	}
	pools.Sweep(time.Now().Add(time.Hour))
}

func waitFor(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-timeout:
			t.Fatalf("no change notification for %q", want)
		}
	}
}

func TestMigrateAll(t *testing.T) {
	reg, _ := newRegistry(t)
	ctx := t.Context()
	good, bad := srv.Database(t).Config().ConnString(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1"
	for id, url := range map[string]string{"a": good, "b": bad} {
		if _, err := reg.PutTenant(ctx, tenant(id, url)); err != nil {
			t.Fatal(err)
		}
	}
	cache := control.NewCache(reg)
	var outdated []string
	pools := control.NewPools(cache, control.PoolsConfig{OnOutdated: func(id string) { outdated = append(outdated, id) }})
	if _, err := pools.Pool(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got := pools.Open(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("Open() = %v, want [a]", got)
	}
	if !slices.Equal(outdated, []string{"a"}) {
		t.Errorf("OnOutdated calls = %v, want [a]", outdated)
	}
	failed, err := pools.MigrateAll(ctx, 2)
	if err != nil || !slices.Equal(failed, []string{"b"}) {
		t.Errorf("MigrateAll() = %v, %v; want [b]", failed, err)
	}
	for id, want := range map[string]string{"a": control.MigrationsCompleted, "b": control.MigrationsFailed} {
		rec, err := reg.Tenant(ctx, id)
		if err != nil || rec.MigrationsStatus != want {
			t.Errorf("tenant %s status = %q, %v; want %q", id, rec.MigrationsStatus, err, want)
		}
	}
	// A second pass skips the migrated tenant and retries the failed one.
	if failed, _ := pools.MigrateAll(ctx, 1); !slices.Equal(failed, []string{"b"}) {
		t.Errorf("second MigrateAll() failed = %v, want [b]", failed)
	}
}

// source: src/test/tenant.test.ts:1393, :1417, :1448
func TestMigrationsAhead(t *testing.T) {
	reg, pool := newRegistry(t)
	ctx := t.Context()
	url := srv.Database(t).Config().ConnString()
	if _, err := reg.PutTenant(ctx, tenant("t", url)); err != nil {
		t.Fatal(err)
	}
	record := func(version int, status string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE control.tenants SET migrations_version = $2, migrations_status = $3 WHERE id = $1`, "t", version, status); err != nil {
			t.Fatal(err)
		}
	}
	recorded := func() (int, string) {
		t.Helper()
		got, err := reg.Tenant(ctx, "t")
		if err != nil {
			t.Fatal(err)
		}
		return got.MigrationsVersion, got.MigrationsStatus
	}

	// A known, older version accepts state writes.
	record(0, control.MigrationsFailed)
	if ok, err := reg.SetMigrations(ctx, "t", store.SchemaVersion, control.MigrationsCompleted); !ok || err != nil {
		t.Errorf("SetMigrations over an older version = %v, %v", ok, err)
	}

	// A version a newer release recorded is never overwritten, nor
	// migrated again on first use.
	ahead := store.SchemaVersion + 1
	record(ahead, control.MigrationsCompleted)
	for _, status := range []string{control.MigrationsCompleted, control.MigrationsFailed} {
		if ok, err := reg.SetMigrations(ctx, "t", store.SchemaVersion, status); ok || err != nil {
			t.Errorf("SetMigrations(%s) over a newer version = %v, %v, want = false", status, ok, err)
		}
	}
	if v, s := recorded(); v != ahead || s != control.MigrationsCompleted {
		t.Errorf("recorded = %d %s, want = %d %s", v, s, ahead, control.MigrationsCompleted)
	}
	record(ahead, control.MigrationsFailed)
	pools := control.NewPools(control.NewCache(reg), control.PoolsConfig{Migrate: true})
	if _, err := pools.Pool(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if v, s := recorded(); v != ahead || s != control.MigrationsFailed {
		t.Errorf("recorded after first use = %d %s, want = %d %s", v, s, ahead, control.MigrationsFailed)
	}
	for id, err := range pools.Outdated(ctx) {
		if err != nil || id == "t" {
			t.Errorf("Outdated yields %q, %v", id, err)
		}
	}
}
