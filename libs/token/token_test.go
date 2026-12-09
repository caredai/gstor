package token

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash"
	"math/big"
	"strings"
	"testing"
	"time"
)

var (
	now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b64 = base64.RawURLEncoding.EncodeToString
)

// rawJWT builds a token from a header, claims and a signing function, so tests
// can produce tokens Sign refuses to make.
func rawJWT(t *testing.T, header, claims map[string]any, sign func([]byte) []byte) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	c, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := b64(h) + "." + b64(c)
	return input + "." + b64(sign([]byte(input)))
}

func hs(secret []byte, h func() hash.Hash) func([]byte) []byte {
	return func(in []byte) []byte {
		m := hmac.New(h, secret)
		m.Write(in)
		return m.Sum(nil)
	}
}

func claims(sub string) map[string]any {
	return map[string]any{"sub": sub, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
}

type asymKey struct {
	alg  string
	jwk  JWK
	sign func([]byte) []byte
}

func rsaKey(t *testing.T, bits int) asymKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return asymKey{
		alg: AlgRS256,
		jwk: JWK{Kty: KeyTypeRSA, N: b64(priv.N.Bytes()), E: b64(big.NewInt(int64(priv.E)).Bytes())},
		sign: func(in []byte) []byte {
			d := sha256.Sum256(in)
			sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, d[:])
			if err != nil {
				t.Fatal(err)
			}
			return sig
		},
	}
}

func ecKey(t *testing.T) asymKey {
	t.Helper()
	jwk, err := GenerateES256()
	if err != nil {
		t.Fatal(err)
	}
	key, err := JWKSigningKey(jwk, "")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := PublicJWK(jwk)
	if err != nil {
		t.Fatal(err)
	}
	pub.Alg, pub.algSet = "", false
	return asymKey{alg: AlgES256, jwk: pub, sign: func(in []byte) []byte {
		sig, err := key.sign(in)
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}}
}

func edKey(t *testing.T) asymKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return asymKey{
		alg:  AlgEdDSA,
		jwk:  JWK{Kty: KeyTypeOKP, Crv: "Ed25519", X: b64(pub)},
		sign: func(in []byte) []byte { return ed25519.Sign(priv, in) },
	}
}

func verifier(jwks ...JWK) *Verifier {
	return &Verifier{Secret: []byte("unused-secret"), Algorithm: AlgHS256, JWKS: jwks}
}

func mustVerify(t *testing.T, v *Verifier, tok, sub string) {
	t.Helper()
	got, err := v.Verify(tok, now)
	if err != nil {
		t.Fatalf("Verify = %v, want = nil", err)
	}
	if got.Claims.Subject != sub {
		t.Errorf("sub = %q, want = %q", got.Claims.Subject, sub)
	}
}

func mustReject(t *testing.T, v interface {
	Verify(string, time.Time) (*Token, error)
}, tok, contains string,
) {
	t.Helper()
	_, err := v.Verify(tok, now)
	if !errors.Is(err, ErrInvalidToken) || !strings.Contains(err.Error(), contains) {
		t.Errorf("Verify error = %v, want ErrInvalidToken containing %q", err, contains)
	}
}

// source: src/internal/auth/jwt.test.ts:292
func TestVerifyAsymmetric(t *testing.T) {
	for _, k := range []asymKey{rsaKey(t, 2048), ecKey(t), edKey(t)} {
		withKid := k.jwk
		withKid.Kid = "kid-" + k.alg
		tok := rawJWT(t, map[string]any{"alg": k.alg, "kid": withKid.Kid}, claims("test-"+k.alg), k.sign)
		// source: src/internal/auth/jwt.test.ts:306
		mustVerify(t, verifier(withKid), tok, "test-"+k.alg)

		// A key not in the set fails.
		// source: src/internal/auth/jwt.test.ts:547
		other := withKid
		other.Kid = "other"
		mustReject(t, verifier(other), tok, "no matching JWK")

		// Without a JWKS only the shared secret's algorithm is allowed.
		// source: src/internal/auth/jwt.test.ts:586
		mustReject(t, verifier(), tok, "not allowed")

		// Neither kid: the key matches.
		noKid := rawJWT(t, map[string]any{"alg": k.alg}, claims("no-kid"), k.sign)
		mustVerify(t, verifier(k.jwk), noKid, "no-kid")
	}
}

