//go:build compat

package compat

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A third-party server on a Compute Engine VM for Google's Dataflow
// templates that read or write one (#2266): their guides want the server
// "reachable from the Dataflow workers' subnetwork" (templates/provided/
// kafka-to-bigquery, read 2026-11-29), which a VM on the job's network is,
// at its internal IP. The server's files come from its project's own
// official image (copied out with docker cp, glibc-linked, so they run on
// the debian-12 image), go into the VM with `gcloud compute scp`, and run
// there with systemd-run; the test reaches the server's ports through
// `gcloud compute ssh -L` tunnels.

// vmServerZone is the servers' VMs' zone, in the jobs' region.
const vmServerZone = "us-central1-a"

// vmServer is a running debian-12 VM on the project's default network.
type vmServer struct {
	// IP is the VM's internal IP, which a job's workers dial.
	IP string
	vm string
	// gcloud runs gcloud as the VM's owner; sshArgs are the flags of its
	// compute ssh and scp to the VM (its forwarded SSH port).
	gcloud           func(args ...string) (string, error)
	bin              string
	env              []string
	project          string
	sshFlags, scpTo  []string
	sshHost, sshPort string
}

// newVMServer creates the VM vm in project, the jobs' (a VM is on its
// own project's network), and waits until it answers SSH.
func newVMServer(t *testing.T, ctx context.Context, h *Harness, project, vm string) *vmServer {
	t.Helper()
	return newVMServerOn(t, ctx, h, project, vm, "")
}

// newVMServerOn is newVMServer on the subnetwork subnet of the zone's
// region ("" the default network).
func newVMServerOn(t *testing.T, ctx context.Context, h *Harness, project, vm, subnet string) *vmServer {
	t.Helper()
	addr := h.Endpoint(EnvCompute) // skips without Compute Engine
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh client on PATH")
	}
	gdir, home := t.TempDir(), t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	env := append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name, "HOME="+home)
	run := func(args ...string) (string, error) {
		if !hasStr(args, "--project") {
			args = append(args, "--project", project)
		}
		// Not the test's context: the cleanup's delete runs after it ends.
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(rctx, gcloud, append(args, "--quiet")...)
		cmd.Env = env
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	t.Cleanup(func() { _, _ = run("compute", "instances", "delete", vm, "--zone", vmServerZone) })
	create := []string{"compute", "instances", "create", vm, "--zone", vmServerZone, "--machine-type", "e2-medium",
		"--image-family", "debian-12", "--image-project", "debian-cloud"}
	if subnet != "" {
		create = append(create, "--subnet", subnet)
	}
	if out, err := run(create...); err != nil {
		t.Fatalf("gcloud compute instances create: %v\n%s", err, out)
	}
	out, err := run("compute", "instances", "describe", vm, "--zone", vmServerZone, "--format=value(networkInterfaces[0].networkIP)")
	ip := strings.TrimSpace(out)
	if err != nil || net.ParseIP(ip) == nil {
		t.Fatalf("the VM's internal IP: %v %q", err, out)
	}
	sshAddr := vmSSHAddress(t, addr, project, vmServerZone, vm)
	host, port, _ := strings.Cut(sshAddr, ":")
	v := &vmServer{IP: ip, vm: vm, gcloud: run, bin: gcloud, env: env, project: project, sshHost: host, sshPort: port,
		sshFlags: []string{"--zone", vmServerZone, "--ssh-key-file", filepath.Join(home, "gce-key"), "--strict-host-key-checking=no"}}
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(3 * time.Second) {
		out, err := v.ssh("sudo -n true && echo SSH-OK")
		if err == nil && strings.Contains(out, "SSH-OK") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gcloud compute ssh %s: %v\n%s", vm, err, lastLines(out, 20))
		}
	}
	return v
}

// ssh runs cmd on the VM with `gcloud compute ssh --command`.
func (v *vmServer) ssh(cmd string) (string, error) {
	return v.gcloud(append([]string{"compute", "ssh", v.vm, "--command", cmd, "--ssh-flag=-p " + v.sshPort,
		"--ssh-flag=-o HostName=" + v.sshHost, "--ssh-flag=-o ConnectTimeout=10"}, v.sshFlags...)...)
}

