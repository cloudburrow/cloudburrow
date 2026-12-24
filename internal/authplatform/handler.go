package authplatform

import (
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Paths the metadata server serves this package's endpoints at: Google's
// authorization endpoint's (accounts.google.com/o/oauth2/v2/auth, and the
// older /o/oauth2/auth) and the revocation endpoint's
// (oauth2.googleapis.com/revoke). The token endpoint is the metadata
// server's /token, which hands this package the requests of its clients.
const (
	AuthorizePath   = "/o/oauth2/v2/auth"
	AuthorizePathV1 = "/o/oauth2/auth"
	RevokePath      = "/revoke"
)

// Endpoints serves the authorization and revocation endpoints over a
// Store, signing the instance's user in.
//
// Consent is the user's (#3399). Google shows its consent screen to the
// user signed in to accounts.google.com in their browser, and only that
// browser's Allow issues a code. Here, the browser proves it is the user's
// with a sign-in session: an HttpOnly cookie that only a one-time sign-in
// link sets, and only `cloudburrow signin` (or a caller holding the
// instance's admin token, which lives in the state directory with the
// instance's credentials) can mint that link. The consent screen is shown
// only to a signed-in browser, its Allow must come back from that same
// session as a browser's own form submission (Origin and fetch metadata
// naming this page), and its per-request token is bound to the session. A
// process that merely reaches the port, a pod, another local account or a
// web page gets the sign-in page and no code.
type Endpoints struct {
	Store *Store
	// User is the account a local sign-in is: the instance's user.
	User string
	// Instance is the instance's name, which the sign-in page's
	// `cloudburrow signin` command names.
	Instance string
	// LocalRedirect maps the URL the browser is sent back to onto this
	// machine, for a redirect URI that names a Google endpoint (IAP's
	// https://iap.googleapis.com/v1/oauth/clientIds/C:handleRedirect,
	// #2160), so the browser never leaves it; nil keeps every URL.
	LocalRedirect func(string) string

	mu       sync.Mutex
	pending  map[string]pendingAuth
	signins  map[string]time.Time // one-time sign-in codes, by code
	sessions map[string]time.Time // signed-in browsers, by session id
}

type pendingAuth struct {
	req     *AuthRequest
	session string
	expires time.Time
}

// SignInParam is the authorization endpoint's query parameter that carries
// a one-time sign-in code (the metadata server routes only the endpoint's
// own paths here).
const SignInParam = "cloudburrow_signin"

// Sign-in lifetimes: a link must be opened within SignInLinkTTL, and a
// browser stays signed in for SessionTTL (Google's own sessions last far
// longer; this one ends with the `up` that issued it too).
const (
	SignInLinkTTL = 5 * time.Minute
	SessionTTL    = 12 * time.Hour
)

// SessionCookie is the name of the sign-in session cookie for instance:
// cookies are scoped to a host, not a port, so each instance has its own.
func SessionCookie(instance string) string {
	var b strings.Builder
	for _, r := range instance {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "CLOUDBURROW_SID"
	}
	return "CLOUDBURROW_SID_" + b.String()
}

// cookiePath scopes the session cookie to the authorization endpoint's
// paths (AuthorizePath and AuthorizePathV1).
const cookiePath = "/o/oauth2/"

// SignInPath mints a one-time sign-in link and answers its path and query
// on this endpoint (AuthorizePath?cloudburrow_signin=CODE). Opened in a
// browser within SignInLinkTTL, it signs that browser in. Only the
// instance's own CLI and admin API call it.
func (e *Endpoints) SignInPath() string {
	code := randomString(alnum, 43)
	now := time.Now()
	e.mu.Lock()
	if e.signins == nil {
		e.signins = map[string]time.Time{}
	}
	for k, exp := range e.signins {
		if now.After(exp) {
			delete(e.signins, k)
		}
	}
	e.signins[code] = now.Add(SignInLinkTTL)
	e.mu.Unlock()
	return AuthorizePath + "?" + url.Values{SignInParam: {code}}.Encode()
}

// session is the request's live sign-in session id, or "".
func (e *Endpoints) session(r *http.Request) string {
	c, err := r.Cookie(SessionCookie(e.Instance))
	if err != nil || c.Value == "" {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	exp, ok := e.sessions[c.Value]
	if !ok || time.Now().After(exp) {
		delete(e.sessions, c.Value)
		return ""
	}
	return c.Value
}

// signIn redeems a one-time sign-in code: a new session and its cookie.
func (e *Endpoints) signIn(w http.ResponseWriter, code string) bool {
	now := time.Now()
	e.mu.Lock()
	exp, ok := e.signins[code]
	delete(e.signins, code)
	if !ok || now.After(exp) {
		e.mu.Unlock()
		return false
	}
	sid := randomString(alnum, 43)
	if e.sessions == nil {
		e.sessions = map[string]time.Time{}
	}
	for k, x := range e.sessions {
		if now.After(x) {
			delete(e.sessions, k)
		}
	}
	e.sessions[sid] = now.Add(SessionTTL)
	e.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: SessionCookie(e.Instance), Value: sid, Path: cookiePath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(SessionTTL.Seconds())})
	return true
}

