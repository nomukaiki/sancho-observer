package account

import (
	"bytes"
	"context"
	"html/template"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	"github.com/nomukaiki/sancho-observer/pkg/email"
)

// invitationSendTimeout bounds how long CreateInvitation waits for the e-mail sender.
const invitationSendTimeout = 15 * time.Second

// WithInvitationEmail makes CreateInvitation e-mail each new invitation's link to its invitee
// (ADR 0022) and returns s. It needs WithInvitationURL: without a link there is nothing to
// send. Nil: no e-mail; owners share the link themselves. A failed send does not fail the
// invitation, which is then shown without Invitation.email_time.
func (s *Service) WithInvitationEmail(sender email.Sender) *Service {
	s.mailer = sender
	return s
}

// emailInvitation sends inv's link to its invitee and records when, setting inv.EmailTime.
func (s *Service) emailInvitation(ctx context.Context, inv *accountv1.Invitation) {
	if s.mailer == nil || inv.GetUrl() == "" {
		return
	}
	msg, err := InvitationEmail(inv)
	if err == nil {
		sendCtx, cancel := context.WithTimeout(ctx, invitationSendTimeout)
		err = s.mailer.Send(sendCtx, msg)
		cancel()
	}
	if err != nil {
		s.store.log.Warn("invitation e-mail not sent", "invitation", inv.GetId(), "err", err)
		return
	}
	var at time.Time
	if err := s.store.pg.QueryRow(ctx, `UPDATE org_invitations SET emailed_at = $2 WHERE id = $1 RETURNING emailed_at`,
		uuid.MustParse(inv.GetId()), s.now()).Scan(&at); err != nil {
		s.store.log.Error("record invitation e-mail", "invitation", inv.GetId(), "err", err)
		return
	}
	inv.EmailTime = timestamppb.New(at)
}

// InvitationEmail is the e-mail that carries inv's link (inv.Url) to its invitee. Replies
// go to the inviter when the inviter is an e-mail address.
func InvitationEmail(inv *accountv1.Invitation) (email.Message, error) {
	d := invitationEmailData{
		Org:     oneLine(inv.GetOrganization().GetName(), 100),
		Inviter: oneLine(inv.GetInviter(), 320),
		Email:   inv.GetEmail(),
		URL:     inv.GetUrl(),
	}
	if t := inv.GetExpireTime(); t != nil {
		d.Expires = t.AsTime().UTC().Format("2 January 2006")
	}
	if d.Org == "" {
		d.Org = "an organization"
	}
	msg := email.Message{To: inv.GetEmail(), Subject: "You're invited to " + d.Org + " on Sancho"}
	if email.IsAddress(d.Inviter) {
		msg.ReplyTo = d.Inviter
		msg.Subject = d.Inviter + " invited you to " + d.Org + " on Sancho"
	} else {
		d.Inviter = ""
	}
	var text, html bytes.Buffer
	if err := invitationText.Execute(&text, d); err != nil {
		return email.Message{}, err
	}
	if err := invitationHTML.Execute(&html, d); err != nil {
		return email.Message{}, err
	}
	msg.Text, msg.HTML = text.String(), html.String()
	return msg, email.Validate(msg)
}

type invitationEmailData struct{ Org, Inviter, Email, URL, Expires string }

// oneLine collapses whitespace (names typed by users) and truncates to n runes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// The text template is not HTML-escaped: it is sent as text/plain.
var invitationText = texttemplate.Must(texttemplate.New("text").Parse(
	`{{if .Inviter}}{{.Inviter}} invited you{{else}}You're invited{{end}} to join {{.Org}} on Sancho, where your team sees how AI agents use its MCP servers.

Accept the invitation:
{{.URL}}

Sign in with {{.Email}}: the invitation only works for that address.{{if .Expires}} It expires on {{.Expires}}.{{end}}

If you weren't expecting this, you can ignore this e-mail.
`))

var invitationHTML = template.Must(template.New("html").Parse(`<!DOCTYPE html>
<html><body style="margin:0;padding:24px;background:#f6f7f9;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#1f2328">
<div style="max-width:520px;margin:0 auto;background:#ffffff;border:1px solid #e3e6ea;border-radius:8px;padding:28px">
<p style="margin:0 0 16px;font-size:16px;line-height:1.5">{{if .Inviter}}<strong>{{.Inviter}}</strong> invited you{{else}}You're invited{{end}} to join <strong>{{.Org}}</strong> on Sancho, where your team sees how AI agents use its MCP servers.</p>
<p style="margin:24px 0"><a href="{{.URL}}" style="display:inline-block;background:#1f6feb;color:#ffffff;text-decoration:none;font-weight:600;padding:10px 18px;border-radius:6px">Accept the invitation</a></p>
<p style="margin:0 0 12px;font-size:14px;line-height:1.5;color:#57606a">Sign in with <strong>{{.Email}}</strong>: the invitation only works for that address.{{if .Expires}} It expires on {{.Expires}}.{{end}}</p>
<p style="margin:0 0 12px;font-size:13px;line-height:1.5;color:#57606a">Or open this link: <a href="{{.URL}}" style="color:#1f6feb;word-break:break-all">{{.URL}}</a></p>
<p style="margin:16px 0 0;font-size:13px;line-height:1.5;color:#8c959f">If you weren't expecting this, you can ignore this e-mail.</p>
</div></body></html>
`))
