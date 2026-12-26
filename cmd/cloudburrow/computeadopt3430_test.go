package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// restartingKube is a kubectl whose API server is away for the first `away`
// calls, and then answers.
type restartingKube struct {
	away, calls atomic.Int32
	answer      string
}

func (k *restartingKube) Run(context.Context, string, ...string) (string, error) {
	k.calls.Add(1)
	if k.away.Add(-1) >= 0 {
		return "", errors.New("exit status 1: Unable to connect to the server: EOF")
	}
	return k.answer, nil
}

// A guest looked up while the API server restarts is not gone (#3430): the
// lookup is tried again. Taken for gone, the instance was restarted, which
// failed on the same API server and left it TERMINATED.
func TestComputeWaitGuestThroughAnAPIServerRestart3430(t *testing.T) {
	oldWait, oldPoll := vmAdoptWait, vmAdoptPoll
	vmAdoptWait, vmAdoptPoll = 10*time.Second, time.Millisecond
	t.Cleanup(func() { vmAdoptWait, vmAdoptPoll = oldWait, oldPoll })
	var cfg config.Config
	cfg.Cluster.Namespace = "cloudburrow"
	kube := &restartingKube{answer: "node-a Running true"}
	kube.away.Store(5)
	b := &computeVMs{cfg: cfg, installer: &components.Installer{Namespace: "cloudburrow", Kube: kube}}
	node, ok, err := b.waitGuest(context.Background(), compute.VMSpec{Key: "vm-1", Name: "vm"})
	if err != nil || !ok || node != "node-a" {
		t.Errorf("waitGuest = %q %v %v; want the guest on node-a", node, ok, err)
	}

	// An API server that never comes back is an error, not a guest gone.
	vmAdoptWait = 20 * time.Millisecond
	kube.away.Store(1 << 30)
	if _, ok, err := b.waitGuest(context.Background(), compute.VMSpec{Key: "vm-1", Name: "vm"}); ok || err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Errorf("waitGuest without an API server = %v %v; want its error", ok, err)
	}
}

// Compute Engine and Managed Kafka ask the cluster nothing until up is done
// restarting its API server, however soon that answers (#3430).
func TestWaitClusterUntilSettled3430(t *testing.T) {
	var cfg config.Config
	cfg.Cluster.Namespace = "cloudburrow"
	for name, wait := range map[string]func(context.Context, *components.Installer, <-chan struct{}) bool{
		"compute": func(ctx context.Context, i *components.Installer, settled <-chan struct{}) bool {
			return (&computeVMs{cfg: cfg, installer: i, settled: settled}).waitCluster(ctx, time.Minute)
		},
		"managedkafka": func(ctx context.Context, i *components.Installer, settled <-chan struct{}) bool {
			return (&managedKafkaProvisioner{cfg: cfg, installer: i, settled: settled}).waitCluster(ctx)
		},
	} {
		kube := &restartingKube{answer: "namespace/cloudburrow"}
		inst := &components.Installer{Namespace: "cloudburrow", Kube: kube}
		settled := make(chan struct{})
		got := make(chan bool, 1)
		go func() { got <- wait(context.Background(), inst, settled) }()
		select {
		case <-got:
			t.Errorf("%s: went on before the cluster settled", name)
		case <-time.After(50 * time.Millisecond):
		}
		if n := kube.calls.Load(); n != 0 {
			t.Errorf("%s: asked the API server %d times before the cluster settled", name, n)
		}
		close(settled)
		if !<-got {
			t.Errorf("%s: a settled cluster that answers was not taken", name)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if wait(ctx, inst, make(chan struct{})) {
			t.Errorf("%s: a stopped up went on", name)
		}
	}
}
