package metadata

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"google.golang.org/api/impersonate"
	"google.golang.org/api/option"
)

// loopbackOnly fails any request that is not to loopback, so a test proves
// no Google endpoint was contacted rather than assuming it.
type loopbackOnly struct {
	t    *testing.T
	seen []string
}

func (l *loopbackOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		l.t.Errorf("a request left the machine: %s %s", r.Method, r.URL)
		return nil, fmt.Errorf("blocked non-local request to %s", r.URL.Host)
	}
	l.seen = append(l.seen, r.URL.Path)
	return http.DefaultTransport.RoundTrip(r)
}

// toLocal sends iamcredentials.googleapis.com to the local server, and
// everything through the loopback guard. Go's impersonate package has the
// IAM Credentials endpoint compiled in and takes no override, so this is how
// Go code points it at CloudBurrow (docs/credentials.md).
type toLocal struct {
	local *url.URL
	next  http.RoundTripper
}

func (tl toLocal) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "iamcredentials.googleapis.com" {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = tl.local.Scheme, tl.local.Host, tl.local.Host
	}
	return tl.next.RoundTrip(r)
}

func localClient(t *testing.T, srvURL string, guard http.RoundTripper) *http.Client {
	u, err := url.Parse(srvURL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: toLocal{local: u, next: guard}}
}

// withBearer sends tok as every request's bearer credential: the caller's
// own credential, which impersonation needs (#3388), as the impersonate
// package's base credentials send it.
type withBearer struct {
	tok  string
	next http.RoundTripper
}

func (b withBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return b.next.RoundTrip(r)
}

// ownerClient is localClient with the instance's own account's token.
func ownerClient(t *testing.T, c *Credentials, srvURL string, guard http.RoundTripper) *http.Client {
	return localClient(t, srvURL, withBearer{tok: c.MintAccessTokenFor(c.Email, TokenTTL), next: guard})
}

func TestImpersonatedAccessTokenThroughTheOfficialLibrary(t *testing.T) {
	c, _ := testCreds(t)
	srv := serve(t, c)
	guard := &loopbackOnly{t: t}
	ts, err := impersonate.CredentialsTokenSource(context.Background(), impersonate.CredentialsConfig{
		TargetPrincipal: "worker@demo-project.iam.gserviceaccount.com",
		Scopes:          []string{"https://www.googleapis.com/auth/cloud-platform"},
	}, option.WithHTTPClient(ownerClient(t, c, srv.URL, guard)))
	if err != nil {
		t.Fatalf("impersonate.CredentialsTokenSource: %v", err)
	}
	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if !strings.HasPrefix(tok.AccessToken, "cbl_") || tok.Expiry.IsZero() {
		t.Errorf("token = %+v", tok)
	}
	if len(guard.seen) == 0 || !strings.HasSuffix(guard.seen[0], ":generateAccessToken") {
		t.Errorf("requests = %v", guard.seen)
	}
}

func TestImpersonatedIDTokenVerifiesAgainstTheLocalCerts(t *testing.T) {
	c, _ := testCreds(t)
	srv := serve(t, c)
	guard := &loopbackOnly{t: t}
	const audience = "https://my-service.example.test"
	const account = "worker@demo-project.iam.gserviceaccount.com"
	ts, err := impersonate.IDTokenSource(context.Background(), impersonate.IDTokenConfig{
		TargetPrincipal: account, Audience: audience, IncludeEmail: true,
	}, option.WithHTTPClient(ownerClient(t, c, srv.URL, guard)))
	if err != nil {
		t.Fatalf("impersonate.IDTokenSource: %v", err)
	}
	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	parts := strings.Split(tok.AccessToken, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok.AccessToken)
	}
	var claims struct {
		Aud, Email string
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(raw, &claims)
	if claims.Aud != audience || claims.Email != account {
		t.Errorf("claims = %+v; want the requested audience and the impersonated account", claims)
	}

	// Verified against the key /certs publishes, fetched over the same guard.
	resp, err := (&http.Client{Transport: guard}).Get(srv.URL + "/certs")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var jwks struct{ Keys []struct{ N, E, Kid string } }
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil || len(jwks.Keys) != 1 {
		t.Fatalf("certs = %v, %v", jwks, err)
	}
	nb, _ := base64.RawURLEncoding.DecodeString(jwks.Keys[0].N)
	eb, _ := base64.RawURLEncoding.DecodeString(jwks.Keys[0].E)
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(new(big.Int).SetBytes(eb).Int64())}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Errorf("the ID token does not verify against the local /certs: %v", err)
	}
}

