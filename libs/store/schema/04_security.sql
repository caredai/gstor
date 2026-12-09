-- Row-level security. Tenants add their own policies; without one, anon
-- and authenticated see and change nothing. service_role bypasses RLS.
ALTER TABLE storage.buckets ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.objects ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.s3_multipart_uploads ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.s3_multipart_uploads_parts ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.job_outbox ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.bucket_lifecycle_states ENABLE ROW LEVEL SECURITY;

GRANT SELECT, INSERT, UPDATE, DELETE ON storage.buckets, storage.objects
    TO anon, authenticated, service_role;
GRANT SELECT ON storage.s3_multipart_uploads, storage.s3_multipart_uploads_parts
    TO anon, authenticated;
GRANT SELECT, INSERT, UPDATE, DELETE
    ON storage.s3_multipart_uploads, storage.s3_multipart_uploads_parts, storage.job_outbox,
        storage.bucket_lifecycle_states
    TO service_role;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA storage TO anon, authenticated, service_role;
