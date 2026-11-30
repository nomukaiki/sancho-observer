// Package secrets encrypts small secrets (e.g. the BigQuery service account key) at rest
// with AES-256-GCM. The key is derived from SANCHO_SECRET_KEY with SHA-256.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
)

// ErrNoKey means no secret key is configured.
var ErrNoKey = errors.New("SANCHO_SECRET_KEY is not set")

type Box struct{ aead cipher.AEAD }

// New returns a Box for the given passphrase, or ErrNoKey when it is empty.
func New(passphrase string) (*Box, error) {
	if passphrase == "" {
		return nil, ErrNoKey
	}
	k := sha256.Sum256([]byte(passphrase))
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal returns nonce || ciphertext.
func (b *Box) Seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Open reverses Seal.
func (b *Box) Open(sealed []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("ciphertext too short")
	}
	return b.aead.Open(nil, sealed[:n], sealed[n:], nil)
}
