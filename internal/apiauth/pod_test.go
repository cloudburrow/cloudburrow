package apiauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestPodTransportSendsTheTokenToTheInstanceAlone (#3413): a front's call
// of one of the instance's endpoints carries the pod's token; a call of
// any other host (a push endpoint a user named) carries none, and a
// request's own Authorization is kept.
func TestPodTransportSendsTheTokenToTheInstanceAlone(t *testing.T) {
	podTokens.Lock()
	podTokens.tok, podTokens.failed = "", time.Time{}
	podTokens.fetch = func(context.Context) (string, time.Time, error) { return "pod-token", time.Now().Add(time.Hour), nil }
	podTokens.Unlock()
	t.Cleanup(func() {
		podTokens.Lock()
		podTokens.tok, podTokens.fetch, podTokens.failed = "", nil, time.Time{}
		podTokens.Unlock()
	})
	seen := map[string]string{}
	srv := func() *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen[r.Host+r.URL.Path] = r.Header.Get("Authorization")
		}))
		t.Cleanup(s.Close)
		return s
	}
	instance, other := srv(), srv()
	c := &http.Client{Transport: PodTransport(nil, instance.URL)}
	for _, u := range []string{instance.URL + "/a", other.URL + "/b"} {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	req, _ := http.NewRequest(http.MethodGet, instance.URL+"/own", nil)
	req.Header.Set("Authorization", "Bearer mine")
	if resp, err := c.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	host := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	if got := seen[host(instance)+"/a"]; got != "Bearer pod-token" {
		t.Errorf("the instance's endpoint got %q", got)
	}
	if got := seen[host(other)+"/b"]; got != "" {
		t.Errorf("another host got %q; want no credential", got)
	}
	if got := seen[host(instance)+"/own"]; got != "Bearer mine" {
		t.Errorf("a request's own credential became %q", got)
	}
}

// TestPodTokenFailureIsRemembered: without a metadata server a front does
// not wait on one for every call.
func TestPodTokenFailureIsRemembered(t *testing.T) {
	calls := 0
	podTokens.Lock()
	podTokens.tok, podTokens.failed = "", time.Time{}
	podTokens.fetch = func(context.Context) (string, time.Time, error) { calls++; return "", time.Time{}, errors.New("none") }
	podTokens.Unlock()
	t.Cleanup(func() {
		podTokens.Lock()
		podTokens.tok, podTokens.fetch, podTokens.failed = "", nil, time.Time{}
		podTokens.Unlock()
	})
	for i := 0; i < 3; i++ {
		if tok := PodToken(context.Background()); tok != "" {
			t.Fatalf("token %q", tok)
		}
	}
	if calls != 1 {
		t.Errorf("fetched %d times; want 1", calls)
	}
}
