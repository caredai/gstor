-- The pgvector engine: one table per index in storage_vectors, created by
-- the service role. halfvec needs pgvector 0.7.0.
CREATE EXTENSION IF NOT EXISTS vector;

DO $$
DECLARE
    v text;
BEGIN
    SELECT extversion INTO v FROM pg_extension WHERE extname = 'vector';
    IF string_to_array(v, '.')::int[] < ARRAY[0, 7, 0] THEN
        RAISE EXCEPTION 'pgvector >= 0.7.0 is required for halfvec storage, found %', v;
    END IF;
END
$$;

GRANT USAGE, CREATE ON SCHEMA storage_vectors TO service_role;
