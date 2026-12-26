//go:build browser

package browser

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	grpcmd "google.golang.org/grpc/metadata"
)

// Every service API call must present a credential the instance issued, as
// every Google API requires one, or it is answered Google's 401
// UNAUTHENTICATED (#3413). The harness's clients present an access token
// the instance minted for its own account, exchanged at its token endpoint
// for the ADC fixture's (CLOUDBURROW_TEST_CREDENTIALS) signed assertion, as
// a client on a developer's machine gets one from application default
// credentials; the metadata server mints no token to a caller on this
// machine (#3388). A token is live for an hour; it is fetched again after
// half of that.
var owner struct {
	sync.Mutex
	tok string
	at  time.Time
}

// ownerToken is the instance's access token for its own account.
func ownerToken(ctx context.Context) (string, error) {
	owner.Lock()
	defer owner.Unlock()
	if owner.tok != "" && time.Since(owner.at) < 30*time.Minute {
		return owner.tok, nil
	}
	path := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CREDENTIALS"))
	if path == "" {
		return "", fmt.Errorf("CLOUDBURROW_TEST_CREDENTIALS is not set: every service API call needs the instance's credential (#3413)")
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
	tok, err := cfg.TokenSource(context.WithoutCancel(ctx)).Token()
	if err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("the instance's token for the ADC fixture: %v", err)
	}
	owner.tok, owner.at = tok.AccessToken, time.Now()
	return owner.tok, nil
}

// instanceBearer is ownerToken for a test, which fails without one.
func instanceBearer(t *testing.T) string {
	t.Helper()
	tok, err := ownerToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// instanceToken is the instance's token as a gRPC call's credential. A call
// whose context already carries an authorization (another principal, in
// the IAM tests) keeps its own.
type instanceToken struct{}

func (*instanceToken) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if md, ok := grpcmd.FromOutgoingContext(ctx); ok && len(md.Get("authorization")) > 0 {
		return map[string]string{}, nil
	}
	tok, err := ownerToken(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + tok}, nil
}

func (*instanceToken) RequireTransportSecurity() bool { return false }

// instanceGRPC is the option giving a gRPC client made without credentials
// (insecure transport, option.WithoutAuthentication) the instance's token.
func instanceGRPC() option.ClientOption {
	return option.WithGRPCDialOption(grpc.WithPerRPCCredentials(&instanceToken{}))
}

// instanceEmulator is a connection to the address in the emulator variable
// env that presents the instance's token, for a client that reads it: the
// Bigtable and Firestore clients dial it themselves with no credential, or
// Firestore's "Bearer owner", which the instance refuses (#3413). Given
// last, it takes the place of the client's own connection; each client
// gets its own, since Close closes it.
func instanceEmulator(t *testing.T, env string) option.ClientOption {
	t.Helper()
	addr := strings.TrimSpace(os.Getenv(env))
	if addr == "" {
		t.Fatalf("%s is not set", env)
	}
	addr = strings.TrimPrefix(strings.TrimPrefix(addr, "http://"), "https://")
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(&instanceToken{}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32), grpc.MaxCallSendMsgSize(math.MaxInt32)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return option.WithGRPCConn(conn)
}

// instanceTransport sends the instance's token on every HTTP request
// without a credential of its own: no Authorization, no access_token or
// oauth_token system parameter, and no signature (a signed URL is its own).
type instanceTransport struct{}

func (*instanceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !carriesCredential(r) {
		tok, err := ownerToken(r.Context())
		if err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// carriesCredential reports a request with a credential of its own.
func carriesCredential(r *http.Request) bool {
	q := r.URL.Query()
	return r.Header.Get("Authorization") != "" || q.Get("access_token") != "" || q.Get("oauth_token") != "" ||
		q.Get("X-Goog-Signature") != "" || q.Get("Signature") != ""
}

// instanceHTTP is an HTTP client presenting the instance's token.
var instanceHTTP = &http.Client{Transport: &instanceTransport{}}

// instanceREST is the option giving a REST client the instance's token, in
// place of option.WithoutAuthentication.
func instanceREST() option.ClientOption { return option.WithHTTPClient(instanceHTTP) }

// instanceRegistryAuth signs a registry client in with the instance's
// token, as gcloud's Docker credential helper does.
type instanceRegistryAuth struct{}

func (instanceRegistryAuth) Authorization() (*authn.AuthConfig, error) {
	tok, err := ownerToken(context.Background())
	if err != nil {
		return nil, err
	}
	return &authn.AuthConfig{Username: "oauth2accesstoken", Password: tok}, nil
}