// source: src/internal/auth/jwt.test.ts:328
func TestVerifyAlgorithmAllowlist(t *testing.T) {
	k := rsaKey(t, 2048)
	k.jwk.Kid = "disallowed-ps256"
	tok := rawJWT(t, map[string]any{"alg": "PS256", "kid": k.jwk.Kid}, claims("x"), k.sign)
	mustReject(t, verifier(k.jwk), tok, "not allowed")

	none := rawJWT(t, map[string]any{"alg": "none"}, claims("x"), func([]byte) []byte { return nil })
	mustReject(t, verifier(k.jwk), none, "not allowed")
}

// source: src/internal/auth/jwt.test.ts:347
func TestVerifyAsymmetricAlgMismatch(t *testing.T) {
	k := rsaKey(t, 2048)
	jwk := k.jwk
	jwk.Kid, jwk.Alg = "rsa", AlgRS512
	tok := rawJWT(t, map[string]any{"alg": AlgRS256, "kid": "rsa"}, claims("x"), k.sign)
	mustReject(t, verifier(jwk), tok, "no matching JWK")

	// An empty alg member also mismatches, and a later compatible key is used.
	// source: src/internal/auth/jwt.test.ts:366
	var empty JWK
	if err := json.Unmarshal([]byte(`{"kty":"RSA","kid":"rsa","alg":"","n":"`+k.jwk.N+`","e":"`+k.jwk.E+`"}`), &empty); err != nil {
		t.Fatal(err)
	}
	mustReject(t, verifier(empty), tok, "no matching JWK")
	// source: src/internal/auth/jwt.test.ts:387
	compatible := k.jwk
	compatible.Kid, compatible.Alg = "rsa", AlgRS256
	mustVerify(t, verifier(empty, compatible), tok, "x")
}

func TestVerifyWeakRSAKey(t *testing.T) {
	k := rsaKey(t, 1024)
	tok := rawJWT(t, map[string]any{"alg": AlgRS256}, claims("x"), k.sign)
	mustReject(t, verifier(k.jwk), tok, "2048 bits")
}

// source: src/internal/auth/jwt.test.ts:415
func TestVerifyHMACWithJWKS(t *testing.T) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	secret := []byte("static-secret")

	hs512 := JWK{Kty: KeyTypeOct, K: b64(raw), Kid: "k", Alg: AlgHS512}
	tok := rawJWT(t, map[string]any{"alg": AlgHS256, "kid": "k"}, claims("x"), hs(raw, sha256.New))
	mustReject(t, verifier(hs512), tok, `does not match JWK algorithm "HS512"`)

	// The matching kid's mismatch does not fall back to the shared secret.
	// source: src/internal/auth/jwt.test.ts:435
	v := &Verifier{Secret: secret, Algorithm: AlgHS256, JWKS: []JWK{hs512}}
	mustReject(t, v, rawJWT(t, map[string]any{"alg": AlgHS256, "kid": "k"}, claims("x"), hs(secret, sha256.New)), "does not match JWK algorithm")

	// source: src/internal/auth/jwt.test.ts:457
	var empty JWK
	_ = json.Unmarshal([]byte(`{"kty":"oct","kid":"k","alg":"","k":"`+b64(raw)+`"}`), &empty)
	mustReject(t, verifier(empty), tok, `does not match JWK algorithm ""`)

	// A later compatible key is used after a mismatch.
	// source: src/internal/auth/jwt.test.ts:479
	wildcard := JWK{Kty: KeyTypeOct, K: b64([]byte("other")), Alg: AlgHS512}
	compatible := JWK{Kty: KeyTypeOct, K: b64(raw), Kid: "k", Alg: AlgHS256}
	mustVerify(t, verifier(wildcard, compatible), tok, "x")

	// No oct key matches the kid: the shared secret is tried.
	// source: src/internal/auth/jwt.test.ts:600
	gen, _ := GenerateHS512()
	gen.Kid = "abc123"
	v = &Verifier{Secret: secret, Algorithm: AlgHS256, JWKS: []JWK{gen}}
	mustVerify(t, v, rawJWT(t, map[string]any{"alg": AlgHS256, "kid": "def456"}, claims("weird"), hs(secret, sha256.New)), "weird")

	// Keys stored in the standard base64 alphabet still verify.
	// source: src/internal/auth/jwt.test.ts:632
	std := append([]byte{251, 255, 255}, raw...)
	stdJWK := JWK{Kty: KeyTypeOct, K: base64.StdEncoding.EncodeToString(std), Kid: "std", Alg: AlgHS256}
	if !strings.ContainsAny(stdJWK.K, "+/") {
		t.Fatal("fixture is not in the standard alphabet")
	}
	mustVerify(t, verifier(stdJWK), rawJWT(t, map[string]any{"alg": AlgHS256, "kid": "std"}, claims("std"), hs(std, sha256.New)), "std")
}

