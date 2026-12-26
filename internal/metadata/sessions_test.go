package metadata

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A console terminal session's refresh token is exchanged for the owner's
// short-lived tokens only while the session lives; its end revokes them
// (#3413).
func TestSessionCredentialEndsWithTheSession(t *testing.T) {
	creds, err := LoadOrCreate(t.TempDir(), "p", "http://127.0.0.1/token")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewServer(creds, "p", "127.0.0.1", 0).Handler())
	defer srv.Close()
	refresh := func(rt string) (string, int) {
		resp, err := http.PostForm(srv.URL+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int    `json:"expires_in"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return body.AccessToken, body.ExpiresIn
	}
	rt, err := creds.IssueSessionRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := creds.IssueSessionRefreshToken()
	tok, ttl := refresh(rt)
	if tok == "" || ttl != int(SessionTokenTTL.Seconds()) {
		t.Fatalf("refresh: expires_in %d, want %d", ttl, int(SessionTokenTTL.Seconds()))
	}
	if !creds.BearerOwner(tok, time.Now()) {
		t.Errorf("the session's token is not the owner's")
	}
	live := func(tok string) bool {
		for _, it := range creds.LiveTokens(time.Now()) {
			if it.Hash == TokenHash(tok) {
				return true
			}
		}
		return false
	}
	otherTok, _ := refresh(other)
	creds.EndSession(rt)
	if live(tok) {
		t.Errorf("the ended session's access token is still live")
	}
	if !live(otherTok) {
		t.Errorf("ending one session revoked another's token")
	}
	// The token endpoint answers any other refresh token as it answers an
	// unverified assertion, with a token for no account: never the owner's.
	if tok, _ := refresh(rt); creds.BearerOwner(tok, time.Now()) {
		t.Errorf("the ended session's refresh token still gives the owner's token")
	}
	if tok, _ := refresh("1//cbs-" + strings.Repeat("A", 43)); creds.BearerOwner(tok, time.Now()) {
		t.Errorf("an unknown session refresh token gave the owner's token")
	}
	file, err := SessionCredentialFile(other, "http://h/token", "u@example.com")
	if err != nil || !strings.Contains(string(file), `"authorized_user"`) || !strings.Contains(string(file), other) {
		t.Errorf("credential file: %v", err)
	}
}
