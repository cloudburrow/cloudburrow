// Package browsersession is an instance's browser sign-in (#3399, #3392):
// the one session that stands for "the user's browser", as a browser signed
// in to accounts.google.com does on Google.
//
// A browser is signed in only by a one-time link minted with the instance's
// admin token (`cloudburrow signin`, `cloudburrow console`, `up`'s own
// output, or POST /admin/oauth/signin and /admin/console/signin). Opening
// the link redeems its code for a session id, which the serving endpoint
// sets as an HttpOnly cookie. Google Auth Platform's consent screen
// (internal/authplatform) and the console (internal/console) both accept a
// session from this one store, so one sign-in serves both, as one Google
// sign-in does. Sessions are held in memory and end with the `up` that
// issued them.
package browsersession

import (
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Param is the query parameter that carries a one-time sign-in code.
const Param = "cloudburrow_signin"

// Lifetimes: a link must be opened within LinkTTL, and a browser stays
// signed in for SessionTTL (or until `up` ends).
const (
	LinkTTL    = 5 * time.Minute
	SessionTTL = 12 * time.Hour
)

// CookieName is the session cookie's name for instance: cookies are scoped
// to a host, not a port, so each instance on the machine has its own.
func CookieName(instance string) string {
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

// Store holds one instance's sign-in links and sessions. The zero value is
// not usable; use New.
type Store struct {
	instance string
	now      func() time.Time

	mu       sync.Mutex
	links    map[string]time.Time // one-time codes, by code
	sessions map[string]time.Time // signed-in browsers, by session id
}

// New is the store of instance's sessions.
func New(instance string) *Store { return NewWithClock(instance, time.Now) }

// NewWithClock is New reading the time from now, for tests that let links
// and sessions expire.
func NewWithClock(instance string, now func() time.Time) *Store {
	return &Store{instance: instance, now: now, links: map[string]time.Time{}, sessions: map[string]time.Time{}}
}

// Instance is the instance's name, which sign-in pages name in the command
// they show.
func (s *Store) Instance() string { return s.instance }

// Cookie is the session cookie's name.
func (s *Store) Cookie() string { return CookieName(s.instance) }

// Mint makes a one-time sign-in code, good for LinkTTL. Only the holder of
// the instance's admin token may cause one to be minted.
func (s *Store) Mint() string {
	code := random(43)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, exp := range s.links {
		if now.After(exp) {
			delete(s.links, k)
		}
	}
	s.links[code] = now.Add(LinkTTL)
	return code
}

// Redeem uses code up, once, and answers a new session id, or "" when the
// code is unknown, used or expired.
func (s *Store) Redeem(code string) string {
	if code == "" {
		return ""
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.links[code]
	delete(s.links, code)
	if !ok || now.After(exp) {
		return ""
	}
	for k, x := range s.sessions {
		if now.After(x) {
			delete(s.sessions, k)
		}
	}
	sid := random(43)
	s.sessions[sid] = now.Add(SessionTTL)
	return sid
}

// SetCookie sets sid's cookie on w, for the paths under path.
func (s *Store) SetCookie(w http.ResponseWriter, sid, path string) {
	http.SetCookie(w, &http.Cookie{Name: s.Cookie(), Value: sid, Path: path, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(SessionTTL.Seconds())})
}

// Session is r's live session id, or "". Every cookie of the session's name
// is tried: a browser may hold one per path (the consent screen's and the
// console's), and one of them may be from an `up` that has ended.
func (s *Store) Session(r *http.Request) string {
	name := s.Cookie()
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range r.Cookies() {
		if c.Name != name || c.Value == "" {
			continue
		}
		exp, ok := s.sessions[c.Value]
		if !ok {
			continue
		}
		if now.After(exp) {
			delete(s.sessions, c.Value)
			continue
		}
		return c.Value
	}
	return ""
}

const alnum = "abcdefghijklmnopqrstuvwxyz0123456789"

// random is n characters of alnum from crypto/rand (rejection sampling, so
// every character is equally likely).
func random(n int) string {
	out := make([]byte, 0, n)
	buf := make([]byte, n*2)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			panic("browsersession: crypto/rand failed: " + err.Error())
		}
		for _, b := range buf {
			if int(b) < 256-256%len(alnum) {
				out = append(out, alnum[int(b)%len(alnum)])
				if len(out) == n {
					break
				}
			}
		}
	}
	return string(out)
}
