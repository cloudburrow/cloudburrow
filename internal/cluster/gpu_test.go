package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDetectGPUs2209: a host without the NVIDIA runtime is answered from
// docker info alone; one with it, not as default, gets a note naming the
// fix; one with it by default lists nvidia-smi's GPUs.
func TestDetectGPUs2209(t *testing.T) {
	ctx := context.Background()
	r := newRunner().script("docker info", `{"io.containerd.runc.v2":{},"runc":{}}|runc`+"\n", nil)
	h, err := DetectGPUs(ctx, r, "kindest/node:v1.36.4")
	if err != nil || h.Runtime || h.Usable() || r.ran("docker run") {
		t.Fatalf("no runtime: %+v, %v; ran docker run: %v", h, err, r.ran("docker run"))
	}

	r = newRunner().script("docker info", `{"nvidia":{"path":"nvidia-container-runtime"},"runc":{}}|runc`, nil)
	h, _ = DetectGPUs(ctx, r, "kindest/node:v1.36.4")
	if !h.Runtime || h.Default || h.Usable() || !strings.Contains(h.Note, "--set-as-default") {
		t.Fatalf("runtime not default: %+v", h)
	}

	r = newRunner().script("docker info", `{"nvidia":{"path":"nvidia-container-runtime"},"runc":{}}|nvidia`, nil).
		script("docker run", "0, NVIDIA L4, GPU-0f1e, 8.9\n", nil)
	h, _ = DetectGPUs(ctx, r, "kindest/node:v1.36.4")
	if !h.Usable() || len(h.GPUs) != 1 || h.GPUs[0] != (GPU{Index: 0, Name: "NVIDIA L4", UUID: "GPU-0f1e", ComputeCapability: "8.9"}) {
		t.Fatalf("GPU host: %+v", h)
	}
	if !r.ran("--entrypoint nvidia-smi kindest/node:v1.36.4 --query-gpu=index,name,uuid,compute_cap --format=csv,noheader") ||
		!r.ran("NVIDIA_DRIVER_CAPABILITIES=utility") || !r.ran("--network none") {
		t.Errorf("nvidia-smi was not run in the node image: %v", r.calls)
	}

	r = newRunner().script("docker info", `{"nvidia":{}}|nvidia`, nil).script("docker run", "", errors.New("exit status 1"))
	if h, _ = DetectGPUs(ctx, r, "img:1"); h.Usable() || !strings.Contains(h.Note, "nvidia-smi") {
		t.Fatalf("nvidia-smi failing: %+v", h)
	}
}

func TestParseGPUsAndLabels2209(t *testing.T) {
	got := ParseGPUs("0, NVIDIA L4, GPU-a, 8.9\n1, Tesla T4, GPU-b, [N/A]\nnot a gpu\n\n")
	if len(got) != 2 || got[1].Name != "Tesla T4" || got[1].ComputeCapability != "" {
		t.Fatalf("ParseGPUs = %+v", got)
	}
	for in, want := range map[string]string{"NVIDIA L4": "NVIDIA-L4", "NVIDIA A100-SXM4-80GB": "NVIDIA-A100-SXM4-80GB", " NVIDIA RTX PRO 6000 (Blackwell) ": "NVIDIA-RTX-PRO-6000-Blackwell"} {
		if got := GPULabelValue(in); got != want {
			t.Errorf("GPULabelValue(%q) = %q, want %q", in, got, want)
		}
	}
	if SumCounts("1\n\n2\nx\n") != 3 {
		t.Error("SumCounts")
	}
}

