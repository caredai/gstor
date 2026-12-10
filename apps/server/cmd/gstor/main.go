// Command gstor runs the gstor object storage server.
//
//	gstor serve    serves the API and, unless jobs_enabled is false, runs the job workers
//	gstor worker   runs the job workers only
//	gstor migrate  migrates the databases and exits
//	gstor health   checks that the local server answers /healthz, for
//	               container health checks
//
// Settings come from GSTOR_* environment variables and an optional YAML
// file named by --config or GSTOR_CONFIG.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

const usage = `usage: gstor [--config file] <serve|worker|migrate|health>`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gstor:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("gstor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "YAML settings `file`")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(usage)
	}
	cfg, warnings, err := config.Load(config.Source{File: *file})
	if err != nil {
		return err
	}
	logger, err := newLogger(cfg, stderr)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		logger.Warn("configuration", "warning", w)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch fs.Arg(0) {
	case "serve":
		return serve(ctx, cfg, logger, true)
	case "worker":
		return serve(ctx, cfg, logger, false)
	case "migrate":
		return migrate(ctx, cfg, logger)
	case "health":
		return health(ctx, cfg)
	}
	return errors.New(usage)
}

func newLogger(cfg config.Config, w io.Writer) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return nil, fmt.Errorf("log_level: %w", err)
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(cfg.LogFormat, "text") {
		return slog.New(slog.NewTextHandler(w, opts)), nil
	}
	return slog.New(slog.NewJSONHandler(w, opts)), nil
}

// serve runs the background work and, with api set, the public and admin
// servers, until ctx ends.
func serve(ctx context.Context, cfg config.Config, logger *slog.Logger, api bool) error {
	a, err := app.New(ctx, cfg, logger, app.Options{Workers: !api || cfg.JobsEnabled})
	if err != nil {
		return err
	}
	defer a.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	wg.Go(func() {
		if err := a.Run(ctx); err != nil {
			errs <- err
			cancel(err)
		}
	})
	if api {
		public, err := a.PublicHandler()
		if err != nil {
			cancel(err)
			wg.Wait()
			return err
		}
		adminH, err := a.AdminHandler()
		if err != nil {
			cancel(err)
			wg.Wait()
			return err
		}
		for _, s := range []struct {
			name string
			port int
			h    http.Handler
		}{{"public", cfg.ServerPort, public}, {"admin", cfg.ServerAdminPort, adminH}} {
			srv := &http.Server{
				Addr: net.JoinHostPort(cfg.ServerHost, strconv.Itoa(s.port)), Handler: s.h,
				ReadHeaderTimeout: 30 * time.Second, IdleTimeout: cfg.ServerKeepAliveTimeout,
				ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
			}
			wg.Go(func() {
				if err := listen(ctx, srv, cfg.ServerShutdownTimeout); err != nil {
					errs <- fmt.Errorf("%s server: %w", s.name, err)
					cancel(err)
				}
			})
			logger.InfoContext(ctx, "listening", "server", s.name, "addr", srv.Addr)
		}
	}
	wg.Wait()
	close(errs)
	return errors.Join(collect(errs)...)
}

func collect(ch <-chan error) []error {
	var out []error
	for err := range ch {
		out = append(out, err)
	}
	return out
}

// listen serves srv until ctx ends, then shuts it down gracefully.
func listen(ctx context.Context, srv *http.Server, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// migrate migrates the databases: the single tenant's, or the control
// database and every tenant database.
func migrate(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	a, err := app.New(ctx, cfg, logger, app.Options{})
	if err != nil {
		return err
	}
	defer a.Close()
	return a.MigrateAll(ctx)
}

// health checks that the server on this host answers its health check.
func health(ctx context.Context, cfg config.Config) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.ServerPort)) + "/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("health: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health: %s answered %s", target, resp.Status)
	}
	return nil
}
