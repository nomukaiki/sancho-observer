package account

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
)

func TestInvitationEmail(t *testing.T) {
	inv := &accountv1.Invitation{
		Email:        "bob@example.com",
		Inviter:      "ann@example.com",
		Organization: &accountv1.Organization{Name: "Acme <script>\r\nBcc: x@evil.example"},
		Url:          "https://app.test/join/123",
		ExpireTime:   timestamppb.New(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)),
	}
	m, err := InvitationEmail(inv)
	if err != nil {
		t.Fatal(err)
	}
	if m.To != "bob@example.com" || m.ReplyTo != "ann@example.com" {
		t.Fatalf("addresses: %+v", m)
	}
	if strings.ContainsAny(m.Subject, "\r\n") || !strings.HasPrefix(m.Subject, "ann@example.com invited you to Acme") {
		t.Fatalf("subject %q", m.Subject)
	}
	for _, want := range []string{"https://app.test/join/123", "bob@example.com", "28 December 2026"} {
		if !strings.Contains(m.Text, want) || !strings.Contains(m.HTML, want) {
			t.Errorf("body lacks %q:\n%s\n%s", want, m.Text, m.HTML)
		}
	}
	if strings.Contains(m.HTML, "<script>") || !strings.Contains(m.HTML, "&lt;script&gt;") {
		t.Errorf("organization name not escaped in HTML:\n%s", m.HTML)
	}
	if strings.Contains(m.Text, "&lt;") {
		t.Errorf("text body is HTML-escaped:\n%s", m.Text)
	}

	// The operator (admin token) is not an address: no Reply-To, no name in the subject.
	inv.Inviter = "operator"
	m, err = InvitationEmail(inv)
	if err != nil || m.ReplyTo != "" || strings.Contains(m.Subject, "operator") || strings.Contains(m.Text, "operator") {
		t.Fatalf("operator invitation: %+v %v", m, err)
	}
}
