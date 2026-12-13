package oauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Device authorization grant (RFC 8628) for the built-in command-line client
// (Options.NativeClients) on machines without a browser: the client gets a device code and a
// short user code, the person opens DevicePath on any device, signs in to the app, checks the
// code and approves, and the client's polling of the token endpoint then gets tokens.

// DeviceCodeGrantType is the token endpoint grant type of RFC 8628.
const DeviceCodeGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// DevicePath is the verification page people open to approve a device.
const DevicePath = "/oauth/device"

const (
	devicePollInterval = 5 // seconds, RFC 8628 default
	// userCodeAlphabet has no vowels (no words) and no easily confused characters.
	userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	userCodeLength   = 8
)

// newUserCode returns a code such as "WDJB-MJHT" (20^8 ≈ 2.6·10^10 values).
func newUserCode() string {
	b := make([]byte, userCodeLength)
	for i := range b {
		var n [1]byte
		for {
			_, _ = rand.Read(n[:])
			if int(n[0]) < 256-256%len(userCodeAlphabet) { // no modulo bias
				break
			}
		}
		b[i] = userCodeAlphabet[int(n[0])%len(userCodeAlphabet)]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// normalizeUserCode accepts the code in any case, with or without the dash and spaces.
func normalizeUserCode(c string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(c) {
		if strings.ContainsRune(userCodeAlphabet, r) {
			b.WriteRune(r)
		} else if r != '-' && r != ' ' {
			return ""
		}
	}
	if b.Len() != userCodeLength {
		return ""
	}
	return b.String()
}

func formatUserCode(normalized string) string { return normalized[:4] + "-" + normalized[4:] }

// deviceAuthorization is the RFC 8628 device authorization endpoint.
func (s *Server) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return
	}
	f := r.PostForm
	client := s.nativeClient(f.Get("client_id"))
	if client == nil {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "this client may not use the device authorization grant")
		return
	}
	resource := s.resource
	if res := f.Get("resource"); res != "" {
		if !s.knownResource(res) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_target", "unknown resource")
			return
		}
		resource = res
	}
	known := s.scopeNamesFor(resource)
	scopes := known
	if req := strings.Fields(f.Get("scope")); len(req) > 0 {
		scopes = nil
		for _, sc := range req {
			if slices.Contains(known, sc) && !slices.Contains(scopes, sc) {
				scopes = append(scopes, sc)
			}
		}
		if len(scopes) == 0 {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "none of the requested scopes is supported")
			return
		}
	}
	device := newToken("sdc_")
	user := newUserCode()
	err := s.o.Store.createDeviceCode(r.Context(), device, normalizeUserCode(user), deviceRow{
		clientID: client.ID, scope: strings.Join(scopes, " "), resource: resource,
	}, s.o.DeviceTTL)
	if err != nil {
		s.log.Error("oauth: create device code", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	verify := s.Issuer() + DevicePath
	complete := url.Values{"user_code": {user}}
	if p := validProvider(f.Get(ProviderParam)); p != "" {
		complete.Set(ProviderParam, p)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":               device,
		"user_code":                 user,
		"verification_uri":          verify,
		"verification_uri_complete": verify + "?" + complete.Encode(),
		"expires_in":                int(s.o.DeviceTTL.Seconds()),
		"interval":                  devicePollInterval,
	})
}

