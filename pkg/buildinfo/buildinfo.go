// Package buildinfo holds the version and commit a binary was built from. Both are set at build
// time:
//
//	go build -ldflags "-X github.com/nomukaiki/sancho-observer/pkg/buildinfo.Version=v1.2.3 \
//	  -X github.com/nomukaiki/sancho-observer/pkg/buildinfo.Commit=$(git rev-parse HEAD)"
//
// A distribution sets them for its own build the same way; the health endpoint
// (pkg/httpserver) and the web UI report what it set. Without ldflags, Commit falls back to
// the VCS revision Go stamps into binaries built from a checkout.
package buildinfo

import (
	"runtime/debug"
	"sync"
)

var (
	// Version is the release this binary belongs to, "dev" when not set.
	Version = "dev"
	// Commit is the full commit hash the binary was built from, empty when unknown.
	Commit = ""
)

// Info is the build a running binary reports.
type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit,omitempty"`
}

var vcsRevision = sync.OnceValue(func() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	rev, dirty := "", false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev != "" && dirty {
		rev += "-dirty"
	}
	return rev
})

// Get returns the version and commit of the running binary.
func Get() Info {
	v := Version
	if v == "" {
		v = "dev"
	}
	c := Commit
	if c == "" {
		c = vcsRevision()
	}
	return Info{Version: v, Commit: c}
}
