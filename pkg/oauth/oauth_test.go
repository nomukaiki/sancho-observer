package oauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nomukaiki/sancho-observer/pkg/account"
)

func newTestServer(t *testing.T, o Options) *Server {
	t.Helper()
	if o.Issuer == "" {
		o.Issuer = "https://app.example.com"
	}
	o.ResourcePath = "/mcp"
	o.Scopes = []Scope{{Name: "analytics:read"}, {Name: "dashboards:write"}}
	if o.Store == nil {
		o.Store = &Store{} // not reached by these tests
	}
	if o.SignIn == nil {
		o.SignIn = &AdminTokenSignIn{Token: "admin", Origin: o.Issuer}
	}
	s, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewServerValidatesIssuer(t *testing.T) {
	for _, bad := range []string{"", "app.example.com", "http://app.example.com", "https://app.example.com/path", "https://app.example.com?x=1"} {
		if _, err := NewServer(Options{Issuer: bad, ResourcePath: "/mcp", Store: &Store{}, SignIn: &AdminTokenSignIn{}}); err == nil {
			t.Errorf("issuer %q accepted", bad)
		}
	}
	for _, good := range []string{"https://app.example.com", "https://app.example.com/", "http://localhost:8080"} {
		if _, err := NewServer(Options{Issuer: good, ResourcePath: "/mcp", Store: &Store{}, SignIn: &AdminTokenSignIn{}}); err != nil {
			t.Errorf("issuer %q rejected: %v", good, err)
		}
	}
}

func getJSON(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != 200 {
		t.Fatalf("%s: %d", path, rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("%s: metadata must allow CORS", path)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMetadata(t *testing.T) {
	s := newTestServer(t, Options{})
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		prm := getJSON(t, mux, p)
		if prm["resource"] != "https://app.example.com/mcp" || prm["authorization_servers"].([]any)[0] != "https://app.example.com" {
			t.Errorf("%s: %v", p, prm)
		}
	}
	as := getJSON(t, mux, "/.well-known/oauth-authorization-server")
	if as["issuer"] != "https://app.example.com" || as["authorization_endpoint"] != "https://app.example.com/oauth/authorize" ||
		as["registration_endpoint"] != "https://app.example.com/oauth/register" || as["client_id_metadata_document_supported"] != true {
		t.Errorf("AS metadata: %v", as)
	}
	if m := as["code_challenge_methods_supported"].([]any); len(m) != 1 || m[0] != "S256" {
		t.Errorf("only S256 must be advertised: %v", m)
	}
	if s.ResourceMetadataURL() != "https://app.example.com/.well-known/oauth-protected-resource/mcp" {
		t.Errorf("ResourceMetadataURL: %s", s.ResourceMetadataURL())
	}
}

func TestProtect(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g, _ := GrantFrom(r.Context())
		_, _ = w.Write([]byte(g.Identity.Subject))
	})
	s := newTestServer(t, Options{StaticToken: func(_ *http.Request, tok string) *Grant {
		if tok == "admin" {
			return &Grant{Identity: Identity{Subject: OperatorSubject, OrgID: account.DefaultOrgID}, Scopes: []string{"analytics:read"}}
		}
		return nil
	}})
	h := s.Protect(ok)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", nil))
	ch := rec.Header().Get("WWW-Authenticate")
	if rec.Code != 401 || !strings.Contains(ch, `resource_metadata="https://app.example.com/.well-known/oauth-protected-resource/mcp"`) ||
		!strings.Contains(ch, `scope="analytics:read dashboards:write"`) {
		t.Fatalf("no token: %d %q", rec.Code, ch)
	}

	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 || !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("bad token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	req = httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "operator" {
		t.Fatalf("static token: %d %s", rec.Code, rec.Body)
	}

	anon := newTestServer(t, Options{Anonymous: &Grant{Identity: Identity{Subject: "anon"}}}).Protect(ok)
	rec = httptest.NewRecorder()
	anon.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", nil))
	if rec.Code != 200 || rec.Body.String() != "anon" {
		t.Fatalf("anonymous: %d %s", rec.Code, rec.Body)
	}
}

func TestRedirectURIs(t *testing.T) {
	valid := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"http://localhost:33418/callback",
		"http://127.0.0.1/cb",
		"http://[::1]:8080/cb",
		"cursor://anysphere.cursor-retrieval/oauth/callback",
		"com.example.app:/oauth",
	}
	for _, u := range valid {
		if err := validRedirectURI(u); err != nil {
			t.Errorf("%s rejected: %v", u, err)
		}
	}
	invalid := []string{
		"", "/relative", "http://example.com/cb", "https://example.com/cb#frag", "javascript:alert(1)",
		"data:text/html,x", "file:///etc/passwd", "https://user:pw@example.com/cb", "https:///nohost",
	}
	for _, u := range invalid {
		if err := validRedirectURI(u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}

	if !redirectMatches("http://127.0.0.1/cb", "http://127.0.0.1:51234/cb") {
		t.Error("loopback port must be ignored")
	}
	if !redirectMatches("http://localhost:1/cb", "http://localhost:2/cb") {
		t.Error("localhost port must be ignored")
	}
	for _, req := range []string{"http://127.0.0.1:5/other", "http://localhost:5/cb", "https://127.0.0.1/cb", "http://127.0.0.1/cb?x=1"} {
		if redirectMatches("http://127.0.0.1/cb", req) {
			t.Errorf("%s must not match", req)
		}
	}
	if redirectMatches("https://a.example/cb", "https://a.example/cb/") || redirectMatches("https://a.example:443/cb", "https://a.example:8443/cb") {
		t.Error("https redirect URIs must match exactly")
	}
}

func TestPKCE(t *testing.T) {
	verifier := strings.Repeat("a", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if !pkceMatches(verifier, challenge) {
		t.Fatal("valid verifier rejected")
	}
	if pkceMatches(strings.Repeat("b", 43), challenge) || pkceMatches("short", challenge) || pkceMatches(strings.Repeat("a", 129), challenge) {
		t.Fatal("invalid verifier accepted")
	}
}

func TestPublicAddr(t *testing.T) {
	for _, a := range []string{"10.0.0.1", "192.168.1.1", "172.16.0.1", "127.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fe80::1", "fc00::1", "0.0.0.0", "::ffff:10.0.0.1", "224.0.0.1"} {
		if isPublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s treated as public", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !isPublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s treated as private", a)
		}
	}
}

