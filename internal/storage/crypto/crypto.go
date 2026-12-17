// Package crypto encrypts BYOK Provider Config credentials at rest (ADR-0004):
// AES-256-GCM with a single app-level secret supplied via env var. Credentials
// are write-only after save — only the last 4 characters are kept in plaintext
// for display — so the storage layer never reads a credential back except to
// hand it to the Provider that needs it.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

// ErrKeySize is returned when the secret is not a valid AES-256 key.
var ErrKeySize = errors.New("crypto: secret must be exactly 32 bytes (AES-256)")

// version1 identifies the current sealed-blob format. The leading version byte
// makes key/algorithm rotation possible without a column migration: a future
// format bumps the byte and Open dispatches on it.
const version1 = 0x01

// Cipher seals and opens credential blobs. A sealed value is self-contained:
// version || nonce || ciphertext || tag.
type Cipher struct {
	aead cipher.AEAD
}

// New builds a Cipher from a 32-byte AES-256 key (the decoded app secret).
func New(key []byte) (*Cipher, error) {
	if len(key) != 32 {
		return nil, ErrKeySize
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: new cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: new gcm: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// Seal encrypts plaintext, returning version||nonce||ciphertext suitable for
// the provider_config.credentials_ciphertext bytea column.
func (c *Cipher) Seal(plaintext []byte) ([]byte, error) {
	return c.SealWithAAD(plaintext, nil)
}

// SealWithAAD is Seal with additional authenticated data: aad is not stored,
// but OpenWithAAD fails unless it is given the same bytes. Blobs bind their key
// this way, so a sealed payload cannot be moved to another key (ADR-0073).
func (c *Cipher) SealWithAAD(plaintext, aad []byte) ([]byte, error) {
	buf := make([]byte, 1+c.aead.NonceSize())
	buf[0] = version1
	nonce := buf[1:]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("crypto: read nonce: %w", err)
	}
	// Seal appends the ciphertext+tag to the version||nonce prefix.
	return c.aead.Seal(buf, nonce, plaintext, aad), nil
}

// Open decrypts a value produced by Seal.
func (c *Cipher) Open(sealed []byte) ([]byte, error) {
	return c.OpenWithAAD(sealed, nil)
}

// OpenWithAAD decrypts a value produced by SealWithAAD with the same aad.
func (c *Cipher) OpenWithAAD(sealed, aad []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(sealed) < 1+ns {
		return nil, errors.New("crypto: sealed value too short")
	}
	if sealed[0] != version1 {
		return nil, fmt.Errorf("crypto: unknown sealed-blob version %#x", sealed[0])
	}
	nonce, ciphertext := sealed[1:1+ns], sealed[1+ns:]
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("crypto: open: %w", err)
	}
	return plaintext, nil
}

// Last4 returns the last 4 characters of a credential for display, the only
// plaintext kept after save (ADR-0004). Shorter credentials yield what they have.
func Last4(credential string) string {
	r := []rune(credential)
	if len(r) <= 4 {
		return string(r)
	}
	return string(r[len(r)-4:])
}
