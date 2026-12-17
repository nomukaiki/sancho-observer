package monitor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1/accountv1connect"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/email"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/secrets"
	"github.com/nomukaiki/sancho-observer/pkg/testdb"
)

type env struct {
	t     *testing.T
	pg    *pgxpool.Pool
	ch    driver.Conn
	box   *secrets.Box
	srv   *httptest.Server
	store *account.Store
	mail  *fakeMailer
	// removed records Options.MemberRemoved calls as "org/user".
	removed []string
}

// fakeMailer records the e-mail the engine sends; addresses at fail.example are refused.
type fakeMailer struct {
	mu   sync.Mutex
	sent []email.Message
}

func (f *fakeMailer) Send(_ context.Context, m email.Message) error {
	if strings.HasSuffix(m.To, "@fail.example") {
		return errors.New("refused")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeMailer) last() (email.Message, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return email.Message{}, 0
	}
	return f.sent[len(f.sent)-1], len(f.sent)
}

const adminToken = "operator-secret"

// Headers of the test authentication, which stands in for a distribution's sign-in.
const (
	testUserHeader = "X-Test-User"
	testOrgHeader  = "X-Test-Org"
)

// testAuth authenticates X-Test-User as a member of X-Test-Org (like a session would), and
// leaves everything else to the engine's AdminAuth.
func testAuth(store *account.Store, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, err := uuid.Parse(r.Header.Get(testUserHeader))
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get(testOrgHeader) == "" { // signed in, no organization yet
			p := &account.Principal{UserID: uid, Email: r.Header.Get("X-Test-Email")}
			next.ServeHTTP(w, r.WithContext(account.WithPrincipal(r.Context(), p)))
			return
		}
		org := uuid.MustParse(r.Header.Get(testOrgHeader))
		role, err := store.MemberRole(r.Context(), org, uid)
		if err != nil || role == "" {
			http.Error(w, "not a member", http.StatusForbidden)
			return
		}
		p := &account.Principal{UserID: uid, Email: r.Header.Get("X-Test-Email"), OrgID: org, Role: role}
		ctx := account.WithPrincipal(r.Context(), p)
		// An OAuth client (the Sancho MCP server or the CLI) acting for the user.
		if scopes := r.Header.Get("X-Test-Grant"); scopes != "" {
			ctx = oauth.WithGrant(ctx, &oauth.Grant{ClientID: "test-agent", Scopes: strings.Fields(scopes)})
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// testLimits is a plan: 3 servers, 5 active tokens, 90/400 days retention, except for the
// default organization, which is unlimited.
type testLimits struct{}

func (testLimits) CheckCreate(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, newServer bool) error {
	if orgID == account.DefaultOrgID {
		return nil
	}
	var servers, active int
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM mcp_servers WHERE org_id = $1),
		(SELECT count(*) FROM ingest_tokens t JOIN mcp_servers s ON s.id = t.server_id WHERE s.org_id = $1 AND t.revoked_at IS NULL)`, orgID).
		Scan(&servers, &active); err != nil {
		return err
	}
	if (newServer && servers >= 3) || active >= 5 {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("plan limit"))
	}
	return nil
}

func (testLimits) MaxRetention(_ context.Context, orgID uuid.UUID) (int, int, error) {
	if orgID == account.DefaultOrgID {
		return 0, 0, nil
	}
	return 90, 400, nil
}

// Account quotas of the test plan: a user owns at most 2 organizations, and an
// organization has at most 3 members and open invitations together.
func (testLimits) CheckCreateOrganization(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	var owned int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE user_id = $1 AND role = 'owner'`, userID).Scan(&owned); err != nil {
		return err
	}
	if owned >= 2 {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("plan limit"))
	}
	return nil
}

