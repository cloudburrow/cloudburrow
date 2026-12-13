package modelgarden

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// NVIDIA GPUs in the cluster (#2209 round 8): on an instance whose compute
// is a GPU VM (bring your own cloud) or another host with NVIDIA's
// container toolkit, the cluster's node advertises nvidia.com/gpu
// (internal/cluster/gpu.go), and a deploy with an NVIDIA accelerator type
// runs its engine's CUDA build with the GPUs it asked for, as Model Garden
// does on G2 machines. The engines with a CUDA build are vLLM, Text
// Embeddings Inference and llama.cpp; the Python runtimes install PyTorch's
// CPU wheels and stay on CPU, noted. Unverified on a real GPU (2026-12-02):
// the stand-ins have none.

// The engines' CUDA images (dependencies.json localai.modelGardenVLLMCUDA,
// modelGardenTEICUDA* and modelGardenLlamaCppCUDA): the same releases as
// their CPU images.
const (
	// VLLMCUDAImage is vLLM's official image, built for CUDA (Apache-2.0),
	// linux/amd64 and linux/arm64.
	VLLMCUDAImage = "docker.io/vllm/vllm-openai:v0.34.0@sha256:20fdb089454afbb324efa4110a2c025ff7b27cc1a086e07aa580b18df8ad1ce1"
	// LlamaCppCUDAImage is llama.cpp's server built with CUDA, release
	// b12211 (MIT), linux/amd64 and linux/arm64.
	LlamaCppCUDAImage = "ghcr.io/ggml-org/llama.cpp:server-cuda-b12211@sha256:f28803153f5ce48a6c8deaef694f58fca09b5dd79baca75fced670ec23b7bd71"
)

// teiCUDAImages are Text Embeddings Inference 1.9's CUDA builds
// (Apache-2.0, linux/amd64 only), one per CUDA compute capability, as its
// README lists them: Turing (T4), Ampere 80 (A100), Ampere 86 (A10, A40),
// Ada Lovelace (L4, L40S) and Hopper (H100).
var teiCUDAImages = map[string]string{
	"7.5": "ghcr.io/huggingface/text-embeddings-inference:turing-1.9@sha256:f78d17832f00f59f7d52e4b3b8495264257de3c18b773357a00ee341b2af852d",
	"8.0": "ghcr.io/huggingface/text-embeddings-inference:1.9@sha256:02864b69c15e4f247b8306b0be8801d6800fed97702185fb19d98170e956fab1",
	"8.6": "ghcr.io/huggingface/text-embeddings-inference:86-1.9@sha256:bee0bdb887096229add91b6fdfcf95258c12eb9180e90dc86f3b4b25b86fc613",
	"8.9": "ghcr.io/huggingface/text-embeddings-inference:89-1.9@sha256:1a284d9ca1adcc20b78c261d4d052c06057f0a3cb49a15c5d2c00930f710fce2",
	"9.0": "ghcr.io/huggingface/text-embeddings-inference:hopper-1.9@sha256:b1f4a9555fd393ff2ec59e89cdcb69476f723c80b773760fae15c99ed211db30",
}

// ClusterGPUs are the NVIDIA GPUs the cluster schedules.
type ClusterGPUs struct {
	// Count is the nodes' allocatable nvidia.com/gpu.
	Count int
	// Name is the GPU's ("NVIDIA L4"), ComputeCapability its CUDA
	// compute capability ("8.9").
	Name, ComputeCapability string
}

// GPUCluster is a Cluster that can say which NVIDIA GPUs it schedules.
type GPUCluster interface {
	GPUs(ctx context.Context) (ClusterGPUs, error)
}

// Node metadata internal/cluster's SetupGPU writes.
const (
	gpuNameAnnotation = "cloudburrow.dev/gpu-name"
	gpuComputeLabel   = "cloudburrow.dev/gpu-compute-capability"
	gpuResource       = "nvidia.com/gpu"
)

