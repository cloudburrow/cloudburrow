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
