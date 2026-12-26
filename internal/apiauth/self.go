package apiauth

import (
	"context"
	"net/http"
	"sync"

	"google.golang.org/grpc/credentials"
)

// The instance's own calls of its own endpoints (#3413).
//
// Every service port refuses a call without a credential the instance
// issued, the instance's own code included. Its code calls its endpoints
// from three kinds of process, and each presents what Google's own
// services present in that place:
//
//   - `up` itself (controllers, executors, the console's clients, seed and
//     state load, an in-process service calling another): the instance's
//     own credential, the owner's token (cmd/cloudburrow's ownerToken),
//     which up sets with UseSelf. Before #3413 these calls sent nothing,
//     which every service served as the instance's own account.
//   - a front in the cluster (Cloud Storage, the call fronts, Pub/Sub's,
//     BigQuery's): its pod's token from the metadata server (PodToken),
//     which the server mints as one of the instance's own services'
//     (metadata.IssuedToken.Service) for the instance's service pods;
//   - a CLI command beside `up` (stop's Firestore export): a self-signed
//     JWT of the instance's account (cmd/cloudburrow's cliOwnerToken).
//
// Where Google documents that a product calls another API as a service
// agent and leaves the decision to that API's IAM, the call presents the
// agent's own token (AgentToken), never the instance's.
//
// InstanceToken, InstanceDial, InstancePerRPC, InstanceTransport and the
// Agent forms are the one way the instance's code gets a credential for
// these calls; internal/archtest fails a client of an instance port built
// without one. None of them ever sends a credential to a host a caller
// named (a push endpoint, a task's URL): the transports add it only for the
// instance's own hosts they are given.

// Self is the process's own credential source.
type Self struct {
	// Instance is the instance's own credential, "" for none.
	Instance func(ctx context.Context) string
	// Agent is a token for the service agent email, "" for none.
	Agent func(ctx context.Context, email string) string
}

var self struct {
	sync.RWMutex
	s *Self
}

// UseSelf makes s the process's credential source: `up` and the CLI set
// it; a front in the cluster leaves it unset and presents its pod's.
// UseSelf(nil) restores the pod's.
func UseSelf(s *Self) {
	self.Lock()
	self.s = s
	self.Unlock()
}

func currentSelf() *Self {
	self.RLock()
	defer self.RUnlock()
	return self.s
}

type agentKey struct{}

// AsAgent is ctx for a call the instance makes as the service agent email
// (Cloud Storage's agent using a CMEK key, #3413): the Instance forms
// present the agent's token (AgentToken) for it, so the called API's IAM
// judges the agent, as on Google. Where there is no agent token they
// present the instance's.
func AsAgent(ctx context.Context, email string) context.Context {
	if email == "" {
		return ctx
	}
	return context.WithValue(ctx, agentKey{}, email)
}

// InstanceToken is the instance's own credential in this process: the one
// UseSelf set, else the pod's (PodToken); "" when there is none. A call
// made AsAgent presents the agent's token instead, when there is one.
func InstanceToken(ctx context.Context) string {
	if email, _ := ctx.Value(agentKey{}).(string); email != "" {
		if t := AgentToken(ctx, email); t != "" {
			return t
		}
	}
	if s := currentSelf(); s != nil && s.Instance != nil {
		return s.Instance(ctx)
	}
	return PodToken(ctx)
}

// AgentToken is a token for the service agent email in this process: the
// source UseSelf set, else the pod's metadata server's for that agent
// (podAgentToken), which mints one only for the instance's own service
// pods; "" when there is none.
func AgentToken(ctx context.Context, email string) string {
	if email == "" {
		return ""
	}
	if s := currentSelf(); s != nil {
		if s.Agent == nil {
			return ""
		}
		return s.Agent(ctx, email)
	}
	return podAgentToken(ctx, email)
}

// tokenPerRPC sends tok's token on every gRPC call, over the instance's
// plaintext ports.
type tokenPerRPC struct {
	tok func(ctx context.Context) string
}

func (p tokenPerRPC) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	if t := p.tok(ctx); t != "" {
		return map[string]string{"authorization": "Bearer " + t}, nil
	}
	return nil, nil
}

func (tokenPerRPC) RequireTransportSecurity() bool { return false }

// tokenTransport adds tok's token to a request without an Authorization of
// its own whose host is one of hosts.
type tokenTransport struct {
	base  http.RoundTripper
	hosts map[string]bool
	tok   func(ctx context.Context) string
}

// CloseIdleConnections closes base's, as http.Client.CloseIdleConnections
// asks of its transport.
func (t tokenTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" && t.hosts[hostKey(r.URL.Host)] {
		if tok := t.tok(r.Context()); tok != "" {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return t.base.RoundTrip(r)
}

// AgentPerRPC presents the service agent email's token (AgentToken) on
// every call; use it as a call option (grpc.PerRPCCredsCallOption) on a
// connection made with no credential of its own, or as a dial option on one
// used for that agent alone.
func AgentPerRPC(email string) credentials.PerRPCCredentials {
	return tokenPerRPC{tok: func(ctx context.Context) string { return AgentToken(ctx, email) }}
}

// AgentTransport is InstanceTransport presenting the service agent
// email's token.
func AgentTransport(base http.RoundTripper, email string, hosts ...string) http.RoundTripper {
	return newTokenTransport(base, func(ctx context.Context) string { return AgentToken(ctx, email) }, hosts)
}

// InstanceHTTP is c (nil: a client with no timeout) presenting the
// instance's credential to hosts.
func InstanceHTTP(c *http.Client, hosts ...string) *http.Client {
	if c == nil {
		c = &http.Client{}
	}
	cp := *c
	cp.Transport = InstanceTransport(c.Transport, hosts...)
	return &cp
}
