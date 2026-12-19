// Package httpfetch downloads a pinned file over HTTP(S), retrying the
// failures a release CDN produces now and then: Get into memory, File to
// disk, resuming a large file cut short.
//
// One 500 from GitHub's release download of Knative's serving-core.yaml
// failed a whole `cloudburrow up` (main run 46411429005, compat part 11).
// Get retries what is transient (5xx, 408, 429, a connection reset or
// refused, a timeout, a body cut short) with backoff, about five tries
// within about a minute, and honours Retry-After; any other 4xx fails at
// once. Get only downloads: the caller compares the bytes with its pin,
// so a sha256 mismatch is never retried.
package httpfetch

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Options tunes Get. The zero value is the default for every field.
type Options struct {
	// Client does the requests; nil is http.DefaultClient.
	Client *http.Client
	// MaxBytes bounds the body; 0 is no bound beyond memory.
	MaxBytes int64
	// Attempts is how many requests Get makes at most; 0 is 5.
	Attempts int
	// Budget bounds the time from the first request to the start of the
	// last: no retry is started, nor waited for, past it. 0 is 60 s.
	Budget time.Duration
	// PerAttempt bounds one request with its body; 0 is 2 min.
	PerAttempt time.Duration
	// BaseDelay is the wait before the first retry, doubled for each
	// later one; 0 is 1 s.
	BaseDelay time.Duration
	// MaxRetryAfter, when set, caps the wait a server's Retry-After asks
	// for: a longer one is waited for this long and the request retried,
	// rather than ending the retries. 0 waits it out in full (and gives up
	// when that would run past the Budget).
	MaxRetryAfter time.Duration
	// Logf, when set, is told of each retry.
	Logf func(format string, a ...any)
}

// capRetryAfter is wait, the server's Retry-After, cut to o.MaxRetryAfter.
func (o Options) capRetryAfter(wait time.Duration) time.Duration {
	if o.MaxRetryAfter > 0 && wait > o.MaxRetryAfter {
		return o.MaxRetryAfter
	}
	return wait
}

// UserAgent is every request's User-Agent unless FileOptions.Header sets
// one. Not Go's default: Maven Central's CDN answers
// "Go-http-client/1.1" and "/2.0" with 429 Too Many Requests and an HTML
// page, whatever the rate (2026-12-06, while curl's and BuildKit's agents
// got the jar), which failed every Kafka Connect plugin download.
var UserAgent = "cloudburrow (+https://github.com/cloudburrow/cloudburrow)"

// Defaults of Options.
const (
	DefaultAttempts   = 5
	DefaultBudget     = 60 * time.Second
	DefaultPerAttempt = 2 * time.Minute
	DefaultBaseDelay  = time.Second
)

// Error is a failed download: the last attempt's error and how many
// requests were made.
type Error struct {
	URL      string
	Attempts int
	// Transient reports whether the last failure was one Get retries; a
	// transient Error means the retries ran out.
	Transient bool
	Err       error
}

