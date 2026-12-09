package token

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Key types.
const (
	KeyTypeOct = "oct"
	KeyTypeRSA = "RSA"
	KeyTypeEC  = "EC"
	KeyTypeOKP = "OKP"
)

// minRSABits is the smallest RSA modulus accepted for RS* signatures.
const minRSABits = 2048

// JWK is a JSON Web Key (RFC 7517). Only the members gstor uses are kept.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid,omitempty"`
	// Alg restricts the key to one algorithm. An absent alg allows any
	// algorithm of the key's type; a present but different one, the empty
	// string included, rejects the token.
	Alg string `json:"alg,omitempty"`
	Crv string `json:"crv,omitempty"`
	// K is the symmetric key of an oct key.
	K string `json:"k,omitempty"`
	// N and E are the public RSA modulus and exponent.
	N string `json:"n,omitempty"`
	E string `json:"e,omitempty"`
	// X and Y are the public EC or OKP coordinates.
	X string `json:"x,omitempty"`
	Y string `json:"y,omitempty"`
	// D is the private EC or OKP scalar, or the RSA private exponent.
	D string `json:"d,omitempty"`

	// algSet records an alg member present in JSON, even when empty.
	algSet bool
}

// UnmarshalJSON decodes a JWK, remembering whether alg was present.
func (k *JWK) UnmarshalJSON(data []byte) error {
	type plain JWK
	var v struct {
		plain
		Alg *string `json:"alg"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*k = JWK(v.plain)
	if v.Alg != nil {
		k.Alg, k.algSet = *v.Alg, true
	}
	return nil
}

// hasAlg reports whether the key names an algorithm, possibly the empty one.
func (k *JWK) hasAlg() bool { return k.algSet || k.Alg != "" }

// allows reports whether the key may verify tokens signed with alg.
func (k *JWK) allows(alg string) bool { return !k.hasAlg() || k.Alg == alg }

// JWKS is a JSON Web Key Set.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// PublicJWK returns the public half of an asymmetric key, keeping only the
// public members (an allowlist, so private members never leak). It fails for
// oct keys, which have no public form.
func PublicJWK(k JWK) (JWK, error) {
	pub := JWK{Kty: k.Kty, Kid: k.Kid, Alg: k.Alg, algSet: k.algSet}
	switch k.Kty {
	case KeyTypeRSA:
		pub.N, pub.E = k.N, k.E
	case KeyTypeEC:
		pub.Crv, pub.X, pub.Y = k.Crv, k.X, k.Y
	case KeyTypeOKP:
		pub.Crv, pub.X = k.Crv, k.X
	default:
		return JWK{}, fmt.Errorf("cannot derive a public jwk for kty %q", k.Kty)
	}
	return pub, nil
}

// GenerateHS512 returns a new random HS512 key.
func GenerateHS512() (JWK, error) {
	secret := make([]byte, 64)
	if _, err := rand.Read(secret); err != nil {
		return JWK{}, fmt.Errorf("generate HS512 key: %w", err)
	}
	return JWK{Kty: KeyTypeOct, Alg: AlgHS512, K: base64.RawURLEncoding.EncodeToString(secret)}, nil
}

// GenerateES256 returns a new ES256 (P-256) key pair, private scalar included.
func GenerateES256() (JWK, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return JWK{}, fmt.Errorf("generate ES256 key: %w", err)
	}
	pub, err := priv.PublicKey.Bytes()
	if err != nil {
		return JWK{}, fmt.Errorf("encode ES256 public key: %w", err)
	}
	d, err := priv.Bytes()
	if err != nil {
		return JWK{}, fmt.Errorf("encode ES256 private key: %w", err)
	}
	size := (len(pub) - 1) / 2
	enc := base64.RawURLEncoding.EncodeToString
	return JWK{
		Kty: KeyTypeEC, Alg: AlgES256, Crv: "P-256",
		X: enc(pub[1 : 1+size]), Y: enc(pub[1+size:]), D: enc(d),
	}, nil
}

// decodeKeyBytes decodes a base64 JWK member. Symmetric keys are accepted in
// standard or URL alphabet, padded or not, as stored keys vary.
func decodeKeyBytes(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	if strings.ContainsAny(s, "+/") {
		return base64.RawStdEncoding.DecodeString(s)
	}
	return base64.RawURLEncoding.DecodeString(s)
}

func decodeMember(name, s string) ([]byte, error) {
	if s == "" {
		return nil, fmt.Errorf("jwk is missing %q", name)
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("jwk member %q: %w", name, err)
	}
	return b, nil
}

// hmacKey returns the secret of an oct key.
func (k *JWK) hmacKey() ([]byte, error) {
	if k.Kty != KeyTypeOct || k.K == "" {
		return nil, errors.New("jwk is not an oct key")
	}
	b, err := decodeKeyBytes(k.K)
	if err != nil {
		return nil, fmt.Errorf("jwk member \"k\": %w", err)
	}
	return b, nil
}

func ecCurve(crv string) (elliptic.Curve, string, error) {
	switch crv {
	case "P-256":
		return elliptic.P256(), AlgES256, nil
	case "P-384":
		return elliptic.P384(), AlgES384, nil
	case "P-521":
		return elliptic.P521(), AlgES512, nil
	}
	return nil, "", fmt.Errorf("unsupported EC curve %q", crv)
}

// publicKey returns the verification key of an asymmetric JWK for alg.
func (k *JWK) publicKey(alg string) (any, error) {
	switch k.Kty {
	case KeyTypeRSA:
		n, err := decodeMember("n", k.N)
		if err != nil {
			return nil, err
		}
		e, err := decodeMember("e", k.E)
		if err != nil {
			return nil, err
		}
		exp := new(big.Int).SetBytes(e)
		if !exp.IsInt64() || exp.Int64() < 2 || exp.Int64() > 1<<31-1 {
			return nil, errors.New("invalid RSA public exponent")
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exp.Int64())}
		if pub.N.BitLen() < minRSABits {
			return nil, fmt.Errorf("%s requires key modulusLength to be %d bits or larger", alg, minRSABits)
		}
		return pub, nil
	case KeyTypeEC:
		curve, curveAlg, err := ecCurve(k.Crv)
		if err != nil {
			return nil, err
		}
		if curveAlg != alg {
			return nil, fmt.Errorf("curve %s cannot be used with %s", k.Crv, alg)
		}
		x, err := decodeMember("x", k.X)
		if err != nil {
			return nil, err
		}
		y, err := decodeMember("y", k.Y)
		if err != nil {
			return nil, err
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(x) != size || len(y) != size {
			return nil, errors.New("invalid EC point")
		}
		return ecdsa.ParseUncompressedPublicKey(curve, append(append([]byte{4}, x...), y...))
	case KeyTypeOKP:
		if k.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported OKP curve %q", k.Crv)
		}
		x, err := decodeMember("x", k.X)
		if err != nil {
			return nil, err
		}
		if len(x) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Ed25519 public key")
		}
		return ed25519.PublicKey(x), nil
	}
	return nil, fmt.Errorf("unsupported key type %q", k.Kty)
}

// ecPrivateKey returns the signing key of an EC JWK.
func (k *JWK) ecPrivateKey() (*ecdsa.PrivateKey, error) {
	curve, _, err := ecCurve(k.Crv)
	if err != nil {
		return nil, err
	}
	d, err := decodeMember("d", k.D)
	if err != nil {
		return nil, err
	}
	return ecdsa.ParseRawPrivateKey(curve, d)
}
