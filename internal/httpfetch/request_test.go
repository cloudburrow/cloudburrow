package httpfetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func getRequest(u string) func(context.Context) (*http.Request, error) {
	return func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer t")
		}
		return req, err
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// #3247: Do retries a 429 and returns the 200 for the caller to read.
func TestDoRetriesA429(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "info", []int{429, 200}, nil)
	resp, err := Do(context.Background(), getRequest(srv.URL), fast)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || readAll(t, resp) != "info" || hits.Load() != 2 {
		t.Errorf("Do = %d after %d requests; want the 200 after 2", resp.StatusCode, hits.Load())
	}
}

func TestDoRetriesA503(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "info", []int{503, 500, 200}, nil)
	resp, err := Do(context.Background(), getRequest(srv.URL), fast)
	if err != nil || readAll(t, resp) != "info" || hits.Load() != 3 {
		t.Fatalf("Do = %v after %d requests; want the 200 after 3", err, hits.Load())
	}
}

// A 404 (any 4xx but 408 and 429) is returned at once, its body unread.
func TestDoReturnsA404AtOnce(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "", []int{404, 200}, nil)
	resp, err := Do(context.Background(), getRequest(srv.URL), fast)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 || hits.Load() != 1 {
		t.Errorf("Do = %d after %d requests; want the 404 after 1", resp.StatusCode, hits.Load())
	}
}

// Retry-After, in seconds or as a date, is waited for up to MaxRetryAfter
// and the request retried.
func TestDoCapsRetryAfter(t *testing.T) {
	t.Parallel()
	for _, ra := range []string{"30", time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)} {
		srv, hits := serve(t, "ok", []int{429, 200}, func(n int, h http.Header) { h.Set("Retry-After", ra) })
		o := fast
		o.MaxRetryAfter = 20 * time.Millisecond
		var logged []string
		o.Logf = func(f string, a ...any) { logged = append(logged, f) }
		start := time.Now()
		resp, err := Do(context.Background(), getRequest(srv.URL), o)
		if err != nil {
			t.Fatalf("Retry-After %q: %v", ra, err)
		}
		resp.Body.Close()
		if d := time.Since(start); d < o.MaxRetryAfter || d > 5*time.Second || hits.Load() != 2 || len(logged) != 1 {
			t.Errorf("Retry-After %q: %d requests in %s; want 2, after about %s", ra, hits.Load(), d, o.MaxRetryAfter)
		}
	}
}

// Without the cap, Get still gives up on a Retry-After past its budget;
// with it, Get waits the cap and retries.
func TestGetCapsRetryAfter(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "ok", []int{429, 200}, func(_ int, h http.Header) { h.Set("Retry-After", "120") })
	o := fast
	o.MaxRetryAfter = 10 * time.Millisecond
	if b, err := Get(context.Background(), srv.URL, o); err != nil || string(b) != "ok" || hits.Load() != 2 {
		t.Fatalf("Get = %q, %v after %d requests", b, err, hits.Load())
	}
}

// When the retries run out the error names the status and the attempts.
func TestDoGivesUpNamingTheStatus(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "", []int{429}, nil)
	o := fast
	o.Attempts = 3
	_, err := Do(context.Background(), getRequest(srv.URL), o)
	var fe *Error
	var se *StatusError
	if !errors.As(err, &fe) || !fe.Transient || fe.Attempts != 3 || !errors.As(err, &se) || se.StatusCode != 429 {
		t.Fatalf("Do = %v; want the 429 given up on after 3 attempts", err)
	}
	if !strings.Contains(err.Error(), "429 Too Many Requests (after 3 attempts)") || hits.Load() != 3 {
		t.Errorf("Do = %v after %d requests", err, hits.Load())
	}
}

// A refused connection is retried; the bound still holds.
func TestDoRetriesARefusedConnection(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, "", []int{200}, nil)
	u := srv.URL
	srv.Close()
	o := fast
	o.Attempts = 2
	_, err := Do(context.Background(), getRequest(u), o)
	var fe *Error
	if !errors.As(err, &fe) || !fe.Transient || fe.Attempts != 2 {
		t.Fatalf("Do = %v; want the refusal retried once", err)
	}
}
