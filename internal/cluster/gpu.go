package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NVIDIA GPUs in the cluster (#2209 round 8): on a compute host whose
// Docker runs containers with the NVIDIA Container Toolkit's runtime (a GPU
// VM `cloudburrow cloud create --size gpu` made, whose cloud-init sets the
// toolkit up, or an ssh:// host set up alike), the kind node gets the
// host's GPUs and Kubernetes schedules them as nvidia.com/gpu. It follows
// NVIDIA's own kind recipe (github.com/NVIDIA/nvkind, Apache-2.0):
//
//   - the host's Docker runs every container with the nvidia runtime and
//     reads NVIDIA_VISIBLE_DEVICES from volume mounts
//     (accept-nvidia-visible-devices-as-volume-mounts), so the node,
//     created with /dev/null mounted at
//     /var/run/nvidia-container-devices/all, is given every GPU;
//   - in the node, the driver's /proc params are patched so the node does
//     not make device files of its own, the toolkit is installed (pinned,
//     its apt key checked, as the VM's cloud-init does) and containerd's
//     default runtime is nvidia;
//   - NVIDIA's device plugin (k8s-device-plugin, Apache-2.0) advertises
//     the GPUs as nvidia.com/gpu, which Model Garden's and Cloud Run's
//     GPU workloads request.
//
// Nothing here can be run without a GPU: the steps are unit-tested against
// a fake docker and kubectl, and a real GPU VM is the user's check
// (docs/byoc.md, Test it on your account). UNVERIFIED on real hardware
// (re-read 2026-12-02).

// GPUDevicesMount is where a container of a host whose toolkit accepts
// NVIDIA_VISIBLE_DEVICES as volume mounts names the GPUs it is given:
// nvkind's mount of /dev/null there gives the node every GPU.
const GPUDevicesMount = "/var/run/nvidia-container-devices/all"

// GPUResource is the device plugin's extended resource.
const GPUResource = "nvidia.com/gpu"

// GPULabel and GPUComputeLabel are the node's labels CloudBurrow sets: the
// GPU's name with spaces as dashes (NVIDIA-L4) and its CUDA compute
// capability (8.9), which picks Text Embeddings Inference's build.
//
// GPUNameAnnotation is the GPU's name as nvidia-smi gives it, which a
// label value cannot hold.
const (
	GPUNameAnnotation = "cloudburrow.dev/gpu-name"
	GPULabel          = "cloudburrow.dev/gpu"
	GPUComputeLabel   = "cloudburrow.dev/gpu-compute-capability"
)

// NVIDIAToolkitVersion and NVIDIAKeyFingerprint are the toolkit installed
// in the node: the same release, and the same apt key check, as the GPU
// VM's cloud-init (internal/byoc NVIDIAToolkitVersion).
const (
	NVIDIAToolkitVersion = "1.20.2-1"
	NVIDIAKeyFingerprint = "C95B321B61E88C1809C4F759DDCAE044F796ECB0"
)

// DevicePluginImage is NVIDIA's device plugin, v0.20.2 (Apache-2.0,
// dependencies.json components.nvidiaDevicePlugin), pinned by its index
// digest (linux/amd64 and linux/arm64).
const DevicePluginImage = "nvcr.io/nvidia/k8s-device-plugin:v0.20.2@sha256:7673383d44a84bece724d9ca8feeadf4eee69cd46475fdff614cbbca6732d463"

// GPU is one GPU of the compute host, as nvidia-smi reports it.
type GPU struct {
	Index             int    `json:"index"`
	Name              string `json:"name"`
	UUID              string `json:"uuid,omitempty"`
	ComputeCapability string `json:"computeCapability,omitempty"`
}

// GPUHost is what DetectGPUs found on the compute host's Docker.
type GPUHost struct {
	// Runtime says the host's Docker has the nvidia runtime; Default that
	// it is the default runtime, which the node needs (kind cannot give a
	// node another runtime).
	Runtime, Default bool
	GPUs             []GPU
	// Note is why the host's GPUs cannot reach the cluster, when it has
	// the runtime but something is missing.
	Note string
}

// Usable says the cluster can be given the host's GPUs.
func (h GPUHost) Usable() bool { return h.Default && len(h.GPUs) > 0 }

// DetectGPUs asks the compute host's Docker whether it runs the NVIDIA
// runtime by default and, if so, which GPUs a container sees, with
// nvidia-smi (which the toolkit puts in a container that asks for the
// utility capability) in nodeImage, the kind node image the cluster pulls
// anyway. A host without the runtime (Docker Desktop, a CPU VM) is
// answered from `docker info` alone.
func DetectGPUs(ctx context.Context, r Runner, nodeImage string) (GPUHost, error) {
	out, err := r.Run(ctx, "docker", "info", "--format", "{{json .Runtimes}}|{{.DefaultRuntime}}")
	if err != nil {
		return GPUHost{}, err
	}
	runtimes, def, _ := strings.Cut(strings.TrimSpace(out), "|")
	var rt map[string]json.RawMessage
	_ = json.Unmarshal([]byte(runtimes), &rt)
	var h GPUHost
	if _, ok := rt["nvidia"]; !ok {
		return h, nil
	}
	h.Runtime = true
	if strings.TrimSpace(def) != "nvidia" {
		h.Note = "the compute host's Docker has the NVIDIA runtime, but not as its default runtime, which the cluster's node needs: " +
			"run `sudo nvidia-ctk runtime configure --runtime=docker --set-as-default` and " +
			"`sudo nvidia-ctk config --in-place --set accept-nvidia-visible-devices-as-volume-mounts=true` there, restart Docker, " +
			"then delete and start the instance again"
		return h, nil
	}
	h.Default = true
	out, err = r.Run(ctx, "docker", "run", "--rm", "--network", "none",
		"-e", "NVIDIA_VISIBLE_DEVICES=all", "-e", "NVIDIA_DRIVER_CAPABILITIES=utility",
		"--entrypoint", "nvidia-smi", nodeImage, "--query-gpu=index,name,uuid,compute_cap", "--format=csv,noheader")
	if err != nil {
		h.Note = "nvidia-smi found no GPU on the compute host: " + strings.TrimSpace(err.Error())
		return h, nil
	}
	h.GPUs = ParseGPUs(out)
	if len(h.GPUs) == 0 {
		h.Note = "nvidia-smi listed no GPU on the compute host"
	}
	return h, nil
}

// ParseGPUs reads nvidia-smi's --query-gpu=index,name,uuid,compute_cap
// --format=csv,noheader lines.
func ParseGPUs(out string) []GPU {
	var gpus []GPU
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, ",")
		if len(f) < 2 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		idx, err := strconv.Atoi(f[0])
		if err != nil || f[1] == "" {
			continue
		}
		g := GPU{Index: idx, Name: f[1]}
		if len(f) > 2 {
			g.UUID = f[2]
		}
		if len(f) > 3 && f[3] != "[N/A]" {
			g.ComputeCapability = f[3]
		}
		gpus = append(gpus, g)
	}
	return gpus
}

var labelUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// GPULabelValue is a GPU name as a label value: NVIDIA L4 is NVIDIA-L4.
func GPULabelValue(name string) string {
	v := strings.Trim(labelUnsafe.ReplaceAllString(strings.TrimSpace(name), "-"), "-._")
	if len(v) > 63 {
		v = strings.TrimRight(v[:63], "-._")
	}
	return v
}

// GPUNodeScript makes a kind node created with GPUDevicesMount run GPU
// containers: nvkind's PatchProcDriverNvidia, InstallContainerToolkit
// (pinned, the key checked) and ConfigureContainerRuntime (nvidia as
// containerd's default, as on the host). Each step is skipped when done,
// so a warm start only patches /proc again (a mount, lost when the node
// restarts). It ends by listing the GPUs the node sees.
//
// Offline (`up --offline`, #2696) the toolkit cannot be downloaded: a node
// without it refuses at once, saying why, rather than wait on apt; a node
// that has it (a warm start) goes on, and the device plugin's image comes
// from the offline cache through the nodes' image mirror (prefetch's gpu
// group).
func GPUNodeScript(offline bool) string {
	refuse := ""
	if offline {
		refuse = `  echo "NVIDIA's container toolkit ` + NVIDIAToolkitVersion + ` is not installed in the node, and up --offline cannot download it from NVIDIA's apt repository: start the instance online once on this host to install it" >&2
  exit 3
`
	}
	return `set -eu
if [ -e /proc/driver/nvidia/params ] && grep -q '^ModifyDeviceFiles: 1$' /proc/driver/nvidia/params; then
  umount -R /proc/driver/nvidia
  cp /proc/driver/nvidia/params /root/gpu-params
  sed -i 's/^ModifyDeviceFiles: 1$/ModifyDeviceFiles: 0/' /root/gpu-params
  mount --bind /root/gpu-params /proc/driver/nvidia/params
fi
if [ "$(dpkg-query -W -f='${Version}' nvidia-container-toolkit 2>/dev/null || true)" != '` + NVIDIAToolkitVersion + `' ]; then
` + refuse + `  export DEBIAN_FRONTEND=noninteractive
  apt-get update
  apt-get install -y --no-install-recommends gpg curl ca-certificates
  mkdir -p /etc/apt/keyrings
  curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey -o /etc/apt/keyrings/nvidia-container-toolkit.asc
  gpg --show-keys --with-colons /etc/apt/keyrings/nvidia-container-toolkit.asc | grep -q '^fpr:::::::::` + NVIDIAKeyFingerprint + `:'
  echo 'deb [signed-by=/etc/apt/keyrings/nvidia-container-toolkit.asc] https://nvidia.github.io/libnvidia-container/stable/deb/$(ARCH) /' > /etc/apt/sources.list.d/nvidia-container-toolkit.list
  apt-get update
  apt-get install -y --no-install-recommends nvidia-container-toolkit='` + NVIDIAToolkitVersion + `' nvidia-container-toolkit-base='` + NVIDIAToolkitVersion + `' libnvidia-container-tools='` + NVIDIAToolkitVersion + `' libnvidia-container1='` + NVIDIAToolkitVersion + `'
fi
if ! grep -rqs nvidia-container-runtime /etc/containerd/; then
  nvidia-ctk runtime configure --runtime=containerd --set-as-default
  systemctl restart containerd
fi
nvidia-smi --query-gpu=index,name,uuid,compute_cap --format=csv,noheader
`
}

