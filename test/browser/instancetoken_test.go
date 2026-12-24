//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// instanceToken sends, on every call, an access token the instance's
// metadata server (CLOUDBURROW_TEST_METADATA) minted for its own account, as
// a workload's client library gets one: Secret Manager serves a payload only
// to a credential the instance issued (#3385). A token is live for an hour;
// it is fetched again after half of that.
type instanceToken struct {
	mu  sync.Mutex
	tok string
	at  time.Time
}

func (c *instanceToken) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok == "" || time.Since(c.at) > 30*time.Minute {
		addr := strings.TrimPrefix(strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_METADATA")), "http://")
		if addr == "" {
			return nil, fmt.Errorf("CLOUDBURROW_TEST_METADATA is not set: no token for Secret Manager's payloads")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var body struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.AccessToken == "" {
			return nil, fmt.Errorf("metadata server token: %v (status %d)", err, resp.StatusCode)
		}
		c.tok, c.at = body.AccessToken, time.Now()
	}
	return map[string]string{"authorization": "Bearer " + c.tok}, nil
}

func (*instanceToken) RequireTransportSecurity() bool { return false }

// instanceTransport sends the instance's token (see instanceToken) on every
// HTTP request without an Authorization of its own: the methods that answer
// credential material need one (#3386).
type instanceTransport struct{ tok instanceToken }

func (t *instanceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		md, err := t.tok.GetRequestMetadata(r.Context())
		if err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", md["authorization"])
	}
	return http.DefaultTransport.RoundTrip(r)
}
