package app

import (
	"fmt"
	"net/http"
	"net/http/pprof"
	"net/url"
	"time"

	"github.com/caredai/gstor/apps/server/internal/cdn"

	"github.com/caredai/gstor/apps/server/internal/admin"
	"github.com/caredai/gstor/apps/server/internal/iceberg"
	"github.com/caredai/gstor/apps/server/internal/objects"
	"github.com/caredai/gstor/apps/server/internal/render"
	"github.com/caredai/gstor/apps/server/internal/rpc"
	"github.com/caredai/gstor/apps/server/internal/s3"
	"github.com/caredai/gstor/apps/server/internal/tus"
	"github.com/caredai/gstor/apps/server/internal/vectors"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/proto/gen/go/gstor/admin/v1/adminv1connect"
	"github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1/storagev1connect"
	"github.com/caredai/gstor/libs/transform"
)

// RESTPrefix is where the REST transcoding of the management API lives.
const RESTPrefix = "/v1/"

// PublicHandler returns the handler of the public port: the management
// API and the object data plane, behind the request middleware, and the
// health check.
func (a *App) PublicHandler() (http.Handler, error) {
	server, err := rpc.NewServer()
	if err != nil {
		return nil, err
	}
	storagev1connect.RegisterBucketServiceHandler(server, rpc.Buckets{})
	storagev1connect.RegisterObjectServiceHandler(server, rpc.Objects{
		UploadExpiresIn: int64(a.cfg.UploadSignedURLExpiration.Seconds()),
	})
	mux := http.NewServeMux()
	if err := rpc.Mount(mux, server, RESTPrefix); err != nil {
		return nil, err
	}
	cache := delivery.CachePolicy{
		ETagHeaders: a.cfg.ResponseETagHeaders, SMaxAge: a.cfg.ResponseSMaxAge,
		StaleWhileRevalidate: a.cfg.ResponseStaleWhileRevalidate, StaleIfError: a.cfg.ResponseStaleIfError,
	}
	objects.New(a.env, cache).Register(mux)
	if a.cfg.TransformImgproxyURL != "" {
		render.New(a.env, render.Config{
			ImgproxyURL: a.cfg.TransformImgproxyURL, Timeout: a.cfg.TransformRequestTimeout,
			ETagBuster: a.cfg.TransformEtagBuster, Cache: cache,
			Limits:        transform.Limits{MinSize: a.cfg.TransformLimitMinSize, MaxSize: a.cfg.TransformLimitMaxSize},
			RatePerSecond: a.cfg.RateLimitRenderPerSecond, Burst: a.cfg.RateLimitRenderBurst,
		}).Register(mux)
	}
	cdn.Register(mux, a.env, a.purger)
	mux.HandleFunc("GET "+JWKSPath, PublicJWKS)
	tus.New(a.env, tus.Config{
		Path: a.cfg.TUSPath, PublicURL: a.cfg.ServerPublicURL, Expiry: a.cfg.TUSURLExpiry, BodyIdleTimeout: a.cfg.TUSBodyIdleTimeout,
	}).Register(mux)
	if a.cfg.S3Enabled {
		s3.New(a.env, a.s3Config()).Register(mux)
	}
	if a.cfg.VectorEnabled || a.cfg.TenancyMultiTenant {
		vectors.New(a.env, vectors.Config{
			MultiTenant: a.cfg.TenancyMultiTenant, Engine: a.vectorEngine, Sharder: a.vectorSharder,
			Region: a.cfg.ServerRegion, EnforceRegion: a.cfg.S3EnforceRegion,
			MaxBuckets: a.cfg.VectorMaxBuckets, MaxIndexes: a.cfg.VectorMaxIndexes, Logger: a.logger,
		}).Register(mux)
	}
	if a.icebergCatalog != nil {
		iceberg.New(a.env, iceberg.Config{
			MultiTenant: a.cfg.TenancyMultiTenant, Catalog: a.icebergCatalog, Sharder: a.icebergSharder,
			MaxCatalogs: a.cfg.IcebergMaxCatalogs, MaxNamespaces: a.cfg.IcebergMaxNamespaces,
			MaxTables: a.cfg.IcebergMaxTables, Logger: a.logger,
		}).Register(mux)
	}
	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", Healthz)
	root.Handle("/", a.env.Middleware(mux))
	return a.instrument(root, "public"), nil
}

// AdminHandler returns the handler of the admin port: the tenant service
// of a multi-tenant server and the profiler, behind the admin API keys,
// and the health check and the Prometheus metrics.
func (a *App) AdminHandler() (http.Handler, error) {
	mux := http.NewServeMux()
	server, err := rpc.NewServer(admin.NotFound())
	if err != nil {
		return nil, err
	}
	if a.registry != nil {
		adminv1connect.RegisterTenantServiceHandler(server, admin.NewTenants(a.registry, a.pools))
	}
	adminv1connect.RegisterMaintenanceServiceHandler(server, a.maintenance())
	if err := rpc.Mount(mux, server, RESTPrefix); err != nil {
		return nil, fmt.Errorf("app: admin: %w", err)
	}
	orphans := &admin.Orphans{Open: a.serviceStorage, Logger: a.logger, Now: time.Now}
	orphans.Register(mux)
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", Healthz)
	root.Handle("GET /metrics", a.tel.Metrics)
	root.Handle("/", admin.Auth(a.cfg.AuthAdminAPIKeys, mux))
	return a.instrument(root, "admin"), nil
}

// s3Config returns the S3 protocol settings.
func (a *App) s3Config() s3.Config {
	host := ""
	if u, err := url.Parse(a.cfg.ServerPublicURL); err == nil {
		host = u.Host
	}
	return s3.Config{
		Prefix: a.cfg.S3Prefix, Region: a.cfg.ServerRegion, EnforceRegion: a.cfg.S3EnforceRegion,
		PublicHost: host, AllowForwarded: a.cfg.S3AllowForwardedHeader,
		ForwardedHostHeader: a.cfg.S3NonCanonicalHostHeader,
		Iceberg:             a.icebergTables(),
	}
}
