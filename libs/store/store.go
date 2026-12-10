package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
)

// Config holds the settings of a tenant store.
type Config struct {
	// StatementTimeout bounds every statement; zero keeps the database's.
	StatementTimeout time.Duration
	// MaxRetries is how often a transaction is retried after a
	// serialization failure or a deadlock; zero means 3.
	MaxRetries int
	// Logger receives retries.
	Logger *slog.Logger
}

// DB is a tenant database.
type DB struct {
	pool   *pgxpool.Pool
	tenant string
	cfg    Config
	vecExt *vectorExtension
}

// New returns the store of tenantID on pool, a database migrated with
// Migrate.
func New(pool *pgxpool.Pool, tenantID string, cfg Config) *DB {
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 3
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &DB{pool: pool, tenant: tenantID, cfg: cfg, vecExt: &vectorExtension{}}
}

// Pool returns the pool the store runs on.
func (d *DB) Pool() *pgxpool.Pool { return d.pool }

// Scoped returns the store bound to one request's scope.
func (d *DB) Scoped(scope core.Scope) core.Store {
	if scope.Principal.Role == "" {
		scope.Principal.Role = core.RoleAnon
	}
	return &scoped{db: d, scope: scope}
}

type scoped struct {
	db    *DB
	scope core.Scope
}

func (s *scoped) TenantID() string { return s.db.tenant }

func (s *scoped) Caller(ctx context.Context, fn func(context.Context, core.Tx) error) error {
	return s.run(ctx, s.scope.Principal.Role, fn)
}

func (s *scoped) Service(ctx context.Context, fn func(context.Context, core.Tx) error) error {
	return s.run(ctx, core.RoleService, fn)
}

// errStopScan ends a scan its consumer stopped.
var errStopScan = errors.New("scan stopped")

func (s *scoped) ScanVersions(ctx context.Context, bucketID string) iter.Seq2[core.VersionKey, error] {
	return func(yield func(core.VersionKey, error) bool) {
		opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
		err := pgx.BeginTxFunc(ctx, s.db.pool, opts, func(tx pgx.Tx) error {
			c := &conn{q: tx, scope: s.scope, tenant: s.db.tenant}
			if err := c.setup(ctx, core.RoleService, 0); err != nil {
				return err
			}
			// A scan reads the whole bucket.
			if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = 0`); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT name, version, coalesce((metadata ->> 'size')::bigint, 0), created_at
				FROM storage.objects
				WHERE bucket_id = $1 AND NOT is_delete_marker
				ORDER BY (name || '/' || version) COLLATE "C"`, bucketID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var k core.VersionKey
				if err := rows.Scan(&k.Name, &k.Version, &k.Size, &k.CreatedAt); err != nil {
					return err
				}
				k.CreatedAt = k.CreatedAt.UTC()
				if !yield(k, nil) {
					return errStopScan
				}
			}
			return rows.Err()
		})
		if err != nil && !errors.Is(err, errStopScan) {
			yield(core.VersionKey{}, mapError(err))
		}
	}
}

func (s *scoped) run(ctx context.Context, role string, fn func(context.Context, core.Tx) error) error {
	for attempt := 0; ; attempt++ {
		err := pgx.BeginFunc(ctx, s.db.pool, func(tx pgx.Tx) error {
			c := &conn{q: tx, scope: s.scope, tenant: s.db.tenant}
			if err := c.setup(ctx, role, s.db.cfg.StatementTimeout); err != nil {
				return err
			}
			return fn(ctx, &view{c: c, role: role})
		})
		if err == nil {
			return nil
		}
		if retryable(err) && attempt < s.db.cfg.MaxRetries && ctx.Err() == nil {
			s.db.cfg.Logger.WarnContext(ctx, "retry transaction", "tenant", s.db.tenant, "attempt", attempt+1, "error", err)
			continue
		}
		return mapError(err)
	}
}

