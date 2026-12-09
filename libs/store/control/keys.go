package control

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/token"
)

// SigningKey is one of a tenant's URL-signing keys, private part included.
type SigningKey struct {
	JWK       token.JWK
	Active    bool
	CreatedAt time.Time
}

// SigningKeys returns a tenant's URL-signing keys, the active one first,
// then the retired ones from newest to oldest. Retired keys still verify
// the URLs they signed.
func (r *Registry) SigningKeys(ctx context.Context, tenantID string) ([]SigningKey, error) {
	rows, err := r.pool.Query(ctx, `SELECT jwk, active, created_at FROM control.signing_keys
		WHERE tenant_id = $1 ORDER BY active DESC, created_at DESC`, tenantID)
	if err != nil {
		return nil, mapError(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (SigningKey, error) {
		var k SigningKey
		var sealed []byte
		if err := row.Scan(&sealed, &k.Active, &k.CreatedAt); err != nil {
			return k, err
		}
		b, err := r.cipher.Open(tenantID, "signing_key", sealed)
		if err != nil {
			return k, err
		}
		k.CreatedAt = k.CreatedAt.UTC()
		return k, json.Unmarshal(b, &k.JWK)
	})
	return out, mapError(err)
}

// RollSigningKey creates a new active URL-signing key of alg (HS512 or
// ES256) and retires the previous one, keeping at most keep retired keys.
func (r *Registry) RollSigningKey(ctx context.Context, tenantID, alg string, keep int) (SigningKey, error) {
	var (
		jwk token.JWK
		err error
	)
	switch alg {
	case token.AlgHS512:
		jwk, err = token.GenerateHS512()
	case token.AlgES256:
		jwk, err = token.GenerateES256()
	default:
		return SigningKey{}, core.InvalidParameter("alg", "the signing key algorithm must be HS512 or ES256")
	}
	if err != nil {
		return SigningKey{}, fmt.Errorf("control: %w", err)
	}
	jwk.Kid = core.NewUUID()
	b, err := json.Marshal(jwk)
	if err != nil {
		return SigningKey{}, fmt.Errorf("control: encode key: %w", err)
	}
	k := SigningKey{JWK: jwk, Active: true}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT FROM control.tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE control.signing_keys SET active = false WHERE tenant_id = $1 AND active`, tenantID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO control.signing_keys (tenant_id, kid, alg, jwk)
			VALUES ($1, $2, $3, $4) RETURNING created_at`,
			tenantID, jwk.Kid, alg, r.cipher.Seal(tenantID, "signing_key", b)).Scan(&k.CreatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM control.signing_keys WHERE tenant_id = $1 AND kid IN (
			SELECT kid FROM control.signing_keys WHERE tenant_id = $1 AND NOT active
			ORDER BY created_at DESC OFFSET $2)`, tenantID, max(keep, 0))
		return err
	})
	if pe := pgError(err); pe != nil && pe.Code == "23503" {
		return SigningKey{}, core.TenantNotFound(fmt.Sprintf("tenant %s not found", tenantID))
	}
	if err != nil {
		return SigningKey{}, mapError(err)
	}
	k.CreatedAt = k.CreatedAt.UTC()
	return k, nil
}
