package apiauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/mcpserver"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/testdb"
)

const issuer = "http://localhost:8080"

// headerSignIn stands in for a distribution's session: X-Test-User acting in X-Test-Org.
type headerSignIn struct{ store *account.Store }

func (h headerSignIn) CurrentUser(r *http.Request) (*account.Principal, error) {
	uid, err := uuid.Parse(r.Header.Get("X-Test-User"))
	if err != nil {
		return nil, nil
	}
	org := uuid.MustParse(r.Header.Get("X-Test-Org"))
	return &account.Principal{UserID: uid, Email: "alice@example.com", OrgID: org, Role: account.RoleOwner}, nil
}

func (headerSignIn) StartSignIn(w http.ResponseWriter, r *http.Request, returnTo string) {
	w.Header().Set("X-Return-To", returnTo)
	w.Header().Set("X-Provider", oauth.ProviderHint(r))
	http.Error(w, "sign in", http.StatusUnauthorized)
}

type fixture struct {
	t     *testing.T
	mux   *http.ServeMux
	user  uuid.UUID
	org   uuid.UUID
	srvID string
	pg    *pgxpool.Pool
}

func (f *fixture) serveDB() *pgxpool.Pool { return f.pg }

func setup(t *testing.T) *fixture {
	t.Helper()
	pg := testdb.Postgres(t)
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := account.NewStore(pg, quiet)
	uid, err := store.CreateUser(ctx, "alice@example.com", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	org, err := store.CreateOrganization(ctx, "Alice's")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddMember(ctx, org, uid, account.RoleOwner); err != nil {
		t.Fatal(err)
	}
	as, err := oauth.NewServer(oauth.Options{
		Issuer: issuer, ResourcePath: mcpserver.Path, Scopes: mcpserver.Scopes,
		Resources: []oauth.Resource{Resource()}, NativeClients: []oauth.NativeClient{CLIClient},
		Store: oauth.NewStore(pg), SignIn: headerSignIn{store}, Logger: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api := monitor.Options{Postgres: pg, Logger: quiet}
	if err := mcpserver.Register(mux, mcpserver.Options{OAuth: as, API: monitor.NewHandler(api), Accounts: store, Logger: quiet}); err != nil {
		t.Fatal(err)
	}
	mw, err := Middleware(Options{OAuth: as, Accounts: store, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	admin := &account.AdminAuth{Token: "admin-secret", Store: store}
	public := api
	public.Middleware = func(h http.Handler) http.Handler { return mw(admin.Middleware(h)) }
	mux.Handle("/api/", http.StripPrefix("/api", monitor.NewHandler(public)))

	// A server to work with, created as Alice in the web app.
	p := &account.Principal{UserID: uid, OrgID: org, Role: account.RoleOwner}
	res, err := monitor.NewServerService(pg, nil, store, nil).CreateServer(account.WithPrincipal(ctx, p),
		connect.NewRequest(&monitorv1.CreateServerRequest{Name: "Issues", WithoutToken: true}))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, mux: mux, user: uid, org: org, srvID: res.Msg.GetServer().GetId(), pg: pg}
}

func (f *fixture) serve(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	return rec
}

func (f *fixture) signedIn(r *http.Request) *http.Request {
	r.Header.Set("X-Test-User", f.user.String())
	r.Header.Set("X-Test-Org", f.org.String())
	return r
}

func (f *fixture) token(form url.Values) (int, map[string]any) {
	f.t.Helper()
	req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := f.serve(req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// consent posts the consent (or device) form shown by get with decision.
func (f *fixture) consent(get *httptest.ResponseRecorder, action string, fields url.Values, decision string) *httptest.ResponseRecorder {
	f.t.Helper()
	m := csrfRe.FindStringSubmatch(get.Body.String())
	if m == nil {
		f.t.Fatalf("no consent form: %d %s", get.Code, get.Body)
	}
	fields.Set("csrf", m[1])
	fields.Set("decision", decision)
	req := httptest.NewRequest("POST", action, strings.NewReader(fields.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", issuer)
	for _, c := range get.Result().Cookies() {
		req.AddCookie(c)
	}
	return f.serve(f.signedIn(req))
}

// api calls the monitor API with a bearer token.
func (f *fixture) servers(bearer string) monitorv1connect.ServerServiceClient {
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	return monitorv1connect.NewServerServiceClient(hc, issuer+"/api")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// TestLoopbackSignInAndScopedAPI runs the CLI's browser sign-in (RFC 8252 loopback redirect,
// PKCE, state) and uses the token on the monitor API.
func TestLoopbackSignInAndScopedAPI(t *testing.T) {
	f := setup(t)
	verifier := strings.Repeat("a", 64)
	q := url.Values{
		"response_type": {"code"}, "client_id": {CLIClientID}, "redirect_uri": {"http://127.0.0.1:53682/callback"},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"}, "state": {"st4te"},
		"resource": {issuer + Path}, "scope": {"analytics:read tokens:write"}, "provider": {"github"},
	}

	// Not signed in: the app's sign-in starts, keeping the provider hint.
	rec := f.serve(httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil))
	if rec.Code != 401 || rec.Header().Get("X-Provider") != "github" || !strings.Contains(rec.Header().Get("X-Return-To"), "provider=github") {
		t.Fatalf("sign-in: %d %v", rec.Code, rec.Header())
	}

	// Other redirect hosts are refused for the built-in client.
	bad := url.Values{}
	for k, v := range q {
		bad[k] = v
	}
	bad.Set("redirect_uri", "https://evil.example.com/callback")
	if rec := f.serve(f.signedIn(httptest.NewRequest("GET", "/oauth/authorize?"+bad.Encode(), nil))); rec.Code != 400 {
		t.Fatalf("foreign redirect: %d", rec.Code)
	}

	get := f.serve(f.signedIn(httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)))
	if !strings.Contains(get.Body.String(), "Sancho CLI") || !strings.Contains(get.Body.String(), "this computer") ||
		!strings.Contains(get.Body.String(), "Create and revoke ingest tokens") {
		t.Fatalf("consent page: %s", get.Body)
	}
	fields := url.Values{}
	for k, v := range q {
		fields[k] = v
	}
	rec = f.consent(get, "/oauth/authorize", fields, "allow")
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || loc.Host != "127.0.0.1:53682" || loc.Query().Get("state") != "st4te" || loc.Query().Get("iss") != issuer {
		t.Fatalf("redirect: %d %s", rec.Code, loc)
	}
	code := loc.Query().Get("code")

	// Wrong PKCE verifier, then the right one.
	ex := url.Values{"grant_type": {"authorization_code"}, "client_id": {CLIClientID}, "code": {code},
		"redirect_uri": {"http://127.0.0.1:53682/callback"}, "code_verifier": {strings.Repeat("b", 64)}, "resource": {issuer + Path}}
	if st, _ := f.token(ex); st != 400 {
		t.Fatalf("wrong verifier accepted: %d", st)
	}
	// The code is single use, so authorize again.
	get = f.serve(f.signedIn(httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)))
	rec = f.consent(get, "/oauth/authorize", fields, "allow")
	loc, _ = url.Parse(rec.Header().Get("Location"))
	ex.Set("code", loc.Query().Get("code"))
	ex.Set("code_verifier", verifier)
	st, tok := f.token(ex)
	if st != 200 || tok["scope"] != "analytics:read tokens:write" {
		t.Fatalf("token: %d %v", st, tok)
	}
	access, refresh := tok["access_token"].(string), tok["refresh_token"].(string)

	ctx := context.Background()
	api := f.servers(access)
	list, err := api.ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: f.srvID}))
	if err != nil || len(list.Msg.GetTokens()) != 0 {
		t.Fatalf("list: %v %v", list, err)
	}
	created, err := api.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: f.srvID, Name: "ci"}))
	if err != nil || !strings.HasPrefix(created.Msg.GetTokenSecret(), "sancho_") {
		t.Fatalf("create token: %v", err)
	}
	// servers:write was not granted.
	if _, err := api.UpdateServer(ctx, connect.NewRequest(&monitorv1.UpdateServerRequest{Id: f.srvID, Name: "x"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("update without servers:write: %v", err)
	}
	if _, err := f.servers("sat_bogus").ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: f.srvID})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("bogus token: %v", err)
	}
	// The operator token still reaches the API (in the default organization, so Alice's
	// server is not found there).
	if _, err := f.servers("admin-secret").ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: f.srvID})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("admin token: %v", err)
	}

	// The API token is not an MCP token.
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+access)
	if rec := f.serve(req); rec.Code != 401 {
		t.Fatalf("API token on /mcp: %d", rec.Code)
	}

	// Refresh rotates; reusing the old refresh token revokes the whole sign-in.
	st, tok2 := f.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {CLIClientID}, "refresh_token": {refresh}})
	if st != 200 || tok2["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", st, tok2)
	}
	if st, out := f.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {CLIClientID}, "refresh_token": {refresh}}); st != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("reuse: %d %v", st, out)
	}
	if _, err := f.servers(tok2["access_token"].(string)).ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: f.srvID})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("token of a revoked family still works: %v", err)
	}
}

