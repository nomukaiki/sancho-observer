// Command custom-monitor shows how a distribution built on the Sancho engine (for example
// a hosted service in its own repository) runs the monitor API with its own
// authentication, authorization and extra routes, without patching the engine.
//
// It is compiled in CI so the extension points in pkg/monitor stay usable. See
// docs/open-core.md. Run it like cmd/monitor, with EXAMPLE_API_KEY set.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"connectrpc.com/connect"

	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/httpserver"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

// authenticate stands in for a real sign-in system (sessions, OIDC, API keys): it stores
// the caller as an account.Principal in the request context, or answers 401. The engine
// scopes every RPC to the Principal's organization.
func authenticate(apiKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := tokens.FromAuthorization(r.Header.Get("Authorization"))
			if apiKey == "" || subtle.ConstantTimeCompare([]byte(got), []byte(apiKey)) != 1 {
				http.Error(w, "unauthenticated", http.StatusUnauthorized)
				return
			}
			// A real system would look up the user and the active organization, and the
			// user's role in it (account.Store.MemberRole).
			p := &account.Principal{Email: "example-user@example.com", OrgID: account.DefaultOrgID, Role: account.RoleMember}
			next.ServeHTTP(w, r.WithContext(account.WithPrincipal(r.Context(), p)))
		})
	}
}

// readOnly runs on every monitor RPC after the engine's tenant check. It shows a
// distribution-specific policy: this deployment only allows reads.
func readOnly() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			name := req.Spec().Procedure[strings.LastIndex(req.Spec().Procedure, "/")+1:]
			if !strings.HasPrefix(name, "Get") && !strings.HasPrefix(name, "List") {
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New("read-only deployment"))
			}
			return next(ctx, req)
		}
	}
}

func main() {
	log := config.Logger("custom-monitor")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pg, err := db.Postgres(ctx)
	if err != nil {
		log.Error("postgres", "err", err)
		os.Exit(1)
	}
	defer pg.Close()
	ch, err := db.ClickHouse(ctx)
	if err != nil {
		log.Error("clickhouse", "err", err)
		os.Exit(1)
	}
	defer ch.Close()

	api := monitor.NewHandler(monitor.Options{
		Postgres:     pg,
		ClickHouse:   ch,
		Middleware:   authenticate(os.Getenv("EXAMPLE_API_KEY")),
		Interceptors: []connect.Interceptor{readOnly()},
		Register: func(mux *http.ServeMux, _ ...connect.HandlerOption) {
			// A distribution mounts its own Connect services here, passing the
			// handler options on so they share compression and interceptors.
			mux.HandleFunc("GET /me", func(w http.ResponseWriter, r *http.Request) {
				p, _ := account.PrincipalFrom(r.Context())
				_, _ = w.Write([]byte(p.Email + "\n"))
			})
		},
	})
	if err := httpserver.Run(ctx, config.String("SANCHO_MONITOR_ADDR", ":8082"), api, nil); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
