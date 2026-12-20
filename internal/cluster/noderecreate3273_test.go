package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// recreateRunner is a fake Docker and kind for recreateNode: answer says
// what each command returns, and every command is recorded.
type recreateRunner struct {
	mu     sync.Mutex
	calls  []string
	starts int
	answer func(r *recreateRunner, cmd string, args []string) (string, error)
}

func (r *recreateRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	r.mu.Lock()
	r.calls = append(r.calls, cmd)
	if name == "docker" && len(args) > 0 && args[0] == "start" {
		r.starts++
	}
	r.mu.Unlock()
	return r.answer(r, cmd, args)
}

func (r *recreateRunner) called(prefix string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

const (
	recreateNodeName = "cloudburrow-w-control-plane"
	recreateNodeID   = "4f3c2b1a0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a"
	recreateVarVol   = "8c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d"
)

// kindNodeInspect is `docker container inspect` of a stopped kind node as
// kind v0.33 makes it on Docker Desktop: its API server on a fixed port
// (listed twice, as Docker Desktop does), an ingress mapping, /var an
// anonymous volume, kind's flags and an IPv4 and IPv6 address on kind's
// network, and a GPU devices mount.
func kindNodeInspect(apiPort int) string {
	return fmt.Sprintf(`[{
  "Id": %[1]q,
  "Name": "/%[2]s",
  "Image": "sha256:aaaa",
  "Config": {
    "Hostname": %[2]q,
    "Env": ["KUBECONFIG=/etc/kubernetes/admin.conf", "container=docker"],
    "Labels": {"io.x-k8s.kind.cluster": "cloudburrow-w", "io.x-k8s.kind.role": "control-plane"},
    "Tty": true,
    "Image": "kindest/node:v1.36.4"
  },
  "HostConfig": {
    "Binds": ["/lib/modules:/lib/modules:ro", "/dev/null:/var/run/nvidia-container-devices/all"],
    "Privileged": true,
    "SecurityOpt": ["seccomp=unconfined", "apparmor=unconfined"],
    "Tmpfs": {"/run": "", "/tmp": ""},
    "PortBindings": {
      "6443/tcp": [{"HostIp": "127.0.0.1", "HostPort": "%[3]d"}, {"HostIp": "127.0.0.1", "HostPort": "%[3]d"}],
      "80/tcp": [{"HostIp": "127.0.0.1", "HostPort": "9080"}]
    },
    "RestartPolicy": {"Name": "on-failure", "MaximumRetryCount": 1},
    "CgroupnsMode": "private",
    "Init": false,
    "ShmSize": 67108864,
    "NetworkMode": "kind",
    "Sysctls": {"net.ipv6.conf.all.disable_ipv6": "0", "net.ipv6.conf.all.forwarding": "1"},
    "Devices": [{"PathOnHost": "/dev/fuse", "PathInContainer": "/dev/fuse", "CgroupPermissions": "rwm"}]
  },
  "Mounts": [
    {"Type": "volume", "Name": %[4]q, "Source": "/var/lib/docker/volumes/x/_data", "Destination": "/var", "RW": true},
    {"Type": "bind", "Source": "/lib/modules", "Destination": "/lib/modules", "RW": false},
    {"Type": "bind", "Source": "/dev/null", "Destination": "/var/run/nvidia-container-devices/all", "RW": true}
  ],
  "NetworkSettings": {"Networks": {"kind": {
    "IPAMConfig": null,
    "IPAddress": "172.18.0.2",
    "GlobalIPv6Address": "fc00:f853:ccd:e793::2",
    "Aliases": [%[2]q, "4f3c2b1a0d9e"]
  }}}
}]`, recreateNodeID, recreateNodeName, apiPort, recreateVarVol)
}

func bindFailure(port int) error {
	return fmt.Errorf("docker start %s: exit status 1: Error response from daemon: failed to set up container networking: driver failed programming external connectivity on endpoint %s: failed to bind host port 127.0.0.1:%d/tcp: address already in use", recreateNodeName, recreateNodeName, port)
}

// recreateFake is a Docker whose node cannot start on oldPort, and whose
// other answers come from more (nil, "", nil means the default).
func recreateFake(oldPort int, more func(r *recreateRunner, cmd string, args []string) (string, error, bool)) *recreateRunner {
	return &recreateRunner{answer: func(r *recreateRunner, cmd string, args []string) (string, error) {
		if more != nil {
			if out, err, ok := more(r, cmd, args); ok {
				return out, err
			}
		}
		switch {
		case strings.HasPrefix(cmd, "docker info"):
			return "29.0.0\n", nil
		case strings.HasPrefix(cmd, "kind get nodes"):
			return recreateNodeName + "\n", nil
		case cmd == "docker start "+recreateNodeName && r.starts == 1:
			return "", bindFailure(oldPort)
		case strings.HasPrefix(cmd, "docker container inspect "):
			return kindNodeInspect(oldPort), nil
		case strings.HasPrefix(cmd, "docker image inspect"):
			// Docker Desktop's label, which `docker commit` wrote into
			// the image with the old port.
			return fmt.Sprintf(`{"desktop.docker.io/ports/6443/tcp":"127.0.0.1:%d","io.x-k8s.kind.cluster":"cloudburrow-w"}`, oldPort), nil
		case strings.HasPrefix(cmd, "docker network inspect"):
			return "{}", nil
		}
		return "", nil
	}}
}

func recreateCluster(t *testing.T, r Runner, instance string) (*Cluster, *bytes.Buffer) {
	t.Helper()
	c, err := New(Options{
		Name:       "cloudburrow-w",
		NodeImage:  "kindest/node:v1.36.4",
		Kubeconfig: filepath.Join(t.TempDir(), "kubeconfig"),
		Instance:   instance,
		Runner:     r,
		LookPath:   dockerPresent,
	})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	c.log = &log
	return c, &log
}

// argAfter reports whether flag is followed by value in the command line
// cmd.
func argAfter(cmd, flag, value string) bool {
	f := strings.Fields(cmd)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == flag && f[i+1] == value {
			return true
		}
	}
	return false
}

