package core

// Features are the per-tenant switches and limits.
type Features struct {
	ImageTransformation   bool
	MaxResolution         *float64
	S3Protocol            bool
	PurgeCache            bool
	ObjectVersioning      bool
	IcebergCatalog        bool
	VectorBuckets         bool
	DeleteObjectsLimit    int
	FileSizeLimit         int64
	DisabledEvents        []string
	LifecycleAPIAvailable bool
}

// DefaultFileSizeLimit is the tenant file size limit when none is set: 50 MiB.
const DefaultFileSizeLimit int64 = 50 << 20

// DefaultDeleteObjectsLimit is the most keys one delete-many request takes.
const DefaultDeleteObjectsLimit = 1000

// Tenant is what the storage services need to know about a tenant.
type Tenant struct {
	ID       string
	Features Features
}
