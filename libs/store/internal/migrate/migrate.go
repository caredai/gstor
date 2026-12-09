// Package migrate applies an embedded SQL schema as one checksummed
// version, serialized by a session advisory lock.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrMismatch reports a database whose version was applied from other
// content.
var ErrMismatch = errors.New("schema version was applied from other content")

// Set is one schema.
type Set struct {
	// Schema is the PostgreSQL schema holding the migrations table.
	Schema string
	// Lock is the advisory lock key.
	Lock int64
	// Version is the version the files make.
	Version int
	// FS and Pattern select the SQL files, applied in name order.
	FS      fs.FS
	Pattern string
}

// Files returns the set's SQL files in the order they apply.
func (s Set) Files() ([]string, error) {
	names, err := fs.Glob(s.FS, s.Pattern)
	if err != nil {
		return nil, fmt.Errorf("list schema: %w", err)
	}
	slices.Sort(names)
	out := make([]string, len(names))
	for i, n := range names {
		b, err := fs.ReadFile(s.FS, n)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", n, err)
		}
		out[i] = string(b)
	}
	return out, nil
}

func checksum(files []string) string {
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Apply brings the database of pool to the set's version. Concurrent calls
// serialize on the advisory lock; a database at the version is left alone.
// A database whose version was applied from other content fails with
// ErrMismatch.
func Apply(ctx context.Context, pool *pgxpool.Pool, s Set) error {
	files, err := s.Files()
	if err != nil {
		return err
	}
	sum := checksum(files)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, s.Lock); err != nil {
		return fmt.Errorf("lock migrations: %w", err)
	}
	defer func() {
		// A failed unlock leaves the lock to the session's end; the
		// connection is destroyed so that it does not linger in the pool.
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, s.Lock); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	table := pgx.Identifier{s.Schema, "migrations"}.Sanitize()
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+pgx.Identifier{s.Schema}.Sanitize()+`;
			CREATE TABLE IF NOT EXISTS `+table+` (
				version integer PRIMARY KEY,
				checksum text NOT NULL,
				applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return fmt.Errorf("create migrations table: %w", err)
		}
		var applied string
		err := tx.QueryRow(ctx, `SELECT checksum FROM `+table+` WHERE version = $1`, s.Version).Scan(&applied)
		switch {
		case err == nil && applied == sum:
			return nil
		case err == nil:
			return fmt.Errorf("version %d: %w", s.Version, ErrMismatch)
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read migrations: %w", err)
		}
		for i, f := range files {
			if _, err := tx.Exec(ctx, f); err != nil {
				return fmt.Errorf("apply schema file %d: %w", i+1, err)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+table+` (version, checksum) VALUES ($1, $2)`, s.Version, sum); err != nil {
			return fmt.Errorf("record migration: %w", err)
		}
		return nil
	})
}
