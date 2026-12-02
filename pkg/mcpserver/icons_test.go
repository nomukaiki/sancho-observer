package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIcons(t *testing.T) {
	icons := DefaultIcons("https://app.example.com/")
	if len(icons) != 2 || icons[0].Src != "https://app.example.com/icon-256.png" || icons[0].MimeType != "image/png" {
		t.Fatalf("PNG must come first, on the origin: %+v", icons)
	}
	// The files must exist in the web UI's public directory, which serves them at the root.
	for _, ic := range icons {
		name := ic.Src[strings.LastIndex(ic.Src, "/")+1:]
		if _, err := os.Stat(filepath.Join("..", "..", "web", "public", name)); err != nil {
			t.Errorf("icon %s is not in web/public: %v", ic.Src, err)
		}
	}
}
