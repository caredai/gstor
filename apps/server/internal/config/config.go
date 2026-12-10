package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// EnvPrefix is the prefix of gstor's environment variables.
const EnvPrefix = "GSTOR_"

// FileEnv names the environment variable holding the path of an optional
// YAML settings file; the --config flag overrides it.
const FileEnv = EnvPrefix + "CONFIG"

// Migration strategies of tenant databases.
const (
	// MigrateOnRequest migrates a tenant database when its pool opens.
	MigrateOnRequest = "on_request"
	// MigrateProgressive migrates a tenant database in the background
	// when its pool opens; requests do not wait for it.
	MigrateProgressive = "progressive"
	// MigrateFullFleet migrates every tenant at startup.
	MigrateFullFleet = "full_fleet"
)

// Config holds every server setting.
type Config struct {
	// Server.
	ServerHost string `koanf:"server_host"`
	ServerPort int    `koanf:"server_port"`
	// ServerAdminPort serves the admin API, pprof and metrics; 0 disables
	// it.
	ServerAdminPort int `koanf:"server_admin_port"`
	// ServerRegion is reported in webhook events and S3 responses.
	ServerRegion string `koanf:"server_region"`
	// ServerPublicURL is the external base URL signed URLs are relative to.
	ServerPublicURL string `koanf:"server_public_url"`
	// ServerRequestIDHeader names a header whose value becomes the request
	// ID; empty generates IDs.
	ServerRequestIDHeader string `koanf:"server_request_id_header"`
	// ServerForwardedHostRegexp extracts the tenant ID, its first group,
	// from X-Forwarded-Host in multi-tenant mode.
	ServerForwardedHostRegexp string        `koanf:"server_forwarded_host_regexp"`
	ServerKeepAliveTimeout    time.Duration `koanf:"server_keep_alive_timeout"`
	ServerShutdownTimeout     time.Duration `koanf:"server_shutdown_timeout"`

	// Tenancy.
	TenancyMultiTenant bool   `koanf:"tenancy_multi_tenant"`
	TenancyTenantID    string `koanf:"tenancy_tenant_id"`
	// TenancyEncryptionKey is the base64 AES-256 key of the control
	// database secrets.
	TenancyEncryptionKey string `koanf:"tenancy_encryption_key"`
	// TenancyMigrations is on_request, progressive or full_fleet.
	TenancyMigrations string `koanf:"tenancy_migrations"`
	// TenancyPoolIdleTimeout closes tenant pools unused for that long.
	TenancyPoolIdleTimeout time.Duration `koanf:"tenancy_pool_idle_timeout"`

	// Auth of the single tenant; tenants of a multi-tenant deployment
	// keep theirs in the control database.
	AuthJWTSecret    string `koanf:"auth_jwt_secret"`
	AuthJWTAlgorithm string `koanf:"auth_jwt_algorithm"`
	// AuthJWKS is a JSON Web Key Set verifying user JWTs.
	AuthJWKS       string `koanf:"auth_jwks"`
	AuthAnonKey    string `koanf:"auth_anon_key"`
	AuthServiceKey string `koanf:"auth_service_key"`
	// AuthURLSigningJWK is a private JWK signing URLs; empty signs with the
	// JWT secret.
	AuthURLSigningJWK string `koanf:"auth_url_signing_jwk"`
	// AuthTenantBoundIssuers lists issuer prefixes whose tokens must name
	// the tenant as subject.
	AuthTenantBoundIssuers []string `koanf:"auth_tenant_bound_issuers"`
	// AuthAdminAPIKeys authorize the admin API.
	AuthAdminAPIKeys []string `koanf:"auth_admin_api_keys"`

	// Database of the single tenant.
	DatabaseURL string `koanf:"database_url"`
	// DatabasePoolURL, when set, carries request traffic through a pooler.
	DatabasePoolURL          string        `koanf:"database_pool_url"`
	DatabaseMaxConnections   int           `koanf:"database_max_connections"`
	DatabaseStatementTimeout time.Duration `koanf:"database_statement_timeout"`

	// ControlDatabaseURL holds tenants and River's queues in multi-tenant
	// mode; the queues live in the tenant database otherwise.
	ControlDatabaseURL            string `koanf:"control_database_url"`
	ControlDatabaseMaxConnections int    `koanf:"control_database_max_connections"`

	// Upload.
	UploadFileSizeLimit       int64         `koanf:"upload_file_size_limit"`
	UploadSignedURLExpiration time.Duration `koanf:"upload_signed_url_expiration"`
	UploadLockTimeout         time.Duration `koanf:"upload_lock_timeout"`

	// RequestHardLimitsEnabled caps the keys of one delete-many request at
	// the tenant's delete_objects_limit.
	RequestHardLimitsEnabled bool `koanf:"request_hard_limits_enabled"`

	// Download response caching: the request headers that carry the
	// client's cached ETag, and the s-maxage, stale-while-revalidate and
	// stale-if-error directives in seconds (0 disables each).
	ResponseETagHeaders          []string `koanf:"response_etag_headers"`
	ResponseSMaxAge              int64    `koanf:"response_s_maxage"`
	ResponseStaleWhileRevalidate int64    `koanf:"response_stale_while_revalidate"`
	ResponseStaleIfError         int64    `koanf:"response_stale_if_error"`

	// TUS.
	TUSPath      string        `koanf:"tus_path"`
	TUSPartSize  int64         `koanf:"tus_part_size"`
	TUSURLExpiry time.Duration `koanf:"tus_url_expiry"`
	// TUSBodyIdleTimeout fails a TUS request whose body sends no byte for
	// that long; zero disables it.
	TUSBodyIdleTimeout time.Duration `koanf:"tus_body_idle_timeout"`

	// S3 protocol.
	S3Enabled       bool   `koanf:"s3_enabled"`
	S3Prefix        string `koanf:"s3_prefix"`
	S3EnforceRegion bool   `koanf:"s3_enforce_region"`
	// S3AllowForwardedHeader takes the signed host from the Forwarded
	// header; S3NonCanonicalHostHeader names another header carrying it.
	S3AllowForwardedHeader   bool   `koanf:"s3_allow_forwarded_header"`
	S3NonCanonicalHostHeader string `koanf:"s3_non_canonical_host_header"`
	// S3AccessKeyID and S3SecretAccessKey are the single tenant's static
	// credential, acting as the service role.
	S3AccessKeyID     string `koanf:"s3_access_key_id"`
	S3SecretAccessKey string `koanf:"s3_secret_access_key"`

	// Backend.
	BackendType              string `koanf:"backend_type"`
	BackendFilePath          string `koanf:"backend_file_path"`
	BackendS3Bucket          string `koanf:"backend_s3_bucket"`
	BackendS3Region          string `koanf:"backend_s3_region"`
	BackendS3Endpoint        string `koanf:"backend_s3_endpoint"`
	BackendS3ForcePathStyle  bool   `koanf:"backend_s3_force_path_style"`
	BackendS3AccessKeyID     string `koanf:"backend_s3_access_key_id"`
	BackendS3SecretAccessKey string `koanf:"backend_s3_secret_access_key"`
	BackendS3PartSize        int64  `koanf:"backend_s3_part_size"`
	BackendS3Concurrency     int    `koanf:"backend_s3_concurrency"`

	// Features of the single tenant.
	FeatureImageTransformation bool     `koanf:"feature_image_transformation"`
	FeatureS3Protocol          bool     `koanf:"feature_s3_protocol"`
	FeaturePurgeCache          bool     `koanf:"feature_purge_cache"`
	FeatureObjectVersioning    bool     `koanf:"feature_object_versioning"`
	FeatureDisabledEvents      []string `koanf:"feature_disabled_events"`
	FeatureDeleteObjectsLimit  int      `koanf:"feature_delete_objects_limit"`
	FeatureMaxResolution       float64  `koanf:"feature_max_resolution"`

	// Vector buckets. VectorEnabled serves /vector/ for the single tenant;
	// a multi-tenant server serves it to tenants with the feature. The
	// provider keeps the vectors: pgvector in each tenant database, or s3
	// in Amazon S3 Vectors buckets, the shards, which must exist. Without
	// its own credentials and region S3 Vectors takes the backend's.
	VectorEnabled           bool     `koanf:"vector_enabled"`
	VectorProvider          string   `koanf:"vector_provider"`
	VectorS3Buckets         []string `koanf:"vector_s3_buckets"`
	VectorS3Region          string   `koanf:"vector_s3_region"`
	VectorS3Endpoint        string   `koanf:"vector_s3_endpoint"`
	VectorS3AccessKeyID     string   `koanf:"vector_s3_access_key_id"`
	VectorS3SecretAccessKey string   `koanf:"vector_s3_secret_access_key"`
	// VectorMaxBuckets and VectorMaxIndexes are the quotas of a tenant
	// without its own: vector buckets, and indexes per bucket.
	VectorMaxBuckets int `koanf:"vector_max_buckets"`
	VectorMaxIndexes int `koanf:"vector_max_indexes"`

	// Iceberg catalogs. IcebergEnabled serves /iceberg/ for the single
	// tenant; a multi-tenant server serves it to tenants with the feature.
	// Tables live in an upstream Iceberg REST catalog, such as Amazon S3
	// Tables, on warehouses: IcebergWarehouse for a single tenant, the
	// IcebergShards for many. The catalog is reached with a bearer token
	// or SigV4, by default with the backend's credentials and region.
	IcebergEnabled                bool          `koanf:"iceberg_enabled"`
	IcebergWarehouse              string        `koanf:"iceberg_warehouse"`
	IcebergShards                 []string      `koanf:"iceberg_shards"`
	IcebergCatalogURL             string        `koanf:"iceberg_catalog_url"`
	IcebergCatalogAuthType        string        `koanf:"iceberg_catalog_auth_type"`
	IcebergCatalogToken           string        `koanf:"iceberg_catalog_token"`
	IcebergCatalogRegion          string        `koanf:"iceberg_catalog_region"`
	IcebergCatalogAccessKeyID     string        `koanf:"iceberg_catalog_access_key_id"`
	IcebergCatalogSecretAccessKey string        `koanf:"iceberg_catalog_secret_access_key"`
	IcebergCatalogTimeout         time.Duration `koanf:"iceberg_catalog_timeout"`
	// IcebergMaxCatalogs, IcebergMaxNamespaces and IcebergMaxTables are
	// the quotas of a tenant without its own: analytics buckets,
	// namespaces per bucket and tables per namespace.
	IcebergMaxCatalogs   int `koanf:"iceberg_max_catalogs"`
	IcebergMaxNamespaces int `koanf:"iceberg_max_namespaces"`
	IcebergMaxTables     int `koanf:"iceberg_max_tables"`
	// IcebergBucketDetectionMode is how the S3 protocol recognizes a table
	// location: by the bucket alone (BUCKET) or by the bucket and the
	// first two key segments (FULL_PATH). IcebergS3DeleteEnabled lets it
	// delete table objects.
	IcebergBucketDetectionMode string `koanf:"iceberg_bucket_detection_mode"`
	IcebergS3DeleteEnabled     bool   `koanf:"iceberg_s3_delete_enabled"`

	// Lifecycle. LifecycleEnabled runs noncurrent version expiration;
	// each bucket runs every LifecycleRunInterval, plus a stable jitter of
	// up to a tenth of it, and every tenant's schedule is checked every
	// LifecycleScanInterval in case a wake was lost.
	LifecycleEnabled      bool          `koanf:"lifecycle_enabled"`
	LifecycleRunInterval  time.Duration `koanf:"lifecycle_run_interval"`
	LifecycleScanInterval time.Duration `koanf:"lifecycle_scan_interval"`

	// Telemetry. Metrics are served on the admin port; traces go to
	// TelemetryOTLPEndpoint, an OTLP/HTTP traces URL, when it is set.
	TelemetryOTLPEndpoint     string  `koanf:"telemetry_otlp_endpoint"`
	TelemetryTraceSampleRatio float64 `koanf:"telemetry_trace_sample_ratio"`

	// Jobs.
	JobsEnabled      bool          `koanf:"jobs_enabled"`
	JobsWorkers      int           `koanf:"jobs_workers"`
	JobsPollInterval time.Duration `koanf:"jobs_poll_interval"`

	// Webhooks.
	WebhookURL    string `koanf:"webhook_url"`
	WebhookAPIKey string `koanf:"webhook_api_key"`

	// Image transformation.
	TransformImgproxyURL    string        `koanf:"transform_imgproxy_url"`
	TransformRequestTimeout time.Duration `koanf:"transform_request_timeout"`
	TransformEtagBuster     string        `koanf:"transform_etag_buster"`
	TransformLimitMinSize   int           `koanf:"transform_limit_min_size"`
	TransformLimitMaxSize   int           `koanf:"transform_limit_max_size"`

	// Rate limiting of renders, per tenant.
	RateLimitRenderPerSecond float64 `koanf:"ratelimit_render_per_second"`
	RateLimitRenderBurst     int     `koanf:"ratelimit_render_burst"`

	// CDN purge.
	CDNPurgeURL string `koanf:"cdn_purge_url"`
	CDNPurgeKey string `koanf:"cdn_purge_key"`

	// Logging.
	LogLevel  string `koanf:"log_level"`
	LogFormat string `koanf:"log_format"`
}

