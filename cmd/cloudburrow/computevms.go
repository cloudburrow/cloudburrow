package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/vmimages"
)

// computeVMs is Compute Engine's VM backend (#1963, the user's decision:
// option A): each instance is a privileged, systemd-booting pod in the
// instance's kind cluster, from a container image of its boot image's
// distribution (compute.PublicImages, built here from the official image's
// pinned digest), its root file system's /etc, /usr, /var, /home, /root,
// /opt and /srv on its boot disk's PersistentVolumeClaim (seeded from the
// image at first boot, so what the guest changes survives stop and
// start), each attached disk a PersistentVolumeClaim mounted at
// /mnt/disks/DEVICE_NAME (a directory, not a block device), its port 22
// forwarded to a port on this machine. A disk with a customer-managed or
// customer-supplied key is sealed at rest (computeseal.go).
type computeVMs struct {
	cfg       config.Config
	installer *components.Installer
	bg        context.Context
	// guestBase is the in-cluster URL of the Compute port, which the guest
	// reads its metadata under: the guest's metadata server relay carries
	// metadata.google.internal and 169.254.169.254 there (#2177).
	guestBase func() string
	// opsAgentHosts are the Ops Agent's Logging and Monitoring addresses
	// (#2139, computeopsagent.go); nil or "" when not served.
	opsAgentHosts func() (logging, monitoring string)
	// relayCA reports whether the Google API relay's CA is applied to the
	// instance's namespace (#2689, computevmca.go); nil means it is not.
	relayCA func() bool
	// logw is up.log (#2250): each VM's SSH tunnel's lines, and the serial
	// console of a guest whose sshd never answered, which is gone with
	// its pod once the insert is undone. nil discards them.
	logw io.Writer

	mu     sync.Mutex
	built  map[string]bool
	tunnel map[string]*netfwd.Forwarder
	// lbTunnels are load balancers' tunnels to instances' ports (#2153,
	// computelb.go), by instance key and port.
	lbTunnels map[string]*netfwd.Forwarder
	// cryptNodes are the kind nodes the open encrypted disks are mounted
	// on (computeseal.go), by claim.
	cryptNodes map[string]string
	build      sync.Mutex
	// settled is closed once up has the cluster's API server as it stays
	// (cluster.Component.Settled); nil is no wait.
	settled <-chan struct{}
}

func newComputeVMs(cfg config.Config, bg context.Context) *computeVMs {
	return &computeVMs{cfg: cfg, bg: bg, built: map[string]bool{}, tunnel: map[string]*netfwd.Forwarder{}, lbTunnels: map[string]*netfwd.Forwarder{},
		installer: &components.Installer{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace, Instance: cfg.Name}}
}

func (b *computeVMs) ns() string { return b.cfg.Cluster.Namespace }

func (b *computeVMs) logf(format string, args ...any) {
	if b.logw != nil {
		fmt.Fprintf(b.logw, "cloudburrow: Compute Engine: "+format+"\n", args...)
	}
}

func (b *computeVMs) kubectl(ctx context.Context, args ...string) (string, error) {
	return b.installer.Kubectl(ctx, append([]string{"-n", b.ns()}, args...)...)
}

// hostHasImage reports whether this machine's Docker has ref.
func hostHasImage(ctx context.Context, ref string) bool {
	_, err := vmDocker(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	return err == nil
}

func vmDocker(ctx context.Context, args ...string) (string, error) {
	out, err := hostdocker.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(vmTail(string(out), 5)))
	}
	return string(out), nil
}

