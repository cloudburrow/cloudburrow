package cluster

import (
	"context"
	"strings"
	"testing"
)

// TestStopPodContainers: a drained Cloud Run instance's containers are
// stopped at once, by crictl on the node the pod runs on, matched by the
// pod's namespace and name labels; a node outside the cluster and a name
// that is not plain are refused before anything runs on a node.
func TestStopPodContainers(t *testing.T) {
	r := newRunner().script("kind get nodes", "cloudburrow-ci-control-plane\n", nil)
	c := newTestCluster(t, r, "cloudburrow-ci")
	if err := c.StopPodContainers(context.Background(), "cloudburrow-ci-control-plane", "default", "svc-00001-deployment-7f86-ps9wf"); err != nil {
		t.Fatal(err)
	}
	want := "docker exec cloudburrow-ci-control-plane sh -c " + stopPodScript + " sh default svc-00001-deployment-7f86-ps9wf"
	if !r.ran(want) {
		t.Errorf("calls %q; want %q", r.calls, want)
	}
	if !strings.Contains(stopPodScript, "crictl stop --timeout 0") ||
		!strings.Contains(stopPodScript, `--state running --label "io.kubernetes.pod.namespace=$1" --label "io.kubernetes.pod.name=$2"`) {
		t.Errorf("stopPodScript = %q; want crictl stop --timeout 0 of the pod's running containers", stopPodScript)
	}
	for _, bad := range []struct{ node, ns, pod string }{
		{"cloudburrow-demo-control-plane", "default", "a"},
		{"cloudburrow-ci-control-plane", "default", "a;reboot"},
		{"cloudburrow-ci-control-plane", "", "a"},
		{"cloudburrow-ci-control-plane", "default", "$(id)"},
	} {
		before := r.callsContaining("docker exec")
		if err := c.StopPodContainers(context.Background(), bad.node, bad.ns, bad.pod); err == nil {
			t.Errorf("StopPodContainers(%q, %q, %q) = nil; want refused", bad.node, bad.ns, bad.pod)
		}
		if r.callsContaining("docker exec") != before {
			t.Errorf("StopPodContainers(%q, %q, %q) ran on a node", bad.node, bad.ns, bad.pod)
		}
	}
}
