// Package oauth is the OAuth 2.1 authorization server and resource-server middleware that
// protect the Sancho MCP endpoint (ADR 0008), following the MCP authorization spec:
//
//   - RFC 9728 protected-resource metadata and WWW-Authenticate challenges;
//   - RFC 8414 authorization-server metadata, RFC 9207 iss in authorization responses;
//   - authorization code with PKCE (S256 only) for public clients;
//   - RFC 8707 resource indicators: codes and tokens are bound to the MCP endpoint URL;
//   - client registration by Client ID Metadata Documents and RFC 7591 dynamic registration;
//   - refresh-token rotation with reuse detection, RFC 7009 revocation.
//
// The server never authenticates people itself. It asks a SignIn hook for the user signed
// in to the app in the current browser (an account.Principal) and sends the browser through
// the app's own sign-in when there is none, so MCP clients use exactly the same sign-in as
// the web app. Every authorization is bound to the Principal's organization (ADR 0006):
// codes and tokens store it, and Grant.Identity.OrgID carries it to the resource.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// Identity is who an authorization was granted by and in which organization, derived from
// the Principal returned by SignIn. It is stored with codes and tokens and handed back with
// every Grant.
type Identity struct {
	// Subject is the user id, or OperatorSubject for the operator (SANCHO_ADMIN_TOKEN).
	Subject string `json:"sub"`
	// Name is shown on the consent page, e.g. an e-mail address.
	Name string `json:"name"`
	// OrgID is the organization the authorization acts in. It is stored in the org_id
	// column of codes and tokens, which is authoritative.
	OrgID uuid.UUID `json:"org"`
	// Claims carries distribution-specific attributes.
	Claims map[string]string `json:"claims,omitempty"`
}

// OperatorSubject is the Subject of the operator.
const OperatorSubject = "operator"

// IdentityOf returns the identity of a signed-in caller.
func IdentityOf(p *account.Principal) Identity {
	if p.Operator {
		return Identity{Subject: OperatorSubject, Name: "Operator (admin token)", OrgID: p.OrgID}
	}
	return Identity{Subject: p.UserID.String(), Name: p.Email, OrgID: p.OrgID}
}

// IsOperator reports whether the identity is the operator's.
func (id Identity) IsOperator() bool { return id.Subject == OperatorSubject }

// Grant is the authorization behind a request to the protected resource.
type Grant struct {
	Identity  Identity
	ClientID  string
	Scopes    []string
	Resource  string
	ExpiresAt time.Time
}

// HasScope reports whether the grant includes scope.
func (g *Grant) HasScope(scope string) bool { return slices.Contains(g.Scopes, scope) }

type grantKey struct{}