func TestSignJwtAndSignBlob(t *testing.T) {
	c, _ := testCreds(t)
	srv := serve(t, c)
	owner := c.MintAccessTokenFor(c.Email, TokenTTL)
	post := func(verb, body string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/projects/-/serviceAccounts/a@b.iam.gserviceaccount.com:"+verb,
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+owner)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	code, out := post("signJwt", `{"payload":"{\"sub\":\"x\",\"aud\":\"y\"}"}`)
	if code != http.StatusOK || out["keyId"] != c.KeyID || strings.Count(fmt.Sprint(out["signedJwt"]), ".") != 2 {
		t.Errorf("signJwt = %d %v", code, out)
	}
	code, out = post("signBlob", `{"payload":"aGk="}`)
	if code != http.StatusNotImplemented || fmt.Sprint(out["error"].(map[string]any)["status"]) != "UNIMPLEMENTED" {
		t.Errorf("signBlob = %d %v, want 501 UNIMPLEMENTED", code, out)
	}
	if code, _ := post("generateIdToken", `{}`); code != http.StatusBadRequest {
		t.Errorf("generateIdToken without an audience = %d, want 400", code)
	}
}

// The token Cloud Tasks and Cloud Scheduler attach for oidcToken (#1243)
// carries Google's claims for the account and audience, with the email.
func TestServiceAccountIDTokenClaims(t *testing.T) {
	creds, err := LoadOrCreate(t.TempDir(), "p", "http://127.0.0.1:1/token")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := creds.ServiceAccountIDToken("sa@p.iam.gserviceaccount.com", "https://svc.run.app")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %d segments", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"iss": "https://accounts.google.com", "aud": "https://svc.run.app",
		"email": "sa@p.iam.gserviceaccount.com", "email_verified": true} {
		if claims[k] != want {
			t.Errorf("%s = %v, want %v", k, claims[k], want)
		}
	}
	if claims["sub"] == "" || claims["exp"] == nil {
		t.Errorf("claims lack sub or exp: %v", claims)
	}
	if a, _ := creds.ServiceAccountAccessToken("sa@p", "s"); a == "" {
		t.Error("empty access token")
	}
}

// The instance's own account's tokens and signatures (and, without the IAM
// service accounts, any account's) go only to a caller that already is that
// account (#3388): IAM Credentials was the metadata server's second way to
// the instance's token for anyone on the machine. No credential, or one the
// instance did not issue, is Google's 401; another account's is 403.
func TestIAMCredentialsOwnAccountNeedsItsCredential(t *testing.T) {
	c, _ := testCreds(t)
	srv := serve(t, c)
	other := c.MintAccessTokenFor("someone@demo-project.iam.gserviceaccount.com", TokenTTL)
	owner := c.MintAccessTokenFor(c.Email, TokenTTL)
	for _, account := range []string{c.Email, "-"} {
		for _, verb := range []string{"generateAccessToken", "generateIdToken", "signJwt"} {
			for _, tc := range []struct {
				name, bearer string
				want         int
			}{
				{"no credential", "", http.StatusUnauthorized},
				{"not issued here", "ya29.not-ours", http.StatusUnauthorized},
				{"owner", "owner", http.StatusUnauthorized},
				{"another account", other, http.StatusForbidden},
				{"the account itself", owner, http.StatusOK},
			} {
				body := `{"scope":["https://www.googleapis.com/auth/cloud-platform"],"audience":"https://x","payload":"{\"sub\":\"x\"}"}`
				req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/projects/-/serviceAccounts/"+account+":"+verb, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if tc.bearer != "" {
					req.Header.Set("Authorization", "Bearer "+tc.bearer)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				var out map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&out)
				resp.Body.Close()
				if resp.StatusCode != tc.want {
					t.Errorf("%s %s with %s = %d %v, want %d", account, verb, tc.name, resp.StatusCode, out, tc.want)
				}
				if tc.want != http.StatusOK && (out["accessToken"] != nil || out["token"] != nil || out["signedJwt"] != nil) {
					t.Errorf("%s %s with %s returned a credential: %v", account, verb, tc.name, out)
				}
			}
		}
	}
}