func TestMetadataDocumentValidation(t *testing.T) {
	good := clientMetadata{ClientID: "https://c.example/md.json", RedirectURIs: []string{"https://c.example/cb"}, TokenEndpointAuthMethod: "none"}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	// Claude's document lists a grant type we never issue; it must not make the client unknown.
	claude := clientMetadata{RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback"}, TokenEndpointAuthMethod: "none",
		GrantTypes: []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:jwt-bearer"}}
	if err := claude.validate(); err != nil {
		t.Fatalf("extra grant type rejected: %v", err)
	}
	bad := []clientMetadata{
		{RedirectURIs: nil},
		{RedirectURIs: []string{"http://evil.example/cb"}},
		{RedirectURIs: []string{"https://c.example/cb"}, TokenEndpointAuthMethod: "client_secret_basic"},
		{RedirectURIs: []string{"https://c.example/cb"}, GrantTypes: []string{"client_credentials"}},
		{RedirectURIs: []string{"https://c.example/cb"}, ResponseTypes: []string{"token"}},
	}
	for i, m := range bad {
		if err := m.validate(); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	s := newTestServer(t, Options{})
	for _, id := range []string{"https://c.example", "https://c.example/", "https://u:p@c.example/x", "https://c.example/x#f"} {
		if _, err := s.fetchMetadataDocument(t.Context(), id); err == nil {
			t.Errorf("client_id %q accepted", id)
		}
	}
}

func TestMetadataDocumentFetch(t *testing.T) {
	var docURL string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": docURL, "client_name": "Test Client", "redirect_uris": []string{"http://127.0.0.1/cb"}})
	}))
	defer srv.Close()
	docURL = srv.URL + "/client.json"

	s := newTestServer(t, Options{MetadataClient: srv.Client()})
	c, err := s.fetchMetadataDocument(t.Context(), docURL)
	if err != nil || c.Name != "Test Client" || c.Kind != "cimd" || !c.allowsRedirect("http://127.0.0.1:4000/cb") {
		t.Fatalf("fetch: %+v %v", c, err)
	}
	if _, err := s.fetchMetadataDocument(t.Context(), srv.URL+"/other.json"); err == nil {
		t.Fatal("client_id mismatch accepted")
	}
	// The default client refuses non-public addresses (httptest listens on loopback).
	if _, err := newTestServer(t, Options{}).fetchMetadataDocument(t.Context(), docURL); err == nil {
		t.Fatal("default client reached a loopback address")
	}
}

