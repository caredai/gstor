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
    -- active signs URLs; standby is published and verifies but does not
    -- sign yet; retired verifies the URLs it signed.
    state text NOT NULL CHECK (state IN ('active', 'standby', 'retired')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, kid)
);
CREATE UNIQUE INDEX signing_keys_active ON control.signing_keys (tenant_id) WHERE state = 'active';
CREATE UNIQUE INDEX signing_keys_standby ON control.signing_keys (tenant_id) WHERE state = 'standby';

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

-- Shards: the engine buckets and warehouses that host tenants' vector
-- indexes and Iceberg tables. Each has capacity slots; a resource holds a
-- slot through a reservation, pending until the resource exists and then
-- confirmed. A pending reservation whose lease ran out holds nothing.
CREATE TABLE control.shards (
    id bigserial PRIMARY KEY,
    kind text NOT NULL,
    shard_key text NOT NULL,
    capacity integer NOT NULL DEFAULT 10000,
    next_slot integer NOT NULL DEFAULT 0,
    status text NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'draining', 'disabled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT shards_key UNIQUE (kind, shard_key),
    CONSTRAINT shards_capacity CHECK (capacity >= next_slot)
);

CREATE TABLE control.shard_slots (
    shard_id bigint NOT NULL REFERENCES control.shards (id) ON DELETE CASCADE,
    slot_no integer NOT NULL,
    tenant_id text,
    -- Set once the slot's reservation is confirmed.
    resource_id text,
    PRIMARY KEY (shard_id, slot_no)
);
CREATE INDEX shard_slots_resource ON control.shard_slots (tenant_id, resource_id)
    WHERE resource_id IS NOT NULL;
CREATE INDEX shard_slots_free ON control.shard_slots (shard_id, slot_no)
    WHERE resource_id IS NULL;

CREATE TABLE control.shard_reservations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind text NOT NULL,
    tenant_id text NOT NULL,
    resource_id text NOT NULL,
    shard_id bigint NOT NULL,
    slot_no integer NOT NULL,
    status text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'confirmed', 'cancelled')),
    lease_expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT shard_reservations_slot UNIQUE (shard_id, slot_no),
    CONSTRAINT shard_reservations_resource UNIQUE (tenant_id, kind, resource_id),
    FOREIGN KEY (shard_id, slot_no) REFERENCES control.shard_slots (shard_id, slot_no)
        ON DELETE RESTRICT
);
