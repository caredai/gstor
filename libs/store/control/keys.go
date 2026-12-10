package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/token"
)

// KeyState is the stage of a URL-signing key.
type KeyState string

// Signing key states.
const (
	// KeyActive signs new URLs. A tenant has at most one.
	KeyActive KeyState = "active"
	// KeyStandby is published and verifies, but signs nothing until it is
	// promoted, so that verifiers caching the public keys learn it first.
	// A tenant has at most one.
	KeyStandby KeyState = "standby"
	// KeyRetired verifies the URLs it signed.
	KeyRetired KeyState = "retired"
)

// SigningKey is one of a tenant's URL-signing keys, private part included.
type SigningKey struct {
	JWK       token.JWK
	State     KeyState
	CreatedAt time.Time
}

// SigningKeys returns a tenant's URL-signing keys: the active one, the
// standby one, then the retired ones from newest to oldest. All of them
// verify signed URLs; only the active one signs.
func (r *Registry) SigningKeys(ctx context.Context, tenantID string) ([]SigningKey, error) {
	rows, err := r.pool.Query(ctx, `SELECT jwk, state, created_at FROM control.signing_keys
		WHERE tenant_id = $1 ORDER BY array_position(ARRAY['active', 'standby', 'retired'], state), created_at DESC`, tenantID)
	if err != nil {
		return nil, mapError(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (SigningKey, error) {
		var k SigningKey
		var sealed []byte
		if err := row.Scan(&sealed, &k.State, &k.CreatedAt); err != nil {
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
// The new key signs at once: verifiers that cache the published keys may
// not know it yet, which CreateStandbySigningKey and PromoteSigningKey
// avoid.
func (r *Registry) RollSigningKey(ctx context.Context, tenantID, alg string, keep int) (SigningKey, error) {
	return r.insertKey(ctx, tenantID, alg, KeyActive, keep)
}

// CreateStandbySigningKey creates a standby URL-signing key of alg (HS512 or
// ES256), replacing an existing standby key. The key verifies and is
// published at once but signs nothing until PromoteSigningKey.
func (r *Registry) CreateStandbySigningKey(ctx context.Context, tenantID, alg string) (SigningKey, error) {
	return r.insertKey(ctx, tenantID, alg, KeyStandby, 0)
}

// PromoteSigningKey makes the standby key kid the active one and retires the
// previous active key, keeping at most keep retired keys. ok is false when
// kid is not the tenant's standby key.
func (r *Registry) PromoteSigningKey(ctx context.Context, tenantID, kid string, keep int) (k SigningKey, ok bool, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT FROM control.tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return err
		}
		var sealed []byte
		err := tx.QueryRow(ctx, `SELECT jwk, created_at FROM control.signing_keys
			WHERE tenant_id = $1 AND kid = $2 AND state = 'standby'`, tenantID, kid).Scan(&sealed, &k.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		b, err := r.cipher.Open(tenantID, "signing_key", sealed)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &k.JWK); err != nil {
			return fmt.Errorf("control: decode key: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE control.signing_keys SET state = 'retired' WHERE tenant_id = $1 AND state = 'active'`, tenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE control.signing_keys SET state = 'active' WHERE tenant_id = $1 AND kid = $2`, tenantID, kid); err != nil {
			return err
		}
		ok, k.State, k.CreatedAt = true, KeyActive, k.CreatedAt.UTC()
		return pruneRetired(ctx, tx, tenantID, keep)
	})
	if err != nil {
		return SigningKey{}, false, mapError(err)
	}
	return k, ok, nil
}

// insertKey creates a key of alg in state: an active key retires the
// current one, a standby key replaces the current standby one.
func (r *Registry) insertKey(ctx context.Context, tenantID, alg string, state KeyState, keep int) (SigningKey, error) {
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
	k := SigningKey{JWK: jwk, State: state}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT FROM control.tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return err
		}
		clear := `UPDATE control.signing_keys SET state = 'retired' WHERE tenant_id = $1 AND state = 'active'`
		if state == KeyStandby {
			clear = `DELETE FROM control.signing_keys WHERE tenant_id = $1 AND state = 'standby'`
		}
		if _, err := tx.Exec(ctx, clear, tenantID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO control.signing_keys (tenant_id, kid, alg, jwk, state)
			VALUES ($1, $2, $3, $4, $5) RETURNING created_at`,
			tenantID, jwk.Kid, alg, r.cipher.Seal(tenantID, "signing_key", b), string(state)).Scan(&k.CreatedAt); err != nil {
			return err
		}
		if state != KeyActive {
			return nil
		}
		return pruneRetired(ctx, tx, tenantID, keep)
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

// pruneRetired deletes all but the keep newest retired keys of a tenant.
func pruneRetired(ctx context.Context, tx pgx.Tx, tenantID string, keep int) error {
	_, err := tx.Exec(ctx, `DELETE FROM control.signing_keys WHERE tenant_id = $1 AND kid IN (
		SELECT kid FROM control.signing_keys WHERE tenant_id = $1 AND state = 'retired'
		ORDER BY created_at DESC OFFSET $2)`, tenantID, max(keep, 0))
	return err
}