// WithGrant returns a context carrying g.
func WithGrant(ctx context.Context, g *Grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

// GrantFrom returns the grant set by Server.Protect.
func GrantFrom(ctx context.Context) (*Grant, bool) {
	g, ok := ctx.Value(grantKey{}).(*Grant)
	return g, ok && g != nil
}

// SignIn connects the authorization endpoint to the application's own sign-in.
type SignIn interface {
	// CurrentUser returns the caller signed in to the application in this browser, in the
	// organization they are working in, or nil. The authorization is bound to p.OrgID.
	CurrentUser(r *http.Request) (*account.Principal, error)
	// StartSignIn answers r so that the browser signs in and then returns to returnTo, a
	// same-origin path with query (the authorization request).
	StartSignIn(w http.ResponseWriter, r *http.Request, returnTo string)
}

// RouteRegistrar is implemented by SignIn hooks that serve their own pages (for example a
// sign-in form) on the authorization server's mux.
type RouteRegistrar interface {
	RegisterRoutes(mux *http.ServeMux)
}

// Scope is an OAuth scope offered to clients.
type Scope struct {
	Name        string
	Description string // shown on the consent page
}

// Options configures a Server.
type Options struct {
	// Issuer is the public origin of the application, e.g. https://app.example.com. It is
	// the authorization server's issuer identifier.
	Issuer string
	// ResourcePath is the path of the protected resource on the issuer origin, e.g. "/mcp".
	ResourcePath string
	// ResourceName is shown in metadata and on the consent page.
	ResourceName string
	Scopes       []Scope

	Store  *Store
	SignIn SignIn

	// StaticToken optionally accepts non-OAuth bearer tokens on the resource (for example
	// the operator's admin token). It returns nil for unknown tokens. The returned grant
	// must name an organization (Identity.OrgID).
	StaticToken func(r *http.Request, token string) *Grant
	// Anonymous, when set, is the grant used for requests without a bearer token (open
	// development mode only).
	Anonymous *Grant

	AccessTTL  time.Duration // default 1h
	RefreshTTL time.Duration // default 30 days
	CodeTTL    time.Duration // default 5 minutes

	// DisableDynamicRegistration turns off RFC 7591 registration (deprecated by MCP
	// 2026-07-28 in favour of client metadata documents).
	DisableDynamicRegistration bool
	// MetadataClient fetches client metadata documents. Nil means a client that only
	// connects to public IP addresses.
	MetadataClient *http.Client

	Logger *slog.Logger
}

// Server serves the authorization endpoints and protects the resource.
type Server struct {
	o        Options
	issuer   *url.URL
	resource string
	log      *slog.Logger
}

// NewServer validates o and returns a Server.
func NewServer(o Options) (*Server, error) {
	u, err := url.Parse(strings.TrimSuffix(o.Issuer, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, errors.New("oauth: Issuer must be an origin such as https://app.example.com")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, errors.New("oauth: Issuer must use https (http is allowed for localhost only)")
	}
	u.Path = ""
	if !strings.HasPrefix(o.ResourcePath, "/") {
		return nil, errors.New("oauth: ResourcePath must start with /")
	}
	if o.Store == nil || o.SignIn == nil {
		return nil, errors.New("oauth: Store and SignIn are required")
	}
	if o.AccessTTL <= 0 {
		o.AccessTTL = time.Hour
	}
	if o.RefreshTTL <= 0 {
		o.RefreshTTL = 30 * 24 * time.Hour
	}
	if o.CodeTTL <= 0 {
		o.CodeTTL = 5 * time.Minute
	}
	if o.ResourceName == "" {
		o.ResourceName = "MCP server"
	}
	if o.MetadataClient == nil {
		o.MetadataClient = publicOnlyClient()
	}
	s := &Server{o: o, issuer: u, resource: u.String() + o.ResourcePath, log: o.Logger}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s, nil
}

// Issuer returns the issuer identifier (the public origin).
func (s *Server) Issuer() string { return s.issuer.String() }

// Resource returns the canonical URL of the protected resource (the token audience).
func (s *Server) Resource() string { return s.resource }

// ResourceMetadataURL is the RFC 9728 metadata URL for the resource (path-suffixed form).
func (s *Server) ResourceMetadataURL() string {
	return s.Issuer() + "/.well-known/oauth-protected-resource" + s.o.ResourcePath
}

func (s *Server) scopeNames() []string {
	out := make([]string, len(s.o.Scopes))
	for i, sc := range s.o.Scopes {
		out[i] = sc.Name
	}
	return out
}

// RegisterRoutes adds the metadata documents and the /oauth/* endpoints to mux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	prm := cors(http.HandlerFunc(s.protectedResourceMetadata))
	mux.Handle("/.well-known/oauth-protected-resource", prm)
	mux.Handle("/.well-known/oauth-protected-resource"+s.o.ResourcePath, prm)
	mux.Handle("/.well-known/oauth-authorization-server", cors(http.HandlerFunc(s.authorizationServerMetadata)))
	mux.HandleFunc("/oauth/authorize", s.authorize)
	mux.Handle("/oauth/token", cors(http.HandlerFunc(s.token)))
	mux.Handle("/oauth/revoke", cors(http.HandlerFunc(s.revoke)))
	if !s.o.DisableDynamicRegistration {
		mux.Handle("/oauth/register", cors(http.HandlerFunc(s.register)))
	}
	if rr, ok := s.o.SignIn.(RouteRegistrar); ok {
		rr.RegisterRoutes(mux)
	}
}

func (s *Server) protectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.resource,
		"authorization_servers":    []string{s.Issuer()},
		"scopes_supported":         s.scopeNames(),
		"bearer_methods_supported": []string{"header"},
		"resource_name":            s.o.ResourceName,
	})
}

func (s *Server) authorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	md := map[string]any{
		"issuer":                                         s.Issuer(),
		"authorization_endpoint":                         s.Issuer() + "/oauth/authorize",
		"token_endpoint":                                 s.Issuer() + "/oauth/token",
		"revocation_endpoint":                            s.Issuer() + "/oauth/revoke",
		"scopes_supported":                               s.scopeNames(),
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"authorization_response_iss_parameter_supported": true,
		"client_id_metadata_document_supported":          true,
	}
	if !s.o.DisableDynamicRegistration {
		md["registration_endpoint"] = s.Issuer() + "/oauth/register"
	}
	writeJSON(w, http.StatusOK, md)
}

// cors allows cross-origin, credential-less calls (browser-based MCP clients).
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// newToken returns prefix + 256+ bits of randomness.
func newToken(prefix string) string { return prefix + rand.Text() + rand.Text() }

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "[::1]"
}
