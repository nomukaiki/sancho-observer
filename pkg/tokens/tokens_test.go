package tokens

import "testing"

func TestRoundTrip(t *testing.T) {
	tok, err := New()
	if err != nil {
		t.Fatal(err)
	}
	pub, sec, err := Parse(tok.String())
	if err != nil {
		t.Fatal(err)
	}
	if pub != tok.PublicID || sec != tok.Secret {
		t.Fatalf("parse mismatch: %q %q", pub, sec)
	}
	if !Equal(sec, tok.SecretHash) {
		t.Fatal("hash mismatch")
	}
	if Equal(sec+"x", tok.SecretHash) {
		t.Fatal("hash should not match")
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{"", "sancho_", "sancho_abc_def", "other_aaaaaaaaaaaaaaaa_" + string(make([]byte, 52))} {
		if _, _, err := Parse(s); err == nil {
			t.Errorf("expected error for %q", s)
		}
	}
}

func TestFromAuthorization(t *testing.T) {
	if got := FromAuthorization("Bearer abc"); got != "abc" {
		t.Fatalf("got %q", got)
	}
	if got := FromAuthorization("bearer  abc "); got != "abc" {
		t.Fatalf("got %q", got)
	}
	if got := FromAuthorization("Basic abc"); got != "" {
		t.Fatalf("got %q", got)
	}
}
