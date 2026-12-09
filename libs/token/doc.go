// Package token signs and verifies the JSON Web Tokens gstor uses: caller
// JWTs (HS256/384/512, RS256/384/512, ES256/384/512 and EdDSA with Ed25519,
// keys chosen from a tenant's shared secret or JWKS) and signed URL tokens,
// each scoped to one action on one object.
//
// It implements JWS compact serialization with the standard library only and
// holds no state: callers cache verifiers and verification results.
package token
