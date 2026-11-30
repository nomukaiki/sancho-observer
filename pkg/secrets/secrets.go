// Package secrets encrypts small secrets (e.g. the BigQuery service account key) at rest
// with AES-256-GCM. The master key is derived from SANCHO_SECRET_KEY with SHA-256.
//
// Seal/Open use the master key directly (version 1, single-tenant releases). SealScoped/
// OpenScoped derive a separate key per scope (e.g. "bigquery/<org id>") with HKDF-SHA256
// and bind the ciphertext to the scope as associated data, so a ciphertext copied to another
// organization's row cannot be decrypted there (version 2).
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
)

// ErrNoKey means no secret key is configured.
var ErrNoKey = errors.New("SANCHO_SECRET_KEY is not set")

type Box struct {
	master [32]byte
	aead   cipher.AEAD
}

// New returns a Box for the given passphrase, or ErrNoKey when it is empty.
func New(passphrase string) (*Box, error) {
	if passphrase == "" {
		return nil, ErrNoKey
	}
	k := sha256.Sum256([]byte(passphrase))
	aead, err := newAEAD(k[:])
	if err != nil {
		return nil, err
	}
	return &Box{master: k, aead: aead}, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal returns nonce || ciphertext, encrypted with the master key.
func (b *Box) Seal(plaintext []byte) ([]byte, error) { return seal(b.aead, plaintext, nil) }

// Open reverses Seal.
func (b *Box) Open(sealed []byte) ([]byte, error) { return open(b.aead, sealed, nil) }

func (b *Box) scoped(scope string) (cipher.AEAD, error) {
	if scope == "" {
		return nil, errors.New("empty encryption scope")
	}
	key, err := hkdf.Key(sha256.New, b.master[:], nil, "sancho/v2/"+scope, 32)
	if err != nil {
		return nil, err
	}
	return newAEAD(key)
}

// SealScoped encrypts with a key derived for scope and binds the ciphertext to scope.
func (b *Box) SealScoped(scope string, plaintext []byte) ([]byte, error) {
	aead, err := b.scoped(scope)
	if err != nil {
		return nil, err
	}
	return seal(aead, plaintext, []byte(scope))
}

// OpenScoped reverses SealScoped; it fails for a ciphertext sealed for another scope.
func (b *Box) OpenScoped(scope string, sealed []byte) ([]byte, error) {
	aead, err := b.scoped(scope)
	if err != nil {
		return nil, err
	}
	return open(aead, sealed, []byte(scope))
}

func seal(aead cipher.AEAD, plaintext, ad []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plaintext, ad), nil
}

func open(aead cipher.AEAD, sealed, ad []byte) ([]byte, error) {
	n := aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("ciphertext too short")
	}
	return aead.Open(nil, sealed[:n], sealed[n:], ad)
}

// BigQueryScope is the encryption scope of an organization's BigQuery service account key.
func BigQueryScope(orgID string) string { return "bigquery/" + orgID }