// exchangeDeviceCode answers the client's polling (RFC 8628 §3.4/3.5).
func (s *Server) exchangeDeviceCode(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	d, state, err := s.o.Store.pollDevice(r.Context(), f.Get("device_code"), f.Get("client_id"))
	if err != nil {
		s.log.Error("oauth: poll device code", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	switch state {
	case devicePending:
		writeOAuthError(w, http.StatusBadRequest, "authorization_pending", "the person has not approved this device yet")
	case deviceSlowDown:
		writeOAuthError(w, http.StatusBadRequest, "slow_down", "poll less often")
	case deviceDenied:
		writeOAuthError(w, http.StatusBadRequest, "access_denied", "the person denied access")
	case deviceExpired:
		writeOAuthError(w, http.StatusBadRequest, "expired_token", "the device code expired; start again")
	case deviceApproved:
		if !resourceMatches(f, d.resource) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_target", "the device code was issued for another resource")
			return
		}
		s.log.Info("oauth: device authorization granted", "client_id", d.clientID, "subject", d.identity.Subject, "org_id", d.identity.OrgID, "scope", d.scope)
		s.issue(w, r, tokenRow{family: uuid.New(), clientID: d.clientID, scope: d.scope, resource: d.resource, identity: *d.identity})
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown device code")
	}
}

// devicePage is the verification page: enter or confirm the user code, then allow or deny.
func (s *Server) devicePage(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.deviceGet(w, r)
	case http.MethodPost:
		s.devicePost(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) deviceSignedIn(w http.ResponseWriter, r *http.Request, rawCode string) (*Identity, bool) {
	p, err := s.o.SignIn.CurrentUser(r)
	if err != nil {
		s.log.Error("oauth: current user", "err", err)
		s.renderError(w, http.StatusServiceUnavailable, "Sign-in is unavailable. Try again later.")
		return nil, false
	}
	if p == nil {
		q := url.Values{}
		if rawCode != "" {
			q.Set("user_code", rawCode)
		}
		if pv := ProviderHint(r); pv != "" {
			q.Set(ProviderParam, pv)
		}
		ret := DevicePath
		if len(q) > 0 {
			ret += "?" + q.Encode()
		}
		s.o.SignIn.StartSignIn(w, r, ret)
		return nil, false
	}
	if p.OrgID == uuid.Nil {
		s.renderError(w, http.StatusForbidden, "Choose an organization in the app, then try again.")
		return nil, false
	}
	id := IdentityOf(p)
	return &id, true
}

func (s *Server) deviceGet(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("user_code")
	id, ok := s.deviceSignedIn(w, r, raw)
	if !ok {
		return
	}
	data := deviceData{Account: id.Name, Code: raw}
	if raw != "" {
		code := normalizeUserCode(raw)
		var d *deviceRow
		if code != "" {
			var err error
			if d, err = s.o.Store.pendingDevice(r.Context(), code); err != nil {
				s.log.Error("oauth: device lookup", "err", err)
				s.renderError(w, http.StatusServiceUnavailable, "The authorization server is unavailable. Try again later.")
				return
			}
		}
		if d == nil {
			data.Error = "That code is wrong or has expired. Check the code in your terminal, or run the command again."
		} else {
			data.Code = formatUserCode(code)
			data.Confirm = true
			data.Client = s.clientName(d.clientID)
			data.Resource = s.names[d.resource]
			data.Scopes = s.describeScopes(d.resource, strings.Fields(d.scope))
			data.CSRF = newToken("")
			http.SetCookie(w, s.cookie(csrfCookie, data.CSRF, 600))
		}
	}
	pageHeaders(w)
	if err := deviceTmpl.Execute(w, data); err != nil {
		s.log.Error("oauth: device page", "err", err)
	}
}

func (s *Server) devicePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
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
		s.renderError(w, http.StatusForbidden, "This page expired. Open the link from your terminal again.")
		return
	}
	http.SetCookie(w, s.cookie(csrfCookie, "", -1))
	id, ok := s.deviceSignedIn(w, r, r.PostForm.Get("user_code"))
	if !ok {
		return
	}
	code := normalizeUserCode(r.PostForm.Get("user_code"))
	allow := r.PostForm.Get("decision") == "allow"
	done := false
	if code != "" {
		if done, err = s.o.Store.decideDevice(r.Context(), code, allow, id); err != nil {
			s.log.Error("oauth: device decision", "err", err)
			s.renderError(w, http.StatusServiceUnavailable, "The authorization server is unavailable. Try again later.")
			return
		}
	}
	if !done {
		s.renderError(w, http.StatusBadRequest, "That code is wrong or has expired. Run the command in your terminal again.")
		return
	}
	if allow {
		s.log.Info("oauth: device approved", "subject", id.Subject, "org_id", id.OrgID)
	}
	pageHeaders(w)
	_ = deviceDoneTmpl.Execute(w, allow)
}

func (s *Server) clientName(id string) string {
	if c := s.nativeClient(id); c != nil {
		return c.Name
	}
	return "An application"
}

type deviceData struct {
	Account, Code, Error, Client, Resource, CSRF string
	Confirm                                      bool
	Scopes                                       []Scope
}

var deviceTmpl = template.Must(template.New("device").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Connect a device</title><style>` + PageStyle + `
.code{font:600 22px/1.2 ui-monospace,monospace;letter-spacing:2px;text-align:center;margin:12px 0}</style></head>
<body><main>
{{if .Confirm}}
<h1>Allow {{.Client}} to access {{.Resource}}?</h1>
<p>Signed in as <strong>{{.Account}}</strong>. Check that this code matches the one in your terminal:</p>
<p class="code">{{.Code}}</p>
<p>{{.Client}} will be able to:</p>
<ul>{{range .Scopes}}<li>{{.Description}}</li>{{end}}</ul>
<p class="muted warn">Only continue if you started this yourself. Never enter a code that someone sent you.</p>
<form method="post">
<input type="hidden" name="user_code" value="{{.Code}}"><input type="hidden" name="csrf" value="{{.CSRF}}">
<div class="row"><button type="submit" name="decision" value="deny">Deny</button>
<button type="submit" name="decision" value="allow" class="primary">Allow</button></div>
</form>
{{else}}
<h1>Connect a device</h1>
<p>Signed in as <strong>{{.Account}}</strong>. Enter the code shown in your terminal.</p>
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
<form method="get">
<input name="user_code" value="{{.Code}}" placeholder="XXXX-XXXX" autocomplete="off" autocapitalize="characters" autofocus required>
<div class="row"><button type="submit" class="primary">Continue</button></div>
</form>
{{end}}
</main></body></html>`))

var deviceDoneTmpl = template.Must(template.New("device-done").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Device connected</title><style>` + PageStyle + `</style></head>
<body><main>{{if .}}<h1>Device connected</h1><p>You can close this page and go back to your terminal.</p>
{{else}}<h1>Access denied</h1><p>The device was not connected. You can close this page.</p>{{end}}</main></body></html>`))

