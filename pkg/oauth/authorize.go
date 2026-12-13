package oauth

import (
	"crypto/subtle"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// authRequest is a validated authorization request.
type authRequest struct {
	client        *Client
	clientID      string
	redirectURI   string
	state         string
	codeChallenge string
	scopes        []string
	resource      string
	// provider is an optional sign-in provider hint (e.g. "google"), kept through sign-in.
	provider string
}

func (a *authRequest) values() url.Values {
	v := url.Values{}
	v.Set("response_type", "code")
	v.Set("client_id", a.clientID)
	v.Set("redirect_uri", a.redirectURI)
	v.Set("code_challenge", a.codeChallenge)
	v.Set("code_challenge_method", "S256")
	v.Set("scope", strings.Join(a.scopes, " "))
	v.Set("resource", a.resource)
	if a.state != "" {
		v.Set("state", a.state)
	}
	if a.provider != "" {
		v.Set(ProviderParam, a.provider)
	}
	return v
}

// ProviderParam is an optional parameter of authorization requests and device verification
// URLs naming the sign-in provider the person wants, for example "google" or "github". The
// authorization server does not use it; it stays in the request (and in StartSignIn's
// returnTo), so a sign-in page can skip the choice of provider. Read it with ProviderHint.
const ProviderParam = "provider"

// ProviderHint returns the sign-in provider named in the request's query (ProviderParam), or
// "" when there is none or it is malformed. Values are lowercase letters, digits, "-" and
// "_", at most 32 characters.
func ProviderHint(r *http.Request) string { return validProvider(r.URL.Query().Get(ProviderParam)) }

func validProvider(p string) string {
	if p == "" || len(p) > 32 {
		return ""
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	return p
}

// authError is an error in an authorization request. When redirect is false the error is
// shown to the user instead of being sent to the client (unknown client or redirect URI).
type authError struct {
	redirect   bool
	code, desc string
}

func (s *Server) parseAuthRequest(r *http.Request, v url.Values) (*authRequest, *authError) {
	a := &authRequest{clientID: v.Get("client_id"), redirectURI: v.Get("redirect_uri"), state: v.Get("state"), provider: validProvider(v.Get(ProviderParam))}
	client, err := s.resolveClient(r.Context(), a.clientID)
	if err != nil {
		s.log.Error("oauth: resolve client", "err", err)
		return nil, &authError{code: "temporarily_unavailable", desc: "The authorization server is unavailable. Try again later."}
	}
	if client == nil {
		return nil, &authError{code: "invalid_client", desc: "Unknown application (client_id). Ask the application to register again."}
	}
	a.client = client
	if a.redirectURI == "" && len(client.RedirectURIs) == 1 {
		a.redirectURI = client.RedirectURIs[0]
	}
	if a.redirectURI == "" || !client.allowsRedirect(a.redirectURI) {
		return nil, &authError{code: "invalid_request", desc: "The redirect URI is not registered for this application."}
	}
	// From here on, errors go back to the client.
	if v.Get("response_type") != "code" {
		return a, &authError{redirect: true, code: "unsupported_response_type", desc: "response_type must be code"}
	}
	a.codeChallenge = v.Get("code_challenge")
	if v.Get("code_challenge_method") != "S256" || len(a.codeChallenge) != 43 {
		return a, &authError{redirect: true, code: "invalid_request", desc: "PKCE with code_challenge_method=S256 is required"}
	}
	a.resource = s.resource
	if res := v.Get("resource"); res != "" {
		if !s.knownResource(res) {
			return a, &authError{redirect: true, code: "invalid_target", desc: "unknown resource; use " + s.resource}
		}
		a.resource = res
	}
	if a.resource != s.resource && a.client.Kind != "native" {
		// Only the built-in clients may call the other resources (the monitor API).
		return a, &authError{redirect: true, code: "invalid_target", desc: "this application may only use " + s.resource}
	}
	known := s.scopeNamesFor(a.resource)
	if raw, ok := v["scope"]; !ok || strings.TrimSpace(strings.Join(raw, " ")) == "" {
		a.scopes = known
	} else {
		for _, sc := range strings.Fields(v.Get("scope")) {
			if slices.Contains(known, sc) && !slices.Contains(a.scopes, sc) {
				a.scopes = append(a.scopes, sc)
			}
		}
		if len(a.scopes) == 0 {
			return a, &authError{redirect: true, code: "invalid_scope", desc: "none of the requested scopes is supported"}
		}
	}
	return a, nil
}

func (s *Server) redirectWith(w http.ResponseWriter, r *http.Request, a *authRequest, params url.Values) {
	u, err := url.Parse(a.redirectURI)
	if err != nil {
		http.Error(w, "invalid redirect URI", http.StatusBadRequest)
		return
	}
	q := u.Query()
	for k, vs := range params {
		q[k] = vs
	}
	if a.state != "" {
		q.Set("state", a.state)
	}
	q.Set("iss", s.Issuer())
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.authorizeGet(w, r)
	case http.MethodPost:
		s.authorizePost(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) authorizeGet(w http.ResponseWriter, r *http.Request) {
	a, aerr := s.parseAuthRequest(r, r.URL.Query())
	if aerr != nil {
		s.authFail(w, r, a, aerr)
		return
	}
	id, ok := s.currentUser(w, r, a)
	if !ok {
		return
	}
	csrf := newToken("")
	http.SetCookie(w, s.cookie(csrfCookie, csrf, 600))
	redirectHost := hostOf(a.redirectURI)
	if a.client.Kind == "native" {
		redirectHost = "this computer (" + redirectHost + ")"
	}
	s.renderConsent(w, consentData{
		Resource:     s.names[a.resource],
		Client:       a.client.DisplayName(),
		Verified:     a.client.Kind == "cimd",
		FirstParty:   a.client.Kind == "native",
		ClientHost:   hostOf(a.clientID),
		RedirectHost: redirectHost,
		Account:      id.Name,
		Scopes:       s.describeScopes(a.resource, a.scopes),
		Hidden:       a.values(),
		CSRF:         csrf,
	})
}

func (s *Server) authorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		s.renderError(w, http.StatusBadRequest, "Invalid form.")
		return
	}
	if o := r.Header.Get("Origin"); o != "" && o != s.Issuer() {
		s.renderError(w, http.StatusForbidden, "Cross-origin request rejected.")
		return
	}
	c, err := r.Cookie(s.cookieName(csrfCookie))
	if err != nil || c.Value == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.PostForm.Get("csrf"))) != 1 {
		s.renderError(w, http.StatusForbidden, "This page expired. Go back to the application and connect again.")
		return
	}
	http.SetCookie(w, s.cookie(csrfCookie, "", -1))
	a, aerr := s.parseAuthRequest(r, r.PostForm)
	if aerr != nil {
		s.authFail(w, r, a, aerr)
		return
	}
	id, ok := s.currentUser(w, r, a)
	if !ok {
		return
	}
	if r.PostForm.Get("decision") != "allow" {
		s.redirectWith(w, r, a, url.Values{"error": {"access_denied"}, "error_description": {"the user denied access"}})
		return
	}
	code := newToken("sac_")
	err = s.o.Store.createCode(r.Context(), code, codeRow{
		clientID: a.clientID, redirectURI: a.redirectURI, challenge: a.codeChallenge,
		scope: strings.Join(a.scopes, " "), resource: a.resource, identity: *id,
	}, s.o.CodeTTL)
	if err != nil {
		s.log.Error("oauth: create code", "err", err)
		s.redirectWith(w, r, a, url.Values{"error": {"server_error"}})
		return
	}
	s.log.Info("oauth: authorization granted", "client_id", a.clientID, "subject", id.Subject, "org_id", id.OrgID, "scope", strings.Join(a.scopes, " "))
	s.redirectWith(w, r, a, url.Values{"code": {code}})
}

