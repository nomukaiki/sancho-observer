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
}

// NewHandler returns the monitor API: ServerService, AnalyticsService, SignalsService, CompanionService, ExperimentService, LiveService,
// SettingsService, DashboardService (sancho.monitor.v1) and AccountService (sancho.account.v1), plus anything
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
	mux.Handle(accountv1connect.NewAccountServiceHandler(account.NewService(store).WithLimits(o.AccountLimits).WithOrganizationCreation(o.AllowCreateOrganization).WithInvitationURL(o.InvitationURL).WithInvitationEmail(o.Email), opts...))
	if o.Register != nil {
		o.Register(mux, opts...)
	}
	if o.Middleware != nil {
		return o.Middleware(mux)
	}
	return mux
}
