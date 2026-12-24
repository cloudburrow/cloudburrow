package metadata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// An earlier release's account host label (#3388) is the unkeyed hash it
// was, is registered only for its own account, and is answered only for a
// pod its node's relay vouched for, through the pod resolver: never as a
// request's Host, from this machine or from a pod.
func TestLegacyAccountHostsOnlyThroughThePodsChannel(t *testing.T) {
	const sa = "legacy-run@demo.iam.gserviceaccount.com"
	legacy := LegacyAccountHostLabel(sa)
	// v1.0.3's formula: the prefix and 16 hex digits of the SHA-256 of
	// the lowercased email.
	sum := sha256.Sum256([]byte(sa))
	if legacy != AccountHostPrefix+hex.EncodeToString(sum[:])[:16] {
		t.Fatalf("legacy label %q", legacy)
	}
	if LegacyAccountHostLabel("Legacy-Run@demo.iam.gserviceaccount.com") != legacy {
		t.Error("the legacy label is not case-insensitive")
	}
	if RegisterLegacyAccountHost(legacy, "other@demo.iam.gserviceaccount.com") || RegisterLegacyAccountHost("cloudburrow-sa-0123456789abcdef", sa) {
		t.Fatal("a label was registered for an account it is not the legacy label of")
	}
	if !RegisterLegacyAccountHost(legacy, sa) {
		t.Fatal("the legacy label was not registered")
	}
	if got, ok := LegacyAccountHost(legacy); !ok || got != sa {
		t.Fatalf("LegacyAccountHost = %q %v", got, ok)
	}

	c, _ := testCreds(t)
	pod := netip.MustParseAddr("10.244.0.9")
	addr := startServer(t, NewServer(c, "demo", "127.0.0.1", 0).WithPods(func(_ context.Context, _ string, ip netip.Addr) (string, bool) {
		// As up's resolver answers it: the pod's GCE_METADATA_HOST label,
		// registered as an earlier release's.
		if ip != pod {
			return "", false
		}
		return LegacyAccountHost(legacy)
	}))
	host := legacy + ".cloudburrow-run.svc.cluster.local:9005"
	// From this machine, under the legacy host: refused (421, the
	// DNS-rebinding defence: the name is not one the server publishes),
	// and nothing minted.
	if code, body, _ := metaGet(t, http.DefaultClient, addr, host, tokenPath); code == http.StatusOK || strings.Contains(body, "access_token") {
		t.Errorf("the legacy host from this machine = %d %q, want refused", code, body)
	}
	// From the pod, through its node's relay, under the same host: its
	// account, and a token of it.
	client := podClient(c.NodeRelayToken("cloudburrow-demo"), pod)
	if code, body, err := metaGet(t, client, addr, host, emailPath); err != nil || code != http.StatusOK || body != sa {
		t.Errorf("the pod's email = %d %q %v, want %s", code, body, err, sa)
	}
	code, body, err := metaGet(t, client, addr, host, tokenPath)
	if err != nil || code != http.StatusOK {
		t.Fatalf("the pod's token = %d %q %v", code, body, err)
	}
	if got, ok := c.TokenAccount(tokenFrom(t, body), time.Now()); !ok || got != sa {
		t.Errorf("the pod's token is %q's, want %s's", got, sa)
	}
	// Another pod that sends the legacy host is its own account, the
	// Compute Engine default, not the label's.
	other := podClient(c.NodeRelayToken("cloudburrow-demo"), netip.MustParseAddr("10.244.0.10"))
	if code, body, _ := metaGet(t, other, addr, host, emailPath); code != http.StatusOK || body != DefaultComputeAccount("demo") {
		t.Errorf("another pod under the legacy host = %d %q", code, body)
	}
}
