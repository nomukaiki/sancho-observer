// Package apiauth lets OAuth clients built into a deployment, namely the sancho command-line
// tool, call the monitor API with OAuth access tokens (ADR 0021).
//
// The tokens come from the same authorization server as the MCP server's (package oauth), but
// are bound to a different resource, <origin>/api, so MCP tokens are not accepted by the API
// and API tokens not by /mcp. Middleware turns a valid token into the caller's
// account.Principal (membership checked again on every request) and keeps the oauth.Grant in
// the context, so monitor.ScopeInterceptor limits the call to the grant's scopes.
package apiauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/mcpserver"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// Path is where the web app serves the monitor API on its origin (nginx proxies /api/ to the
// monitor); <origin>/api is the OAuth resource (token audience).
const Path = "/api"

// Scopes offered to the command-line client.
var Scopes = []oauth.Scope{
	{Name: account.ScopeAnalyticsRead, Description: "Read analytics of your MCP servers, their ingest tokens' names and your dashboards"},
	{Name: account.ScopeDashboardsWrite, Description: "Create, change and delete dashboards"},
	{Name: account.ScopeServersWrite, Description: "Register MCP servers and change their settings"},
	{Name: account.ScopeTokensWrite, Description: "Create and revoke ingest tokens"},
}

// ScopeNames lists the names of Scopes.
func ScopeNames() []string {
	out := make([]string, len(Scopes))
	for i, s := range Scopes {
		out[i] = s.Name
	}
	return out
}

// CLIClientID is the OAuth client id of the sancho command-line tool.
const CLIClientID = "sancho-cli"

// CLIClient is the built-in OAuth client of the sancho command-line tool (oauth.Options.NativeClients).
var CLIClient = oauth.NativeClient{ID: CLIClientID, Name: "Sancho CLI"}

// Resource is the API's entry for oauth.Options.Resources.
func Resource() oauth.Resource {
	return oauth.Resource{Path: Path, Name: "Sancho", Scopes: Scopes}
}

// Options configures Middleware.
type Options struct {
	// OAuth is the authorization server; Resource() must be among its Options.Resources.
	OAuth *oauth.Server
	// Accounts checks the grant's organization and membership on every request. Required
	// unless Context is set.
	Accounts *account.Store
	// TrustedProxyHops is used to find the client IP for the Principal.
	TrustedProxyHops int
	// Context derives the request context (with an account.Principal) from the grant. Nil
	// means mcpserver.PrincipalContext(Accounts, TrustedProxyHops).
	Context func(r *http.Request, g *oauth.Grant) (context.Context, error)
	Logger  *slog.Logger
}

// Middleware returns monitor.Options.Middleware for OAuth access tokens: requests with one
// act as its user in its organization; requests with an invalid or expired one get 401;
// all other requests (sessions, the operator token) go to next unchanged. Chain it in front
// of the deployment's own authentication: apiauth.Middleware(o)(admin.Middleware(mux)).
func Middleware(o Options) (func(http.Handler) http.Handler, error) {
	if o.OAuth == nil || o.OAuth.ResourceURL(Path) == "" {
		return nil, errors.New("apiauth: OAuth must serve the " + Path + " resource (oauth.Options.Resources)")
	}
	if o.Context == nil {
		if o.Accounts == nil {
			return nil, errors.New("apiauth: Accounts or Context is required")
		}
		o.Context = mcpserver.PrincipalContext(o.Accounts, o.TrustedProxyHops)
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	metadata := o.OAuth.Issuer() + "/.well-known/oauth-protected-resource" + Path
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !oauth.IsAccessToken(tokens.FromAuthorization(r.Header.Get("Authorization"))) {
				next.ServeHTTP(w, r)
				return
			}
			g, err := o.OAuth.GrantFor(r, Path)
			if err != nil {
				log.Error("api: look up access token", "err", err)
				writeError(w, http.StatusServiceUnavailable, "unavailable", "the authorization server is unavailable; try again later")
				return
			}
			if g == nil {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token"`, metadata))
				writeError(w, http.StatusUnauthorized, "unauthenticated", "the access token is invalid or expired; sign in again")
				return
			}
			ctx, err := o.Context(r, g)
			if errors.Is(err, mcpserver.ErrNoAccess) {
				writeError(w, http.StatusForbidden, "permission_denied", "you are no longer a member of the organization this sign-in was for; sign in again")
				return
			}
			if err != nil {
				log.Error("api: resolve caller", "err", err)
				writeError(w, http.StatusServiceUnavailable, "unavailable", "temporarily unavailable; try again later")
				return
			}
			next.ServeHTTP(w, r.WithContext(oauth.WithGrant(ctx, g)))
		})
	}, nil
}

// writeError answers in the Connect error format, so Connect clients read code and message.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"code":%q,"message":%q}`, code, msg)
}
