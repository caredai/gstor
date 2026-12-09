package token

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Verifier verifies the JWTs that authenticate API callers: tokens signed with
// a tenant's shared secret or with a key of its JWKS.
type Verifier struct {
	// Secret is the tenant's shared JWT secret.
	Secret []byte
	// Algorithm is the HMAC algorithm of the shared secret. It is always
	// allowed; other algorithms are allowed when JWKS has a key of their type.
	Algorithm string
	// JWKS holds the tenant's verification keys.
	JWKS []JWK
	// TenantBoundIssuers lists issuer prefixes whose signing key is shared by
	// many tenants. A token from such an issuer is only valid when its subject
	// is TenantID.
	TenantBoundIssuers []string
	// TenantID is the tenant the token must be for.
	TenantID string
}

// Verify checks a token's algorithm, signature and time claims at now.
// Errors wrap ErrInvalidToken.
func (v *Verifier) Verify(token string, now time.Time) (*Token, error) {
	p, err := parseCompact(token)
	if err != nil {
		return nil, err
	}
	if err := checkAlgorithm(p.header.Alg, v.Algorithm, v.JWKS); err != nil {
		return nil, err
	}
	key, err := v.resolveKey(p.header)
	if err != nil {
		return nil, err
	}
	t, err := finish(p, key, now)
	if err != nil {
		return nil, err
	}
	for _, prefix := range v.TenantBoundIssuers {
		if strings.HasPrefix(t.Claims.Issuer, prefix) && (v.TenantID == "" || t.Claims.Subject != v.TenantID) {
			return nil, invalid("JWT subject does not match the tenant")
		}
	}
	return t, nil
}

func (v *Verifier) resolveKey(h Header) (verifyKey, error) {
	if len(v.JWKS) == 0 {
		if IsHMAC(h.Alg) {
			return verifyKey{secret: v.Secret}, nil
		}
		return verifyKey{}, invalid("no key to verify a %s token", h.Alg)
	}
	if IsHMAC(h.Alg) {
		if h.Kid == "" && h.Alg == v.Algorithm {
			return verifyKey{secret: v.Secret}, nil
		}
		// The first oct key without a kid or with the token's kid; a key
		// restricted to another algorithm does not fall back to the secret.
		var mismatched *JWK
		for i := range v.JWKS {
			k := &v.JWKS[i]
			if (k.Kid != "" && (h.Kid == "" || k.Kid != h.Kid)) || k.Kty != KeyTypeOct || k.K == "" {
				continue
			}
			if !k.allows(h.Alg) {
				if mismatched == nil {
					mismatched = k
				}
				continue
			}
			secret, err := k.hmacKey()
			if err != nil {
				return verifyKey{}, invalid("%v", err)
			}
			return verifyKey{secret: secret}, nil
		}
		if mismatched != nil {
			return verifyKey{}, invalid("JWT algorithm %q does not match JWK algorithm %q", h.Alg, mismatched.Alg)
		}
		return verifyKey{secret: v.Secret}, nil
	}
	kty, _ := keyTypeFor(h.Alg)
	for i := range v.JWKS {
		k := &v.JWKS[i]
		kidMatches := (k.Kid == "" && h.Kid == "") || (k.Kid != "" && k.Kid == h.Kid)
		if kidMatches && k.Kty == kty && k.allows(h.Alg) {
			return publicVerifyKey(k, h.Alg)
		}
	}
	return verifyKey{}, invalid("no matching JWK for a %s token", h.Alg)
}

func publicVerifyKey(k *JWK, alg string) (verifyKey, error) {
	if k.Kty == KeyTypeOct {
		secret, err := k.hmacKey()
		if err != nil {
			return verifyKey{}, invalid("%v", err)
		}
		return verifyKey{secret: secret}, nil
	}
	pub, err := k.publicKey(alg)
	if err != nil {
		return verifyKey{}, invalid("%v", err)
	}
	return verifyKey{public: pub}, nil
}

// checkAlgorithm allows the shared secret's algorithm, plus each algorithm
// family that has a key in jwks.
func checkAlgorithm(alg, defaultAlg string, jwks []JWK) error {
	if alg == defaultAlg {
		return nil
	}
	allowed := false
	for i := range jwks {
		k := &jwks[i]
		switch k.Kty {
		case KeyTypeRSA:
			allowed = allowed || slices.Contains(rsaAlgs, alg)
		case KeyTypeEC:
			allowed = allowed || slices.Contains(ecAlgs, alg)
		case KeyTypeOKP:
			allowed = allowed || (alg == AlgEdDSA && (k.Crv == "Ed25519" || k.Crv == "Ed448"))
		case KeyTypeOct:
			allowed = allowed || (k.K != "" && IsHMAC(alg))
		}
	}
	if !allowed {
		return invalid(`"alg" (Algorithm) Header Parameter value not allowed`)
	}
	return nil
}

func finish(p *parsed, key verifyKey, now time.Time) (*Token, error) {
	if err := p.verifySignature(key); err != nil {
		return nil, err
	}
	claims, err := p.claims(now)
	if err != nil {
		return nil, err
	}
	return &Token{Header: p.header, Payload: p.payload, Claims: claims}, nil
}

