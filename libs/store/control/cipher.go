package control

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// KeySize is the size of the encryption key: AES-256.
const KeySize = 32

// Cipher encrypts the secrets of the control database.
type Cipher struct {
	aead cipher.AEAD
}

// NewCipher returns a cipher with a KeySize-byte key.
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("control: encryption key has %d bytes, want %d", len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("control: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("control: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// Seal encrypts plaintext for one tenant's column: nonce, then ciphertext.
func (c *Cipher) Seal(tenant, column string, plaintext []byte) []byte {
	nonce := make([]byte, c.aead.NonceSize(), c.aead.NonceSize()+len(plaintext)+c.aead.Overhead())
	_, _ = rand.Read(nonce)
	return c.aead.Seal(nonce, nonce, plaintext, aad(tenant, column))
}

// Open decrypts what Seal returned for the same tenant and column.
func (c *Cipher) Open(tenant, column string, sealed []byte) ([]byte, error) {
	n := c.aead.NonceSize()
	if len(sealed) < n+c.aead.Overhead() {
		return nil, errors.New("control: ciphertext too short")
	}
	out, err := c.aead.Open(nil, sealed[:n], sealed[n:], aad(tenant, column))
	if err != nil {
		return nil, fmt.Errorf("control: decrypt %s of tenant %s: %w", column, tenant, err)
	}
	return out, nil
}

func aad(tenant, column string) []byte { return []byte(tenant + "\x00" + column) }
