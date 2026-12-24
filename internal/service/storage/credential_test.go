package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gcs "cloud.google.com/go/storage"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

// testBearer is the one bearer credential the test host accepts.
const testBearer = "cbl_test-instance-token"

// testCredentials is a host that accepts testBearer alone, as `up`'s
// Resource Manager port answers iamcheck.CredentialPath (#3386).
func testCredentials(t *testing.T) *iamcheck.Credentials {
	t.Helper()
	h := httptest.NewServer(iamcheck.CredentialHandler(func(tok string) bool { return tok == testBearer }))
	t.Cleanup(h.Close)
	return &iamcheck.Credentials{Base: h.URL}
}

// createHMAC is hmacKeys.create with the instance's credential.
func createHMAC(t *testing.T, base, project, email string) (int, string) {
	t.Helper()
	return rawAuth(t, "POST", base+"/storage/v1/projects/"+project+"/hmacKeys?serviceAccountEmail="+email, "", "Bearer "+testBearer)
}

// rawAuth sends authorization alone: "" is no credential at all.
func rawAuth(t *testing.T, method, url, body, authorization string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := anonClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, b.String()
}

// authedSDK is a Cloud Storage client of sdk's server that presents the
// instance's credential, as a client given `cloudburrow env`'s credentials
// does.
func authedSDK(t *testing.T) *gcs.Client {
	t.Helper()
	_, h := sdk(t)
	c, err := gcs.NewClient(context.Background(), gcs.WithDisabledClientMetrics(), option.WithEndpoint(h.URL+"/storage/v1/"),
		option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: testBearer})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestHMACCreateNeedsCredential (#3386): hmacKeys.create answers a secret,
// so a caller without a credential is Google's Anonymous caller 401, one
// the host did not issue is 401 Invalid Credentials, and neither makes a
// key; the instance's credential, as a header or access_token, is served.
// With no host to ask, every caller is refused.
func TestHMACCreateNeedsCredential(t *testing.T) {
	s, err := NewServer(Options{Credentials: testCredentials(t)})
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	create := h.URL + "/storage/v1/projects/p/hmacKeys?serviceAccountEmail=a@p.iam.gserviceaccount.com"
	for _, tc := range []struct {
		name, auth, reason string
	}{
		{"no credential", "", "required"},
		{"foreign token", "Bearer ya29.not-this-instance", "authError"},
		{"owner", "Bearer owner", "authError"},
		{"basic", "Basic Zm9vOmJhcg==", "authError"},
	} {
		code, body := rawAuth(t, "POST", create, "", tc.auth)
		if code != 401 || !strings.Contains(body, `"reason":"`+tc.reason+`"`) || strings.Contains(body, `"secret"`) {
			t.Errorf("%s: create = %d %s; want 401 %s", tc.name, code, body, tc.reason)
		}
	}
	if code, body := rawAuth(t, "POST", create, "", ""); !strings.Contains(body, "Anonymous caller does not have storage.hmacKeys.create access") {
		t.Errorf("no credential = %d %s; want Google's Anonymous caller message", code, body)
	}
	if code, body := rawAuth(t, "GET", h.URL+"/storage/v1/projects/p/hmacKeys", "", "Bearer "+testBearer); code != 200 || strings.Contains(body, "accessId") {
		t.Errorf("list after refusals = %d %s; want 200 and no keys", code, body)
	}
	if code, body := createHMAC(t, h.URL, "p", "a@p.iam.gserviceaccount.com"); code != 200 || !strings.Contains(body, `"secret"`) {
		t.Errorf("with the instance's token = %d %s", code, body)
	}
	if code, body := rawAuth(t, "POST", create+"&access_token="+testBearer, "", ""); code != 200 || !strings.Contains(body, `"secret"`) {
		t.Errorf("with access_token = %d %s", code, body)
	}
	// Reading and listing keys answers no secret, but needs a credential
	// as every call does (#3413): the anonymous caller holds no
	// storage.hmacKeys.list.
	if code, _ := rawAuth(t, "GET", h.URL+"/storage/v1/projects/p/hmacKeys", "", "Bearer "+testBearer); code != 200 {
		t.Errorf("list with the instance's token = %d", code)
	}
	if code, body := rawAuth(t, "GET", h.URL+"/storage/v1/projects/p/hmacKeys", "", ""); code != 401 ||
		!strings.Contains(body, "Anonymous caller does not have storage.hmacKeys.list access") {
		t.Errorf("list without a credential = %d %s; want 401 Anonymous caller", code, body)
	}

	closed, err := NewServer(Options{})
	if err != nil {
		t.Fatal(err)
	}
	hc := httptest.NewServer(closed)
	t.Cleanup(hc.Close)
	if code, body := createHMAC(t, hc.URL, "p", "a@p.iam.gserviceaccount.com"); code != 401 {
		t.Errorf("no host to ask: create = %d %s; want 401", code, body)
	}
}
