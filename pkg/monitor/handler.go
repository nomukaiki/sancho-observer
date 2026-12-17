package monitor

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1/accountv1connect"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/email"
	"github.com/nomukaiki/sancho-observer/pkg/research"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
)

// Limits lets a distribution enforce quotas (for example plan limits) inside the engine's
// own transactions, where an interceptor could not prevent concurrent requests from
// overshooting. Nil Options.Limits means no limits beyond the storage-wide bounds.
type Limits interface {
	// CheckCreate runs in the transaction that creates a server (newServer) or an ingest
	// token, after the organization row is locked FOR UPDATE. Return a connect error (for
	// example ResourceExhausted) to refuse.
	CheckCreate(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, newServer bool) error
	// MaxRetention returns the organization's maximum event and rollup retention in days.
	// Values <= 0 or above account.HardMaxRetentionDays mean the storage-wide maximum.
	MaxRetention(ctx context.Context, orgID uuid.UUID) (eventDays, rollupDays int, err error)
}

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
	Logger     *slog.Logger  // nil: slog.Default

	// Middleware wraps the whole API handler, including routes added by Register. It must
	// authenticate the caller and store an account.Principal in the request context
	// (account.WithPrincipal); the stock command uses account.AdminAuth. Requests that
	// reach an RPC without a Principal are rejected as unauthenticated.
	Middleware func(http.Handler) http.Handler

	// Interceptors run around every RPC, in order, after the engine's tenant check
	// (TenantInterceptor), so they always see an authenticated caller whose server_id, if
	// any, belongs to its organization. Use them for authorization, audit logging and rate
	// limits.
	Interceptors []connect.Interceptor

	// Register adds extra routes to the API mux, behind Middleware. handlerOpts carries
	// the engine's handler options (compression, the tenant check and Interceptors) so
	// extra Connect services behave like the built-in ones. A service with procedures that
	// callers use before they have a Principal (for example sign-in configuration) must
	// not be given handlerOpts: the tenant check rejects unauthenticated calls.
	Register func(mux *http.ServeMux, handlerOpts ...connect.HandlerOption)

	// ProcedureScopes maps procedures of services added with Register to the OAuth scope a
	// caller with an OAuth grant (MCP tools, the command-line client) needs, "" for any grant.
	// Unlisted procedures are refused to OAuth grants (ScopeInterceptor). Nil: none.
	ProcedureScopes map[string]string

	// Limits enforces quotas on servers, tokens and retention. Nil: no quotas.
	Limits Limits

	// CompanionPolicy checks agent companion configurations before they are saved, for
	// example to limit survey campaigns by plan (ADR 0016), including the campaigns that
	// improvement experiments add when they start (ADR 0023). Nil: only the engine's validation.
	CompanionPolicy CompanionPolicy

	// ResearchSharingDefault is whether organizations that have not chosen share their
	// improvement experiments, anonymized, for the operator's research and offer improving
	// questions to the survey library (ADR 0023). Owners can always opt out or in. The stock
	// engine keeps it off.
	ResearchSharingDefault bool

	// AccountLimits enforces quotas on the organizations users create and on invitations
	// (members). Nil: no quotas.
	AccountLimits account.Limits

	// AllowCreateOrganization lets signed-in users create organizations
	// (AccountService.CreateOrganization). False, the default, keeps a deployment to its single
	// default organization, which owners can rename.
	AllowCreateOrganization bool

	// InvitationURL, if set, returns the link an invitee opens to sign in and accept
	// invitation id, for example a sign-in page that preselects the invited account. Owners
	// see it next to each pending invitation so they can share it themselves. Nil: no link;
	// the invitee signs in on the web UI and finds the invitation there.
	InvitationURL func(id uuid.UUID) string

	// Email, if set, delivers the e-mail the engine writes: today the link of each new
	// invitation to an organization, sent to the invitee (ADR 0022; needs InvitationURL).
	// Nil: the engine sends no e-mail and owners share invitation links themselves.
	Email email.Sender

	// Hooks for a distribution that hosts many teams, each with its own address (ADR 0025).
	// All optional; nil keeps the self-hosted behaviour.

	// TeamAddress returns the organization's own web address (shown in Settings > Team).
	TeamAddress func(ctx context.Context, orgID uuid.UUID) string
	// TeamSettingsURL returns where the organization is renamed, moved and deleted. When it
	// returns a URL, Settings > Team is read-only with a "Manage team" link for admins and
	// UpdateOrganization is refused.
	TeamSettingsURL func(ctx context.Context, orgID uuid.UUID) string
	// TeamIconURL returns the URL of the organization's square logo ("" for none), shown in
	// the top bar and Settings > Team.
	TeamIconURL func(ctx context.Context, orgID uuid.UUID) string
	// AccountMenu adds the person's other teams and the distribution's links (Create a team,
	// profile, ...) to the menu under their name. Runs on every page load.
	AccountMenu func(ctx context.Context, p *account.Principal) (*account.Menu, error)
	// Invitations takes over the organization's invitations in Settings > People; when it
	// also implements account.JoinLinks, admins get a join link.
	Invitations account.Invitations
	// MemberRemoved runs in the transaction that removes a member (or lets one leave), so the
	// distribution can end their sessions in the organization at once.
	MemberRemoved func(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error
	// PinOrganization fixes the organization of a request by its address (for example the
	// team of the host name). When it returns true, X-Sancho-Org is removed before Middleware
	// runs, a caller whose Principal is in another organization is refused (NOT_FOUND for
	// RPCs), and GetCurrentUser reports organization_pinned so the web UI hides its switcher.
	// The distribution's Middleware must still put the caller in that organization.
	PinOrganization func(r *http.Request) (uuid.UUID, bool)
	// StorageQuota returns the organization's storage limit, shown on the Usage page with a
	// meter (and its Notice as a banner on every page). The engine enforces nothing: a
	// distribution discards events at ingest with collector.Identity.Discard. Nil: no limit
	// and no meter (ADR 0026).
	StorageQuota func(ctx context.Context, orgID uuid.UUID) (*account.StorageQuota, error)
}

