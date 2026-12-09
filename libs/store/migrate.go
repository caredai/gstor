package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// SchemaVersion is the version of the schema Migrate applies.
const SchemaVersion = 1

// migrateLock is the advisory lock key that serializes migrations.
const migrateLock int64 = 0x6773746f72 // "gstor"

// Schema returns the schema's SQL files in the order they apply.
func Schema() ([]string, error) {
	names, err := fs.Glob(schemaFS, "schema/*.sql")
	if err != nil {
		return nil, fmt.Errorf("list schema: %w", err)
	}
	slices.Sort(names)
	out := make([]string, len(names))
	for i, n := range names {
		b, err := schemaFS.ReadFile(n)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", n, err)
		}
		out[i] = string(b)
	}
	return out, nil
}

// checksum identifies the schema's content.
func checksum(files []string) string {
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Migrate brings the database of pool to SchemaVersion. Concurrent calls
// serialize on an advisory lock; a database at the current version is left
// alone. A database whose version 1 was applied from other content fails
// with DatabaseSchemaMismatch: before the first release the schema changes
// in place, so such a database must be recreated.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := Schema()
	if err != nil {
		return err
	}
	sum := checksum(files)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLock); err != nil {
		return fmt.Errorf("lock migrations: %w", err)
	}
	defer func() {
		// A failed unlock leaves the lock to the session's end; the
		// connection is destroyed so that it does not linger in the pool.
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLock); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS storage;
			CREATE TABLE IF NOT EXISTS storage.migrations (
				version integer PRIMARY KEY,
				checksum text NOT NULL,
				applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return fmt.Errorf("create migrations table: %w", err)
		}
		var applied string
		err := tx.QueryRow(ctx, `SELECT checksum FROM storage.migrations WHERE version = $1`, SchemaVersion).Scan(&applied)
		switch {
		case err == nil && applied == sum:
			return nil
		case err == nil:
			return core.DatabaseSchemaMismatch(fmt.Sprintf("schema version %d was applied from other content", SchemaVersion))
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read migrations: %w", err)
		}
		for i, f := range files {
			if _, err := tx.Exec(ctx, f); err != nil {
				return fmt.Errorf("apply schema file %d: %w", i+1, err)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO storage.migrations (version, checksum) VALUES ($1, $2)`, SchemaVersion, sum); err != nil {
			return fmt.Errorf("record migration: %w", err)
		}
		return nil
	})
}
