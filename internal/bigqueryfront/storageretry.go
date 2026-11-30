package bigqueryfront

import (
	"errors"
	"net"
	"net/http"
	"time"
)

// The front's reads of the instance's Cloud Storage (gcsload.go) go to
// its in-cluster Service, which has no address to send them to while the
// storage pod is not ready: a dial is refused. In main's run 46370230558
// (localai 5/9, 2026-11-30) the pod left its Service for a few seconds,
// its readiness probe held up behind a refresh from the host
// (internal/hostsnap), and CREATE MODEL's read of a model the test had
// just uploaded was refused at once and answered 404 notFound:
// TestBigQueryMLImportedONNXModelOverImages.
//
// Google's own clients of Cloud Storage retry a transient network
// failure with exponential backoff
// (https://cloud.google.com/storage/docs/retry-strategy), and BigQuery,
// reading a load's or a model's objects, does not fail a job on a blip of
// its own network, so the front's reads retry too: a request that was
// never sent, because its dial failed (refused, unreachable, or
// unanswered), is sent again, storageRetryFirst apart, doubled up to
// storageRetryMax, for as long as storageRetryFor and the request's
// context allow. Nothing reached Cloud
// Storage, so sending it again is safe whatever its method. A failure
// after the dial is not retried here: the server may have acted on it.

// storageRetryFor is how long a read whose dial fails is tried for:
// longer than a storage pod takes to become ready again, or to be
// replaced by a rollout.
var storageRetryFor = 30 * time.Second

// storageRetryFirst is the wait before the second try; it doubles after
// each, up to storageRetryMax.
var storageRetryFirst = 100 * time.Millisecond

const storageRetryMax = 2 * time.Second

// storageTransport is the transport of the front's Cloud Storage reads,
// under storageRetry: the instance's own service, never through a proxy,
// and a bounded dial.
var storageTransport = &http.Transport{
	Proxy:               nil,
	DialContext:         (&net.Dialer{Timeout: serviceDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConnsPerHost: 8,
	IdleConnTimeout:     idleConnTimeout,
}

// storageRetry sends a request through next again while its dial fails,
// as above.
type storageRetry struct {
	next http.RoundTripper
}

func (s storageRetry) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline := time.Now().Add(storageRetryFor)
	wait := storageRetryFirst
	for attempt := 1; ; attempt++ {
		resp, err := s.next.RoundTrip(req)
		if err == nil || !dialFailed(err) || time.Now().Add(wait).After(deadline) {
			if err != nil && attempt > 1 {
				logFront("bigquery front: Cloud Storage %s %s: %d tries failed: %v", req.Method, req.URL.Path, attempt, err)
			}
			return resp, err
		}
		if attempt == 1 {
			logFront("bigquery front: Cloud Storage %s %s: %v; trying again", req.Method, req.URL.Path, err)
		}
		// A body the transport read is gone: send a new copy.
		if req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				return nil, err
			}
			body, berr := req.GetBody()
			if berr != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
		t := time.NewTimer(wait)
		select {
		case <-req.Context().Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
		wait = min(2*wait, storageRetryMax)
	}
}

// dialFailed is whether err is a failure to connect, before anything of
// the request was sent.
func dialFailed(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}
