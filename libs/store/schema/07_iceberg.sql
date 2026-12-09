-- Analytics buckets: Iceberg catalogs whose tables live in an upstream
-- Iceberg REST catalog. Only the service role reaches them. A deleted
-- bucket keeps its row, marked deleted_at, until its tables are dropped.
CREATE TABLE storage.buckets_analytics (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name text NOT NULL,
    format text NOT NULL DEFAULT 'ICEBERG',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);

CREATE UNIQUE INDEX buckets_analytics_name ON storage.buckets_analytics (name)
    WHERE deleted_at IS NULL;

CREATE TABLE storage.iceberg_namespaces (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    catalog_id uuid NOT NULL REFERENCES storage.buckets_analytics (id) ON DELETE CASCADE,
    name text COLLATE "C" NOT NULL,
    metadata jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT iceberg_namespaces_name UNIQUE (catalog_id, name)
);

-- A table sits on one shard: an upstream warehouse. A namespace with tables
-- cannot be deleted; deleting a catalog removes both.
CREATE TABLE storage.iceberg_tables (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    catalog_id uuid NOT NULL REFERENCES storage.buckets_analytics (id) ON DELETE CASCADE,
    namespace_id uuid NOT NULL REFERENCES storage.iceberg_namespaces (id),
    name text COLLATE "C" NOT NULL,
    location text NOT NULL,
    remote_table_id text,
    shard_key text NOT NULL,
    shard_id bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT iceberg_tables_name UNIQUE (namespace_id, name),
    CONSTRAINT iceberg_tables_location UNIQUE (location)
);

ALTER TABLE storage.buckets_analytics ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.iceberg_namespaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.iceberg_tables ENABLE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE
    ON storage.buckets_analytics, storage.iceberg_namespaces, storage.iceberg_tables
    TO service_role;
