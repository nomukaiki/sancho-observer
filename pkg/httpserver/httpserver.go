// Package httpserver runs an HTTP/1.1 + cleartext HTTP/2 server (needed for gRPC clients)
// with health endpoints and graceful shutdown.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/nomukaiki/sancho-observer/pkg/buildinfo"
)

// Health is the body of /healthz: the status and the build that is running (pkg/buildinfo).
type Health struct {
	Status string `json:"status"`
	buildinfo.Info
}

// Run serves h on addr until ctx is cancelled. /healthz always answers 200 with a JSON
// Health body, so it also tells which version is deployed; /readyz answers 200 when ready()
// returns nil.
func Run(ctx context.Context, addr string, h http.Handler, ready func(context.Context) error) error {
	return serve(ctx, addr, Handler(h, ready))
}

// Handler wraps h with the /healthz and /readyz endpoints that Run serves.
func Handler(h http.Handler, ready func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(Health{Status: "ok", Info: buildinfo.Get()})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			if err := ready(r.Context()); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("ready\n"))
	})
	mux.Handle("/", h)
	return mux
}

func serve(ctx context.Context, addr string, h http.Handler) error {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", addr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
