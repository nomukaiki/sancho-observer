package collector

import (
	"slices"
	"strings"
	"testing"
)

func TestCapabilities(t *testing.T) {
	cases := []struct {
		name      string
		in        []string
		known     bool
		want      []string
		wantKnown bool
	}{
		{"unknown", nil, false, []string{}, false},
		{"declared none", nil, true, []string{}, true},
		{"keys imply known", []string{"roots"}, false, []string{"roots"}, true},
		{"sorted and deduplicated", []string{"sampling", " roots ", "sampling", "roots.listChanged"}, true,
			[]string{"roots", "roots.listChanged", "sampling"}, true},
		{"bare elicitation means form", []string{"elicitation"}, true, []string{"elicitation", "elicitation.form"}, true},
		{"explicit elicitation modes kept", []string{"elicitation", "elicitation.url"}, true, []string{"elicitation", "elicitation.url"}, true},
		{"invalid keys dropped", []string{"", "a\nb", strings.Repeat("x", 129), "extensions.io.modelcontextprotocol/ui"}, true,
			[]string{"extensions.io.modelcontextprotocol/ui"}, true},
	}
	for _, c := range cases {
		got, known := Capabilities(c.in, c.known)
		if !slices.Equal(got, c.want) || known != c.wantKnown {
			t.Errorf("%s: got %q %v, want %q %v", c.name, got, known, c.want, c.wantKnown)
		}
	}

	many := make([]string, 100)
	for i := range many {
		many[i] = "experimental.k" + strings.Repeat("x", i%50) + string(rune('a'+i%26))
	}
	if got, _ := Capabilities(many, true); len(got) > maxCapabilities || !slices.IsSorted(got) {
		t.Fatalf("not bounded/sorted: %d", len(got))
	}
}
