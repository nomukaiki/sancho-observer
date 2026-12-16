package monitor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// denyAll rejects every RPC before it reaches a handler, so no database is needed.
func denyAll(seen *[]string) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			*seen = append(*seen, req.Spec().Procedure)
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
		}
	}
}

func TestNewHandlerExtensionPoints(t *testing.T) {
	var seen []string
	h := NewHandler(Options{
		Interceptors: []connect.Interceptor{denyAll(&seen)},
		Middleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Wrapped", "1")
				if r.Header.Get("X-Anonymous") != "" {
					next.ServeHTTP(w, r)
					return
				}
				p := &account.Principal{OrgID: account.DefaultOrgID, Operator: true}
				next.ServeHTTP(w, r.WithContext(account.WithPrincipal(r.Context(), p)))
			})
		},
		Register: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			if len(opts) == 0 {
				t.Error("Register got no handler options")
			}
			mux.HandleFunc("GET /extra", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("extra"))
			})
		},
		// Team hooks for distributions that host many teams (ADR 0025); exercised in
		// TestPinOrganization and the account integration tests.
		TeamAddress:     func(context.Context, uuid.UUID) string { return "" },
		TeamSettingsURL: func(context.Context, uuid.UUID) string { return "" },
		TeamIconURL:     func(context.Context, uuid.UUID) string { return "" },
		AccountMenu:     func(context.Context, *account.Principal) (*account.Menu, error) { return nil, nil },
		Invitations:     nil,
		MemberRemoved:   func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil },
		PinOrganization: func(*http.Request) (uuid.UUID, bool) { return uuid.Nil, false },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Built-in RPCs go through the interceptors.
	client := monitorv1connect.NewServerServiceClient(srv.Client(), srv.URL)
	_, err := client.ListServers(context.Background(), connect.NewRequest(&monitorv1.ListServersRequest{}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("ListServers: want permission_denied from interceptor, got %v", err)
	}
	if len(seen) != 1 || seen[0] != monitorv1connect.ServerServiceListServersProcedure {
		t.Fatalf("interceptor saw %v", seen)
	}

	// The tenant check runs before Options.Interceptors: callers without a Principal never
	// reach them.
	anon := monitorv1connect.NewServerServiceClient(srv.Client(), srv.URL, connect.WithInterceptors(connect.UnaryInterceptorFunc(
		func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				req.Header().Set("X-Anonymous", "1")
				return next(ctx, req)
			}
		})))
	_, err = anon.ListServers(context.Background(), connect.NewRequest(&monitorv1.ListServersRequest{}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated || len(seen) != 1 {
		t.Fatalf("ListServers without a principal: want unauthenticated before interceptors, got %v (seen %v)", err, seen)
	}

	// Registered routes are served, behind the middleware.
	res, err := srv.Client().Get(srv.URL + "/extra")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("X-Wrapped") != "1" {
		t.Fatalf("/extra: status %d, X-Wrapped %q", res.StatusCode, res.Header.Get("X-Wrapped"))
	}
}

// TestPinOrganization: with PinOrganization, X-Sancho-Org never reaches the distribution's
// middleware and a Principal in another organization is refused.
func TestPinOrganization(t *testing.T) {
	team := uuid.New()
	var sawHeader string
	h := NewHandler(Options{
		Middleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawHeader = r.Header.Get(account.OrgHeader)
				org := team
				if r.Header.Get("X-Other") != "" {
					org = uuid.New()
				}
				p := &account.Principal{OrgID: org, Operator: true}
				next.ServeHTTP(w, r.WithContext(account.WithPrincipal(r.Context(), p)))
			})
		},
		Register: func(mux *http.ServeMux, _ ...connect.HandlerOption) {
			mux.HandleFunc("GET /pinned", func(w http.ResponseWriter, r *http.Request) {
				if account.OrgPinned(r.Context()) {
					_, _ = w.Write([]byte("pinned"))
				}
			})
		},
		PinOrganization: func(r *http.Request) (uuid.UUID, bool) { return team, r.Host != "self.example" },
	})
	get := func(host string, other bool) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "/pinned", nil)
		r.Host = host
		r.Header.Set(account.OrgHeader, uuid.NewString())
		if other {
			r.Header.Set("X-Other", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := get("team.example", false); code != http.StatusOK || body != "pinned" || sawHeader != "" {
		t.Fatalf("pinned host: %d %q, middleware saw X-Sancho-Org %q", code, body, sawHeader)
	}
	if code, _ := get("team.example", true); code != http.StatusNotFound {
		t.Fatalf("principal of another organization on a pinned host: %d, want 404", code)
	}
	if code, body := get("self.example", true); code != http.StatusOK || body != "" || sawHeader == "" {
		t.Fatalf("unpinned host: %d %q, X-Sancho-Org %q", code, body, sawHeader)
	}
}
