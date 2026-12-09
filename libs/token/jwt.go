package token

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"
)

// JWS algorithms.
const (
	AlgHS256 = "HS256"
	AlgHS384 = "HS384"
	AlgHS512 = "HS512"
	AlgRS256 = "RS256"
	AlgRS384 = "RS384"
	AlgRS512 = "RS512"
	AlgES256 = "ES256"
	AlgES384 = "ES384"
	AlgES512 = "ES512"
	AlgEdDSA = "EdDSA"
)

var (
	hmacAlgs  = []string{AlgHS256, AlgHS384, AlgHS512}
	rsaAlgs   = []string{AlgRS256, AlgRS384, AlgRS512}
	ecAlgs    = []string{AlgES256, AlgES384, AlgES512}
	eddsaAlgs = []string{AlgEdDSA}
)

// IsHMAC reports whether alg is an HMAC algorithm.
func IsHMAC(alg string) bool { return slices.Contains(hmacAlgs, alg) }

// keyTypeFor returns the JWK key type an algorithm needs.
func keyTypeFor(alg string) (string, bool) {
	switch {
	case IsHMAC(alg):
		return KeyTypeOct, true
	case slices.Contains(rsaAlgs, alg):
		return KeyTypeRSA, true
	case slices.Contains(ecAlgs, alg):
		return KeyTypeEC, true
	case slices.Contains(eddsaAlgs, alg):
		return KeyTypeOKP, true
	}
	return "", false
}

func hashFor(alg string) (crypto.Hash, func() hash.Hash) {
	switch alg[2:] {
	case "384":
		return crypto.SHA384, sha512.New384
	case "512":
		return crypto.SHA512, sha512.New
	}
	return crypto.SHA256, sha256.New
}

// Errors returned, wrapped, by verification. Every verification error wraps
// ErrInvalidToken; an expired token also wraps ErrExpired.
var (
	ErrInvalidToken = errors.New("invalid token")
	ErrExpired      = errors.New(`"exp" claim timestamp check failed`)
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidToken, fmt.Sprintf(format, args...))
}

// Header is the protected header of a JWS.
type Header struct {
	Alg string
	// Kid is the key ID; HasKid tells an empty kid from none.
	Kid    string
	HasKid bool
}

// Claims are the registered claims gstor reads. Times are zero when absent.
type Claims struct {
	Issuer    string
	Subject   string
	Role      string
	ExpiresAt time.Time
	NotBefore time.Time
	IssuedAt  time.Time
}

// Token is a verified JWT.
type Token struct {
	Header Header
	// Payload is the claims set exactly as signed, a JSON object.
	Payload json.RawMessage
	Claims  Claims
}

// parsed is a compact JWS split into its parts, signature not yet checked.
type parsed struct {
	header       Header
	signingInput string
	payload      []byte
	signature    []byte
}

func parseCompact(token string) (*parsed, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, invalid("Invalid Compact JWS")
	}
	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, invalid("Invalid Compact JWS")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, invalid("Invalid Compact JWS")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, invalid("Invalid Compact JWS")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(rawHeader, &members); err != nil || members == nil {
		return nil, invalid("JWS Protected Header is invalid")
	}
	var h Header
	if err := json.Unmarshal(members["alg"], &h.Alg); err != nil || h.Alg == "" {
		return nil, invalid(`JWS "alg" (Algorithm) Header Parameter missing or invalid`)
	}
	if raw, ok := members["kid"]; ok {
		if err := json.Unmarshal(raw, &h.Kid); err != nil {
			return nil, invalid("Invalid JWT key identifier")
		}
		h.HasKid = true
	}
	if _, ok := members["crit"]; ok {
		return nil, invalid(`"crit" (Critical) Header Parameter is not supported`)
	}
	if raw, ok := members["b64"]; ok && !bytes.Equal(raw, []byte("true")) {
		return nil, invalid("unencoded JWS payloads are not supported")
	}
	return &parsed{
		header:       h,
		signingInput: token[:len(parts[0])+1+len(parts[1])],
		payload:      payload,
		signature:    signature,
	}, nil
}

// verifyKey is the key a token is checked against: an HMAC secret or a public
// key.
type verifyKey struct {
	secret []byte
	public any
}

