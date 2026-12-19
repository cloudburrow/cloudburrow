package hfmodels

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
)

// #3247: every Hub API read retries a 429, a 5xx and the like, honouring
// Retry-After, within a bound, and gives up naming the status; a 404 is
// an answer, not retried. The fake Hub answers the first requests with a
// script of statuses, then as Hugging Face does.

// testCap is the Retry-After cap the tests set: short, and far from the
// 1 ms base delay, so a wait of testCap shows the Retry-After was read.
const testCap = 40 * time.Millisecond

// fastAPIFetch shortens APIFetch's waits for the test and records each
// retry's log line.
func fastAPIFetch(t *testing.T, attempts int) *[]string {
	t.Helper()
	old := APIFetch
	t.Cleanup(func() { APIFetch = old })
	var mu sync.Mutex
	logs := []string{}
	APIFetch.BaseDelay, APIFetch.MaxRetryAfter, APIFetch.Budget = time.Millisecond, testCap, 10*time.Second
	if attempts > 0 {
		APIFetch.Attempts = attempts
	}
	APIFetch.Logf = func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, fmt.Sprintf(format, a...))
	}
	return &logs
}

type step struct {
	status     int
	retryAfter string
}

type flakyHub struct {
	*httptest.Server
	mu     sync.Mutex
	script []step
	paths  []string
	auth   []string
}

func (h *flakyHub) hits() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.paths)
}

func (h *flakyHub) requests() (paths, auth []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.paths...), append([]string(nil), h.auth...)
}

// newFlakyHub serves model org/tiny (info, a README, config.json) after
// answering the first len(script) requests with script's statuses.
func newFlakyHub(t *testing.T, script ...step) *flakyHub {
	t.Helper()
	h := &flakyHub{script: script}
	mux := http.NewServeMux()
	info := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":"org/tiny","sha":%q,"gated":false,"pipeline_tag":"text-generation",
			"cardData":{"license":"apache-2.0"},"siblings":[{"rfilename":"README.md","size":5},{"rfilename":"config.json","size":2}]}`, rev)
	}
	mux.HandleFunc("GET /api/models/org/tiny", info)
	mux.HandleFunc("GET /api/models/org/tiny/revision/{rev}", info)
	mux.HandleFunc("GET /api/models", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"org/tiny","pipeline_tag":"text-generation"}]`)
	})
	mux.HandleFunc("GET /org/tiny/resolve/{rev}/README.md", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "# Tiny")
	})
	mux.HandleFunc("GET /org/tiny/resolve/{rev}/config.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "{}")
	})
	mux.HandleFunc("HEAD /org/tiny/resolve/{rev}/config.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://cdn.invalid/config.json")
		w.WriteHeader(http.StatusFound)
	})
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		n := len(h.paths)
		h.paths = append(h.paths, r.URL.Path)
		h.auth = append(h.auth, r.Header.Get("Authorization"))
		var s step
		if n < len(h.script) {
			s = h.script[n]
		}
		h.mu.Unlock()
		if s.status != 0 {
			if s.retryAfter != "" {
				w.Header().Set("Retry-After", s.retryAfter)
			}
			http.Error(w, `{"error":"slow down"}`, s.status)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

// always is a script of 100 answers of status.
func always(status int) []step {
	s := make([]step, 100)
	for i := range s {
		s[i] = step{status: status}
	}
	return s
}

// The failure of main run 50423423497: the model info's first read got a
// 429; it is retried, with the token, and the lookup succeeds.
func TestLookupRetriesA429ThenSucceeds(t *testing.T) {
	logs := fastAPIFetch(t, 0)
	hub := newFlakyHub(t, step{status: 429})
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, Token: func() string { return "hf_secret" }}
	info, err := m.Lookup(context.Background(), "org/tiny")
	if err != nil || info.Revision != rev {
		t.Fatalf("Lookup = %+v, %v", info, err)
	}
	if hub.hits() != 2 || len(*logs) != 1 {
		t.Fatalf("%d requests, %d retries logged; want 2 and 1", hub.hits(), len(*logs))
	}
	_, auth := hub.requests()
	for _, a := range auth {
		if a != "Bearer hf_secret" {
			t.Errorf("a request's Authorization %q; want the token on every try", a)
		}
	}
	if !strings.Contains((*logs)[0], "retrying in 1ms") {
		t.Errorf("retry %q; want the base delay with no Retry-After", (*logs)[0])
	}
}

// Retry-After in seconds is honoured: the retry waits it, cut to the cap.
func TestLookupHonoursRetryAfterSeconds(t *testing.T) {
	logs := fastAPIFetch(t, 0)
	hub := newFlakyHub(t, step{status: 429, retryAfter: "7"})
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, Token: func() string { return "" }}
	if _, err := m.Lookup(context.Background(), "org/tiny"); err != nil {
		t.Fatal(err)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "retrying in "+testCap.String()) {
		t.Fatalf("retries %q; want one after the Retry-After, capped at %s", *logs, testCap)
	}
}