// currentUser returns the identity of the signed-in caller. Without one it starts the app's
// sign-in (or renders an error) and returns false.
func (s *Server) currentUser(w http.ResponseWriter, r *http.Request, a *authRequest) (*Identity, bool) {
	p, err := s.o.SignIn.CurrentUser(r)
	if err != nil {
		s.log.Error("oauth: current user", "err", err)
		s.renderError(w, http.StatusServiceUnavailable, "Sign-in is unavailable. Try again later.")
		return nil, false
	}
	if p == nil {
		s.o.SignIn.StartSignIn(w, r, "/oauth/authorize?"+a.values().Encode())
		return nil, false
	}
	if p.OrgID == uuid.Nil {
		s.renderError(w, http.StatusForbidden, "Choose an organization in the app, then connect again.")
		return nil, false
	}
	id := IdentityOf(p)
	return &id, true
}

func (s *Server) authFail(w http.ResponseWriter, r *http.Request, a *authRequest, e *authError) {
	if e.redirect && a != nil {
		s.redirectWith(w, r, a, url.Values{"error": {e.code}, "error_description": {e.desc}})
		return
	}
	s.renderError(w, http.StatusBadRequest, e.desc)
}

func (s *Server) describeScopes(resource string, names []string) []Scope {
	var out []Scope
	for _, sc := range s.scopes[resource] {
		if slices.Contains(names, sc.Name) {
			out = append(out, sc)
		}
	}
	return out
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Host != "" {
		return u.Host
	}
	return u.Scheme + ":"
}