// Iceberg catalog authentication and table detection.
const (
	IcebergAuthSigV4    = "sigv4"
	IcebergAuthToken    = "token"
	IcebergDetectBucket = "BUCKET"
	IcebergDetectPath   = "FULL_PATH"
)

// Vector providers.
const (
	VectorPGVector = "pgvector"
	VectorS3       = "s3"
)

// Defaults returns the settings used when nothing overrides them.
func Defaults() Config {
	return Config{
		ServerHost:                    "0.0.0.0",
		ServerPort:                    5000,
		ServerAdminPort:               5001,
		ServerRegion:                  "not-specified",
		ServerForwardedHostRegexp:     `^([a-z0-9][a-z0-9-]*)\.`,
		ServerKeepAliveTimeout:        61 * time.Second,
		ServerShutdownTimeout:         30 * time.Second,
		TenancyTenantID:               "storage-single-tenant",
		TenancyMigrations:             MigrateOnRequest,
		TenancyPoolIdleTimeout:        5 * time.Minute,
		AuthJWTAlgorithm:              "HS256",
		DatabaseMaxConnections:        20,
		DatabaseStatementTimeout:      30 * time.Second,
		ControlDatabaseMaxConnections: 10,
		UploadFileSizeLimit:           50 << 20,
		ResponseETagHeaders:           []string{"if-none-match"},
		UploadSignedURLExpiration:     2 * time.Hour,
		UploadLockTimeout:             5 * time.Second,
		TUSPath:                       "/upload/resumable",
		TUSPartSize:                   50 << 20,
		TUSURLExpiry:                  time.Hour,
		TUSBodyIdleTimeout:            time.Minute,
		S3Enabled:                     true,
		S3Prefix:                      "/s3",
		VectorProvider:                VectorPGVector,
		VectorMaxBuckets:              10,
		VectorMaxIndexes:              20,
		IcebergCatalogURL:             "https://s3tables.ap-southeast-1.amazonaws.com/iceberg/v1",
		IcebergCatalogAuthType:        IcebergAuthSigV4,
		IcebergCatalogTimeout:         time.Minute,
		IcebergMaxCatalogs:            2,
		IcebergMaxNamespaces:          25,
		IcebergMaxTables:              10,
		IcebergBucketDetectionMode:    IcebergDetectBucket,
		BackendType:                   "file",
		BackendFilePath:               "./data",
		BackendS3PartSize:             16 << 20,
		BackendS3Concurrency:          4,
		FeatureS3Protocol:             true,
		FeatureDeleteObjectsLimit:     1000,
		LifecycleEnabled:              true,
		LifecycleRunInterval:          24 * time.Hour,
		LifecycleScanInterval:         time.Hour,
		TelemetryTraceSampleRatio:     1,
		JobsEnabled:                   true,
		JobsWorkers:                   10,
		JobsPollInterval:              time.Second,
		TransformRequestTimeout:       15 * time.Second,
		TransformLimitMinSize:         1,
		TransformLimitMaxSize:         2000,
		RateLimitRenderPerSecond:      0,
		LogLevel:                      "info",
		LogFormat:                     "json",
	}
}