// Retry-After as an HTTP date is honoured the same way.
func TestCardHonoursRetryAfterAsADate(t *testing.T) {
	logs := fastAPIFetch(t, 0)
	when := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	hub := newFlakyHub(t, step{status: 429, retryAfter: when})
	m := &Manager{Dir: t.TempDir(), Base: hub.URL}
	c, err := m.CardAt(context.Background(), "org/tiny", rev)
	if err != nil || c.Revision != rev || !strings.Contains(c.README, "Tiny") {
		t.Fatalf("CardAt = %+v, %v", c, err)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "retrying in "+testCap.String()) {
		t.Fatalf("retries %q; want one after the dated Retry-After, capped at %s", *logs, testCap)
	}
}

// A 503 (and a 502 after it) is retried too, on every kind of read.
func TestEveryHubReadRetriesA5xx(t *testing.T) {
	fastAPIFetch(t, 0)
	ctx := context.Background()
	for name, read := range map[string]func(m *Manager) error{
		"Lookup": func(m *Manager) error { _, err := m.Lookup(ctx, "org/tiny"); return err },
		"Card":   func(m *Manager) error { _, err := m.Card(ctx, "org/tiny"); return err },
		"Search": func(m *Manager) error {
			p, err := m.Search(ctx, SearchQuery{Search: "tiny"})
			if err == nil && len(p.Models) != 1 {
				err = fmt.Errorf("%d models", len(p.Models))
			}
			return err
		},
		"ReadFile": func(m *Manager) error {
			b, err := m.ReadFile(ctx, "org/tiny", rev, "config.json", "", 1<<10)
			if err == nil && string(b) != "{}" {
				err = fmt.Errorf("read %q", b)
			}
			return err
		},
		// The redirect is the Hub's answer: access granted.
		"CheckAccess": func(m *Manager) error { return m.CheckAccess(ctx, "org/tiny", rev, "config.json", "hf_secret") },
	} {
		t.Run(name, func(t *testing.T) {
			hub := newFlakyHub(t, step{status: 503}, step{status: 502})
			m := &Manager{Dir: t.TempDir(), Base: hub.URL, Token: func() string { return "" }}
			if err := read(m); err != nil {
				t.Fatalf("%s = %v", name, err)
			}
			if paths, _ := hub.requests(); len(paths) < 3 || paths[0] != paths[2] {
				t.Errorf("requests %q; want the first one retried twice", paths)
			}
		})
	}
}

// A Hub that keeps answering 429 is given up on after the bound, and the
// error names the status and the attempts, and wraps the StatusError.
func TestLookupGivesUpAfterTheBound(t *testing.T) {
	fastAPIFetch(t, 3)
	hub := newFlakyHub(t, always(429)...)
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, Token: func() string { return "hf_secret" }}
	_, err := m.Lookup(context.Background(), "org/tiny")
	if err == nil || !strings.Contains(err.Error(), "read org/tiny from Hugging Face: HTTP 429 (after 3 attempts)") {
		t.Fatalf("Lookup = %v; want the 429 named, after 3 attempts", err)
	}
	var se *httpfetch.StatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusTooManyRequests {
		t.Errorf("Lookup's error %v does not wrap the 429", err)
	}
	if strings.Contains(err.Error(), "hf_secret") {
		t.Errorf("the token is in the error: %v", err)
	}
	if hub.hits() != 3 {
		t.Errorf("%d requests, want 3", hub.hits())
	}
}

// The total bound holds whatever the attempts: a Retry-After that keeps
// the retries past the Budget ends them.
func TestLookupGivesUpAtTheBudget(t *testing.T) {
	fastAPIFetch(t, 100)
	APIFetch.Budget = 3 * testCap
	s := always(503)
	for i := range s {
		s[i].retryAfter = "60"
	}
	hub := newFlakyHub(t, s...)
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, Token: func() string { return "" }}
	start := time.Now()
	_, err := m.Lookup(context.Background(), "org/tiny")
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("Lookup = %v; want the 503 named", err)
	}
	if n := hub.hits(); n < 2 || n > 4 || time.Since(start) > 5*time.Second {
		t.Errorf("%d requests in %s; want the budget to end them at about 3", n, time.Since(start))
	}
}

// A 404 is the Hub's answer, not a failure to retry.
func TestLookupDoesNotRetryA404(t *testing.T) {
	logs := fastAPIFetch(t, 0)
	hub := newFlakyHub(t, always(404)...)
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, Token: func() string { return "" }}
	if _, err := m.Lookup(context.Background(), "org/tiny"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Lookup = %v; want ErrNotFound", err)
	}
	if _, err := m.CardAt(context.Background(), "org/tiny", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CardAt = %v; want ErrNotFound", err)
	}
	if hub.hits() != 2 || len(*logs) != 0 {
		t.Errorf("%d requests, %d retries; want 2 and none", hub.hits(), len(*logs))
	}
}

// The product's defaults bound a lookup: a few tries within a minute and a
// half, a long Retry-After cut short rather than ending the retries.
func TestAPIFetchDefaultsAreBounded(t *testing.T) {
	if APIFetch.Attempts < 3 || APIFetch.Budget <= 0 || APIFetch.Budget > 2*time.Minute ||
		APIFetch.MaxRetryAfter <= 0 || APIFetch.MaxRetryAfter >= APIFetch.Budget {
		t.Errorf("APIFetch = %+v; want a bounded retry with a capped Retry-After", APIFetch)
	}
}
