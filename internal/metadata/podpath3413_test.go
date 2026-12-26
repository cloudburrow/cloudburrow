package metadata

import (
	"net/http"
	"net/netip"
	"testing"
)

// TestPodPathIsForRelayedPodsAlone (#3413): a path WithPodPath serves
// answers a pod its node's relay vouched for, with the pod's cluster and
// address and without the Metadata-Flavor header (Knative's exporters send
// none), and nobody else: a caller on this machine is refused as for any
// path the server does not have. Every other path keeps its rules.
func TestPodPathIsForRelayedPodsAlone(t *testing.T) {
	c, _ := testCreds(t)
	pod := netip.MustParseAddr("10.244.0.7")
	var gotCluster string
	var gotIP netip.Addr
	calls := 0
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).
		WithPodPath("/v1/traces", func(w http.ResponseWriter, _ *http.Request, cluster string, ip netip.Addr) {
			calls++
			gotCluster, gotIP = cluster, ip
			w.WriteHeader(http.StatusAccepted)
		}))
	post := func(client *http.Client, path string, flavor bool) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if flavor {
			req.Header.Set(FlavorHeader, FlavorValue)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	relayed := podClient(c.NodeRelayToken("cloudburrow-demo"), pod)
	if code := post(relayed, "/v1/traces", false); code != http.StatusAccepted || gotCluster != "cloudburrow-demo" || gotIP != pod {
		t.Errorf("a relayed pod = %d (cluster %q, pod %v)", code, gotCluster, gotIP)
	}
	if code := post(relayed, tokenPath, false); code != http.StatusForbidden {
		t.Errorf("a pod's token request without Metadata-Flavor = %d; want 403", code)
	}
	for _, flavor := range []bool{false, true} {
		if code := post(http.DefaultClient, "/v1/traces", flavor); code != http.StatusForbidden && code != http.StatusNotFound {
			t.Errorf("a caller on this machine (flavor %v) = %d; want a refusal", flavor, code)
		}
	}
	if calls != 1 {
		t.Errorf("the pod path was served %d times; want once, to the pod", calls)
	}
}
