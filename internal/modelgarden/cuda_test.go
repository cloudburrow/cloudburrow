package modelgarden

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// gpuCluster is fakeCluster with NVIDIA GPUs (#2209 round 8).
type gpuCluster struct {
	*fakeCluster
	gpus ClusterGPUs
	arch string
}

func (c *gpuCluster) GPUs(context.Context) (ClusterGPUs, error) { return c.gpus, nil }
func (c *gpuCluster) Arch(context.Context) (string, error)      { return c.arch, nil }

func withGPUs(m *Manager, c *fakeCluster, arch string, g ClusterGPUs) *gpuCluster {
	gc := &gpuCluster{fakeCluster: c, gpus: g, arch: arch}
	m.Cluster = gc
	return gc
}

var l4 = ClusterGPUs{Count: 1, Name: "NVIDIA L4", ComputeCapability: "8.9"}

// TestDeployOnTheClustersNVIDIAGPU2209: with an NVIDIA accelerator type and
// a cluster that schedules nvidia.com/gpu, a GGUF model runs llama.cpp's
// CUDA build with every layer offloaded and the GPU requested; the
// deployed model names the GPU.
func TestDeployOnTheClustersNVIDIAGPU2209(t *testing.T) {
	m, c := newClusterManager(t, "text-generation", "gguf", "", fakeOpenAI(t, "acme/tiny"))
	withGPUs(m, c, "amd64", l4)
	ctx := context.Background()
	p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_L4", AcceleratorCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := m.Endpoint("p", "l", p.Endpoint)
	if d := e.Deployed; d.Device != "NVIDIA L4 (CUDA)" || d.GPUs != 1 || d.MachineType != CUDAMachineType || d.AcceleratorNote != "" ||
		d.AcceleratorType != "NVIDIA_L4" {
		t.Fatalf("deployed = %+v; want the cluster's L4", d)
	}
	if err := m.Run(ctx, "p", "l", p); err != nil {
		t.Fatal(err)
	}
	w := c.applied[workloadName(p.Endpoint)]
	if w.Image != LlamaCppCUDAImage || w.GPUs != 1 || !strings.Contains(strings.Join(w.Args, " "), "--n-gpu-layers 999") {
		t.Errorf("workload = %+v; want llama.cpp's CUDA build on one GPU", w)
	}
}

// vLLM on two GPUs: one tensor-parallel shard per GPU.
func TestDeployVLLMOnTwoGPUs2209(t *testing.T) {
	m, c := newClusterManager(t, "text-generation", "transformers", "", fakeVLLM(t))
	withGPUs(m, c, "amd64", ClusterGPUs{Count: 2, Name: "NVIDIA L4", ComputeCapability: "8.9"})
	ctx := context.Background()
	p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_L4", AcceleratorCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Run(ctx, "p", "l", p); err != nil {
		t.Fatal(err)
	}
	w := c.applied[workloadName(p.Endpoint)]
	if w.Image != VLLMCUDAImage || w.GPUs != 2 || !contains(w.Args, "--tensor-parallel-size=2") || !contains(w.Args, "--gpu-memory-utilization=0.95") {
		t.Errorf("workload = %+v; want vLLM's CUDA build on two GPUs", w)
	}
}

// With no machine_spec, a GPU cluster serves on its GPU, as Model Garden's
// default deployments are on an L4; an instance set to CPU does not.
func TestDefaultDeployUsesTheClustersGPU2209(t *testing.T) {
	m, c := newClusterManager(t, "text-generation", "gguf", "", fakeOpenAI(t, "acme/tiny"))
	withGPUs(m, c, "amd64", l4)
	ctx := context.Background()
	p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny"})
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := m.Endpoint("p", "l", p.Endpoint); e.Deployed.GPUs != 1 || e.Deployed.AcceleratorType != "NVIDIA_L4" {
		t.Errorf("default deploy = %+v; want the cluster's GPU", e.Deployed)
	}
	m.Accelerator = AcceleratorCPU
	p, err = m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", EndpointUserID: "cpu1"})
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := m.Endpoint("p", "l", p.Endpoint); e.Deployed.GPUs != 0 || e.Deployed.Device != "" {
		t.Errorf("default deploy with --accelerator cpu = %+v; want CPU", e.Deployed)
	}
}

