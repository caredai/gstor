package store

import (
	"context"
	"embed"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store/internal/migrate"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// SchemaVersion is the version of the schema Migrate applies.
const SchemaVersion = 1

var schema = migrate.Set{
	Schema:  "storage",
	Lock:    0x6773746f72, // "gstor"
	Version: SchemaVersion,
	FS:      schemaFS,
	Pattern: "schema/*.sql",
}

// Schema returns the schema's SQL files in the order they apply.
func Schema() ([]string, error) { return schema.Files() }

//go:embed vector_schema/*.sql
var vectorSchemaFS embed.FS

// VectorSchemaVersion is the version of the pgvector schema MigrateVectors
// applies.
const VectorSchemaVersion = 1

var vectorSchema = migrate.Set{
	Schema:  "storage_vectors",
	Lock:    0x6773746f7276, // "gstorv"
	Version: VectorSchemaVersion,
	FS:      vectorSchemaFS,
	Pattern: "vector_schema/*.sql",
}

// MigrateVectors prepares the database of pool for the pgvector engine:
// the vector extension and the storage_vectors schema. The migrating user
// must be allowed to create the extension.
func MigrateVectors(ctx context.Context, pool *pgxpool.Pool) error {
	err := migrate.Apply(ctx, pool, vectorSchema)
	if errors.Is(err, migrate.ErrMismatch) {
		return core.DatabaseSchemaMismatch(err.Error())
	}
	return err
}

// Migrate brings the database of pool to SchemaVersion. Concurrent calls
// serialize on an advisory lock; a database at the current version is left
// alone. A database whose version 1 was applied from other content fails
// with DatabaseSchemaMismatch: before the first release the schema changes
// in place, so such a database must be recreated.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	err := migrate.Apply(ctx, pool, schema)
	if errors.Is(err, migrate.ErrMismatch) {
		return core.DatabaseSchemaMismatch(err.Error())
	}
	return err
}
