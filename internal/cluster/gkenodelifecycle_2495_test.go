package cluster

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeNodeRanges records Compute Engine's node /96 reservations as
// gke.Server's do: one per node name, the same again for the same node.
type fakeNodeRanges struct {
	mu   sync.Mutex
	held map[string]string
	next int
}

func (f *fakeNodeRanges) reserve(_, node string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.held[node]; ok {
		return r, nil
	}
	f.next++
	r := "2600:1900:4000:1:0:" + string(rune('a'+f.next)) + "::/96"
	f.held[node] = r
	return r, nil
}

func (f *fakeNodeRanges) release(_, node string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, node)
}

func (f *fakeNodeRanges) has(node string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.held[node]
	return ok
}

// dualStackGKE is a GKE whose cluster k's nodes take their pod ranges
// from CloudBurrow (#2485), on r and f.
func dualStackGKE(t *testing.T, r Runner) (*GKE, *fakeNodeRanges) {
	t.Helper()
	f := &fakeNodeRanges{held: map[string]string{}}
	g := &GKE{Dir: t.TempDir(), Runner: r, NodeIPv6Range: f.reserve, ReleaseNodeIPv6Range: f.release}
	if _, err := WriteConfigOptions(filepath.Join(g.Dir, "k"), ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:1:0:3::/96", NodePodRanges: true}); err != nil {
		t.Fatal(err)
	}
	return g, f
}

const kubeconfigOfK = "kubectl --kubeconfig "

// TestFailedJoinFreesItsNodeIPv6Range2495: a node whose kubeadm join fails
// is removed, and its /96 is free again at once, not held until the
// cluster is deleted.
func TestFailedJoinFreesItsNodeIPv6Range2495(t *testing.T) {
	r := newRunner()
	g, f := dualStackGKE(t, r)
	name := poolNodeName("k", "p", 1)
	r.script("docker exec "+name+" systemctl", "running", nil).
		script("docker exec "+name+" kubeadm join", "", errors.New("kubelet did not start"))
	err := g.join(context.Background(), "k", "img", "p", name)
	if err == nil || !strings.Contains(err.Error(), "join node") {
		t.Fatalf("join: %v", err)
	}
	if !r.ran("docker rm -f -v " + name) {
		t.Errorf("failed node's container not removed")
	}
	if f.has(name) {
		t.Errorf("failed join's /96 still reserved")
	}
}

// TestRemovedNodeFreesAndRepairedNodeKeepsItsRanges2495: RemoveNode (an
// upgrade's old node) frees the node's /96; RepairNode, which makes the
// node again under its name, keeps it and asks for its IPv4 /24 again.
func TestRemovedNodeFreesAndRepairedNodeKeepsItsRanges2495(t *testing.T) {
	r := newRunner()
	g, f := dualStackGKE(t, r)
	name := poolNodeName("k", "p", 1)
	kc := kubeconfigOfK + g.kubeconfig("k")
	r.script("docker exec "+name+" systemctl", "running", nil).
		script(kc+" get node "+name+" -o jsonpath={.spec.podCIDRs", "10.4.7.0/24 2600:1900:4000:1:0:b:1:0/112", nil).
		script(kc+" get nodes -o jsonpath={range .items[*]}{.metadata.name}|", "k-control-plane|10.4.0.0/24 2600:1900:4000:1:0:3::/112\n"+name+"|\n", nil).
		script(kc+" get node "+name+" -o jsonpath={.status", "True", nil).
		script(kc+" get nodes -o jsonpath={range .items[*]}{.metadata.name} ", name+" 10.4.7.0/24 172.18.0.9\n", nil)
	r96, _ := f.reserve("k", name)
	if err := g.RepairNode(context.Background(), "k", "img", "p", name); err != nil {
		t.Fatal(err)
	}
	if again, _ := f.reserve("k", name); again != r96 || len(f.held) != 1 {
		t.Errorf("repaired node's /96 %s (held %v), want %s kept", again, f.held, r96)
	}
	want := `"podCIDRs":["10.4.7.0/24","2600:1900:4000:1:0:b:1:0/112"]`
	if !r.ran(want) {
		t.Errorf("repaired node not given its own ranges again (%s); calls:\n%s", want, strings.Join(r.calls, "\n"))
	}
	if err := g.RemoveNode(context.Background(), "k", name); err != nil {
		t.Fatal(err)
	}
	if f.has(name) {
		t.Errorf("removed node's /96 still reserved")
	}
}