// What cannot run on the GPU is served on CPU, saying why: more GPUs than
// the cluster has, an engine with no CUDA build for the node (TEI on an
// arm64 node), a Python runtime, and a deployment whose GPU has gone by
// the time it runs.
func TestCPUWhenTheGPUCannotServe2209(t *testing.T) {
	ctx := context.Background()
	t.Run("more GPUs than the cluster has", func(t *testing.T) {
		m, c := newClusterManager(t, "text-generation", "gguf", "", fakeOpenAI(t, "acme/tiny"))
		withGPUs(m, c, "amd64", l4)
		p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_L4", AcceleratorCount: 4})
		if err != nil {
			t.Fatal(err)
		}
		e, _ := m.Endpoint("p", "l", p.Endpoint)
		if e.Deployed.GPUs != 0 || !strings.Contains(e.Deployed.AcceleratorNote, "4 GPUs were asked for, and the instance's cluster has 1 (NVIDIA L4)") {
			t.Errorf("deployed = %+v", e.Deployed)
		}
	})
	t.Run("TEI on an arm64 node", func(t *testing.T) {
		m, c := newClusterManager(t, "feature-extraction", "sentence-transformers", "", fakeTEI())
		withGPUs(m, c, "arm64", l4)
		p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_L4"})
		if err != nil {
			t.Fatal(err)
		}
		e, _ := m.Endpoint("p", "l", p.Endpoint)
		if e.Deployed.GPUs != 0 || !strings.Contains(e.Deployed.AcceleratorNote, "Text Embeddings Inference has no CUDA build here for the NVIDIA L4") {
			t.Errorf("deployed = %+v", e.Deployed)
		}
		if err := m.Run(ctx, "p", "l", p); err != nil {
			t.Fatal(err)
		}
		if w := c.applied[workloadName(p.Endpoint)]; w.GPUs != 0 || w.Image != TEIArm64Image {
			t.Errorf("workload = %+v", w)
		}
	})
	t.Run("TEI on an amd64 node picks the GPU's build", func(t *testing.T) {
		m, c := newClusterManager(t, "feature-extraction", "sentence-transformers", "", fakeTEI())
		withGPUs(m, c, "amd64", ClusterGPUs{Count: 1, Name: "Tesla T4", ComputeCapability: "7.5"})
		p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_TESLA_T4"})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Run(ctx, "p", "l", p); err != nil {
			t.Fatal(err)
		}
		if w := c.applied[workloadName(p.Endpoint)]; w.GPUs != 1 || !strings.Contains(w.Image, "text-embeddings-inference:turing-1.9@") {
			t.Errorf("workload = %+v; want TEI's Turing build", w)
		}
	})
	t.Run("the GPU is gone at run", func(t *testing.T) {
		m, c := newClusterManager(t, "text-generation", "gguf", "", fakeOpenAI(t, "acme/tiny"))
		gc := withGPUs(m, c, "amd64", l4)
		p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_L4"})
		if err != nil {
			t.Fatal(err)
		}
		gc.gpus = ClusterGPUs{}
		if err := m.Run(ctx, "p", "l", p); err != nil {
			t.Fatal(err)
		}
		e, _ := m.Endpoint("p", "l", p.Endpoint)
		w := c.applied[workloadName(p.Endpoint)]
		if w.GPUs != 0 || w.Image != LlamaCppImage || e.Deployed.GPUs != 0 || e.Deployed.MachineType != CPUMachineType ||
			!strings.Contains(e.Deployed.AcceleratorNote, "no longer has the NVIDIA L4") {
			t.Errorf("workload = %+v, deployed = %+v", w, e.Deployed)
		}
	})
	t.Run("a cluster without GPUs", func(t *testing.T) {
		m, _ := newClusterManager(t, "text-generation", "gguf", "", fakeOpenAI(t, "acme/tiny"))
		p, err := m.Prepare(ctx, Request{Project: "p", Location: "l", HFModelID: "acme/tiny", AcceleratorType: "NVIDIA_L4"})
		if err != nil {
			t.Fatal(err)
		}
		if e, _ := m.Endpoint("p", "l", p.Endpoint); e.Deployed.GPUs != 0 || !strings.HasPrefix(e.Deployed.AcceleratorNote, "Served on CPU") {
			t.Errorf("deployed = %+v", e.Deployed)
		}
	})
}

