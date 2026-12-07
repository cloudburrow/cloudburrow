package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Upgrades of the Kubernetes Engine API's clusters (#2069).
//
// kind makes a cluster from one node image and cannot move it to another,
// so an upgrade is done the way kubeadm upgrades a cluster in place, which
// is how a GKE control plane keeps its etcd state across an upgrade:
//
//  1. The control plane: the new version's kubeadm, kubelet and kubectl
//     binaries and its control-plane images (kube-apiserver,
//     kube-controller-manager, kube-scheduler, kube-proxy, etcd, CoreDNS,
//     pause) are copied out of the newer kind node image, by a helper
//     container of that image which runs only containerd, and into the
//     control plane's node. `kubeadm upgrade apply` then rewrites the
//     static pods to the new version, with etcd's data kept, and the
//     control plane's kubelet is replaced and restarted. Nothing is
//     downloaded: every image is the pinned node image's own.
//  2. The nodes: a node pool's nodes are replaced, never changed in place,
//     as GKE replaces its VMs. A new node of the newer node image joins
//     the cluster (AddNode), an old one is cordoned and drained (the
//     eviction API, so PodDisruptionBudgets hold) and then removed. The
//     order (surge or blue-green) is the API's (internal/service/gke).

// PoolNode is one node of a node pool, with the node image it runs.
type PoolNode struct {
	Name  string
	Image string
}

// PoolNodes lists a pool's nodes, by index, with their node images.
func (g *GKE) PoolNodes(ctx context.Context, kind, pool string) ([]PoolNode, error) {
	names, err := g.poolNodes(ctx, kind, pool)
	if err != nil {
		return nil, err
	}
	out := make([]PoolNode, 0, len(names))
	for _, n := range names {
		img, err := g.runner().Run(ctx, "docker", "inspect", "-f", "{{.Config.Image}}", n)
		if err != nil {
			return nil, fmt.Errorf("read node %s's image: %w", n, err)
		}
		out = append(out, PoolNode{Name: n, Image: strings.TrimSpace(img)})
	}
	return out, nil
}

// AddNode joins one more node of image to pool, after its highest index,
// and returns its name once it is Ready.
func (g *GKE) AddNode(ctx context.Context, kind, image, pool string) (string, error) {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return "", fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	have, err := g.poolNodes(ctx, kind, pool)
	if err != nil {
		return "", err
	}
	next := 1
	if len(have) > 0 {
		next = nodeIndex(have[len(have)-1]) + 1
	}
	name := poolNodeName(kind, pool, next)
	if err := g.join(ctx, kind, image, pool, name); err != nil {
		return "", err
	}
	if len(have) > 0 {
		if err := g.carryImages(ctx, kind, have[0], name); err != nil {
			return name, err
		}
	}
	return name, nil
}