func (p *parsed) verifySignature(key verifyKey) error {
	alg := p.header.Alg
	input := []byte(p.signingInput)
	var ok bool
	switch {
	case IsHMAC(alg):
		if len(key.secret) == 0 {
			return invalid("Zero-length key is not supported")
		}
		_, h := hashFor(alg)
		mac := hmac.New(h, key.secret)
		mac.Write(input)
		ok = hmac.Equal(mac.Sum(nil), p.signature)
	case slices.Contains(rsaAlgs, alg):
		pub, isRSA := key.public.(*rsa.PublicKey)
		if !isRSA {
			return invalid("key for the %s algorithm must be an RSA public key", alg)
		}
		ch, h := hashFor(alg)
		d := h()
		d.Write(input)
		ok = rsa.VerifyPKCS1v15(pub, ch, d.Sum(nil), p.signature) == nil
	case slices.Contains(ecAlgs, alg):
		pub, isEC := key.public.(*ecdsa.PublicKey)
		if !isEC {
			return invalid("key for the %s algorithm must be an EC public key", alg)
		}
		size := (pub.Curve.Params().BitSize + 7) / 8
		if len(p.signature) == 2*size {
			_, h := hashFor(alg)
			d := h()
			d.Write(input)
			r := new(big.Int).SetBytes(p.signature[:size])
			s := new(big.Int).SetBytes(p.signature[size:])
			ok = ecdsa.Verify(pub, d.Sum(nil), r, s)
		}
	case alg == AlgEdDSA:
		pub, isEd := key.public.(ed25519.PublicKey)
		if !isEd {
			return invalid("key for the EdDSA algorithm must be an Ed25519 public key")
		}
		ok = ed25519.Verify(pub, input, p.signature)
	default:
		return invalid("unsupported algorithm %q", alg)
	}
	if !ok {
		return invalid("signature verification failed")
	}
	return nil
}

// claims validates the payload as a JWT claims set at now.
func (p *parsed) claims(now time.Time) (Claims, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(p.payload, &members); err != nil || members == nil {
		return Claims{}, invalid("JWT Claims Set must be a top-level JSON object")
	}
	var c Claims
	for name, dst := range map[string]*string{"iss": &c.Issuer, "sub": &c.Subject, "role": &c.Role} {
		if raw, ok := members[name]; ok {
			// A non-string value is kept out of Claims but stays in Payload.
			_ = json.Unmarshal(raw, dst)
		}
	}
	for name, dst := range map[string]*time.Time{"exp": &c.ExpiresAt, "nbf": &c.NotBefore, "iat": &c.IssuedAt} {
		raw, ok := members[name]
		if !ok {
			continue
		}
		var v float64
		if err := json.Unmarshal(raw, &v); err != nil || math.IsInf(v, 0) {
			return Claims{}, invalid("%q claim must be a number", name)
		}
		sec, frac := math.Modf(v)
		*dst = time.Unix(int64(sec), int64(frac*1e9)).UTC()
	}
	// Compare with now truncated to whole seconds, as JWT numeric dates are.
	nowSec := time.Unix(now.Unix(), 0)
	if !c.NotBefore.IsZero() && c.NotBefore.After(nowSec) {
		return Claims{}, invalid(`"nbf" claim timestamp check failed`)
	}
	if !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(nowSec) {
		return Claims{}, fmt.Errorf("%w: %w", ErrInvalidToken, ErrExpired)
	}
	return c, nil
}

// SigningKey signs tokens: an HMAC secret or an EC private key.
type SigningKey struct {
	alg    string
	kid    string
	secret []byte
	ec     *ecdsa.PrivateKey
}

// Alg returns the algorithm the key signs with.
func (k SigningKey) Alg() string { return k.alg }

// SecretSigningKey returns a key signing with secret under an HMAC algorithm.
// Its tokens carry no kid.
func SecretSigningKey(secret []byte, alg string) (SigningKey, error) {
	if !IsHMAC(alg) {
		return SigningKey{}, fmt.Errorf("signing with a shared secret needs an HMAC algorithm, not %q", alg)
	}
	if len(secret) == 0 {
		return SigningKey{}, errors.New("Zero-length key is not supported") //nolint:staticcheck // upstream message
	}
	return SigningKey{alg: alg, secret: secret}, nil
}

