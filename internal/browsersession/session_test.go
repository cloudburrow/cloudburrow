package browsersession

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestLinksAreOneTimeAndSessionsExpire (#3392): a minted code redeems once,
// within LinkTTL; a session is found from any cookie of its name, never from
// a value the store did not issue, and not after SessionTTL.
func TestLinksAreOneTimeAndSessionsExpire(t *testing.T) {
	var skew time.Duration
	st := NewWithClock("demo", func() time.Time { return time.Now().Add(skew) })
	if st.Redeem("") != "" || st.Redeem("guessed") != "" {
		t.Fatal("a code the store never minted redeemed")
	}
	code := st.Mint()
	sid := st.Redeem(code)
	if sid == "" || len(sid) < 40 {
		t.Fatalf("Redeem = %q", sid)
	}
	if st.Redeem(code) != "" {
		t.Fatal("a code redeemed twice")
	}
	late := st.Mint()
	skew = LinkTTL + time.Second
	if st.Redeem(late) != "" {
		t.Fatal("an expired code redeemed")
	}
	skew = 0

	req := func(cookies ...*http.Cookie) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		return r
	}
	name := CookieName("demo")
	if st.Session(req()) != "" || st.Session(req(&http.Cookie{Name: name, Value: "forged"})) != "" {
		t.Fatal("a session without a cookie the store issued")
	}
	if st.Session(req(&http.Cookie{Name: CookieName("other"), Value: sid})) != "" {
		t.Fatal("another instance's cookie name was accepted")
	}
	// A stale cookie of the same name (an earlier up's) first, then the live one.
	if got := st.Session(req(&http.Cookie{Name: name, Value: "stale"}, &http.Cookie{Name: name, Value: sid})); got != sid {
		t.Fatalf("Session = %q, want the live one", got)
	}
	w := httptest.NewRecorder()
	st.SetCookie(w, sid, "/")
	c := w.Result().Cookies()[0]
	if c.Name != name || c.Value != sid || !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie %+v", c)
	}
	skew = SessionTTL + time.Second
	if st.Session(req(&http.Cookie{Name: name, Value: sid})) != "" {
		t.Fatal("an expired session is still signed in")
	}
	if CookieName("a;b=c") != "CLOUDBURROW_SID_abc" || CookieName("") != "CLOUDBURROW_SID" {
		t.Errorf("cookie names %q %q", CookieName("a;b=c"), CookieName(""))
	}
}
