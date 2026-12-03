package run

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	runpb "cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Cloud Run GPUs (#2209 round 8): on an instance whose cluster schedules
// NVIDIA GPUs (a bring-your-own-cloud GPU VM, internal/cluster/gpu.go), a
// service, job or worker pool whose template has nodeSelector.accelerator
// and an nvidia.com/gpu limit runs with the GPU, the limit going to its pod
// as Kubernetes' nvidia.com/gpu. The rules are Cloud Run's GPU page's
// (docs.cloud.google.com/run/docs/configuring/services/gpu, read
// 2026-12-02): the types nvidia-l4 and nvidia-rtx-pro-6000, one GPU an
// instance on one container, at least 4 CPU and 16 GiB with an L4 and 20
// CPU and 80 GiB with an RTX PRO 6000, and CPU always allocated
// (instance-based billing). Google documents no error text for these, so
// the INVALID_ARGUMENT messages are ours (UNVERIFIED, re-read 2026-12-02). The node
// selector picks no node here: every GPU of the cluster is the VM's,
// whatever its model (an Azure GPU VM's is an NVIDIA T4). Without GPUs in
// the cluster the selector stays refused, as before.

// gpuResource is Kubernetes' and Cloud Run's GPU limit.
const gpuResource = "nvidia.com/gpu"

// gpuTypes are Cloud Run's GPU types and each one's minimum CPU and memory.
var gpuTypes = map[string]struct {
	cpus     float64
	memory   int64
	cpuWords string
	memWords string
}{
	"nvidia-l4":           {4, 16 << 30, "4", "16Gi"},
	"nvidia-rtx-pro-6000": {20, 80 << 30, "20", "80Gi"},
}

var (
	gpuMu sync.RWMutex
	// clusterGPUs says how many NVIDIA GPUs the instance's cluster
	// schedules, and which.
	clusterGPUs func() (int, string)
)

// SetClusterGPUs gives the adapter the instance's GPUs in the cluster.
func SetClusterGPUs(f func() (count int, summary string)) {
	gpuMu.Lock()
	defer gpuMu.Unlock()
	clusterGPUs = f
}

// gpusServed is the cluster's GPU count, 0 when it has none.
func gpusServed() int {
	gpuMu.RLock()
	f := clusterGPUs
	gpuMu.RUnlock()
	if f == nil {
		return 0
	}
	n, _ := f()
	return n
}

// noGPUGap is podTemplateGaps' words for a GPU template on an instance
// whose cluster has no GPU.
const noGPUGap = "this instance's cluster has no NVIDIA GPU (run it on a GPU compute host: `cloudburrow cloud create --size gpu`, docs/byoc.md)"

// checkGPU refuses a GPU template Cloud Run would refuse. cpuIdleMatters is
// set for a service, whose CPU may be allocated during requests only.
func checkGPU(prefix string, tmpl podTemplate, cpuIdleMatters bool) error {
	accel := tmpl.GetNodeSelector().GetAccelerator()
	var with []*runpb.Container
	for _, c := range tmpl.GetContainers() {
		if _, ok := c.GetResources().GetLimits()[gpuResource]; ok {
			with = append(with, c)
		}
	}
	if tmpl.GetNodeSelector() == nil {
		if len(with) > 0 {
			return apierror.InvalidArgument("%s.containers.resources.limits %s needs %s.nodeSelector.accelerator, the GPU type", prefix, gpuResource, prefix)
		}
		return nil
	}
	t, ok := gpuTypes[accel]
	if !ok {
		return apierror.InvalidArgument("%s.nodeSelector.accelerator %q is not a Cloud Run GPU type: nvidia-l4 or nvidia-rtx-pro-6000", prefix, accel)
	}
	switch {
	case len(with) == 0:
		return apierror.InvalidArgument("%s.nodeSelector.accelerator %s needs a container with resources.limits %s: \"1\"", prefix, accel, gpuResource)
	case len(with) > 1:
		return apierror.InvalidArgument("the GPU can be attached to one container of %s only; %d set %s", prefix, len(with), gpuResource)
	}
	c := with[0]
	lim := c.GetResources().GetLimits()
	if n, err := strconv.Atoi(strings.TrimSpace(lim[gpuResource])); err != nil || n != 1 {
		return apierror.InvalidArgument("%s.containers.resources.limits %s is %q: Cloud Run gives an instance one GPU", prefix, gpuResource, lim[gpuResource])
	}
	cpus := 1.0
	if q := lim["cpu"]; q != "" {
		v, err := parseCPU(q)
		if err != nil {
			return apierror.InvalidArgument("%s.containers.resources.limits cpu %q is not a CPU quantity", prefix, q)
		}
		cpus = v
	}
	if cpus < t.cpus {
		return apierror.InvalidArgument("a %s GPU needs at least %s CPU on its container; %s has %s", accel, t.cpuWords, containerWords(c), fmtCPU(cpus))
	}
	mem := int64(512 << 20)
	if q := lim["memory"]; q != "" {
		v, err := parseMemory(q)
		if err != nil {
			return apierror.InvalidArgument("%s.containers.resources.limits memory %q is not a memory quantity", prefix, q)
		}
		mem = v
	}
	if mem < t.memory {
		return apierror.InvalidArgument("a %s GPU needs at least %s of memory on its container; %s has %s", accel, t.memWords, containerWords(c), memWords(mem))
	}
	if cpuIdleMatters && c.GetResources().GetCpuIdle() {
		return apierror.InvalidArgument("a GPU needs CPU always allocated (instance-based billing): set %s.containers.resources.cpuIdle to false "+
			"(run.googleapis.com/cpu-throttling: 'false')", prefix)
	}
	return nil
}

func containerWords(c *runpb.Container) string {
	if c.GetName() != "" {
		return "container " + c.GetName()
	}
	return "the container"
}

func fmtCPU(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func memWords(b int64) string {
	if b%(1<<30) == 0 {
		return fmt.Sprintf("%dGi", b>>30)
	}
	return fmt.Sprintf("%dMi", b>>20)
}

// parseMemory reads a Kubernetes memory quantity ("512Mi", "16Gi", "1G",
// "1000000") as bytes.
func parseMemory(q string) (int64, error) {
	q = strings.TrimSpace(q)
	units := []struct {
		suffix string
		mult   float64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"k", 1e3}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}}
	mult := 1.0
	for _, u := range units {
		if strings.HasSuffix(q, u.suffix) {
			q, mult = strings.TrimSuffix(q, u.suffix), u.mult
			break
		}
	}
	f, err := strconv.ParseFloat(q, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("memory quantity %q", q)
	}
	return int64(f * mult), nil
}