// Source says where to read settings from.
type Source struct {
	// File is the YAML file; empty reads the file GSTOR_CONFIG names, if
	// any.
	File string
	// Environ replaces os.Environ.
	Environ []string
}

// Load reads the settings, checks them and returns them with warnings
// about unknown keys.
func Load(src Source) (Config, []string, error) {
	environ := src.Environ
	if environ == nil {
		environ = os.Environ()
	}
	path := src.File
	if path == "" {
		for _, kv := range environ {
			if v, ok := strings.CutPrefix(kv, FileEnv+"="); ok {
				path = v
			}
		}
	}
	k := koanf.New("\x00")
	if path != "" {
		if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
			return Config{}, nil, fmt.Errorf("config: read %s: %w", path, err)
		}
	}
	if err := k.Load(env.Provider("\x00", env.Opt{
		Prefix:      EnvPrefix,
		EnvironFunc: func() []string { return environ },
		TransformFunc: func(key, v string) (string, any) {
			if key == FileEnv {
				return "", nil
			}
			return strings.ToLower(strings.TrimPrefix(key, EnvPrefix)), v
		},
	}), nil); err != nil {
		return Config{}, nil, fmt.Errorf("config: read environment: %w", err)
	}
	cfg := Defaults()
	if err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{DecoderConfig: &mapstructure.DecoderConfig{
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToSliceHookFunc(","),
		),
		WeaklyTypedInput: true,
		Result:           &cfg,
		TagName:          "koanf",
	}}); err != nil {
		return Config{}, nil, fmt.Errorf("config: %w", err)
	}
	known := keys()
	var warnings []string
	for _, key := range slices.Sorted(maps.Keys(k.All())) {
		if !known[key] {
			warnings = append(warnings, fmt.Sprintf("unknown setting %q", key))
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, warnings, err
	}
	return cfg, warnings, nil
}