// noVolumeRemoval fails the test for any command that could remove the
// node's volumes: every docker rm must leave them (the new node mounts
// them), and no volume is removed.
func noVolumeRemoval(t *testing.T, r *recreateRunner) {
	t.Helper()
	for _, c := range r.called("docker ") {
		f := strings.Fields(c)
		if f[1] == "volume" || (f[1] == "rm" || f[1] == "container" && len(f) > 2 && f[2] == "rm") && (slices.Contains(f, "-v") || slices.Contains(f, "--volumes")) {
			t.Errorf("%q may remove the node's volumes", c)
		}
	}
}

// A one-node instance cluster made before #3270, its API server on a port
// another process took while it was stopped, starts again: its node is
// committed, made again with everything kind gave it (its /var volume by
// name, its binds, flags, devices, sysctls, labels, addresses and its
// ingress mapping) and its API server on a port Docker chooses at each
// start, and the old container goes, without its volumes (#3273). Ensure
// then exports the kubeconfig, the one place the port is recorded.
func TestEnsureRecreatesANodeWhoseAPIPortWasTaken(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	r := recreateFake(41181, func(r *recreateRunner, cmd string, _ []string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "kind get clusters"):
			return "cloudburrow-w\n", nil, true
		case strings.HasPrefix(cmd, "docker inspect -f {{.State.Running}}"):
			return "false\n", nil, true
		}
		return "", nil, false
	})
	c, log := recreateCluster(t, r, "w")
	created, err := c.Ensure(context.Background(), "")
	if err != nil {
		t.Fatalf("Ensure() = %v\ncalls:\n%s", err, strings.Join(r.calls, "\n"))
	}
	if created || !c.Restarted() {
		t.Errorf("Ensure() created = %v, Restarted() = %v; want a restart", created, c.Restarted())
	}

	commits := r.called("docker commit")
	if len(commits) != 1 || !strings.Contains(commits[0], "LABEL "+dockergc.MoveLabel+`="w"`) || !strings.Contains(commits[0], recreateNodeID) {
		t.Fatalf("commits = %q, want the node's, labelled for instance w", commits)
	}
	ref := strings.Fields(commits[0])[len(strings.Fields(commits[0]))-1]
	if !strings.HasPrefix(ref, "cloudburrow.local/move-w-"+recreateNodeName+":") {
		t.Errorf("image %q is not one stop and delete find as the instance's", ref)
	}
	renames := r.called("docker rename")
	if len(renames) != 1 || !strings.HasPrefix(renames[0], "docker rename "+recreateNodeID+" "+recreateNodeName+"-port-") {
		t.Errorf("renames = %q, want the old node moved out of the way", renames)
	}

	creates := r.called("docker create")
	if len(creates) != 1 {
		t.Fatalf("creates = %q", creates)
	}
	cr := creates[0]
	if !strings.HasSuffix(cr, " "+ref) {
		t.Errorf("the new node does not run from the committed image %s:\n%s", ref, cr)
	}
	for _, want := range [][2]string{
		{"--name", recreateNodeName},
		{"--hostname", recreateNodeName},
		{"--publish", "127.0.0.1::6443/tcp"},
		{"--publish", "127.0.0.1:9080:80/tcp"},
		{"--mount", "type=volume,src=" + recreateVarVol + ",dst=/var"},
		{"--volume", "/lib/modules:/lib/modules:ro"},
		{"--volume", "/dev/null:/var/run/nvidia-container-devices/all"},
		{"--security-opt", "seccomp=unconfined"},
		{"--security-opt", "apparmor=unconfined"},
		{"--tmpfs", "/tmp"},
		{"--tmpfs", "/run"},
		{"--restart", "on-failure:1"},
		{"--cgroupns", "private"},
		{"--device", "/dev/fuse"},
		{"--sysctl", "net.ipv6.conf.all.disable_ipv6=0"},
		{"--sysctl", "net.ipv6.conf.all.forwarding=1"},
		{"--label", "io.x-k8s.kind.cluster=cloudburrow-w"},
		{"--label", "io.x-k8s.kind.role=control-plane"},
		{"--label", "desktop.docker.io/ports/6443/tcp="},
		{"--network", "kind"},
		{"--ip", "172.18.0.2"},
		{"--ip6", "fc00:f853:ccd:e793::2"},
		{"-e", "KUBECONFIG=/etc/kubernetes/admin.conf"},
	} {
		if !argAfter(cr, want[0], want[1]) {
			t.Errorf("the new node lacks %s %s:\n%s", want[0], want[1], cr)
		}
	}
	for _, flag := range []string{"--privileged", "--tty", "--init=false"} {
		if !slices.Contains(strings.Fields(cr), flag) {
			t.Errorf("the new node lacks %s:\n%s", flag, cr)
		}
	}
	if strings.Contains(cr, "41181") {
		t.Errorf("the new node still publishes the taken port 41181:\n%s", cr)
	}
	if strings.Count(cr, "6443/tcp") != 2 { // the binding and Docker Desktop's label
		t.Errorf("the API server is not published once:\n%s", cr)
	}
	if argAfter(cr, "--alias", recreateNodeName) || argAfter(cr, "--alias", "4f3c2b1a0d9e") {
		t.Errorf("the node's own name or ID is given as an alias:\n%s", cr)
	}

	if rms := r.called("docker rm"); len(rms) != 1 || rms[0] != "docker rm "+recreateNodeID {
		t.Errorf("removals = %q, want only the old container's, with its volumes kept", rms)
	}
	noVolumeRemoval(t, r)
	if starts := r.called("docker start"); len(starts) != 2 {
		t.Errorf("starts = %q, want the old node's and the new one's", starts)
	}
	exports := r.called("kind export kubeconfig")
	if len(exports) != 1 {
		t.Errorf("kubeconfig exports = %q, want one after the start", exports)
	}
	if last := r.calls[len(r.calls)-1]; !strings.HasPrefix(last, "kind export kubeconfig") {
		t.Errorf("the last command is %q, not the kubeconfig's export", last)
	}
	if !strings.Contains(log.String(), "41181") {
		t.Errorf("the log does not say which port was taken:\n%s", log)
	}
}

