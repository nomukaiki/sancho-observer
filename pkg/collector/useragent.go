package collector

import (
	"strings"
	"sync"

	"github.com/google/uuid"
)

// Client identification from the HTTP User-Agent (ADR 0011).
//
// With stateless streamable HTTP and clients older than MCP 2026-07-28, only the `initialize`
// request carries clientInfo; every later request reaches the server on a fresh transport and
// the SDK cannot tell which client sent it. Those events arrive with an empty client and the
// request's User-Agent. The collector fills the client in, in this order:
//
//  1. A client learned from this server's own events: an event that identified its client and
//     carried a User-Agent teaches that the User-Agent belongs to that client. A User-Agent seen
//     with two different client names is ambiguous and never used.
//  2. The User-Agent's first product token ("claude-code/2.1.3 (...)" → claude-code 2.1.3),
//     unless it names a generic HTTP library or browser rather than an MCP client.
//
// Rows filled in this way are marked client_inferred.

// maxClientHints bounds the learned User-Agents kept per collector process. The table is
// cleared when full; it refills from the next initialize of each client.
const maxClientHints = 10_000

// genericAgents are User-Agent products of HTTP libraries, runtimes and browsers. They say
// nothing about which MCP client sent the request, so they are not used as a client name.
var genericAgents = map[string]bool{
	"mozilla": true, "node": true, "undici": true, "node-fetch": true, "axios": true, "got": true,
	"bun": true, "deno": true, "python-httpx": true, "python-requests": true, "python-urllib": true,
	"python-httpx2": true, "aiohttp": true, "go-http-client": true, "okhttp": true, "java": true, "java-http-client": true,
	"apache-httpclient": true, "reqwest": true, "hyper": true, "dart": true, "dotnet": true,
	"ruby": true, "faraday": true, "libcurl": true,
}

type hintKey struct {
	server uuid.UUID
	ua     string
}

type clientHint struct {
	name, version, title string
	ambiguous            bool
}

// clientHints remembers, per MCP server, which client each User-Agent belongs to.
type clientHints struct {
	mu sync.Mutex
	m  map[hintKey]clientHint
}

func newClientHints() *clientHints {
	return &clientHints{m: make(map[hintKey]clientHint)}
}

// resolve learns from the rows that identify their client and fills in the client of the rows
// that do not. Learning happens first so that an initialize and the requests after it can be
// resolved within one batch.
func (h *clientHints) resolve(server uuid.UUID, rows []Row) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range rows {
		if r.UserAgent != "" && r.ClientName != "" && !r.ClientInferred {
			h.learn(hintKey{server, r.UserAgent}, r)
		}
	}
	for i := range rows {
		r := &rows[i]
		if r.UserAgent == "" || r.ClientName != "" || r.ClientVersion != "" || r.ClientTitle != "" {
			continue
		}
		if c, ok := h.m[hintKey{server, r.UserAgent}]; ok && !c.ambiguous {
			r.ClientName, r.ClientVersion, r.ClientTitle, r.ClientInferred = c.name, c.version, c.title, true
			continue
		}
		if name, version := productFromUserAgent(r.UserAgent); name != "" {
			r.ClientName, r.ClientVersion, r.ClientInferred = name, version, true
		}
	}
}

func (h *clientHints) learn(k hintKey, r Row) {
	c, ok := h.m[k]
	switch {
	case !ok:
		if len(h.m) >= maxClientHints {
			clear(h.m)
		}
		h.m[k] = clientHint{name: r.ClientName, version: r.ClientVersion, title: r.ClientTitle}
	case c.ambiguous:
	case c.name != r.ClientName:
		h.m[k] = clientHint{ambiguous: true}
	default:
		// Same client, another version or title behind one User-Agent: keep what is certain.
		if c.version != r.ClientVersion {
			c.version = ""
		}
		if c.title != r.ClientTitle {
			c.title = ""
		}
		h.m[k] = c
	}
}

// productFromUserAgent returns the name and version of the first product token of ua
// ("name/version ..."), or "" when it is missing or names a generic HTTP library or browser.
func productFromUserAgent(ua string) (name, version string) {
	tok, _, _ := strings.Cut(strings.TrimSpace(ua), " ")
	name, version, _ = strings.Cut(tok, "/")
	if name == "" || strings.ContainsAny(name, "()[]{};,\"") || genericAgents[strings.ToLower(name)] {
		return "", ""
	}
	return trunc(name, maxShortLen), trunc(version, maxShortLen)
}