// KubeCluster's GPU workload requests nvidia.com/gpu and tolerates GPU
// nodes' taint; GPUs reads the nodes' allocatable, name and compute
// capability; a pod waiting for a GPU says so.
func TestKubeClusterGPUs2209(t *testing.T) {
	f := &fakeKube{out: map[string]string{}}
	c := &KubeCluster{Namespace: "ns", Instance: "inst", Kube: k8s.NewWith(f, "", "", "ns")}
	dep, _ := c.Manifests(Workload{Name: "mg-1", Image: LlamaCppCUDAImage, GPUs: 1})
	var d struct {
		Spec struct {
			Template struct {
				Spec struct {
					Tolerations []map[string]string
					Containers  []struct {
						Resources struct{ Limits map[string]string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(dep, &d); err != nil {
		t.Fatal(err)
	}
	ps := d.Spec.Template.Spec
	if ps.Containers[0].Resources.Limits["nvidia.com/gpu"] != "1" || len(ps.Tolerations) != 1 || ps.Tolerations[0]["key"] != "nvidia.com/gpu" {
		t.Errorf("GPU pod spec = %+v", ps)
	}
	dep, _ = c.Manifests(Workload{Name: "mg-2", Image: LlamaCppImage})
	if strings.Contains(string(dep), "nvidia.com/gpu") {
		t.Errorf("a CPU workload asks for a GPU: %s", dep)
	}

	f.out["get nodes"] = "1|NVIDIA L4|8.9\n\n"
	if g, err := c.GPUs(context.Background()); err != nil || g != l4 {
		t.Errorf("GPUs = %+v, %v", g, err)
	}
	f.out["get nodes"] = "|\n"
	if g, _ := c.GPUs(context.Background()); g.Count != 0 {
		t.Errorf("GPUs of a CPU node = %+v", g)
	}

	o := c.observePod(context.Background(), "mg-1", "", "Pending", []struct{ Type, Status, Reason, Message string }{
		{"PodScheduled", "False", "Unschedulable", "0/1 nodes are available: 1 Insufficient nvidia.com/gpu."}}, nil)
	if o.Phase != PhasePending || !strings.HasPrefix(o.Message, "Waiting for a free NVIDIA GPU") {
		t.Errorf("observe = %+v", o)
	}
}

// A KubeCluster with a Proxy gives its deployments' pods HTTPS_PROXY and
// NO_PROXY, in both cases; one without, and a GKE deployment's manifests
// (Bare, the user's), have neither (PR #2456: the CI's egress block lets
// those pods out through its relay alone).
func TestKubeClusterProxyIsTheModelGardenPodsAlone(t *testing.T) {
	env := func(c *KubeCluster, w Workload) map[string]string {
		dep, _ := c.Manifests(w)
		var d struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Env []struct{ Name, Value string }
						}
					}
				}
			}
		}
		if err := json.Unmarshal(dep, &d); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, e := range d.Spec.Template.Spec.Containers[0].Env {
			out[e.Name] = e.Value
		}
		return out
	}
	const proxy = "http://172.17.0.1:41234"
	got := env(&KubeCluster{Namespace: "ns", Instance: "inst", Proxy: proxy}, Workload{Name: "mg-1", Image: TEIImage})
	for _, k := range []string{"HTTPS_PROXY", "https_proxy"} {
		if got[k] != proxy {
			t.Errorf("%s = %q, want %q", k, got[k], proxy)
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if !strings.Contains(got[k], ".svc") || !strings.Contains(got[k], "10.0.0.0/8") {
			t.Errorf("%s = %q, want the cluster's names and the private ranges", k, got[k])
		}
	}
	if _, ok := got["HTTP_PROXY"]; ok {
		t.Error("HTTP_PROXY is set: the relay takes HTTPS CONNECT only")
	}
	for name, c := range map[string]*KubeCluster{
		"no proxy": {Namespace: "ns", Instance: "inst"},
	} {
		if e := env(c, Workload{Name: "mg-1", Image: TEIImage}); e["HTTPS_PROXY"] != "" || e["NO_PROXY"] != "" {
			t.Errorf("%s: env %v", name, e)
		}
	}
	if e := env(&KubeCluster{Namespace: "default", Proxy: proxy}, Workload{Name: "mg-1", Image: TEIImage, Bare: true}); e["HTTPS_PROXY"] != "" {
		t.Errorf("a GKE deployment's manifests carry the instance's proxy: %v", e)
	}
}
