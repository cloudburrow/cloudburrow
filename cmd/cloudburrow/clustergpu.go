package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// The compute host's NVIDIA GPUs in the cluster (#2209 round 8,
// internal/cluster/gpu.go). detectClusterGPUs runs before the kind
// configuration is written, since the node's devices mount is made only
// at create; clusterGPUComponent, after the nodes are Ready, sets the node
// up and starts NVIDIA's device plugin, on every start (a warm start only
// patches the node's /proc again). A failure is reported and recorded,
// not fatal: the instance runs, its GPU workloads on CPU.

// gpuDetector is cluster.DetectGPUs (tests replace it).
var gpuDetector = cluster.DetectGPUs

// detectClusterGPUs asks the compute host's Docker about its GPUs. An
// error (Docker not answering yet) is no GPU: `up` reports Docker itself.
func detectClusterGPUs(ctx context.Context, cfg config.Config, out io.Writer) cluster.GPUHost {
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	h, err := gpuDetector(dctx, cluster.ExecRunner(), cfg.Cluster.NodeImage)
	if err != nil {
		return cluster.GPUHost{}
	}
	switch {
	case h.Usable():
		fmt.Fprintf(out, "compute: %s on the host; the cluster's node gets them as %s\n", cluster.GPUSummary(h.GPUs), cluster.GPUResource)
	case h.Runtime:
		fmt.Fprintf(out, "compute: warning: %s\n", h.Note)
	}
	return h
}

// clusterGPUComponent sets up the cluster's GPUs after its nodes are Ready.
type clusterGPUComponent struct {
	cluster *cluster.Cluster
	host    cluster.GPUHost
	dir     string
	out     io.Writer
	// setup is cluster.SetupGPU, or SetupGPUOffline under `up --offline`
	// (#2696; tests replace it).
	setup func(ctx context.Context, progress func(string)) ([]cluster.GPU, error)
}

func newClusterGPUComponent(c *cluster.Cluster, host cluster.GPUHost, dir string, out io.Writer) *clusterGPUComponent {
	setup := c.SetupGPU
	if upOffline.Load() {
		setup = c.SetupGPUOffline
	}
	return &clusterGPUComponent{cluster: c, host: host, dir: dir, out: out, setup: setup}
}

func (g *clusterGPUComponent) Name() string { return "cluster-gpus" }

func (g *clusterGPUComponent) Start(ctx context.Context) error {
	now := time.Now().UTC()
	switch {
	case !g.host.Runtime:
		return cluster.SaveGPUState(g.dir, cluster.GPUState{})
	case !g.host.Usable():
		return cluster.SaveGPUState(g.dir, cluster.GPUState{State: cluster.GPUStateUnusable, Message: g.host.Note, Updated: now})
	}
	_ = cluster.SaveGPUState(g.dir, cluster.GPUState{State: cluster.GPUStateSettingUp, Message: "Setting up the cluster's GPUs",
		GPUs: g.host.GPUs, Updated: now})
	sctx, cancel := context.WithTimeout(ctx, cluster.GPUSetupTimeout+time.Minute)
	defer cancel()
	gpus, err := g.setup(sctx, func(s string) { fmt.Fprintf(g.out, "cluster gpus: %s\n", s) })
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(g.out, "cluster gpus: warning: %v; GPU workloads run on CPU\n", err)
		return cluster.SaveGPUState(g.dir, cluster.GPUState{State: cluster.GPUStateFailed, Message: err.Error(),
			GPUs: g.host.GPUs, Updated: time.Now().UTC()})
	}
	fmt.Fprintf(g.out, "cluster gpus: %s schedulable as %s\n", cluster.GPUSummary(gpus), cluster.GPUResource)
	return cluster.SaveGPUState(g.dir, cluster.GPUState{State: cluster.GPUStateReady, GPUs: gpus, Updated: time.Now().UTC()})
}

func (g *clusterGPUComponent) Stop(context.Context) error { return nil }

// clusterGPUsReader is what Cloud Run asks before it serves a GPU
// template, and what the console's Compute card shows when `up` recorded
// nothing: the nvidia.com/gpu the cluster's nodes can allocate (the device
// plugin's, once the setup is done), read at most every few seconds.
func clusterGPUsReader(kubeconfig string) func() modelgarden.ClusterGPUs {
	var (
		mu   sync.Mutex
		at   time.Time
		last modelgarden.ClusterGPUs
	)
	kc := &modelgarden.KubeCluster{Kubeconfig: kubeconfig}
	return func() modelgarden.ClusterGPUs {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(at) > 5*time.Second {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			g, err := kc.GPUs(ctx)
			cancel()
			if err == nil {
				last, at = g, time.Now()
			}
		}
		return last
	}
}

// runGPUs is the reader as the Cloud Run adapter takes it.
func runGPUs(read func() modelgarden.ClusterGPUs) func() (int, string) {
	return func() (int, string) {
		g := read()
		if g.Count == 0 {
			return 0, ""
		}
		return g.Count, fmt.Sprintf("%d × %s", g.Count, g.Name)
	}
}

// clusterGPUs is the running instance's reader (nil before `up` sets it).
var clusterGPUs func() modelgarden.ClusterGPUs

// computeGPUs is the Compute card's GPUs: what `up` recorded, or else what
// the cluster's nodes advertise.
func computeGPUs(dir string, live func() modelgarden.ClusterGPUs) *cluster.GPUState {
	if dir != "" {
		if s, ok := cluster.LoadGPUState(dir); ok && s.State != cluster.GPUStateReady {
			return &s
		}
	}
	if live == nil {
		return nil
	}
	g := live()
	if g.Count == 0 {
		if dir != "" {
			if s, ok := cluster.LoadGPUState(dir); ok {
				return &s
			}
		}
		return nil
	}
	s := cluster.GPUState{State: cluster.GPUStateReady}
	for i := 0; i < g.Count; i++ {
		s.GPUs = append(s.GPUs, cluster.GPU{Index: i, Name: g.Name, ComputeCapability: g.ComputeCapability})
	}
	return &s
}