func vmTail(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

// ensureImage builds the public image's container image when this machine
// has not got it, and loads it into the cluster.
func (b *computeVMs) ensureImage(ctx context.Context, img compute.PublicImage) (string, error) {
	ref := img.ImageRef()
	b.build.Lock()
	defer b.build.Unlock()
	// The cluster holds the image once loaded, but the on-premises sites'
	// routers are built from this machine's copy, which `cloudburrow gc`
	// may have removed since: it is built again then (#2597).
	if b.built[ref] && hostHasImage(ctx, ref) {
		return ref, nil
	}
	// One stored by prefetch (#2696) is loaded from the offline cache.
	if err := onDemandNow().ensure(ctx, ref); err != nil {
		b.logf("the %s image from the offline cache: %v; building it", img.Family, err)
	}
	// One built ahead (tools/vmimages) is used as is, or loaded from
	// CLOUDBURROW_VM_IMAGES (CI's vm-images job's artifacts).
	if !vmimages.Built(ctx, img) {
		if path, ok, err := vmimages.Load(ctx, img); err != nil {
			b.logf("the %s image: %v; building it", img.Family, err)
		} else if ok {
			b.logf("loaded the %s image %s from %s", img.Family, ref, path)
		} else if path != "" {
			b.logf("no %s image %s in %s; building it", img.Family, ref, path)
		}
	}
	if !vmimages.Built(ctx, img) {
		start := time.Now()
		b.logf("building the %s image %s", img.Family, ref)
		if _, err := vmimages.Build(ctx, img, []string{dockergc.Label(b.cfg.Name)}, b.logw); err != nil {
			return "", err
		}
		b.logf("built the %s image in %s", img.Family, time.Since(start).Round(time.Second))
	}
	// The image is shared by every instance on the machine: this one
	// references it, so another's stop keeps it while this one uses it
	// (#2597).
	if err := dockergc.Reference(ctx, vmDocker, b.cfg.Name, ref); err != nil {
		return "", err
	}
	if out, err := hostdocker.CommandContext(ctx, "kind", "load", "docker-image", ref, "--name", b.cfg.ClusterName()).CombinedOutput(); err != nil {
		return "", fmt.Errorf("load the %s image into the cluster: %w: %s", img.Family, err, vmTail(string(out), 3))
	}
	b.built[ref] = true
	return ref, nil
}

func pvcManifest(ns, name string, sizeGb int64, kind string) string {
	if sizeGb <= 0 {
		sizeGb = 10
	}
	m := map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]string{
			k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "compute", "cloudburrow.dev/compute-" + kind: name}},
		"spec": map[string]any{"accessModes": []string{"ReadWriteOnce"},
			"resources": map[string]any{"requests": map[string]string{"storage": strconv.FormatInt(sizeGb, 10) + "Gi"}}}}
	out, _ := json.Marshal(m)
	return string(out)
}

// copyPVC copies one claim's files into another with a pod of the Debian
// image (cp -a), and waits for it.
func (b *computeVMs) copyPVC(ctx context.Context, src, dst string) error {
	return b.copyPVCCmd(ctx, src, dst, "cp -a /src/. /dst/ && sync")
}

// CopyDisk makes dst a copy of src: what dst held is removed first (a
// clone, or a secondary disk taking its primary's data).
func (b *computeVMs) CopyDisk(ctx context.Context, src, dst compute.DiskSpec) error {
	if err := b.installer.Apply(ctx, pvcManifest(b.ns(), dst.Key, dst.SizeGb, "disk")); err != nil {
		return err
	}
	if err := b.copyPVCCmd(ctx, src.Key, dst.Key, "find /dst -mindepth 1 -delete && cp -a /src/. /dst/ && sync"); err != nil {
		return err
	}
	return b.rekey(ctx, dst.Key, dst.SizeGb, src.DataKey, dst.DataKey)
}

