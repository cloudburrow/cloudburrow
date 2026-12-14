package cluster

import (
	"context"
	"strings"
	"testing"
	"time"
)

// inspected is `crictl inspect -o json` (crictl 1.36, an array for several
// containers) of a Cloud Run revision pod's two containers after its
// drain: queue-proxy exited, user-container still running (crictl prints
// an unset finishedAt as Go's zero time).
const inspected = `[{
  "info": {"pid": 4242, "runtimeSpec": {"process": {"args": ["/ko-app/queue"]}}},
  "status": {
    "id": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
    "metadata": {"attempt": 0, "name": "queue-proxy"},
    "state": "CONTAINER_EXITED",
    "createdAt": "2026-12-14T15:00:00.000000000Z",
    "startedAt": "2026-12-14T15:00:01.000000000Z",
    "finishedAt": "2026-12-14T15:10:31.123456789Z",
    "exitCode": 0
  }
},
{
  "info": {"pid": 4141},
  "status": {
    "id": "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
    "metadata": {"attempt": 0, "name": "user-container"},
    "state": "CONTAINER_RUNNING",
    "createdAt": "2026-12-14T15:00:00.000000000Z",
    "startedAt": "2026-12-14T15:00:01.000000000Z",
    "finishedAt": "0001-01-01T00:00:00Z",
    "exitCode": 0
  }
}]
`

const testPodUID = "4f1e2d3c-5b6a-4978-8a9b-0c1d2e3f4a5b"

// TestPodContainers: a stopping Cloud Run instance's containers are read
// on the node the pod runs on, by crictl, matched by the pod's UID, with
// each one's state and exit time; a node outside the cluster and a UID
// that is not one are refused before anything runs on a node (#2955).
func TestPodContainers(t *testing.T) {
	r := newRunner().script("kind get nodes", "cloudburrow-ci-control-plane\n", nil).
		script("docker exec cloudburrow-ci-control-plane", inspected, nil)
	c := newTestCluster(t, r, "cloudburrow-ci")
	cs, err := c.PodContainers(context.Background(), "cloudburrow-ci-control-plane", testPodUID)
	if err != nil {
		t.Fatal(err)
	}
	want := "docker exec cloudburrow-ci-control-plane sh -c " + podContainersScript + " sh " + testPodUID
	if !r.ran(want) {
		t.Errorf("calls %q; want %q", r.calls, want)
	}
	if !strings.Contains(podContainersScript, `crictl ps -a -q --label "io.kubernetes.pod.uid=$1"`) ||
		!strings.Contains(podContainersScript, "crictl inspect -o json $ids") {
		t.Errorf("podContainersScript = %q; want every container of the pod's UID, inspected", podContainersScript)
	}
	exited := time.Date(2026, 12, 14, 15, 10, 31, 123456789, time.UTC)
	if len(cs) != 2 || cs[0].Name != "queue-proxy" || cs[0].Running || !cs[0].FinishedAt.Equal(exited) ||
		cs[1].Name != "user-container" || !cs[1].Running || !cs[1].FinishedAt.IsZero() ||
		cs[1].ID != "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210" {
		t.Errorf("PodContainers = %+v", cs)
	}
	// The node list is read once, not on every call.
	if _, err := c.PodContainers(context.Background(), "cloudburrow-ci-control-plane", testPodUID); err != nil {
		t.Fatal(err)
	}
	if n := r.callsContaining("kind get nodes"); n != 1 {
		t.Errorf("kind get nodes ran %d times; want once", n)
	}
	for _, bad := range []struct{ node, uid string }{
		{"cloudburrow-demo-control-plane", testPodUID},
		{"cloudburrow-ci-control-plane", "a;reboot"},
		{"cloudburrow-ci-control-plane", ""},
		{"", testPodUID},
	} {
		before := r.callsContaining("docker exec")
		if _, err := c.PodContainers(context.Background(), bad.node, bad.uid); err == nil {
			t.Errorf("PodContainers(%q, %q) = nil; want refused", bad.node, bad.uid)
		}
		if r.callsContaining("docker exec") != before {
			t.Errorf("PodContainers(%q, %q) ran on a node", bad.node, bad.uid)
		}
	}
}

// TestPodContainersNone: a pod with no container left on the node has
// none; output that is not crictl's is an error.
func TestPodContainersNone(t *testing.T) {
	r := newRunner().script("kind get nodes", "cloudburrow-ci-control-plane\n", nil)
	c := newTestCluster(t, r, "cloudburrow-ci")
	if cs, err := c.PodContainers(context.Background(), "cloudburrow-ci-control-plane", testPodUID); err != nil || len(cs) != 0 {
		t.Errorf("PodContainers = %v, %v; want none", cs, err)
	}
	if _, err := parseInspect("crictl: command not found"); err == nil {
		t.Error("output that is not JSON was read")
	}
	if _, err := parseInspect(`{"status":{}}`); err == nil {
		t.Error("a container with no id was read")
	}
	// One container is one document, not an array.
	one, err := parseInspect(`{"status":{"id":"abc","metadata":{"name":"queue-proxy"},"state":"CONTAINER_EXITED","finishedAt":"2026-12-14T15:10:31Z"}}`)
	if err != nil || len(one) != 1 || one[0].Running || one[0].FinishedAt.IsZero() {
		t.Errorf("one container = %+v, %v", one, err)
	}
}

// TestKillContainers: the containers are killed at once (crictl stop
// --timeout 0, SIGKILL) on their node; an ID that is not one and a node
// outside the cluster are refused before anything runs on a node.
func TestKillContainers(t *testing.T) {
	r := newRunner().script("kind get nodes", "cloudburrow-ci-control-plane\n", nil)
	c := newTestCluster(t, r, "cloudburrow-ci")
	ids := []string{"fedcba9876543210", "0123456789abcdef"}
	if err := c.KillContainers(context.Background(), "cloudburrow-ci-control-plane", ids); err != nil {
		t.Fatal(err)
	}
	want := "docker exec cloudburrow-ci-control-plane sh -c " + killContainersScript + " sh fedcba9876543210 0123456789abcdef"
	if !r.ran(want) {
		t.Errorf("calls %q; want %q", r.calls, want)
	}
	if !strings.Contains(killContainersScript, `crictl stop --timeout 0 "$id"`) {
		t.Errorf("killContainersScript = %q; want crictl stop --timeout 0", killContainersScript)
	}
	if err := c.KillContainers(context.Background(), "cloudburrow-ci-control-plane", nil); err != nil {
		t.Errorf("killing nothing = %v", err)
	}
	for _, bad := range []struct {
		node string
		ids  []string
	}{
		{"cloudburrow-demo-control-plane", ids},
		{"cloudburrow-ci-control-plane", []string{"abc;reboot"}},
		{"cloudburrow-ci-control-plane", []string{"--all"}},
	} {
		before := r.callsContaining("docker exec")
		if err := c.KillContainers(context.Background(), bad.node, bad.ids); err == nil {
			t.Errorf("KillContainers(%q, %q) = nil; want refused", bad.node, bad.ids)
		}
		if r.callsContaining("docker exec") != before {
			t.Errorf("KillContainers(%q, %q) ran on a node", bad.node, bad.ids)
		}
	}
}