// TestKindConfigMountsTheGPUs2209: the node of a GPU host's cluster mounts
// /dev/null where the toolkit reads the devices a container is given.
func TestKindConfigMountsTheGPUs2209(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteConfigOptions(dir, ConfigOptions{Mappings: []PortMapping{{HostPort: 20080, NodePort: 31080}}, GPUs: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	cfg := string(b)
	want := "  - role: control-plane\n    extraMounts:\n      - hostPath: /dev/null\n        containerPath: /var/run/nvidia-container-devices/all\n    extraPortMappings:\n"
	if !strings.Contains(cfg, want) {
		t.Fatalf("config has no GPU mount before its port mappings:\n%s", cfg)
	}
	path, _ = WriteConfigOptions(dir, ConfigOptions{})
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "nvidia") {
		t.Fatalf("a CPU cluster's config mounts the GPUs:\n%s", b)
	}
}

// TestSetupGPU2209: the node is set up by the script, labelled, the
// device plugin applied (its image pinned by digest), and SetupGPU waits
// for the advertised nvidia.com/gpu.
func TestSetupGPU2209(t *testing.T) {
	r := newRunner().
		script("kind get nodes", "cloudburrow-lab-control-plane\n", nil).
		script("docker inspect", "/var/lib/containerd\n"+GPUDevicesMount+"\n/lib/modules\n", nil).
		script("docker exec", "Reading package lists...\nDone\n0, NVIDIA L4, GPU-a, 8.9\n", nil)
	c := newTestCluster(t, r, "cloudburrow-lab")
	// The capacity query answers 1; the label and apply calls the
	// fallback's nothing.
	r.script("kubectl --kubeconfig "+c.opts.Kubeconfig+" get nodes", "1\n", nil)
	var steps []string
	gpus, err := c.SetupGPU(context.Background(), func(s string) { steps = append(steps, s) })
	if err != nil {
		t.Fatal(err)
	}
	if len(gpus) != 1 || gpus[0].Name != "NVIDIA L4" {
		t.Fatalf("SetupGPU = %+v", gpus)
	}
	for _, want := range []string{
		"docker exec cloudburrow-lab-control-plane bash -c set -eu",
		"nvidia-ctk runtime configure --runtime=containerd --set-as-default",
		"nvidia-container-toolkit='" + NVIDIAToolkitVersion + "'",
		"grep -q '^fpr:::::::::" + NVIDIAKeyFingerprint + ":'",
		"ModifyDeviceFiles: 0",
		"label node cloudburrow-lab-control-plane --overwrite cloudburrow.dev/gpu=NVIDIA-L4 cloudburrow.dev/gpu-ready=true cloudburrow.dev/gpu-compute-capability=8.9",
		" apply -f ",
		"annotate node cloudburrow-lab-control-plane --overwrite cloudburrow.dev/gpu-name=NVIDIA L4",
	} {
		if !r.ran(want) {
			t.Errorf("SetupGPU did not run %q:\n%s", want, strings.Join(r.calls, "\n"))
		}
	}
	if len(steps) != 3 {
		t.Errorf("progress = %q", steps)
	}
	if !strings.Contains(DevicePluginManifest(), "image: nvcr.io/nvidia/k8s-device-plugin:v0.20.2@sha256:") {
		t.Error("the device plugin's image is not pinned by digest")
	}
}

// A node made before the host had GPUs has no devices mount, which cannot
// be added in place: SetupGPU says so and changes nothing.
func TestSetupGPUWithoutTheMount2209(t *testing.T) {
	r := newRunner().
		script("kind get nodes", "cloudburrow-lab-control-plane\n", nil).
		script("docker inspect", "/var/lib/containerd\n", nil)
	c := newTestCluster(t, r, "cloudburrow-lab")
	if _, err := c.SetupGPU(context.Background(), nil); !errors.Is(err, ErrNoGPUMount) {
		t.Fatalf("SetupGPU = %v, want ErrNoGPUMount", err)
	}
	if r.ran("docker exec") || r.ran("apply") {
		t.Errorf("SetupGPU changed the node: %v", r.calls)
	}
}

// A node whose setup ends with no GPU listed (the host's runtime ignores
// the volume mount) is refused, naming the setting.
func TestSetupGPUNodeSeesNone2209(t *testing.T) {
	r := newRunner().
		script("kind get nodes", "cloudburrow-lab-control-plane\n", nil).
		script("docker inspect", GPUDevicesMount+"\n", nil).
		script("docker exec", "Done\n", nil)
	c := newTestCluster(t, r, "cloudburrow-lab")
	if _, err := c.SetupGPU(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "accept-nvidia-visible-devices-as-volume-mounts") {
		t.Fatalf("SetupGPU = %v", err)
	}
}

// The device plugin and the toolkit are dependencies.json's byoc pins.
func TestGPUPinsMatchDependencies2209(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Components struct {
			BYOC struct {
				Plugin  struct{ Image, Digest string }         `json:"nvidiaDevicePlugin"`
				Toolkit struct{ Version, Verification string } `json:"nvidiaContainerToolkit"`
			} `json:"byoc"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	if p := d.Components.BYOC.Plugin; p.Image+"@"+p.Digest != DevicePluginImage {
		t.Errorf("dependencies.json byoc.nvidiaDevicePlugin = %s@%s; the node runs %s", p.Image, p.Digest, DevicePluginImage)
	}
	tk := d.Components.BYOC.Toolkit
	if tk.Version != NVIDIAToolkitVersion || !strings.Contains(tk.Verification, NVIDIAKeyFingerprint) {
		t.Errorf("dependencies.json byoc.nvidiaContainerToolkit = %+v; the node installs %s with key %s", tk, NVIDIAToolkitVersion, NVIDIAKeyFingerprint)
	}
}

// TestSetupGPUOffline2696: under `up --offline` the node's script refuses
// before apt when NVIDIA's container toolkit is missing (it cannot be
// downloaded), and SetupGPUOffline reports that, applying no device
// plugin; SetupGPU's script has no such refusal.
func TestSetupGPUOffline2696(t *testing.T) {
	r := newRunner().
		script("kind get nodes", "cloudburrow-lab-control-plane\n", nil).
		script("docker inspect", "/var/lib/containerd\n"+GPUDevicesMount+"\n", nil).
		script("docker exec", "", errors.New("exit status 3: NVIDIA's container toolkit is not installed in the node, and up --offline cannot download it"))
	c := newTestCluster(t, r, "cloudburrow-lab")
	if _, err := c.SetupGPUOffline(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "up --offline") {
		t.Fatalf("SetupGPUOffline = %v", err)
	}
	if !r.ran("up --offline cannot download it from NVIDIA's apt repository") {
		t.Errorf("the node's script has no offline refusal:\n%s", strings.Join(r.calls, "\n"))
	}
	if r.ran(" apply -f ") {
		t.Error("SetupGPUOffline applied the device plugin after the node's setup failed")
	}
	if strings.Contains(GPUNodeScript(false), "up --offline") {
		t.Error("SetupGPU's script refuses offline")
	}
}
