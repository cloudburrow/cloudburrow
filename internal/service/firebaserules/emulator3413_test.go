package firebaserules

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type addBearer struct{ base http.RoundTripper }

func (a addBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer instance")
	}
	return a.base.RoundTrip(r)
}

// The instance's own calls of the emulator (setting rules, a case's
// resource) present the instance's credential and never "Bearer owner",
// which the Firestore front's port refuses; a test case's request goes
// with the credential its case names alone, so Security Rules judge it as a
// client's (#3413).
func TestEmulatorCallsCarryTheirOwnCredential(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.Method+" "+r.URL.Path] = r.Header.Get("Authorization") + "|" + r.Header.Get(asInstanceHeader)
		mu.Unlock()
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	emu := HTTPEmulator{Base: func() string { return srv.URL }, Client: &http.Client{Transport: addBearer{http.DefaultTransport}}}
	ctx := context.Background()
	if err := setRules(ctx, emu, "p", "x"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := emu.Do(ctx, http.MethodGet, "/v1/projects/p/databases/(default)/documents/c/d", http.Header{"X-Goog-Api-Client": {clientHeader}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := emu.Do(ctx, http.MethodGet, "/v1/projects/p/databases/(default)/documents/c/e", http.Header{"Authorization": {"Bearer a.b.c"}}, nil); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"PUT /emulator/v1/projects/p:securityRules":            "Bearer instance|",
		"GET /v1/projects/p/databases/(default)/documents/c/d": "|",
		"GET /v1/projects/p/databases/(default)/documents/c/e": "Bearer a.b.c|",
	} {
		if got[k] != want {
			t.Errorf("%s sent %q; want %q", k, got[k], want)
		}
	}
}
