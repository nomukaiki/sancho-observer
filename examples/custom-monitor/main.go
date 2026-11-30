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
	"syscall"

	"connectrpc.com/connect"

	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/httpserver"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
	"github.com/nomukaiki/sancho-observer/pkg/tokens"
)

type userKey struct{}

// authenticate stands in for a real sign-in system (sessions, OIDC, API keys): it puts
// the caller's identity in the request context, or answers 401.
func authenticate(apiKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := tokens.FromAuthorization(r.Header.Get("Authorization"))
			if apiKey == "" || subtle.ConstantTimeCompare([]byte(got), []byte(apiKey)) != 1 {
				http.Error(w, "unauthenticated", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, "example-user")))
		})
	}
}

// authorize runs on every monitor RPC; a real one would check the caller may access the
// server_id in the request.
func authorize() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if _, ok := ctx.Value(userKey{}).(string); !ok {
				return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no user"))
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
		Interceptors: []connect.Interceptor{authorize()},
		Register: func(mux *http.ServeMux, _ ...connect.HandlerOption) {
			// A distribution mounts its own Connect services here, passing the
			// handler options on so they share compression and interceptors.
			mux.HandleFunc("GET /me", func(w http.ResponseWriter, r *http.Request) {
				user, _ := r.Context().Value(userKey{}).(string)
				_, _ = w.Write([]byte(user + "\n"))
			})
		},
	})
	if err := httpserver.Run(ctx, config.String("SANCHO_MONITOR_ADDR", ":8082"), api, nil); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
