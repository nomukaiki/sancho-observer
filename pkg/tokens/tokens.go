// Package tokens creates and parses Sancho ingest tokens.
//
// Format: sancho_<public_id>_<secret>
//   - public_id: 16 chars lowercase base32 (10 random bytes); looked up in the database.
//   - secret:    52 chars lowercase base32 (32 random bytes); only sha256(secret) is stored.
//
// The fixed "sancho_" prefix lets secret scanners detect leaked tokens.
package tokens

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"strings"
)

const Prefix = "sancho_"

var enc = base32.StdEncoding.WithPadding(base32.NoPadding)

// ErrMalformed is returned for strings that are not Sancho tokens.
var ErrMalformed = errors.New("malformed sancho token")

// Token is a freshly minted token.
type Token struct {
	PublicID   string
	Secret     string
	SecretHash []byte
}

// String returns the full token value given to the user.
func (t Token) String() string { return Prefix + t.PublicID + "_" + t.Secret }

// DisplayPrefix is the non-secret part shown in UIs.
func DisplayPrefix(publicID string) string { return Prefix + publicID }

// New mints a random token.
func New() (Token, error) {
	pub := make([]byte, 10)
	sec := make([]byte, 32)
	if _, err := rand.Read(pub); err != nil {
		return Token{}, err
	}
	if _, err := rand.Read(sec); err != nil {
		return Token{}, err
	}
	t := Token{
		PublicID: strings.ToLower(enc.EncodeToString(pub)),
		Secret:   strings.ToLower(enc.EncodeToString(sec)),
	}
	t.SecretHash = Hash(t.Secret)
	return t, nil
}

// Parse splits a token into its public id and secret.
func Parse(s string) (publicID, secret string, err error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, Prefix) {
		return "", "", ErrMalformed
	}
	pub, sec, ok := strings.Cut(strings.TrimPrefix(s, Prefix), "_")
	if !ok || len(pub) != 16 || len(sec) != 52 {
		return "", "", ErrMalformed
	}
	return pub, sec, nil
}

// Hash returns sha256(secret). Secrets are 256-bit random, so a fast hash is sufficient.
func Hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// Equal compares a secret with a stored hash in constant time.
func Equal(secret string, hash []byte) bool {
	return subtle.ConstantTimeCompare(Hash(secret), hash) == 1
}

// FromAuthorization extracts the token from an "Authorization: Bearer ..." header value.
func FromAuthorization(h string) string {
	const p = "Bearer "
	if len(h) > len(p) && strings.EqualFold(h[:len(p)], p) {
		return strings.TrimSpace(h[len(p):])
	}
	return ""
}