// freeBlock is a range of n ports in 20000-31000 free on 127.0.0.1 now.
func freeBlock(t *testing.T, n int) portrange.Range {
	t.Helper()
	for range 200 {
		lo := 20000 + rand.IntN(11000)
		free := true
		for p := lo; p < lo+n && free; p++ {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				free = false
				continue
			}
			_ = l.Close()
		}
		if free {
			return portrange.Range{Lo: lo, Hi: lo + n - 1}
		}
	}
	t.Fatal("no free block of ports")
	return portrange.Range{}
}

// In an instance's port range (#2376) the new API server port is the
// range's, held for the instance (Pick), and Docker Desktop's label names
// it; a port of the range taken between the pick and Docker's bind is
// given back and another one tried.
func TestRecreatedNodeInARangeTakesTheRangesPort(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	rg := freeBlock(t, 8)
	old := rg.Lo // the port kind took from the range at create
	portrange.Configure(rg, nil)
	if !portrange.Claim(old) { // claimClusterAPIPort
		t.Fatal("cannot claim the old port")
	}
	var firstPick int
	r := recreateFake(old, func(r *recreateRunner, cmd string, args []string) (string, error, bool) {
		if cmd == "docker start "+recreateNodeName && r.starts == 2 {
			// The first port picked is taken before Docker binds it.
			cr := r.called("docker create")
			for _, a := range strings.Fields(cr[len(cr)-1]) {
				if strings.HasSuffix(a, ":6443/tcp") {
					firstPick, _ = strconv.Atoi(strings.Split(a, ":")[1])
				}
			}
			return "", bindFailure(firstPick), true
		}
		return "", nil, false
	})
	c, _ := recreateCluster(t, r, "w")
	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v\ncalls:\n%s", err, strings.Join(r.calls, "\n"))
	}
	creates := r.called("docker create")
	if len(creates) != 2 {
		t.Fatalf("creates = %q, want a second try on another port", creates)
	}
	if !rg.Contains(firstPick) || firstPick == old {
		t.Fatalf("first port %d: not a new port of the range %s", firstPick, rg)
	}
	var port int
	for _, a := range strings.Fields(creates[1]) {
		if strings.HasSuffix(a, ":6443/tcp") {
			port, _ = strconv.Atoi(strings.Split(a, ":")[1])
		}
	}
	if !rg.Contains(port) || port == old || port == firstPick {
		t.Errorf("new API server port %d: want a port of %s other than %d and %d", port, rg, old, firstPick)
	}
	if !argAfter(creates[1], "--label", "desktop.docker.io/ports/6443/tcp=127.0.0.1:"+strconv.Itoa(port)) {
		t.Errorf("Docker Desktop's label does not name the new port %d:\n%s", port, creates[1])
	}
	// Between the tries only the new container goes, never the old.
	if rms := r.called("docker rm"); len(rms) != 2 || rms[0] != "docker rm -f "+recreateNodeName || rms[1] != "docker rm "+recreateNodeID {
		t.Errorf("removals = %q", rms)
	}
	noVolumeRemoval(t, r)
	u := portrange.Usage()
	if !slices.Contains(u.InUse, port) {
		t.Errorf("the new port %d is not held for the instance: %v", port, u.InUse)
	}
	if slices.Contains(u.InUse, firstPick) {
		t.Errorf("the port %d the node did not get was not given back: %v", firstPick, u.InUse)
	}
}

