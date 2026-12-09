-- storage.name_successor returns the smallest string greater than every
-- string that starts with p in C collation: p with its last character
-- incremented.
CREATE FUNCTION storage.name_successor(p text)
    RETURNS text
    LANGUAGE sql
    IMMUTABLE
    PARALLEL SAFE
AS $$
    SELECT left(p, -1) || chr(ascii(right(p, 1)) + 1)
$$;

-- storage.list_objects lists a bucket in name order for one page: at most
-- p_limit + 1 rows. With a delimiter (and not p_exact), the names under a
-- common prefix yield only their first row, and the scan then skips past
-- the prefix, so a page costs one index probe per returned row.
--
-- Rows of one name come current first, then noncurrent rows newest first.
-- A page resumes after p_start_after, and, when p_after_version is set,
-- after the row (p_after_archived_at, p_after_version) of that name, where
-- 'infinity' stands for the current row. A p_start_after ending with the
-- delimiter is a common prefix: its names are skipped.
CREATE FUNCTION storage.list_objects(
    p_bucket_id text,
    p_prefix text,
    p_delimiter text,
    p_limit integer,
    p_start_after text,
    p_descending boolean,
    p_noncurrent text,
    p_delete_markers text,
    p_after_archived_at timestamptz,
    p_after_version text,
    p_exact boolean
)
    RETURNS SETOF storage.objects
    LANGUAGE plpgsql
    STABLE
AS $$
DECLARE
    v_row storage.objects;
    v_count integer := 0;
    v_folding boolean := coalesce(p_delimiter, '') <> '' AND NOT p_exact;
    -- Names lie in [v_from, v_to).
    v_from text := coalesce(p_prefix, '');
    v_to text;
    -- The previous name (exclusive), and whether to resume within it.
    v_after text := coalesce(p_start_after, '');
    v_mid boolean := coalesce(p_after_version, '') <> '' AND p_after_archived_at IS NOT NULL;
    v_after_at timestamptz := date_trunc('milliseconds', p_after_archived_at);
    v_after_version text := coalesce(p_after_version, '');
    v_pos integer;
    v_common text;
BEGIN
    IF p_exact THEN
        v_to := v_from || chr(1);
    ELSIF v_from = '' THEN
        v_to := chr(1114111);
    ELSE
        v_to := storage.name_successor(v_from);
    END IF;

    IF v_folding AND v_after <> '' AND right(v_after, length(p_delimiter)) = p_delimiter
        AND starts_with(v_after, v_from) THEN
        IF p_descending THEN
            v_to := least(v_to, v_after);
        ELSE
            v_from := greatest(v_from, storage.name_successor(v_after));
        END IF;
        v_after := '';
        v_mid := false;
    END IF;

    WHILE v_count <= p_limit LOOP
        IF p_descending THEN
            SELECT * INTO v_row
            FROM storage.objects o
            WHERE o.bucket_id = p_bucket_id
              AND o.name >= v_from AND o.name < v_to
              AND (v_after = '' OR o.name < v_after
                   OR (v_mid AND o.name = v_after
                       AND (coalesce(date_trunc('milliseconds', o.archived_at), 'infinity') < v_after_at
                            OR (coalesce(date_trunc('milliseconds', o.archived_at), 'infinity') = v_after_at
                                AND o.version > v_after_version))))
              AND (p_noncurrent <> 'exclude' OR o.archived_at IS NULL)
              AND (p_noncurrent <> 'only' OR o.archived_at IS NOT NULL)
              AND (p_delete_markers <> 'exclude' OR NOT o.is_delete_marker)
              AND (p_delete_markers <> 'only' OR o.is_delete_marker)
            ORDER BY o.name DESC,
                     coalesce(date_trunc('milliseconds', o.archived_at), 'infinity') DESC,
                     o.version
            LIMIT 1;
        ELSE
            SELECT * INTO v_row
            FROM storage.objects o
            WHERE o.bucket_id = p_bucket_id
              AND o.name >= v_from AND o.name < v_to
              AND (v_after = '' OR o.name > v_after
                   OR (v_mid AND o.name = v_after
                       AND (coalesce(date_trunc('milliseconds', o.archived_at), 'infinity') < v_after_at
                            OR (coalesce(date_trunc('milliseconds', o.archived_at), 'infinity') = v_after_at
                                AND o.version > v_after_version))))
              AND (p_noncurrent <> 'exclude' OR o.archived_at IS NULL)
              AND (p_noncurrent <> 'only' OR o.archived_at IS NOT NULL)
              AND (p_delete_markers <> 'exclude' OR NOT o.is_delete_marker)
              AND (p_delete_markers <> 'only' OR o.is_delete_marker)
            ORDER BY o.name,
                     coalesce(date_trunc('milliseconds', o.archived_at), 'infinity') DESC,
                     o.version
            LIMIT 1;
        END IF;
        EXIT WHEN NOT FOUND;

        RETURN NEXT v_row;
        v_count := v_count + 1;

        v_common := NULL;
        IF v_folding THEN
            v_pos := strpos(substr(v_row.name, length(p_prefix) + 1), p_delimiter);
            IF v_pos > 0 THEN
                v_common := left(v_row.name, length(p_prefix) + v_pos + length(p_delimiter) - 1);
            END IF;
        END IF;

        IF v_common IS NOT NULL THEN
            IF p_descending THEN
                v_to := v_common;
            ELSE
                v_from := storage.name_successor(v_common);
            END IF;
            v_after := '';
            v_mid := false;
        ELSE
            v_after := v_row.name;
            v_mid := p_noncurrent <> 'exclude';
            v_after_at := coalesce(date_trunc('milliseconds', v_row.archived_at), 'infinity');
            v_after_version := v_row.version;
        END IF;
    END LOOP;
