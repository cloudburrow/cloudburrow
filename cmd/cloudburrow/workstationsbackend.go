package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/workstations"
)

// workstationsBackend runs Cloud Workstations' workstations (#3374): each
// running workstation is a pod of its configuration's container image in
// the instance's kind cluster.
//
//   - Its machine type's vCPUs and memory are the container's requests and
//     limits (a Guaranteed pod), and its accelerators nvidia.com/gpu. A
//     host that cannot fit them leaves the pod unschedulable
//     ("Insufficient cpu"): the start fails as Compute Engine's stockout,
//     and nothing runs smaller.
//   - The pod's cgroup is pinned (cpuset) to that many of the node's
//     cores, before its container starts: an init container waits for the
//     pin. So nproc, and anything that sizes itself by the CPUs it may run
//     on, sees the machine type's vCPUs, as on its VM.
//   - The persistent directory is a PersistentVolumeClaim kept across stop
//     and start; ephemeral directories are emptyDirs.
//   - It runs privileged, as Google's predefined images expect (they start
//     Docker in the container), with its configuration's env, command,
//     args, working directory and run-as user.
//   - A NetworkPolicy lets it reach DNS, the instance's pods and private
//     addresses (the host's ports), and nothing on the internet.
//   - Google's predefined images (cloud-workstations-images) are pulled by
//     the host's Docker, with no credentials, and imported into the nodes,
//     whose own pulls of *-docker.pkg.dev go to the instance's Artifact
//     Registry; any other image is pulled by the nodes, as a Cloud Run
//     revision's is.
type workstationsBackend struct {
	cfg       config.Config
	installer *components.Installer
	dialer    *netfwd.PodDialer
	loader    *images.Loader
	logw      io.Writer

	// pin serialises the choice of cores, so two starts do not take the
	// same ones.
	pin sync.Mutex
	// image serialises imports of an image.
	image sync.Mutex
}

const (
	wsLabel         = "cloudburrow.dev/workstation"
	wsCPUSetAnno    = "cloudburrow.dev/cpuset"
	wsGateDir       = "/cloudburrow-gate"
	wsPolicyName    = "workstations-egress"
	wsStartTimeout  = 20 * time.Minute
	wsSchedulePoll  = time.Second
	wsUnschedulable = 2 * time.Minute
)

func newWorkstationsBackend(cfg config.Config, logw io.Writer) (*workstationsBackend, error) {
	d, err := netfwd.NewPodDialer(cfg.KubeconfigPath())
	if err != nil {
		return nil, fmt.Errorf("Cloud Workstations: the cluster's API server: %w", err)
	}
	return &workstationsBackend{cfg: cfg, dialer: d, logw: logw,
		installer: &components.Installer{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace, Instance: cfg.Name},
		loader:    &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}}, nil
}

func (b *workstationsBackend) ns() string { return b.cfg.Cluster.Namespace }

func (b *workstationsBackend) logf(format string, args ...any) {
	if b.logw != nil {
		fmt.Fprintf(b.logw, "cloudburrow: Cloud Workstations: "+format+"\n", args...)
	}
}

func (b *workstationsBackend) kubectl(ctx context.Context, args ...string) (string, error) {
	return b.installer.Kubectl(ctx, append([]string{"-n", b.ns()}, args...)...)
}

// predefinedImage reports whether ref is one of Google's predefined
// Cloud Workstations images, which the host pulls.
func predefinedImage(ref string) bool {
	return strings.Contains(ref, "-docker.pkg.dev/cloud-workstations-images/")
}

// wsDockerEnv is the environment the host's Docker pulls a predefined
// image with: an empty client configuration, so no credential helper (a
// gcloud one would read the user's gcloud credentials) runs, and the
// current context's daemon named directly.
func wsDockerEnv(ctx context.Context, dir string) ([]string, error) {
	if err := os.WriteFile(dir+"/config.json", []byte("{}"), 0o600); err != nil {
		return nil, err
	}
	env := append(os.Environ(), "DOCKER_CONFIG="+dir)
	if os.Getenv("DOCKER_HOST") == "" {
		out, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if err != nil {
			return nil, fmt.Errorf("docker context inspect: %w", err)
		}
		if h := strings.TrimSpace(string(out)); h != "" {
			env = append(env, "DOCKER_HOST="+h)
		}
	}
	return env, nil
}

func wsRun(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker %s: %w: %s", args[0], err, vmTail(string(out), 5))
	}
	return string(out), nil
}

