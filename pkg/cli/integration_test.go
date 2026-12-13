package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/apiauth"
	"github.com/nomukaiki/sancho-observer/pkg/mcpserver"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/testdb"
)

// fakeIdP stands in for the deployment's sign-in (Google, GitHub): StartSignIn "signs the
// browser in" with a cookie and sends it back, as a successful provider round trip would.
type fakeIdP struct {
	user, org uuid.UUID
	mu        sync.Mutex
	providers []string
}

func (f *fakeIdP) CurrentUser(r *http.Request) (*account.Principal, error) {
	c, err := r.Cookie("test_session")
	if err != nil || c.Value != f.user.String() {
		return nil, nil
	}
	return &account.Principal{UserID: f.user, Email: "joao@example.com", OrgID: f.org, Role: account.RoleOwner, Provider: "github"}, nil
}

func (f *fakeIdP) StartSignIn(w http.ResponseWriter, r *http.Request, returnTo string) {
	f.mu.Lock()
	f.providers = append(f.providers, oauth.ProviderHint(r))
	f.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "test_session", Value: f.user.String(), Path: "/"})
	http.Redirect(w, r, returnTo, http.StatusFound)
}

// engine runs the real authorization server, API authentication and monitor API.
func engine(t *testing.T) (*httptest.Server, *fakeIdP) {
	t.Helper()
	pg := testdb.Postgres(t)
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := account.NewStore(pg, quiet)
	uid, err := store.CreateUser(ctx, "joao@example.com", "Joao")
	if err != nil {
		t.Fatal(err)
	}
	org, err := store.CreateOrganization(ctx, "Choo Choo")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddMember(ctx, org, uid, account.RoleOwner); err != nil {
		t.Fatal(err)
	}
	idp := &fakeIdP{user: uid, org: org}
	srv := httptest.NewUnstartedServer(nil)
	origin := "http://" + srv.Listener.Addr().String()
	as, err := oauth.NewServer(oauth.Options{
		Issuer: origin, ResourcePath: mcpserver.Path, Scopes: mcpserver.Scopes,
		Resources: []oauth.Resource{apiauth.Resource()}, NativeClients: []oauth.NativeClient{apiauth.CLIClient},
		Store: oauth.NewStore(pg), SignIn: idp, Logger: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api := monitor.Options{Postgres: pg, Logger: quiet}
	if err := mcpserver.Register(mux, mcpserver.Options{OAuth: as, API: monitor.NewHandler(api), Accounts: store, Logger: quiet}); err != nil {
		t.Fatal(err)
	}
	mw, err := apiauth.Middleware(apiauth.Options{OAuth: as, Accounts: store, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	admin := &account.AdminAuth{Token: "operator-token", Store: store}
	public := api
	public.Middleware = func(h http.Handler) http.Handler { return mw(admin.Middleware(h)) }
	mux.Handle("/api/", http.StripPrefix("/api", monitor.NewHandler(public)))
	srv.Config.Handler = mux
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, idp
}

// browser approves whatever consent form the page at u shows, like a person clicking Allow.
func browser(t *testing.T, u string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	res, err := hc.Get(u)
	if err != nil {
		t.Error(err)
		return
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	form := url.Values{}
	for _, m := range regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`).FindAllStringSubmatch(string(page), -1) {
		form.Add(m[1], htmlUnescape(m[2]))
	}
	if form.Get("csrf") == "" {
		t.Errorf("no consent form at %s: %s", u, page)
		return
	}
	form.Set("decision", "allow")
	action := res.Request.URL.String()
	if strings.Contains(string(page), `action="/oauth/authorize"`) {
		action = res.Request.URL.Scheme + "://" + res.Request.URL.Host + "/oauth/authorize"
	}
	req, _ := http.NewRequest("POST", action, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", res.Request.URL.Scheme+"://"+res.Request.URL.Host)
	res, err = hc.Do(req) // follows the redirect to the CLI's loopback callback
	if err != nil {
		t.Error(err)
		return
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), "Signed in to Sancho") && !strings.Contains(string(body), "Device connected") {
		t.Errorf("after consent: %d %s", res.StatusCode, body)
	}
}

func htmlUnescape(s string) string {
	return strings.NewReplacer("&amp;", "&", "&#43;", "+", "&#34;", `"`, "&#39;", "'", "&lt;", "<", "&gt;", ">").Replace(s)
}

// syncBuffer is a bytes.Buffer safe for the CLI writing while the test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func cliEnv(t *testing.T) (*Env, *bytes.Buffer, *syncBuffer, *memKeyring) {
	out, errs, kr := &bytes.Buffer{}, &syncBuffer{}, &memKeyring{}
	return &Env{
		Stdin: strings.NewReader(""), Stdout: out, Stderr: errs, Getenv: func(string) string { return "" },
		ConfigDir: t.TempDir(), Keyring: kr, HTTP: &http.Client{Timeout: 10 * time.Second}, Now: time.Now,
		After: func(time.Duration) <-chan time.Time { return time.After(20 * time.Millisecond) },
		Run:   func(context.Context, string, ...string) (string, error) { return "", errors.New("no") },
	}, out, errs, kr
}

func TestLoginWithBrowserThenUseAndLogout(t *testing.T) {
	srv, idp := engine(t)
	env, out, errs, kr := cliEnv(t)
	env.OpenBrowser = func(u string) error {
		if !strings.HasPrefix(u, srv.URL+"/oauth/authorize?") || !strings.Contains(u, "redirect_uri=http%3A%2F%2F127.0.0.1%3A") ||
			!strings.Contains(u, "code_challenge_method=S256") || !strings.Contains(u, "state=") {
			t.Errorf("authorize URL %s", u)
		}
		go browser(t, u)
		return nil
	}
	ctx := context.Background()
	if code := Run(ctx, env, []string{"login", "--url", srv.URL, "--provider", "github"}); code != 0 {
		t.Fatalf("login: %d %s", code, errs)
	}
	if !strings.Contains(errs.String(), "Signed in to "+srv.URL+" as joao@example.com") || len(idp.providers) == 0 || idp.providers[0] != "github" {
		t.Fatalf("login output %s, providers %v", errs, idp.providers)
	}
	stored, _ := kr.Get(keyringService, "default")
	if !strings.Contains(stored, `"refresh_token":"srt_`) {
		t.Fatalf("keychain: %s", stored)
	}

	run := func(args ...string) (int, string) {
		out.Reset()
		return Run(ctx, env, args), out.String()
	}
	if code, o := run("whoami"); code != 0 || !strings.Contains(o, "joao@example.com") || !strings.Contains(o, "github") || !strings.Contains(o, "Choo Choo") {
		t.Fatalf("whoami: %d %s %s", code, o, errs)
	}
	if code, o := run("servers", "register", "Choo Choo trains"); code != 0 || !strings.Contains(o, "Registered Choo Choo trains") {
		t.Fatalf("register: %d %s %s", code, o, errs)
	}
	if code, _ := run("servers", "use", "Choo Choo trains"); code != 0 {
		t.Fatalf("use: %s", errs)
	}
	code, secret := run("tokens", "create", "--name", "production (Cloud Run)", "--expires", "90d")
	if code != 0 || !regexp.MustCompile(`^sancho_[a-z2-7]{16}_[a-z2-7]{52}\n$`).MatchString(secret) {
		t.Fatalf("tokens create: %d %q %s", code, secret, errs)
	}
	if strings.Contains(errs.String(), strings.TrimSpace(secret)) {
		t.Fatal("token on stderr")
	}
	code, list := run("tokens", "list", "--json")
	var tl struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if code != 0 || json.Unmarshal([]byte(list), &tl) != nil || len(tl.Tokens) != 1 || tl.Tokens[0]["name"] != "production (Cloud Run)" || tl.Tokens[0]["expires"] == nil {
		t.Fatalf("tokens list: %d %s %s", code, list, errs)
	}

	// An expired access token is refreshed, and the rotated refresh token is stored.
	var creds Credentials
	_ = json.Unmarshal([]byte(stored), &creds)
	creds.ExpiresAt = time.Now().Add(-time.Hour)
	b, _ := json.Marshal(creds)
	_ = kr.Set(keyringService, "default", string(b))
	if code, _ := run("tokens", "list"); code != 0 {
		t.Fatalf("after expiry: %s", errs)
	}
	rotated, _ := kr.Get(keyringService, "default")
	var now Credentials
	_ = json.Unmarshal([]byte(rotated), &now)
	if now.RefreshToken == creds.RefreshToken || !now.ExpiresAt.After(time.Now()) {
		t.Fatal("refresh token not rotated")
	}

	// Logout revokes on the server: the old refresh token no longer works.
	if code, _ := run("logout"); code != 0 || !strings.Contains(errs.String(), "Signed out") {
		t.Fatalf("logout: %s", errs)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {now.RefreshToken}}
	res, err := http.PostForm(srv.URL+"/oauth/token", form)
	if err != nil || res.StatusCode != 400 {
		t.Fatalf("refresh after logout: %v %v", res.StatusCode, err)
	}
	if code, _ := run("tokens", "list"); code != 1 || !strings.Contains(errs.String(), "Run: sancho login") {
		t.Fatalf("after logout: %s", errs)
	}
	for _, secret := range []string{creds.AccessToken, creds.RefreshToken, now.AccessToken} {
		if strings.Contains(errs.String(), secret[4:]) {
			t.Fatal("OAuth token in output")
		}
	}
}

func TestLoginWithDeviceCode(t *testing.T) {
	srv, _ := engine(t)
	env, _, errs, kr := cliEnv(t)
	env.OpenBrowser = func(string) error { t.Error("--device must not open a browser"); return nil }
	done := make(chan int)
	go func() {
		done <- Run(context.Background(), env, []string{"login", "--device", "--url", srv.URL, "--profile", "headless"})
	}()
	re := regexp.MustCompile(`(http://\S+/oauth/device\?\S+)`)
	var link string
	for deadline := time.Now().Add(10 * time.Second); link == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if m := re.FindStringSubmatch(errs.String()); m != nil {
			link = m[1]
		}
	}
	if link == "" || !regexp.MustCompile(`code [B-Z]{4}-[B-Z]{4}`).MatchString(errs.String()) {
		t.Fatalf("no device link: %s", errs)
	}
	browser(t, link)
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(errs.String(), "(profile headless)") {
			t.Fatalf("device login: %d %s", code, errs)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("device login did not finish")
	}
	if v, _ := kr.Get(keyringService, "headless"); !strings.Contains(v, "srt_") {
		t.Fatal("not stored under the profile")
	}
}
