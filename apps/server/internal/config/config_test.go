package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caredai/gstor/apps/server/internal/config"
)

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "gstor.yaml")
	if err := os.WriteFile(file, []byte("database_url: postgres://file\nauth_jwt_secret: s\nserver_port: 9000\nbogus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, warnings, err := config.Load(config.Source{Environ: []string{
		"GSTOR_CONFIG=" + file,
		"GSTOR_DATABASE_URL=postgres://env",
		"GSTOR_RESPONSE_ETAG_HEADERS=if-none-match,if-match",
		"GSTOR_SERVER_SHUTDOWN_TIMEOUT=7s",
		"OTHER=1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL != "postgres://env" {
		t.Errorf("DatabaseURL = %q, want the environment to win", cfg.DatabaseURL)
	}
	if cfg.ServerPort != 9000 {
		t.Errorf("ServerPort = %d, want 9000", cfg.ServerPort)
	}
	if !slices.Equal(cfg.ResponseETagHeaders, []string{"if-none-match", "if-match"}) {
		t.Errorf("ResponseETagHeaders = %q", cfg.ResponseETagHeaders)
	}
	if cfg.ServerShutdownTimeout != 7*time.Second {
		t.Errorf("ServerShutdownTimeout = %v", cfg.ServerShutdownTimeout)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "bogus") {
		t.Errorf("warnings = %q, want one about bogus", warnings)
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"single tenant needs a database", []string{"GSTOR_AUTH_JWT_SECRET=s"}, "database_url"},
		{"single tenant needs a key", []string{"GSTOR_DATABASE_URL=x"}, "auth_jwt_secret"},
		{"multi tenant needs a control database", []string{"GSTOR_TENANCY_MULTI_TENANT=true"}, "control_database_url"},
		{"bad migration strategy", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_TENANCY_MIGRATIONS=never"}, "tenancy_migrations"},
		{"bad port", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_SERVER_PORT=70000"}, "server_port"},
		{"iceberg needs a warehouse", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_ICEBERG_ENABLED=true"}, "iceberg_warehouse"},
		{"bad iceberg auth", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_ICEBERG_CATALOG_AUTH_TYPE=basic"}, "iceberg_catalog_auth_type"},
		{"iceberg token auth needs a token", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_ICEBERG_ENABLED=true", "GSTOR_ICEBERG_WAREHOUSE=wh", "GSTOR_ICEBERG_CATALOG_AUTH_TYPE=token"}, "iceberg_catalog_token"},
		{"bad iceberg detection", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_ICEBERG_BUCKET_DETECTION_MODE=KEY"}, "iceberg_bucket_detection_mode"},
		{"bad iceberg limit", []string{"GSTOR_DATABASE_URL=x", "GSTOR_AUTH_JWT_SECRET=s", "GSTOR_ICEBERG_MAX_TABLES=0"}, "iceberg_max_tables"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := config.Load(config.Source{Environ: tt.env})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load() error = %v, want one naming %s", err, tt.want)
			}
		})
	}
}