// source: src/internal/auth/jwt.test.ts:615
func TestVerifySharedSecret(t *testing.T) {
	secret := []byte("shared")
	key, err := SecretSigningKey(secret, AlgHS256)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := Sign(key, map[string]any{"sub": "things", "role": "authenticated"}, now, 100)
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{Secret: secret, Algorithm: AlgHS256}
	got, err := v.Verify(tok, now)
	if err != nil {
		t.Fatal(err)
	}
	want := Claims{Subject: "things", Role: "authenticated", IssuedAt: now, ExpiresAt: now.Add(100 * time.Second)}
	if got.Claims != want {
		t.Errorf("claims = %+v, want = %+v", got.Claims, want)
	}
	mustReject(t, &Verifier{Secret: []byte("wrong"), Algorithm: AlgHS256}, tok, "signature verification failed")
	mustReject(t, &Verifier{Secret: secret, Algorithm: AlgHS512}, tok, "not allowed")
	if _, err := v.Verify(tok, now.Add(100*time.Second)); !errors.Is(err, ErrExpired) || !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Verify at exp = %v, want ErrExpired", err)
	}
	if _, err := v.Verify(tok, now.Add(99*time.Second)); err != nil {
		t.Errorf("Verify before exp = %v", err)
	}
}

func TestVerifyClaims(t *testing.T) {
	secret := []byte("s")
	v := &Verifier{Secret: secret, Algorithm: AlgHS256}
	sign := hs(secret, sha256.New)
	tests := []struct {
		claims map[string]any
		want   string
	}{
		{map[string]any{"nbf": now.Unix() + 1}, `"nbf" claim timestamp check failed`},
		{map[string]any{"nbf": float64(now.Unix()) + 0.5}, `"nbf" claim timestamp check failed`},
		{map[string]any{"exp": now.Unix()}, `"exp" claim timestamp check failed`},
		{map[string]any{"exp": "tomorrow"}, `"exp" claim must be a number`},
		{map[string]any{"iat": "now"}, `"iat" claim must be a number`},
	}
	for _, tt := range tests {
		mustReject(t, v, rawJWT(t, map[string]any{"alg": AlgHS256}, tt.claims, sign), tt.want)
	}
	if _, err := v.Verify(rawJWT(t, map[string]any{"alg": AlgHS256}, map[string]any{"nbf": now.Unix(), "exp": float64(now.Unix()) + 0.5}, sign), now); err != nil {
		t.Errorf("nbf = now, exp = now + 0.5: %v", err)
	}
	// A token without exp never expires.
	if _, err := v.Verify(rawJWT(t, map[string]any{"alg": AlgHS256}, map[string]any{"sub": "x"}, sign), now); err != nil {
		t.Errorf("no exp: %v", err)
	}
	h := b64([]byte(`{"alg":"HS256"}`))
	for _, tt := range []struct{ tok, want string }{
		{"this is not a jwt", "Invalid Compact JWS"},
		{"a.b.c.d.e", "Invalid Compact JWS"},
		{h + "." + b64([]byte(`[1]`)) + "." + b64(sign([]byte(h+"."+b64([]byte(`[1]`))))), "top-level JSON object"},
		{b64([]byte(`{}`)) + ".e30.", "Algorithm"},
		{b64([]byte(`{"alg":"HS256","crit":["exp"]}`)) + ".e30.", "crit"},
		{b64([]byte(`{"alg":"HS256","b64":false}`)) + ".e30.", "unencoded"},
		{h + ".e30=." + b64(sign([]byte(h+".e30="))), "Invalid Compact JWS"},
	} {
		mustReject(t, v, tt.tok, tt.want)
	}
}

