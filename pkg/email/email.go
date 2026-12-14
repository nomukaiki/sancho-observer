// Package email is the engine's extension point for sending e-mail (ADR 0022). The engine
// writes the messages (for example an invitation to join an organization); a distribution
// delivers them through its provider by setting monitor.Options.Email. Without a Sender the
// engine sends nothing and people share links themselves.
package email

import (
	"context"
	"errors"
	"net/mail"
	"strings"
)

// Message is one e-mail to one recipient. The Sender chooses the From address.
type Message struct {
	// To is a bare address.
	To string
	// ReplyTo, if set, is a bare address that replies go to (for example the inviter).
	ReplyTo string
	Subject string
	// Text is the plain-text body; HTML, if set, is the same content as HTML.
	Text string
	HTML string
}

// Sender delivers messages. Send must not retain msg and should return once the provider
// has accepted it (or failed); callers bound it with a context deadline.
type Sender interface {
	Send(ctx context.Context, msg Message) error
}

// ErrInvalid is returned by Validate.
var ErrInvalid = errors.New("email: invalid message")

// Validate checks that msg has a bare recipient address, a single-line subject and a body.
// Senders call it before talking to their provider.
func Validate(msg Message) error {
	if !bare(msg.To) || (msg.ReplyTo != "" && !bare(msg.ReplyTo)) ||
		strings.TrimSpace(msg.Subject) == "" || strings.ContainsAny(msg.Subject, "\r\n") || msg.Text == "" {
		return ErrInvalid
	}
	return nil
}

// IsAddress reports whether s is a bare e-mail address ("a@b.c", no display name).
func IsAddress(s string) bool { return bare(s) }

func bare(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Name == "" && a.Address == s && len(s) <= 320
}
