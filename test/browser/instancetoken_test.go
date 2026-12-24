//go:build browser

package browser

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2/google"
)

// instanceToken sends, on every call, an access token the instance minted
// for its own account, exchanged at its token endpoint for the ADC
// fixture's (CLOUDBURROW_TEST_CREDENTIALS) signed assertion, as a client on
// a developer's machine gets one from application default credentials:
// Secret Manager serves a payload only to a credential the instance issued
// (#3385), and the metadata server mints no token to a caller on this
// machine (#3388). A token is live for an hour; it is fetched again after
// half of that.
type instanceToken struct {
	mu  sync.Mutex
	tok string
	at  time.Time
}

func (c *instanceToken) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok == "" || time.Since(c.at) > 30*time.Minute {
		path := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CREDENTIALS"))
		if path == "" {
			return nil, fmt.Errorf("CLOUDBURROW_TEST_CREDENTIALS is not set: no token for Secret Manager's payloads")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		// The fixture's token_uri is the instance's own token endpoint.
		cfg, err := google.JWTConfigFromJSON(b, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return nil, fmt.Errorf("the ADC fixture: %w", err)
		}
		tok, err := cfg.TokenSource(ctx).Token()
		if err != nil || tok.AccessToken == "" {
			return nil, fmt.Errorf("the instance's token for the ADC fixture: %v", err)
		}
		c.tok, c.at = tok.AccessToken, time.Now()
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