func keys() map[string]bool {
	out := map[string]bool{}
	t := reflect.TypeFor[Config]()
	for i := range t.NumField() {
		out[t.Field(i).Tag.Get("koanf")] = true
	}
	return out
}

// Validate checks the settings.
func (c *Config) Validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	check(c.ServerPort > 0 && c.ServerPort < 65536, "server_port %d is out of range", c.ServerPort)
	check(c.ServerAdminPort >= 0 && c.ServerAdminPort < 65536, "server_admin_port %d is out of range", c.ServerAdminPort)
	if c.TenancyMultiTenant {
		check(c.ControlDatabaseURL != "", "control_database_url is required in multi-tenant mode")
		_, err := c.EncryptionKey()
		check(err == nil, "tenancy_encryption_key: %v", err)
		re, err := regexp.Compile(c.ServerForwardedHostRegexp)
		check(err == nil && re.NumSubexp() >= 1, "server_forwarded_host_regexp must compile and have a group")
		check(len(c.AuthAdminAPIKeys) > 0, "auth_admin_api_keys is required in multi-tenant mode")
	} else {
		check(c.DatabaseURL != "", "database_url is required")
		check(c.AuthJWTSecret != "" || c.AuthJWKS != "", "auth_jwt_secret or auth_jwks is required")
		check(c.AuthJWKS == "" || json.Valid([]byte(c.AuthJWKS)), "auth_jwks is not JSON")
	}
	switch c.TenancyMigrations {
	case MigrateOnRequest, MigrateProgressive, MigrateFullFleet:
	default:
		check(false, "tenancy_migrations %q: want on_request, progressive or full_fleet", c.TenancyMigrations)
	}
	switch c.BackendType {
	case "file":
		check(c.BackendFilePath != "", "backend_file_path is required for the file backend")
	case "s3":
		check(c.BackendS3Bucket != "", "backend_s3_bucket is required for the S3 backend")
	default:
		check(false, "backend_type %q: want file or s3", c.BackendType)
	}
	check(c.S3Prefix == "" || strings.HasPrefix(c.S3Prefix, "/") && !strings.HasSuffix(c.S3Prefix, "/"),
		"s3_prefix %q must start and not end with /", c.S3Prefix)
	switch c.VectorProvider {
	case VectorPGVector:
	case VectorS3:
		check(len(c.VectorS3Buckets) > 0, "vector_s3_buckets is required for the s3 vector provider")
	default:
		check(false, "vector_provider %q: want pgvector or s3", c.VectorProvider)
	}
	check(c.VectorMaxBuckets > 0 && c.VectorMaxIndexes > 0, "vector_max_buckets and vector_max_indexes must be positive")
	if c.IcebergEnabled || c.TenancyMultiTenant {
		check(c.IcebergCatalogURL != "", "iceberg_catalog_url is required")
	}
	if c.IcebergEnabled && !c.TenancyMultiTenant {
		check(c.IcebergWarehouse != "", "iceberg_warehouse is required for a single tenant")
	}
	switch c.IcebergCatalogAuthType {
	case IcebergAuthSigV4:
	case IcebergAuthToken:
		check(c.IcebergCatalogToken != "" || !c.IcebergEnabled && !c.TenancyMultiTenant,
			"iceberg_catalog_token is required for token authentication")
	default:
		check(false, "iceberg_catalog_auth_type %q: want sigv4 or token", c.IcebergCatalogAuthType)
	}
	check(c.IcebergBucketDetectionMode == IcebergDetectBucket || c.IcebergBucketDetectionMode == IcebergDetectPath,
		"iceberg_bucket_detection_mode %q: want BUCKET or FULL_PATH", c.IcebergBucketDetectionMode)
	check(c.IcebergMaxCatalogs > 0 && c.IcebergMaxNamespaces > 0 && c.IcebergMaxTables > 0,
		"iceberg_max_catalogs, iceberg_max_namespaces and iceberg_max_tables must be positive")
	check(c.TUSPartSize >= 5<<20, "tus_part_size must be at least 5 MiB")
	check(c.TUSURLExpiry > 0, "tus_url_expiry must be positive")
	check(c.TUSBodyIdleTimeout >= 0, "tus_body_idle_timeout must not be negative")
	check(strings.HasPrefix(c.TUSPath, "/") && !strings.HasSuffix(c.TUSPath, "/"),
		"tus_path %q must start and not end with /", c.TUSPath)
	check(c.TransformRequestTimeout > 0, "transform_request_timeout must be positive")
	check(c.LifecycleRunInterval >= time.Hour, "lifecycle_run_interval must be at least an hour")
	check(c.TelemetryTraceSampleRatio >= 0 && c.TelemetryTraceSampleRatio <= 1,
		"telemetry_trace_sample_ratio must be between 0 and 1")
	check(c.LifecycleScanInterval >= time.Minute, "lifecycle_scan_interval must be at least a minute")
	check(c.TransformLimitMinSize >= 1 && c.TransformLimitMaxSize >= c.TransformLimitMinSize,
		"transform_limit_min_size must be at least 1 and at most transform_limit_max_size")
	check(c.RateLimitRenderPerSecond >= 0 && c.RateLimitRenderBurst >= 0, "ratelimit_render settings must not be negative")
	check(c.UploadFileSizeLimit > 0, "upload_file_size_limit must be positive")
	check(c.ResponseSMaxAge >= 0 && c.ResponseStaleWhileRevalidate >= 0 && c.ResponseStaleIfError >= 0,
		"response cache directives must not be negative")
	switch c.LogFormat {
	case "json", "text":
	default:
		check(false, "log_format %q: want json or text", c.LogFormat)
	}
	if len(errs) > 0 {
		return fmt.Errorf("config: %w", errors.Join(errs...))
	}
	return nil
}

// EncryptionKey decodes the control database key.
func (c *Config) EncryptionKey() ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(c.TenancyEncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("not base64: %w", err)
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("got %d bytes, want 32", len(b))
	}
	return b, nil
}
