package oauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// AdminTokenSignIn is the SignIn of single-tenant deployments, whose web app signs in with
// SANCHO_ADMIN_TOKEN: the authorization endpoint asks for the same token, then remembers
// the browser for a few minutes in a cookie signed with a key derived from the token
// (rotating the token invalidates it). The operator authorizes clients in the default
// organization; clients that send the admin token as a static bearer can pick another one
// with X-Sancho-Org.
type AdminTokenSignIn struct {
	Token string
	// Origin is the public origin (the issuer); POSTs with another Origin are rejected.
	Origin string
	// TTL of the sign-in cookie; 0 means 15 minutes.
	TTL time.Duration
}

const adminCookie = "sancho_oauth_admin"

func (a *AdminTokenSignIn) secure() bool { return strings.HasPrefix(a.Origin, "https://") }

func (a *AdminTokenSignIn) cookieName() string {
	if a.secure() {
		return "__Host-" + adminCookie
	}
	return adminCookie
}

func (a *AdminTokenSignIn) ttl() time.Duration {
	if a.TTL > 0 {
		return a.TTL
	}
	return 15 * time.Minute
}

func (a *AdminTokenSignIn) sign(exp string) string {
	key := sha256.Sum256([]byte("sancho-oauth-admin-signin\x00" + a.Token))
	m := hmac.New(sha256.New, key[:])
	m.Write([]byte(exp))
	return hex.EncodeToString(m.Sum(nil))
}

func (a *AdminTokenSignIn) CurrentUser(r *http.Request) (*account.Principal, error) {
	c, err := r.Cookie(a.cookieName())
	if err != nil || a.Token == "" {
		return nil, nil
	}
	exp, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(a.sign(exp))) {
		return nil, nil
	}
	n, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || time.Now().Unix() > n {
		return nil, nil
	}
	return &account.Principal{OrgID: account.DefaultOrgID, Role: account.RoleOwner, Operator: true}, nil
}

func (a *AdminTokenSignIn) StartSignIn(w http.ResponseWriter, r *http.Request, returnTo string) {
	http.Redirect(w, r, "/oauth/login?return_to="+url.QueryEscape(returnTo), http.StatusSeeOther)
}

func safeReturn(p string) string {
	if strings.ContainsAny(p, "\\\r\n") {
		return "/"
	}
	if strings.HasPrefix(p, "/oauth/authorize?") || p == DevicePath || strings.HasPrefix(p, DevicePath+"?") {
		return p
	}
	return "/"
}

func (a *AdminTokenSignIn) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/oauth/login", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			a.render(w, http.StatusOK, safeReturn(r.URL.Query().Get("return_to")), "")
		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			if err := r.ParseForm(); err != nil {
				a.render(w, http.StatusBadRequest, "/", "Invalid form.")
				return
			}
			ret := safeReturn(r.PostForm.Get("return_to"))
			if o := r.Header.Get("Origin"); o != "" && o != a.Origin {
				a.render(w, http.StatusForbidden, ret, "Cross-origin request rejected.")
				return
			}
			if a.Token == "" || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(a.Token)) != 1 {
				time.Sleep(500 * time.Millisecond) // slow down guessing
				a.render(w, http.StatusUnauthorized, ret, "Wrong admin token.")
				return
			}
			exp := strconv.FormatInt(time.Now().Add(a.ttl()).Unix(), 10)
			http.SetCookie(w, &http.Cookie{Name: a.cookieName(), Value: exp + "." + a.sign(exp), Path: "/",
				MaxAge: int(a.ttl().Seconds()), HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode})
			http.Redirect(w, r, ret, http.StatusSeeOther)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

func (a *AdminTokenSignIn) render(w http.ResponseWriter, status int, returnTo, msg string) {
	pageHeaders(w)
	w.WriteHeader(status)
	_ = loginTmpl.Execute(w, map[string]string{"ReturnTo": returnTo, "Error": msg})
}

var loginTmpl = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Sign in to Sancho</title><style>` + PageStyle + `</style></head>
<body><main><h1>Sign in to Sancho</h1>
<p class="muted">An application wants to connect to this Sancho deployment. Sign in with the admin token, as in the web app.</p>
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
<form method="post" action="/oauth/login">
<input type="hidden" name="return_to" value="{{.ReturnTo}}">
<input type="password" name="token" placeholder="Admin token" autocomplete="current-password" required autofocus>
<div class="row"><button type="submit" class="primary">Continue</button></div>
</form></main></body></html>`))
