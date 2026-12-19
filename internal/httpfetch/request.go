package httpfetch

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Do sends the request newRequest builds, with Get's retries: a transient
// failure (a connection reset or refused, a timeout, 408, 429 or a 5xx) is
// retried with backoff, honouring Retry-After (cut to MaxRetryAfter when
// set), within Attempts and Budget. Any other answer is returned, its body
// unread, for the caller to read and close: a 200 as much as a 404, which
// is never retried. When the retries run out the error is an *Error
// wrapping the last *StatusError (or transport error), so it names the
// status.
//
// newRequest is called once an attempt, with the attempt's context, so a
// request with a body can be sent again. A request without a User-Agent is
// sent with UserAgent. PerAttempt bounds an attempt from its request to
// the returned body's Close (0 is DefaultPerAttempt); Options.MaxBytes is
// not used: the caller bounds what it reads.
func Do(ctx context.Context, newRequest func(context.Context) (*http.Request, error), o Options) (*http.Response, error) {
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
		resp, u, err := doOnce(ctx, newRequest, o)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, &Error{URL: u, Attempts: n, Err: err}
		}
		wait, transient := retryable(err)
		if !transient {
			return nil, &Error{URL: u, Attempts: n, Err: err}
		}
		wait = o.capRetryAfter(wait)
		if wait <= 0 {
			wait = delay
		}
		if n >= attempts || time.Since(start)+wait > budget {
			return nil, &Error{URL: u, Attempts: n, Transient: true, Err: err}
		}
		if o.Logf != nil {
			o.Logf("  %v; retrying in %s\n", err, wait.Round(time.Millisecond))
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, &Error{URL: u, Attempts: n, Err: err}
		case <-t.C:
		}
		delay *= 2
	}
}

// doOnce makes one attempt of Do: the response when it is not one to
// retry, else a *StatusError (with its Retry-After) or the transport's
// error. It also returns the request's URL, for the error.
func doOnce(ctx context.Context, newRequest func(context.Context) (*http.Request, error), o Options) (*http.Response, string, error) {
	per := o.PerAttempt
	if per <= 0 {
		per = DefaultPerAttempt
	}
	actx, cancel := context.WithTimeout(ctx, per)
	req, err := newRequest(actx)
	if err != nil {
		cancel()
		return nil, "", err
	}
	u := req.URL.String()
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", UserAgent)
	}
	c := o.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		cancel()
		return nil, u, err
	}
	switch code := resp.StatusCode; {
	case code == http.StatusRequestTimeout, code == http.StatusTooManyRequests, code >= 500:
		// Drain a little so the connection can be reused for the retry.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		return nil, u, &StatusError{URL: u, StatusCode: code, Status: resp.Status,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, u, nil
}

// cancelOnClose ends an attempt's context when its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
