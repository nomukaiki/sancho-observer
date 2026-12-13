package oauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return
	}
	f := r.PostForm
	if _, _, ok := r.BasicAuth(); ok || f.Get("client_secret") != "" {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "only public clients are supported (token_endpoint_auth_method none)")
		return
	}
	if res := f.Get("resource"); res != "" && !s.knownResource(res) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "unknown resource")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		s.exchangeCode(w, r)
	case "refresh_token":
		s.refresh(w, r)
	case DeviceCodeGrantType:
		if len(s.o.NativeClients) == 0 {
			writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
			return
		}
		s.exchangeDeviceCode(w, r)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
	}
}

// resourceMatches reports whether the token request's optional resource parameter names
// the resource the grant was bound to.
func resourceMatches(f interface{ Get(string) string }, bound string) bool {
	res := f.Get("resource")
	return res == "" || res == bound
}

func (s *Server) exchangeCode(w http.ResponseWriter, r *http.Request) {
	f, ctx := r.PostForm, r.Context()
	code, err := s.o.Store.consumeCode(ctx, f.Get("code"))
	if err != nil {
		s.log.Error("oauth: consume code", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	switch {
	case code == nil:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown, used or expired authorization code")
		return
	case code.clientID != f.Get("client_id"):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the code was issued to another client")
		return
	case code.redirectURI != f.Get("redirect_uri") && f.Get("redirect_uri") != "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	case !pkceMatches(f.Get("code_verifier"), code.challenge):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	case !resourceMatches(f, code.resource):
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "the code was issued for another resource")
		return
	}
	s.issue(w, r, tokenRow{family: uuid.New(), clientID: code.clientID, scope: code.scope, resource: code.resource, identity: code.identity})
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	f, ctx := r.PostForm, r.Context()
	t, reused, err := s.o.Store.useRefresh(ctx, f.Get("refresh_token"))
	if err != nil {
		s.log.Error("oauth: refresh", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	if reused {
		// A rotated refresh token came back: it may have been stolen. Revoke everything
		// derived from the same authorization (OAuth 2.1 §4.3.1).
		s.log.Warn("oauth: refresh token reuse, revoking grant", "client_id", t.clientID, "subject", t.identity.Subject)
		if err := s.o.Store.revokeFamily(ctx, t.family); err != nil {
			s.log.Error("oauth: revoke family", "err", err)
		}
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token already used")
		return
	}
	if t == nil || t.clientID != f.Get("client_id") {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown, revoked or expired refresh token")
		return
	}
	if !resourceMatches(f, t.resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "the refresh token was issued for another resource")
		return
	}
	if req := strings.Fields(f.Get("scope")); len(req) > 0 {
		granted := strings.Fields(t.scope)
		for _, sc := range req {
			if !slices.Contains(granted, sc) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_scope", fmt.Sprintf("scope %q was not granted", sc))
				return
			}
		}
		t.scope = strings.Join(req, " ")
	}
	s.issue(w, r, *t)
}

func (s *Server) issue(w http.ResponseWriter, r *http.Request, t tokenRow) {
	out, err := s.o.Store.issue(r.Context(), t, s.o.AccessTTL, s.o.RefreshTTL)
	if err != nil {
		s.log.Error("oauth: issue tokens", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  out.access,
		"token_type":    "Bearer",
		"expires_in":    int(out.accessTTL.Seconds()),
		"refresh_token": out.refresh,
		"scope":         out.scope,
	})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return
	}
	if err := s.o.Store.revoke(r.Context(), r.PostForm.Get("token"), r.PostForm.Get("client_id")); err != nil {
		s.log.Error("oauth: revoke", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Protect authenticates requests to the protected resource: OAuth access tokens issued by
// this server for this resource, then StaticToken, then Anonymous. Other requests get 401
// with an RFC 9728 challenge. The Grant is stored in the request context.
func (s *Server) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := tokens.FromAuthorization(r.Header.Get("Authorization"))
		if bearer == "" {
			if s.o.Anonymous != nil {
				next.ServeHTTP(w, r.WithContext(WithGrant(r.Context(), s.o.Anonymous)))
				return
			}
			s.challenge(w, "")
			return
		}
		var g *Grant
		if strings.HasPrefix(bearer, "sat_") {
			t, err := s.o.Store.lookupAccess(r.Context(), bearer)
			if err != nil {
				s.log.Error("oauth: lookup access token", "err", err)
				http.Error(w, "authorization server unavailable", http.StatusServiceUnavailable)
				return
			}
			if t != nil && t.resource == s.resource {
				g = t.grant()
			}
		} else if s.o.StaticToken != nil {
			g = s.o.StaticToken(r, bearer)
		}
		if g == nil {
			s.challenge(w, "invalid_token")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithGrant(r.Context(), g)))
	})
}

// GrantFor returns the grant of a valid OAuth access token (from the Authorization header)
// issued for the resource at path (the primary resource or one of Options.Resources), or nil
// when the request carries no such token. It is how other handlers on the issuer origin, for
// example the monitor API, accept tokens of the built-in command-line client.
func (s *Server) GrantFor(r *http.Request, path string) (*Grant, error) {
	resource := s.ResourceURL(path)
	bearer := tokens.FromAuthorization(r.Header.Get("Authorization"))
	if resource == "" || !IsAccessToken(bearer) {
		return nil, nil
	}
	t, err := s.o.Store.lookupAccess(r.Context(), bearer)
	if err != nil || t == nil || t.resource != resource {
		return nil, err
	}
	return t.grant(), nil
}

// IsAccessToken reports whether a bearer token has the form of this server's access tokens.
func IsAccessToken(bearer string) bool { return strings.HasPrefix(bearer, "sat_") }

func (s *Server) challenge(w http.ResponseWriter, errCode string) {
	h := fmt.Sprintf(`Bearer resource_metadata=%q, scope=%q`, s.ResourceMetadataURL(), strings.Join(s.scopeNames(), " "))
	if errCode != "" {
		h += fmt.Sprintf(`, error=%q, error_description="the access token is invalid or expired"`, errCode)
	}
	w.Header().Set("WWW-Authenticate", h)
	if errCode == "" {
		errCode = "unauthorized"
	}
	writeOAuthError(w, http.StatusUnauthorized, errCode, "sign in to use this MCP server")
}