// GPUs reads the nodes' allocatable nvidia.com/gpu, and the GPU's name and
// compute capability SetupGPU recorded on them.
func (c *KubeCluster) GPUs(ctx context.Context) (ClusterGPUs, error) {
	out, err := c.kube().Do(ctx, "", "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.status.allocatable.nvidia\.com/gpu}|{.metadata.annotations.cloudburrow\.dev/gpu-name}|{.metadata.labels.cloudburrow\.dev/gpu-compute-capability}{"\n"}{end}`)
	if err != nil {
		return ClusterGPUs{}, fmt.Errorf("read the cluster's GPUs: %w", err)
	}
	return parseClusterGPUs(out), nil
}

func parseClusterGPUs(out string) ClusterGPUs {
	var g ClusterGPUs
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 3 {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(f[0], "%d", &n); err != nil || n <= 0 {
			continue
		}
		g.Count += n
		if g.Name == "" {
			g.Name, g.ComputeCapability = f[1], f[2]
		}
	}
	if g.Count > 0 && g.Name == "" {
		g.Name = "NVIDIA GPU"
	}
	return g
}

// clusterGPUs is the cluster's GPUs, none when it has no GPUCluster.
func (m *Manager) clusterGPUs(ctx context.Context) ClusterGPUs {
	gc, ok := m.Cluster.(GPUCluster)
	if !ok {
		return ClusterGPUs{}
	}
	g, err := gc.GPUs(ctx)
	if err != nil {
		return ClusterGPUs{}
	}
	return g
}

// CUDAImage is the engine's CUDA build for a node architecture and the
// GPU's compute capability, "" when it has none.
func (e Engine) CUDAImage(arch, computeCapability string) string {
	switch e.Name {
	case EngineVLLM:
		return VLLMCUDAImage
	case EngineLlamaCpp:
		return LlamaCppCUDAImage
	case EngineTEI:
		if arch != "amd64" {
			return ""
		}
		return teiCUDAImages[computeCapability]
	}
	return ""
}

// cudaArgs are Model Garden's GPU serving arguments, added on a GPU: vLLM's
// --tensor-parallel-size (one shard per GPU) and --gpu-memory-utilization
// (Model Garden's 0.95), and llama.cpp's offload of every layer.
func cudaArgs(eng string, gpus int32) []string {
	switch eng {
	case EngineVLLM:
		return []string{fmt.Sprintf("--tensor-parallel-size=%d", gpus), "--gpu-memory-utilization=0.95"}
	case EngineLlamaCpp:
		return []string{"--n-gpu-layers", "999"}
	}
	return nil
}

// gpuResources are a workload container's limits for n GPUs.
func gpuResources(n int) map[string]any {
	return map[string]any{"limits": map[string]any{gpuResource: fmt.Sprint(n)}}
}

// gpuTolerations let a GPU workload onto a node tainted nvidia.com/gpu, as
// GKE taints its GPU nodes.
func gpuTolerations() []map[string]any {
	return []map[string]any{{"key": gpuResource, "operator": "Exists", "effect": "NoSchedule"}}
}

var _ GPUCluster = (*KubeCluster)(nil)

// ClusterGPUs is the NVIDIA GPUs the instance's cluster schedules, for
// the console's Accelerator type field.
func (m *Manager) ClusterGPUs(ctx context.Context) ClusterGPUs { return m.clusterGPUs(ctx) }

// CUDAEngine says the engine has a CUDA build (on an amd64 node, for TEI).
func CUDAEngine(name string) bool {
	return name == EngineVLLM || name == EngineLlamaCpp || name == EngineTEI
}

// CUDAImages are every engine's CUDA builds a node of arch can run, for
// `cloudburrow prefetch --on-demand=gpu` (#2696): vLLM's and llama.cpp's,
// and on amd64 Text Embeddings Inference's for each compute capability.
func CUDAImages(arch string) []string {
	out := []string{VLLMCUDAImage, LlamaCppCUDAImage}
	if arch == "amd64" {
		for _, ref := range teiCUDAImages {
			out = append(out, ref)
		}
	}
	sort.Strings(out)
	return out
}