// source: src/internal/auth/jwt.test.ts:1343
func TestTenantBoundIssuers(t *testing.T) {
	k := ecKey(t)
	const prefix = "https://integrations.vercel.com/"
	tok := func(sub string) string {
		c := claims(sub)
		c["iss"] = prefix + "team"
		return rawJWT(t, map[string]any{"alg": AlgES256}, c, k.sign)
	}
	v := &Verifier{Algorithm: AlgHS256, JWKS: []JWK{k.jwk}, TenantBoundIssuers: []string{prefix}, TenantID: "tenant-a"}
	mustVerify(t, v, tok("tenant-a"), "tenant-a")
	mustReject(t, v, tok("tenant-b"), "JWT subject does not match the tenant")
	v.TenantID = ""
	mustReject(t, v, tok("tenant-a"), "JWT subject does not match the tenant")
}

// source: src/internal/auth/jwt.test.ts:909
func TestSign(t *testing.T) {
	if _, err := SecretSigningKey(nil, AlgHS256); err == nil || !strings.Contains(err.Error(), "Zero-length key") {
		t.Errorf("SecretSigningKey(empty) = %v", err)
	}
	if _, err := SecretSigningKey([]byte("s"), AlgRS256); err == nil {
		t.Error("SecretSigningKey(RS256) succeeded")
	}
	ec, _ := GenerateES256()
	if _, err := JWKSigningKey(ec, ""); err != nil {
		t.Errorf("JWKSigningKey(generated ES256) = %v", err)
	}
	ec.Alg = AlgHS512
	if _, err := JWKSigningKey(ec, ""); err == nil {
		t.Error("JWKSigningKey(EC key as HS512) succeeded")
	}
	key, _ := SecretSigningKey([]byte("s"), AlgHS256)
	// source: src/internal/auth/jwt.test.ts:915
	maxIn := MaxExpiresIn(now)
	tok, err := Sign(key, map[string]any{"sub": "things"}, now, maxIn)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (&Verifier{Secret: []byte("s"), Algorithm: AlgHS256}).Verify(tok, now)
	if err != nil || got.Claims.ExpiresAt.Unix()*1000 > 1<<53-1 {
		t.Errorf("max expiry token = %v, %v", got, err)
	}
	// source: src/internal/auth/jwt.test.ts:928
	for _, in := range []int64{maxIn + 1, -1} {
		if _, err := Sign(key, map[string]any{}, now, in); !errors.Is(err, ErrInvalidExpiresIn) {
			t.Errorf("Sign(expiresIn %d) = %v, want ErrInvalidExpiresIn", in, err)
		}
	}
	if _, err := Sign(key, []int{1}, now, 10); err == nil {
		t.Error("Sign(non-object claims) succeeded")
	}
}

// source: src/internal/auth/jwt.test.ts:1112
func TestGeneratedKeys(t *testing.T) {
	hsKey, err := GenerateHS512()
	if err != nil || hsKey.Alg != AlgHS512 || hsKey.Kty != KeyTypeOct {
		t.Fatalf("GenerateHS512 = %+v, %v", hsKey, err)
	}
	ecJWK, err := GenerateES256()
	if err != nil || ecJWK.Alg != AlgES256 || ecJWK.Crv != "P-256" || ecJWK.D == "" {
		t.Fatalf("GenerateES256 = %+v, %v", ecJWK, err)
	}
	// source: src/internal/auth/jwt.test.ts:1128
	for _, jwk := range []JWK{hsKey, ecJWK} {
		jwk.Kid = "this-is-my-kid"
		key, err := JWKSigningKey(jwk, "")
		if err != nil {
			t.Fatal(err)
		}
		tok, err := Sign(key, map[string]any{"sub": "stuff"}, now, 100)
		if err != nil {
			t.Fatal(err)
		}
		verifyKey := jwk
		if jwk.Kty == KeyTypeEC {
			verifyKey, _ = PublicJWK(jwk)
		}
		mustVerify(t, &Verifier{Secret: []byte("totally-invalid-secret-not-used"), Algorithm: AlgHS256, JWKS: []JWK{verifyKey}}, tok, "stuff")
	}
}

