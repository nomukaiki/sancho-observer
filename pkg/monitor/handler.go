package monitor

import (
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

// Options configures the monitor API handler. The zero value of every extension field
// gives the behaviour of the stock `monitor` command.
//
// The extension fields are how distributions built on the engine (for example a hosted
// service) add authentication, authorization and their own RPC services without
// patching this package. See docs/open-core.md.
type Options struct {
	Postgres   *pgxpool.Pool
	ClickHouse driver.Conn
	Secrets    *secrets.Box  // nil: BigQuery credentials cannot be stored
	LivePoll   time.Duration // live stream poll interval; 0 means 1s

	// Interceptors run around every monitor RPC, in order (authorization, tenant
	// checks, audit logging, rate limits).
	Interceptors []connect.Interceptor

	// Middleware wraps the whole API handler, including routes added by Register
	// (authentication, sessions, CSRF). Nil means no wrapping.
	Middleware func(http.Handler) http.Handler

	// Register adds extra routes to the API mux, behind Middleware. handlerOpts carries
	// the engine's handler options (compression and Interceptors) so extra Connect
	// services behave like the built-in ones.
	Register func(mux *http.ServeMux, handlerOpts ...connect.HandlerOption)
}

// NewHandler returns the monitor API: ServerService, AnalyticsService, LiveService and
// SettingsService, plus anything added through Options.
func NewHandler(o Options) http.Handler {
	poll := o.LivePoll
	if poll <= 0 {
		poll = time.Second
	}
	opts := []connect.HandlerOption{connect.WithCompressMinBytes(1024)}
	if len(o.Interceptors) > 0 {
		opts = append(opts, connect.WithInterceptors(o.Interceptors...))
	}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewServerServiceHandler(NewServerService(o.Postgres, o.ClickHouse), opts...))
	mux.Handle(monitorv1connect.NewAnalyticsServiceHandler(NewAnalyticsService(o.ClickHouse), opts...))
	mux.Handle(monitorv1connect.NewLiveServiceHandler(NewLiveService(o.ClickHouse, poll), opts...))
	mux.Handle(monitorv1connect.NewSettingsServiceHandler(NewSettingsService(o.Postgres, o.ClickHouse, o.Secrets), opts...))
	if o.Register != nil {
		o.Register(mux, opts...)
	}
	if o.Middleware != nil {
		return o.Middleware(mux)
	}
	return mux
}
