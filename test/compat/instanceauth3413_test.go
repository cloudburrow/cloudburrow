//go:build compat

package compat

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// Every service API call needs a credential the instance issued (#3413),
// as every Google API needs one. The harness's clients present the
// instance's own access token, the one instanceToken holds, through the
// helpers below; they need no test or harness, so a client built in any
// helper presents it. A call that already carries an Authorization (a test
// acting as another principal, or checking a forged credential) keeps its
// own: the helpers add the instance's only where there is none. A test
// that checks what a caller without a credential is answered builds its
// client with option.WithoutAuthentication() alone, or makes the call with
// noCredential's context.

type noCredentialKey struct{}

// noCredential is ctx for a call that presents no credential through the
// helpers below, for a test that checks what such a caller is answered.
func noCredential(ctx context.Context) context.Context {
	return context.WithValue(ctx, noCredentialKey{}, true)
}

func sendsNoCredential(ctx context.Context) bool {
	v, _ := ctx.Value(noCredentialKey{}).(bool)
	return v
}

// mintInstanceToken is the instance's access token for the credentials
// fixture at path, from the cache instanceToken keeps, minted again after
// half its life.
func mintInstanceToken(ctx context.Context, path string) (string, error) {
	ownerTokens.Lock()
	defer ownerTokens.Unlock()
	if c, ok := ownerTokens.m[path]; ok && time.Since(c.at) < 30*time.Minute {
		return c.tok, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	creds, err := google.CredentialsFromJSON(ctx, b, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return "", fmt.Errorf("the ADC fixture: %w", err)
	}
	tok, err := creds.TokenSource.Token()
	if err != nil {
		return "", fmt.Errorf("the instance's token for the ADC fixture: %w", err)
	}
	if tok.AccessToken == "" {
		return "", fmt.Errorf("the instance's token for the ADC fixture is empty")
	}
	if ownerTokens.m == nil {
		ownerTokens.m = map[string]ownerToken{}
	}
	ownerTokens.m[path] = ownerToken{tok: tok.AccessToken, at: time.Now()}
	return tok.AccessToken, nil
}

// theInstanceToken is mintInstanceToken for the fixture the environment
// names.
func theInstanceToken(ctx context.Context) (string, error) {
	path := strings.TrimSpace(os.Getenv(EnvCredentials))
	if path == "" {
		return "", fmt.Errorf("%s is not set: every API call needs the instance's credential (#3413); run `cloudburrow env` against a running instance", EnvCredentials)
	}
	return mintInstanceToken(ctx, path)
}

// instanceRPCCreds is the instance's token as a gRPC per-call credential
// over the plaintext transport, for a call whose context carries no
// authorization of its own.
type instanceRPCCreds struct{}

func (instanceRPCCreds) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if md, ok := metadata.FromOutgoingContext(ctx); sendsNoCredential(ctx) || ok && len(md.Get("authorization")) > 0 {
		return nil, nil
	}
	tok, err := theInstanceToken(context.Background())
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + tok}, nil
}

func (instanceRPCCreds) RequireTransportSecurity() bool { return false }

// instanceGRPC is the option that makes a gRPC client built with
// option.WithoutAuthentication() and the plaintext transport present the
// instance's token.
func instanceGRPC() option.ClientOption {
	return option.WithGRPCDialOption(grpc.WithPerRPCCredentials(instanceRPCCreds{}))
}

// instanceDialOption is instanceGRPC as a grpc.DialOption, for a
// connection dialled by hand.
func instanceDialOption() grpc.DialOption {
	return grpc.WithPerRPCCredentials(instanceRPCCreds{})
}

// instanceConn is a plaintext connection to addr that presents the
// instance's token, as option.WithGRPCConn, for a client that dials its
// emulator host itself: Firestore's sends "Bearer owner", which is no
// credential, and Bigtable's none. A WithGRPCConn after theirs replaces
// it. The connection is closed when the test ends.
func instanceConn(t testing.TB, addr string) option.ClientOption {
	t.Helper()
	if i := strings.Index(addr, "://"); i >= 0 {
		addr = addr[i+3:]
	}
	conn, err := grpc.NewClient("passthrough:///"+strings.TrimSuffix(addr, "/"),
		grpc.WithTransportCredentials(insecure.NewCredentials()), instanceDialOption(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32), grpc.MaxCallSendMsgSize(math.MaxInt32)))
	if err != nil {
		t.Fatalf("dialling %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return option.WithGRPCConn(conn)
}

// instanceRoundTripper sets the instance's token on a request that carries
// no credential of its own: none in Authorization or the system parameters,
// and no signed URL's signature.
type instanceRoundTripper struct{ rt http.RoundTripper }

func (i instanceRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	if sendsNoCredential(r.Context()) || r.Header.Get("Authorization") != "" || q.Get("access_token") != "" ||
		q.Get("oauth_token") != "" || q.Get("X-Goog-Signature") != "" || q.Get("Signature") != "" {
		return i.base().RoundTrip(r)
	}
	tok, err := theInstanceToken(r.Context())
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return i.base().RoundTrip(r)
}

func (i instanceRoundTripper) base() http.RoundTripper {
	if i.rt != nil {
		return i.rt
	}
	return http.DefaultTransport
}

// instanceHTTP is an HTTP client that presents the instance's token, for
// a REST client (instanceREST) and for raw calls of a service port.
var instanceHTTP = &http.Client{Transport: instanceRoundTripper{}}

// instanceREST is the option that makes a REST client present the
// instance's token, in place of option.WithoutAuthentication(): a request
// that sets its own Authorization keeps it.
func instanceREST() option.ClientOption {
	return option.WithHTTPClient(instanceHTTP)
}

// instanceHTTPOver is instanceHTTP over rt, for a client with its own
// transport.
func instanceHTTPOver(rt http.RoundTripper) *http.Client {
	return &http.Client{Transport: instanceRoundTripper{rt}}
}

// instanceOAuth2 is the instance's token as an oauth2.TokenSource, for a
// connector's Admin API calls: each Token is the cached token, minted again
// after half its life, so it stays live for at least as long as it says.
type instanceOAuth2 struct{}

func (instanceOAuth2) Token() (*oauth2.Token, error) {
	tok, err := theInstanceToken(context.Background())
	if err != nil {
		return nil, err
	}
	return &oauth2.Token{AccessToken: tok, TokenType: "Bearer", Expiry: time.Now().Add(25 * time.Minute)}, nil
}

// instanceRegistryAuth signs a registry client in with the instance's
// token, as oauth2accesstoken, the way gcloud's Docker credential helper
// does.
type instanceRegistryAuth struct{}

func (instanceRegistryAuth) Authorization() (*authn.AuthConfig, error) {
	tok, err := theInstanceToken(context.Background())
	if err != nil {
		return nil, err
	}
	return &authn.AuthConfig{Username: "oauth2accesstoken", Password: tok}, nil
}
