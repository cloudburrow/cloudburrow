package vertexai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc"
)

// TestRelayCallsTheContainerAsTheServiceAgent3445: the relay presents the
// project's Agent Platform service agent to a model's container, for the
// container's own URL, and nothing when no token is minted (IAM not
// enforced).
func TestRelayCallsTheContainerAsTheServiceAgent3445(t *testing.T) {
	var auth []string
	c := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Values("Authorization")
	}))
	defer c.Close()
	s := NewServerOn("127.0.0.1:0", nil)
	s.SetEndpoints(nil, func() string { return strings.TrimPrefix(c.URL, "http://") }, nil)
	call := func() {
		t.Helper()
		if _, err := s.forward(context.Background(), "p", "e", "http://aip-dm-1.default.cloudburrow.localhost/predict", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	call()
	if len(auth) != 0 {
		t.Errorf("with no minter the container got Authorization %q", auth)
	}
	s.SetInvokerToken(func(account, audience string) string { return account + " for " + audience })
	call()
	agent := ServiceAgent("p")
	if want := "Bearer " + agent + " for https://aip-dm-1.default.cloudburrow.localhost"; len(auth) != 1 || auth[0] != want {
		t.Errorf("the container got Authorization %q, want %q", auth, want)
	}
	if !strings.HasPrefix(agent, "service-") || !strings.HasSuffix(agent, "@"+aiplatformAgentDomain) {
		t.Errorf("the service agent is %q", agent)
	}
	s.SetInvokerToken(func(string, string) string { return "" })
	call()
	if len(auth) != 0 {
		t.Errorf("with IAM not enforced the container got Authorization %q", auth)
	}
}

// TestModelCreds3445: a gRPC call to a model's server carries the same.
func TestModelCreds3445(t *testing.T) {
	var _ grpc.DialOption = grpc.WithPerRPCCredentials(modelCreds(""))
	if m, err := modelCreds("").GetRequestMetadata(context.Background()); err != nil || len(m) != 0 {
		t.Errorf("no token: %v %v", m, err)
	}
	if m, err := modelCreds("Bearer x").GetRequestMetadata(context.Background()); err != nil || m["authorization"] != "Bearer x" {
		t.Errorf("a token: %v %v", m, err)
	}
}
