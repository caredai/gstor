package control

import (
	"context"
	"embed"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/store/internal/migrate"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// SchemaVersion is the version of the schema Migrate applies.
const SchemaVersion = 1

var schema = migrate.Set{
	Schema:  "control",
	Lock:    0x67737463746c, // "gstctl"
	Version: SchemaVersion,
	FS:      schemaFS,
	Pattern: "schema/*.sql",
}

// Migrate brings the control database of pool to SchemaVersion, like
// store.Migrate does for a tenant database.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if err := migrate.Apply(ctx, pool, schema); err != nil {
		return fmt.Errorf("control: migrate: %w", err)
	}
	return nil
}