const csrfCookie = "sancho_oauth_csrf"

func (s *Server) secure() bool { return s.issuer.Scheme == "https" }

func (s *Server) cookieName(base string) string {
	if s.secure() {
		return "__Host-" + base
	}
	return base
}

func (s *Server) cookie(base, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: s.cookieName(base), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.secure(), SameSite: http.SameSiteStrictMode}
}

type consentData struct {
	Resource, Client, ClientHost, RedirectHost, Account, CSRF string
	Verified, FirstParty                                      bool
	Scopes                                                    []Scope
	Hidden                                                    url.Values
}

// pageHeaders forbids framing (clickjacking) and everything a static page does not need.
// No form-action: browsers apply it to the redirect that follows the form post.
func pageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin") // no-referrer would turn Origin into "null" on our form POSTs
}

func (s *Server) renderConsent(w http.ResponseWriter, d consentData) {
	pageHeaders(w)
	if err := consentTmpl.Execute(w, d); err != nil {
		s.log.Error("oauth: consent page", "err", err)
	}
}

func (s *Server) renderError(w http.ResponseWriter, status int, msg string) {
	pageHeaders(w)
	w.WriteHeader(status)
	_ = errorTmpl.Execute(w, msg)
}

// PageStyle is the shared CSS of the authorization pages.
const PageStyle = `body{font:15px/1.5 system-ui,sans-serif;background:#f6f7f9;color:#111;margin:0;display:flex;min-height:100vh;align-items:center;justify-content:center}
main{background:#fff;border:1px solid #e3e5e8;border-radius:12px;padding:28px;max-width:440px;width:calc(100% - 32px);box-sizing:border-box}
h1{font-size:20px;margin:0 0 12px}ul{padding-left:20px}.muted{color:#5b616b;font-size:13px}.warn{color:#8a4b00}
.row{display:flex;gap:12px;margin-top:20px}button{flex:1;font:inherit;padding:10px;border-radius:8px;border:1px solid #c9ccd1;background:#fff;cursor:pointer}
button.primary{background:#1d4ed8;border-color:#1d4ed8;color:#fff}input{font:inherit;width:100%;box-sizing:border-box;padding:9px;border:1px solid #c9ccd1;border-radius:8px}
.error{color:#b42318}
@media (prefers-color-scheme:dark){body{background:#0f1115;color:#e8e8e8}main{background:#171a20;border-color:#2a2e36}.muted{color:#9aa1ab}button{background:#1f232b;color:#e8e8e8;border-color:#3a3f48}input{background:#1f232b;color:#e8e8e8;border-color:#3a3f48}.warn{color:#f5b45a}}`

var consentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Connect to {{.Resource}}</title><style>` + PageStyle + `</style></head>
<body><main>
<h1>Allow {{.Client}} to access {{.Resource}}?</h1>
<p>Signed in as <strong>{{.Account}}</strong>.</p>
<p>{{.Client}} will be able to:</p>
<ul>{{range .Scopes}}<li>{{.Description}}</li>{{end}}</ul>
<p class="muted">After you allow access you will be sent to <strong>{{.RedirectHost}}</strong>.
{{if .FirstParty}}Only continue if you just ran this command yourself.{{else if .Verified}}Application identity published at {{.ClientHost}}.{{else}}<span class="warn">The application's name is not verified; only continue if you just started connecting it.</span>{{end}}</p>
<form method="post" action="/oauth/authorize">
{{range $k, $vs := .Hidden}}{{range $vs}}<input type="hidden" name="{{$k}}" value="{{.}}">{{end}}{{end}}
<input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="row"><button type="submit" name="decision" value="deny">Deny</button>
<button type="submit" name="decision" value="allow" class="primary">Allow</button></div>
</form>
</main></body></html>`))

var errorTmpl = template.Must(template.New("error").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Authorization error</title><style>` + PageStyle + `</style></head>
<body><main><h1>Can't connect</h1><p class="error">{{.}}</p></main></body></html>`))
