-- Path helpers for RLS policies. They are IMMUTABLE SQL functions, so the
-- planner inlines them.
CREATE FUNCTION storage.foldername(name text)
    RETURNS text[]
    LANGUAGE sql
    IMMUTABLE
    PARALLEL SAFE
AS $$
    SELECT (string_to_array(name, '/'))[1 : array_length(string_to_array(name, '/'), 1) - 1]
$$;

CREATE FUNCTION storage.filename(name text)
    RETURNS text
    LANGUAGE sql
    IMMUTABLE
    PARALLEL SAFE
AS $$
    SELECT (string_to_array(name, '/'))[array_length(string_to_array(name, '/'), 1)]
$$;

CREATE FUNCTION storage.extension(name text)
    RETURNS text
    LANGUAGE sql
    IMMUTABLE
    PARALLEL SAFE
AS $$
    SELECT reverse(split_part(reverse((string_to_array(name, '/'))[array_length(string_to_array(name, '/'), 1)]), '.', 1))
$$;

-- The operation of the request, as the store sets it on each transaction.
CREATE FUNCTION storage.operation()
    RETURNS text
    LANGUAGE sql
    STABLE
AS $$
    SELECT current_setting('storage.operation', true)
$$;

-- storage.allow_only_operation reports whether the request's operation is
-- the given one; the "storage." prefix is optional on both sides.
CREATE FUNCTION storage.allow_only_operation(expected_operation text)
    RETURNS boolean
    LANGUAGE sql
    STABLE
AS $$
    SELECT CASE
        WHEN coalesce(expected_operation, '') = '' THEN false
        ELSE coalesce(
            regexp_replace(storage.operation(), '^storage\.', '')
                = regexp_replace(expected_operation, '^storage\.', ''),
            false)
    END
$$;

-- storage.allow_any_operation reports whether the request's operation is
-- one of the given ones.
CREATE FUNCTION storage.allow_any_operation(expected_operations text[])
    RETURNS boolean
    LANGUAGE sql
    STABLE
AS $$
    SELECT EXISTS (
        SELECT
        FROM unnest(expected_operations) AS expected_operation
        WHERE coalesce(expected_operation, '') <> ''
          AND regexp_replace(storage.operation(), '^storage\.', '')
              = regexp_replace(expected_operation, '^storage\.', '')
    )
$$;

-- A bucket never returns to DISABLED, and a DISABLED bucket can only be
-- ENABLED.
CREATE FUNCTION storage.enforce_versioning_status_transition()
    RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.versioning_status = OLD.versioning_status THEN
        RETURN NEW;
    END IF;
    IF NEW.versioning_status = 'DISABLED'
        OR (OLD.versioning_status = 'DISABLED' AND NEW.versioning_status = 'SUSPENDED') THEN
        RAISE EXCEPTION 'Cannot transition bucket versioning status from % to %',
            OLD.versioning_status, NEW.versioning_status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'buckets_versioning_transition';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER enforce_versioning_status_transition
    BEFORE UPDATE OF versioning_status ON storage.buckets
    FOR EACH ROW
    EXECUTE FUNCTION storage.enforce_versioning_status_transition();

-- Lifecycle columns are written by the service role (or the table owner)
-- only. The trigger runs AFTER the row passed the caller's RLS policies,
-- so the store recognizes its error, PST01, as "the caller may update the
-- bucket" when it probes a lifecycle write.
CREATE FUNCTION storage.protect_lifecycle_columns()
    RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    IF current_user::text <> 'service_role'
        AND current_user::text <> (SELECT tableowner FROM pg_tables
                                   WHERE schemaname = 'storage' AND tablename = 'buckets') THEN
        RAISE EXCEPTION 'Only the service role can change the lifecycle configuration'
            USING ERRCODE = 'PST01', CONSTRAINT = 'protect_lifecycle_columns';
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER protect_lifecycle_columns
    AFTER UPDATE OF lifecycle_configuration, lifecycle_configuration_generation ON storage.buckets
    FOR EACH ROW
    EXECUTE FUNCTION storage.protect_lifecycle_columns();

-- Other roles insert buckets without a lifecycle configuration and
-- configure it through the API afterward.
CREATE TRIGGER protect_lifecycle_columns_insert
    AFTER INSERT ON storage.buckets
    FOR EACH ROW
    WHEN (NEW.lifecycle_configuration IS NOT NULL OR NEW.lifecycle_configuration_generation IS NOT NULL)
    EXECUTE FUNCTION storage.protect_lifecycle_columns();

-- A bucket whose lifecycle rules or versioning change is due for a
-- lifecycle run now. The run itself notices a new generation and starts
-- over, and drops the schedule of a bucket without rules.
CREATE FUNCTION storage.wake_lifecycle_state()
    RETURNS trigger
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog
AS $$
BEGIN
    -- A new policy generation fences the run in flight: its claim is
    -- released, so its next progress write, and the delete batch that makes
    -- it, fail. A removed policy also clears the schedule.
    IF TG_OP = 'UPDATE' AND OLD.lifecycle_configuration_generation IS DISTINCT FROM NEW.lifecycle_configuration_generation THEN
        UPDATE storage.bucket_lifecycle_states
        SET claim_id = NULL, claim_until = NULL,
            next_run_at = CASE WHEN NEW.lifecycle_configuration IS NULL THEN NULL ELSE next_run_at END,
            updated_at = clock_timestamp()
        WHERE bucket_id = NEW.id;
    END IF;
    IF NEW.lifecycle_configuration IS NULL OR NEW.versioning_status = 'DISABLED' THEN
        RETURN NULL;
    END IF;
    INSERT INTO storage.bucket_lifecycle_states AS s (bucket_id, next_run_at)
    VALUES (NEW.id, clock_timestamp())
    ON CONFLICT (bucket_id) DO UPDATE
        SET next_run_at = least(s.next_run_at, EXCLUDED.next_run_at), updated_at = clock_timestamp();
    RETURN NULL;
END
$$;

REVOKE ALL ON FUNCTION storage.wake_lifecycle_state() FROM PUBLIC;

CREATE TRIGGER wake_lifecycle_state
    AFTER INSERT OR UPDATE OF lifecycle_configuration_generation, versioning_status ON storage.buckets
    FOR EACH ROW
    EXECUTE FUNCTION storage.wake_lifecycle_state();

-- Statement-level DELETE of buckets and objects outside the API: a DELETE
-- must come from a transaction the store opened, which sets
-- storage.allow_delete_query.
CREATE FUNCTION storage.protect_delete()
    RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    IF coalesce(current_setting('storage.allow_delete_query', true), '') <> 'true' THEN
        RAISE EXCEPTION 'Direct deletion from storage tables is not allowed. Use the Storage API instead.'
            USING HINT = 'This prevents accidental data loss from orphaned objects.',
                  ERRCODE = '42501';
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER protect_buckets_delete
    BEFORE DELETE ON storage.buckets
    FOR EACH STATEMENT
    EXECUTE FUNCTION storage.protect_delete();

CREATE TRIGGER protect_objects_delete
    BEFORE DELETE ON storage.objects
    FOR EACH STATEMENT
    EXECUTE FUNCTION storage.protect_delete();
