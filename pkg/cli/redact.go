package cli

import (
	"io"
	"regexp"
)

// Secrets never reach the terminal, logs or errors: every byte the CLI writes to stderr,
// every error message and every --verbose line goes through Redact, which keeps only the
// non-secret prefix of Sancho tokens. The one exception is the token itself on stdout when
// the person asked for it (a pipe, or --reveal), written by writeSecret.

var (
	// sancho_<16 base32 public id>_<52 base32 secret>
	ingestTokenRe = regexp.MustCompile(`(sancho_[a-z2-7]{16}_)[a-z2-7]{8,}`)
	// OAuth access/refresh tokens, codes and device codes of the authorization server.
	oauthTokenRe = regexp.MustCompile(`\b(sat_|srt_|sac_|sdc_)[A-Za-z0-9]{8,}`)
	// Bearer credentials in echoed headers (for example the operator token).
	bearerRe = regexp.MustCompile(`(?i)(bearer\s+)[^\s"',]{6,}`)
)

const mask = "****"

// Redact masks every secret in s, keeping what identifies it (the token prefix).
func Redact(s string) string {
	s = ingestTokenRe.ReplaceAllString(s, "${1}"+mask)
	s = oauthTokenRe.ReplaceAllString(s, "${1}"+mask)
	return bearerRe.ReplaceAllString(s, "${1}"+mask)
}

// redactingWriter redacts each write. The CLI writes whole lines, so a token is never split
// across writes.
type redactingWriter struct{ w io.Writer }

func (r redactingWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(r.w, Redact(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}
