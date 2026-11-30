package monitor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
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
				next.ServeHTTP(w, r)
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
