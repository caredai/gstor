package core

// Operation identifies what a request does. It is set on the RLS scope, where
// policies read it with storage.operation(), and on logs and traces.
type Operation string

// Bucket operations.
const (
	OpBucketCreate          Operation = "storage.bucket.create"
	OpBucketDelete          Operation = "storage.bucket.delete"
	OpBucketEmpty           Operation = "storage.bucket.empty"
	OpBucketList            Operation = "storage.bucket.list"
	OpBucketGet             Operation = "storage.bucket.get"
	OpBucketUpdate          Operation = "storage.bucket.update"
	OpBucketGetLifecycle    Operation = "storage.bucket.get_lifecycle"
	OpBucketPutLifecycle    Operation = "storage.bucket.put_lifecycle"
	OpBucketDeleteLifecycle Operation = "storage.bucket.delete_lifecycle"
)

// Object operations.
const (
	OpObjectCopy             Operation = "storage.object.copy"
	OpObjectUpload           Operation = "storage.object.upload"
	OpObjectUploadUpdate     Operation = "storage.object.upload_update"
	OpObjectUploadSigned     Operation = "storage.object.upload_signed"
	OpObjectDelete           Operation = "storage.object.delete"
	OpObjectDeleteMany       Operation = "storage.object.delete_many"
	OpObjectGetPublic        Operation = "storage.object.get_public"
	OpObjectGetAuthenticated Operation = "storage.object.get_authenticated"
	OpObjectGetSigned        Operation = "storage.object.get_signed"
	OpObjectInfoPublic       Operation = "storage.object.info_public"
	OpObjectInfoAuth         Operation = "storage.object.info_authenticated"
	OpObjectSign             Operation = "storage.object.sign"
	OpObjectSignMany         Operation = "storage.object.sign_many"
	OpObjectSignUploadURL    Operation = "storage.object.sign_upload_url"
	OpObjectList             Operation = "storage.object.list"
	OpObjectListV2           Operation = "storage.object.list_v2"
	OpObjectMove             Operation = "storage.object.move"
)

// CDN operations.
const (
	OpCDNPurgeObject Operation = "storage.cdn.purge_object_cache"
	OpCDNPurgeBucket Operation = "storage.cdn.purge_bucket_cache"
	OpCDNPurgeTenant Operation = "storage.cdn.purge_tenant_cache"
)

// Render operations.
const (
	OpRenderAuthenticated Operation = "storage.render.image_authenticated"
	OpRenderPublic        Operation = "storage.render.image_public"
	OpRenderSigned        Operation = "storage.render.image_sign"
)

// S3 operations.
const (
	OpS3AbortMultipart     Operation = "storage.s3.upload.abort_multipart"
	OpS3CompleteMultipart  Operation = "storage.s3.upload.complete_multipart"
	OpS3CreateMultipart    Operation = "storage.s3.upload.create_multipart"
	OpS3ListMultipart      Operation = "storage.s3.upload.list_multipart"
	OpS3ListParts          Operation = "storage.s3.upload.list_parts"
	OpS3UploadPart         Operation = "storage.s3.upload.part"
	OpS3UploadPartCopy     Operation = "storage.s3.upload.part_copy"
	OpS3Upload             Operation = "storage.s3.upload"
	OpS3CopyObject         Operation = "storage.s3.object.copy"
	OpS3GetObject          Operation = "storage.s3.object.get"
	OpS3GetAttributes      Operation = "storage.s3.object.get_attributes"
	OpS3ListObjects        Operation = "storage.s3.object.list"
	OpS3ListObjectVersions Operation = "storage.s3.object.list_versions"
	OpS3HeadObject         Operation = "storage.s3.object.info"
	OpS3DeleteObjects      Operation = "storage.s3.object.delete_many"
	OpS3DeleteObject       Operation = "storage.s3.object.delete"
	OpS3GetTagging         Operation = "storage.s3.object.get_tagging"
	OpS3CreateBucket       Operation = "storage.s3.bucket.create"
	OpS3DeleteBucket       Operation = "storage.s3.bucket.delete"
	OpS3GetBucket          Operation = "storage.s3.bucket.get"
	OpS3HeadBucket         Operation = "storage.s3.bucket.head"
	OpS3ListBuckets        Operation = "storage.s3.bucket.list"
	OpS3GetLocation        Operation = "storage.s3.bucket.get_location"
	OpS3GetVersioning      Operation = "storage.s3.bucket.get_versioning"
	OpS3PutVersioning      Operation = "storage.s3.bucket.put_versioning"
	OpS3GetLifecycle       Operation = "storage.s3.bucket.get_lifecycle"
	OpS3PutLifecycle       Operation = "storage.s3.bucket.put_lifecycle"
	OpS3DeleteLifecycle    Operation = "storage.s3.bucket.delete_lifecycle"
)

// TUS operations.
const (
	OpTusCreate  Operation = "storage.tus.upload.create"
	OpTusPart    Operation = "storage.tus.upload.part"
	OpTusGet     Operation = "storage.tus.upload.get"
	OpTusDelete  Operation = "storage.tus.upload.delete"
	OpTusOptions Operation = "storage.tus.options"
)