// script copies files and the script to the VM's home directory (`gcloud
// compute scp`) and runs the script there with bash, failing unless its
// output has ok. The script goes as a file: gcloud's tools container
// takes no argument that reads as a host path, and URLs do.
func (v *vmServer) script(t *testing.T, script, ok string, files ...string) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "cb-start.sh")
	if err := os.WriteFile(f, []byte(script+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"compute", "scp"}, files...)
	args = append(args, f, v.vm+":", "--scp-flag=-P "+v.sshPort, "--scp-flag=-o HostName="+v.sshHost)
	if out, err := v.gcloud(append(args, v.sshFlags...)...); err != nil {
		t.Fatalf("gcloud compute scp: %v\n%s", err, lastLines(out, 20))
	}
	if out, err := v.ssh("bash cb-start.sh"); err != nil || !strings.Contains(out, ok) {
		t.Fatalf("the VM's start script: %v\n%s", err, lastLines(out, 40))
	}
}

// tunnel forwards local, a port where gcloud runs (the tools container:
// vmDial reaches it), to the VM's loopback port remote, with `gcloud
// compute ssh -N -L`.
func (v *vmServer) tunnel(t *testing.T, local, remote int) {
	t.Helper()
	out := &syncBuf{}
	// start runs gcloud compute ssh -N -L; it answers a channel closed when
	// the process ends. A new VM's sshd may close the first connection (its
	// guest environment still writing keys), so one that ends before the
	// tunnel answers is started again.
	start := func() <-chan struct{} {
		tun := exec.Command(v.bin, append([]string{"compute", "ssh", v.vm, "--project", v.project, "--quiet",
			"--ssh-flag=-p " + v.sshPort, "--ssh-flag=-o HostName=" + v.sshHost, "--ssh-flag=-N",
			fmt.Sprintf("--ssh-flag=-L 127.0.0.1:%d:127.0.0.1:%d", local, remote)}, v.sshFlags...)...)
		tun.Env = v.env
		pr, pw := io.Pipe()
		tun.Stdout, tun.Stderr = pw, pw
		go func() {
			sc := bufio.NewScanner(pr)
			for sc.Scan() {
				out.add(sc.Text() + "\n")
			}
		}()
		if err := tun.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = tun.Wait(); pw.Close(); close(done) }()
		t.Cleanup(func() { _ = tun.Process.Kill() })
		return done
	}
	done := start()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		c, err := toolDial(fmt.Sprintf("127.0.0.1:%d", local), 5*time.Second)
		if err == nil {
			_ = c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the SSH tunnel to %s's port %d: %v\n%s", v.vm, remote, err, out.String())
		}
		select {
		case <-done:
			done = start()
		default:
		}
	}
}

// vmDial connects where gcloud's SSH tunnels listen: in the tools
// container (toolDial).
func vmDial(ctx context.Context, _, addr string) (net.Conn, error) {
	timeout := 10 * time.Second
	if d, ok := ctx.Deadline(); ok && time.Until(d) < timeout {
		timeout = time.Until(d)
	}
	return toolDial(addr, timeout)
}

var (
	imageArchiveMu   sync.Mutex
	imageArchiveDone = map[string]string{}
)

