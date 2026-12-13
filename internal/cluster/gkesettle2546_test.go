package cluster

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// settleRunner lists kube-dns's old pod on the control plane for the
// first lists, then none.
type settleRunner struct {
	mu    sync.Mutex
	lists int
	left  int
}

func (f *settleRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(cmd, " get pods -l k8s-app=kube-dns --field-selector spec.nodeName=") {
		f.lists++
		if f.lists <= f.left {
			return "pod/coredns-old-1\n", nil
		}
	}
	return "", nil
}

// TestSettleSystemPods2546: a Standard cluster whose control plane took a
// range outside the cluster's is RUNNING only once kube-dns has left the
// control plane (its pods then all have addresses of the pod range, as on
// GKE); a cluster whose control plane has none of its own is not waited
// on; a kube-dns that cannot move stops the wait at its bound.
func TestSettleSystemPods2546(t *testing.T) {
	old := settlePoll
	settlePoll = time.Millisecond
	t.Cleanup(func() { settlePoll = old })
	k := OwnerPrefix + "-gke-s"
	mk := func(left int, cp4 string) (*GKE, *settleRunner) {
		r := &settleRunner{left: left}
		g := &GKE{Dir: t.TempDir(), Runner: r}
		if _, err := WriteConfigOptions(filepath.Join(g.Dir, k), ConfigOptions{PodSubnet: "10.69.0.0/16", NodePodRanges: true}); err != nil {
			t.Fatal(err)
		}
		if cp4 != "" {
			g.SetControlPlanePodRange(k, cp4)
		}
		return g, r
	}
	g, r := mk(3, "10.111.255.0/24")
	if err := g.SettleSystemPods(context.Background(), k, time.Minute); err != nil || r.lists != 4 {
		t.Errorf("settle: %v after %d lists, want 4 (until kube-dns is off the control plane)", err, r.lists)
	}
	g, r = mk(3, "")
	if err := g.SettleSystemPods(context.Background(), k, time.Minute); err != nil || r.lists != 0 {
		t.Errorf("no control plane range of its own: %v after %d lists, want none", err, r.lists)
	}
	g, r = mk(1<<30, "10.111.255.0/24")
	if err := g.SettleSystemPods(context.Background(), k, 20*time.Millisecond); err != nil || r.lists < 2 {
		t.Errorf("a kube-dns that cannot move: %v after %d lists", err, r.lists)
	}
	if err := g.SettleSystemPods(context.Background(), "not-ours", time.Second); err == nil {
		t.Error("a cluster CloudBurrow does not own: no error")
	}
}