// nodeRef is the name a predefined image has on the nodes: ref itself, or
// for a digest reference (REPO@sha256:HEX), REPO:cloudburrow-HEX[:16], since
// an archive `docker save` writes of a digest reference carries no name
// (and its manifest is rewritten, so the digest would not match either).
func nodeRef(ref string) string {
	repo, digest, ok := strings.Cut(ref, "@sha256:")
	if !ok || len(digest) < 16 {
		return ref
	}
	return repo + ":cloudburrow-" + digest[:16]
}

// ensureImage puts a predefined image on every node, under nodeRef(ref).
func (b *workstationsBackend) ensureImage(ctx context.Context, ref string) error {
	if !predefinedImage(ref) {
		return nil
	}
	local := nodeRef(ref)
	b.image.Lock()
	defer b.image.Unlock()
	nodes, err := b.loader.Nodes(ctx)
	if err != nil {
		return err
	}
	missing := false
	for _, n := range nodes {
		if !b.loader.NodeHas(ctx, n, local) {
			missing = true
		}
	}
	if !missing {
		return nil
	}
	dir, err := os.MkdirTemp("", "cloudburrow-ws-image-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	env, err := wsDockerEnv(ctx, dir)
	if err != nil {
		return err
	}
	if _, err := wsRun(ctx, env, "image", "inspect", "--format", "{{.Id}}", ref); err != nil {
		start := time.Now()
		b.logf("pulling %s", ref)
		if out, err := wsRun(ctx, env, "pull", ref); err != nil {
			// Google publishes its predefined images for linux/amd64
			// alone; an arm64 node runs them through binfmt_misc.
			if !strings.Contains(out, "no matching manifest") {
				return fmt.Errorf("pull %s: %w", ref, err)
			}
			if _, err := wsRun(ctx, env, "pull", "--platform", "linux/amd64", ref); err != nil {
				return fmt.Errorf("pull %s: %w", ref, err)
			}
		}
		b.logf("pulled %s in %s", ref, time.Since(start).Round(time.Second))
	}
	platform, err := wsRun(ctx, env, "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", ref)
	if err != nil {
		return err
	}
	platform = strings.TrimSpace(platform)
	if err := dockergc.Reference(ctx, vmDocker, b.cfg.Name, ref); err != nil {
		b.logf("record %s for cloudburrow gc: %v", ref, err)
	}
	if local != ref {
		if _, err := wsRun(ctx, env, "tag", ref, local); err != nil {
			return err
		}
	}
	archive := dir + "/image.tar"
	if _, err := wsRun(ctx, env, "save", "--platform", platform, "-o", archive, local); err != nil {
		return err
	}
	l := *b.loader
	l.Platform = platform
	start := time.Now()
	if err := l.ImportArchive(ctx, archive, local); err != nil {
		return err
	}
	b.logf("imported %s (%s) into the nodes in %s", ref, platform, time.Since(start).Round(time.Second))
	return nil
}

// wsPolicy is the workstations' egress: DNS, the instance's pods, and
// private addresses (the host's ports through the kind network's
// gateway), and not the internet.
func (b *workstationsBackend) wsPolicy() string {
	m := map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
		"metadata": map[string]any{"name": wsPolicyName, "namespace": b.ns(),
			"labels": map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "workstations"}},
		"spec": map[string]any{
			"podSelector": map[string]any{"matchExpressions": []any{map[string]any{"key": wsLabel, "operator": "Exists"}}},
			"policyTypes": []string{"Egress"},
			"egress": []any{
				map[string]any{"ports": []any{map[string]any{"protocol": "UDP", "port": 53}, map[string]any{"protocol": "TCP", "port": 53}}},
				map[string]any{"to": []any{map[string]any{"podSelector": map[string]any{}}}},
				map[string]any{"to": []any{
					map[string]any{"ipBlock": map[string]any{"cidr": "10.0.0.0/8"}},
					map[string]any{"ipBlock": map[string]any{"cidr": "172.16.0.0/12"}},
					map[string]any{"ipBlock": map[string]any{"cidr": "192.168.0.0/16"}}}},
			}}}
	out, _ := json.Marshal(m)
	return string(out)
}