END
$$;

-- storage.list_objects_by_time lists a bucket ordered by created_at or
-- updated_at, then name, then version, for one page: at most p_limit + 1
-- rows. With a delimiter, the names under each common prefix fold into one
-- row (is_prefix) whose timestamps are the earliest created_at under it.
CREATE FUNCTION storage.list_objects_by_time(
    p_bucket_id text,
    p_prefix text,
    p_delimiter text,
    p_limit integer,
    p_sort_column text,
    p_descending boolean,
    p_start_after text,
    p_sort_column_after timestamptz,
    p_after_version text,
    p_noncurrent text,
    p_delete_markers text
)
    RETURNS TABLE (
        is_prefix boolean,
        id uuid,
        bucket_id text,
        name text,
        version text,
        owner_id text,
        metadata jsonb,
        user_metadata jsonb,
        archived_at timestamptz,
        is_delete_marker boolean,
        is_versioned boolean,
        created_at timestamptz,
        updated_at timestamptz,
        last_accessed_at timestamptz
    )
    LANGUAGE plpgsql
    STABLE
AS $$
DECLARE
    v_column text := CASE WHEN p_sort_column = 'created_at' THEN 'created_at' ELSE 'updated_at' END;
    v_order text := CASE WHEN p_descending THEN 'DESC' ELSE 'ASC' END;
    v_op text := CASE WHEN p_descending THEN '<' ELSE '>' END;
    v_prefix text := coalesce(p_prefix, '');
    v_to text;
