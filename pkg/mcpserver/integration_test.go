package mcpserver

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

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/account"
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
	role, err := h.store.MemberRole(r.Context(), org, uid)
	if err != nil || role == "" {
		return nil, err
	}
	return &account.Principal{UserID: uid, Email: r.Header.Get("X-Test-Email"), OrgID: org, Role: role}, nil
}

func (headerSignIn) StartSignIn(w http.ResponseWriter, _ *http.Request, _ string) {
	http.Error(w, "sign in", http.StatusUnauthorized)
}

type member struct {
	email  string
	userID uuid.UUID
	orgID  uuid.UUID
}

func (m member) headers(r *http.Request) {
	r.Header.Set("X-Test-User", m.userID.String())
	r.Header.Set("X-Test-Org", m.orgID.String())
	r.Header.Set("X-Test-Email", m.email)
}

// TestOAuthGrantsActInOneOrganization runs the OAuth flow end to end and checks that the
// token acts in the organization the user approved it in, and nowhere else.
func TestOAuthGrantsActInOneOrganization(t *testing.T) {
	pg := testdb.Postgres(t)
	ctx := context.Background()
	store := account.NewStore(pg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	newMember := func(email string) member {
		uid, err := store.CreateUser(ctx, email, email)
		if err != nil {
			t.Fatal(err)
		}
		org, err := store.CreateOrganization(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, org, uid, account.RoleOwner); err != nil {
			t.Fatal(err)
		}
		return member{email: email, userID: uid, orgID: org}
	}
	alice, bob := newMember("alice@example.com"), newMember("bob@example.com")
	dashboards := monitor.NewDashboardService(pg)
	for _, m := range []member{alice, bob} {
		p := &account.Principal{UserID: m.userID, OrgID: m.orgID, Role: account.RoleOwner}
		if _, err := dashboards.CreateDashboard(account.WithPrincipal(ctx, p), connect.NewRequest(&monitorv1.CreateDashboardRequest{
			Dashboard: &monitorv1.Dashboard{Name: m.email + " board"},
		})); err != nil {
			t.Fatal(err)
		}
	}

	as, err := oauth.NewServer(oauth.Options{
		Issuer: issuer, ResourcePath: Path, Scopes: Scopes,
		Store: oauth.NewStore(pg), SignIn: headerSignIn{store},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := Register(mux, Options{OAuth: as, API: monitor.NewHandler(monitor.Options{Postgres: pg}), Accounts: store,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}); err != nil {
		t.Fatal(err)
	}
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	// Register a client, then authorize it as Alice, working in her organization.
	reg := serve(httptest.NewRequest("POST", "/oauth/register", strings.NewReader(`{"client_name":"test","redirect_uris":["http://127.0.0.1:9999/cb"]}`)))
	var client struct {
		ID string `json:"client_id"`
	}
	if err := json.Unmarshal(reg.Body.Bytes(), &client); err != nil || reg.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", reg.Code, reg.Body)
	}
	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {client.ID}, "redirect_uri": {"http://127.0.0.1:9999/cb"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"scope": {"analytics:read dashboards:write"}, "state": {"s"},
	}
	get := httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)
	alice.headers(get)
	consent := serve(get)
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(consent.Body.String())
	if consent.Code != 200 || m == nil || !strings.Contains(consent.Body.String(), "alice@example.com") {
		t.Fatalf("consent page: %d %s", consent.Code, consent.Body)
	}
	form := url.Values{}
	for k, v := range q {
		form[k] = v
	}
	form.Set("resource", as.Resource())
	form.Set("csrf", m[1])
	form.Set("decision", "allow")
	post := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range consent.Result().Cookies() {
		post.AddCookie(c)
	}
	alice.headers(post)
	redirect := serve(post)
	loc, _ := url.Parse(redirect.Header().Get("Location"))
	if redirect.Code != http.StatusFound || loc == nil || loc.Query().Get("code") == "" {
		t.Fatalf("authorize: %d %s", redirect.Code, redirect.Header().Get("Location"))
	}
	tokenReq := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "client_id": {client.ID},
		"redirect_uri": {"http://127.0.0.1:9999/cb"}, "code_verifier": {verifier},
	}.Encode()))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRes := serve(tokenReq)
	var tok struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if err := json.Unmarshal(tokRes.Body.Bytes(), &tok); err != nil || tok.Access == "" {
		t.Fatalf("token: %d %s", tokRes.Code, tokRes.Body)
	}

	// The tokens are stored with Alice's organization.
	var orgs []uuid.UUID
	rows, err := pg.Query(ctx, `SELECT DISTINCT org_id FROM oauth_tokens`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var o uuid.UUID
		if err := rows.Scan(&o); err != nil {
			t.Fatal(err)
		}
		orgs = append(orgs, o)
	}
	if rows.Err() != nil || len(orgs) != 1 || orgs[0] != alice.orgID {
		t.Fatalf("token organizations: %v %v", orgs, rows.Err())
	}

	// Tools see Alice's dashboards only.
	status, text := callTool(t, serve, tok.Access, "list_dashboards", `{}`)
	if status != 200 || !strings.Contains(text, "alice@example.com board") || strings.Contains(text, "bob@example.com") {
		t.Fatalf("list_dashboards: %d %s", status, text)
	}
	status, text = callTool(t, serve, tok.Access, "create_dashboard", `{"name":"made by agent"}`)
	if status != 200 || strings.Contains(text, `"isError":true`) {
		t.Fatalf("create_dashboard: %d %s", status, text)
	}
	var inAlice, inBob int
	_ = pg.QueryRow(ctx, `SELECT count(*) FILTER (WHERE org_id = $1), count(*) FILTER (WHERE org_id = $2) FROM dashboards`, alice.orgID, bob.orgID).Scan(&inAlice, &inBob)
	if inAlice != 2 || inBob != 1 {
		t.Fatalf("dashboards per org after create: alice %d, bob %d", inAlice, inBob)
	}

	// A refreshed token stays in the same organization.
	refreshReq := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {client.ID},
	}.Encode()))
	refreshReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRes := serve(refreshReq)
	var tok2 struct {
		Access string `json:"access_token"`
	}
	if err := json.Unmarshal(refRes.Body.Bytes(), &tok2); err != nil || tok2.Access == "" {
		t.Fatalf("refresh: %d %s", refRes.Code, refRes.Body)
	}
	if status, text := callTool(t, serve, tok2.Access, "list_dashboards", `{}`); status != 200 || strings.Contains(text, "bob@example.com") {
		t.Fatalf("list_dashboards after refresh: %d %s", status, text)
	}

	// Removing Alice from her organization revokes the agent's access at once.
	if _, err := pg.Exec(ctx, `DELETE FROM memberships WHERE org_id = $1 AND user_id = $2`, alice.orgID, alice.userID); err != nil {
		t.Fatal(err)
	}
	if status, _ := callTool(t, serve, tok2.Access, "list_dashboards", `{}`); status != http.StatusForbidden {
		t.Fatalf("after removing the membership: %d", status)
	}

	// Deleting the organization deletes its tokens.
	if _, err := pg.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, alice.orgID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pg.QueryRow(ctx, `SELECT count(*) FROM oauth_tokens`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("tokens left after deleting the organization: %d %v", left, err)
	}
	if status, _ := callTool(t, serve, tok2.Access, "list_dashboards", `{}`); status != http.StatusUnauthorized {
		t.Fatalf("token of a deleted organization: %d", status)
	}
}

func callTool(t *testing.T, serve func(*http.Request) *httptest.ResponseRecorder, token, name, args string) (int, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `,` +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},` +
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"}}}}`
	r := httptest.NewRequest("POST", Path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("MCP-Protocol-Version", "2026-07-28")
	r.Header.Set("Mcp-Method", "tools/call")
	r.Header.Set("Mcp-Name", name)
	rec := serve(r)
	return rec.Code, rec.Body.String()
}
