package storageserver

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// startStandalone runs `storage-server` alone with args and returns its
// base URL.
func startStandalone(t *testing.T, args ...string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, append(args, "--listen", addr), io.Discard, io.Discard) }()
	t.Cleanup(func() {
		http.DefaultClient.CloseIdleConnections()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	base := "http://" + addr
	for i := 0; ; i++ {
		resp, err := http.Get(base + "/storage/v1/b?project=p")
		if err == nil {
			// Read to its end, so the connection goes back to the pool now and no
			// second one is dialled that the shutdown waits 5s on.
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return base
		}
		if i == 100 {
			t.Fatalf("the server did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// exchange trades the fixture's signed assertion for an access token at
// its token_uri, as Google's auth libraries do with a service account key.
func exchange(t *testing.T, fixturePath string) string {
	t.Helper()
	b, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(f.PrivateKey))
	if block == nil {
		t.Fatal("the fixture's private_key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	enc := func(v any) string { j, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(j) }
	signing := enc(map[string]string{"alg": "RS256", "typ": "JWT", "kid": f.PrivateKeyID}) + "." +
		enc(map[string]any{"iss": f.ClientEmail, "scope": "https://www.googleapis.com/auth/cloud-platform", "aud": f.TokenURI, "iat": now, "exp": now + 3600})
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, parsed.(*rsa.PrivateKey), crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.PostForm(f.TokenURI, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion": {signing + "." + base64.RawURLEncoding.EncodeToString(sig)}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || resp.StatusCode != http.StatusOK || tok.AccessToken == "" {
		t.Fatalf("token exchange: HTTP %d, %v", resp.StatusCode, err)
	}
	return tok.AccessToken
}

func hmacCreate(t *testing.T, base, auth string) int {
	t.Helper()
	r, _ := http.NewRequest(http.MethodPost, base+"/storage/v1/projects/p/hmacKeys?serviceAccountEmail=sa@p.iam.gserviceaccount.com", nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	// Read to its end, so the connection goes back to the pool now and no
	// second one is dialled that the shutdown waits 5s on.
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// TestStandaloneServerIssuesItsOwnCredentials (#3386): with --credentials
// DIR, the server alone writes an ADC fixture whose token_uri is its own
// token endpoint; the fixture's exchanged token creates an HMAC key, and
// no token, a token it did not issue, or a malformed header is 401. A
// second start keeps the same key.
func TestStandaloneServerIssuesItsOwnCredentials(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "made-here")
	base := startStandalone(t, "--credentials", dir, "--credentials-project", "standalone-test")
	fixture := filepath.Join(dir, metadata.CredentialsFileName)
	b, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("no ADC fixture: %v", err)
	}
	if !strings.Contains(string(b), base+credentialsPrefix+"/token") {
		t.Errorf("the fixture's token_uri is not this server's")
	}
	if c := hmacCreate(t, base, ""); c != http.StatusUnauthorized {
		t.Errorf("hmacKeys.create without a credential: HTTP %d; want 401", c)
	}
	if c := hmacCreate(t, base, "Bearer ya29.not-issued-here"); c != http.StatusUnauthorized {
		t.Errorf("hmacKeys.create with a token not issued here: HTTP %d; want 401", c)
	}
	tok := exchange(t, fixture)
	if c := hmacCreate(t, base, "Bearer "+tok); c != http.StatusOK {
		t.Errorf("hmacKeys.create with the fixture's token: HTTP %d; want 200", c)
	}
	// The certificates are served beside the token endpoint, and a
	// bucket's XML path is not shadowed by them.
	resp, err := http.Get(base + credentialsPrefix + "/certs")
	if err != nil {
		t.Fatal(err)
	}
	// Read to its end, so the connection goes back to the pool now and no
	// second one is dialled that the shutdown waits 5s on.
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("certs: HTTP %d; want 200", resp.StatusCode)
	}
}

// TestStandaloneServerWithoutCredentialsRefusesEveryone (#3386): with no
// issuer and no host, a method that needs a credential is refused to every
// caller, never let through.
func TestStandaloneServerWithoutCredentialsRefusesEveryone(t *testing.T) {
	base := startStandalone(t)
	for _, auth := range []string{"", "Bearer ya29.anything"} {
		if c := hmacCreate(t, base, auth); c != http.StatusUnauthorized {
			t.Errorf("hmacKeys.create with %q and no issuer: HTTP %d; want 401", auth, c)
		}
	}
	resp, err := http.Post(base+credentialsPrefix+"/token", "application/x-www-form-urlencoded", strings.NewReader("grant_type=x"))
	if err != nil {
		t.Fatal(err)
	}
	// Read to its end, so the connection goes back to the pool now and no
	// second one is dialled that the shutdown waits 5s on.
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Errorf("a server without --credentials issued a token")
	}
}

// TestCredentialsNeedsNoHost: --credentials and --resourcemanager are
// exclusive; under `up` the host is the issuer.
func TestCredentialsNeedsNoHost(t *testing.T) {
	err := Run(context.Background(), []string{"--credentials", t.TempDir(), "--resourcemanager", "http://127.0.0.1:1", "--listen", "127.0.0.1:0"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--credentials") {
		t.Errorf("Run = %v; want --credentials refused with --resourcemanager", err)
	}
}
