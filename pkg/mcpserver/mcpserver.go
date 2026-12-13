// Package mcpserver mounts the Sancho MCP server (ADR 0008) on the monitor's public
// routes: the MCP endpoint at /mcp, protected by the OAuth authorization server in package
// oauth, with the analytics and dashboard tools from package mcptools.
//
// Every MCP request acts as one account.Principal in one organization: PrincipalContext
// rebuilds it from the OAuth grant (whose organization was fixed when the user approved the
// client) and checks the membership again, so the monitor's tenant check and interceptors
// see the same caller as in the web app.
//
// Distributions reuse it with their own oauth.SignIn (the app's sign-in, returning the
// session's Principal) and, if needed, their own Context hook.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/account"

	"github.com/nomukaiki/sancho-observer/pkg/mcp"
	"github.com/nomukaiki/sancho-observer/pkg/mcptools"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
)

// Path is where the MCP endpoint is served on the public origin.
const Path = "/mcp"

// Scopes offered to MCP clients.
var Scopes = []oauth.Scope{
	{Name: mcptools.ScopeAnalyticsRead, Description: "Read analytics of your MCP servers and your dashboards"},
	{Name: mcptools.ScopeDashboardsWrite, Description: "Create, change and delete dashboards"},
	{Name: mcptools.ScopeServersWrite, Description: "Register MCP servers and change their settings"},
	{Name: mcptools.ScopeTokensWrite, Description: "Create ingest tokens and show them to the application (only when asked to)"},
}

// ScopeNames lists the names of Scopes.
func ScopeNames() []string {
	out := make([]string, len(Scopes))
	for i, s := range Scopes {
		out[i] = s.Name
	}
	return out
}

// Options configures Register.
type Options struct {
	// OAuth is the authorization server; its ResourcePath must be Path.
	OAuth *oauth.Server
	// API is the monitor API handler WITHOUT authentication middleware, with the same
	// interceptors as the public API (monitor.NewHandler with Middleware nil).
	API http.Handler
	// Accounts checks the grant's organization and membership on every request (see
	// PrincipalContext). Required unless Context is set.
	Accounts *account.Store
	// TrustedProxyHops is used to find the client IP for the Principal (account.ClientIP).
	TrustedProxyHops int
	// Context derives the request context the API needs (an account.Principal) from the
	// OAuth grant. Nil means PrincipalContext(Accounts, TrustedProxyHops). ErrNoAccess
	// rejects the request with 403, other errors with 503.
	Context func(r *http.Request, g *oauth.Grant) (context.Context, error)
	// CollectorURL is the collector address MCP servers send events to, returned as
	// SANCHO_ENDPOINT by the tools that create ingest tokens. Empty means the OAuth issuer
	// (the public origin), which is right when the collector shares the web origin as in the
	// production Compose overlay.
	CollectorURL string
	// Version is reported as serverInfo.version.
	Version string
	// Icons are reported as serverInfo.icons. Nil means DefaultIcons(OAuth.Issuer()), the
	// windmill logo served by the engine's web UI; an empty non-nil slice reports none.
	Icons  []mcp.Icon
	Logger *slog.Logger
	// Observer, when set, is told about the MCP server and every request it answers, for
	// example to report the Sancho MCP server's own usage to a Sancho collector. Observe
	// gets the request context with the caller's account.Principal.
	Observer mcp.Observer
}