// When the new node fails to start for any other reason, it goes and the
// old one gets its name back, so the cluster is as it was, and Start says
// the port is taken and what went wrong.
func TestRecreateFailureLeavesTheNodeAsItWas(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	r := recreateFake(41181, func(r *recreateRunner, cmd string, _ []string) (string, error, bool) {
		if cmd == "docker start "+recreateNodeName && r.starts == 2 {
			return "", errors.New("Error response from daemon: OCI runtime create failed"), true
		}
		return "", nil, false
	})
	c, _ := recreateCluster(t, r, "w")
	err := c.Start(context.Background())
	if !errors.Is(err, ErrHostPortTaken) || !strings.Contains(err.Error(), "OCI runtime create failed") || !strings.Contains(err.Error(), "127.0.0.1:41181") {
		t.Fatalf("Start() = %v, want ErrHostPortTaken with both failures", err)
	}
	i := slices.Index(r.calls, "docker rm -f "+recreateNodeName)
	if i < 0 || i+1 >= len(r.calls) || r.calls[i+1] != "docker rename "+recreateNodeID+" "+recreateNodeName {
		t.Errorf("the new node was not removed and the old one renamed back:\n%s", strings.Join(r.calls, "\n"))
	}
	if len(r.called("docker rmi cloudburrow.local/move-w-")) != 1 {
		t.Errorf("the committed image was not removed:\n%s", strings.Join(r.calls, "\n"))
	}
	if slices.Contains(r.calls, "docker rm "+recreateNodeID) {
		t.Error("the old node was removed")
	}
	noVolumeRemoval(t, r)
}