// TestRepairedNodeTakesAnotherIPv4RangeWhenItsOwnIsTaken2495: the /24
// asked for is taken only while free.
func TestRepairedNodeTakesAnotherIPv4RangeWhenItsOwnIsTaken2495(t *testing.T) {
	if got, _ := pickIPv4PodRange("10.4.0.0/14", "10.4.7.0/24", []string{"10.4.0.0/24"}); got != "10.4.7.0/24" {
		t.Errorf("free wanted /24: %s", got)
	}
	if got, _ := pickIPv4PodRange("10.4.0.0/14", "10.4.7.0/24", []string{"10.4.0.0/24", "10.4.7.0/24"}); got != "10.4.1.0/24" {
		t.Errorf("taken wanted /24: %s", got)
	}
	if got, _ := pickIPv4PodRange("10.4.0.0/14", "10.9.7.0/24", nil); got != "10.4.0.0/24" {
		t.Errorf("wanted /24 outside the range: %s", got)
	}
}

// TestAutopilotNodePodsTakeTheirRangeOfItsOwnIPv6Range2495: an Autopilot
// cluster's one node, its control plane, has its own /96 reserved as any
// node, and its pods take the second /112 of it; a Standard cluster's
// control plane, no Compute Engine node, keeps the first /112 of the
// cluster's /96.
func TestAutopilotNodePodsTakeTheirRangeOfItsOwnIPv6Range2495(t *testing.T) {
	g, f := dualStackGKE(t, newRunner())
	got, err := g.controlPlaneIPv6PodRange("k", "2600:1900:4000:1:0:3::/96", false)
	if err != nil {
		t.Fatal(err)
	}
	r96 := f.held["k-control-plane"]
	want, _ := nodePodIPv6(r96)
	if r96 == "" || got != want {
		t.Errorf("Autopilot node's pods %s, want %s of its /96 %q", got, want, r96)
	}
	g2, f2 := dualStackGKE(t, newRunner())
	if got, _ := g2.controlPlaneIPv6PodRange("k", "2600:1900:4000:1:0:3::/96", true); got != "2600:1900:4000:1:0:3::/112" || len(f2.held) != 0 {
		t.Errorf("Standard control plane's pods %s (reserved %v)", got, f2.held)
	}
}

// TestClusterBeforeNodeRangesReservesNoNodeIPv6Range2495: a dual-stack
// cluster made before #2485 (kind's node IPAM on) keeps it: a joining
// node reserves no /96 and is given no pod ranges.
func TestClusterBeforeNodeRangesReservesNoNodeIPv6Range2495(t *testing.T) {
	r := newRunner()
	f := &fakeNodeRanges{held: map[string]string{}}
	g := &GKE{Dir: t.TempDir(), Runner: r, NodeIPv6Range: f.reserve, ReleaseNodeIPv6Range: f.release}
	if _, err := WriteConfigOptions(filepath.Join(g.Dir, "k"), ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:1:0:3::/96"}); err != nil {
		t.Fatal(err)
	}
	got, err := g.nodeIPv6PodRange(context.Background(), "k", "k-p-1")
	if err != nil || got != "" || len(f.held) != 0 {
		t.Errorf("legacy node range %q %v, reserved %v", got, err, f.held)
	}
	g.preferPodRange(context.Background(), "k", "k-p-1")
	if len(g.preferV4) != 0 || r.ran("get node") {
		t.Errorf("legacy cluster's node asked for its ranges again")
	}
}
