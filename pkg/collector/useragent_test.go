package collector

import (
	"testing"

	"github.com/google/uuid"
)

func TestProductFromUserAgent(t *testing.T) {
	cases := []struct{ ua, name, version string }{
		{"claude-code/2.1.3 (external, cli)", "claude-code", "2.1.3"},
		{"codex_cli_rs/0.40.0", "codex_cli_rs", "0.40.0"},
		{"my-agent", "my-agent", ""},
		{"  my-agent/1  ", "my-agent", "1"},
		{"node", "", ""},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)", "", ""},
		{"python-httpx/0.28.1", "", ""},
		{"Go-http-client/1.1", "", ""},
		{"(weird)", "", ""},
		{"", "", ""},
	}
	for _, c := range cases {
		name, version := productFromUserAgent(c.ua)
		if name != c.name || version != c.version {
			t.Errorf("%q: got %q %q, want %q %q", c.ua, name, version, c.name, c.version)
		}
	}
}

func TestClientHintsLearnWithinBatch(t *testing.T) {
	h := newClientHints()
	srv := uuid.New()
	rows := []Row{
		{Method: "initialize", ClientName: "Anthropic/ClaudeAI", ClientVersion: "1.0.0", UserAgent: "node"},
		{Method: "tools/list", UserAgent: "node"},
		{Method: "tools/list"}, // no User-Agent: stays unidentified
	}
	h.resolve(srv, rows)
	if r := rows[1]; r.ClientName != "Anthropic/ClaudeAI" || r.ClientVersion != "1.0.0" || !r.ClientInferred {
		t.Fatalf("learned client not applied: %+v", r)
	}
	if rows[0].ClientInferred {
		t.Fatal("self-identified row must not be marked inferred")
	}
	if r := rows[2]; r.ClientName != "" || r.ClientInferred {
		t.Fatalf("row without User-Agent changed: %+v", r)
	}
}

func TestClientHintsAcrossBatchesAndServers(t *testing.T) {
	h := newClientHints()
	a, b := uuid.New(), uuid.New()
	h.resolve(a, []Row{{ClientName: "claude-code", ClientVersion: "2.1.3", UserAgent: "claude-code/2.1.3"}})

	later := []Row{{UserAgent: "claude-code/2.1.3"}}
	h.resolve(a, later)
	if later[0].ClientName != "claude-code" || later[0].ClientVersion != "2.1.3" || !later[0].ClientInferred {
		t.Fatalf("hint from earlier batch not applied: %+v", later[0])
	}

	// Another server has not learned anything: the product token is used.
	other := []Row{{UserAgent: "claude-code/2.1.3"}}
	h.resolve(b, other)
	if other[0].ClientName != "claude-code" || !other[0].ClientInferred {
		t.Fatalf("fallback not applied: %+v", other[0])
	}
}

func TestClientHintsAmbiguous(t *testing.T) {
	h := newClientHints()
	srv := uuid.New()
	h.resolve(srv, []Row{
		{ClientName: "client-a", UserAgent: "node"},
		{ClientName: "client-b", UserAgent: "node"},
	})
	rows := []Row{{UserAgent: "node"}}
	h.resolve(srv, rows)
	if rows[0].ClientName != "" || rows[0].ClientInferred {
		t.Fatalf("ambiguous User-Agent must not be resolved: %+v", rows[0])
	}
	// Still ambiguous after the first client is seen again.
	h.resolve(srv, []Row{{ClientName: "client-a", UserAgent: "node"}})
	rows = []Row{{UserAgent: "node"}}
	h.resolve(srv, rows)
	if rows[0].ClientName != "" {
		t.Fatalf("ambiguity forgotten: %+v", rows[0])
	}
}

func TestClientHintsVersionConflictKeepsName(t *testing.T) {
	h := newClientHints()
	srv := uuid.New()
	h.resolve(srv, []Row{
		{ClientName: "sheet-add-in", ClientVersion: "1", UserAgent: "agent"},
		{ClientName: "sheet-add-in", ClientVersion: "2", UserAgent: "agent"},
	})
	rows := []Row{{UserAgent: "agent"}}
	h.resolve(srv, rows)
	if rows[0].ClientName != "sheet-add-in" || rows[0].ClientVersion != "" {
		t.Fatalf("got %+v", rows[0])
	}
}

func TestClientHintsBounded(t *testing.T) {
	h := newClientHints()
	srv := uuid.New()
	for i := range maxClientHints + 5 {
		h.resolve(srv, []Row{{ClientName: "c", UserAgent: uuid.NewString() + "/" + string(rune('a'+i%26))}})
	}
	if len(h.m) > maxClientHints {
		t.Fatalf("hints not bounded: %d", len(h.m))
	}
}