func (b *workstationsBackend) pvc(sp workstations.Spec) string {
	m := map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": sp.DiskKey, "namespace": b.ns(), "labels": map[string]string{
			k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "workstations", "cloudburrow.dev/workstation-disk": sp.DiskKey}},
		"spec": map[string]any{"accessModes": []string{"ReadWriteOnce"},
			"resources": map[string]any{"requests": map[string]string{"storage": strconv.Itoa(int(sp.DiskGb)) + "Gi"}}}}
	out, _ := json.Marshal(m)
	return string(out)
}

// wsAnnotation is a Kubernetes annotation value's limit; a label's is 63.
var wsLabelValue = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)

func (b *workstationsBackend) podManifest(sp workstations.Spec) string {
	cpu := strconv.Itoa(sp.Machine.CPUs)
	mem := strconv.Itoa(sp.Machine.MemoryMiB) + "Mi"
	limits := map[string]string{"cpu": cpu, "memory": mem}
	if sp.GPUs > 0 {
		limits["nvidia.com/gpu"] = strconv.Itoa(sp.GPUs)
	}
	requests := map[string]string{}
	for k, v := range limits {
		requests[k] = v
	}
	pull := "IfNotPresent"
	if images.IsLocal(sp.Image) {
		pull = images.PullPolicy(sp.Image)
	}
	var env []any
	keys := make([]string, 0, len(sp.Env))
	for k := range sp.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, map[string]string{"name": k, "value": sp.Env[k]})
	}
	mounts := []any{}
	volumes := []any{map[string]any{"name": "gate", "emptyDir": map[string]any{"medium": "Memory"}}}
	if sp.DiskKey != "" {
		mounts = append(mounts, map[string]any{"name": "home", "mountPath": sp.MountPath})
		volumes = append(volumes, map[string]any{"name": "home", "persistentVolumeClaim": map[string]any{"claimName": sp.DiskKey}})
	}
	for i, p := range sp.Ephemeral {
		n := "ephemeral" + strconv.Itoa(i)
		mounts = append(mounts, map[string]any{"name": n, "mountPath": p})
		volumes = append(volumes, map[string]any{"name": n, "emptyDir": map[string]any{}})
	}
	sc := map[string]any{"privileged": true}
	if sp.RunAsUser != 0 {
		sc["runAsUser"] = sp.RunAsUser
	}
	main := map[string]any{"name": "workstation", "image": sp.Image, "imagePullPolicy": pull, "env": env,
		"securityContext": sc, "volumeMounts": mounts, "stdin": true, "tty": true,
		"resources": map[string]any{"limits": limits, "requests": requests}}
	if len(sp.Command) > 0 {
		main["command"] = sp.Command
	}
	if len(sp.Args) > 0 {
		main["args"] = sp.Args
	}
	if sp.WorkingDir != "" {
		main["workingDir"] = sp.WorkingDir
	}
	if len(sp.Readiness) > 0 {
		r := sp.Readiness[0]
		main["readinessProbe"] = map[string]any{"httpGet": map[string]any{"path": r.Path, "port": r.Port},
			"periodSeconds": 2, "failureThreshold": 1}
	}
	// The init container holds the workstation's start until its cores are
	// pinned; it asks for the same resources, so the pod is Guaranteed.
	gate := map[string]any{"name": "pin", "image": sp.Image, "imagePullPolicy": pull,
		"command":         []string{"/bin/sh", "-c", "until [ -e " + wsGateDir + "/go ]; do sleep 0.2; done"},
		"securityContext": map[string]any{"runAsUser": 0},
		"volumeMounts":    []any{map[string]any{"name": "gate", "mountPath": wsGateDir}},
		"resources":       map[string]any{"limits": limits, "requests": requests}}
	labels := map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "workstations", wsLabel: sp.Key}
	for k, v := range sp.Labels {
		if wsLabelValue.MatchString(v) && len(k) <= 63 && !strings.Contains(k, "/") {
			labels["workstations.googleapis.com/"+k] = v
		}
	}
	hostname := sp.Name[strings.LastIndex(sp.Name, "/")+1:]
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": sp.Key, "namespace": b.ns(), "labels": labels,
			"annotations": map[string]string{"cloudburrow.dev/workstation-name": sp.Name, "cloudburrow.dev/machine-type": sp.Machine.Name}},
		"spec": map[string]any{"hostname": hostname, "restartPolicy": "Always", "terminationGracePeriodSeconds": 10,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"initContainers": []any{gate}, "containers": []any{main}, "volumes": volumes}}
	out, _ := json.Marshal(pod)
	return string(out)
}

