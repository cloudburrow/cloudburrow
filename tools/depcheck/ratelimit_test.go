package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRateLimiter puts rate on a fixed clock whose sleeps only advance
// it, with a deadline of bound from now, for the test.
func fakeRateLimiter(t *testing.T, bound time.Duration) *[]time.Duration {
	t.Helper()
	old := rate
	clock := time.Unix(1_800_000_000, 0)
	var slept []time.Duration
	rate = &rateLimiter{
		now:      func() time.Time { return clock },
		sleep:    func(d time.Duration) { slept = append(slept, d); clock = clock.Add(d) },
		deadline: clock.Add(bound),
		base:     15 * time.Second,
	}
	t.Cleanup(func() { rate = old })
	return &slept
}

// A refusal by GitHub's rate limit is waited out until the reset it gives,
// and the release is then read: the Dependencies workflow's run no longer
// reports a component unreachable, and goes red, for GitHub's limit (#2816).
func TestLatestReleaseWaitsOutTheRateLimit(t *testing.T) {
	slept := fakeRateLimiter(t, 5*time.Minute)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(rate.now().Add(90*time.Second).Unix()))
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"API rate limit exceeded for installation ID 1."}`)
			return
		}
		fmt.Fprint(w, `{"tag_name":"v1.2.3"}`)
	}))
	defer srv.Close()
	tag, err := latestRelease(srv.Client(), srv.URL, "o/r")
	if err != nil || tag != "v1.2.3" {
		t.Fatalf("latestRelease = %q, %v; want v1.2.3 after the wait", tag, err)
	}
	if len(*slept) != 1 || (*slept)[0] != 91*time.Second {
		t.Errorf("waited %v; want once, until the reset 90 s away and a second", *slept)
	}

	// A secondary limit (Retry-After) is waited as asked; a 429 too.
	slept = fakeRateLimiter(t, 5*time.Minute)
	calls.Store(0)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"tag_name":"v2"}`)
	}))
	defer srv2.Close()
	if tag, err := latestRelease(srv2.Client(), srv2.URL, "o/r"); err != nil || tag != "v2" {
		t.Fatalf("latestRelease after Retry-After = %q, %v", tag, err)
	}
	if fmt.Sprint(*slept) != "[7s 7s]" {
		t.Errorf("waited %v; want 7 s twice", *slept)
	}
}

// A reset past the run's -rate-wait is not waited for: the component is
// unreachable at once, saying it was the rate limit. And a 403 that is not
// the rate limit is never retried.
func TestLatestReleaseGivesUpWhenTheRateLimitOutlastsItsBound(t *testing.T) {
	slept := fakeRateLimiter(t, 5*time.Minute)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(rate.now().Add(time.Hour).Unix()))
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
	}))
	defer srv.Close()
	_, err := latestRelease(srv.Client(), srv.URL, "o/r")
	if err == nil || !strings.Contains(err.Error(), "GitHub's rate limit; the next try was due in 1h0m1s, past -rate-wait") {
		t.Fatalf("latestRelease with the reset an hour away: %v", err)
	}
	if len(*slept) != 0 || calls.Load() != 1 {
		t.Errorf("waited %v over %d calls; want no wait and one call", *slept, calls.Load())
	}

	slept = fakeRateLimiter(t, 5*time.Minute)
	calls.Store(0)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
	}))
	defer srv2.Close()
	if _, err := latestRelease(srv2.Client(), srv2.URL, "o/r"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("latestRelease on a plain 403: %v", err)
	}
	if len(*slept) != 0 || calls.Load() != 1 {
		t.Errorf("a plain 403 was tried %d times with waits %v; want once", calls.Load(), *slept)
	}
}
