package iamcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestCredentialCheck (#3386): the host answers whether it issued a bearer
// credential, and the client fails closed on anything else.
func TestCredentialCheck(t *testing.T) {
	h := httptest.NewServer(CredentialHandler(func(tok string) bool { return tok == "good" }))
	t.Cleanup(h.Close)
	c := &Credentials{Base: h.URL}
	ctx := context.Background()
	if !c.Accepts(ctx, "good") {
		t.Error("the host's own credential was refused")
	}
	for _, tok := range []string{"", " ", "bad", "owner"} {
		if c.Accepts(ctx, tok) {
			t.Errorf("Accepts(%q) = true", tok)
		}
	}
	// No host, an unreachable one, one that errs, and a nil check all
	// refuse.
	var none *Credentials
	if none.Accepts(ctx, "good") || (&Credentials{}).Accepts(ctx, "good") {
		t.Error("no host accepted a credential")
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	if (&Credentials{Base: dead.URL}).Accepts(ctx, "good") {
		t.Error("an unreachable host accepted a credential")
	}
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"accepted":true}`, http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	if (&Credentials{Base: broken.URL}).Accepts(ctx, "good") {
		t.Error("a failing host's answer was believed")
	}
	nilCheck := httptest.NewServer(CredentialHandler(nil))
	t.Cleanup(nilCheck.Close)
	if (&Credentials{Base: nilCheck.URL}).Accepts(ctx, "good") {
		t.Error("a nil check accepted a credential")
	}
	resp, err := http.Get(h.URL + CredentialPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d; want 405", resp.StatusCode)
	}
}

func TestActAsCheck(t *testing.T) {
	h := httptest.NewServer(ActAsHandler(func(bearer, account string) bool {
		return account != "owner@p.iam.gserviceaccount.com" || bearer == "owner-token"
	}))
	defer h.Close()
	c := &Credentials{Base: h.URL}
	ctx := context.Background()
	for _, tc := range []struct {
		bearer, account string
		want            bool
	}{
		{"", "owner@p.iam.gserviceaccount.com", false},
		{"other", "owner@p.iam.gserviceaccount.com", false},
		{"owner-token", "owner@p.iam.gserviceaccount.com", true},
		{"", "worker@p.iam.gserviceaccount.com", true},
	} {
		if got := c.MayActAs(ctx, tc.bearer, tc.account); got != tc.want {
			t.Errorf("MayActAs(%q, %q) = %v; want %v", tc.bearer, tc.account, got, tc.want)
		}
	}
	if (&Credentials{}).MayActAs(ctx, "owner-token", "worker@p.iam.gserviceaccount.com") {
		t.Error("no host allowed an account")
	}
	closed := httptest.NewServer(ActAsHandler(nil))
	defer closed.Close()
	if (&Credentials{Base: closed.URL}).MayActAs(ctx, "owner-token", "worker@p.iam.gserviceaccount.com") {
		t.Error("a nil check allowed an account")
	}
}
