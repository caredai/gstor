package admin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/caredai/gstor/libs/core"
	adminv1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/admin/v1"
	"github.com/caredai/gstor/libs/proto/gen/go/gstor/admin/v1/adminv1connect"
	"github.com/caredai/gstor/libs/store/control"
	"github.com/caredai/gstor/libs/token"
)

// RetiredKeys is how many retired signing keys a roll keeps, so that URLs
// signed before the roll stay valid.
const RetiredKeys = 2

// Tenants implements TenantService.
type Tenants struct {
	reg   *control.Registry
	pools *control.Pools
}

var _ adminv1connect.TenantServiceHandler = (*Tenants)(nil)

// NewTenants returns the tenant service.
func NewTenants(reg *control.Registry, pools *control.Pools) *Tenants {
	return &Tenants{reg: reg, pools: pools}
}

// Auth rejects requests without one of keys as an "apikey" header or a
// Bearer token. With no keys, every request is rejected.
func Auth(keys []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Apikey")
		if key == "" {
			if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				key = strings.TrimSpace(v)
			}
		}
		for _, k := range keys {
			if key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(k)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"AccessDenied","message":"Invalid admin API key"}` + "\n"))
	})
}

// NotFound answers a missing tenant with NotFound: the admin API names
// tenants as resources, unlike the storage surfaces, which answer 400.
func NotFound() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			err := next(ctx, spec, stream)
			if ce := core.AsError(err); ce != nil && ce.Code == core.CodeTenantNotFound {
				return connect.NewError(connect.CodeNotFound, ce.Message)
			}
			return err
		}
	}
}

func timestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

var statuses = map[string]adminv1.MigrationStatus{
	control.MigrationsCompleted:   adminv1.MigrationStatus_MIGRATION_STATUS_COMPLETED,
	control.MigrationsFailed:      adminv1.MigrationStatus_MIGRATION_STATUS_FAILED,
	control.MigrationsFailedStale: adminv1.MigrationStatus_MIGRATION_STATUS_FAILED_STALE,
}

func i32(n int) *int32 {
	v := int32(min(n, 1<<31-1)) //nolint:gosec // clamped above
	return &v
}

// tenantProto converts a tenant entry, without its secrets.
func tenantProto(t control.Tenant) *adminv1.Tenant {
	f := t.Features
	fp := adminv1.Features_builder{
		FileSizeLimit: &f.FileSizeLimit, DeleteObjectsLimit: i32(f.DeleteObjectsLimit),
		ImageTransformation: &f.ImageTransformation, MaxResolution: f.MaxResolution,
		S3Protocol: &f.S3Protocol, PurgeCache: &f.PurgeCache, ObjectVersioning: &f.ObjectVersioning,
		IcebergCatalog: &f.IcebergCatalog, VectorBuckets: &f.VectorBuckets, DisabledEvents: f.DisabledEvents,
	}.Build()
	out := adminv1.Tenant_builder{
		Id: &t.ID, MaxConnections: i32(t.MaxConnections), Features: fp,
		Limits: adminv1.Limits_builder{
			IcebergMaxCatalogs: i32(t.IcebergMaxCatalogs), IcebergMaxNamespaces: i32(t.IcebergMaxNamespaces),
			IcebergMaxTables: i32(t.IcebergMaxTables), VectorMaxBuckets: i32(t.VectorMaxBuckets),
			VectorMaxIndexes: i32(t.VectorMaxIndexes),
		}.Build(),
		MigrationsVersion: i32(t.MigrationsVersion),
		CreateTime:        timestamp(t.CreatedAt), UpdateTime: timestamp(t.UpdatedAt),
	}
	if s, ok := statuses[t.MigrationsStatus]; ok {
		out.MigrationsStatus = &s
	}
	return out.Build()
}

func tenantEntry(p *adminv1.Tenant) (control.Tenant, error) {
	f, l := p.GetFeatures(), p.GetLimits()
	t := control.Tenant{
		ID: p.GetId(), DatabaseURL: p.GetDatabaseUrl(), DatabasePoolURL: p.GetDatabasePoolUrl(),
		MaxConnections: int(p.GetMaxConnections()), JWTSecret: p.GetJwtSecret(),
		AnonKey: p.GetAnonKey(), ServiceKey: p.GetServiceKey(),
		Features: core.Features{
			FileSizeLimit: f.GetFileSizeLimit(), DeleteObjectsLimit: int(f.GetDeleteObjectsLimit()),
			ImageTransformation: f.GetImageTransformation(), S3Protocol: f.GetS3Protocol(),
			PurgeCache: f.GetPurgeCache(), ObjectVersioning: f.GetObjectVersioning(),
			IcebergCatalog: f.GetIcebergCatalog(), VectorBuckets: f.GetVectorBuckets(),
			DisabledEvents: f.GetDisabledEvents(),
		},
		IcebergMaxCatalogs: int(l.GetIcebergMaxCatalogs()), IcebergMaxNamespaces: int(l.GetIcebergMaxNamespaces()),
		IcebergMaxTables: int(l.GetIcebergMaxTables()), VectorMaxBuckets: int(l.GetVectorMaxBuckets()),
		VectorMaxIndexes: int(l.GetVectorMaxIndexes()),
	}
	if f.HasMaxResolution() {
		v := f.GetMaxResolution()
		t.Features.MaxResolution = &v
	}
	if p.HasJwks() {
		b, err := p.GetJwks().MarshalJSON()
		if err != nil {
			return control.Tenant{}, core.InvalidParameter("tenant.jwks", err.Error())
		}
		t.JWKS = b
	}
	return t, nil
}

// PutTenant implements TenantService.
func (s *Tenants) PutTenant(ctx context.Context, req *adminv1.PutTenantRequest) (*adminv1.PutTenantResponse, error) {
	t, err := tenantEntry(req.GetTenant())
	if err != nil {
		return nil, err
	}
	out, err := s.reg.PutTenant(ctx, t)
	if err != nil {
		return nil, err
	}
	return adminv1.PutTenantResponse_builder{Tenant: tenantProto(out)}.Build(), nil
}

// GetTenant implements TenantService.
func (s *Tenants) GetTenant(ctx context.Context, req *adminv1.GetTenantRequest) (*adminv1.GetTenantResponse, error) {
	t, err := s.reg.Tenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	return adminv1.GetTenantResponse_builder{Tenant: tenantProto(t)}.Build(), nil
}

// DefaultPageSize is the page size of ListTenants when the request sets none.
const DefaultPageSize = 100

// ListTenants implements TenantService. The page token is the last ID of
// the previous page.
func (s *Tenants) ListTenants(ctx context.Context, req *adminv1.ListTenantsRequest) (*adminv1.ListTenantsResponse, error) {
	size := int(req.GetPageSize())
	if size == 0 {
		size = DefaultPageSize
	}
	ts, err := s.reg.ListTenants(ctx, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := adminv1.ListTenantsResponse_builder{}
	for _, t := range ts {
		out.Tenants = append(out.Tenants, tenantProto(t))
	}
	if len(ts) == size {
		next := ts[len(ts)-1].ID
		out.NextPageToken = &next
	}
	return out.Build(), nil
}

func tenantNotFound(id string) error {
	return core.TenantNotFound("tenant " + id + " not found")
}

// DeleteTenant implements TenantService.
func (s *Tenants) DeleteTenant(ctx context.Context, req *adminv1.DeleteTenantRequest) (*adminv1.DeleteTenantResponse, error) {
	ok, err := s.reg.DeleteTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, tenantNotFound(req.GetTenantId())
	}
	return &adminv1.DeleteTenantResponse{}, nil
}

// MigrateTenant implements TenantService.
func (s *Tenants) MigrateTenant(ctx context.Context, req *adminv1.MigrateTenantRequest) (*adminv1.MigrateTenantResponse, error) {
	t, err := s.pools.Migrate(ctx, req.GetTenantId())
	if err != nil && t.ID == "" {
		return nil, err
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "migration failed: "+err.Error())
	}
	return adminv1.MigrateTenantResponse_builder{Tenant: tenantProto(t)}.Build(), nil
}

func structOf(m map[string]any) *structpb.Struct {
	if len(m) == 0 {
		return nil
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil
	}
	return s
}

func credentialProto(c control.Credential) *adminv1.S3Credential {
	out := adminv1.S3Credential_builder{
		Id: &c.ID, AccessKey: &c.AccessKey, Description: &c.Description,
		Claims: structOf(c.Claims), CreateTime: timestamp(c.CreatedAt),
	}
	if c.SecretKey != "" {
		out.SecretKey = &c.SecretKey
	}
	return out.Build()
}

// CreateS3Credential implements TenantService.
func (s *Tenants) CreateS3Credential(ctx context.Context, req *adminv1.CreateS3CredentialRequest) (*adminv1.CreateS3CredentialResponse, error) {
	var claims map[string]any
	if req.HasClaims() {
		claims = req.GetClaims().AsMap()
	}
	c, err := s.reg.CreateCredential(ctx, req.GetTenantId(), req.GetDescription(), claims)
	if err != nil {
		return nil, err
	}
	return adminv1.CreateS3CredentialResponse_builder{Credential: credentialProto(c)}.Build(), nil
}

// ListS3Credentials implements TenantService.
func (s *Tenants) ListS3Credentials(ctx context.Context, req *adminv1.ListS3CredentialsRequest) (*adminv1.ListS3CredentialsResponse, error) {
	cs, err := s.reg.ListCredentials(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	out := make([]*adminv1.S3Credential, len(cs))
	for i, c := range cs {
		c.SecretKey = ""
		out[i] = credentialProto(c)
	}
	return adminv1.ListS3CredentialsResponse_builder{Credentials: out}.Build(), nil
}

// DeleteS3Credential implements TenantService.
func (s *Tenants) DeleteS3Credential(ctx context.Context, req *adminv1.DeleteS3CredentialRequest) (*adminv1.DeleteS3CredentialResponse, error) {
	ok, err := s.reg.DeleteCredential(ctx, req.GetTenantId(), req.GetCredentialId())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "credential "+req.GetCredentialId()+" not found")
	}
	return &adminv1.DeleteS3CredentialResponse{}, nil
}

// signingKeyProto converts a signing key; the public JWK is set for
// asymmetric keys only, since a symmetric key has no public half.
func signingKeyProto(k control.SigningKey) *adminv1.SigningKey {
	out := adminv1.SigningKey_builder{
		Kid: &k.JWK.Kid, Alg: &k.JWK.Alg, State: keyStateProto(k.State).Enum(), CreateTime: timestamp(k.CreatedAt),
	}
	if pub, err := token.PublicJWK(k.JWK); err == nil {
		if b, err := json.Marshal(pub); err == nil {
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				out.PublicJwk = structOf(m)
			}
		}
	}
	return out.Build()
}

// ListSigningKeys implements TenantService.
func (s *Tenants) ListSigningKeys(ctx context.Context, req *adminv1.ListSigningKeysRequest) (*adminv1.ListSigningKeysResponse, error) {
	if _, err := s.reg.Tenant(ctx, req.GetTenantId()); err != nil {
		return nil, err
	}
	ks, err := s.reg.SigningKeys(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	out := make([]*adminv1.SigningKey, len(ks))
	for i, k := range ks {
		out[i] = signingKeyProto(k)
	}
	return adminv1.ListSigningKeysResponse_builder{Keys: out}.Build(), nil
}

// RollSigningKey implements TenantService.
func (s *Tenants) RollSigningKey(ctx context.Context, req *adminv1.RollSigningKeyRequest) (*adminv1.RollSigningKeyResponse, error) {
	k, err := s.reg.RollSigningKey(ctx, req.GetTenantId(), req.GetAlg(), RetiredKeys)
	if err != nil {
		return nil, err
	}
	return adminv1.RollSigningKeyResponse_builder{Key: signingKeyProto(k)}.Build(), nil
}

// CreateStandbySigningKey implements TenantService.
func (s *Tenants) CreateStandbySigningKey(ctx context.Context, req *adminv1.CreateStandbySigningKeyRequest) (*adminv1.CreateStandbySigningKeyResponse, error) {
	k, err := s.reg.CreateStandbySigningKey(ctx, req.GetTenantId(), req.GetAlg())
	if err != nil {
		return nil, err
	}
	return adminv1.CreateStandbySigningKeyResponse_builder{Key: signingKeyProto(k)}.Build(), nil
}

// PromoteSigningKey implements TenantService.
func (s *Tenants) PromoteSigningKey(ctx context.Context, req *adminv1.PromoteSigningKeyRequest) (*adminv1.PromoteSigningKeyResponse, error) {
	k, ok, err := s.reg.PromoteSigningKey(ctx, req.GetTenantId(), req.GetKid(), RetiredKeys)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "standby signing key "+req.GetKid()+" not found")
	}
	return adminv1.PromoteSigningKeyResponse_builder{Key: signingKeyProto(k)}.Build(), nil
}

func keyStateProto(s control.KeyState) adminv1.SigningKeyState {
	switch s {
	case control.KeyActive:
		return adminv1.SigningKeyState_SIGNING_KEY_STATE_ACTIVE
	case control.KeyStandby:
		return adminv1.SigningKeyState_SIGNING_KEY_STATE_STANDBY
	case control.KeyRetired:
		return adminv1.SigningKeyState_SIGNING_KEY_STATE_RETIRED
	}
	return adminv1.SigningKeyState_SIGNING_KEY_STATE_UNSPECIFIED
}