func (e *Error) Error() string {
	if e.Attempts > 1 {
		return fmt.Sprintf("%v (after %d attempts)", e.Err, e.Attempts)
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// StatusError is a response whose status was not 200.
type StatusError struct {
	URL        string
	StatusCode int
	Status     string
	retryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("GET %s: %s", e.URL, e.Status) }

// ErrTooLarge is a body larger than Options.MaxBytes.
var ErrTooLarge = errors.New("larger than the bound")

// Get downloads url and returns its body.
func Get(ctx context.Context, rawURL string, o Options) ([]byte, error) {
	attempts := o.Attempts
	if attempts <= 0 {
		attempts = DefaultAttempts
	}
	budget := o.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	delay := o.BaseDelay
	if delay <= 0 {
		delay = DefaultBaseDelay
	}
	start := time.Now()
	for n := 1; ; n++ {
		b, err := getOnce(ctx, rawURL, o)
		if err == nil {
			return b, nil
		}
		if ctx.Err() != nil {
			return nil, &Error{URL: rawURL, Attempts: n, Err: err}
		}
		wait, transient := retryable(err)
		if !transient {
			return nil, &Error{URL: rawURL, Attempts: n, Err: err}
		}
		// The server's Retry-After is waited out in full (or up to
		// MaxRetryAfter); one that would run past the budget ends the
		// retries rather than being cut short.
		wait = o.capRetryAfter(wait)
		if wait <= 0 {
			wait = delay
		}
		if n >= attempts || time.Since(start)+wait > budget {
			return nil, &Error{URL: rawURL, Attempts: n, Transient: true, Err: err}
		}
		if o.Logf != nil {
			o.Logf("  %v; retrying in %s\n", err, wait.Round(time.Millisecond))
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, &Error{URL: rawURL, Attempts: n, Err: err}
		case <-t.C:
		}
		delay *= 2
	}
}

func getOnce(ctx context.Context, rawURL string, o Options) ([]byte, error) {
	per := o.PerAttempt
	if per <= 0 {
		per = DefaultPerAttempt
	}
	ctx, cancel := context.WithTimeout(ctx, per)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	c := o.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Drain a little so the connection can be reused for the retry.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, &StatusError{URL: rawURL, StatusCode: resp.StatusCode, Status: resp.Status,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	r := io.Reader(resp.Body)
	if o.MaxBytes > 0 {
		r = io.LimitReader(resp.Body, o.MaxBytes+1)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("GET %s: reading the body: %w", rawURL, err)
	}
	if o.MaxBytes > 0 && int64(len(b)) > o.MaxBytes {
		return nil, fmt.Errorf("GET %s: %w of %d bytes", rawURL, ErrTooLarge, o.MaxBytes)
	}
	// net/http reports a body shorter than its Content-Length as
	// io.ErrUnexpectedEOF; this catches a transport that does not.
	if resp.ContentLength >= 0 && int64(len(b)) != resp.ContentLength {
		return nil, fmt.Errorf("GET %s: %w: got %d of %d bytes", rawURL, io.ErrUnexpectedEOF, len(b), resp.ContentLength)
	}
	return b, nil
}

// retryable reports whether err is transient, and the wait the server
// asked for, if any.
func retryable(err error) (time.Duration, bool) {
	var se *StatusError
	if errors.As(err, &se) {
		switch {
		case se.StatusCode == http.StatusRequestTimeout, se.StatusCode == http.StatusTooManyRequests:
			return se.retryAfter, true
		case se.StatusCode >= 500:
			return se.retryAfter, true
		}
		return 0, false
	}
	if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrChecksum) {
		return 0, false
	}
	// An error that says it is permanent: the egress guard's refusal of a
	// Google host.
	var p interface{ Permanent() bool }
	if errors.As(err, &p) && p.Permanent() {
		return 0, false
	}
	// A body cut short, or a per-attempt timeout (the caller's context is
	// checked before this).
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
		return 0, true
	}
	// What can never succeed on a retry: a malformed URL or scheme, a
	// certificate that does not verify, a host that does not exist.
	var ue *url.Error
	if errors.As(err, &ue) && ue.Op == "parse" {
		return 0, false
	}
	var uae x509.UnknownAuthorityError
	var hne x509.HostnameError
	var cie x509.CertificateInvalidError
	if errors.As(err, &uae) || errors.As(err, &hne) || errors.As(err, &cie) {
		return 0, false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return 0, dns.IsTimeout || dns.IsTemporary
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return 0, true // a timeout, or a connection refused or reset
	}
	var oe *net.OpError
	if errors.As(err, &oe) {
		return 0, true
	}
	if ue != nil {
		// Any other failure of the transport: a connection closed
		// mid-response, a TLS handshake cut short.
		return 0, ue.Op != "parse"
	}
	return 0, false
}

// parseRetryAfter reads Retry-After as delay-seconds or an HTTP date; 0
// when absent or unreadable.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil {
		if s < 0 {
			return 0
		}
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