// browserSubmission is why a POST is not the consent page's own form
// submitted by a browser, or "". A browser sends Origin with every form
// POST, and fetch metadata where it supports it; script cannot set either.
func browserSubmission(r *http.Request) string {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return "the request carries no Origin"
	}
	if !strings.EqualFold(origin, "http://"+r.Host) && !strings.EqualFold(origin, "https://"+r.Host) {
		return "the request came from another origin"
	}
	if v := r.Header.Get("Sec-Fetch-Site"); v != "" && v != "same-origin" {
		return "the request came from another site"
	}
	if v := r.Header.Get("Sec-Fetch-Mode"); v != "" && v != "navigate" {
		return "the request is not a navigation"
	}
	if v := r.Header.Get("Sec-Fetch-Dest"); v != "" && v != "document" {
		return "the request is not a page's"
	}
	return ""
}

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="3">{{end}}
<title>{{if .Err}}Error{{else if .SignIn}}Sign in{{else if .SignedIn}}Signed in{{else}}Sign in to {{.App}}{{end}} - CloudBurrow</title>
<style>
body{font-family:system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;margin:0;background:#f1f3f4;color:#202124}
main{max-width:30rem;margin:3rem auto;background:#fff;border:1px solid #dadce0;border-radius:8px;padding:2rem}
h1{font-size:1.5rem;font-weight:400;margin:0 0 1rem}
p,li{line-height:1.5}
.err{color:#a50e0e}
.actions{display:flex;gap:1rem;justify-content:flex-end;margin-top:2rem}
button{font:inherit;padding:.5rem 1.5rem;border-radius:4px;border:1px solid #dadce0;background:#fff;color:#1a73e8;cursor:pointer}
button.primary{background:#1a73e8;color:#fff;border-color:#1a73e8}
button:focus-visible{outline:3px solid #174ea6;outline-offset:2px}
.mono{font-family:ui-monospace,monospace;word-break:break-all}
code{font-family:ui-monospace,monospace;background:#f1f3f4;padding:.125rem .25rem;border-radius:4px}
</style></head><body><main>
{{if .Err}}<h1>Access blocked: {{.App}}</h1>
<p class="err" id="oauth-error"><strong>Error {{.Code}}: {{.OAuth}}</strong></p><p>{{.Err}}</p>
{{else if .SignIn}}<h1 id="oauth-signin">Sign in</h1>
<p>to continue to <strong>{{.App}}</strong></p>
<p>This browser is not signed in to the CloudBurrow instance{{if .Instance}} <strong>{{.Instance}}</strong>{{end}}. To sign in as its user, run this in a terminal:</p>
<p><code id="oauth-signin-command">cloudburrow signin{{if .Instance}} --name {{.Instance}}{{end}}</code></p>
<p>It opens a sign-in link in your browser. This page then continues by itself.</p>
{{else if .SignedIn}}<h1 id="oauth-signed-in">Signed in</h1>
<p>This browser is signed in to the CloudBurrow instance{{if .Instance}} <strong>{{.Instance}}</strong>{{end}} as <strong>{{.User}}</strong>. Go back to the app's tab to continue.</p>
{{else}}<h1 id="oauth-title">{{.App}} wants to access your account</h1>
<p>Signed in as <strong id="oauth-user">{{.User}}</strong>, the user of this CloudBurrow instance.</p>
<p>This will allow {{.App}} to:</p><ul id="oauth-scopes">{{range .Scopes}}<li class="mono">{{.}}</li>{{end}}</ul>
<p>Support: {{.Support}}{{if .Privacy}} · <a href="{{.Privacy}}">Privacy Policy</a>{{end}}{{if .Terms}} · <a href="{{.Terms}}">Terms of Service</a>{{end}}</p>
<form method="post" action="{{.Action}}"><input type="hidden" name="nonce" value="{{.Nonce}}">
<div class="actions"><button type="submit" name="decision" value="deny" id="oauth-cancel">Cancel</button>
<button type="submit" name="decision" value="allow" class="primary" id="oauth-allow">Allow</button></div></form>
{{end}}</main></body></html>`))

type pageData struct {
	App, User, Support, Privacy, Terms, Action, Nonce, Instance string
	Scopes                                                      []string
	Err, OAuth                                                  string
	Code                                                        int
	SignIn, SignedIn, Refresh                                   bool
}

func (e *Endpoints) page(w http.ResponseWriter, code int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	// same-origin, not no-referrer: under no-referrer Chrome sends the
	// form's POST with Origin: null, which the Origin check refuses.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.WriteHeader(code)
	_ = consentPage.Execute(w, d)
}

// ServeHTTP is the authorization endpoint (GET: the consent screen, or the
// sign-in page to a browser not signed in; POST: the consent screen's Allow
// or Cancel) and the revocation endpoint.
func (e *Endpoints) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == RevokePath {
		e.revoke(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if code := r.URL.Query().Get(SignInParam); code != "" {
			if !e.signIn(w, code) {
				e.page(w, http.StatusBadRequest, pageData{App: "CloudBurrow", Err: "This sign-in link has expired or was already used. Run `cloudburrow signin` again.",
					OAuth: "invalid_request", Code: 400})
				return
			}
			e.page(w, http.StatusOK, pageData{SignedIn: true, User: e.User, Instance: e.Instance})
			return
		}
		a, err := e.Store.CheckAuthorization(r.URL.Query(), e.User)
		if err != nil {
			ae, ok := err.(*Error)
			if !ok {
				ae = errorf(500, "server_error", "%v", err)
			}
			e.page(w, ae.Code, pageData{App: "this app", Err: ae.Detail, OAuth: ae.OAuth, Code: ae.Code})
			return
		}
		sid := e.session(r)
		if sid == "" {
			// Google's sign-in page, before its consent screen: nothing
			// here can be submitted, and it reloads until the browser is
			// signed in.
			e.page(w, http.StatusOK, pageData{SignIn: true, Refresh: true, App: a.Brand.AppName, Instance: e.Instance})
			return
		}
		nonce := randomString(alnum, 32)
		e.mu.Lock()
		if e.pending == nil {
			e.pending = map[string]pendingAuth{}
		}
		for k, p := range e.pending {
			if time.Now().After(p.expires) {
				delete(e.pending, k)
			}
		}
		e.pending[nonce] = pendingAuth{req: a, session: sid, expires: time.Now().Add(10 * time.Minute)}
		e.mu.Unlock()
		e.page(w, http.StatusOK, pageData{App: a.Brand.AppName, User: e.User, Support: a.Brand.SupportEmail,
			Privacy: a.Brand.PrivacyPolicy, Terms: a.Brand.TermsOfService, Action: r.URL.Path, Nonce: nonce,
			Scopes: strings.Fields(a.Scope)})
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			http.Error(w, "malformed form", http.StatusBadRequest)
			return
		}
		// Only the signed-in browser's own submission of the consent
		// screen it was shown decides; anything else is refused before the
		// request is looked at, and leaves it pending.
		why := browserSubmission(r)
		sid := e.session(r)
		if why == "" && sid == "" {
			why = "the browser is not signed in"
		}
		nonce := r.PostForm.Get("nonce")
		e.mu.Lock()
		p, ok := e.pending[nonce]
		if ok && why == "" && p.session != sid {
			why = "the consent screen was shown to another session"
		}
		if why == "" {
			delete(e.pending, nonce)
		}
		e.mu.Unlock()
		if why != "" {
			e.page(w, http.StatusForbidden, pageData{App: "this app", Err: "Consent can only be given on the consent screen, in a browser signed in to this instance (" + why + ").",
				OAuth: "access_denied", Code: 403})
			return
		}
		if !ok || time.Now().After(p.expires) {
			e.page(w, http.StatusBadRequest, pageData{App: "this app", Err: "The sign-in request expired. Start again from the app.", OAuth: "invalid_request", Code: 400})
			return
		}
		to := Deny(p.req)
		if r.PostForm.Get("decision") == "allow" {
			to = e.Store.Approve(p.req, e.User)
		}
		if e.LocalRedirect != nil {
			to = e.LocalRedirect(to)
		}
		http.Redirect(w, r, to, http.StatusFound)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (e *Endpoints) revoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !e.Store.Revoke(r.Form.Get("token")) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_token", "error_description": "Token expired or revoked"})
		return
	}
	_, _ = w.Write([]byte("{}"))
}
