package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/caredai/gstor/libs/core"
)

// view is a core.Tx: a transaction seen with one role. Every statement of a
// view runs as its role.
type view struct {
	c    *conn
	role string
}

var _ core.Tx = (*view)(nil)

func (v *view) service() bool { return v.role == core.RoleService }

// asService returns the view of the same transaction as the service role.
func (v *view) asService() *view { return &view{c: v.c, role: core.RoleService} }

func (v *view) exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := v.c.as(ctx, v.role); err != nil {
		return pgconn.CommandTag{}, err
	}
	tag, err := v.c.q.Exec(ctx, sql, args...)
	if err != nil {
		return tag, fmt.Errorf("exec: %w", err)
	}
	return tag, nil
}

func (v *view) query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := v.c.as(ctx, v.role); err != nil {
		return nil, err
	}
	rows, err := v.c.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	return rows, nil
}

// collect runs a query and scans its rows into T by column name.
func collect[T any](ctx context.Context, v *view, sql string, args ...any) ([]T, error) {
	rows, err := v.query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByName[T])
	if err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}
	return out, nil
}

// one runs a query and returns its first row, or nil.
func one[T any](ctx context.Context, v *view, sql string, args ...any) (*T, error) {
	out, err := collect[T](ctx, v, sql, args...)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}

// savepoint runs fn in a savepoint that is always rolled back, and returns
// fn's error. The role reverts with the savepoint.
func (v *view) savepoint(ctx context.Context, fn func(c *conn) error) error {
	sp, err := v.c.q.Begin(ctx)
	if err != nil {
		return fmt.Errorf("savepoint: %w", err)
	}
	inner := &conn{q: sp, scope: v.c.scope, tenant: v.c.tenant, role: v.c.role}
	ferr := fn(inner)
	if err := sp.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return errors.Join(ferr, fmt.Errorf("roll back savepoint: %w", err))
	}
	return ferr
}

// attempt runs fn in a savepoint, released when fn succeeds and rolled
// back when it fails, so that a statement that fails a constraint leaves
// the transaction usable, as core.Tx promises for domain errors.
func (v *view) attempt(ctx context.Context, fn func(v *view) error) error {
	sp, err := v.c.q.Begin(ctx)
	if err != nil {
		return fmt.Errorf("savepoint: %w", err)
	}
	inner := &conn{q: sp, scope: v.c.scope, tenant: v.c.tenant, role: v.c.role}
	if ferr := fn(&view{c: inner, role: v.role}); ferr != nil {
		if err := sp.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			return errors.Join(ferr, fmt.Errorf("roll back savepoint: %w", err))
		}
		return ferr
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("release savepoint: %w", err)
	}
	// Settings made in a released savepoint persist.
	v.c.role = inner.role
	return nil
}

func (v *view) Probe(ctx context.Context, fn func(ctx context.Context, caller, service core.Tx) error) error {
	return v.savepoint(ctx, func(c *conn) error {
		return mapError(fn(ctx, &view{c: c, role: c.scope.Principal.Role}, &view{c: c, role: core.RoleService}))
	})
}

func (v *view) Enqueue(ctx context.Context, jobs ...core.Job) error {
	if len(jobs) == 0 {
		return nil
	}
	kinds := make([]string, len(jobs))
	payloads := make([]string, len(jobs))
	for i, j := range jobs {
		b, err := json.Marshal(j)
		if err != nil {
			return fmt.Errorf("encode %s job: %w", j.Kind(), err)
		}
		kinds[i], payloads[i] = j.Kind(), string(b)
	}
	_, err := v.asService().exec(ctx, `INSERT INTO storage.job_outbox (kind, payload)
		SELECT k, p::jsonb FROM unnest($1::text[], $2::text[]) AS t(k, p)`, kinds, payloads)
	return err
}

// lockClause returns the row-locking clause of a lock.
func lockClause(l core.Lock) string {
	switch l {
	case core.LockShare:
		return " FOR SHARE"
	case core.LockUpdate:
		return " FOR UPDATE"
	default:
		return ""
	}
}

// constraint returns the constraint a unique or foreign key violation
// names, or "".
func constraint(err error, code string) string {
	if e := pgError(err); e != nil && e.Code == code {
		return e.ConstraintName
	}
	return ""
}

// probeError reports whether err is PST01: the caller's RLS policies
// accepted a write that only the service role may make.
func probeAccepted(err error) bool {
	e := pgError(err)
	return e != nil && e.Code == codeLifecycleWriter
}
