package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/faultgate"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
	"github.com/cloudburrow/cloudburrow/internal/pubsubfront"
)

// Every service API call needs a credential the instance issued (#3413).
//
// useAPIAuth makes the instance's credentials the verifier of every port
// this process serves (internal/apiauth), and the owner's token the
// credential the instance's own callers present: the console's clients,
// its controllers and executors, and its calls of the fronts in the
// cluster. On Google those are the signed-in user (the console) and the
// services' own agents; here the instance's account is both (#3402).
//
// The owner's token is never sent to a URL a caller chose (a task's or a
// job's HTTP target, a push endpoint, a workflow's http step): it would
// lend the owner's rights to whoever named the URL. Only calls of the
// instance's own endpoints use these helpers.

// ownerTokens is the process's owner token, minted when first needed and
// again at half its life, so the log of issued tokens does not grow with
// every call.
var ownerTokens struct {
	sync.Mutex
	creds *metadata.Credentials
	tok   string
	at    time.Time
	// fallback is a token tests give (apiauthtest), when there are no
	// credentials.
	fallback func() string
}

// useAPIAuth sets the process's verifier and owner credential.
func useAPIAuth(creds *metadata.Credentials) {
	if creds == nil {
		return
	}
	apiauth.Use(func(_ context.Context, tok string) bool {
		_, ok := creds.BearerAccount(tok, time.Now())
		return ok
	})
	ownerTokens.Lock()
	ownerTokens.creds, ownerTokens.tok = creds, ""
	ownerTokens.Unlock()
	// The internal packages this process runs (internal/apiauth's
	// Instance and Agent forms) present the same: the owner's token for
	// the instance's own calls, a service agent's for an agent's.
	apiauth.UseSelf(&apiauth.Self{
		Instance: func(context.Context) string { return ownerToken() },
		Agent:    func(_ context.Context, email string) string { return serviceAgents.token(email) },
	})
}

// ownerToken is the instance's own access token, or "" before useAPIAuth.
//
// A fresh token's OnIssue hooks are told after the lock is released: the
// BigQuery and Firestore fronts' token pushes are hooks, and their own
// calls present this token, so telling them under the lock deadlocked
// every mint (#3413).
func ownerToken() string {
	ownerTokens.Lock()
	if ownerTokens.creds == nil {
		defer ownerTokens.Unlock()
		if ownerTokens.fallback != nil {
			return ownerTokens.fallback()
		}
		return ""
	}
	notify := func() {}
	if ownerTokens.tok == "" || time.Since(ownerTokens.at) > metadata.TokenTTL/2 {
		ownerTokens.tok, notify = ownerTokens.creds.MintOwnerAccessTokenThen(metadata.TokenTTL)
		ownerTokens.at = time.Now()
	}
	tok := ownerTokens.tok
	ownerTokens.Unlock()
	notify()
	return tok
}

// ownerPerRPC sends ownerToken on every gRPC call, over the local
// plaintext ports.
type ownerPerRPC struct{}

func (ownerPerRPC) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if tok := ownerToken(); tok != "" {
		return map[string]string{"authorization": "Bearer " + tok}, nil
	}
	return nil, nil
}

func (ownerPerRPC) RequireTransportSecurity() bool { return false }

// ownerDial is ownerToken as a gRPC dial option.
func ownerDial() grpc.DialOption { return grpc.WithPerRPCCredentials(ownerPerRPC{}) }

// ownerGRPC is ownerToken as a Google gRPC client's option, beside
// option.WithoutAuthentication and insecure transport credentials.
func ownerGRPC() option.ClientOption { return option.WithGRPCDialOption(ownerDial()) }

// ownerSource is ownerToken as an oauth2 token source.
type ownerSource struct{}

func (ownerSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{AccessToken: ownerToken(), TokenType: "Bearer", Expiry: time.Now().Add(time.Minute)}, nil
}

// ownerREST is ownerToken as a Google REST client's option, in place of
// option.WithoutAuthentication.
func ownerREST() option.ClientOption {
	return option.WithHTTPClient(ownerHTTP())
}

// ownerHTTP is an HTTP client presenting ownerToken.
func ownerHTTP() *http.Client { return &http.Client{Transport: bearerTransport{token: ownerToken}} }

// ownerHTTPWith is c (nil: none) presenting ownerToken, with c's timeout
// and transport.
func ownerHTTPWith(c *http.Client) *http.Client {
	if c == nil {
		return ownerHTTP()
	}
	cp := *c
	cp.Transport = bearerTransport{token: ownerToken, base: c.Transport}
	return &cp
}

// withOwner sets ownerToken on r, unless r already has an Authorization.
func withOwner(r *http.Request) *http.Request {
	if r.Header.Get("Authorization") == "" {
		if tok := ownerToken(); tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return r
}

// cliOwnerToken is the instance's own credential for a command run beside
// its `up` rather than in it (stop's Firestore export): a self-signed JWT
// of the instance's account, signed with the instance's key, which `up`'s
// check accepts without a record of it (metadata.BearerAccount), as Google
// accepts a service account's self-signed JWT. An access token minted here
// would be in this process's log of issued tokens alone, which `up` never
// reads. "" when the credentials cannot be read.
func cliOwnerToken(cfg config.Config) string {
	creds, err := metadata.LoadOrCreate(cfg.InstanceDir(), cfg.DefaultProject(), tokenURI(cfg))
	if err != nil || creds.Email == "" {
		return ""
	}
	tok, err := creds.MintIDTokenClaims(map[string]any{"iss": creds.Email, "sub": creds.Email}, time.Now(), 10*time.Minute)
	if err != nil {
		return ""
	}
	return tok
}

// ownerTokenSource is ownerSource for a caller wanting an oauth2 one.
func ownerTokenSource() oauth2.TokenSource { return ownerSource{} }

// frontQuery reports a question a front in the cluster asks the host on
// the Resource Manager port, which is served without a credential
// (#3413). The fronts hold no credential of the instance's, and none of
// these needs one:
//   - iam:check, credentials:check, credentials:actAs: each judges the
//     bearer credential (or the account) it is handed;
//   - services:disabled, orgpolicy:effective, orgpolicy:custom: whether
//     an API is enabled, and a project's policies, which every call of
//     the service answers by refusing or not;
//   - apikeys:check: whether an API key it is handed is live and allowed;
//   - faults, faults:decide: the admin's fault rules, so a front fails a
//     call as the admin asked (the admin API writes them);
//   - pubsub:pushToken: a push subscription's OIDC token, for the key `up`
//     gave the Pub/Sub front alone (pushauth.go).
func frontQuery(r *http.Request) bool {
	switch r.URL.Path {
	case iamcheck.Path, iamcheck.CredentialPath, iamcheck.ActAsPath,
		apienable.Path, apienable.KeyPath, orgpolicy.Path, orgpolicy.CustomPath,
		pubsubfront.PushTokenPath:
		return true
	}
	return faultgate.IsPath(r.URL.Path)
}

// runnerAuth checks the credential on a runner the CLI hosts for the
// BigQuery front (the ONNX runner, the TensorFlow converter, the Spark
// runner, the TimesFM broker; #3413). They are CloudBurrow's own APIs, not
// Google's, but a pod reaches them through cloudburrow-host and they run
// work, so they take only a credential the instance issued: the front's
// pod token, the host's owner token. open names a readiness path served
// without one (nil: none). A refusal is Google's 401 for BigQuery, the API
// they serve.
func runnerAuth(h http.Handler, open func(*http.Request) bool) http.Handler {
	return apiauth.Wrap(h, apiauth.Options{Service: "bigquery.googleapis.com", Open: open})
}