// carryImages copies to node to the images loaded onto node from (`kind
// load`, as CloudBurrow's own fixtures and users load local images) that
// to's node image does not have. A GKE node pulls its pods' images from a
// registry; a kind node has only what was loaded onto it, so a replacement
// node gets its predecessor's, or the pods moved to it could not start.
func (g *GKE) carryImages(ctx context.Context, kind, from, to string) error {
	r := g.runner()
	list := func(node string) (map[string]bool, error) {
		out, err := r.Run(ctx, "docker", "exec", node, "ctr", "-n", "k8s.io", "images", "ls", "-q")
		set := map[string]bool{}
		for _, ref := range strings.Fields(out) {
			set[ref] = true
		}
		return set, err
	}
	src, err := list(from)
	if err != nil {
		return fmt.Errorf("list node %s's images: %w", from, err)
	}
	dst, err := list(to)
	if err != nil {
		return fmt.Errorf("list node %s's images: %w", to, err)
	}
	var refs []string
	for ref := range src {
		if dst[ref] || strings.HasPrefix(ref, "sha256:") || strings.HasPrefix(ref, "import-") ||
			strings.HasPrefix(ref, "registry.k8s.io/") || strings.HasPrefix(ref, "docker.io/kindest/") {
			continue
		}
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return nil
	}
	sort.Strings(refs)
	stage := filepath.Join(g.Dir, kind, "carry-"+to)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tar := filepath.Join(stage, "images.tar")
	// The archive is named for the node it is for, so two carries from one
	// node never share it, and is exported and imported with --local:
	// containerd 2's ctr otherwise streams it through the transfer API,
	// whose streams end as a clean EOF when they break (transfer/streaming
	// SendStream and ReceiveStream), so an export could write a short archive
	// and exit 0, or an import be handed a short one (main run 45770556272,
	// TestGKERollbackNodePoolUpgrade: "short read: expected 5541044 bytes but
	// got 5490688"). The export is written to a .part name, read back in
	// full and renamed; the copy on to must have its checksum before it is
	// imported.
	path := "/kind/carry-" + to + ".tar"
	export := `set -e
out=$1; shift
case "$(uname -m)" in aarch64|arm64) a=arm64;; x86_64|amd64) a=amd64;; *) a=$(uname -m);; esac
rm -f "$out.part"
ctr -n k8s.io images export --local --platform linux/$a "$out.part" "$@"
tar -tf "$out.part" >/dev/null
mv "$out.part" "$out"
echo $a $(sha256sum "$out" | cut -d' ' -f1)`
	out, err := r.Run(ctx, "docker", append([]string{"exec", from, "sh", "-c", export, "sh", path}, refs...)...)
	defer func() {
		_, _ = r.Run(context.WithoutCancel(ctx), "docker", "exec", from, "rm", "-f", path, path+".part")
	}()
	if err != nil {
		return fmt.Errorf("export node %s's loaded images: %w", from, err)
	}
	f := strings.Fields(out)
	if len(f) != 2 || len(f[1]) != 64 {
		return fmt.Errorf("export node %s's loaded images: unexpected output %q", from, strings.TrimSpace(out))
	}
	arch, sum := f[0], f[1]
	if _, err := r.Run(ctx, "docker", "cp", from+":"+path, tar); err != nil {
		return err
	}
	if _, err := r.Run(ctx, "docker", "cp", tar, to+":"+path); err != nil {
		return err
	}
	defer func() { _, _ = r.Run(context.WithoutCancel(ctx), "docker", "exec", to, "rm", "-f", path) }()
	import_ := `set -e
if ! echo "$2  $1" | sha256sum -c - >/dev/null 2>&1; then
  echo "the copied archive $1 ($(stat -c %s "$1") bytes) is not the exported one" >&2; exit 1
fi
ctr -n k8s.io images import --local --platform "linux/$3" "$1"`
	if _, err := r.Run(ctx, "docker", "exec", to, "sh", "-c", import_, "sh", path, sum, arch); err != nil {
		return fmt.Errorf("import the loaded images into node %s: %w", to, err)
	}
	return nil
}

// CordonNode marks a node unschedulable.
func (g *GKE) CordonNode(ctx context.Context, kind, name string) error {
	_, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "cordon", name)
	return err
}

// UncordonNode marks a node schedulable again.
func (g *GKE) UncordonNode(ctx context.Context, kind, name string) error {
	_, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "uncordon", name)
	return err
}

// DrainTimeout is how long a drain respects PodDisruptionBudgets before
// the node's remaining pods are deleted: one hour, as GKE's surge upgrade
// (re-read 2026-11-20:
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/node-pool-upgrade-strategies).
var DrainTimeout = time.Hour

// DrainNode cordons and drains a node through the eviction API, which
// respects PodDisruptionBudgets, for up to DrainTimeout; the pods still
// there are then deleted, as GKE then evicts them forcibly.
func (g *GKE) DrainNode(ctx context.Context, kind, name string) error {
	r := g.runner()
	kc := g.kubeconfig(kind)
	args := []string{"--kubeconfig", kc, "drain", name, "--ignore-daemonsets", "--delete-emptydir-data", "--force"}
	if _, err := r.Run(ctx, "kubectl", append(args, "--timeout="+DrainTimeout.String())...); err == nil {
		return nil
	} else if ctx.Err() != nil {
		return err
	}
	_, err := r.Run(ctx, "kubectl", append(args, "--disable-eviction", "--timeout=5m")...)
	return err
}

// ForceDrainNode cordons and drains a node without the eviction API:
// PodDisruptionBudgets are not respected.
func (g *GKE) ForceDrainNode(ctx context.Context, kind, name string) error {
	_, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "drain", name, "--ignore-daemonsets",
		"--delete-emptydir-data", "--force", "--disable-eviction", "--timeout=5m")
	return err
}

