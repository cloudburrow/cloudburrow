//go:build integration

package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// instanceCredential is the credential of a running instance's own account,
// for a test's calls of its service APIs, which refuse a call without one
// (#3413). It is what a command run beside `up` presents (cliOwnerToken): a
// short self-signed JWT, made again for each call, so a long test does not
// outlive it.
type instanceCredential struct {
	t   *testing.T
	cfg config.Config
}

// credentialOf is the credential of the instance args name (its --name and
// --state-dir among them), which `up` must have made already.
func credentialOf(t *testing.T, args ...string) instanceCredential {
	t.Helper()
	cfg, err := config.Load(config.Options{Args: args, Output: t.Output()})
	if err != nil {
		t.Fatal(err)
	}
	return instanceCredential{t: t, cfg: cfg}
}

func (c instanceCredential) Token() (*oauth2.Token, error) {
	tok := cliOwnerToken(c.cfg)
	if tok == "" {
		c.t.Errorf("no credential of instance %s in %s", c.cfg.Name, c.cfg.InstanceDir())
	}
	return &oauth2.Token{AccessToken: tok, TokenType: "Bearer", Expiry: time.Now().Add(time.Minute)}, nil
}

// client is an HTTP client presenting the credential.
func (c instanceCredential) client() *http.Client {
	return &http.Client{Transport: &oauth2.Transport{Source: c}}
}

// insecureCredential presents the credential on gRPC calls over the local
// plaintext ports.
type insecureCredential struct{ instanceCredential }

func (c insecureCredential) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	tok, err := c.Token()
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + tok.AccessToken}, nil
}

func (insecureCredential) RequireTransportSecurity() bool { return false }
