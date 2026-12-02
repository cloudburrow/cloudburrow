package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/pubsubfront"
)

// The push token endpoint (#2341) answers only the key `up` gave the
// front, and mints an ID token for the account and audience it is asked,
// signed with the instance's key, with the claims Google's push token has:
// iss, aud, azp, sub, email, email_verified, iat and exp.
func TestPubSubPushTokenEndpoint(t *testing.T) {
	creds, err := metadata.LoadOrCreate(t.TempDir(), "push-proj", "http://127.0.0.1/token")
	if err != nil {
		t.Fatal(err)
	}
	key := pubsubPushTokenKey(creds)
	if key == "" || key != pubsubPushTokenKey(creds) {
		t.Fatalf("the key is %q, and not the same twice", key)
	}
	other, _ := metadata.LoadOrCreate(t.TempDir(), "push-proj", "http://127.0.0.1/token")
	if pubsubPushTokenKey(other) == key {
		t.Fatal("two instances share a push token key")
	}
	h := pubsubPushTokens{creds: creds, key: key}
	call := func(k, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, pubsubfront.PushTokenPath, strings.NewReader(body))
		if k != "" {
			r.Header.Set(pubsubfront.PushTokenKeyHeader, k)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const sa, aud = "pusher@push-proj.iam.gserviceaccount.com", "https://push.example/handler"
	body := `{"serviceAccount":"` + sa + `","audience":"` + aud + `"}`
	for _, k := range []string{"", "wrong", strings.ToUpper(key)} {
		if w := call(k, body); w.Code != http.StatusUnauthorized {
			t.Errorf("key %q: %d, want 401", k, w.Code)
		}
	}
	if w := call(key, `{"serviceAccount":"`+sa+`"}`); w.Code != http.StatusBadRequest {
		t.Errorf("no audience: %d, want 400", w.Code)
	}
	w := call(key, body)
	if w.Code != http.StatusOK {
		t.Fatalf("minting: %d %s", w.Code, w.Body)
	}
	var out pubsubfront.PushTokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(out.Token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", out.Token)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&creds.PrivateKey.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Errorf("the token does not verify against the instance's key: %v", err)
	}
	var head struct{ Alg, Kid string }
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	_ = json.Unmarshal(hb, &head)
	if head.Alg != "RS256" || head.Kid != creds.KeyID {
		t.Errorf("header %+v, want RS256 with the instance's key ID %s", head, creds.KeyID)
	}
	var claims map[string]any
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if err := json.Unmarshal(cb, &claims); err != nil {
		t.Fatal(err)
	}
	now := float64(time.Now().Unix())
	if claims["iss"] != "https://accounts.google.com" || claims["aud"] != aud || claims["email"] != sa ||
		claims["email_verified"] != true || claims["sub"] == "" || claims["azp"] != claims["sub"] {
		t.Errorf("claims %v", claims)
	}
	if iat, _ := claims["iat"].(float64); iat > now+5 || iat < now-60 {
		t.Errorf("iat %v, now %v", claims["iat"], now)
	}
	if exp, _ := claims["exp"].(float64); exp-now < 3500 || exp-now > 3700 {
		t.Errorf("exp %v: want an hour on", claims["exp"])
	}
}
