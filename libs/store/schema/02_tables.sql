-- Buckets.
CREATE TABLE storage.buckets (
    id text PRIMARY KEY,
    name text NOT NULL,
    owner_id text,
    public boolean NOT NULL DEFAULT false,
    file_size_limit bigint,
    allowed_mime_types text[],
    type text NOT NULL DEFAULT 'STANDARD'
        CHECK (type IN ('STANDARD', 'ANALYTICS', 'VECTOR')),
    versioning_status text NOT NULL DEFAULT 'DISABLED'
        CHECK (versioning_status IN ('DISABLED', 'ENABLED', 'SUSPENDED')),
    lifecycle_configuration jsonb,
    lifecycle_configuration_generation uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT buckets_versioning_standard
        CHECK (versioning_status = 'DISABLED' OR type = 'STANDARD'),
    -- A lifecycle configuration and its generation are set together.
    CONSTRAINT buckets_lifecycle_pair
        CHECK ((lifecycle_configuration IS NULL) = (lifecycle_configuration_generation IS NULL)),
    -- A stored configuration has 1 to 1000 rules.
    CONSTRAINT buckets_lifecycle_shape
        CHECK (lifecycle_configuration IS NULL
            OR (jsonb_typeof(lifecycle_configuration -> 'rules') = 'array'
                AND jsonb_array_length(lifecycle_configuration -> 'rules') BETWEEN 1 AND 1000)),
    CONSTRAINT buckets_lifecycle_standard
        CHECK (lifecycle_configuration IS NULL OR type = 'STANDARD')
);

CREATE UNIQUE INDEX buckets_name ON storage.buckets (name);

-- Objects: one row per version. The current version of a key has
-- archived_at NULL; the null version has is_versioned false.
CREATE TABLE storage.objects (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    bucket_id text NOT NULL REFERENCES storage.buckets (id),
    name text COLLATE "C" NOT NULL,
    version text NOT NULL,
    owner_id text,
    metadata jsonb,
    user_metadata jsonb,
    archived_at timestamptz,
    is_delete_marker boolean NOT NULL DEFAULT false,
    is_versioned boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    last_accessed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT objects_version UNIQUE (bucket_id, name, version)
);

CREATE UNIQUE INDEX objects_current ON storage.objects (bucket_id, name)
    WHERE archived_at IS NULL;
CREATE UNIQUE INDEX objects_null_version ON storage.objects (bucket_id, name)
    WHERE NOT is_versioned;
CREATE INDEX objects_versions ON storage.objects (bucket_id, name, archived_at DESC NULLS FIRST, version);
CREATE INDEX objects_noncurrent ON storage.objects (bucket_id, archived_at, name)
    WHERE archived_at IS NOT NULL;
CREATE INDEX objects_created_at ON storage.objects (bucket_id, created_at);
CREATE INDEX objects_updated_at ON storage.objects (bucket_id, updated_at);
-- The search listing matches names without regard to case.
CREATE INDEX objects_name_lower ON storage.objects (bucket_id, (lower(name)) COLLATE "C");

-- Lifecycle execution: one row per bucket that has, or had, lifecycle
-- rules. A run claims the row with a lease, stores its continuation as it
-- goes and schedules the next run in next_run_at.
CREATE TABLE storage.bucket_lifecycle_states (
    bucket_id text PRIMARY KEY REFERENCES storage.buckets (id) ON DELETE CASCADE,
    next_run_at timestamptz,
    claim_id uuid,
    claim_until timestamptz,
    continuation jsonb CHECK (continuation IS NULL OR jsonb_typeof(continuation) = 'object'),
    last_started_at timestamptz,
    last_completed_at timestamptz,
    last_result jsonb,
    failure_count integer NOT NULL DEFAULT 0 CHECK (failure_count >= 0),
    last_error text,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX bucket_lifecycle_states_due ON storage.bucket_lifecycle_states (next_run_at, bucket_id)
    WHERE next_run_at IS NOT NULL;

-- S3 multipart uploads.
CREATE TABLE storage.s3_multipart_uploads (
    id text PRIMARY KEY,
    bucket_id text NOT NULL REFERENCES storage.buckets (id),
    key text COLLATE "C" NOT NULL,
    version text NOT NULL,
    owner_id text,
    in_progress_size bigint NOT NULL DEFAULT 0,
    metadata jsonb,
    user_metadata jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX s3_multipart_uploads_list ON storage.s3_multipart_uploads (bucket_id, key, id);

CREATE TABLE storage.s3_multipart_uploads_parts (
    upload_id text NOT NULL REFERENCES storage.s3_multipart_uploads (id) ON DELETE CASCADE,
    part_number integer NOT NULL CHECK (part_number BETWEEN 1 AND 10000),
    bucket_id text NOT NULL,
    key text COLLATE "C" NOT NULL,
    version text NOT NULL,
    size bigint NOT NULL,
    etag text NOT NULL,
    owner_id text,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (upload_id, part_number)
);

-- Jobs queued with a metadata change: the transactional outbox. A relay
-- moves them to the job queue once the transaction has committed.
CREATE TABLE storage.job_outbox (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind text NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