// Storage (table oauth_device_codes, migration 0007).

type deviceRow struct {
	clientID, scope, resource string
	identity                  *Identity
}

type deviceState int

const (
	deviceUnknown deviceState = iota
	devicePending
	deviceSlowDown
	deviceDenied
	deviceExpired
	deviceApproved
)

func (st *Store) createDeviceCode(ctx context.Context, device, userCode string, d deviceRow, ttl time.Duration) error {
	_, err := st.pg.Exec(ctx, `INSERT INTO oauth_device_codes (device_code_hash, user_code_hash, client_id, scope, resource, interval_seconds, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, now() + make_interval(secs => $7))`,
		hashToken(device), hashToken(userCode), d.clientID, d.scope, d.resource, devicePollInterval, ttl.Seconds())
	return err
}

// pendingDevice returns the pending, unexpired request with this (normalized) user code.
func (st *Store) pendingDevice(ctx context.Context, userCode string) (*deviceRow, error) {
	d := &deviceRow{}
	err := st.pg.QueryRow(ctx, `SELECT client_id, scope, resource FROM oauth_device_codes
		WHERE user_code_hash = $1 AND status = 'pending' AND expires_at > now()`, hashToken(userCode)).Scan(&d.clientID, &d.scope, &d.resource)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// decideDevice approves (binding the identity and its organization) or denies a pending
// request. It returns false when there is no pending, unexpired request with the code.
func (st *Store) decideDevice(ctx context.Context, userCode string, allow bool, id *Identity) (bool, error) {
	if id.OrgID == uuid.Nil {
		return false, errors.New("oauth: authorization without organization")
	}
	status := "denied"
	if allow {
		status = "approved"
	}
	raw, err := json.Marshal(id)
	if err != nil {
		return false, err
	}
	tag, err := st.pg.Exec(ctx, `UPDATE oauth_device_codes SET status = $2, org_id = $3, identity = $4
		WHERE user_code_hash = $1 AND status = 'pending' AND expires_at > now()`, hashToken(userCode), status, id.OrgID, raw)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// pollDevice handles one poll of the token endpoint. Approved and denied requests are
// deleted when the client learns the outcome, so a device code works once.
func (st *Store) pollDevice(ctx context.Context, device, clientID string) (*deviceRow, deviceState, error) {
	tx, err := st.pg.Begin(ctx)
	if err != nil {
		return nil, deviceUnknown, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d := &deviceRow{}
	var status string
	var org *uuid.UUID
	var ident []byte
	var interval int
	var valid, tooSoon bool
	err = tx.QueryRow(ctx, `SELECT client_id, scope, resource, status, org_id, identity, interval_seconds, expires_at > now(),
			COALESCE(last_poll_at > now() - make_interval(secs => interval_seconds - 1), false)
		FROM oauth_device_codes WHERE device_code_hash = $1 FOR UPDATE`, hashToken(device)).
		Scan(&d.clientID, &d.scope, &d.resource, &status, &org, &ident, &interval, &valid, &tooSoon)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, deviceUnknown, nil
	}
	if err != nil {
		return nil, deviceUnknown, err
	}
	if d.clientID != clientID {
		return nil, deviceUnknown, nil
	}
	finish := func(state deviceState) (*deviceRow, deviceState, error) {
		if _, err := tx.Exec(ctx, `DELETE FROM oauth_device_codes WHERE device_code_hash = $1`, hashToken(device)); err != nil {
			return nil, deviceUnknown, err
		}
		return d, state, tx.Commit(ctx)
	}
	switch {
	case !valid:
		return finish(deviceExpired)
	case status == "denied":
		return finish(deviceDenied)
	case status == "approved":
		if org == nil || len(ident) == 0 {
			return nil, deviceUnknown, errors.New("oauth: approved device code without identity")
		}
		d.identity = &Identity{}
		if err := json.Unmarshal(ident, d.identity); err != nil {
			return nil, deviceUnknown, err
		}
		d.identity.OrgID = *org
		return finish(deviceApproved)
	case tooSoon:
		_, err := tx.Exec(ctx, `UPDATE oauth_device_codes SET interval_seconds = interval_seconds + 5, last_poll_at = now()
			WHERE device_code_hash = $1`, hashToken(device))
		if err != nil {
			return nil, deviceUnknown, err
		}
		return d, deviceSlowDown, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `UPDATE oauth_device_codes SET last_poll_at = now() WHERE device_code_hash = $1`, hashToken(device)); err != nil {
		return nil, deviceUnknown, err
	}
	return d, devicePending, tx.Commit(ctx)
}