// A taken port that is not the API server's (an ingress mapping's, which
// the instance's settings fix) and a cluster that is not an instance's
// own (a Kubernetes Engine cluster's, whose endpoint the instance's state
// records) are not made again: Start returns ErrHostPortTaken, which says
// how to recover, and changes nothing.
func TestStartDoesNotRecreateWhatItCannot(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	r := recreateFake(41181, func(r *recreateRunner, cmd string, _ []string) (string, error, bool) {
		if cmd == "docker start "+recreateNodeName && r.starts == 1 {
			return "", bindFailure(9080), true
		}
		return "", nil, false
	})
	c, _ := recreateCluster(t, r, "w")
	err := c.Start(context.Background())
	if !errors.Is(err, ErrHostPortTaken) || !strings.Contains(err.Error(), "port mapping") || !strings.Contains(err.Error(), "cloudburrow delete") {
		t.Fatalf("Start() with a mapping's port taken = %v", err)
	}
	for _, verb := range []string{"docker commit", "docker rename", "docker create", "docker rm"} {
		if got := r.called(verb); len(got) > 0 {
			t.Errorf("%s ran: %q", verb, got)
		}
	}

	r = recreateFake(41181, nil)
	c, _ = recreateCluster(t, r, "")
	err = c.Start(context.Background())
	if !errors.Is(err, ErrHostPortTaken) || !strings.Contains(err.Error(), "cloudburrow delete") {
		t.Fatalf("Start() of a cluster with no instance = %v", err)
	}
	if got := r.called("docker container inspect"); len(got) > 0 {
		t.Errorf("a cluster with no instance was inspected for a recreate: %q", got)
	}
}

func TestTakenPort(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]int{
		"failed to bind host port 127.0.0.1:41181/tcp: address already in use":                  41181,
		"Bind for 0.0.0.0:9080 failed: port is already allocated":                               9080,
		"Bind for 127.0.0.1:52220 failed: port is already allocated":                            52220,
		"listen tcp4 127.0.0.1:30001: bind: address already in use":                             30001,
		"failed to bind host port [::1]:41182/tcp: address already in use":                      41182,
		"Error response from daemon: Address already in use":                                    0,
		"Error response from daemon: driver failed programming external connectivity: whatever": 0,
	} {
		if got := takenPort(msg); got != want {
			t.Errorf("takenPort(%q) = %d, want %d", msg, got, want)
		}
	}
}