// source: src/internal/auth/jwt.test.ts:1210
func TestPublicJWK(t *testing.T) {
	tests := []struct{ in, want JWK }{
		{
			JWK{Kty: KeyTypeEC, Kid: "k", Alg: AlgES256, Crv: "P-256", X: "x", Y: "y", D: "d", K: "junk"},
			JWK{Kty: KeyTypeEC, Kid: "k", Alg: AlgES256, Crv: "P-256", X: "x", Y: "y"},
		},
		{
			JWK{Kty: KeyTypeRSA, Kid: "k", Alg: AlgRS256, N: "n", E: "e", D: "d"},
			JWK{Kty: KeyTypeRSA, Kid: "k", Alg: AlgRS256, N: "n", E: "e"},
		},
		{
			JWK{Kty: KeyTypeOKP, Kid: "k", Crv: "Ed25519", X: "x", D: "d"},
			JWK{Kty: KeyTypeOKP, Kid: "k", Crv: "Ed25519", X: "x"},
		},
	}
	for _, tt := range tests {
		if got, err := PublicJWK(tt.in); err != nil || got != tt.want {
			t.Errorf("PublicJWK(%+v) = %+v, %v, want = %+v", tt.in, got, err, tt.want)
		}
	}
	if _, err := PublicJWK(JWK{Kty: KeyTypeOct, K: "k"}); err == nil {
		t.Error("PublicJWK(oct) succeeded")
	}
}