// Register adds the OAuth endpoints and the MCP endpoint to mux.
func Register(mux *http.ServeMux, o Options) error {
	if o.OAuth == nil || o.API == nil {
		return errors.New("mcpserver: OAuth and API are required")
	}
	if o.Context == nil {
		if o.Accounts == nil {
			return errors.New("mcpserver: Accounts or Context is required")
		}
		o.Context = PrincipalContext(o.Accounts, o.TrustedProxyHops)
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	collectorURL := o.CollectorURL
	if collectorURL == "" {
		collectorURL = o.OAuth.Issuer()
	}
	icons := o.Icons
	if icons == nil {
		icons = DefaultIcons(o.OAuth.Issuer())
	}
	srv, err := mcp.NewServer(mcp.Options{
		Info:           mcp.Implementation{Name: "sancho", Title: "Sancho", Version: o.Version, Icons: icons},
		Instructions:   mcptools.Instructions,
		Tools:          mcptools.Tools(mcptools.Options{API: o.API, PublicURL: o.OAuth.Issuer(), CollectorURL: collectorURL}),
		Prompts:        mcptools.Prompts(mcptools.Options{API: o.API, PublicURL: o.OAuth.Issuer(), CollectorURL: collectorURL}),
		Resources:      mcptools.Resources(),
		Extensions:     mcptools.Extensions(),
		AllowedOrigins: []string{o.OAuth.Issuer()},
		Scopes: func(ctx context.Context) []string {
			if g, ok := oauth.GrantFrom(ctx); ok {
				return g.Scopes
			}
			return nil
		},
		ResourceMetadataURL: o.OAuth.ResourceMetadataURL(),
		Logger:              log.With("component", "mcp"),
		Observer:            o.Observer,
	})
	if err != nil {
		return err
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g, ok := oauth.GrantFrom(r.Context())
		if !ok {
			http.Error(w, "access denied", http.StatusForbidden)
			return
		}
		ctx, err := o.Context(r, g)
		if errors.Is(err, ErrNoAccess) {
			log.Info("mcp: caller rejected", "err", err, "subject", g.Identity.Subject, "org_id", g.Identity.OrgID)
			http.Error(w, "access denied", http.StatusForbidden)
			return
		}
		if err != nil {
			log.Error("mcp: resolve caller", "err", err)
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		srv.ServeHTTP(w, r.WithContext(ctx))
	})
	o.OAuth.RegisterRoutes(mux)
	mux.Handle(Path, o.OAuth.Protect(h))
	return nil
}

// DefaultIcons returns the Sancho windmill logo as served by the engine's web UI
// (web/public) on origin, the public origin of the monitor: a 256x256 PNG first, which every
// client can render, then the SVG.
func DefaultIcons(origin string) []mcp.Icon {
	origin = strings.TrimSuffix(origin, "/")
	return []mcp.Icon{
		{Src: origin + "/icon-256.png", MimeType: "image/png", Sizes: []string{"256x256"}},
		{Src: origin + "/logo.svg", MimeType: "image/svg+xml", Sizes: []string{"any"}},
	}
}

// ErrNoAccess is returned by PrincipalContext when the grant's user is no longer a member
// of its organization, or the organization is disabled or gone.
var ErrNoAccess = errors.New("mcpserver: no access to the organization")

// PrincipalContext returns the default Options.Context: it stores the account.Principal of
// the grant in the request context. The organization is the grant's (Identity.OrgID); the
// role is read again from the database on every request, so removed members and disabled
// organizations lose access at once. Operator grants (SANCHO_ADMIN_TOKEN) act as owner in
// any enabled organization.
func PrincipalContext(store *account.Store, trustedProxyHops int) func(r *http.Request, g *oauth.Grant) (context.Context, error) {
	return func(r *http.Request, g *oauth.Grant) (context.Context, error) {
		p, err := principal(r.Context(), store, g)
		if err != nil {
			return nil, err
		}
		p.IP, p.UserAgent = account.ClientIP(r, trustedProxyHops), r.UserAgent()
		return account.WithPrincipal(r.Context(), p), nil
	}
}

func principal(ctx context.Context, store *account.Store, g *oauth.Grant) (*account.Principal, error) {
	id := g.Identity
	if id.OrgID == uuid.Nil {
		return nil, fmt.Errorf("%w: grant without organization", ErrNoAccess)
	}
	if id.IsOperator() {
		ok, err := store.OrgExists(ctx, id.OrgID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNoAccess
		}
		return &account.Principal{OrgID: id.OrgID, Role: account.RoleOwner, Operator: true, Provider: id.Claims[oauth.ProviderClaim]}, nil
	}
	user, err := uuid.Parse(id.Subject)
	if err != nil {
		return nil, fmt.Errorf("%w: subject is not a user id", ErrNoAccess)
	}
	role, err := store.MemberRole(ctx, id.OrgID, user)
	if err != nil {
		return nil, err
	}
	if role == "" {
		return nil, ErrNoAccess
	}
	return &account.Principal{UserID: user, Email: id.Name, OrgID: id.OrgID, Role: role, Provider: id.Claims[oauth.ProviderClaim]}, nil
}
