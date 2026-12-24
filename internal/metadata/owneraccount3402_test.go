package metadata

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #3402: a service account with the owner account's ID, which an earlier
// release let a user create (in the instance's project its email is the
// instance's own), must never be minted the owner's rights.

// collidingDirectory is a directory holding such an account, in the
// instance's project ("demo", so its email is the instance's) and in
// another, each with a user-managed key, and an ordinary caller granted
// every permission on both.
type collidingDirectory struct {
	key *rsa.PrivateKey
}

const otherOwnerIDEmail = "cloudburrow-local@other-project.iam.gserviceaccount.com"

func (d *collidingDirectory) owner() string { return ServiceAccountEmail("demo") }

func (d *collidingDirectory) Account(name string) (DirectoryAccount, bool) {
	switch strings.ToLower(name) {
	case d.owner(), "100000000000000000009":
		return DirectoryAccount{Email: d.owner(), UniqueID: "100000000000000000009"}, true
	case otherOwnerIDEmail:
		return DirectoryAccount{Email: otherOwnerIDEmail, UniqueID: "100000000000000000010"}, true
	case callerEmail:
		return DirectoryAccount{Email: callerEmail, UniqueID: "100000000000000000002"}, true
	}
	return DirectoryAccount{}, false
}

func (d *collidingDirectory) Granted(string, string, string) bool { return true }

func (d *collidingDirectory) Signer(string) (*rsa.PrivateKey, string, error) {
	return d.key, "colliding-system-key", nil
}

func (d *collidingDirectory) Key(kid string, _ time.Time) (*rsa.PublicKey, string, bool, bool) {
	switch kid {
	case "colliding-key":
		return &d.key.PublicKey, d.owner(), true, true
	case "other-colliding-key":
		return &d.key.PublicKey, otherOwnerIDEmail, true, true
	}
	return nil, "", false, false
}

func (d *collidingDirectory) PublicCerts(string) ([]PublicCert, bool) { return nil, false }

func collidingCreds(t *testing.T) (*Credentials, *collidingDirectory) {
	t.Helper()
	c, _ := testCreds(t)
	if c.Email != ServiceAccountEmail("demo") {
		t.Fatalf("the instance's account is %s", c.Email)
	}
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	d := &collidingDirectory{key: k}
	c.SetServiceAccounts(d)
	return c, d
}

// noOwnerTokens fails when any live token was minted as the owner's.
func noOwnerTokens(t *testing.T, c *Credentials, what string) {
	t.Helper()
	for _, it := range c.LiveTokens(time.Now()) {
		if it.Owner {
			t.Errorf("%s: a token was minted as the owner's", what)
		}
	}
}

// The metadata server (#3388) mints nothing to a workload whose account
// has the owner's ID: not under its account host, not to its pod, in the
// instance's project or another.
func TestMetadataServerMintsNoOwnerTokenToACollidingAccount3402(t *testing.T) {
	c, _ := collidingCreds(t)
	labels := map[string]string{}
	for _, e := range []string{c.Email, otherOwnerIDEmail} {
		labels[c.AccountHostLabel(e)] = e
	}
	podIP := map[netip.Addr]string{
		netip.MustParseAddr("10.244.0.21"): c.Email,
		netip.MustParseAddr("10.244.0.22"): otherOwnerIDEmail,
	}
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).
		WithAccounts(func(l string) (string, bool) { e, ok := labels[l]; return e, ok }).
		WithPods(func(_ context.Context, _ string, ip netip.Addr) (string, bool) { e, ok := podIP[ip]; return e, ok }))
	for label, email := range labels {
		for _, path := range []string{tokenPath, identityPath} {
			code, body, err := metaGet(t, http.DefaultClient, addr, label+".cloudburrow-run.svc.cluster.local", path)
			if err != nil || code != http.StatusForbidden || strings.Contains(body, "access_token") || strings.Count(body, ".") == 2 {
				t.Errorf("workload host of %s %s = %d %q %v, want 403 and nothing minted", email, path, code, body, err)
			}
		}
	}
	relay := c.NodeRelayToken("cloudburrow-demo")
	for ip, email := range podIP {
		for _, path := range []string{tokenPath, identityPath} {
			code, body, err := metaGet(t, podClient(relay, ip), addr, "metadata.google.internal", path)
			if err != nil || code != http.StatusForbidden || strings.Contains(body, "access_token") || strings.Count(body, ".") == 2 {
				t.Errorf("pod of %s %s = %d %q %v, want 403 and nothing minted", email, path, code, body, err)
			}
		}
	}
	if live := c.LiveTokens(time.Now()); len(live) != 0 {
		t.Errorf("tokens minted to colliding workloads: %v", live)
	}
}