// source: src/internal/auth/jwt.test.ts:1415
func TestURLVerifier(t *testing.T) {
	secret := []byte("legacy-secret")
	hsJWK, _ := GenerateHS512()
	hsJWK.Kid = "0190a8f0-0000-7000-8000-00000000000a"
	ecJWK, _ := GenerateES256()
	ecJWK.Kid = "0190a8f0-0000-7000-8000-00000000000b"
	ecPub, _ := PublicJWK(ecJWK)
	v := &URLVerifier{Secret: secret, Algorithm: AlgHS256, JWKS: []JWK{hsJWK, ecPub}}

	sign := func(key SigningKey, claims SignedURL) string {
		t.Helper()
		tok, err := SignURL(key, claims, now, 60)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	download := SignedURL{Scope: ScopeDownload, URL: "bucket/a.png", VersionID: "v1"}

	// source: src/internal/auth/jwt.test.ts:1430
	secretKey, _ := SecretSigningKey(secret, AlgHS256)
	// source: src/internal/auth/jwt.test.ts:1475
	hsKey, _ := JWKSigningKey(hsJWK, "")
	ecSigner, _ := JWKSigningKey(ecJWK, "")
	for _, key := range []SigningKey{secretKey, hsKey, ecSigner} {
		got, exp, err := v.VerifySignedURL(sign(key, download), ScopeDownload, "bucket/a.png", now)
		if err != nil || got != download || !exp.Equal(now.Add(time.Minute)) {
			t.Errorf("VerifySignedURL(%s) = %+v, %v, %v", key.Alg(), got, exp, err)
		}
	}

	// source: src/internal/auth/jwt.test.ts:1441
	mustReject(t, v, rawJWT(t, map[string]any{"alg": AlgHS256, "kid": "unknown"}, claims("x"), hs(secret, sha256.New)), "No matching URL signing JWK found")
	// source: src/internal/auth/jwt.test.ts:1464
	mustReject(t, &URLVerifier{Secret: secret, Algorithm: AlgHS256, JWKS: []JWK{hsJWK}},
		rawJWT(t, map[string]any{"alg": AlgHS512}, claims("x"), hs(secret, sha512.New)), "is not allowed without a key identifier")
	mustReject(t, v, rawJWT(t, map[string]any{"alg": AlgHS256, "kid": ""}, claims("x"), hs(secret, sha256.New)), "Invalid JWT key identifier")
	mustReject(t, &URLVerifier{Secret: secret, Algorithm: AlgHS256}, sign(hsKey, download), "not allowed")
	mustReject(t, &URLVerifier{Secret: secret, Algorithm: AlgHS512}, sign(hsKey, download), "No URL signing JWKS configured")

	// source: src/internal/auth/jwt.test.ts:1497
	noKid := hsJWK
	noKid.Kid = ""
	noKidKey, _ := JWKSigningKey(hsJWK, "")
	mustReject(t, &URLVerifier{Secret: secret, Algorithm: AlgHS256, JWKS: []JWK{noKid}}, sign(noKidKey, download), "No matching URL signing JWK found")

	// A kid-less asymmetric token is never accepted.
	// source: src/internal/auth/jwt.test.ts:1511
	ecNoKid := ecJWK
	ecNoKid.Kid = ""
	ecNoKidKey, _ := JWKSigningKey(ecNoKid, "")
	mustReject(t, v, sign(ecNoKidKey, download), "is not allowed without a key identifier")
	// Kid substitution: the HS key's kid on an ES token.
	sub := ecJWK
	sub.Kid = hsJWK.Kid
	subKey, _ := JWKSigningKey(sub, "")
	mustReject(t, v, sign(subKey, download), "No matching URL signing JWK found")

	// source: src/internal/auth/jwt.test.ts:1536
	mismatched := hsJWK
	mismatched.Alg = AlgHS256
	mismatchedKey, _ := JWKSigningKey(mismatched, "")
	mustReject(t, v, sign(mismatchedKey, download), `JWT algorithm "HS256" does not match JWK algorithm "HS512"`)

	// Scope, object and expiry binding.
	// source: src/storage/object.ts:2061
	upload := SignedURL{Scope: ScopeUpload, URL: "bucket/a.png", Owner: "user", Upsert: true}
	upTok := sign(hsKey, upload)
	if _, _, err := v.VerifySignedURL(upTok, ScopeDownload, "bucket/a.png", now); !errors.Is(err, ErrInvalidSignature) || !strings.Contains(err.Error(), "not scoped for download") {
		t.Errorf("upload token used to download = %v", err)
	}
	if got, _, err := v.VerifySignedURL(upTok, ScopeUpload, "bucket/a.png", now); err != nil || got != upload {
		t.Errorf("upload token = %+v, %v", got, err)
	}
	if _, _, err := v.VerifySignedURL(sign(hsKey, download), ScopeDownload, "bucket/b.png", now); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("token for another object = %v", err)
	}
	unscoped := rawJWT(t, map[string]any{"alg": AlgHS256}, map[string]any{"url": "bucket/a.png", "exp": now.Unix() + 60}, hs(secret, sha256.New))
	for _, scope := range []Scope{ScopeDownload, ScopeUpload} {
		if _, _, err := v.VerifySignedURL(unscoped, scope, "bucket/a.png", now); !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("unscoped token for %s = %v, want ErrInvalidSignature", scope, err)
		}
	}
	noExp := rawJWT(t, map[string]any{"alg": AlgHS256}, map[string]any{"url": "bucket/a.png", "scope": "download"}, hs(secret, sha256.New))
	if _, _, err := v.VerifySignedURL(noExp, ScopeDownload, "bucket/a.png", now); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("token without exp = %v", err)
	}
	if _, _, err := v.VerifySignedURL(sign(hsKey, download), ScopeDownload, "bucket/a.png", now.Add(time.Hour)); !errors.Is(err, ErrExpired) {
		t.Errorf("expired token = %v, want ErrExpired", err)
	}
	if _, err := SignURL(hsKey, SignedURL{Scope: "admin", URL: "x"}, now, 60); err == nil {
		t.Error("SignURL with an unknown scope succeeded")
	}
	if _, err := SignURL(hsKey, download, now, 0); !errors.Is(err, ErrInvalidExpiresIn) {
		t.Errorf("SignURL without expiry = %v", err)
	}
}

func TestLooksLikeJWT(t *testing.T) {
	for s, want := range map[string]bool{
		"a.b.c":          true,
		"Bearer a.b.c":   true,
		"a.b.c.d.e":      true,
		"a.b":            false,
		"a.b.c.d":        false,
		"a..c":           false,
		"a.b.c=":         false,
		"anon-key-value": false,
	} {
		if got := LooksLikeJWT(s); got != want {
			t.Errorf("LooksLikeJWT(%q) = %v, want = %v", s, got, want)
		}
	}
}

func TestECSignatureLength(t *testing.T) {
	k := ecKey(t)
	k.jwk.Kid = "ec"
	tok := rawJWT(t, map[string]any{"alg": AlgES256, "kid": "ec"}, claims("x"), func(in []byte) []byte {
		priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		d := sha256.Sum256(in)
		sig, _ := ecdsa.SignASN1(rand.Reader, priv, d[:])
		return sig
	})
	mustReject(t, verifier(k.jwk), tok, "signature verification failed")
}
