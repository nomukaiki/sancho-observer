// Command monitor serves the Sancho monitoring API (servers, tokens, analytics, live
// stream, settings) used by the web UI.
//
// Environment:
//
//	SANCHO_MONITOR_ADDR      listen address (default :8082)
//	SANCHO_POSTGRES_URL      control-plane database
//	SANCHO_CLICKHOUSE_URL    event store
//	SANCHO_ADMIN_TOKEN       operator bearer token, required for all API calls (strongly
//	                         recommended; unset means open, local development only)
//	SANCHO_SECRET_KEY        key for encrypting stored credentials (BigQuery)
//	SANCHO_LIVE_POLL         live stream poll interval (default 1s)
//	SANCHO_TRUSTED_PROXY_HOPS reverse proxies in front of the web container (default 0)
//	SANCHO_PUBLIC_URL        public origin of the web app, e.g. https://sancho.example.com;
//	                         enables the MCP server at <origin>/mcp (OAuth issuer and audience)
//	SANCHO_COLLECTOR_URL     collector address as MCP servers reach it (SANCHO_ENDPOINT),
//	                         returned by the MCP tools that create ingest tokens
//	                         (default SANCHO_PUBLIC_URL)
//
// The operator works in the default organization, or in the one named by the X-Sancho-Org
// header. Distributions that sign users in wrap the handler themselves (docs/open-core.md).
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/apiauth"
	"github.com/nomukaiki/sancho-observer/pkg/buildinfo"
	"github.com/nomukaiki/sancho-observer/pkg/config"
	"github.com/nomukaiki/sancho-observer/pkg/db"
	"github.com/nomukaiki/sancho-observer/pkg/httpserver"
	"github.com/nomukaiki/sancho-observer/pkg/mcpserver"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

func main() {
	log := config.Logger("monitor")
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

	box, err := secrets.New(os.Getenv("SANCHO_SECRET_KEY"))
	if err != nil && !errors.Is(err, secrets.ErrNoKey) {
		log.Error("secret key", "err", err)
		os.Exit(1)
	}
	if box == nil {
		log.Warn("SANCHO_SECRET_KEY not set: BigQuery credentials cannot be stored")
	}
	adminToken := os.Getenv("SANCHO_ADMIN_TOKEN")
	if adminToken == "" {
		log.Warn("SANCHO_ADMIN_TOKEN not set: the API is unauthenticated")
	}

	accounts := account.NewStore(pg, log)
	hops := config.Int("SANCHO_TRUSTED_PROXY_HOPS", 0)
	auth := &account.AdminAuth{Token: adminToken, Store: accounts, TrustedProxyHops: hops}
	apiOpts := monitor.Options{
		Postgres:   pg,
		ClickHouse: ch,
		Secrets:    box,
		LivePoll:   config.Duration("SANCHO_LIVE_POLL", time.Second),
		Logger:     log,
	}
	public := apiOpts
	public.Middleware = auth.Middleware

	root := http.NewServeMux()
	mcp := mcpConfig{api: apiOpts, accounts: accounts, adminToken: adminToken, publicURL: config.String("SANCHO_PUBLIC_URL", ""),
		collectorURL: config.String("SANCHO_COLLECTOR_URL", ""), proxyHops: hops}
	as, err := mcp.mount(ctx, root, log)
	if err != nil {
		log.Error("mcp", "err", err)
		os.Exit(1)
	}
	if as != nil {
		// The command-line client's OAuth tokens (resource <origin>/api), then the admin token.
		cli, err := apiauth.Middleware(apiauth.Options{OAuth: as, Accounts: accounts, TrustedProxyHops: hops, Logger: log})
		if err != nil {
			log.Error("api auth", "err", err)
			os.Exit(1)
		}
		public.Middleware = func(h http.Handler) http.Handler { return cli(auth.Middleware(h)) }
	}
	root.Handle("/", monitor.NewHandler(public))

	ready := func(ctx context.Context) error {
		if err := pg.Ping(ctx); err != nil {
			return err
		}
		return ch.Ping(ctx)
	}
	if err := httpserver.Run(ctx, config.String("SANCHO_MONITOR_ADDR", ":8082"), root, ready); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}

