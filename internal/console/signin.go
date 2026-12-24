package console

// The console's sign-in (#3392). Google's console is served only to a
// browser signed in to the user's Google account; every page and every call
// it makes carries that session. Here the console is served only to a
// browser signed in to the instance, with the instance's one browser session
// (internal/browsersession, which Google Auth Platform's consent screen
// shares, #3399): a one-time link that only the holder of the instance's
// admin token can mint (`up`'s output, `cloudburrow console`, POST
// /admin/console/signin) sets it as an HttpOnly cookie.
//
// Without the session:
//   - a page of the console is a sign-in page naming the command, with
//     nothing to submit, which reloads until the browser is signed in;
//   - every /api/ call, including those that answer credential material (a
//     secret's payload, a service account key, an API key's string, a
//     Redis AUTH string, an HMAC secret, a Firestore user's password) and
//     the terminal, is 401 with X-CloudBurrow-Signin: required, which the
//     page answers by reloading onto the sign-in page.
//
// Only the page's static assets (scripts, styles, icons), which hold
// nothing of the instance, are served without it.

import (
	"html/template"
	"net/http"
	"net/url"

	"github.com/cloudburrow/cloudburrow/internal/browsersession"
)

// SignInHeader marks a 401 that means "this browser is not signed in to the
// console", so the page reloads onto the sign-in page rather than showing
// an error.
const SignInHeader = "X-CloudBurrow-Signin"

// SetSignIn makes the console need st's browser session (#3392). Without
// it, as in tests that drive the handler directly, nothing is asked.
func (s *Server) SetSignIn(st *browsersession.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signin = st
}

func (s *Server) signInStore() *browsersession.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signin
}

// SignInURL mints a one-time link that signs a browser in to this console,
// or "" before Start or when the console needs no sign-in. Only `up` and the
// admin API, which holds the admin token, call it.
func (s *Server) SignInURL() string {
	st, base := s.signInStore(), s.URL()
	if st == nil || base == "" {
		return ""
	}
	return base + "/?" + url.Values{browsersession.Param: {st.Mint()}}.Encode()
}

// signedIn serves next only to a browser signed in to the instance.
func (s *Server) signedIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := s.signInStore()
		if st == nil {
			next.ServeHTTP(w, r)
			return
		}
		api := len(r.URL.Path) >= 5 && r.URL.Path[:5] == "/api/"
		// A sign-in link: its code is used up whatever happens, and the
		// browser is sent on to the same page without it, so the code is
		// not left in the address bar or the history.
		if q := r.URL.Query(); !api && r.Method == http.MethodGet && q.Has(browsersession.Param) {
			sid := st.Redeem(q.Get(browsersession.Param))
			if sid == "" {
				signInPage(w, http.StatusBadRequest, st.Instance(), "This sign-in link has expired or was already used.")
				return
			}
			st.SetCookie(w, sid, "/")
			q.Del(browsersession.Param)
			to := r.URL.Path
			if enc := q.Encode(); enc != "" {
				to += "?" + enc
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		if st.Session(r) != "" {
			next.ServeHTTP(w, r)
			return
		}
		switch {
		case api:
			w.Header().Set(SignInHeader, "required")
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "This browser is not signed in to the console. Run `" + signInCommand(st.Instance()) + "` to sign in.",
			})
		case isAsset(r.URL.Path):
			next.ServeHTTP(w, r)
		default:
			signInPage(w, http.StatusOK, st.Instance(), "")
		}
	})
}

func signInCommand(instance string) string {
	if instance == "" {
		return "cloudburrow console"
	}
	return "cloudburrow console --name " + instance
}

var signInTmpl = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
{{if not .Err}}<meta http-equiv="refresh" content="3">{{end}}
<title>Sign in - CloudBurrow console</title>
<link rel="icon" href="/icon.svg" type="image/svg+xml">
<style>
body{font-family:system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;margin:0;background:#f0f4f9;color:#1f1f1f}
main{max-width:28rem;margin:4rem auto;background:#fff;border-radius:28px;padding:2.25rem}
h1{font-size:2.25rem;font-weight:400;margin:.5rem 0 .75rem}
p{line-height:1.5}
.err{color:#b3261e}
code{font-family:ui-monospace,monospace;background:#f1f3f4;padding:.125rem .25rem;border-radius:4px;word-break:break-all}
.badge{display:inline-block;font-size:.75rem;font-weight:500;letter-spacing:.05em;border:1px solid #747775;border-radius:4px;padding:0 .375rem}
</style></head><body><main>
<span class="badge">LOCAL</span>
<h1 id="console-signin">Sign in</h1>
<p>to continue to the CloudBurrow console</p>
{{if .Err}}<p class="err" id="console-signin-error">{{.Err}}</p>{{end}}
<p>This browser is not signed in to the CloudBurrow instance{{if .Instance}} <strong>{{.Instance}}</strong>{{end}}. To sign in as its user, run this in a terminal:</p>
<p><code id="console-signin-command">{{.Command}}</code></p>
<p>It opens a one-time sign-in link in your browser.{{if not .Err}} This page then continues by itself.{{end}}</p>
</main></body></html>`))

func signInPage(w http.ResponseWriter, code int, instance, errText string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.WriteHeader(code)
	_ = signInTmpl.Execute(w, struct{ Instance, Command, Err string }{instance, signInCommand(instance), errText})
}
