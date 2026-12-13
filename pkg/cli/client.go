package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1/accountv1connect"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
	"github.com/nomukaiki/sancho-observer/pkg/mcptools"
)

// profileName returns the profile this call uses.
func (c *call) profileName(cfg *Config) (string, error) {
	name := c.g.profile
	if name == "" {
		name = c.Getenv("SANCHO_PROFILE")
	}
	if name == "" {
		name = cfg.DefaultProfile
	}
	if name == "" {
		name = "default"
	}
	return name, validProfileName(name)
}

// origin returns the Sancho origin: --url, $SANCHO_URL, the profile's, DefaultURL.
func (c *call) origin(p *Profile) (string, error) {
	for _, u := range []string{c.g.url, c.Getenv("SANCHO_URL"), p.URL, DefaultURL} {
		if u != "" {
			return normalizeURL(u)
		}
	}
	return "", usagef("no Sancho URL is set. Sign in with: sancho login --url https://<your Sancho web app>")
}

// api is a signed-in connection to the monitor API.
type api struct {
	profileName string
	profile     *Profile
	cfg         *Config
	origin      string
	session     *session
	hc          *http.Client
	servers     monitorv1connect.ServerServiceClient
	account     accountv1connect.AccountServiceClient
}

// connect loads the profile and its sign-in. With SANCHO_API_KEY set, that key is used instead
// of the profile's sign-in (automation).
func (c *call) connect() (*api, error) {
	cfg, err := c.loadConfig()
	if err != nil {
		return nil, err
	}
	name, err := c.profileName(cfg)
	if err != nil {
		return nil, err
	}
	p := cfg.Profiles[name]
	if p == nil {
		p = &Profile{}
	}
	origin, err := c.origin(p)
	if err != nil {
		return nil, err
	}
	s := &session{env: c.Env, profile: name, origin: origin, apiKey: strings.TrimSpace(c.Getenv("SANCHO_API_KEY"))}
	if s.apiKey == "" {
		creds, err := c.loadCredentials(name)
		if err != nil {
			return nil, err
		}
		if creds != nil && creds.URL != origin {
			return nil, usagef("profile %q is signed in to %s, not %s. Use --profile to pick another account, or sign in again with sancho login --url %s", name, creds.URL, origin, origin)
		}
		if creds == nil {
			return nil, &errSignedOut{name, "You are not signed in"}
		}
		s.creds = creds
	}
	base := c.HTTP.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc := &http.Client{Transport: transport{s: s, base: base}, Timeout: c.HTTP.Timeout}
	return &api{
		profileName: name, profile: p, cfg: cfg, origin: origin, session: s, hc: hc,
		servers: monitorv1connect.NewServerServiceClient(hc, origin+apiPath),
		account: accountv1connect.NewAccountServiceClient(hc, origin+apiPath),
	}, nil
}

// resolveServer turns --server (an id or a name) or the profile's default into a server id.
// It returns "" when none is given and required is false (tools then pick the most recently
// active server).
func (c *call) resolveServer(ctx context.Context, a *api, required bool) (string, error) {
	want := c.g.server
	if want == "" {
		want = c.Getenv("SANCHO_SERVER")
	}
	if want == "" {
		want = a.profile.Server
	}
	if want == "" {
		if !required {
			return "", nil
		}
		return "", usagef("which MCP server? Pass --server <id or name> (sancho servers list shows them), or set a default with sancho servers use <name>")
	}
	if _, err := uuid.Parse(want); err == nil {
		return want, nil
	}
	res, err := a.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil {
		return "", err
	}
	var matches []*monitorv1.McpServer
	for _, s := range res.Msg.GetServers() {
		if strings.EqualFold(s.GetName(), want) {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].GetId(), nil
	case 0:
		return "", usagef("no MCP server named %q. sancho servers list shows the servers and their ids", want)
	default:
		return "", usagef("%d MCP servers are named %q; pass --server with the id (sancho servers list)", len(matches), want)
	}
}

// tools returns the MCP server's tools running against this API (ADR 0021).
func (a *api) tools() map[string]mcp.Tool {
	out := map[string]mcp.Tool{}
	for _, t := range mcptools.Tools(mcptools.Options{Client: a.hc, BaseURL: a.origin + apiPath, PublicURL: a.origin}) {
		out[t.Name] = t
	}
	return out
}

// callTool runs one tool and returns its result: the summary text (may be empty) and the
// structured value as generic JSON.
func (a *api) callTool(ctx context.Context, name string, args map[string]any) (string, any, error) {
	t, ok := a.tools()[name]
	if !ok {
		return "", nil, fmt.Errorf("internal: unknown tool %s", name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", nil, err
	}
	out, err := t.Handler(ctx, raw)
	if err != nil {
		if te, ok := mcp.AsToolError(err); ok {
			return "", nil, fmt.Errorf("%s", te.Message)
		}
		return "", nil, err
	}
	text := ""
	if r, ok := out.(*mcp.Result); ok {
		text, out = r.Text, r.Structured
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", nil, err
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		return "", nil, err
	}
	return text, generic, nil
}

func (a *api) whoami(ctx context.Context) (*accountv1.GetCurrentUserResponse, error) {
	res, err := a.account.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}