// Scope is the one action a signed URL token authorizes.
type Scope string

// Signed URL scopes.
const (
	ScopeDownload Scope = "download"
	ScopeUpload   Scope = "upload"
)

// SignedURL is the claims set of a signed URL token.
type SignedURL struct {
	Scope Scope `json:"scope"`
	// URL is the object the token is for: "<bucket>/<key>".
	URL string `json:"url"`
	// VersionID pins a download to one version.
	VersionID string `json:"version_id,omitempty"`
	// Transformations are the image transformations a download applies.
	Transformations string `json:"transformations,omitempty"`
	// Owner is the owner recorded on an upload.
	Owner string `json:"owner,omitempty"`
	// Upsert allows an upload to replace an existing object.
	Upsert bool `json:"upsert,omitempty"`
}

// Errors returned, wrapped, by URLVerifier.VerifySignedURL for a token that
// verifies but does not authorize the request.
var ErrInvalidSignature = errors.New("invalid signature")

// SignURL signs a signed URL token valid for expiresIn seconds.
func SignURL(key SigningKey, claims SignedURL, now time.Time, expiresIn int64) (string, error) {
	if err := CheckExpiresIn(expiresIn, now); err != nil {
		return "", err
	}
	if claims.Scope != ScopeDownload && claims.Scope != ScopeUpload {
		return "", fmt.Errorf("unknown signed URL scope %q", claims.Scope)
	}
	return Sign(key, claims, now, expiresIn)
}

// URLVerifier verifies tokens gstor itself signed: signed URLs and upload
// tokens. A token with a kid must be signed by a key of JWKS, the tenant's
// URL-signing keys; a token without one by the shared secret.
type URLVerifier struct {
	// Secret is the tenant's shared JWT secret.
	Secret []byte
	// Algorithm is the HMAC algorithm of the shared secret.
	Algorithm string
	// JWKS holds the tenant's URL-signing keys, current and standby.
	JWKS []JWK
}

// Verify checks a token's algorithm, signature and time claims at now.
// Errors wrap ErrInvalidToken.
func (v *URLVerifier) Verify(token string, now time.Time) (*Token, error) {
	p, err := parseCompact(token)
	if err != nil {
		return nil, err
	}
	if err := checkAlgorithm(p.header.Alg, v.Algorithm, v.JWKS); err != nil {
		return nil, err
	}
	key, err := v.resolveKey(p.header)
	if err != nil {
		return nil, err
	}
	return finish(p, key, now)
}

func (v *URLVerifier) resolveKey(h Header) (verifyKey, error) {
	if !h.HasKid {
		if h.Alg != v.Algorithm {
			return verifyKey{}, invalid("JWT algorithm %q is not allowed without a key identifier", h.Alg)
		}
		return verifyKey{secret: v.Secret}, nil
	}
	if h.Kid == "" {
		return verifyKey{}, invalid("Invalid JWT key identifier")
	}
	if len(v.JWKS) == 0 {
		return verifyKey{}, invalid("No URL signing JWKS configured")
	}
	kty, ok := keyTypeFor(h.Alg)
	if !ok {
		return verifyKey{}, invalid("Unsupported JWT algorithm %q", h.Alg)
	}
	var mismatched *JWK
	for i := range v.JWKS {
		k := &v.JWKS[i]
		if k.Kid == "" || k.Kid != h.Kid || k.Kty != kty || (kty == KeyTypeOct && k.K == "") {
			continue
		}
		if !k.allows(h.Alg) {
			if mismatched == nil {
				mismatched = k
			}
			continue
		}
		return publicVerifyKey(k, h.Alg)
	}
	if mismatched != nil {
		return verifyKey{}, invalid("JWT algorithm %q does not match JWK algorithm %q", h.Alg, mismatched.Alg)
	}
	return verifyKey{}, invalid("No matching URL signing JWK found")
}

// VerifySignedURL verifies a signed URL token and checks that it authorizes
// scope on url ("<bucket>/<key>"). A token that does not verify wraps
// ErrInvalidToken; one that verifies but is for another action or object, or
// has no expiry, wraps ErrInvalidSignature.
func (v *URLVerifier) VerifySignedURL(token string, scope Scope, url string, now time.Time) (SignedURL, time.Time, error) {
	t, err := v.Verify(token, now)
	if err != nil {
		return SignedURL{}, time.Time{}, err
	}
	var claims SignedURL
	if err := json.Unmarshal(t.Payload, &claims); err != nil {
		return SignedURL{}, time.Time{}, fmt.Errorf("%w: %w", ErrInvalidSignature, err)
	}
	if claims.Scope != scope {
		return SignedURL{}, time.Time{}, fmt.Errorf("%w: Token is not scoped for %s", ErrInvalidSignature, scope)
	}
	if claims.URL != url || t.Claims.ExpiresAt.IsZero() {
		return SignedURL{}, time.Time{}, ErrInvalidSignature
	}
	return claims, t.Claims.ExpiresAt, nil
}