type mcpConfig struct {
	api        monitor.Options // without Middleware
	accounts   *account.Store
	adminToken string
	publicURL  string
	// collectorURL is SANCHO_ENDPOINT for MCP servers; empty means publicURL.
	collectorURL string
	proxyHops    int
}

// mount serves the MCP endpoint and its OAuth authorization server (ADR 0008), which also
// signs in the command-line client for the API (ADR 0021), and returns the server (nil when
// SANCHO_PUBLIC_URL is unset). The stock
// build's web app signs in with the admin token, so the authorization endpoint does too
// (operator, default organization). The admin token is also accepted directly as a bearer
// token on /mcp, in the organization named by X-Sancho-Org as on the API.
func (c mcpConfig) mount(ctx context.Context, mux *http.ServeMux, log *slog.Logger) (*oauth.Server, error) {
	if c.publicURL == "" {
		log.Warn("SANCHO_PUBLIC_URL not set: the MCP server (/mcp) and CLI sign-in are disabled")
		return nil, nil
	}
	origin := strings.TrimSuffix(c.publicURL, "/")
	store := oauth.NewStore(c.api.Postgres)
	o := oauth.Options{
		Issuer:        origin,
		ResourcePath:  mcpserver.Path,
		ResourceName:  "Sancho",
		Scopes:        mcpserver.Scopes,
		Resources:     []oauth.Resource{apiauth.Resource()},
		NativeClients: []oauth.NativeClient{apiauth.CLIClient},
		Store:         store,
		SignIn:        &oauth.AdminTokenSignIn{Token: c.adminToken, Origin: origin},
		Logger:        log.With("component", "oauth"),
	}
	// operator returns the operator's grant in the organization named by X-Sancho-Org
	// (default organization if absent), or nil for a malformed header. mcpserver checks
	// that the organization exists.
	operator := func(r *http.Request) *oauth.Grant {
		org := account.DefaultOrgID
		if h := r.Header.Get(account.OrgHeader); h != "" {
			id, err := uuid.Parse(h)
			if err != nil {
				return nil
			}
			org = id
		}
		return &oauth.Grant{
			Identity: oauth.Identity{Subject: oauth.OperatorSubject, Name: "Operator (admin token)", OrgID: org},
			ClientID: "admin-token", Scopes: mcpserver.ScopeNames(), Resource: origin + mcpserver.Path,
		}
	}
	if c.adminToken != "" {
		o.StaticToken = func(r *http.Request, tok string) *oauth.Grant {
			if subtle.ConstantTimeCompare([]byte(tok), []byte(c.adminToken)) == 1 {
				return operator(r)
			}
			return nil
		}
	} else {
		log.Warn("SANCHO_ADMIN_TOKEN not set: the MCP server is unauthenticated")
		o.Anonymous = operator(&http.Request{Header: http.Header{}})
	}
	as, err := oauth.NewServer(o)
	if err != nil {
		return nil, err
	}
	go func() { // housekeeping: expired codes and tokens, abandoned registrations
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			if err := store.Cleanup(ctx); err != nil && ctx.Err() == nil {
				log.Warn("oauth cleanup", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	// The tools call the API in-process, after OAuth has authenticated the caller and
	// mcpserver has rebuilt its Principal; the tenant check runs as for the web app.
	err = mcpserver.Register(mux, mcpserver.Options{
		OAuth: as, API: monitor.NewHandler(c.api), Accounts: c.accounts, TrustedProxyHops: c.proxyHops,
		CollectorURL: c.collectorURL, Version: buildinfo.Get().Version, Logger: log,
	})
	if err != nil {
		return nil, err
	}
	log.Info("MCP server enabled", "url", as.Resource())
	return as, nil
}