func (b *computeVMs) copyPVCCmd(ctx context.Context, src, dst, script string) error {
	ref, err := b.ensureImage(ctx, compute.PublicImages[0])
	if err != nil {
		return err
	}
	name := "copy-" + dst
	if len(name) > 63 {
		name = name[:63]
	}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": b.ns(), "labels": map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "compute"}},
		"spec": map[string]any{"restartPolicy": "Never", "automountServiceAccountToken": false,
			"containers": []any{map[string]any{"name": "copy", "image": ref, "imagePullPolicy": "Never",
				"command":      []string{"/bin/sh", "-c", script},
				"volumeMounts": []any{map[string]any{"name": "src", "mountPath": "/src", "readOnly": true}, map[string]any{"name": "dst", "mountPath": "/dst"}}}},
			"volumes": []any{map[string]any{"name": "src", "persistentVolumeClaim": map[string]any{"claimName": src}},
				map[string]any{"name": "dst", "persistentVolumeClaim": map[string]any{"claimName": dst}}}}}
	m, _ := json.Marshal(pod)
	_, _ = b.kubectl(ctx, "delete", "pod", name, "--ignore-not-found", "--wait=true")
	// A source already gone (a snapshot deleted with its vault) fails the
	// copy now, not after the pod's 10 minutes of failed mounts (#2491).
	if _, err := b.kubectl(ctx, "get", "pvc", src, "-o", "name"); err != nil {
		return fmt.Errorf("copy %s to %s: %w: %v", src, dst, errCopySourceGone, err)
	}
	if err := b.installer.Apply(ctx, string(m)); err != nil {
		return err
	}
	defer func() {
		_, _ = b.kubectl(context.Background(), "delete", "pod", name, "--ignore-not-found", "--wait=false")
	}()
	// The copy is watched rather than waited on in one call: a pod that
	// fails, or a source deleted before the pod could mount it (a vault
	// force-deleted during a restore, #2494), ends the copy at once, not
	// after 10 minutes of failed mounts. A source deleted once the pod is
	// Running stays until the copy ends (the claim's protection
	// finalizer), so that copy finishes.
	deadline := time.Now().Add(copyPVCTimeout)
	for {
		out, err := b.kubectl(ctx, "get", "pod/"+name, "pvc/"+src, "--ignore-not-found", "-o",
			`jsonpath={range .items[*]}{.kind}|{.status.phase}|{.metadata.deletionTimestamp}{"\n"}{end}`)
		if err == nil {
			done, verr := copyVerdict(out)
			if verr != nil {
				return fmt.Errorf("copy %s to %s: %w", src, dst, verr)
			}
			if done {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("copy %s to %s: not done after %s", src, dst, copyPVCTimeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("copy %s to %s: %w", src, dst, ctx.Err())
		case <-time.After(copyPVCPoll):
		}
	}
}

// copyPVCTimeout bounds a copy; copyPVCPoll is how often it is checked.
var copyPVCTimeout, copyPVCPoll = 10 * time.Minute, 2 * time.Second

// errCopySourceGone is a copy whose source claim was deleted before its
// pod could mount it.
var errCopySourceGone = compute.ErrSourceGone

// copyVerdict reads `kubectl get pod/<copy> pvc/<src>` lines of
// kind|phase|deletionTimestamp: done when the pod Succeeded; an error when
// it Failed or is gone, or when the source claim is gone or being deleted
// while the pod is not yet Running.
func copyVerdict(out string) (bool, error) {
	var podPhase string
	pod, srcLive := false, false
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(strings.TrimSpace(l), "|")
		if len(f) != 3 {
			continue
		}
		switch f[0] {
		case "Pod":
			pod, podPhase = true, f[1]
		case "PersistentVolumeClaim":
			srcLive = f[2] == ""
		}
	}
	switch {
	case !pod:
		return false, errors.New("the copy pod is gone")
	case podPhase == "Succeeded":
		return true, nil
	case podPhase == "Failed":
		return false, errors.New("the copy failed")
	case podPhase != "Running" && !srcLive:
		return false, errCopySourceGone
	}
	return false, nil
}

func (b *computeVMs) CreateDisk(ctx context.Context, d compute.DiskSpec) error {
	if err := b.installer.Apply(ctx, pvcManifest(b.ns(), d.Key, d.SizeGb, "disk")); err != nil {
		return err
	}
	if d.SourceSnapshot != "" {
		if err := b.copyPVC(ctx, d.SourceSnapshot, d.Key); err != nil {
			// The disk is not made: its claim goes too.
			_, _ = b.kubectl(context.Background(), "delete", "pvc", d.Key, "--ignore-not-found", "--wait=false")
			return err
		}
		return b.rekey(ctx, d.Key, d.SizeGb, d.SourceDataKey, d.DataKey)
	}
	return b.rekey(ctx, d.Key, d.SizeGb, nil, d.DataKey)
}

func (b *computeVMs) DeleteDisk(ctx context.Context, d compute.DiskSpec) error {
	// An encrypted disk's mappings (its own, and rekey's, should one have
	// been interrupted) go before its claim, even when this run did not
	// open it or one stays busy: its loop device would otherwise outlive
	// it, on an image deleted with the claim (#2536).
	if d.DataKey != nil || d.Crypt {
		node := b.cryptNode(d.Key)
		if node == "" {
			node = b.cfg.ClusterName() + "-control-plane"
		}
		n := b.cryptName(d.Key)
		if err := b.closeCrypt(ctx, node, n, n+"-src", n+"-new"); err != nil {
			return err
		}
		b.mu.Lock()
		delete(b.cryptNodes, d.Key)
		b.mu.Unlock()
	}
	_, err := b.kubectl(ctx, "delete", "pvc", d.Key, "--ignore-not-found", "--wait=true", "--timeout=2m")
	return err
}

// ResizeDisk: kind's local-path class neither enforces sizes nor expands,
// so a disk's directory already has the machine's free space; an
// encrypted disk's image (computeseal.go) is grown, with its file system.
func (b *computeVMs) ResizeDisk(ctx context.Context, d compute.DiskSpec) error {
	if d.DataKey != nil || d.Crypt {
		return b.growCrypt(ctx, d)
	}
	return nil
}

