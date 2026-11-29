package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// fetchAttempts is how many times getRetrying asks a server that answers
// it is busy (429, 502, 503 or 504) before it gives up.
const fetchAttempts = 6

// fetchBackoff is getRetrying's wait before its second attempt, doubled
// before each later one, unless the server's Retry-After asks for longer
// (up to maxRetryAfter).
var fetchBackoff = 2 * time.Second

const maxRetryAfter = time.Minute

// getRetrying GETs url with c, asking again, after Retry-After or a
// doubling backoff, while the server answers that it is busy: Maven
// Central answers 429 Too Many Requests to many fetches at once from one
// network (#2276), as a CI's parallel jobs make. Any other answer is the
// caller's, as is a 200's body to close.
func getRetrying(ctx context.Context, c *http.Client, url string) (*http.Response, error) {
	wait := fetchBackoff
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		default:
			return resp, nil
		}
		if attempt == fetchAttempts {
			resp.Body.Close()
			return nil, fmt.Errorf("%s answered %s, %d times", url, resp.Status, attempt)
		}
		d := wait
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && time.Duration(s)*time.Second > d {
			d = min(time.Duration(s)*time.Second, maxRetryAfter)
		}
		resp.Body.Close()
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		wait *= 2
	}
}