// RemoveNode deletes a node from the cluster and removes its container;
// a dual-stack node's /96 is freed (#2495), as a resize down frees it.
func (g *GKE) RemoveNode(ctx context.Context, kind, name string) error {
	if err := g.removeNode(ctx, kind, name); err != nil {
		return err
	}
	g.releaseNodeIPv6(kind, name)
	return nil
}

// removeNode is RemoveNode keeping the node's IPv6 /96, for a node made
// again under its name (RepairNode).
func (g *GKE) removeNode(ctx context.Context, kind, name string) error {
	if !strings.HasPrefix(name, kind+"-") {
		return fmt.Errorf("%w: node %q is not cluster %q's", ErrNotOwned, name, kind)
	}
	r := g.runner()
	pool, _ := r.Run(ctx, "docker", "inspect", "-f", `{{index .Config.Labels "`+poolLabel+`"}}`, name)
	_, _ = r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "delete", "node", name, "--ignore-not-found")
	if err := removeNodeContainer(ctx, r, name); err != nil {
		return fmt.Errorf("remove node %s: %w", name, err)
	}
	if p := strings.TrimSpace(pool); p != "" {
		g.forgetNode(kind, p, name)
	}
	return nil
}

// kubeVersion is a kind node image's Kubernetes version:
// kindest/node:v1.36.4@sha256:... is v1.36.4.
func kubeVersion(image string) string {
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	return ref[strings.LastIndex(ref, ":")+1:]
}

// controlPlaneImages are the images kubeadm runs a control plane and its
// add-ons from, as registry.k8s.io names them in a kind node image.
const controlPlaneImages = `^registry.k8s.io/(kube-(apiserver|controller-manager|scheduler|proxy)|etcd|coredns/coredns|pause):`

// UpgradeControlPlane upgrades kind's control plane to image's Kubernetes
// version with `kubeadm upgrade apply`, keeping etcd's data, then its
// kubelet. image must be one minor newer at most, as kubeadm requires.
func (g *GKE) UpgradeControlPlane(ctx context.Context, kind, image string) error {
	return g.upgradeControlPlane(ctx, kind, image, "")
}

// UpgradeControlPlaneEmulating is UpgradeControlPlane for a rollback-safe
// upgrade's step one (#2100): the components kubeadm wrote are given
// --emulated-version=minor before the control plane's kubelet restarts, so
// the restart the new kubelet makes anyway brings them up with it, rather
// than a restart of their own after the upgrade (SetEmulatedVersion, which
// the caller still runs, then finds the flag there and only waits for it).
func (g *GKE) UpgradeControlPlaneEmulating(ctx context.Context, kind, image, minor string) error {
	return g.upgradeControlPlane(ctx, kind, image, minor)
}

// controlPlaneImagesRE is controlPlaneImages, for the images' references.
var controlPlaneImagesRE = regexp.MustCompile(controlPlaneImages)

// imageDigests is `ctr images ls`'s output as "reference digest" pairs.
func imageDigests(out string) map[string]bool {
	m := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] == "REF" {
			continue
		}
		m[f[0]+" "+f[2]] = true
	}
	return m
}

