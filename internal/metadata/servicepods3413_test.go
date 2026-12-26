package metadata

import (
	"context"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

// TestServicePodsAreMintedServiceTokens (#3413): a pod the resolver names
// one of the instance's own services is minted its node's account's token
// marked as a service's; a workload pod with an account of its own, and
// any other pod, is minted an ordinary one; neither is ever the owner's.
func TestServicePodsAreMintedServiceTokens(t *testing.T) {
	c, _ := testCreds(t)
	const sa = "runner@demo.iam.gserviceaccount.com"
	front := netip.MustParseAddr("10.244.0.5")
	workload := netip.MustParseAddr("10.244.0.7")
	other := netip.MustParseAddr("10.244.0.8")
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).
		WithPods(func(_ context.Context, _ string, ip netip.Addr) (string, bool) { return sa, ip == workload }).
		WithServicePods(func(_ context.Context, _ string, ip netip.Addr) bool { return ip == front || ip == workload }))
	tok := c.NodeRelayToken("cloudburrow-demo")
	for _, tc := range []struct {
		pod     netip.Addr
		email   string
		service bool
	}{
		{front, DefaultComputeAccount("demo"), true},
		{workload, sa, false},
		{other, DefaultComputeAccount("demo"), false},
	} {
		code, body, err := metaGet(t, podClient(tok, tc.pod), addr, "169.254.169.254", tokenPath)
		if err != nil || code != http.StatusOK {
			t.Fatalf("pod %s: token = %d %q %v", tc.pod, code, body, err)
		}
		h := TokenHash(tokenFrom(t, body))
		found := false
		for _, it := range c.LiveTokens(time.Now()) {
			if it.Hash != h {
				continue
			}
			found = true
			if it.Email != tc.email || it.Service != tc.service || it.Owner {
				t.Errorf("pod %s: token logged as %q service %v owner %v; want %q service %v, never the owner's",
					tc.pod, it.Email, it.Service, it.Owner, tc.email, tc.service)
			}
		}
		if !found {
			t.Errorf("pod %s: its token is not logged", tc.pod)
		}
	}
}

// TestServicePodsGetServiceAgentTokens (#3413): one of the instance's own
// service pods may ask for a Google service agent's token, which a front
// acting as the agent presents; a workload pod, any other pod, and a name
// that is not a service agent's get Google's 404.
func TestServicePodsGetServiceAgentTokens(t *testing.T) {
	c, _ := testCreds(t)
	const sa = "runner@demo.iam.gserviceaccount.com"
	const agent = "service-123@gs-project-accounts.iam.gserviceaccount.com"
	front := netip.MustParseAddr("10.244.0.5")
	workload := netip.MustParseAddr("10.244.0.7")
	other := netip.MustParseAddr("10.244.0.8")
	var asked []string
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).
		WithPods(func(_ context.Context, _ string, ip netip.Addr) (string, bool) { return sa, ip == workload }).
		WithServicePods(func(_ context.Context, _ string, ip netip.Addr) bool { return ip == front || ip == workload }).
		WithAgentTokens(func(email string) string { asked = append(asked, email); return "agent-token" }))
	tok := c.NodeRelayToken("cloudburrow-demo")
	path := func(email string) string { return "/computeMetadata/v1/instance/service-accounts/" + email + "/token" }
	code, body, err := metaGet(t, podClient(tok, front), addr, "169.254.169.254", path(agent))
	if err != nil || code != http.StatusOK || tokenFrom(t, body) != "agent-token" {
		t.Fatalf("a service pod's agent token = %d %q %v", code, body, err)
	}
	for _, tc := range []struct {
		pod   netip.Addr
		email string
	}{
		{workload, agent},
		{other, agent},
		{front, "someone@demo.iam.gserviceaccount.com"},
		{front, sa},
	} {
		if code, body, _ := metaGet(t, podClient(tok, tc.pod), addr, "169.254.169.254", path(tc.email)); code != http.StatusNotFound {
			t.Errorf("pod %s asking for %s = %d %q; want 404", tc.pod, tc.email, code, body)
		}
	}
	if len(asked) != 1 || asked[0] != agent {
		t.Errorf("minted for %q; want the one agent", asked)
	}
	for email, want := range map[string]bool{
		agent: true,
		"service-1@gcp-sa-pubsub.iam.gserviceaccount.com":                true,
		"bqcx-1-abcd@gcp-sa-bigquery-condel.iam.gserviceaccount.com":     true,
		"runner@demo.iam.gserviceaccount.com":                            false,
		"158150897140-compute@developer.gserviceaccount.com":             false,
		"service-1@gs-project-accounts.iam.gserviceaccount.com.evil.com": false,
	} {
		if IsServiceAgentEmail(email) != want {
			t.Errorf("IsServiceAgentEmail(%q) = %v", email, !want)
		}
	}
}
