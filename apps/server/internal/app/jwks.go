package app

import (
	"encoding/json"
	"net/http"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/token"
)

// JWKSPath serves the public URL-signing keys of the request's tenant.
const JWKSPath = "/.well-known/jwks.json"

// PublicJWKS serves the public parts of the tenant's asymmetric URL-signing
// keys, the active one and the retired ones that still verify, so that
// others can verify signed URLs. Symmetric keys are never listed.
func PublicJWKS(w http.ResponseWriter, r *http.Request) {
	keys := []token.JWK{}
	if req := api.FromContext(r.Context()); req != nil && req.Tenant != nil && req.Tenant.URLVerifier != nil {
		for _, k := range req.Tenant.URLVerifier.JWKS {
			if pub, err := token.PublicJWK(k); err == nil {
				keys = append(keys, pub)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=600")
	w.Header().Set("Vary", "X-Forwarded-Host")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}