func (b *computeVMs) Snapshot(ctx context.Context, d compute.DiskSpec, key string) error {
	if err := b.installer.Apply(ctx, pvcManifest(b.ns(), key, d.SizeGb, "snapshot")); err != nil {
		return err
	}
	if err := b.copyPVC(ctx, d.Key, key); err != nil {
		return err
	}
	// A snapshot of an encrypted disk is sealed with its data key, which
	// the snapshot keeps (wrapped) too; a vault's with a key of its own,
	// wrapped by the vault's (#2321).
	to := d.DataKey
	if d.SnapshotDataKey != nil {
		to = d.SnapshotDataKey
	}
	return b.rekey(ctx, key, d.SizeGb, d.DataKey, to)
}

func (b *computeVMs) DeleteSnapshot(ctx context.Context, key string) error {
	_, err := b.kubectl(ctx, "delete", "pvc", key, "--ignore-not-found", "--wait=true", "--timeout=2m")
	return err
}

// rootDirs are the guest directories kept on the boot disk.
var rootDirs = []string{"etc", "home", "opt", "root", "srv", "usr", "var"}

func (b *computeVMs) podManifest(vm compute.VMSpec, ref string) string {
	seed := "if [ ! -e /disk/.cloudburrow-seeded ]; then for d in " + strings.Join(rootDirs, " ") +
		"; do mkdir -p /disk/$d && cp -a /$d/. /disk/$d/; done; touch /disk/.cloudburrow-seeded; fi" + renewOpsAgent
	var mounts []any
	for _, d := range rootDirs {
		mounts = append(mounts, map[string]any{"name": "boot", "mountPath": "/" + d, "subPath": d})
	}
	mounts = append(mounts, map[string]any{"name": "run", "mountPath": "/run"}, map[string]any{"name": "tmp", "mountPath": "/tmp"})
	boot := map[string]any{"name": "boot", "persistentVolumeClaim": map[string]any{"claimName": vm.BootDisk.Key}}
	if vm.BootDisk.DataKey != nil || vm.BootDisk.Crypt {
		// An encrypted disk: the node's mount of its decrypted device,
		// never its claim, which holds only ciphertext (#2572: its key
		// may not be at hand while it stays open).
		boot = b.cryptVolume("boot", vm.BootDisk)
	}
	volumes := []any{
		boot,
		map[string]any{"name": "run", "emptyDir": map[string]any{"medium": "Memory"}},
		map[string]any{"name": "tmp", "emptyDir": map[string]any{}},
	}
	for i, d := range vm.Disks {
		vn := "disk" + strconv.Itoa(i)
		mounts = append(mounts, map[string]any{"name": vn, "mountPath": "/mnt/disks/" + d.DeviceName, "readOnly": d.ReadOnly})
		if d.Disk.DataKey != nil || d.Disk.Crypt {
			volumes = append(volumes, b.cryptVolume(vn, d.Disk))
		} else {
			volumes = append(volumes, map[string]any{"name": vn, "persistentVolumeClaim": map[string]any{"claimName": d.Disk.Key, "readOnly": d.ReadOnly}})
		}
	}
	guest := ""
	if b.guestBase != nil {
		if base := b.guestBase(); base != "" {
			guest = base + compute.GuestPrefix + vm.GuestToken
		}
	}
	env := []any{
		map[string]string{"name": "container", "value": "docker"},
		map[string]string{"name": "CLOUDBURROW_GUEST_METADATA", "value": guest},
		map[string]string{"name": "CLOUDBURROW_INTERNAL_IP", "value": vm.InternalIP},
		// The metadata server's name on Compute Engine (#2177): the
		// guest's relay answers it at 169.254.169.254.
		map[string]string{"name": "GCE_METADATA_HOST", "value": "metadata.google.internal"},
		map[string]string{"name": "GOOGLE_CLOUD_PROJECT", "value": vm.Project},
	}
	env = append(env, b.opsAgentEnv()...)
	host := vm.Hostname
	if i := strings.Index(host, "."); i > 0 {
		host = host[:i]
	}
	if len(host) > 63 {
		host = host[:63]
	}
	cpu := max(vm.CPUs, 1)
	mem := max(vm.MemoryMb, 512)
	labels := map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "compute", "cloudburrow.dev/vm": vm.Key}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": vm.Key, "namespace": b.ns(), "labels": labels,
			"annotations": map[string]string{"cloudburrow.dev/compute-instance": "projects/" + vm.Project + "/zones/" + vm.Zone + "/instances/" + vm.Name}},
		"spec": map[string]any{"hostname": host, "restartPolicy": "Always", "terminationGracePeriodSeconds": 30,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"initContainers": []any{map[string]any{"name": "seed", "image": ref, "imagePullPolicy": "Never",
				"command":      []string{"/bin/sh", "-c", seed},
				"volumeMounts": []any{map[string]any{"name": "boot", "mountPath": "/disk"}}}},
			"containers": []any{map[string]any{"name": "vm", "image": ref, "imagePullPolicy": "Never", "tty": true, "stdin": true,
				"securityContext": map[string]any{"privileged": true}, "env": env, "volumeMounts": mounts,
				"resources": map[string]any{"limits": map[string]string{"cpu": strconv.Itoa(cpu), "memory": strconv.Itoa(mem) + "Mi"},
					"requests": map[string]string{"cpu": "50m", "memory": "64Mi"}}}},
			"volumes": volumes}}
	// A Shielded VM's vTPM (#2179, computevtpm.go).
	spec := pod["spec"].(map[string]any)
	// An encrypted disk is open on one node: the VM runs there. A node
	// selector, not nodeName, so the scheduler still binds the VM's other,
	// new claims (kind's local-path class binds a claim at its first
	// consumer's scheduling, which nodeName skips).
	for _, d := range vm.Encrypted() {
		if n := b.cryptNode(d.Key); n != "" {
			spec["nodeSelector"] = map[string]string{"kubernetes.io/hostname": n}
		}
	}
	vmc := spec["containers"].([]any)[0].(map[string]any)
	vmc["volumeMounts"] = vtpmPod(vm, ref, spec, mounts)
	// The Google API relay's CA in the guest's system store (#2689).
	if b.relayCA != nil && b.relayCA() {
		withVMCA(spec)
	}
	// metadata.google.internal (and metadata, under the google.internal
	// search domain) is the metadata server, as on Compute Engine (#2177).
	pod["spec"].(map[string]any)["hostAliases"] = []any{map[string]any{"ip": "169.254.169.254",
		"hostnames": []string{"metadata.google.internal", "metadata"}}}
	svc := map[string]any{"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": vm.Key, "namespace": b.ns(), "labels": labels},
		"spec": map[string]any{"selector": map[string]string{"cloudburrow.dev/vm": vm.Key},
			"ports": []any{map[string]any{"name": "ssh", "port": 22, "targetPort": 22}}}}
	p, _ := json.Marshal(pod)
	s, _ := json.Marshal(svc)
	return string(p) + "\n---\n" + string(s)
}

