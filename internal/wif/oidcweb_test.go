package wif_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/wif"
	"github.com/cloudburrow/cloudburrow/internal/wif/oidctest"
)

// TestOIDCWebSignInPieces (#2301): discovery, the scopes asked for, the
// ID token's checks, UserInfo merging, extra attributes' groups and the
// loopback-only rule.
func TestOIDCWebSignInPieces(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	idp, err := oidctest.New(l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	idp.ClientID = "c1"
	idp.Claims = map[string]any{"sub": "u1", "email": "u1@example.test"}
	ctx := context.Background()
	d, err := wif.Discover(ctx, idp.URL)
	if err != nil {
		t.Fatal(err)
	}
	// profile is not in scopes_supported; additional scopes are added once.
	if got := d.Scopes([]string{"groups", "email"}); got != "openid email groups" {
		t.Errorf("scopes = %q", got)
	}
	set, err := d.Keys(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok := idp.IDToken("n1")
	if _, err := wif.VerifyIDToken(tok, idp.URL, "c1", "n1", set, now); err != nil {
		t.Errorf("a good token: %v", err)
	}
	if _, err := wif.VerifyIDToken(tok, idp.URL, "c1", "n2", set, now); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Errorf("another nonce: %v", err)
	}
	if _, err := wif.VerifyIDToken(tok, idp.URL, "c2", "n1", set, now); err == nil || !strings.Contains(err.Error(), "audience") {
		t.Errorf("another client: %v", err)
	}
	if _, err := wif.VerifyIDToken(tok, "http://elsewhere", "c1", "n1", set, now); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Errorf("another issuer: %v", err)
	}
	m, err := wif.MergeUserInfo(map[string]any{"sub": "u1", "a": "id", "b": "id"}, map[string]any{"sub": "u1", "a": "ui"})
	if err != nil || m["a"] != "ui" || m["b"] != "id" {
		t.Errorf("merge = %v %v", m, err)
	}
	if _, err := wif.MergeUserInfo(map[string]any{"sub": "u1"}, map[string]any{"sub": "u2"}); err == nil {
		t.Error("a UserInfo of another sub merged")
	}
	idp.GraphClientID, idp.GraphClientSecret = "g", "s"
	idp.Groups = []oidctest.Group{{ID: "1", Mail: "a@x", DisplayName: "A"}, {ID: "2", DisplayName: "B"}}
	x := wif.ExtraAttributes{IssuerURI: idp.URL, ClientID: "g", ClientSecret: "s", AttributesType: wif.AzureADGroupsMail}
	if g, err := x.Groups(ctx, "oid"); err != nil || strings.Join(g, ",") != "a@x" {
		t.Errorf("mail groups = %v %v", g, err)
	}
	x.AttributesType = wif.AzureADGroupsDisplayName
	if g, err := x.Groups(ctx, "oid"); err != nil || strings.Join(g, ",") != "A,B" {
		t.Errorf("display name groups = %v %v", g, err)
	}
	x.AttributesType = wif.AzureADGroupsID
	x.Filter = `"displayName:b"`
	if g, err := x.Groups(ctx, "oid"); err != nil || strings.Join(g, ",") != "2" {
		t.Errorf("filtered id groups = %v %v", g, err)
	}
	idp.Overflow = true
	if _, err := x.Groups(ctx, "oid"); err == nil || !strings.Contains(err.Error(), "999") {
		t.Errorf("over 999 groups: %v", err)
	}
	if _, err := x.Groups(ctx, ""); err == nil {
		t.Error("groups without an object ID")
	}
	if _, err := wif.Discover(ctx, "https://idp.example.test"); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Errorf("a remote issuer: %v", err)
	}
}
