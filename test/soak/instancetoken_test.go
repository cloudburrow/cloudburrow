//go:build soak

package soak

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// instanceToken sends, on every call, an access token the instance minted
// for its own account, exchanged at its token endpoint for the ADC
// fixture's (CLOUDBURROW_TEST_CREDENTIALS) signed assertion, as a client on
// a developer's machine gets one from application default credentials:
// Secret Manager serves a payload only to a credential the instance issued
// (#3385), every other service API call needs one too (#3413), and the
// metadata server mints no token to a caller on this machine (#3388). A
// token is live for an hour; it is fetched again after half of that. A call
// that carries its own authorization keeps it.
type instanceToken struct {
	mu  sync.Mutex
	tok string
	at  time.Time
}

// owner is the one instanceToken every client of the run presents.
var owner = &instanceToken{}

func (c *instanceToken) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if md, ok := metadata.FromOutgoingContext(ctx); ok && len(md.Get("authorization")) > 0 {
		return nil, nil
	}
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + tok}, nil
}

func (c *instanceToken) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok == "" || time.Since(c.at) > 30*time.Minute {
		path := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CREDENTIALS"))
		if path == "" {
			return "", fmt.Errorf("CLOUDBURROW_TEST_CREDENTIALS is not set: no credential for the instance's APIs")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		// The fixture's token_uri is the instance's own token endpoint.
		cfg, err := google.JWTConfigFromJSON(b, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return "", fmt.Errorf("the ADC fixture: %w", err)
		}
		tok, err := cfg.TokenSource(ctx).Token()
		if err != nil || tok.AccessToken == "" {
			return "", fmt.Errorf("the instance's token for the ADC fixture: %v", err)
		}
		c.tok, c.at = tok.AccessToken, time.Now()
	}
	return c.tok, nil
}

func (*instanceToken) RequireTransportSecurity() bool { return false }

// RoundTrip sets the token on a request without its own Authorization.
func (c *instanceToken) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		tok, err := c.token(r.Context())
		if err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// ownerCreds is owner as a gRPC client's per-call credential.
func ownerCreds() option.ClientOption {
	return option.WithGRPCDialOption(grpc.WithPerRPCCredentials(owner))
}

// ownerHTTP is owner as a REST client's HTTP client.
func ownerHTTP() option.ClientOption {
	return option.WithHTTPClient(&http.Client{Transport: owner})
}

// ownerConn is a plaintext connection to addr presenting owner, for a
// client whose emulator variable makes it dial its own connection without
// a credential (Firestore's sends "Bearer owner", which is none): the
// connection given last is the one used.
func ownerConn(addr string) (option.ClientOption, error) {
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(owner))
	if err != nil {
		return nil, err
	}
	return option.WithGRPCConn(conn), nil
}