// DevicePluginManifest is NVIDIA's static DaemonSet
// (deployments/static/nvidia-device-plugin.yml at v0.20.2), with its image
// pinned by digest and CloudBurrow's ownership label.
func DevicePluginManifest() string {
	return `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: nvidia-device-plugin-daemonset
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: cloudburrow
spec:
  selector:
    matchLabels:
      name: nvidia-device-plugin-ds
  updateStrategy:
    type: RollingUpdate
  template:
    metadata:
      labels:
        name: nvidia-device-plugin-ds
    spec:
      nodeSelector:
        ` + GPULabel + `-ready: "true"
      tolerations:
      - key: nvidia.com/gpu
        operator: Exists
        effect: NoSchedule
      priorityClassName: "system-node-critical"
      containers:
      - image: ` + DevicePluginImage + `
        name: nvidia-device-plugin-ctr
        env: []
        securityContext:
          allowPrivilegeEscalation: false
          capabilities:
            drop: ["ALL"]
        volumeMounts:
        - name: kubelet-device-plugins-dir
          mountPath: /var/lib/kubelet/device-plugins
      volumes:
      - name: kubelet-device-plugins-dir
        hostPath:
          path: /var/lib/kubelet/device-plugins
          type: Directory
`
}

// GPUSetupTimeout bounds SetupGPU: the toolkit's install in the node and
// the device plugin's image pull, on the VM's own network.
const GPUSetupTimeout = 10 * time.Minute

// ErrNoGPUMount is SetupGPU's answer for a node created without
// GPUDevicesMount (a cluster made before the host had GPUs): it cannot be
// given one in place.
var ErrNoGPUMount = errors.New("the cluster's node was created without the GPU devices mount")

// SetupGPU gives the cluster's nodes the host's GPUs: each node is set up
// by GPUNodeScript, labelled with its GPU and marked ready for the device
// plugin, the plugin is applied, and it waits until the nodes advertise
// nvidia.com/gpu. It returns the GPUs the cluster schedules.
func (c *Cluster) SetupGPU(ctx context.Context, progress func(string)) ([]GPU, error) {
	return c.setupGPU(ctx, progress, false)
}

// SetupGPUOffline is SetupGPU for `up --offline` (#2696): a node without
// NVIDIA's container toolkit refuses rather than download it
// (GPUNodeScript).
func (c *Cluster) SetupGPUOffline(ctx context.Context, progress func(string)) ([]GPU, error) {
	return c.setupGPU(ctx, progress, true)
}

