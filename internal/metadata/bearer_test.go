package metadata

import (
	"testing"
	"time"
)

// TestBearerAccount (#3385): a payload read accepts what this instance
// issued, a live minted token or a self-signed JWT its key signed for its
// own account, and nothing else.
func TestBearerAccount(t *testing.T) {
	creds, err := LoadOrCreate(t.TempDir(), "p", "http://127.0.0.1/token")
	if err != nil {
		t.Fatal(err)
	}
	other, err := LoadOrCreate(t.TempDir(), "p", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	jwt := func(c *Credentials, claims map[string]any) string {
		t.Helper()
		tok, err := c.sign(map[string]any{"alg": "RS256", "typ": "JWT", "kid": c.KeyID}, claims)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	live := now.Add(time.Hour).Unix()
	minted := creds.MintAccessTokenFor(creds.Email, time.Hour)
	expired := creds.MintAccessTokenFor(creds.Email, time.Millisecond)
	idToken, err := creds.MintIDToken("https://example.test", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tok string
		at        time.Time
		want      string
	}{
		{"minted access token", minted, now, creds.Email},
		{"expired access token", expired, now.Add(time.Minute), ""},
		{"self-signed JWT", jwt(creds, map[string]any{"iss": creds.Email, "sub": creds.Email, "aud": "https://secretmanager.googleapis.com/", "exp": live}), now, creds.Email},
		{"self-signed JWT without sub", jwt(creds, map[string]any{"iss": creds.Email, "exp": live}), now, creds.Email},
		{"expired self-signed JWT", jwt(creds, map[string]any{"iss": creds.Email, "exp": now.Add(-time.Minute).Unix()}), now, ""},
		{"self-signed JWT without exp", jwt(creds, map[string]any{"iss": creds.Email}), now, ""},
		{"self-signed JWT acting as another", jwt(creds, map[string]any{"iss": creds.Email, "sub": "x@p.iam.gserviceaccount.com", "exp": live}), now, ""},
		{"JWT another key signed", jwt(other, map[string]any{"iss": creds.Email, "exp": live}), now, ""},
		{"identity token", idToken, now, ""},
		{"another instance's token", other.MintAccessTokenFor(other.Email, time.Hour), now, ""},
		{"owner", "owner", now, ""},
		{"empty", "", now, ""},
	} {
		got, ok := creds.BearerAccount(tc.tok, tc.at)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: BearerAccount = %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}
	var none *Credentials
	if _, ok := none.BearerAccount(minted, now); ok {
		t.Error("nil credentials accepted a token")
	}
}