func (b *computeVMs) Start(ctx context.Context, vm compute.VMSpec) error {
	if vm.Image.Name == "" {
		return fmt.Errorf("the boot disk of %s has no image to boot", vm.Name)
	}
	ref, err := b.ensureImage(ctx, vm.Image)
	if err != nil {
		return err
	}
	if err := b.installer.Apply(ctx, pvcManifest(b.ns(), vm.BootDisk.Key, vm.BootDisk.SizeGb, "disk")); err != nil {
		return err
	}
	if err := b.ensureVTPMClaim(ctx, vm); err != nil {
		return err
	}
	if err := b.installer.Apply(ctx, b.podManifest(vm, ref)); err != nil {
		return err
	}
	if _, err := b.kubectl(ctx, "wait", "--for=condition=Ready", "pod/"+vm.Key, "--timeout=10m"); err != nil {
		return fmt.Errorf("boot %s: %w", vm.Name, err)
	}
	f, err := b.forwardSSH(ctx, vm)
	if err != nil {
		return err
	}
	b.setTunnel(vm.Key, f)
	return nil
}

func (b *computeVMs) setTunnel(key string, f *netfwd.Forwarder) {
	b.mu.Lock()
	old := b.tunnel[key]
	b.tunnel[key] = f
	b.mu.Unlock()
	if old != nil {
		_ = old.Stop(context.Background())
	}
}

// vmAdoptWait bounds how long Adopt waits for an instance's guest to be
// ready again: after `cloudburrow stop` its node starts with `up`, and
// its pod's containers with the node (#2679).
var vmAdoptWait = 5 * time.Minute

// vmAdoptPoll is how often waitGuest reads the pod.
var vmAdoptPoll = 2 * time.Second

