package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/caredai/gstor/libs/core"
)

// MaxCredentials is how many S3 credentials a tenant may have.
const MaxCredentials = 50

// Credential is a tenant's S3 credential. The secret key is in clear only
// when the credential is created or looked up for signature checks.
type Credential struct {
	ID          string
	TenantID    string
	AccessKey   string
	SecretKey   string
	Description string
	// Claims are the JWT claims requests signed with the credential act
	// with.
	Claims    map[string]any
	CreatedAt time.Time
}

// CreateCredential creates an S3 credential and returns it with its
// secret key, which is not shown again. Claims that set the issuer or the
// token's lifetime are dropped; the role defaults to the service role.
// It fails with MaximumCredentialsLimit past MaxCredentials.
func (r *Registry) CreateCredential(ctx context.Context, tenantID, description string, claims map[string]any) (Credential, error) {
	c := Credential{TenantID: tenantID, Description: description, Claims: map[string]any{}}
	for k, v := range claims {
		switch k {
		case "iss", "issuer", "exp", "iat":
		default:
			c.Claims[k] = v
		}
	}
	if _, ok := c.Claims["role"]; !ok {
		c.Claims["role"] = core.RoleService
	}
	c.Claims["issuer"] = "gstor." + tenantID
	c.AccessKey, c.SecretKey = randomHex(16), randomHex(32)
	encoded, err := json.Marshal(c.Claims)
	if err != nil {
		return Credential{}, fmt.Errorf("control: encode claims: %w", err)
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var n int
		err := tx.QueryRow(ctx, `SELECT count(*) FROM control.s3_credentials
			WHERE tenant_id = (SELECT id FROM control.tenants WHERE id = $1 FOR UPDATE)`, tenantID).Scan(&n)
		if err != nil {
			return err
		}
		if n >= MaxCredentials {
			return core.MaximumCredentialsLimit()
		}
		return tx.QueryRow(ctx, `INSERT INTO control.s3_credentials (tenant_id, access_key, secret_key, description, claims)
			VALUES ($1, $2, $3, $4, $5) RETURNING id::text, created_at`,
			tenantID, c.AccessKey, r.cipher.Seal(tenantID, "secret_key", []byte(c.SecretKey)), description, encoded,
		).Scan(&c.ID, &c.CreatedAt)
	})
	if pe := pgError(err); pe != nil && pe.Code == "23503" {
		return Credential{}, core.TenantNotFound(fmt.Sprintf("tenant %s not found", tenantID))
	}
	if err != nil {
		var ce *core.Error
		if errors.As(err, &ce) {
			return Credential{}, ce
		}
		return Credential{}, mapError(err)
	}
	c.CreatedAt = c.CreatedAt.UTC()
	return c, nil
}

// ListCredentials returns a tenant's credentials, oldest first, without
// their secret keys.
func (r *Registry) ListCredentials(ctx context.Context, tenantID string) ([]Credential, error) {
	rows, err := r.pool.Query(ctx, `SELECT id::text, tenant_id, access_key, description, claims, created_at
		FROM control.s3_credentials WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, mapError(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Credential, error) {
		var c Credential
		err := row.Scan(&c.ID, &c.TenantID, &c.AccessKey, &c.Description, &c.Claims, &c.CreatedAt)
		c.CreatedAt = c.CreatedAt.UTC()
		return c, err
	})
	return out, mapError(err)
}

// FindCredential returns the credential of an access key, secret key
// included; it fails with InvalidAccessKeyID.
func (r *Registry) FindCredential(ctx context.Context, tenantID, accessKey string) (Credential, error) {
	c := Credential{TenantID: tenantID, AccessKey: accessKey}
	var sealed []byte
	err := r.pool.QueryRow(ctx, `SELECT id::text, secret_key, description, claims, created_at
		FROM control.s3_credentials WHERE tenant_id = $1 AND access_key = $2`, tenantID, accessKey,
	).Scan(&c.ID, &sealed, &c.Description, &c.Claims, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Credential{}, core.InvalidAccessKeyID()
	}
	if err != nil {
		return Credential{}, mapError(err)
	}
	secret, err := r.cipher.Open(tenantID, "secret_key", sealed)
	if err != nil {
		return Credential{}, err
	}
	c.SecretKey, c.CreatedAt = string(secret), c.CreatedAt.UTC()
	return c, nil
}

// DeleteCredential deletes a credential and reports whether it existed.
func (r *Registry) DeleteCredential(ctx context.Context, tenantID, id string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM control.s3_credentials WHERE tenant_id = $1 AND id::text = $2`, tenantID, id)
	if err != nil {
		return false, mapError(err)
	}
	return tag.RowsAffected() > 0, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