// wsPod is what the backend reads of a pod.
type wsPod struct {
	Metadata struct {
		UID               string            `json:"uid"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
		Annotations       map[string]string `json:"annotations"`
		Labels            map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Conditions []struct {
			Type, Status, Reason, Message string
		} `json:"conditions"`
		InitContainerStatuses []wsContainerStatus `json:"initContainerStatuses"`
		ContainerStatuses     []wsContainerStatus `json:"containerStatuses"`
	} `json:"status"`
}

type wsContainerStatus struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	State struct {
		Running    *struct{} `json:"running"`
		Waiting    *struct{ Reason, Message string }
		Terminated *struct {
			ExitCode int `json:"exitCode"`
			Reason   string
		}
	} `json:"state"`
}

func (b *workstationsBackend) getPod(ctx context.Context, key string) (*wsPod, error) {
	out, err := b.kubectl(ctx, "get", "pod", key, "-o", "json", "--ignore-not-found")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var p wsPod
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// shortage is the scheduler's verdict that no node has room for the
// pod's resources.
var shortage = regexp.MustCompile(`Insufficient (cpu|memory|nvidia\.com/gpu)`)

func (b *workstationsBackend) Start(ctx context.Context, sp workstations.Spec) error {
	if err := b.ensureImage(ctx, sp.Image); err != nil {
		return err
	}
	if predefinedImage(sp.Image) {
		sp.Image = nodeRef(sp.Image)
	}
	if err := b.installer.Apply(ctx, b.wsPolicy()); err != nil {
		return err
	}
	if sp.DiskKey != "" {
		if err := b.installer.Apply(ctx, b.pvc(sp)); err != nil {
			return err
		}
	}
	if err := b.installer.Apply(ctx, b.podManifest(sp)); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = b.Stop(context.Background(), sp.Key)
		}
	}()
	deadline := time.Now().Add(wsStartTimeout)
	var unschedulableSince time.Time
	pinned := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the workstation's pod %s was not ready in %s", sp.Key, wsStartTimeout)
		}
		p, err := b.getPod(ctx, sp.Key)
		if err != nil {
			return err
		}
		if p == nil {
			return errors.New("the workstation's pod was deleted while it started")
		}
		for _, c := range p.Status.Conditions {
			if c.Type == "PodScheduled" && c.Status == "False" && c.Reason == "Unschedulable" {
				if m := shortage.FindStringSubmatch(c.Message); m != nil {
					return &workstations.ShortageError{Resource: m[1], Detail: c.Message}
				}
				if unschedulableSince.IsZero() {
					unschedulableSince = time.Now()
				} else if time.Since(unschedulableSince) > wsUnschedulable {
					return fmt.Errorf("the workstation's pod cannot be scheduled: %s", c.Message)
				}
			}
		}
		for _, c := range append(append([]wsContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			if w := c.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName" ||
				w.Reason == "ErrImageNeverPull" || w.Reason == "CreateContainerConfigError" || w.Reason == "CrashLoopBackOff") {
				return fmt.Errorf("the workstation's container %s: %s: %s", c.Name, w.Reason, w.Message)
			}
		}
		if !pinned && len(p.Status.InitContainerStatuses) > 0 && p.Status.InitContainerStatuses[0].State.Running != nil {
			if err := b.pinCores(ctx, sp, p); err != nil {
				return fmt.Errorf("pin the workstation to %d cores: %w", sp.Machine.CPUs, err)
			}
			if _, err := b.kubectl(ctx, "exec", sp.Key, "-c", "pin", "--", "touch", wsGateDir+"/go"); err != nil {
				return fmt.Errorf("start the workstation's container: %w", err)
			}
			pinned = true
		}
		if pinned && p.Status.Phase == "Running" {
			for _, c := range p.Status.ContainerStatuses {
				if c.Name == "workstation" && c.Ready {
					ok = true
					b.logf("%s is running on %s (%s: %d vCPUs, %d MiB)", sp.Name, p.Spec.NodeName, sp.Machine.Name, sp.Machine.CPUs, sp.Machine.MemoryMiB)
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wsSchedulePoll):
		}
	}
}

// pinCores sets the pod's cgroup's cpuset to sp.Machine.CPUs of its node's
// cores, those no other workstation is pinned to first, and records them
// on the pod.
func (b *workstationsBackend) pinCores(ctx context.Context, sp workstations.Spec, p *wsPod) error {
	b.pin.Lock()
	defer b.pin.Unlock()
	node := p.Spec.NodeName
	uid := strings.ReplaceAll(p.Metadata.UID, "-", "_")
	if node == "" || !regexp.MustCompile(`^[0-9a-f_]{36}$`).MatchString(uid) {
		return fmt.Errorf("the pod has no node or UID yet (%q, %q)", node, p.Metadata.UID)
	}
	find := "d=$(find /sys/fs/cgroup -maxdepth 4 -type d \\( -name 'kubelet-kubepods-pod" + uid + ".slice' -o -name 'pod" + strings.ReplaceAll(uid, "_", "-") + "' \\) | head -n1); [ -n \"$d\" ] || exit 3; "
	out, err := vmDocker(ctx, "exec", node, "sh", "-c", find+"cat \"$(dirname \"$d\")/cpuset.cpus.effective\"")
	if err != nil {
		return err
	}
	all, err := parseCPUList(strings.TrimSpace(out))
	if err != nil {
		return err
	}
	used := map[int]bool{}
	others, err := b.kubectl(ctx, "get", "pods", "-l", wsLabel, "-o",
		`jsonpath={range .items[*]}{.metadata.name}{" "}{.spec.nodeName}{" "}{.metadata.annotations.cloudburrow\.dev/cpuset}{"\n"}{end}`)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(others, "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] != sp.Key && f[1] == node {
			set, _ := parseCPUList(f[2])
			for _, c := range set {
				used[c] = true
			}
		}
	}
	var pick []int
	for _, c := range all {
		if !used[c] && len(pick) < sp.Machine.CPUs {
			pick = append(pick, c)
		}
	}
	// The scheduler fitted the request, but other workstations' pins
	// overlap: the rest are shared, never fewer.
	for _, c := range all {
		if len(pick) >= sp.Machine.CPUs {
			break
		}
		if used[c] {
			pick = append(pick, c)
		}
	}
	if len(pick) < sp.Machine.CPUs {
		return &workstations.ShortageError{Resource: "cpu",
			Detail: fmt.Sprintf("node %s has %d cores, and %s needs %d", node, len(all), sp.Machine.Name, sp.Machine.CPUs)}
	}
	sort.Ints(pick)
	list := cpuList(pick)
	if _, err := vmDocker(ctx, "exec", node, "sh", "-c", find+"echo +cpuset > \"$d/cgroup.subtree_control\" 2>/dev/null; echo "+list+" > \"$d/cpuset.cpus\" && cat \"$d/cpuset.cpus.effective\""); err != nil {
		return err
	}
	if _, err := b.kubectl(ctx, "annotate", "pod", sp.Key, "--overwrite", wsCPUSetAnno+"="+list); err != nil {
		return err
	}
	return nil
}

// parseCPUList reads a cpuset list ("0-3,6").
func parseCPUList(s string) ([]int, error) {
	var out []int
	if s == "" {
		return nil, nil
	}
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			return nil, fmt.Errorf("cpuset %q: %w", s, err)
		}
		z := a
		if isRange {
			if z, err = strconv.Atoi(hi); err != nil {
				return nil, fmt.Errorf("cpuset %q: %w", s, err)
			}
		}
		for c := a; c <= z; c++ {
			out = append(out, c)
		}
	}
	return out, nil
}

// cpuList writes sorted CPUs as a cpuset list.
func cpuList(cpus []int) string {
	var parts []string
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if i == j {
			parts = append(parts, strconv.Itoa(cpus[i]))
		} else {
			parts = append(parts, strconv.Itoa(cpus[i])+"-"+strconv.Itoa(cpus[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

func (b *workstationsBackend) Stop(ctx context.Context, key string) error {
	_, err := b.kubectl(ctx, "delete", "pod", key, "--ignore-not-found", "--wait=true", "--timeout=2m")
	return err
}

func (b *workstationsBackend) Running(ctx context.Context, key string) (bool, error) {
	p, err := b.getPod(ctx, key)
	if err != nil || p == nil {
		return false, err
	}
	return p.Status.Phase == "Running" && p.Metadata.DeletionTimestamp == "", nil
}

func (b *workstationsBackend) DeleteDisk(ctx context.Context, diskKey string) error {
	_, err := b.kubectl(ctx, "delete", "pvc", diskKey, "--ignore-not-found", "--wait=true", "--timeout=2m")
	return err
}

func (b *workstationsBackend) Dial(ctx context.Context, key string, port int) (net.Conn, error) {
	return b.dialer.Dial(ctx, b.ns(), key, port)
}
