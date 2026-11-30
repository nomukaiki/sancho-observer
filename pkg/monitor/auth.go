package monitor

import (
	"crypto/subtle"
	"net/http"

	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// RequireAdminToken protects the API with a static bearer token. An empty token disables
// the check (local development only).
func RequireAdminToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(tokens.FromAuthorization(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"admin token required"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}
