package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OAuth client of the CLI (apiauth.CLIClient on the server).
const (
	clientID   = "sancho-cli"
	apiPath    = "/api"
	scopes     = "analytics:read dashboards:write servers:write tokens:write"
	deviceType = "urn:ietf:params:oauth:grant-type:device_code"
)

type serverMetadata struct {
	Issuer              string `json:"issuer"`
	AuthorizationURL    string `json:"authorization_endpoint"`
	TokenURL            string `json:"token_endpoint"`
	RevocationURL       string `json:"revocation_endpoint"`
	DeviceAuthorization string `json:"device_authorization_endpoint"`
}

func (e *Env) discover(ctx context.Context, origin string) (*serverMetadata, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", origin+"/.well-known/oauth-authorization-server", nil)
	res, err := e.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach %s: %v. Check --url and your network", origin, err)
	}
	defer res.Body.Close()
	md := &serverMetadata{}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(md) != nil || md.TokenURL == "" {
		return nil, fmt.Errorf("%s does not look like a Sancho with sign-in enabled (no OAuth metadata, HTTP %d). Check --url; self-hosted Sancho needs SANCHO_PUBLIC_URL set", origin, res.StatusCode)
	}
	if md.Issuer != origin {
		return nil, fmt.Errorf("%s reports issuer %q; use --url %s", origin, md.Issuer, md.Issuer)
	}
	return md, nil
}

// oauthError is an error response of the token or device endpoints.
type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (o *oauthError) Error() string {
	if o.Description != "" {
		return o.Code + ": " + o.Description
	}
	return o.Code
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// postForm posts to an OAuth endpoint and decodes the JSON answer into out, or returns an
// *oauthError.
func (e *Env) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, _ := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := e.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("can't reach the Sancho sign-in: %v", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		oe := &oauthError{}
		if json.Unmarshal(body, oe) != nil || oe.Code == "" {
			return fmt.Errorf("sign-in failed: HTTP %d", res.StatusCode)
		}
		return oe
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

func (e *Env) credentialsFrom(origin string, t *tokenResponse) *Credentials {
	return &Credentials{URL: origin, AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, Scope: t.Scope,
		ExpiresAt: e.Now().Add(time.Duration(t.ExpiresIn) * time.Second)}
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// loginBrowser signs in with the authorization code flow on a loopback redirect (RFC 8252):
// 127.0.0.1 on a random port, PKCE S256 and a state value.
func (e *Env) loginBrowser(ctx context.Context, origin string, md *serverMetadata, provider string) (*Credentials, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("can't open a local port for the sign-in redirect (%v); use sancho login --device", err)
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)
	state, verifier := randomString(32), randomString(48)
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect},
		"code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"},
		"state": {state}, "scope": {scopes}, "resource": {origin + apiPath},
	}
	if provider != "" {
		q.Set("provider", provider)
	}
	authURL := md.AuthorizationURL + "?" + q.Encode()

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	var once sync.Once
	finish := func(r result) { once.Do(func() { done <- r }) }
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		p := r.URL.Query()
		// The state ties the redirect to this sign-in; anything else is ignored (it may be
		// another page probing the port).
		if subtle.ConstantTimeCompare([]byte(p.Get("state")), []byte(state)) != 1 {
			http.Error(w, "This sign-in link is not for this terminal. Run sancho login again.", http.StatusBadRequest)
			return
		}
		if iss := p.Get("iss"); iss != "" && iss != md.Issuer {
			writeCallbackPage(w, false, "The response came from another server.")
			finish(result{err: fmt.Errorf("sign-in response from %q, expected %q", iss, md.Issuer)})
			return
		}
		if oe := p.Get("error"); oe != "" {
			writeCallbackPage(w, false, "Sign-in was not completed. You can close this tab.")
			if oe == "access_denied" {
				finish(result{err: errors.New("you denied access in the browser")})
			} else {
				finish(result{err: &oauthError{Code: oe, Description: p.Get("error_description")}})
			}
			return
		}
		writeCallbackPage(w, true, "")
		finish(result{code: p.Get("code")})
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	e.infof("Opening your browser to sign in. If it does not open, visit:\n\n  %s\n", authURL)
	if err := e.OpenBrowser(authURL); err != nil {
		e.verbosef("open browser: %v", err)
	}
	timeout := time.NewTimer(10 * time.Minute)
	defer timeout.Stop()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timeout.C:
		return nil, errors.New("timed out waiting for the browser sign-in; run sancho login again (or sancho login --device)")
	}
	if r.err != nil {
		return nil, r.err
	}
	t := &tokenResponse{}
	err = e.postForm(ctx, md.TokenURL, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {r.code},
		"redirect_uri": {redirect}, "code_verifier": {verifier}, "resource": {origin + apiPath},
	}, t)
	if err != nil {
		return nil, err
	}
	return e.credentialsFrom(origin, t), nil
}