// A token minted for the owner's email by any path but the owner's
// (a workload's, an impersonation of the colliding account, as an earlier
// release would) names nobody: it is not the owner's, not live, and not a
// bearer credential, in the instance's project or another. The owner's
// own tokens stay the owner's.
func TestOnlyOwnerMintedTokensAreTheOwners3402(t *testing.T) {
	c, _ := collidingCreds(t)
	now := time.Now()
	for _, email := range []string{c.Email, strings.ToUpper(c.Email), otherOwnerIDEmail} {
		tok := c.MintAccessTokenFor(email, time.Hour)
		if got, ok := c.TokenAccount(tok, now); ok {
			t.Errorf("a non-owner token for %s names %q", email, got)
		}
		if got, ok := c.BearerAccount(tok, now); ok {
			t.Errorf("BearerAccount(non-owner token for %s) = %q", email, got)
		}
		if c.TokenOwner(tok, now) || c.BearerOwner(tok, now) {
			t.Errorf("a non-owner token for %s is the owner's", email)
		}
		scoped := c.MintAccessTokenScoped(email, []string{"https://www.googleapis.com/auth/cloud-platform"}, time.Hour)
		if _, ok := c.TokenAccount(scoped, now); ok || c.TokenOwner(scoped, now) {
			t.Errorf("a scoped non-owner token for %s names someone", email)
		}
	}
	owner := c.MintOwnerAccessToken(time.Hour)
	if got, ok := c.TokenAccount(owner, now); !ok || got != c.Email || !c.TokenOwner(owner, now) || !c.BearerOwner(owner, now) {
		t.Errorf("the owner's token = %q %v, owner %v", got, ok, c.TokenOwner(owner, now))
	}
	// An ordinary account's token is never the owner's.
	if c.TokenOwner(c.MintAccessTokenFor(callerEmail, time.Hour), now) {
		t.Error("an ordinary account's token is the owner's")
	}
}

