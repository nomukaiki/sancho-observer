package secrets

import "testing"

func TestRoundTrip(t *testing.T) {
	b, err := New("passphrase")
	if err != nil {
		t.Fatal(err)
	}
	c, err := b.Seal([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := b.Open(c)
	if err != nil || string(p) != "hello" {
		t.Fatalf("got %q, %v", p, err)
	}
	other, _ := New("other")
	if _, err := other.Open(c); err == nil {
		t.Fatal("expected failure with wrong key")
	}
	if _, err := New(""); err != ErrNoKey {
		t.Fatal("expected ErrNoKey")
	}
}

func TestScoped(t *testing.T) {
	b, _ := New("passphrase")
	c, err := b.SealScoped("bigquery/org-a", []byte("key"))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := b.OpenScoped("bigquery/org-a", c); err != nil || string(p) != "key" {
		t.Fatalf("got %q, %v", p, err)
	}
	if _, err := b.OpenScoped("bigquery/org-b", c); err == nil {
		t.Fatal("ciphertext must not open in another scope")
	}
	if _, err := b.Open(c); err == nil {
		t.Fatal("scoped ciphertext must not open with the master key")
	}
	if _, err := b.SealScoped("", []byte("x")); err == nil {
		t.Fatal("empty scope must be rejected")
	}
}