func writeCallbackPage(w http.ResponseWriter, ok bool, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	title, body := "Signed in to Sancho", "You can close this tab and go back to your terminal."
	if !ok {
		title, body = "Sign-in failed", msg
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title><body style="font:16px system-ui;margin:4rem auto;max-width:32rem"><h1>%s</h1><p>%s</p>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(body))
}

type deviceResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// loginDevice signs in with the device authorization grant (RFC 8628).
func (e *Env) loginDevice(ctx context.Context, origin string, md *serverMetadata, provider string) (*Credentials, error) {
	if md.DeviceAuthorization == "" {
		return nil, errors.New("this Sancho does not support sign-in with a code (--device); update it, or sign in without --device")
	}
	form := url.Values{"client_id": {clientID}, "scope": {scopes}, "resource": {origin + apiPath}}
	if provider != "" {
		form.Set("provider", provider)
	}
	d := &deviceResponse{}
	if err := e.postForm(ctx, md.DeviceAuthorization, form, d); err != nil {
		return nil, err
	}
	e.infof("To sign in, open this page on any device:\n\n  %s\n\nand check that it shows the code %s\n", d.VerificationURIComplete, d.UserCode)
	interval := time.Duration(max(d.Interval, 1)) * time.Second
	deadline := e.Now().Add(time.Duration(d.ExpiresIn) * time.Second)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.After(interval):
		}
		t := &tokenResponse{}
		err := e.postForm(ctx, md.TokenURL, url.Values{"grant_type": {deviceType}, "client_id": {clientID}, "device_code": {d.DeviceCode}}, t)
		var oe *oauthError
		switch {
		case err == nil:
			return e.credentialsFrom(origin, t), nil
		case errors.As(err, &oe) && oe.Code == "authorization_pending":
		case errors.As(err, &oe) && oe.Code == "slow_down":
			interval += 5 * time.Second
		case errors.As(err, &oe) && oe.Code == "access_denied":
			return nil, errors.New("access was denied on the sign-in page")
		case errors.As(err, &oe) && oe.Code == "expired_token":
			return nil, errors.New("the code expired before it was approved; run sancho login --device again")
		default:
			return nil, err
		}
		if e.Now().After(deadline) {
			return nil, errors.New("the code expired before it was approved; run sancho login --device again")
		}
	}
}

// errSignedOut is returned when a command needs a sign-in that is missing or expired.
type errSignedOut struct{ profile, reason string }

func (e *errSignedOut) Error() string {
	cmd := "sancho login"
	if e.profile != "default" {
		cmd += " --profile " + e.profile
	}
	return fmt.Sprintf("%s. Run: %s", e.reason, cmd)
}

// session holds a profile's credentials and refreshes them (rotating the refresh token)
// when the access token is about to expire.
type session struct {
	env     *Env
	profile string
	origin  string
	// apiKey, when set (SANCHO_API_KEY), is sent as is and never refreshed.
	apiKey string

	mu    sync.Mutex
	creds *Credentials
	md    *serverMetadata
}

func (s *session) token(ctx context.Context) (string, error) {
	if s.apiKey != "" {
		return s.apiKey, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.creds == nil {
		return "", &errSignedOut{s.profile, "You are not signed in"}
	}
	if s.env.Now().Before(s.creds.ExpiresAt.Add(-time.Minute)) {
		return s.creds.AccessToken, nil
	}
	if s.md == nil {
		md, err := s.env.discover(ctx, s.origin)
		if err != nil {
			return "", err
		}
		s.md = md
	}
	t := &tokenResponse{}
	err := s.env.postForm(ctx, s.md.TokenURL, url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {s.creds.RefreshToken}}, t)
	var oe *oauthError
	if errors.As(err, &oe) && oe.Code == "invalid_grant" {
		s.env.deleteCredentials(s.profile)
		s.creds = nil
		return "", &errSignedOut{s.profile, "Your sign-in expired or was revoked"}
	}
	if err != nil {
		return "", err
	}
	s.creds = s.env.credentialsFrom(s.origin, t)
	if err := s.env.saveCredentials(s.profile, s.creds); err != nil {
		return "", fmt.Errorf("save the refreshed sign-in: %v", err)
	}
	s.env.verbosef("refreshed the access token")
	return s.creds.AccessToken, nil
}

// transport adds the session's bearer token and the CLI's User-Agent to API requests.
type transport struct {
	s    *session
	base http.RoundTripper
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := t.s.token(r.Context())
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("User-Agent", "sancho-cli/"+Version())
	t.s.env.verbosef("%s %s", r.Method, r.URL)
	res, err := t.base.RoundTrip(r)
	if err == nil {
		t.s.env.verbosef("→ %s", res.Status)
	}
	return res, err
}
