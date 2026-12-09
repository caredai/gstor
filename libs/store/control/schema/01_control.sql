-- The control database of a multi-tenant deployment: the tenant registry,
-- per-tenant S3 credentials and URL-signing keys. Secrets are stored
-- encrypted with AES-GCM by the application (control.Cipher); the database
-- never sees them in clear.

CREATE SCHEMA IF NOT EXISTS control;

CREATE TABLE control.tenants (
    id text PRIMARY KEY CHECK (id ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    database_url bytea NOT NULL,
    database_pool_url bytea,
    max_connections integer CHECK (max_connections > 0),
    jwt_secret bytea NOT NULL,
    jwks bytea,
    anon_key bytea NOT NULL,
    service_key bytea NOT NULL,
    file_size_limit bigint NOT NULL DEFAULT 52428800 CHECK (file_size_limit > 0),
    delete_objects_limit integer NOT NULL DEFAULT 1000 CHECK (delete_objects_limit > 0),
    feature_image_transformation boolean NOT NULL DEFAULT false,
    image_transformation_max_resolution double precision,
    feature_s3_protocol boolean NOT NULL DEFAULT true,
    feature_purge_cache boolean NOT NULL DEFAULT false,
    feature_object_versioning boolean NOT NULL DEFAULT false,
    feature_iceberg_catalog boolean NOT NULL DEFAULT false,
    feature_iceberg_catalog_max_catalogs integer,
    feature_iceberg_catalog_max_namespaces integer,
    feature_iceberg_catalog_max_tables integer,
    feature_vector_buckets boolean NOT NULL DEFAULT false,
    feature_vector_buckets_max_buckets integer,
    feature_vector_buckets_max_indexes integer,
    disable_events text[] NOT NULL DEFAULT '{}',
    migrations_version integer,
    migrations_status text CHECK (migrations_status IN ('COMPLETED', 'FAILED', 'FAILED_STALE')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE control.s3_credentials (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id text NOT NULL REFERENCES control.tenants (id) ON DELETE CASCADE,
    access_key text NOT NULL UNIQUE,
    secret_key bytea NOT NULL,
    description text NOT NULL,
    claims jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX s3_credentials_tenant ON control.s3_credentials (tenant_id, created_at);

CREATE TABLE control.signing_keys (
    tenant_id text NOT NULL REFERENCES control.tenants (id) ON DELETE CASCADE,
    kid text NOT NULL,
    alg text NOT NULL CHECK (alg IN ('HS512', 'ES256')),
    jwk bytea NOT NULL,
    active boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, kid)
);
CREATE UNIQUE INDEX signing_keys_active ON control.signing_keys (tenant_id) WHERE active;

-- Every change to a tenant, its credentials or its keys notifies the
-- servers, which drop their cached copies.
CREATE FUNCTION control.notify_tenant_change() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    r jsonb := to_jsonb(CASE TG_OP WHEN 'DELETE' THEN OLD ELSE NEW END);
BEGIN
    PERFORM pg_notify('gstor_tenant_changes', coalesce(r ->> 'tenant_id', r ->> 'id'));
    RETURN NULL;
END $$;

CREATE FUNCTION control.touch_updated_at() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END $$;

CREATE TRIGGER tenants_updated_at BEFORE UPDATE ON control.tenants
    FOR EACH ROW EXECUTE FUNCTION control.touch_updated_at();
CREATE TRIGGER tenants_notify AFTER INSERT OR UPDATE OR DELETE ON control.tenants
    FOR EACH ROW EXECUTE FUNCTION control.notify_tenant_change();
CREATE TRIGGER s3_credentials_notify AFTER INSERT OR UPDATE OR DELETE ON control.s3_credentials
    FOR EACH ROW EXECUTE FUNCTION control.notify_tenant_change();
CREATE TRIGGER signing_keys_notify AFTER INSERT OR UPDATE OR DELETE ON control.signing_keys
    FOR EACH ROW EXECUTE FUNCTION control.notify_tenant_change();
