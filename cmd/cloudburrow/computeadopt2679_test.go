package main

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// podKube answers `kubectl get pod` with each of its answers in turn, the
// last one again once they run out.
type podKube struct {
	mu      sync.Mutex
	answers []string
	calls   []string
}

func (k *podKube) Run(_ context.Context, _ string, args ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, strings.Join(args, " "))
	a := k.answers[0]
	if len(k.answers) > 1 {
		k.answers = k.answers[1:]
	}
	return a, nil
}

// waitGuest, Adopt's wait for a guest after up (#2679): a pod starting
// again with its node (Pending, or its container not ready yet) is waited
// for (the Pod object itself outlives the node's stop); one that is gone,
// has ended or is not ready in time is not taken back.
func TestComputeWaitGuest2679(t *testing.T) {
	oldWait, oldPoll := vmAdoptWait, vmAdoptPoll
	vmAdoptWait, vmAdoptPoll = 200*time.Millisecond, time.Millisecond
	t.Cleanup(func() { vmAdoptWait, vmAdoptPoll = oldWait, oldPoll })
	var cfg config.Config
	cfg.Cluster.Namespace = "cloudburrow"
	vm := compute.VMSpec{Key: "vm-1", Name: "vm"}
	for _, c := range []struct {
		name    string
		answers []string
		node    string
		ok      bool
	}{
		{"starting again with its node", []string{"node-a Pending", "node-a Running false", "node-a Running true"}, "node-a", true},
		{"still running", []string{"node-b Running true"}, "node-b", true},
		{"gone", []string{""}, "", false},
		{"ended", []string{"node-a Failed"}, "", false},
		{"never ready", []string{"node-a Running false"}, "", false},
	} {
		kube := &podKube{answers: c.answers}
		b := &computeVMs{cfg: cfg, installer: &components.Installer{Namespace: "cloudburrow", Kube: kube}}
		node, ok, err := b.waitGuest(context.Background(), vm)
		if err != nil || ok != c.ok || node != c.node {
			t.Errorf("%s: %q %v %v; want %q %v", c.name, node, ok, err, c.node, c.ok)
		}
		if len(kube.calls) == 0 || !strings.Contains(kube.calls[0], "get pod vm-1 --ignore-not-found") {
			t.Errorf("%s: kubectl %q", c.name, kube.calls)
		}
	}
}

// Adopt does not wait for the guest of an instance whose encrypted disk
// is closed (#2572's sweep closed it: no guest has it open), so up
// restarts it at once.
func TestComputeAdoptClosedCryptDoesNotWait2679(t *testing.T) {
	var cfg config.Config
	cfg.Cluster.Namespace = "cloudburrow"
	kube := &podKube{answers: []string{"node-a Running true"}}
	b := &computeVMs{cfg: cfg, installer: &components.Installer{Namespace: "cloudburrow", Kube: kube},
		cryptNodes: map[string]string{"disk-1": "node-a"}}
	old := computeCryptSh
	t.Cleanup(func() { computeCryptSh = old })
	computeCryptSh = func(context.Context, string, io.Reader, string, ...string) (string, error) {
		return "closed\n", nil
	}
	vm := compute.VMSpec{Key: "vm-1", Name: "vm", BootDisk: compute.DiskSpec{Key: "disk-0"},
		Disks: []compute.AttachedDisk{{Disk: compute.DiskSpec{Key: "disk-1", Crypt: true}, DeviceName: "data"}}}
	ok, err := b.Adopt(context.Background(), vm, false)
	if ok || err != nil || len(kube.calls) != 0 {
		t.Errorf("Adopt with a closed encrypted disk: %v %v, kubectl %q", ok, err, kube.calls)
	}
}