// NewHandler returns the monitor API: ServerService, AnalyticsService, SignalsService, CompanionService, ExperimentService, LiveService,
// SettingsService, DashboardService, UsageService (sancho.monitor.v1) and AccountService (sancho.account.v1), plus anything
// added through Options.
//
// Tenant isolation is not optional: TenantInterceptor always runs first, then
// ScopeInterceptor (OAuth grants only reach the RPCs their scopes allow), and the server,
// settings, dashboard and account handlers scope their queries by the caller's organization.
func NewHandler(o Options) http.Handler {
	poll := o.LivePoll
	if poll <= 0 {
		poll = time.Second
	}
	store := account.NewStore(o.Postgres, o.Logger)
	interceptors := append([]connect.Interceptor{TenantInterceptor(PostgresServerChecker(o.Postgres)), ScopeInterceptor(o.ProcedureScopes)}, o.Interceptors...)
	opts := []connect.HandlerOption{
		connect.WithCompressMinBytes(1024),
		connect.WithInterceptors(interceptors...),
	}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewServerServiceHandler(NewServerService(o.Postgres, o.ClickHouse, store, o.Limits), opts...))
	mux.Handle(monitorv1connect.NewAnalyticsServiceHandler(NewAnalyticsService(o.ClickHouse), opts...))
	mux.Handle(monitorv1connect.NewSignalsServiceHandler(NewSignalsService(o.ClickHouse).WithExperiments(o.Postgres), opts...))
	mux.Handle(monitorv1connect.NewCompanionServiceHandler(NewCompanionService(o.Postgres, o.ClickHouse, o.CompanionPolicy), opts...))
	rs := research.NewStore(o.Postgres, o.ResearchSharingDefault)
	mux.Handle(monitorv1connect.NewExperimentServiceHandler(NewExperimentService(o.Postgres, o.ClickHouse, o.CompanionPolicy, rs, o.Logger), opts...))
	mux.Handle(monitorv1connect.NewResearchServiceHandler(NewResearchService(o.Postgres, rs), opts...))
	mux.Handle(monitorv1connect.NewLiveServiceHandler(NewLiveService(o.ClickHouse, poll), opts...))
	mux.Handle(monitorv1connect.NewSettingsServiceHandler(NewSettingsService(o.Postgres, o.ClickHouse, o.Secrets, store, o.Limits), opts...))
	mux.Handle(monitorv1connect.NewDashboardServiceHandler(NewDashboardService(o.Postgres), opts...))
	mux.Handle(monitorv1connect.NewUsageServiceHandler(NewUsageService(o.Postgres, o.ClickHouse), opts...))
	accounts := account.NewService(store).WithLimits(o.AccountLimits).WithOrganizationCreation(o.AllowCreateOrganization).
		WithInvitationURL(o.InvitationURL).WithInvitationEmail(o.Email).
		WithHooks(account.Hooks{TeamAddress: o.TeamAddress, TeamSettingsURL: o.TeamSettingsURL, TeamIconURL: o.TeamIconURL,
			AccountMenu: o.AccountMenu, Invitations: o.Invitations, MemberRemoved: o.MemberRemoved, StorageQuota: o.StorageQuota})
	mux.Handle(accountv1connect.NewAccountServiceHandler(accounts, opts...))
	if o.Register != nil {
		o.Register(mux, opts...)
	}
	var h http.Handler = mux
	if o.PinOrganization != nil {
		h = pinCheck(o.PinOrganization, h)
	}
	if o.Middleware != nil {
		h = o.Middleware(h)
	}
	if o.PinOrganization != nil {
		h = pinStrip(o.PinOrganization, h)
	}
	return h
}

// pinStrip removes X-Sancho-Org from requests whose organization is fixed by their address,
// before any authentication middleware can honour it.
func pinStrip(pin func(*http.Request) (uuid.UUID, bool), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := pin(r); ok {
			r.Header.Del(account.OrgHeader)
		}
		next.ServeHTTP(w, r)
	})
}

// pinCheck refuses callers whose Principal is not in the organization fixed by the request's
// address, and marks the context so GetCurrentUser reports it.
func pinCheck(pin func(*http.Request) (uuid.UUID, bool), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		org, ok := pin(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		if p, has := account.PrincipalFrom(ctx); has && p.OrgID != org {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","message":"not found"}`))
			return
		}
		next.ServeHTTP(w, r.WithContext(account.WithOrgPinned(ctx)))
	})
}