// hasControlPlaneImages reports whether the control plane cp already holds
// every control-plane image of the helper's node image, each by its digest:
// a rollback-safe upgrade again after a rollback finds the newer version's
// images still there, and copies none.
func (g *GKE) hasControlPlaneImages(ctx context.Context, helper, cp string) bool {
	r := g.runner()
	var want map[string]bool
	for i := 0; ; i++ {
		out, err := r.Run(ctx, "docker", "exec", helper, "ctr", "-n", "k8s.io", "images", "ls")
		if err == nil {
			want = imageDigests(out)
			break
		}
		if i >= 30 || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	n := 0
	for k := range want {
		if !controlPlaneImagesRE.MatchString(k) {
			delete(want, k)
			continue
		}
		n++
	}
	if n == 0 {
		return false
	}
	out, err := r.Run(ctx, "docker", "exec", cp, "ctr", "-n", "k8s.io", "images", "ls")
	if err != nil {
		return false
	}
	have := imageDigests(out)
	for k := range want {
		if !have[k] {
			return false
		}
	}
	return true
}

func (g *GKE) upgradeControlPlane(ctx context.Context, kind, image, minor string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	version := kubeVersion(image)
	if !strings.HasPrefix(version, "v") {
		return fmt.Errorf("node image %q has no Kubernetes version tag", image)
	}
	r := g.runner()
	cp := kind + "-control-plane"
	stage := filepath.Join(g.Dir, kind, "upgrade")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	// The helper runs containerd only, to export the image's own
	// control-plane images; it is removed whatever happens.
	helper := kind + "-upgrade"
	_, _ = r.Run(context.WithoutCancel(ctx), "docker", "rm", "-f", "-v", helper)
	if _, err := r.Run(ctx, "docker", "run", "--detach", "--name", helper, "--label", "cloudburrow.dev/owned=true",
		"--privileged", "--network", "none", "--entrypoint", "containerd", image); err != nil {
		return fmt.Errorf("start the upgrade helper: %w", err)
	}
	defer func() { _, _ = r.Run(context.WithoutCancel(ctx), "docker", "rm", "-f", "-v", helper) }()
	// As carryImages does, the images are exported and imported with
	// --local, never through containerd 2's transfer streams, which end as
	// a clean EOF when they break: an import here read a short archive
	// (Landing 170 run 46073901317, TestGKEServedUpgradeThroughTheBrowser:
	// "short read: expected 47470592 bytes but got 47415296"). The export
	// is written to a .part name, read back in full and renamed, and the
	// copy in the control plane must have its checksum before it is
	// imported.
	export := `set -e
case "$(uname -m)" in aarch64|arm64) a=arm64;; x86_64|amd64) a=amd64;; *) a=$(uname -m);; esac
for i in $(seq 1 60); do ctr version >/dev/null 2>&1 && break; sleep 0.5; done
rm -f /upgrade-images.tar.part
ctr -n k8s.io images export --local --platform linux/$a /upgrade-images.tar.part $(ctr -n k8s.io images ls -q | grep -E '` + controlPlaneImages + `')
tar -tf /upgrade-images.tar.part >/dev/null
mv /upgrade-images.tar.part /upgrade-images.tar
echo $a $(sha256sum /upgrade-images.tar | cut -d' ' -f1)`
	files := map[string]string{"/usr/bin/kubeadm": "kubeadm", "/usr/bin/kubelet": "kubelet", "/usr/bin/kubectl": "kubectl"}
	present := g.hasControlPlaneImages(ctx, helper, cp)
	var arch, sum string
	if !present {
		out, err := r.Run(ctx, "docker", "exec", helper, "sh", "-c", export)
		if err != nil {
			return fmt.Errorf("export %s's control-plane images: %w", version, err)
		}
		f := strings.Fields(out)
		if len(f) != 2 || len(f[1]) != 64 {
			return fmt.Errorf("export %s's control-plane images: unexpected output %q", version, strings.TrimSpace(out))
		}
		arch, sum = f[0], f[1]
		files["/upgrade-images.tar"] = "upgrade-images.tar"
	}
	for src, dst := range files {
		if _, err := r.Run(ctx, "docker", "cp", helper+":"+src, filepath.Join(stage, dst)); err != nil {
			return fmt.Errorf("copy %s out of %s: %w", src, image, err)
		}
	}
	if !present {
		if _, err := r.Run(ctx, "docker", "cp", filepath.Join(stage, "upgrade-images.tar"), cp+":/kind/upgrade-images.tar"); err != nil {
			return fmt.Errorf("copy the control-plane images in: %w", err)
		}
		import_ := `set -e
if ! echo "$2  $1" | sha256sum -c - >/dev/null 2>&1; then
  echo "the copied archive $1 ($(stat -c %s "$1") bytes) is not the exported one" >&2; exit 1
fi
ctr -n k8s.io images import --local --platform "linux/$3" "$1"`
		_, err := r.Run(ctx, "docker", "exec", cp, "sh", "-c", import_, "sh", "/kind/upgrade-images.tar", sum, arch)
		_, _ = r.Run(context.WithoutCancel(ctx), "docker", "exec", cp, "rm", "-f", "/kind/upgrade-images.tar")
		if err != nil {
			return fmt.Errorf("import the control-plane images: %w", err)
		}
	}
	// What the control plane runs now is kept, for a rollback-safe
	// upgrade's way back (RollbackControlPlane).
	if _, err := r.Run(ctx, "docker", "exec", cp, "sh", "-c", keepPreviousScript); err != nil {
		return fmt.Errorf("keep the control plane's %s: %w", "previous version", err)
	}
	if _, err := r.Run(ctx, "docker", "cp", filepath.Join(stage, "kubeadm"), cp+":/usr/bin/kubeadm"); err != nil {
		return fmt.Errorf("install kubeadm %s: %w", version, err)
	}
	// The version is given, so kubeadm looks nothing up online, and the
	// images are present, so it pulls none. SystemVerification checks the
	// host's kernel, which a kind node shares and cannot load modules into:
	// on a kernel built without CONFIG_IKCONFIG (GitHub's 7.0 azure runners)
	// it fails reading the kernel config, so it is skipped here, as kind
	// skips the whole preflight phase at init and join.
	if _, err := r.Run(ctx, "docker", "exec", cp, "kubeadm", "upgrade", "apply", version, "--yes",
		"--ignore-preflight-errors=SystemVerification"); err != nil {
		return fmt.Errorf("kubeadm upgrade apply %s: %w", version, err)
	}
	// kubeadm applied its CoreDNS again, which tolerates the control
	// plane's taint: a Standard cluster's nodes keep running it (#2575).
	if err := g.keepSystemPodsOff(ctx, kind); err != nil {
		return err
	}
	for _, b := range []string{"kubelet", "kubectl"} {
		if _, err := r.Run(ctx, "docker", "cp", filepath.Join(stage, b), cp+":/usr/bin/"+b); err != nil {
			return fmt.Errorf("install %s %s: %w", b, version, err)
		}
	}
	if minor != "" {
		if _, err := r.Run(ctx, "docker", "exec", cp, "sh", "-c", emulationScript, "sh", minor); err != nil {
			return fmt.Errorf("set the emulated version: %w", err)
		}
	}
	if _, err := r.Run(ctx, "docker", "exec", cp, "sh", "-c", "systemctl daemon-reload && systemctl restart kubelet"); err != nil {
		return fmt.Errorf("restart the control plane's kubelet: %w", err)
	}
	// The API server is back, and the control plane's node reports the
	// new version.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "node", cp, "-o", "jsonpath={.status.nodeInfo.kubeletVersion}")
		if err == nil && strings.TrimSpace(out) == version {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the control plane did not come back on %s (kubelet %q, %v)", version, strings.TrimSpace(out), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	// And Ready. The API server can still drop a connection here, as the
	// restarted kubelet brings the control plane's static pods back, and
	// kubectl wait gives up on the first dropped one ("Unable to connect
	// to the server: EOF"), so the condition is polled to the deadline.
	deadline = time.Now().Add(3 * time.Minute)
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "node", cp, "-o",
			`jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
		if err == nil && strings.TrimSpace(out) == "True" {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the control plane's node %s is not Ready on %s (%q, %v)", cp, version, strings.TrimSpace(out), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	// And steady: the new kubelet restarts the static pods whose
	// container hash its version computes differently, the API server and
	// etcd among them, seconds after the node is Ready, and a client then
	// reads "Unable to connect to the server: EOF" (main run 45047408927,
	// TestGKEUpgradeMasterThenNodePool's first call after the operation).
	// GKE's UPGRADE_MASTER is done once the API server serves, so the
	// operation waits for it to answer readyz throughout a quiet window.
	return g.waitAPISteady(ctx, kind, apiSteadyFor, 3*time.Minute)
}

// apiSteadyFor is how long a control plane's API server must answer
// readyz without a failure to count as steady after an upgrade.
const apiSteadyFor = 20 * time.Second

// waitAPISteady polls the cluster's API server's readyz every second
// until it has answered every poll for steady, or fails after timeout.
func (g *GKE) waitAPISteady(ctx context.Context, kind string, steady, timeout time.Duration) error {
	r := g.runner()
	deadline := time.Now().Add(timeout)
	var since time.Time
	var lastErr error
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "--raw", "/readyz", "--request-timeout=5s")
		switch {
		case err == nil && strings.TrimSpace(out) == "ok":
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= steady {
				return nil
			}
		default:
			since, lastErr = time.Time{}, err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the control plane's API server did not answer readyz steadily for %s (last: %q, %v)", steady, strings.TrimSpace(out), lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// previousDir is where a control plane upgrade keeps what the control
// plane ran before it: the API server's, controller manager's and
// scheduler's manifests, the kubelet, kubeadm and kubectl, and kube-proxy's
// image.
const previousDir = "/etc/kubernetes/cloudburrow-previous"

// keepPreviousScript keeps them, before kubeadm upgrades anything.
const keepPreviousScript = `set -e
d=` + previousDir + `
rm -rf "$d"; mkdir -p "$d"
for c in kube-apiserver kube-controller-manager kube-scheduler; do cp /etc/kubernetes/manifests/$c.yaml "$d/"; done
for b in kubelet kubeadm kubectl; do cp /usr/bin/$b "$d/$b"; done
kubelet --version | awk '{print $2}' > "$d/version"
kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system get daemonset kube-proxy \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="kube-proxy")].image}' > "$d/kube-proxy-image" || true
`

// restorePreviousScript puts them back, $1 being the version they are.
const restorePreviousScript = `set -e
d=` + previousDir + `
[ "$(cat "$d/version")" = "$1" ] || { echo "the kept control plane is $(cat "$d/version"), not $1" >&2; exit 1; }
for b in kubeadm kubectl kubelet; do cp "$d/$b" /usr/bin/$b.previous; mv -f /usr/bin/$b.previous /usr/bin/$b; done
for c in kube-apiserver kube-controller-manager kube-scheduler; do cp "$d/$c.yaml" /etc/kubernetes/manifests/$c.yaml; done
systemctl daemon-reload
systemctl restart kubelet
`

// RollbackControlPlane runs kind's control plane on the version it ran
// before its last upgrade again (#2100), as a rollback-safe upgrade's way
// back during its soak: the API server, controller manager and scheduler
// from their kept manifests (their images are still on the node), the
// kubelet, kubeadm and kubectl of that version, kube-proxy's image, and
// kubeadm's record of the cluster's version. etcd keeps its data and its
// version: the soak ran the new binaries with the previous version's
// behaviour (--emulated-version), so what they stored is the previous
// version's. image is the node image of the previous version.
func (g *GKE) RollbackControlPlane(ctx context.Context, kind, image string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	version := kubeVersion(image)
	r := g.runner()
	cp := kind + "-control-plane"
	kc := g.kubeconfig(kind)
	proxy, _ := r.Run(ctx, "docker", "exec", cp, "cat", previousDir+"/kube-proxy-image")
	if _, err := r.Run(ctx, "docker", "exec", cp, "sh", "-c", restorePreviousScript, "sh", version); err != nil {
		return fmt.Errorf("restore the control plane's %s: %w", version, err)
	}
	deadline := time.Now().Add(4 * time.Minute)
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "get", "--raw", "/version")
		var v struct {
			GitVersion string `json:"gitVersion"`
		}
		if err == nil && json.Unmarshal([]byte(out), &v) == nil && v.GitVersion == version {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the API server did not come back on %s (%v)", version, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	// kubeadm's record of the version, which a later upgrade starts from.
	cfg, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "get", "configmap", "kubeadm-config",
		"-o", "jsonpath={.data.ClusterConfiguration}")
	if err != nil {
		return fmt.Errorf("read kubeadm's configuration: %w", err)
	}
	cfg = kubernetesVersionRE.ReplaceAllString(cfg, "${1}"+version)
	patch, _ := json.Marshal(map[string]any{"data": map[string]string{"ClusterConfiguration": cfg}})
	if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "patch", "configmap", "kubeadm-config",
		"--type", "merge", "-p", string(patch)); err != nil {
		return fmt.Errorf("record version %s in kubeadm's configuration: %w", version, err)
	}
	if p := strings.TrimSpace(proxy); p != "" {
		if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "set", "image", "daemonset/kube-proxy", "kube-proxy="+p); err != nil {
			return fmt.Errorf("run kube-proxy %s: %w", p, err)
		}
	}
	deadline = time.Now().Add(3 * time.Minute)
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "get", "node", cp, "-o",
			`jsonpath={.status.nodeInfo.kubeletVersion} {.status.conditions[?(@.type=="Ready")].status}`)
		if err == nil && strings.TrimSpace(out) == version+" True" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the control plane's node is not Ready on %s (%q, %v)", version, strings.TrimSpace(out), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// kubernetesVersionRE is kubeadm's ClusterConfiguration version line.
var kubernetesVersionRE = regexp.MustCompile(`(?m)^(kubernetesVersion:\s*)\S+`)