// The token endpoint: an assertion signed with a colliding account's key
// is refused, as a self-signed JWT of it is; the ADC fixture's assertion
// and gcloud-setup's refresh token are still the owner's.
func TestTokenEndpointMintsTheOwnerOnlyForTheInstance3402(t *testing.T) {
	c, d := collidingCreds(t)
	srv := serve(t, c)
	now := time.Now()
	exchange := func(form url.Values) (int, map[string]any) {
		t.Helper()
		resp, err := http.PostForm(srv.URL+"/token", form)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	for kid, email := range map[string]string{"colliding-key": c.Email, "other-colliding-key": otherOwnerIDEmail} {
		claims := map[string]any{"iss": email, "sub": email, "aud": srv.URL + "/token", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "scope": "x"}
		assertion, err := signWith(d.key, map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid}, claims)
		if err != nil {
			t.Fatal(err)
		}
		if code, out := exchange(url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}); code != 400 || out["error"] != "invalid_grant" {
			t.Errorf("%s key's assertion = %d %v, want invalid_grant", email, code, out)
		}
		if got, ok := c.BearerAccount(assertion, now); ok || c.BearerOwner(assertion, now) {
			t.Errorf("%s key's self-signed JWT = %q, accepted", email, got)
		}
	}
	noOwnerTokens(t, c, "colliding keys")

	own, err := c.sign(map[string]any{"alg": "RS256", "typ": "JWT"}, map[string]any{"iss": c.Email, "exp": now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if !c.BearerOwner(own, now) {
		t.Error("the fixture's self-signed JWT is not the owner's")
	}
	for name, form := range map[string]url.Values{
		"fixture assertion": {"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {own}},
		"gcloud refresh":    {"grant_type": {"refresh_token"}, "refresh_token": {c.GcloudRefreshToken()}},
	} {
		code, out := exchange(form)
		tok, _ := out["access_token"].(string)
		if code != 200 || !c.TokenOwner(tok, time.Now()) {
			t.Errorf("%s = %d, owner %v; want the owner's token", name, code, c.TokenOwner(tok, time.Now()))
		}
	}
}

// IAM Credentials: a caller holding every permission cannot impersonate a
// colliding account, and a token minted for the owner's email other than
// as the owner's cannot reach the instance's own account ("-" or its
// email). The owner's own token still can.
func TestIAMCredentialsNeverMintsTheOwnerForACollidingAccount3402(t *testing.T) {
	c, _ := collidingCreds(t)
	srv := serve(t, c)
	scope := map[string]any{"scope": []string{"https://www.googleapis.com/auth/cloud-platform"}, "audience": "https://x.example", "payload": `{"a":1}`}
	caller := c.MintAccessTokenFor(callerEmail, time.Hour)
	for _, verb := range []string{"generateAccessToken", "generateIdToken", "signJwt", "signBlob"} {
		if code, out := callIAM(t, srv.URL, otherOwnerIDEmail, verb, caller, scope); code != http.StatusForbidden {
			t.Errorf("%s of %s by a granted caller = %d %v, want 403", verb, otherOwnerIDEmail, code, out)
		}
	}
	notOwner := c.MintAccessTokenFor(c.Email, time.Hour)
	for _, account := range []string{"-", c.Email} {
		for _, bearer := range []string{notOwner, caller} {
			if code, _ := callIAM(t, srv.URL, account, "generateAccessToken", bearer, scope); code == http.StatusOK {
				t.Errorf("generateAccessToken of %s with a non-owner credential = 200", account)
			}
		}
	}
	noOwnerTokens(t, c, "IAM Credentials")
	code, out := callIAM(t, srv.URL, "-", "generateAccessToken", c.MintOwnerAccessToken(time.Hour), scope)
	tok, _ := out["accessToken"].(string)
	if code != http.StatusOK || !c.TokenOwner(tok, time.Now()) {
		t.Errorf("the owner's own generateAccessToken = %d, owner %v", code, c.TokenOwner(tok, time.Now()))
	}
}

// A token an earlier release logged (no owner flag) for the instance's
// email stays the owner's across the upgrade, until up finds a colliding
// account and revokes it: that log cannot tell the two apart.
func TestLegacyOwnerTokensAreRevokedWhenAnAccountCollides3402(t *testing.T) {
	dir := t.TempDir()
	c, err := LoadOrCreate(dir, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	legacy, other, ordinary := "cbl_legacy-owner", "cbl_legacy-other-project", "cbl_legacy-ordinary"
	exp := time.Now().Add(time.Hour).UTC()
	b, _ := json.Marshal([]map[string]any{
		{"hash": TokenHash(legacy), "email": c.Email, "expires": exp},
		{"hash": TokenHash(other), "email": otherOwnerIDEmail, "expires": exp},
		{"hash": TokenHash(ordinary), "email": callerEmail, "expires": exp},
	})
	if err := os.WriteFile(filepath.Join(dir, IssuedFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = LoadOrCreate(dir, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if !c.TokenOwner(legacy, now) {
		t.Error("a legacy token for the instance's email is not the owner's after the upgrade")
	}
	if _, ok := c.TokenAccount(other, now); ok {
		t.Error("a legacy token for another project's owner-ID email names someone")
	}
	if n := c.RevokeLegacyOwnerTokens(); n != 2 {
		t.Errorf("RevokeLegacyOwnerTokens = %d, want 2", n)
	}
	if _, ok := c.TokenAccount(legacy, now); ok || c.TokenOwner(legacy, now) {
		t.Error("the legacy owner token survived the revocation")
	}
	if got, ok := c.TokenAccount(ordinary, now); !ok || got != callerEmail {
		t.Errorf("an ordinary legacy token = %q %v, want it kept", got, ok)
	}
	// The revocation is persisted.
	again, err := LoadOrCreate(dir, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := again.TokenAccount(legacy, now); ok {
		t.Error("the revoked token is back after a restart")
	}
	// A token this release minted as the owner's is never revoked.
	own := again.MintOwnerAccessToken(time.Hour)
	if again.RevokeLegacyOwnerTokens() != 0 || !again.TokenOwner(own, time.Now()) {
		t.Error("an owner token this release minted was revoked")
	}
}
