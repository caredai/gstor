package pgtest

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/dockertest"
	"github.com/caredai/gstor/libs/store"
)

// Image is the PostgreSQL image the server runs: PostgreSQL 18 with
// pgvector.
const Image = "pgvector/pgvector:pg18"

const (
	user     = "postgres"
	password = "postgres"
	template = "gstor_template"
)

// Server is a running PostgreSQL server with a migrated template database.
type Server struct {
	container *dockertest.Container
	addr      string
	admin     *pgxpool.Pool
	next      atomic.Int64
}

// URL returns the connection URL of a database on the server.
func (s *Server) URL(database string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password), Host: s.addr, Path: "/" + database, RawQuery: "sslmode=disable"}
	return u.String()
}

// Start runs the server and migrates its template database. It fails with
// an error wrapping dockertest.ErrUnavailable when Docker is unreachable.
func Start(ctx context.Context) (*Server, error) {
	engine, err := dockertest.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c, err := engine.Run(ctx, dockertest.Spec{
		Image: Image,
		Name:  "pgtest",
		Env:   []string{"POSTGRES_PASSWORD=" + password},
		Cmd: []string{
			"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off",
			"-c", "full_page_writes=off", "-c", "max_connections=500",
		},
		Ports: []string{"5432/tcp"},
		Tmpfs: map[string]string{"/var/lib/postgresql": "rw"},
	})
	if err != nil {
		return nil, fmt.Errorf("pgtest: run %s: %w", Image, err)
	}
	s := &Server{container: c, addr: c.Addr("5432/tcp")}
	if err := s.init(ctx); err != nil {
		return nil, errors.Join(err, s.Close(context.WithoutCancel(ctx)))
	}
	return s, nil
}

func (s *Server) init(ctx context.Context) error {
	err := dockertest.Wait(ctx, time.Minute, func(ctx context.Context) error {
		conn, err := pgx.Connect(ctx, s.URL("postgres"))
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		return conn.Ping(ctx)
	})
	if err != nil {
		return fmt.Errorf("pgtest: wait for server: %w", err)
	}
	if s.admin, err = pgxpool.New(ctx, s.URL("postgres")); err != nil {
		return fmt.Errorf("pgtest: connect: %w", err)
	}
	if _, err := s.admin.Exec(ctx, "CREATE DATABASE "+template); err != nil {
		return fmt.Errorf("pgtest: create template: %w", err)
	}
	pool, err := pgxpool.New(ctx, s.URL(template))
	if err != nil {
		return fmt.Errorf("pgtest: connect to template: %w", err)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("pgtest: migrate template: %w", err)
	}
	if err := store.MigrateVectors(ctx, pool); err != nil {
		return fmt.Errorf("pgtest: migrate template vectors: %w", err)
	}
	return nil
}

// Close stops the server.
func (s *Server) Close(ctx context.Context) error {
	if s.admin != nil {
		s.admin.Close()
	}
	return s.container.Close(ctx)
}

// Database returns a pool on a new database cloned from the migrated
// template, dropped when t ends. On a nil server it skips t.
func (s *Server) Database(t testing.TB) *pgxpool.Pool {
	t.Helper()
	if s == nil {
		t.Skip("pgtest: no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	name := fmt.Sprintf("gstor_test_%d", s.next.Add(1))
	if _, err := s.admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+template); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	pool, err := pgxpool.New(ctx, s.URL(name))
	if err != nil {
		t.Fatalf("pgtest: connect: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := s.admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("pgtest: drop database: %v", err)
		}
	})
	return pool
}

// Main runs a test binary's tests against a server, skipping them when
// Docker is unavailable or testing.Short is set. Call it from TestMain;
// set receives the server, or nil.
func Main(m *testing.M, set func(*Server)) int {
	ctx := context.Background()
	if !flag.Parsed() {
		flag.Parse()
	}
	var srv *Server
	if !testing.Short() {
		var err error
		srv, err = Start(ctx)
		switch {
		case errors.Is(err, dockertest.ErrUnavailable):
		case err != nil:
			fmt.Println(err)
			return 1
		}
	}
	set(srv)
	code := m.Run()
	if srv != nil {
		if err := srv.Close(ctx); err != nil {
			fmt.Println(err)
			return 1
		}
	}
	return code
}
