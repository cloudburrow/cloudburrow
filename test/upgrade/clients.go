//go:build upgrade

// Package upgrade checks that state an older CloudBurrow release wrote
// still loads in this one (#1605): a persistent instance's state directory,
// and a `state save` archive. See docs/install.md, "Upgrading".
//
// Every client here is built from an endpoint the instance's `cloudburrow
// env` printed, and refuses to start without one, so none can fall back
// to Google's.
package upgrade

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// env is what `cloudburrow env` exported, parsed. It is never printed: it
// can hold the admin token and database passwords.
type env map[string]string

// readEnv runs `cloudburrow env` with args and parses its exports.
func readEnv(t *testing.T, bin string, args ...string) env {
	t.Helper()
	out, err := exec.Command(bin, append([]string{"env"}, args...)...).Output()
	if err != nil {
		t.Fatalf("%s env: %v", bin, err)
	}
	e := env{}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "export ")
		if !ok {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if i := strings.Index(v, "  #"); i >= 0 {
			v = v[:i]
		}
		e[k] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return e
}

// need returns the variable, or fails: an empty endpoint must never let a
// client choose Google's default.
func (e env) need(t *testing.T, name string) string {
	t.Helper()
	v := e[name]
	if v == "" {
		t.Fatalf("cloudburrow env exported no %s", name)
	}
	return v
}

// grpcOpts are the options of a gRPC client of a plaintext local endpoint,
// presenting the instance's token: every service API call needs a
// credential the instance issued (#3413), as every Google API does.
func (e env) grpcOpts(t *testing.T, addr string) []option.ClientOption {
	t.Helper()
	if addr == "" {
		t.Fatal("empty endpoint")
	}
	return []option.ClientOption{
		option.WithEndpoint(addr),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		e.grpcCreds(),
	}
}

// grpcCreds is the instance's token as a gRPC client's per-call credential.
func (e env) grpcCreds() option.ClientOption {
	return option.WithGRPCDialOption(grpc.WithPerRPCCredentials(&instanceCreds{e: e}))
}

// grpcConn is a plaintext connection to addr presenting the instance's
// token, for a client whose emulator variable makes it dial its own
// connection without one (Firestore's sends "Bearer owner", no credential;
// Bigtable's sends none): the connection given last is the one used.
func (e env) grpcConn(t *testing.T, addr string) option.ClientOption {
	t.Helper()
	if addr == "" {
		t.Fatal("empty endpoint")
	}
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(&instanceCreds{e: e}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return option.WithGRPCConn(conn)
}

// instanceCreds sends, on every call without its own authorization, an
// access token the instance whose `cloudburrow env` e is minted, fetched on
// the first call: after an upgrade the new build's instance, which must
// issue it, answers, as each phase reads its own env and builds its own
// clients. One of an older release (checksNoCredential) that mints none
// sends none. A token is live for an hour; it is fetched again after half
// of that.
type instanceCreds struct {
	e    env
	base http.RoundTripper // nil: http.DefaultTransport
	mu   sync.Mutex
	tok  string
	at   time.Time
}

func (c *instanceCreds) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || c.tok == "" && c.e[checksNoCredential] == "" || time.Since(c.at) > 30*time.Minute {
		tok, err := c.e.mintToken(ctx)
		if err != nil {
			if c.e[checksNoCredential] == "" {
				return "", err
			}
			// An older release checks no credential: a call to it is sent
			// without one if it mints none.
			tok = ""
		}
		c.tok, c.at = tok, time.Now()
	}
	return c.tok, nil
}

// checksNoCredential marks the env of an instance an older release runs,
// which checks no credential on a service API (before #3413): a token it
// cannot mint is not a failure there. It is no variable `env` exports.
const checksNoCredential = "\x00older-release"

func (c *instanceCreds) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if md, ok := metadata.FromOutgoingContext(ctx); ok && len(md.Get("authorization")) > 0 {
		return nil, nil
	}
	tok, err := c.token(ctx)
	if err != nil || tok == "" {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + tok}, nil
}

func (*instanceCreds) RequireTransportSecurity() bool { return false }

// RoundTrip sets the instance's token on a request without its own
// Authorization.
func (c *instanceCreds) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		tok, err := c.token(r.Context())
		if err != nil {
			return nil, err
		}
		if tok != "" {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	if c.base != nil {
		return c.base.RoundTrip(r)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// mintToken is an access token the instance mints for its own account,
// for the ADC fixture `cloudburrow env` names (its signed assertion, at the
// fixture's token_uri, the instance's token endpoint), as a client on a
// developer's machine gets one: the metadata server mints no token to a
// caller on this machine (#3388).
func (e env) mintToken(ctx context.Context) (string, error) {
	path := e["GOOGLE_APPLICATION_CREDENTIALS"]
	if path == "" {
		return "", fmt.Errorf("cloudburrow env exported no GOOGLE_APPLICATION_CREDENTIALS: no credential for the instance's APIs")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	cfg, err := google.JWTConfigFromJSON(b, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return "", fmt.Errorf("the ADC fixture: %w", err)
	}
	tok, err := cfg.TokenSource(ctx).Token()
	if err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("the instance's token for the ADC fixture: %v", err)
	}
	return tok.AccessToken, nil
}

// secretOpts are the Secret Manager client's grpcOpts: it serves a payload
// only to a credential the instance minted (#3385). An older release
// ignores it.
func (e env) secretOpts(t *testing.T) []option.ClientOption {
	t.Helper()
	return e.grpcOpts(t, e.need(t, "CLOUDBURROW_SECRETMANAGER_ENDPOINT"))
}

// httpOpts are the options of a REST client of a local endpoint, whose
// HTTP client presents the instance's token.
func (e env) httpOpts(t *testing.T, base string) []option.ClientOption {
	t.Helper()
	if base == "" {
		t.Fatal("empty endpoint")
	}
	hc := &http.Client{Transport: &instanceCreds{e: e}}
	t.Cleanup(hc.CloseIdleConnections)
	return []option.ClientOption{option.WithEndpoint(base), option.WithHTTPClient(hc)}
}

// result is one service's outcome, for the report the test logs.
type result struct {
	service string
	err     error
}

func (r result) String() string {
	if r.err == nil {
		return r.service + ": ok"
	}
	return fmt.Sprintf("%s: %v", r.service, r.err)
}

func check(ctx context.Context, results *[]result, service string, f func(ctx context.Context) error) {
	*results = append(*results, result{service, f(ctx)})
}