func TestAdminTokenSignIn(t *testing.T) {
	a := &AdminTokenSignIn{Token: "s3cret", Origin: "https://app.example.com", TTL: time.Minute}
	mux := http.NewServeMux()
	a.RegisterRoutes(mux)

	post := func(token, origin string) *httptest.ResponseRecorder {
		form := url.Values{"token": {token}, "return_to": {"/oauth/authorize?client_id=x"}}
		req := httptest.NewRequest("POST", "/oauth/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("wrong", ""); rec.Code != 401 {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	if rec := post("s3cret", "https://evil.example"); rec.Code != 403 {
		t.Fatalf("cross-origin: %d", rec.Code)
	}
	rec := post("s3cret", "https://app.example.com")
	if rec.Code != 303 || rec.Header().Get("Location") != "/oauth/authorize?client_id=x" {
		t.Fatalf("sign in: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "__Host-sancho_oauth_admin" || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("cookie: %+v", cookies)
	}
	req := httptest.NewRequest("GET", "/oauth/authorize", nil)
	req.AddCookie(cookies[0])
	if p, _ := a.CurrentUser(req); p == nil || !p.Operator || p.OrgID != account.DefaultOrgID || IdentityOf(p).Subject != OperatorSubject {
		t.Fatalf("CurrentUser after sign-in: %v", p)
	}
	rotated := &AdminTokenSignIn{Token: "new", Origin: a.Origin}
	if id, _ := rotated.CurrentUser(req); id != nil {
		t.Fatal("cookie must not survive token rotation")
	}
	forged := httptest.NewRequest("GET", "/", nil)
	forged.AddCookie(&http.Cookie{Name: cookies[0].Name, Value: "99999999999.deadbeef"})
	if id, _ := a.CurrentUser(forged); id != nil {
		t.Fatal("forged cookie accepted")
	}
	if safeReturn("https://evil.example/") != "/" || safeReturn("//evil.example") != "/" || safeReturn("/oauth/devicex") != "/" ||
		safeReturn("/oauth/device?x=\\evil") != "/" {
		t.Fatal("open redirect")
	}
	// sancho login --device: signing in returns to the device page with the code.
	for _, p := range []string{DevicePath, DevicePath + "?user_code=BCDF-GHJK", "/oauth/authorize?client_id=x"} {
		if safeReturn(p) != p {
			t.Fatalf("safeReturn(%q) = %q", p, safeReturn(p))
		}
	}
}

func TestIssuerUnderLocalhost(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"http://acme.localhost:8082": true,
		"http://localhost:8082":      true,
		"http://acme.example.com":    false,
		"http://localhost.evil.com":  false,
	} {
		_, err := NewServer(Options{Issuer: issuer, ResourcePath: "/mcp", Store: NewStore(nil), SignIn: nil})
		// SignIn is nil, so a valid issuer fails on the next check instead.
		if got := err == nil || !strings.Contains(err.Error(), "Issuer"); got != ok {
			t.Errorf("%s: err = %v", issuer, err)
		}
	}
}
