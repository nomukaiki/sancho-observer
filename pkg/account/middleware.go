package account

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// OrgHeader lets the operator pick the organization a request acts in.
const OrgHeader = "X-Sancho-Org"

// AdminAuth authenticates the operator of a deployment with SANCHO_ADMIN_TOKEN. It is the
// engine's only authentication; distributions add their own (sessions, OIDC) in front of it.
type AdminAuth struct {
	// Token is SANCHO_ADMIN_TOKEN. Empty means open mode: every request without credentials
	// acts as the operator in the default organization (local development only).
	Token string
	Store *Store
	// TrustedProxyHops is the number of reverse proxies in front of the web container that
	// append to X-Forwarded-For (see ClientIP).
	TrustedProxyHops int
}

// Middleware stores the caller's Principal in the request context:
//
//   - A request that already carries a Principal (set by a distribution's middleware that
//     runs first) passes through unchanged.
//   - Authorization: Bearer <Token> → operator, in the organization named by X-Sancho-Org
//     (default organization if absent).
//   - No credentials and an empty Token → operator in the default organization.
//
// Other requests get 401.
func (a *AdminAuth) Middleware(next http.Handler) http.Handler {
	want := []byte(a.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if _, ok := PrincipalFrom(ctx); ok {
			next.ServeHTTP(w, r)
			return
		}
		ip, ua := ClientIP(r, a.TrustedProxyHops), r.UserAgent()
		bearer := tokens.FromAuthorization(r.Header.Get("Authorization"))
		switch {
		case bearer != "":
			if a.Token == "" || subtle.ConstantTimeCompare([]byte(bearer), want) != 1 {
				writeError(w, http.StatusUnauthorized, "unauthenticated", "invalid token")
				return
			}
		case a.Token != "":
			writeError(w, http.StatusUnauthorized, "unauthenticated", "admin token required")
			return
		}
		org := DefaultOrgID
		if h := r.Header.Get(OrgHeader); h != "" {
			id, err := uuid.Parse(h)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_argument", "X-Sancho-Org must be an organization id")
				return
			}
			ok, err := a.Store.OrgExists(ctx, id)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "unavailable", "database unavailable")
				return
			}
			if !ok {
				writeError(w, http.StatusNotFound, "not_found", "organization not found")
				return
			}
			org = id
		}
		p := &Principal{OrgID: org, Role: RoleOwner, Operator: true, IP: ip, UserAgent: ua}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(ctx, p)))
	})
}

// ClientIP returns the caller's address: the X-Forwarded-For entry added by the first
// trusted proxy (nginx in the web container, plus trustedHops in front of it), else the
// TCP peer. Entries further left are client-controlled and ignored.
func ClientIP(r *http.Request, trustedHops int) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		var parts []string
		for _, v := range xff {
			for _, p := range strings.Split(v, ",") {
				if p = strings.TrimSpace(p); p != "" {
					parts = append(parts, p)
				}
			}
		}
		if i := len(parts) - 1 - trustedHops; i >= 0 && i < len(parts) {
			return parts[i]
		}
		if len(parts) > 0 {
			return parts[0]
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"code":"` + code + `","message":"` + msg + `"}`))
}
