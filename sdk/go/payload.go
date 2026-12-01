package sancho

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// maxPayload is the maximum size of each captured payload field.
const maxPayload = 64 * 1024

const redacted = "[REDACTED]"

// Keys are normalised (lower case, without "-", "_" and ".") before matching.
var (
	sensitiveParts    = []string{"password", "passwd", "passphrase", "secret", "credential", "privatekey", "apikey", "cookie"}
	sensitiveSuffixes = []string{"token", "auth", "authorization", "sessionid", "accesskey", "signature"}
	keyNormaliser     = strings.NewReplacer("-", "", "_", "", ".", "")
)

// DefaultRedactKey reports whether the value of an object key is redacted from captured
// payloads. The key is lower-cased and stripped of "-", "_" and "."; it is redacted when
// it contains password, passwd, passphrase, secret, credential, privatekey, apikey or
// cookie, or ends with token, auth, authorization, sessionid, accesskey or signature. So
// "access_token" and "X-Api-Key" are redacted while "max_tokens" and "author" are kept.
func DefaultRedactKey(key string) bool {
	k := keyNormaliser.Replace(strings.ToLower(key))
	for _, s := range sensitiveParts {
		if strings.Contains(k, s) {
			return true
		}
	}
	for _, s := range sensitiveSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

// redactAndTruncate replaces the values of sensitive keys anywhere in the JSON document
// and truncates the result to maxPayload bytes. Input that is not valid JSON is kept as a
// string but still truncated.
func redactAndTruncate(s string, redactKey func(string) bool) (string, bool) {
	if s == "" {
		return "", false
	}
	if redactKey == nil {
		redactKey = DefaultRedactKey
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err == nil {
		if out, err := marshalNoEscape(redactValue(v, redactKey)); err == nil {
			s = string(out)
		}
	}
	if len(s) <= maxPayload {
		return s, false
	}
	return truncateString(s, maxPayload), true
}

func redactValue(v any, redactKey func(string) bool) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if redactKey(k) {
				x[k] = redacted
			} else {
				x[k] = redactValue(val, redactKey)
			}
		}
	case []any:
		for i, val := range x {
			x[i] = redactValue(val, redactKey)
		}
	}
	return v
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// truncateString cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s[max(0, len(s)-utf8.UTFMax):]) {
		s = s[:len(s)-1]
	}
	return s
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newUUID returns a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