func (testLimits) CheckInvite(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	var seats int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM memberships WHERE org_id = $1) +
		(SELECT count(*) FROM org_invitations WHERE org_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL)`, orgID).Scan(&seats); err != nil {
		return err
	}
	if seats >= 3 {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("plan limit"))
	}
	return nil
}

func newEnv(t *testing.T) *env { return newEnvWith(t, nil) }

// newEnvWith is newEnv with changes to the handler's Options (for example a distribution's hooks).
func newEnvWith(t *testing.T, change func(*Options)) *env {
	t.Helper()
	pg := testdb.Postgres(t)
	ch := testdb.ClickHouse(t)
	box, _ := secrets.New("test-key")
	store := account.NewStore(pg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	admin := &account.AdminAuth{Token: adminToken, Store: store}
	mail := &fakeMailer{}
	e := &env{t: t, pg: pg, ch: ch, box: box, store: store, mail: mail}
	o := Options{
		Postgres: pg, ClickHouse: ch, Secrets: box, LivePoll: 100 * time.Millisecond,
		Middleware:    func(h http.Handler) http.Handler { return testAuth(store, admin.Middleware(h)) },
		Limits:        testLimits{},
		AccountLimits: testLimits{},
		// Like a hosted distribution; the stock monitor keeps a single organization.
		AllowCreateOrganization: true,
		InvitationURL:           func(id uuid.UUID) string { return "https://app.test/join/" + id.String() },
		Email:                   mail,
		MemberRemoved: func(_ context.Context, _ pgx.Tx, org, user uuid.UUID) error {
			e.removed = append(e.removed, org.String()+"/"+user.String())
			return nil
		},
	}
	if change != nil {
		change(&o)
	}
	e.srv = httptest.NewServer(NewHandler(o))
	t.Cleanup(e.srv.Close)
	return e
}

// user is an authenticated user acting in one organization.
type user struct {
	email    string
	userID   uuid.UUID
	orgID    uuid.UUID
	servers  monitorv1connect.ServerServiceClient
	stats    monitorv1connect.AnalyticsServiceClient
	signals  monitorv1connect.SignalsServiceClient
	live     monitorv1connect.LiveServiceClient
	sets     monitorv1connect.SettingsServiceClient
	acct     accountv1connect.AccountServiceClient
	dash     monitorv1connect.DashboardServiceClient
	comp     monitorv1connect.CompanionServiceClient
	usage    monitorv1connect.UsageServiceClient
	exp      monitorv1connect.ExperimentServiceClient
	research monitorv1connect.ResearchServiceClient
}

func headerInterceptor(set func(http.Header)) connect.Interceptor {
	return &hdr{set: set}
}

type hdr struct{ set func(http.Header) }

func (h *hdr) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
		h.set(r.Header())
		return next(ctx, r)
	}
}
func (h *hdr) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, s connect.Spec) connect.StreamingClientConn {
		c := next(ctx, s)
		h.set(c.RequestHeader())
		return c
	}
}
func (h *hdr) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func (e *env) clients(u *user, set func(http.Header)) {
	opt := connect.WithInterceptors(headerInterceptor(set))
	c := http.DefaultClient
	u.servers = monitorv1connect.NewServerServiceClient(c, e.srv.URL, opt)
	u.stats = monitorv1connect.NewAnalyticsServiceClient(c, e.srv.URL, opt)
	u.signals = monitorv1connect.NewSignalsServiceClient(c, e.srv.URL, opt)
	u.live = monitorv1connect.NewLiveServiceClient(c, e.srv.URL, opt)
	u.sets = monitorv1connect.NewSettingsServiceClient(c, e.srv.URL, opt)
	u.acct = accountv1connect.NewAccountServiceClient(c, e.srv.URL, opt)
	u.dash = monitorv1connect.NewDashboardServiceClient(c, e.srv.URL, opt)
	u.comp = monitorv1connect.NewCompanionServiceClient(c, e.srv.URL, opt)
	u.usage = monitorv1connect.NewUsageServiceClient(c, e.srv.URL, opt)
	u.exp = monitorv1connect.NewExperimentServiceClient(c, e.srv.URL, opt)
	u.research = monitorv1connect.NewResearchServiceClient(c, e.srv.URL, opt)
}

// newUser creates a user who owns a new organization.
func (e *env) newUser(email string) *user {
	e.t.Helper()
	ctx := context.Background()
	uid, err := e.store.CreateUser(ctx, email, email)
	if err != nil {
		e.t.Fatal(err)
	}
	org, err := e.store.CreateOrganization(ctx, email+"'s organization")
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.AddMember(ctx, org, uid, account.RoleOwner); err != nil {
		e.t.Fatal(err)
	}
	return e.as(&user{email: email, userID: uid}, org)
}

// as returns u acting in org.
func (e *env) as(u *user, org uuid.UUID) *user {
	v := &user{email: u.email, userID: u.userID, orgID: org}
	e.clients(v, func(h http.Header) {
		h.Set(testUserHeader, v.userID.String())
		h.Set(testOrgHeader, org.String())
		h.Set("X-Test-Email", v.email)
	})
	return v
}

// signedIn returns a user without any organization yet (just signed up).
func (e *env) signedIn(email string) *user {
	e.t.Helper()
	uid, err := e.store.CreateUser(context.Background(), email, email)
	if err != nil {
		e.t.Fatal(err)
	}
	u := &user{email: email, userID: uid}
	e.clients(u, func(h http.Header) {
		h.Set(testUserHeader, uid.String())
		h.Set("X-Test-Email", email)
	})
	return u
}

func (e *env) operator(org string) *user {
	u := &user{email: "operator"}
	e.clients(u, func(h http.Header) {
		h.Set("Authorization", "Bearer "+adminToken)
		if org != "" {
			h.Set(account.OrgHeader, org)
		}
	})
	return u
}

func codeOf(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return 0
}

func (e *env) insertEvents(serverID string, n int) {
	e.t.Helper()
	ctx := context.Background()
	batch, err := e.ch.PrepareBatch(ctx, `INSERT INTO events (server_id, event_id, timestamp, duration_us, method, target, status, client_name, session_key)`)
	if err != nil {
		e.t.Fatal(err)
	}
	sid := uuid.MustParse(serverID)
	now := time.Now().UTC()
	for i := 0; i < n; i++ {
		target := []string{"search", "get"}[i%2]
		if err := batch.Append(sid, uuid.New(), now.Add(-time.Duration(i)*time.Minute), uint64(1000+i), "tools/call", target, "ok", "claude-code", "s1"); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := batch.Send(); err != nil {
		e.t.Fatal(err)
	}
}

func TestTenantIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")

	created, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "alice-mcp"}))
	if err != nil {
		t.Fatal(err)
	}
	srvA := created.Msg.GetServer().GetId()
	tokA := created.Msg.GetToken().GetId()
	e.insertEvents(srvA, 20)

	// Alice sees her data.
	ev, err := alice.stats.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{ServerId: srvA}))
	if err != nil || len(ev.Msg.GetEvents()) != 20 {
		t.Fatalf("alice ListEvents: %v %d", err, len(ev.Msg.GetEvents()))
	}
	ov, err := alice.stats.GetOverview(ctx, connect.NewRequest(&monitorv1.GetOverviewRequest{ServerId: srvA}))
	if err != nil || ov.Msg.GetStats().GetCalls() != 20 {
		t.Fatalf("alice overview: %v %v", err, ov)
	}

	// Bob sees nothing of Alice's, and every server-scoped RPC is denied as not found.
	ls, err := bob.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil || len(ls.Msg.GetServers()) != 0 {
		t.Fatalf("bob ListServers: %v %v", err, ls.Msg.GetServers())
	}
	rng := &monitorv1.TimeRange{Start: timestamppb.New(time.Now().Add(-48 * time.Hour))}
	denied := map[string]func() error{
		"GetServer": func() error {
			_, err := bob.servers.GetServer(ctx, connect.NewRequest(&monitorv1.GetServerRequest{Id: srvA}))
			return err
		},
		"UpdateServer": func() error {
			_, err := bob.servers.UpdateServer(ctx, connect.NewRequest(&monitorv1.UpdateServerRequest{Id: srvA, Name: "pwned"}))
			return err
		},
		"DeleteServer": func() error {
			_, err := bob.servers.DeleteServer(ctx, connect.NewRequest(&monitorv1.DeleteServerRequest{Id: srvA}))
			return err
		},
		"CreateToken": func() error {
			_, err := bob.servers.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: srvA}))
			return err
		},
		"ListTokens": func() error {
			_, err := bob.servers.ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: srvA}))
			return err
		},
		"RevokeToken": func() error {
			_, err := bob.servers.RevokeToken(ctx, connect.NewRequest(&monitorv1.RevokeTokenRequest{Id: tokA}))
			return err
		},
		"GetOverview": func() error {
			_, err := bob.stats.GetOverview(ctx, connect.NewRequest(&monitorv1.GetOverviewRequest{ServerId: srvA, Range: rng}))
			return err
		},
		"GetTimeSeries": func() error {
			_, err := bob.stats.GetTimeSeries(ctx, connect.NewRequest(&monitorv1.GetTimeSeriesRequest{ServerId: srvA, Range: rng}))
			return err
		},
		"GetBreakdown": func() error {
			_, err := bob.stats.GetBreakdown(ctx, connect.NewRequest(&monitorv1.GetBreakdownRequest{ServerId: srvA, Dimension: monitorv1.Dimension_DIMENSION_TARGET}))
			return err
		},
		"GetBreakdown by user": func() error {
			_, err := bob.stats.GetBreakdown(ctx, connect.NewRequest(&monitorv1.GetBreakdownRequest{ServerId: srvA, Dimension: monitorv1.Dimension_DIMENSION_USER}))
			return err
		},
		"GetCatalogUsage": func() error {
			_, err := bob.stats.GetCatalogUsage(ctx, connect.NewRequest(&monitorv1.GetCatalogUsageRequest{ServerId: srvA}))
			return err
		},
		"GetToolTransitions": func() error {
			_, err := bob.stats.GetToolTransitions(ctx, connect.NewRequest(&monitorv1.GetToolTransitionsRequest{ServerId: srvA}))
			return err
		},
		"ListEvents": func() error {
			_, err := bob.stats.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{ServerId: srvA}))
			return err
		},
		"GetToolUsability": func() error {
			_, err := bob.stats.GetToolUsability(ctx, connect.NewRequest(&monitorv1.GetToolUsabilityRequest{ServerId: srvA}))
			return err
		},
		"GetClientCapabilities": func() error {
			_, err := bob.signals.GetClientCapabilities(ctx, connect.NewRequest(&monitorv1.GetClientCapabilitiesRequest{ServerId: srvA, Range: rng}))
			return err
		},
		"GetFeedbackSummary": func() error {
			_, err := bob.signals.GetFeedbackSummary(ctx, connect.NewRequest(&monitorv1.GetFeedbackSummaryRequest{ServerId: srvA, Range: rng}))
			return err
		},
		"ListFeedback": func() error {
			_, err := bob.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{ServerId: srvA, Range: rng}))
			return err
		},
		"StreamEvents": func() error {
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			st, err := bob.live.StreamEvents(sctx, connect.NewRequest(&monitorv1.StreamEventsRequest{ServerId: srvA}))
			if err != nil {
				return err
			}
			defer st.Close()
			for st.Receive() {
				return errors.New("bob received a live message for alice's server")
			}
			return st.Err()
		},
	}
	for name, call := range denied {
		if err := call(); codeOf(err) != connect.CodeNotFound {
			t.Errorf("bob %s on alice's server: want not_found, got %v", name, err)
		}
	}
	// Nothing changed for Alice.
	got, err := alice.servers.GetServer(ctx, connect.NewRequest(&monitorv1.GetServerRequest{Id: srvA}))
	if err != nil || got.Msg.GetServer().GetName() != "alice-mcp" {
		t.Fatalf("alice's server changed: %v %v", err, got)
	}
	toks, _ := alice.servers.ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: srvA}))
	if len(toks.Msg.GetTokens()) != 1 || toks.Msg.GetTokens()[0].GetRevokeTime() != nil {
		t.Fatal("alice's token was revoked by bob")
	}

	// Alice's live stream works.
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := alice.live.StreamEvents(sctx, connect.NewRequest(&monitorv1.StreamEventsRequest{ServerId: srvA, TickSeconds: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if !st.Receive() || st.Msg().GetTick() == nil {
		t.Fatalf("alice live: %v", st.Err())
	}
	_ = st.Close()

	// Operator: default organization unless X-Sancho-Org names another one.
	op := e.operator("")
	ls, err = op.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil || len(ls.Msg.GetServers()) != 0 {
		t.Fatalf("operator default org: %v %v", err, ls.Msg.GetServers())
	}
	opA := e.operator(alice.orgID.String())
	ls, err = opA.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil || len(ls.Msg.GetServers()) != 1 {
		t.Fatalf("operator in alice's org: %v %v", err, ls.Msg.GetServers())
	}
}

func TestSettingsArePerOrganization(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")
	srv, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "a"}))
	if err != nil {
		t.Fatal(err)
	}
	e.insertEvents(srv.Msg.GetServer().GetId(), 3)

	// Retention: plan maximum enforced, value stored per org and re-stamped into stored rows.
	_, err = alice.sets.UpdateStorageSettings(ctx, connect.NewRequest(&monitorv1.UpdateStorageSettingsRequest{
		Settings: &monitorv1.StorageSettings{EventRetentionDays: 91, RollupRetentionDays: 100}}))
	if codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("over plan max: %v", err)
	}
	if _, err := alice.sets.UpdateStorageSettings(ctx, connect.NewRequest(&monitorv1.UpdateStorageSettingsRequest{
		Settings: &monitorv1.StorageSettings{EventRetentionDays: 7, RollupRetentionDays: 60}})); err != nil {
		t.Fatal(err)
	}
	bs, _ := bob.sets.GetStorageSettings(ctx, connect.NewRequest(&monitorv1.GetStorageSettingsRequest{}))
	if bs.Msg.GetSettings().GetEventRetentionDays() != 30 || bs.Msg.GetSettings().GetMaxEventRetentionDays() != 90 {
		t.Fatalf("bob's retention changed: %v", bs.Msg.GetSettings())
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		var stale uint64
		if err := e.ch.QueryRow(ctx, `SELECT count() FROM events WHERE retention_days != 7 OR rollup_retention_days != 60`).Scan(&stale); err != nil {
			t.Fatal(err)
		}
		if stale == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d rows not re-stamped", stale)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// BigQuery: per org, key encrypted with an org-bound key.
	key := `{"type":"service_account","client_email":"exp@p.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nSECRETMATERIAL\n-----END PRIVATE KEY-----\n"}`
	if _, err := bob.sets.UpdateBigQueryExport(ctx, connect.NewRequest(&monitorv1.UpdateBigQueryExportRequest{
		Export: &monitorv1.BigQueryExport{Enabled: true, ProjectId: "bob-project", DatasetId: "sancho"}, ServiceAccountKeyJson: key})); err != nil {
		t.Fatal(err)
	}
	ab, _ := alice.sets.GetBigQueryExport(ctx, connect.NewRequest(&monitorv1.GetBigQueryExportRequest{}))
	if ab.Msg.GetExport().GetEnabled() || ab.Msg.GetExport().GetHasCredentials() || ab.Msg.GetExport().GetProjectId() != "" {
		t.Fatalf("alice sees bob's export: %v", ab.Msg.GetExport())
	}
	var sealed []byte
	var version int16
	if err := e.pg.QueryRow(ctx, `SELECT credentials_enc, credentials_version FROM org_bigquery_exports WHERE org_id = $1`, bob.orgID).Scan(&sealed, &version); err != nil {
		t.Fatal(err)
	}
	if version != 2 || bytes.Contains(sealed, []byte("SECRETMATERIAL")) || bytes.Contains(sealed, []byte("service_account")) {
		t.Fatal("credentials are not encrypted")
	}
	if plain, err := e.box.OpenScoped(secrets.BigQueryScope(bob.orgID.String()), sealed); err != nil || string(plain) != key {
		t.Fatalf("decrypt with bob's scope: %v", err)
	}
	if _, err := e.box.OpenScoped(secrets.BigQueryScope(alice.orgID.String()), sealed); err == nil {
		t.Fatal("bob's ciphertext must not decrypt under alice's scope")
	}

	// Members cannot change settings; owners can audit.
	carol := e.newUser("carol@example.com")
	if err := e.store.AddMember(ctx, alice.orgID, carol.userID, account.RoleMember); err != nil {
		t.Fatal(err)
	}
	carol = e.as(carol, alice.orgID)
	if _, err := carol.sets.UpdateStorageSettings(ctx, connect.NewRequest(&monitorv1.UpdateStorageSettingsRequest{
		Settings: &monitorv1.StorageSettings{EventRetentionDays: 1, RollupRetentionDays: 1}})); codeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member changed retention: %v", err)
	}
	if ls, err := carol.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{})); err != nil || len(ls.Msg.GetServers()) != 1 {
		t.Fatalf("member should see the org's servers: %v", err)
	}
	if _, err := e.as(bob, alice.orgID).servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{})); err == nil {
		t.Fatal("bob acted in alice's org")
	}
	if _, err := carol.acct.ListAuditEvents(ctx, connect.NewRequest(&accountv1.ListAuditEventsRequest{})); codeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member read the audit log: %v", err)
	}
	members, err := carol.acct.ListMembers(ctx, connect.NewRequest(&accountv1.ListMembersRequest{}))
	if err != nil || len(members.Msg.GetMembers()) != 2 {
		t.Fatalf("members of alice's org: %v %v", err, members)
	}
	audit, err := alice.acct.ListAuditEvents(ctx, connect.NewRequest(&accountv1.ListAuditEventsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]bool{}
	for _, a := range audit.Msg.GetEvents() {
		actions[a.GetAction()] = true
	}
	for _, want := range []string{"server.create", "token.create", "settings.retention.update"} {
		if !actions[want] {
			t.Errorf("audit log lacks %s: %v", want, actions)
		}
	}
}

func TestLimits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := e.newUser("alice@example.com")
	var first string
	for i := 0; i < 3; i++ {
		r, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "s"}))
		if err != nil {
			t.Fatal(err)
		}
		first = r.Msg.GetServer().GetId()
	}
	if _, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "s"})); codeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("server limit: %v", err)
	}
	for i := 0; i < 2; i++ { // 3 tokens exist, limit 5
		if _, err := alice.servers.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: first})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := alice.servers.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: first})); codeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("token limit: %v", err)
	}
	me, err := alice.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || me.Msg.GetUsage().GetServers() != 3 || me.Msg.GetUsage().GetActiveTokens() != 5 || me.Msg.GetOrganization().GetId() != alice.orgID.String() {
		t.Fatalf("usage: %v %v", err, me.Msg)
	}
}

// raw sends a unary Connect JSON request with explicit headers.
func (e *env) raw(path string, h map[string]string) int {
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

func TestAdminAuth(t *testing.T) {
	e := newEnv(t)
	alice := e.newUser("alice@example.com")
	list := "/sancho.monitor.v1.ServerService/ListServers"
	admin := "Bearer " + adminToken
	cases := []struct {
		name string
		h    map[string]string
		want int
	}{
		{"no credentials", nil, 401},
		{"wrong admin token", map[string]string{"Authorization": "Bearer wrong"}, 401},
		{"admin token", map[string]string{"Authorization": admin}, 200},
		{"admin token, other org", map[string]string{"Authorization": admin, account.OrgHeader: alice.orgID.String()}, 200},
		{"admin token, bad org id", map[string]string{"Authorization": admin, account.OrgHeader: "x"}, 400},
		{"admin token, unknown org", map[string]string{"Authorization": admin, account.OrgHeader: uuid.NewString()}, 404},
	}
	for _, c := range cases {
		if got := e.raw(list, c.h); got != c.want {
			t.Errorf("%s: got HTTP %d, want %d", c.name, got, c.want)
		}
	}

	// The operator's GetCurrentUser has no user and the requested organization.
	me, err := e.operator(alice.orgID.String()).acct.GetCurrentUser(context.Background(), connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || !me.Msg.GetOperator() || me.Msg.GetUser() != nil || me.Msg.GetOrganization().GetId() != alice.orgID.String() {
		t.Fatalf("operator GetCurrentUser: %v %v", err, me)
	}
}

func TestOnboardingAndInvitations(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// A new user has no organization: only the onboarding RPCs answer.
	ann := e.signedIn("ann@example.com")
	me, err := ann.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || me.Msg.GetOrganization() != nil || me.Msg.GetUser().GetEmail() != "ann@example.com" || !me.Msg.GetCanCreateOrganization() {
		t.Fatalf("org-less GetCurrentUser: %v %v", me, err)
	}
	if _, err := ann.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{})); codeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("org-less ListServers: %v", err)
	}
	if _, err := ann.acct.CreateOrganization(ctx, connect.NewRequest(&accountv1.CreateOrganizationRequest{Name: " "})); codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty name: %v", err)
	}
	created, err := ann.acct.CreateOrganization(ctx, connect.NewRequest(&accountv1.CreateOrganizationRequest{Name: "Acme"}))
	if err != nil {
		t.Fatal(err)
	}
	acme := uuid.MustParse(created.Msg.GetOrganization().GetId())
	ann = e.as(ann, acme)
	me, err = ann.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || me.Msg.GetRole() != accountv1.Role_ROLE_OWNER || me.Msg.GetOrganization().GetName() != "Acme" {
		t.Fatalf("owner of new org: %v %v", me, err)
	}
	// The operator has no user to own an organization.
	if _, err := e.operator("").acct.CreateOrganization(ctx, connect.NewRequest(&accountv1.CreateOrganizationRequest{Name: "Op"})); codeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("operator CreateOrganization: %v", err)
	}

	// Invitations: owners only, valid addresses, one open invitation per address.
	if _, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "not-an-email"})); codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad email: %v", err)
	}
	if _, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "ann@example.com"})); codeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("inviting a member: %v", err)
	}
	if _, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "Bob@Example.com", Role: accountv1.Role_ROLE_OWNER})); err != nil {
		t.Fatal(err)
	}
	inv, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "bob@example.com", Role: accountv1.Role_ROLE_OWNER}))
	if err != nil || inv.Msg.GetInvitation().GetEmail() != "bob@example.com" {
		t.Fatalf("re-invite: %v %v", inv, err)
	}
	wantURL := "https://app.test/join/" + inv.Msg.GetInvitation().GetId()
	if got := inv.Msg.GetInvitation().GetUrl(); got != wantURL {
		t.Fatalf("created invitation url = %q, want %q", got, wantURL)
	}
	list, err := ann.acct.ListInvitations(ctx, connect.NewRequest(&accountv1.ListInvitationsRequest{}))
	if err != nil || len(list.Msg.GetInvitations()) != 1 {
		t.Fatalf("a re-invite replaces the open invitation: %v %v", list, err)
	}
	if got := list.Msg.GetInvitations()[0].GetUrl(); got != wantURL {
		t.Fatalf("listed invitation url = %q, want %q", got, wantURL)
	}
	// The link was e-mailed to the invitee, with replies going to the inviter (ADR 0022).
	sent, n := e.mail.last()
	if n != 2 || sent.To != "bob@example.com" || sent.ReplyTo != "ann@example.com" || !strings.Contains(sent.Text, wantURL) ||
		!strings.Contains(sent.HTML, wantURL) || !strings.Contains(sent.Subject, "Acme") {
		t.Fatalf("invitation e-mail (%d sent): %+v", n, sent)
	}
	if inv.Msg.GetInvitation().GetEmailTime() == nil || list.Msg.GetInvitations()[0].GetEmailTime() == nil {
		t.Fatalf("email_time not set: %v / %v", inv.Msg.GetInvitation(), list.Msg.GetInvitations()[0])
	}
	// Seats: 1 member + bob's invitation + carl's = 3; a fourth is refused.
	carlInv, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "carl@example.com"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "dee@example.com"})); codeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("seat limit: %v", err)
	}
	if _, err := ann.acct.RevokeInvitation(ctx, connect.NewRequest(&accountv1.RevokeInvitationRequest{Id: carlInv.Msg.GetInvitation().GetId()})); err != nil {
		t.Fatal(err)
	}
	// A refused e-mail still creates the invitation, without email_time: the owner shares the link.
	failed, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "gus@fail.example"}))
	if err != nil || failed.Msg.GetInvitation().GetEmailTime() != nil || failed.Msg.GetInvitation().GetUrl() == "" {
		t.Fatalf("invitation with a failed e-mail: %v %v", failed, err)
	}
	if _, err := ann.acct.RevokeInvitation(ctx, connect.NewRequest(&accountv1.RevokeInvitationRequest{Id: failed.Msg.GetInvitation().GetId()})); err != nil {
		t.Fatal(err)
	}
	// Another organization's owner cannot see or revoke it.
	eve := e.newUser("eve@example.com")
	if _, err := eve.acct.RevokeInvitation(ctx, connect.NewRequest(&accountv1.RevokeInvitationRequest{Id: inv.Msg.GetInvitation().GetId()})); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("other org revoke: %v", err)
	}

	// Bob signs up: he sees the invitation; nobody else can accept it.
	bob := e.signedIn("bob@example.com")
	me, err = bob.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if err != nil || len(me.Msg.GetInvitations()) != 1 || me.Msg.GetInvitations()[0].GetOrganization().GetName() != "Acme" ||
		me.Msg.GetInvitations()[0].GetUrl() != "" || me.Msg.GetInvitations()[0].GetEmailTime() != nil {
		t.Fatalf("bob's invitations: %v %v", me, err)
	}
	accept := &accountv1.AcceptInvitationRequest{Id: inv.Msg.GetInvitation().GetId()}
	if _, err := e.signedIn("mallory@example.com").acct.AcceptInvitation(ctx, connect.NewRequest(accept)); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("someone else accepts: %v", err)
	}
	joined, err := bob.acct.AcceptInvitation(ctx, connect.NewRequest(accept))
	if err != nil || joined.Msg.GetRole() != accountv1.Role_ROLE_OWNER || joined.Msg.GetOrganization().GetId() != acme.String() {
		t.Fatalf("accept: %v %v", joined, err)
	}
	if _, err := bob.acct.AcceptInvitation(ctx, connect.NewRequest(accept)); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("an invitation works once: %v", err)
	}
	bob = e.as(bob, acme)
	members, err := bob.acct.ListMembers(ctx, connect.NewRequest(&accountv1.ListMembersRequest{}))
	if err != nil || len(members.Msg.GetMembers()) != 2 {
		t.Fatalf("members: %v %v", members, err)
	}

	// Members (not owners) cannot invite; the last owner cannot be removed.
	if _, err := ann.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "carl@example.com"})); err != nil {
		t.Fatal(err)
	}
	carl := e.signedIn("carl@example.com")
	me, _ = carl.acct.GetCurrentUser(ctx, connect.NewRequest(&accountv1.GetCurrentUserRequest{}))
	if _, err := carl.acct.AcceptInvitation(ctx, connect.NewRequest(&accountv1.AcceptInvitationRequest{Id: me.Msg.GetInvitations()[0].GetId()})); err != nil {
		t.Fatal(err)
	}
	carl = e.as(carl, acme)
	if _, err := carl.acct.CreateInvitation(ctx, connect.NewRequest(&accountv1.CreateInvitationRequest{Email: "x@example.com"})); codeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member invites: %v", err)
	}
	if _, err := bob.acct.RemoveMember(ctx, connect.NewRequest(&accountv1.RemoveMemberRequest{UserId: ann.userID.String()})); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.acct.RemoveMember(ctx, connect.NewRequest(&accountv1.RemoveMemberRequest{UserId: bob.userID.String()})); codeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("last owner: %v", err)
	}
	if _, err := eve.acct.RemoveMember(ctx, connect.NewRequest(&accountv1.RemoveMemberRequest{UserId: carl.userID.String()})); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("other org's member: %v", err)
	}

	// Organizations per user (test plan: 2 owned).
	if _, err := bob.acct.CreateOrganization(ctx, connect.NewRequest(&accountv1.CreateOrganizationRequest{Name: "Bob 2"})); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.acct.CreateOrganization(ctx, connect.NewRequest(&accountv1.CreateOrganizationRequest{Name: "Bob 3"})); codeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("org limit: %v", err)
	}
}