// Adopt implements compute.VMAdopter (#2572, #2679): the instance's pod
// is running, or starting again on a node that stopped, and each of its
// encrypted disks is still open on the pod's node (a run that ended while
// the node and its VMs kept running: a node that stopped took its mounts
// with it, and `cloudburrow stop` closed them first). Once its guest is
// ready again its tunnels start: its SSH port's now, unless it is
// suspended (its guest frozen again, so its sshd answers nothing: Resume
// starts it), and its load balancers' as they ask (computelb.go). A pod
// that is gone, or failed, is not adopted.
func (b *computeVMs) Adopt(ctx context.Context, vm compute.VMSpec, suspended bool) (bool, error) {
	// An encrypted disk closed (the sweep found no guest with it open)
	// leaves nothing to wait for.
	cryptNodes := map[string]string{}
	for _, d := range vm.Encrypted() {
		node, open, err := b.cryptOpenOn(ctx, d.Key)
		if err != nil {
			return false, err
		}
		if !open {
			return false, nil
		}
		cryptNodes[d.Key] = node
	}
	node, ok, err := b.waitGuest(ctx, vm)
	if err != nil || !ok {
		return false, err
	}
	for _, n := range cryptNodes {
		if n != node {
			return false, nil
		}
	}
	for k := range cryptNodes {
		b.setCryptNode(k, node)
	}
	if suspended {
		// Frozen still when only the run ended; started again, and so
		// running, when its node did. The pod's status may name the
		// container from before the node's restart for a moment.
		var err error
		for i := 0; i < 30; i++ {
			if err = b.freeze(ctx, vm, true); err == nil || ctx.Err() != nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		return true, err
	}
	fw, err := b.forwardSSH(ctx, vm)
	if err != nil {
		return false, err
	}
	b.setTunnel(vm.Key, fw)
	b.adoptOpsAgent(vm)
	return true, nil
}

// waitGuest waits, for up to vmAdoptWait, for the instance's pod to run
// with its guest's container ready, and answers its node; false when the
// pod is gone or has ended, or is not ready by then. A read that fails says
// nothing of the guest (the API server restarting, #3430), so it is tried
// again; its error is the answer only when the time runs out on it.
func (b *computeVMs) waitGuest(ctx context.Context, vm compute.VMSpec) (string, bool, error) {
	deadline := time.Now().Add(vmAdoptWait)
	for {
		out, err := b.kubectl(ctx, "get", "pod", vm.Key, "--ignore-not-found", "-o",
			`jsonpath={.spec.nodeName} {.status.phase} {.status.containerStatuses[?(@.name=="vm")].ready}`)
		f := strings.Fields(out)
		switch {
		case err != nil:
		case len(f) == 0:
			return "", false, nil
		case len(f) == 3 && f[1] == "Running" && f[2] == "true":
			return f[0], true, nil
		case len(f) >= 2 && (f[1] == "Failed" || f[1] == "Succeeded"):
			return "", false, nil
		}
		if time.Now().After(deadline) {
			return "", false, err
		}
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-time.After(vmAdoptPoll):
		}
	}
}

// vmSSHWait bounds how long a started instance's sshd may take to listen.
// A pod is Ready once its container starts, while the guest is still
// booting systemd: on a loaded machine (CI's run shard, main run
// 45382531465) sshd listened more than netfwd's 15 s start wait after
// that, the start failed, and the instance's insert was undone, which
// left a managed instance group one VM short.
var vmSSHWait = 5 * time.Minute