// TestDeviceFlow runs RFC 8628 for the CLI on a machine without a browser.
func TestDeviceFlow(t *testing.T) {
	f := setup(t)
	post := func(path string, form url.Values) (int, map[string]any) {
		req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := f.serve(req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if st, _ := post("/oauth/device_authorization", url.Values{"client_id": {"someone-else"}}); st != 401 {
		t.Fatalf("unknown client: %d", st)
	}
	st, da := post("/oauth/device_authorization", url.Values{"client_id": {CLIClientID}, "resource": {issuer + Path}, "provider": {"google"}})
	if st != 200 || da["verification_uri"] != issuer+"/oauth/device" || da["interval"] != float64(5) {
		t.Fatalf("device authorization: %d %v", st, da)
	}
	device, user := da["device_code"].(string), da["user_code"].(string)
	if !regexp.MustCompile(`^[B-Z]{4}-[B-Z]{4}$`).MatchString(user) || !strings.Contains(da["verification_uri_complete"].(string), "provider=google") {
		t.Fatalf("codes: %v", da)
	}
	poll := url.Values{"grant_type": {oauth.DeviceCodeGrantType}, "client_id": {CLIClientID}, "device_code": {device}}
	if st, out := f.token(poll); st != 400 || out["error"] != "authorization_pending" {
		t.Fatalf("pending: %d %v", st, out)
	}
	if st, out := f.token(poll); st != 400 || out["error"] != "slow_down" {
		t.Fatalf("polling too fast: %d %v", st, out)
	}

	// The person opens the page, signs in, and approves the code (typed in lower case).
	if rec := f.serve(httptest.NewRequest("GET", "/oauth/device?user_code="+user, nil)); rec.Code != 401 || !strings.Contains(rec.Header().Get("X-Return-To"), "user_code=") {
		t.Fatalf("device page needs sign-in: %d", rec.Code)
	}
	if rec := f.serve(f.signedIn(httptest.NewRequest("GET", "/oauth/device?user_code=BBBB-BBBB", nil))); !strings.Contains(rec.Body.String(), "wrong or has expired") {
		t.Fatalf("wrong code: %s", rec.Body)
	}
	get := f.serve(f.signedIn(httptest.NewRequest("GET", "/oauth/device?user_code="+strings.ToLower(strings.ReplaceAll(user, "-", "")), nil)))
	if !strings.Contains(get.Body.String(), user) || !strings.Contains(get.Body.String(), "Never enter a code that someone sent you") {
		t.Fatalf("device consent: %s", get.Body)
	}
	if rec := f.consent(get, "/oauth/device", url.Values{"user_code": {user}}, "allow"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Device connected") {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if _, err := f.serveDB().Exec(context.Background(), `UPDATE oauth_device_codes SET last_poll_at = NULL`); err != nil {
		t.Fatal(err)
	}
	st, tok := f.token(poll)
	if st != 200 || tok["access_token"] == nil {
		t.Fatalf("token: %d %v", st, tok)
	}
	if st, out := f.token(poll); st != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("device code reused: %d %v", st, out)
	}
	if _, err := f.servers(tok["access_token"].(string)).ListTokens(context.Background(), connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: f.srvID})); err != nil {
		t.Fatalf("device token on the API: %v", err)
	}
}
