package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// TestClusterGPUComponent2209: `up` records the compute host's GPUs for the
// console: none on a host without the NVIDIA runtime (a
// stale record removed), the reason on one whose GPUs cannot reach the
// node, ready once the setup is done, and a failed setup reported without
// failing `up`.
func TestClusterGPUComponent2209(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	l4 := []cluster.GPU{{Index: 0, Name: "NVIDIA L4", ComputeCapability: "8.9"}}
	run := func(h cluster.GPUHost, setupErr error) cluster.GPUState {
		t.Helper()
		g := &clusterGPUComponent{host: h, dir: dir, out: &out,
			setup: func(_ context.Context, progress func(string)) ([]cluster.GPU, error) {
				progress("Setting up")
				return h.GPUs, setupErr
			}}
		if err := g.Start(context.Background()); err != nil {
			t.Fatalf("Start = %v", err)
		}
		s, _ := cluster.LoadGPUState(dir)
		return s
	}

	if s := run(cluster.GPUHost{Runtime: true, Default: true, GPUs: l4}, nil); s.State != cluster.GPUStateReady || len(s.GPUs) != 1 {
		t.Fatalf("ready = %+v", s)
	}
	if !strings.Contains(out.String(), "cluster gpus: 1 × NVIDIA L4 schedulable as nvidia.com/gpu") {
		t.Errorf("output = %q", out.String())
	}
	if s := run(cluster.GPUHost{}, nil); s.State != "" {
		t.Errorf("no runtime left a record: %+v", s)
	}
	if s := run(cluster.GPUHost{Runtime: true, Note: "not the default runtime"}, nil); s.State != cluster.GPUStateUnusable || s.Message != "not the default runtime" {
		t.Errorf("unusable = %+v", s)
	}
	out.Reset()
	if s := run(cluster.GPUHost{Runtime: true, Default: true, GPUs: l4}, errors.New("apt failed")); s.State != cluster.GPUStateFailed ||
		!strings.Contains(s.Message, "apt failed") {
		t.Errorf("failed = %+v", s)
	}
	if !strings.Contains(out.String(), "GPU workloads run on CPU") {
		t.Errorf("a failed setup serves GPUs, or says nothing: %q", out.String())
	}
}

// Cloud Run's gate reads the nodes' allocatable nvidia.com/gpu through the
// instance's own kubeconfig, never the default one, and caches it.
func TestClusterGPUsReader2209(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + calls + "\necho '1|NVIDIA L4|8.9'\n"
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	read := runGPUs(clusterGPUsReader(filepath.Join(dir, "kubeconfig")))
	for i := 0; i < 3; i++ {
		if n, sum := read(); n != 1 || sum != "1 × NVIDIA L4" {
			t.Fatalf("read = %d %q", n, sum)
		}
	}
	b, _ := os.ReadFile(calls)
	if got := strings.Count(string(b), "\n"); got != 1 || !strings.Contains(string(b), "--kubeconfig "+filepath.Join(dir, "kubeconfig")) {
		t.Errorf("kubectl calls = %q; want one, with the instance's kubeconfig", b)
	}
}

// The Compute card shows what `up` recorded while it is not ready (setting
// up, failed, unusable), and the nodes' GPUs otherwise.
func TestComputeGPUs2209(t *testing.T) {
	dir := t.TempDir()
	none := func() modelgarden.ClusterGPUs { return modelgarden.ClusterGPUs{} }
	one := func() modelgarden.ClusterGPUs {
		return modelgarden.ClusterGPUs{Count: 1, Name: "NVIDIA L4", ComputeCapability: "8.9"}
	}
	if g := computeGPUs(dir, none); g != nil {
		t.Errorf("a CPU host = %+v", g)
	}
	if g := computeGPUs(dir, one); g == nil || g.State != cluster.GPUStateReady || len(g.GPUs) != 1 || g.GPUs[0].Name != "NVIDIA L4" {
		t.Errorf("advertised = %+v", g)
	}
	_ = cluster.SaveGPUState(dir, cluster.GPUState{State: cluster.GPUStateFailed, Message: "apt failed"})
	if g := computeGPUs(dir, one); g == nil || g.State != cluster.GPUStateFailed {
		t.Errorf("failed = %+v", g)
	}
	_ = cluster.SaveGPUState(dir, cluster.GPUState{State: cluster.GPUStateReady, GPUs: []cluster.GPU{{Name: "NVIDIA L4"}}})
	if g := computeGPUs(dir, none); g == nil || g.State != cluster.GPUStateReady {
		t.Errorf("recorded ready, the plugin not yet advertising = %+v", g)
	}
}