// forwardSSH starts the tunnel to the instance's port 22, starting it
// again while the guest's sshd does not listen yet, for up to vmSSHWait.
func (b *computeVMs) forwardSSH(ctx context.Context, vm compute.VMSpec) (*netfwd.Forwarder, error) {
	deadline := time.Now().Add(vmSSHWait)
	tl := &tunnelLog{logf: b.logf}
	for {
		f := netfwd.New(netfwd.Target{Name: vm.Key, Namespace: b.ns(), ServicePort: 22, Label: "ssh-" + vm.Key},
			b.cfg.KubeconfigPath(), b.cfg.BindAddress)
		f.Logf = tl.Logf
		err := f.Start(b.bg)
		if err == nil {
			tl.up(vm.Name)
			return f, nil
		}
		_ = f.Stop(context.Background())
		if !errors.Is(err, netfwd.ErrForwardFailed) || time.Now().After(deadline) {
			tl.failed(vm.Name)
			b.logBootFailure(vm, err)
			return nil, fmt.Errorf("forward %s's SSH port: %w", vm.Name, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("forward %s's SSH port: %w", vm.Name, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// tunnelLog is an SSH tunnel's lines in up.log (#2250). While the guest
// boots, every launch fails until its sshd listens, about once a second,
// so those lines are counted and only the first and last are written,
// when the tunnel comes up or the start gives up; once it is up, each
// exit and re-establishment is written as it happens.
type tunnelLog struct {
	logf func(format string, args ...any)

	mu          sync.Mutex
	armed       bool
	n           int
	first, last string
}

func (l *tunnelLog) Logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.armed {
		l.logf("%s", line)
		return
	}
	if l.n == 0 {
		l.first = line
	}
	l.n++
	l.last = line
}

// up writes the boot's summary and arms the log.
func (l *tunnelLog) up(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.armed = true
	if l.n > 0 {
		l.logf("instance %s's SSH tunnel is up after %d lines while the guest booted; the last: %s", name, l.n, l.last)
	}
}

// failed writes every boot line kept, the first and the last.
func (l *tunnelLog) failed(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == 0 {
		return
	}
	l.logf("instance %s's SSH tunnel, %d lines; the first: %s", name, l.n, l.first)
	l.logf("instance %s's SSH tunnel, the last: %s", name, l.last)
}

// logBootFailure writes to up.log what a guest whose sshd never answered
// did: its containers' states and the tail of its serial console (the
// previous one's too, when the guest restarted), which go with its pod
// when the insert is undone (#2250).
func (b *computeVMs) logBootFailure(vm compute.VMSpec, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b.logf("instance %s (pod %s) did not answer SSH: %v", vm.Name, vm.Key, err)
	if out, err := b.kubectl(ctx, "get", "pod", vm.Key, "-o",
		`jsonpath={range .status.initContainerStatuses[*]}{.name} {.restartCount} {.state}{"\n"}{end}{range .status.containerStatuses[*]}{.name} {.restartCount} {.state} last {.lastState}{"\n"}{end}`); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			b.logf("instance %s: container %s", vm.Name, l)
		}
	}
	for _, prev := range []bool{true, false} {
		args := []string{"logs", vm.Key, "-c", "vm", "--tail", "200"}
		what := "serial console"
		if prev {
			args = append(args, "--previous")
			what = "serial console before its restart"
		}
		out, err := b.kubectl(ctx, args...)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(strings.TrimRight(ansiRE.ReplaceAllString(out, ""), "\n"), "\n") {
			b.logf("instance %s %s: %s", vm.Name, what, l)
		}
		if hint := bootFailureHint(out); hint != "" {
			b.logf("instance %s: %s", vm.Name, hint)
		}
	}
}

// bootFailureHint names a host limit a guest's serial console shows it
// hit. Every VM's systemd, like every kind node's, takes inotify
// instances from the host's one per-user allowance (fs.inotify.max_user_instances,
// 128 on Ubuntu): once it is spent the guest's systemd exits at once with
// "Failed to allocate manager object: Too many open files" and the pod
// restarts in a loop (CI's run shard, main runs 45731759763 and
// 45753347963: a managed instance group's second VM never booted).
func bootFailureHint(serial string) string {
	if strings.Contains(serial, "Too many open files") {
		return "its systemd ran out of the host's inotify instances; raise them on the Docker host (kind's known issues: " +
			"sysctl -w fs.inotify.max_user_instances=512 fs.inotify.max_user_watches=524288)"
	}
	return ""
}

func (b *computeVMs) Stop(ctx context.Context, vm compute.VMSpec) error {
	b.mu.Lock()
	f := b.tunnel[vm.Key]
	delete(b.tunnel, vm.Key)
	b.mu.Unlock()
	if f != nil {
		_ = f.Stop(context.Background())
	}
	b.stopLBTunnels(ctx, vm)
	// A suspended guest is thawed first, so it can shut down.
	_ = b.freeze(ctx, vm, false)
	if _, err := b.kubectl(ctx, "delete", "pod,service", vm.Key, "--ignore-not-found", "--wait=true", "--timeout=2m"); err != nil {
		return err
	}
	return nil
}

// freeze freezes or thaws the guest's cgroup on its kind node: a suspended
// instance keeps its memory and processes, as on Google.
func (b *computeVMs) freeze(ctx context.Context, vm compute.VMSpec, on bool) error {
	out, err := b.kubectl(ctx, "get", "pod", vm.Key, "-o", "jsonpath={.spec.nodeName} {.status.containerStatuses[0].containerID}")
	if err != nil {
		return err
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return fmt.Errorf("%s is not running", vm.Name)
	}
	id := strings.TrimPrefix(f[1], "containerd://")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(id) {
		return fmt.Errorf("unexpected container ID %q", f[1])
	}
	v := "0"
	if on {
		v = "1"
	}
	script := "set -e; n=0; for d in $(find /sys/fs/cgroup -type d -name '*" + id + "*'); do echo " + v + " > $d/cgroup.freeze; n=$((n+1)); done; [ $n -gt 0 ]"
	_, err = vmDocker(ctx, "exec", f[0], "sh", "-c", script)
	return err
}

func (b *computeVMs) Suspend(ctx context.Context, vm compute.VMSpec) error {
	return b.freeze(ctx, vm, true)
}

// Resume thaws the guest; its SSH tunnel, which an instance taken back
// suspended at up has none of (Adopt), starts again.
func (b *computeVMs) Resume(ctx context.Context, vm compute.VMSpec) error {
	if err := b.freeze(ctx, vm, false); err != nil {
		return err
	}
	b.adoptOpsAgent(vm)
	b.mu.Lock()
	f := b.tunnel[vm.Key]
	b.mu.Unlock()
	if f != nil {
		return nil
	}
	fw, err := b.forwardSSH(ctx, vm)
	if err != nil {
		return err
	}
	b.setTunnel(vm.Key, fw)
	return nil
}

// CPUUsage implements compute.VMCPU: the CPU seconds the VM's container
// has used, its cgroup's cpu.stat usage_usec (the container has its own
// cgroup namespace, so /sys/fs/cgroup is the VM's whole cgroup).
func (b *computeVMs) CPUUsage(ctx context.Context, vm compute.VMSpec) (float64, error) {
	out, err := b.kubectl(ctx, "exec", vm.Key, "-c", "vm", "--", "cat", "/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return 0, err
	}
	return cpuStatSeconds(out)
}

// fwLogSetName is the form of a firewall policy log set's name
// (compute.fpLogSetName and its family).
var fwLogSetName = regexp.MustCompile(`^fpl[0-9a-f]{8}[46]$`)

// FirewallLogSets implements compute.VMFirewallLog: each set's `nft -j
// list set` in the VM's guest (#2359), a set it has not made yet left out.
func (b *computeVMs) FirewallLogSets(ctx context.Context, vm compute.VMSpec, sets []string) (string, error) {
	var names []string
	for _, n := range sets {
		if fwLogSetName.MatchString(n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	script := "for s in " + strings.Join(names, " ") + "; do nft -j list set inet cloudburrow $s 2>/dev/null; echo; done"
	return b.kubectl(ctx, "exec", vm.Key, "-c", "vm", "--", "sh", "-c", script)
}

// cpuStatSeconds is cpu.stat's usage_usec in seconds.
func cpuStatSeconds(stat string) (float64, error) {
	for _, line := range strings.Split(stat, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "usage_usec" {
			us, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return float64(us) / 1e6, nil
		}
	}
	return 0, fmt.Errorf("no usage_usec in cpu.stat")
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\x1b[MD78]|\r`)

func (b *computeVMs) SerialOutput(ctx context.Context, vm compute.VMSpec) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := b.kubectl(ctx, "logs", vm.Key, "-c", "vm")
	if err != nil {
		return "", err
	}
	return ansiRE.ReplaceAllString(out, ""), nil
}

func (b *computeVMs) SSHAddress(vm compute.VMSpec) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if f := b.tunnel[vm.Key]; f != nil {
		return f.HostAddr()
	}
	return ""
}

func (b *computeVMs) FreeBytes() (uint64, error) {
	dir := b.cfg.InstanceDir()
	for dir != "" {
		var st syscall.Statfs_t
		if err := syscall.Statfs(dir, &st); err == nil {
			return uint64(st.Bavail) * uint64(st.Bsize), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return 0, fmt.Errorf("cannot read the free space of %s", b.cfg.InstanceDir())
}

// stopAll stops every SSH tunnel.
func (b *computeVMs) stopAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, f := range b.tunnel {
		_ = f.Stop(context.Background())
		delete(b.tunnel, k)
	}
	for k, f := range b.lbTunnels {
		_ = f.Stop(context.Background())
		delete(b.lbTunnels, k)
	}
}
