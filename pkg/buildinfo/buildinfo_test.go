package buildinfo

import "testing"

func TestGet(t *testing.T) {
	oldV, oldC := Version, Commit
	t.Cleanup(func() { Version, Commit = oldV, oldC })

	Version, Commit = "v1.2.3", "0123456789abcdef0123456789abcdef01234567"
	if got := Get(); got.Version != "v1.2.3" || got.Commit != Commit {
		t.Fatalf("Get() = %+v", got)
	}
	Version = ""
	if got := Get(); got.Version != "dev" {
		t.Fatalf("empty Version: Get().Version = %q, want dev", got.Version)
	}
}