// imageArchive is a .tar.gz of src (a file or directory) in image, as
// `docker cp CONTAINER:SRC -` writes it (its top entry src's base name),
// made once and kept under the temporary directory, which gcloud's tools
// container mounts. image is a prebuilt test image (testdata/<name>, a FROM
// of the server's pin, #3207), already in this machine's Docker: it is
// never pulled here.
func imageArchive(t *testing.T, image, src string) string {
	t.Helper()
	imageArchiveMu.Lock()
	defer imageArchiveMu.Unlock()
	key := image + "|" + src
	if p, ok := imageArchiveDone[key]; ok {
		return p
	}
	digest := image[strings.LastIndex(image, ":")+1:]
	dir := filepath.Join(os.TempDir(), "cloudburrow-compat-images", digest[:12])
	p := filepath.Join(dir, strings.ReplaceAll(strings.Trim(src, "/"), "/", "_")+".tar.gz")
	if _, err := os.Stat(p); err == nil {
		imageArchiveDone[key] = p
		return p
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", args[0], err, b)
		}
		return strings.TrimSpace(string(b))
	}
	id := docker("create", "--pull=never", image)
	defer func() { _, _ = exec.Command("docker", "rm", "-f", id).CombinedOutput() }()
	tmp := p + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp)
	zw, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
	cp := exec.CommandContext(ctx, "docker", "cp", id+":"+src, "-")
	cp.Stdout = zw
	var stderr strings.Builder
	cp.Stderr = &stderr
	if err := cp.Run(); err != nil {
		t.Fatalf("docker cp %s:%s: %v: %s", image, src, err, stderr.String())
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	imageArchiveDone[key] = p
	return p
}

// untarTo is the VM's shell command that unpacks archive (copied to its
// home directory) into dir.
func untarTo(archive, dir string) string {
	return "sudo mkdir -p " + dir + " && sudo tar -xzf " + path.Base(archive) + " -C " + dir
}

// imageRootfs is a .tar.gz of image's whole file system, as `docker
// export` writes a container of it, made once and kept under the
// temporary directory like imageArchive's. A server whose image is not
// glibc-linked (apache/kafka's Alpine Java runtime, #2256) runs on the
// VM in that file system (vmServer.rootfs), unchanged.
func imageRootfs(t *testing.T, image string) string {
	t.Helper()
	imageArchiveMu.Lock()
	defer imageArchiveMu.Unlock()
	key := image + "|rootfs"
	if p, ok := imageArchiveDone[key]; ok {
		return p
	}
	digest := image[strings.LastIndex(image, ":")+1:]
	dir := filepath.Join(os.TempDir(), "cloudburrow-compat-images", digest[:12])
	p := filepath.Join(dir, "rootfs.tar.gz")
	if _, err := os.Stat(p); err == nil {
		imageArchiveDone[key] = p
		return p
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", args[0], err, b)
		}
		return strings.TrimSpace(string(b))
	}
	id := docker("create", "--pull=never", image)
	defer func() { _, _ = exec.Command("docker", "rm", "-f", id).CombinedOutput() }()
	tmp := p + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp)
	zw, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
	ex := exec.CommandContext(ctx, "docker", "export", id)
	ex.Stdout = zw
	var stderr strings.Builder
	ex.Stderr = &stderr
	if err := ex.Run(); err != nil {
		t.Fatalf("docker export %s: %v: %s", image, err, stderr.String())
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	imageArchiveDone[key] = p
	return p
}

// rootfsAt is the VM's shell command that unpacks archive (imageRootfs,
// copied to its home directory) into root and mounts the VM's /proc,
// /sys and /dev there, which a process run in it with chroot reads as a
// container's.
func rootfsAt(archive, root string) string {
	return "sudo mkdir -p " + root + " && sudo tar -xzf " + path.Base(archive) + " -C " + root +
		" && sudo mount -t proc proc " + root + "/proc && sudo mount --rbind /sys " + root + "/sys && sudo mount --rbind /dev " + root + "/dev" +
		" && sudo cp /etc/hosts /etc/resolv.conf " + root + "/etc/"
}

// fetch copies the file name of the VM's home directory to the test's
// temporary directory with `gcloud compute scp`, and answers its path.
func (v *vmServer) fetch(t *testing.T, name string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), name)
	args := []string{"compute", "scp", v.vm + ":" + name, dst, "--scp-flag=-P " + v.sshPort, "--scp-flag=-o HostName=" + v.sshHost}
	if out, err := v.gcloud(append(args, v.sshFlags...)...); err != nil {
		t.Fatalf("gcloud compute scp %s: %v\n%s", name, err, lastLines(out, 20))
	}
	return dst
}