func (c *Cluster) setupGPU(ctx context.Context, progress func(string), offline bool) ([]GPU, error) {
	if progress == nil {
		progress = func(string) {}
	}
	nodes, err := c.nodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("cluster %s has no node", c.opts.Name)
	}
	var all []GPU
	for _, node := range nodes {
		mounts, err := c.runner.Run(ctx, "docker", "inspect", "--format", "{{range .Mounts}}{{.Destination}}\n{{end}}", node)
		if err != nil {
			return nil, err
		}
		if !hasLine(mounts, GPUDevicesMount) {
			return nil, fmt.Errorf("%w (%s): delete the instance and start it again on this host to give it the GPUs", ErrNoGPUMount, node)
		}
		progress("Setting up NVIDIA's container toolkit in " + node)
		out, err := c.runner.Run(ctx, "docker", "exec", node, "bash", "-c", GPUNodeScript(offline))
		if err != nil {
			return nil, fmt.Errorf("set up the GPUs in %s: %w (the host's NVIDIA runtime must accept NVIDIA_VISIBLE_DEVICES as volume mounts: "+
				"`nvidia-ctk config --in-place --set accept-nvidia-visible-devices-as-volume-mounts=true`)", node, err)
		}
		gpus := ParseGPUs(lastLines(out))
		if len(gpus) == 0 {
			return nil, fmt.Errorf("%s sees no GPU after its setup: the host's NVIDIA runtime must be Docker's default and accept NVIDIA_VISIBLE_DEVICES "+
				"as volume mounts (accept-nvidia-visible-devices-as-volume-mounts=true)", node)
		}
		all = append(all, gpus...)
		labels := []string{"label", "node", node, "--overwrite", GPULabel + "=" + GPULabelValue(gpus[0].Name), GPULabel + "-ready=true"}
		if cc := gpus[0].ComputeCapability; cc != "" {
			labels = append(labels, GPUComputeLabel+"="+cc)
		}
		if _, err := c.upKubectl(ctx, labels...); err != nil {
			return nil, err
		}
		if _, err := c.upKubectl(ctx, "annotate", "node", node, "--overwrite", GPUNameAnnotation+"="+gpus[0].Name); err != nil {
			return nil, err
		}
	}
	progress("Starting NVIDIA's device plugin")
	dir, err := os.MkdirTemp("", "cloudburrow-gpu-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	manifest := filepath.Join(dir, "nvidia-device-plugin.yaml")
	if err := os.WriteFile(manifest, []byte(DevicePluginManifest()), 0o600); err != nil {
		return nil, err
	}
	if _, err := c.upKubectl(ctx, "apply", "-f", manifest); err != nil {
		return nil, fmt.Errorf("apply NVIDIA's device plugin: %w", err)
	}
	progress("Waiting for the node to advertise " + GPUResource)
	deadline := time.Now().Add(GPUSetupTimeout)
	for {
		n, err := c.GPUCapacity(ctx)
		if err == nil && n >= len(all) {
			return all, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the cluster's nodes did not advertise %d %s within %s (they advertise %d): see `kubectl -n kube-system logs ds/nvidia-device-plugin-daemonset`",
				len(all), GPUResource, GPUSetupTimeout, n)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// GPUCapacity is the nvidia.com/gpu the cluster's nodes can allocate.
func (c *Cluster) GPUCapacity(ctx context.Context) (int, error) {
	out, err := c.kubectl(ctx, "get", "nodes", "-o", `jsonpath={range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}`)
	if err != nil {
		return 0, err
	}
	return SumCounts(out), nil
}

// SumCounts adds the integers of out's lines, ignoring the empty ones.
func SumCounts(out string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if v, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && v > 0 {
			n += v
		}
	}
	return n
}

func hasLine(out, want string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

// lastLines is out's lines after the last that is not nvidia-smi's: the
// script's apt output comes first.
func lastLines(out string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	i := len(lines)
	for i > 0 && len(ParseGPUs(lines[i-1])) == 1 {
		i--
	}
	return strings.Join(lines[i:], "\n")
}

// ExecRunner is the Runner that runs the real docker, kind and kubectl.
func ExecRunner() Runner { return execRunner{} }

// GPUStateFile is where `up` records, in the instance's directory, what it
// found and did about the compute host's GPUs, for the console.
const GPUStateFile = "gpu.json"

// GPU states.
const (
	GPUStateSettingUp = "setting-up"
	GPUStateReady     = "ready"
	GPUStateFailed    = "failed"
	// GPUStateUnusable is a host with the NVIDIA runtime whose GPUs the
	// cluster cannot be given (GPUHost.Note says why).
	GPUStateUnusable = "unusable"
)

// GPUState is the instance's GPUs in the cluster.
type GPUState struct {
	State   string    `json:"state"`
	Message string    `json:"message,omitempty"`
	GPUs    []GPU     `json:"gpus,omitempty"`
	Updated time.Time `json:"updated"`
}

// SaveGPUState writes s into the instance directory dir; a zero s removes
// the file (a host with no NVIDIA runtime).
func SaveGPUState(dir string, s GPUState) error {
	path := filepath.Join(dir, GPUStateFile)
	if s.State == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// LoadGPUState reads the instance's GPU state; ok is false when it has
// none.
func LoadGPUState(dir string) (s GPUState, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, GPUStateFile))
	if err != nil || json.Unmarshal(b, &s) != nil || s.State == "" {
		return GPUState{}, false
	}
	return s, true
}

// GPUSummary is the GPUs in words: "1 × NVIDIA L4", "2 × NVIDIA T4".
func GPUSummary(gpus []GPU) string {
	counts, order := map[string]int{}, []string{}
	for _, g := range gpus {
		if counts[g.Name] == 0 {
			order = append(order, g.Name)
		}
		counts[g.Name]++
	}
	parts := make([]string, 0, len(order))
	for _, n := range order {
		parts = append(parts, fmt.Sprintf("%d × %s", counts[n], n))
	}
	return strings.Join(parts, ", ")
}