// conn is one transaction, or a savepoint of one, and the role its
// statements currently run as.
type conn struct {
	q      pgx.Tx
	scope  core.Scope
	tenant string
	role   string
}

// setup sets the request's scope on the transaction.
func (c *conn) setup(ctx context.Context, role string, timeout time.Duration) error {
	p := c.scope.Principal
	claims := p.Claims
	if len(claims) == 0 {
		var err error
		claims, err = json.Marshal(map[string]string{"role": p.Role, "sub": p.Sub})
		if err != nil {
			return fmt.Errorf("encode claims: %w", err)
		}
	}
	headers, err := json.Marshal(c.scope.Request.Headers)
	if err != nil {
		return fmt.Errorf("encode request headers: %w", err)
	}
	if c.scope.Request.Headers == nil {
		headers = []byte("{}")
	}
	st := ""
	if timeout > 0 {
		st = strconv.FormatInt(timeout.Milliseconds(), 10)
	}
	_, err = c.q.Exec(ctx, `SELECT
		set_config('role', $1, true),
		set_config('request.jwt.claims', $2, true),
		set_config('request.jwt.claim.role', $3, true),
		set_config('request.jwt.claim.sub', $4, true),
		set_config('request.method', $5, true),
		set_config('request.path', $6, true),
		set_config('request.headers', $7, true),
		set_config('storage.operation', $8, true),
		set_config('storage.allow_delete_query', 'true', true),
		CASE WHEN $9 <> '' THEN set_config('statement_timeout', $9, true) END`,
		role, string(claims), p.Role, p.Sub, c.scope.Request.Method, c.scope.Request.Path,
		string(headers), string(c.scope.Operation), st)
	if err != nil {
		return fmt.Errorf("set transaction scope: %w", err)
	}
	c.role = role
	return nil
}

// as switches the transaction to role.
func (c *conn) as(ctx context.Context, role string) error {
	if c.role == role {
		return nil
	}
	if _, err := c.q.Exec(ctx, `SELECT set_config('role', $1, true)`, role); err != nil {
		return fmt.Errorf("switch to role %s: %w", role, err)
	}
	c.role = role
	return nil
}

// PostgreSQL error codes the store handles.
const (
	codeUniqueViolation      = "23505"
	codeForeignKeyViolation  = "23503"
	codeCheckViolation       = "23514"
	codeInsufficientPriv     = "42501"
	codeLockNotAvailable     = "55P03"
	codeQueryCanceled        = "57014"
	codeSerializationFailure = "40001"
	codeDeadlockDetected     = "40P01"
	codeReadOnly             = "25006"
	codeLifecycleWriter      = "PST01"
)

func pgError(err error) *pgconn.PgError {
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		return e
	}
	return nil
}

func retryable(err error) bool {
	e := pgError(err)
	return e != nil && (e.Code == codeSerializationFailure || e.Code == codeDeadlockDetected)
}

// mapError translates database errors that have a domain meaning; others
// pass through, wrapped as DatabaseError.
func mapError(err error) error {
	if _, ok := errors.AsType[*core.Error](err); err == nil || ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	e := pgError(err)
	if e == nil {
		return err
	}
	switch e.Code {
	case codeInsufficientPriv:
		if strings.Contains(e.Message, "row-level security") {
			return core.RowLevelSecurity().Wrap(err)
		}
		return core.AccessDenied(e.Message).Wrap(err)
	case codeLockNotAvailable:
		return core.LockTimeout().Wrap(err)
	case codeQueryCanceled:
		return core.DatabaseTimeout().Wrap(err)
	case codeReadOnly:
		return core.DatabaseReadOnly().Wrap(err)
	case codeCheckViolation:
		if e.ConstraintName == "buckets_versioning_transition" {
			return core.IllegalVersioningConfiguration(e.Message).Wrap(err)
		}
	}
	return core.DatabaseError(e.Message).Wrap(err)
}