// JWKSigningKey returns a key signing with an oct or EC JWK. Its tokens carry
// the key's kid. defaultAlg is used when the key names no algorithm.
func JWKSigningKey(k JWK, defaultAlg string) (SigningKey, error) {
	alg := k.Alg
	if alg == "" {
		alg = defaultAlg
	}
	kty, ok := keyTypeFor(alg)
	if !ok || kty != k.Kty {
		return SigningKey{}, fmt.Errorf("a %s key cannot sign %s tokens", k.Kty, alg)
	}
	switch k.Kty {
	case KeyTypeOct:
		secret, err := k.hmacKey()
		if err != nil {
			return SigningKey{}, err
		}
		key, err := SecretSigningKey(secret, alg)
		key.kid = k.Kid
		return key, err
	case KeyTypeEC:
		priv, err := k.ecPrivateKey()
		if err != nil {
			return SigningKey{}, err
		}
		if _, curveAlg, _ := ecCurve(k.Crv); curveAlg != alg {
			return SigningKey{}, fmt.Errorf("curve %s cannot be used with %s", k.Crv, alg)
		}
		return SigningKey{alg: alg, kid: k.Kid, ec: priv}, nil
	}
	return SigningKey{}, fmt.Errorf("a %s key cannot sign tokens", k.Kty)
}

// maxExpirySeconds bounds exp so that exp in milliseconds stays an exact
// integer for clients written in JavaScript.
const maxExpirySeconds = (1<<53 - 1) / 1000

// ErrInvalidExpiresIn is returned, wrapped, for an unusable token lifetime.
var ErrInvalidExpiresIn = errors.New("invalid expiresIn")

// MaxExpiresIn returns the longest lifetime, in seconds, a token signed at now
// may have.
func MaxExpiresIn(now time.Time) int64 {
	return max(0, maxExpirySeconds-now.Unix())
}

// CheckExpiresIn reports whether a lifetime of expiresIn seconds is valid at
// now: at least one second and no later than MaxExpiresIn.
func CheckExpiresIn(expiresIn int64, now time.Time) error {
	if expiresIn < 1 || expiresIn > MaxExpiresIn(now) {
		return fmt.Errorf("%w: %d", ErrInvalidExpiresIn, expiresIn)
	}
	return nil
}

// Sign returns a compact JWT of claims signed with key. It sets iat to now and,
// when expiresIn is positive, exp to now plus expiresIn seconds; expiresIn 0
// means no expiry. claims must encode as a JSON object.
func Sign(key SigningKey, claims any, now time.Time, expiresIn int64) (string, error) {
	if expiresIn != 0 {
		if err := CheckExpiresIn(expiresIn, now); err != nil {
			return "", err
		}
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("encode claims: %w", err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return "", errors.New("claims must encode as a JSON object")
	}
	iat := now.Unix()
	members["iat"] = json.RawMessage(fmt.Sprint(iat))
	if expiresIn != 0 {
		members["exp"] = json.RawMessage(fmt.Sprint(iat + expiresIn))
	}
	payload, err := json.Marshal(members)
	if err != nil {
		return "", fmt.Errorf("encode claims: %w", err)
	}
	header := map[string]string{"alg": key.alg}
	if key.kid != "" {
		header["kid"] = key.kid
	}
	rawHeader, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("encode header: %w", err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	input := enc(rawHeader) + "." + enc(payload)
	sig, err := key.sign([]byte(input))
	if err != nil {
		return "", err
	}
	return input + "." + enc(sig), nil
}

func (k SigningKey) sign(input []byte) ([]byte, error) {
	switch {
	case k.ec != nil:
		_, h := hashFor(k.alg)
		d := h()
		d.Write(input)
		r, s, err := ecdsa.Sign(rand.Reader, k.ec, d.Sum(nil))
		if err != nil {
			return nil, fmt.Errorf("sign: %w", err)
		}
		size := (k.ec.Curve.Params().BitSize + 7) / 8
		sig := make([]byte, 2*size)
		r.FillBytes(sig[:size])
		s.FillBytes(sig[size:])
		return sig, nil
	case len(k.secret) > 0:
		_, h := hashFor(k.alg)
		mac := hmac.New(h, k.secret)
		mac.Write(input)
		return mac.Sum(nil), nil
	}
	return nil, errors.New("signing key is not initialized")
}

// LooksLikeJWT reports whether s, with an optional "Bearer " prefix, has the
// shape of a compact JWS or JWE.
func LooksLikeJWT(s string) bool {
	s = strings.TrimPrefix(s, "Bearer ")
	parts := strings.Split(s, ".")
	if len(parts) != 3 && len(parts) != 5 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.Trim(p, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
			return false
		}
	}
	return true
}
