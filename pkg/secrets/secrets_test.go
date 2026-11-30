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
