// Package apiauthtest gives tests a credential the process's apiauth check
// accepts, as `up` gives a client the instance's token (#3413). It must
// not be imported by non-test code (internal/archtest).
package apiauthtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sync"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	grpcmd "google.golang.org/grpc/metadata"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
)

var (
	once  sync.Once
	token string
)

// Token installs, once per process, a verifier that accepts one random
// token as well as whatever verifier the process already had, and returns
// that token.
func Token() string {
	once.Do(func() {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		token = "apiauthtest." + hex.EncodeToString(b)
		apiauth.AlsoAccept(token)
	})
	return token
}

// Bearer is the Authorization value of Token.
func Bearer() string { return "Bearer " + Token() }

// Set adds Token to r as its Authorization.
func Set(r *http.Request) *http.Request {
	r.Header.Set("Authorization", Bearer())
	return r
}

// perRPC sends Token on a connection without transport security, as a
// client of the local plaintext ports must.
type perRPC struct{}

func (perRPC) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	// A call that names its own credential sends that one alone, as a
	// test of what a given credential is answered needs.
	if md, ok := grpcmd.FromOutgoingContext(ctx); ok && len(md.Get("authorization")) > 0 {
		return nil, nil
	}
	return map[string]string{"authorization": Bearer()}, nil
}

func (perRPC) RequireTransportSecurity() bool { return false }

// PerRPC is Token as gRPC per-call credentials.
func PerRPC() credentials.PerRPCCredentials { return perRPC{} }

// DialOption is PerRPC as a dial option.
func DialOption() grpc.DialOption { return grpc.WithPerRPCCredentials(perRPC{}) }

// GRPC is DialOption as a Google client option, beside
// option.WithoutAuthentication and insecure transport credentials.
func GRPC() option.ClientOption { return option.WithGRPCDialOption(DialOption()) }

// REST is Token as a Google REST client's token source.
func REST() option.ClientOption {
	return option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: Token(), TokenType: "Bearer"}))
}

// Transport adds Token to every request base (nil: http.DefaultTransport)
// sends.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return roundTripper{base}
}

type roundTripper struct{ base http.RoundTripper }

func (t roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", Bearer())
	}
	return t.base.RoundTrip(r)
}

// Client is an HTTP client whose requests carry Token.
func Client() *http.Client { return &http.Client{Transport: Transport(nil)} }