BEGIN
    IF p_noncurrent NOT IN ('only', 'include') THEN
        p_after_version := '';
    END IF;
    v_to := CASE WHEN v_prefix = '' THEN chr(1114111) ELSE storage.name_successor(v_prefix) END;
    RETURN QUERY EXECUTE format($sql$
        WITH rows AS (
            SELECT o.*,
                   CASE WHEN $3 <> '' AND strpos(substr(o.name, length($2) + 1), $3) > 0
                        THEN left(o.name, length($2) + strpos(substr(o.name, length($2) + 1), $3) + length($3) - 1)
                   END AS common_prefix
            FROM storage.objects o
            WHERE o.bucket_id = $1
              AND o.name >= $2 AND o.name < $11
              AND ($9 <> 'exclude' OR o.archived_at IS NULL)
              AND ($9 <> 'only' OR o.archived_at IS NOT NULL)
              AND ($10 <> 'exclude' OR NOT o.is_delete_marker)
              AND ($10 <> 'only' OR o.is_delete_marker)
        ),
        entries AS (
            SELECT true AS is_prefix, NULL::uuid AS id, $1 AS bucket_id, r.common_prefix AS name,
                   ''::text AS version, NULL::text AS owner_id, NULL::jsonb AS metadata,
                   NULL::jsonb AS user_metadata, NULL::timestamptz AS archived_at,
                   false AS is_delete_marker, false AS is_versioned,
                   min(r.created_at) AS created_at, min(r.created_at) AS updated_at,
                   min(r.created_at) AS last_accessed_at
            FROM rows r
            WHERE r.common_prefix IS NOT NULL
            GROUP BY r.common_prefix
            UNION ALL
            SELECT false, r.id, r.bucket_id, r.name, r.version, r.owner_id, r.metadata,
                   r.user_metadata, r.archived_at, r.is_delete_marker, r.is_versioned,
                   r.created_at, r.updated_at, r.last_accessed_at
            FROM rows r
            WHERE r.common_prefix IS NULL
        )
        SELECT *
        FROM entries e
        WHERE $6 IS NULL
           OR ROW(date_trunc('milliseconds', e.%1$I), e.name COLLATE "C", %4$s)
              %3$s ROW(date_trunc('milliseconds', $6), $5 COLLATE "C", $7)
        ORDER BY date_trunc('milliseconds', e.%1$I) %2$s, e.name COLLATE "C" %2$s, %4$s %2$s
        LIMIT $4 + 1
    $sql$, v_column, v_order, v_op,
        CASE WHEN p_noncurrent IN ('only', 'include') THEN 'e.version' ELSE '''''::text' END)
    USING p_bucket_id, v_prefix, coalesce(p_delimiter, ''), p_limit, coalesce(p_start_after, ''),
          p_sort_column_after, coalesce(p_after_version, ''), ''::text, coalesce(p_noncurrent, 'exclude'),
          coalesce(p_delete_markers, 'exclude'), v_to;
END
$$;


-- storage.search_objects lists one level of a bucket under p_prefix, paged
-- by offset, for the search listing. Names match p_prefix || p_search
-- without regard to case. A name with a further '/' after the match folds
-- into a folder (is_prefix), named up to that '/'; folders and objects are
-- named relative to p_prefix. Folders differing only in case fold into one.
--
-- By name, folders and objects interleave in the order of their lowercased
-- names, a folder sorting as its name followed by '/'. By another column,
-- folders come first in name order, then the objects. Rows of one name come
-- current first, then noncurrent rows newest first. A folder's timestamps
-- are the earliest created_at under it.
--
-- With p_exact, only the name p_prefix is listed, unfolded and named in
-- full, and p_search must occur in it.
CREATE FUNCTION storage.search_objects(
    p_bucket_id text,
    p_prefix text,
    p_search text,
    p_limit integer,
    p_offset integer,
    p_sort_column text,
    p_descending boolean,
    p_noncurrent text,
    p_delete_markers text,
    p_exact boolean
)
    RETURNS TABLE (
        is_prefix boolean,
        id uuid,
        bucket_id text,
        name text,
        version text,
        owner_id text,
        metadata jsonb,
        user_metadata jsonb,
        archived_at timestamptz,
        is_delete_marker boolean,
        is_versioned boolean,
        created_at timestamptz,
        updated_at timestamptz,
        last_accessed_at timestamptz
    )
    LANGUAGE plpgsql
    STABLE
AS $$
DECLARE
    v_column text := CASE p_sort_column
        WHEN 'created_at' THEN 'created_at'
        WHEN 'updated_at' THEN 'updated_at'
        WHEN 'last_accessed_at' THEN 'last_accessed_at'
        ELSE 'name' END;
    v_order text := CASE WHEN p_descending THEN 'DESC' ELSE 'ASC' END;
    v_prefix text := coalesce(p_prefix, '');
    v_match text := coalesce(p_prefix, '') || coalesce(p_search, '');
    v_lower text := lower(coalesce(p_prefix, '') || coalesce(p_search, ''));
BEGIN
    IF p_exact THEN
        RETURN QUERY EXECUTE format($sql$
            SELECT false, o.id, o.bucket_id, o.name, o.version, o.owner_id, o.metadata,
                   o.user_metadata, o.archived_at, o.is_delete_marker, o.is_versioned,
                   o.created_at, o.updated_at, o.last_accessed_at
            FROM storage.objects o
            WHERE o.bucket_id = $1
              AND o.name = $2
              AND strpos(lower(o.name), lower($3)) > 0
              AND ($4 <> 'exclude' OR o.archived_at IS NULL)
              AND ($4 <> 'only' OR o.archived_at IS NOT NULL)
              AND ($5 <> 'exclude' OR NOT o.is_delete_marker)
              AND ($5 <> 'only' OR o.is_delete_marker)
            ORDER BY o.%1$I %2$s, o.archived_at DESC, o.version
            LIMIT $6 OFFSET $7
        $sql$, v_column, v_order)
        USING p_bucket_id, v_prefix, coalesce(p_search, ''), coalesce(p_noncurrent, 'exclude'),
              coalesce(p_delete_markers, 'exclude'), p_limit, p_offset;
        RETURN;
    END IF;
    RETURN QUERY EXECUTE format($sql$
        WITH rows AS (
            SELECT o.*,
                   strpos(substr(o.name, length($3) + 1), '/') AS slash
            FROM storage.objects o
            WHERE o.bucket_id = $1
              AND lower(o.name) COLLATE "C" >= $4
              AND ($4 = '' OR lower(o.name) COLLATE "C" < storage.name_successor($4))
              AND starts_with(lower(o.name), $4)
              AND ($5 <> 'exclude' OR o.archived_at IS NULL)
              AND ($5 <> 'only' OR o.archived_at IS NOT NULL)
              AND ($6 <> 'exclude' OR NOT o.is_delete_marker)
              AND ($6 <> 'only' OR o.is_delete_marker)
        ),
        folders AS (
            SELECT substr(r.name, length($2) + 1, length($3) - length($2) + r.slash - 1) AS folder,
                   r.created_at
            FROM rows r
            WHERE r.slash > 0
        ),
        entries AS (
            SELECT true AS is_prefix, NULL::uuid AS id, $1 AS bucket_id, min(f.folder) AS name,
                   ''::text AS version, NULL::text AS owner_id, NULL::jsonb AS metadata,
                   NULL::jsonb AS user_metadata, NULL::timestamptz AS archived_at,
                   false AS is_delete_marker, false AS is_versioned,
                   min(f.created_at) AS created_at, min(f.created_at) AS updated_at,
                   min(f.created_at) AS last_accessed_at,
                   lower(min(f.folder)) || '/' AS sort_key
            FROM folders f
            GROUP BY lower(f.folder)
            UNION ALL
            SELECT false, r.id, r.bucket_id, substr(r.name, length($2) + 1), r.version, r.owner_id,
                   r.metadata, r.user_metadata, r.archived_at, r.is_delete_marker, r.is_versioned,
                   r.created_at, r.updated_at, r.last_accessed_at,
                   lower(substr(r.name, length($2) + 1))
            FROM rows r
            WHERE r.slash = 0
        )
        SELECT e.is_prefix, e.id, e.bucket_id, e.name, e.version, e.owner_id, e.metadata,
               e.user_metadata, e.archived_at, e.is_delete_marker, e.is_versioned,
               e.created_at, e.updated_at, e.last_accessed_at
        FROM entries e
        ORDER BY %3$s, e.archived_at DESC, e.version
        LIMIT $7 OFFSET $8
    $sql$, v_column, v_order,
        CASE WHEN v_column = 'name'
            THEN format('e.sort_key COLLATE "C" %s, e.name COLLATE "C" %s', v_order, v_order)
            ELSE format('e.is_prefix DESC, CASE WHEN e.is_prefix THEN e.sort_key END COLLATE "C" %2$s, '
                        'e.%1$I %2$s, e.name COLLATE "C" %2$s', v_column, v_order)
        END)
    USING p_bucket_id, v_prefix, v_match, v_lower, coalesce(p_noncurrent, 'exclude'),
          coalesce(p_delete_markers, 'exclude'), p_limit, p_offset;
END
$$;

-- storage.get_size_by_bucket sums the stored sizes of the rows the filters
-- select ('exclude', 'include' or 'only'), per bucket with any such row, in
-- bucket order. Delete markers have no size.
CREATE FUNCTION storage.get_size_by_bucket(
    p_noncurrent text DEFAULT 'include',
    p_delete_markers text DEFAULT 'include'
)
    RETURNS TABLE (bucket_id text, size bigint)
    LANGUAGE sql
    STABLE
AS $$
    SELECT o.bucket_id, coalesce(sum((o.metadata ->> 'size')::bigint), 0)::bigint
    FROM storage.objects o
    WHERE (coalesce(p_noncurrent, 'include') <> 'exclude' OR o.archived_at IS NULL)
      AND (coalesce(p_noncurrent, 'include') <> 'only' OR o.archived_at IS NOT NULL)
      AND (coalesce(p_delete_markers, 'include') <> 'exclude' OR NOT o.is_delete_marker)
      AND (coalesce(p_delete_markers, 'include') <> 'only' OR o.is_delete_marker)
    GROUP BY o.bucket_id
    ORDER BY o.bucket_id COLLATE "C"
$$;
