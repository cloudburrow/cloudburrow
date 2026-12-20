//go:build integration

package cluster

import (
	"context"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// fixedPortCluster is uniqueCluster as an instance's own cluster, whose
// committed node image and /var volume, which kind's delete leaves once a
// node mounts the volume by name, are removed after the test as
// `cloudburrow delete` removes them.
func fixedPortCluster(t *testing.T) *Cluster {
	t.Helper()
	c := uniqueCluster(t)
	c.opts.Instance = strings.TrimPrefix(c.Name(), OwnerPrefix+"-")
	t.Cleanup(func() { // before uniqueCluster's, whose delete then finds nothing
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		r := execRunner{}
		vols, _ := dockergc.NodeVolumes(ctx, r, c.Name())
		_ = c.Delete(ctx)
		if _, errs := dockergc.RemoveNodeVolumes(ctx, r, c.instance(), vols); len(errs) > 0 {
			t.Errorf("remove the node's volumes: %v", errs)
		}
		res, err := dockergc.CleanMoveImages(ctx, r, c.instance())
		if err != nil || len(res.Errors) > 0 || len(res.Kept) > 0 {
			t.Errorf("remove the committed node images: %v %v kept %v", err, res.Errors, res.Kept)
		}
		for _, img := range res.Removed {
			t.Logf("removed committed node image %s", img.ID)
		}
	})
	return c
}

func kubectl(t *testing.T, ctx context.Context, c *Cluster, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", c.KubeconfigPath()}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// restartWithPortTaken makes the cluster from cfg, records state in it,
// stops it, has another process take its API server's port, and starts it
// again: the node is made again on another port with its state (#3273).
// It returns the old and the new port.
func restartWithPortTaken(t *testing.T, c *Cluster, cfg string) (old, now int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := c.Create(ctx, cfg); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if err := c.WaitReady(ctx, 5*time.Minute); err != nil {
		t.Fatalf("WaitReady() = %v", err)
	}
	old = kubeconfigPort(t, c.KubeconfigPath())
	// State in etcd, on the node's /var volume.
	kubectl(t, ctx, c, "create", "configmap", "kept-3273", "--from-literal=k=v")
	before := strings.TrimSpace(kubectl(t, ctx, c, "get", "configmap", "kept-3273", "-o", "jsonpath={.metadata.uid}"))
	if err := c.Stop(ctx); err != nil {
		t.Fatalf("Stop() = %v", err)
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(old)))
	if err != nil {
		t.Fatalf("take the stopped node's port %d: %v", old, err)
	}
	defer ln.Close()

	if err := c.Create(ctx, cfg); err != nil {
		t.Fatalf("Create() after Stop, its port %d taken = %v", old, err)
	}
	if err := c.WaitReady(ctx, 5*time.Minute); err != nil {
		t.Fatalf("WaitReady() after the node was made again = %v", err)
	}
	if err := c.WaitNodesReady(ctx, 3*time.Minute); err != nil {
		t.Fatalf("WaitNodesReady() after the node was made again = %v", err)
	}
	now = kubeconfigPort(t, c.KubeconfigPath())
	if now == old {
		t.Errorf("the kubeconfig still names port %d, which another listener holds", old)
	}
	if after := strings.TrimSpace(kubectl(t, ctx, c, "get", "configmap", "kept-3273", "-o", "jsonpath={.metadata.uid}")); after != before {
		t.Errorf("configmap uid = %q after the restart, want %q: the cluster's state was lost", after, before)
	}
	nodes := strings.Fields(kubectl(t, ctx, c, "get", "nodes", "-o", "name"))
	if len(nodes) != 1 || nodes[0] != "node/"+c.Name()+"-control-plane" {
		t.Errorf("nodes = %v, want the one node it had", nodes)
	}
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "label=io.x-k8s.kind.cluster="+c.Name(), "--format", "{{.Names}} {{.Image}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], c.Name()+"-control-plane cloudburrow.local/move-"+c.instance()+"-") {
		t.Errorf("the cluster's containers = %q, want only the node made again from its committed image", lines)
	}
	return old, now
}

// A cluster of an instance with a port range (#2376), its API server's
// port the range's and fixed at create, starts again while another
// process holds that port: its node is made again, with its state, on
// another port of the range (#3273).
func TestClusterInARangeRestartsWhenItsAPIPortWasTaken(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	rg := freeBlock(t, 6)
	portrange.Configure(rg, nil)
	c := fixedPortCluster(t)
	cfg, err := WriteConfigOptions(t.TempDir(), ConfigOptions{APIPortEachStart: true})
	if err != nil {
		t.Fatal(err)
	}
	old, now := restartWithPortTaken(t, c, cfg)
	if !rg.Contains(old) {
		t.Fatalf("the API server's first port %d is not the range's %s", old, rg)
	}
	if !rg.Contains(now) {
		t.Errorf("the API server's new port %d is outside the range %s", now, rg)
	}
}

// A cluster made before #3270, its API server's port the one kind chose
// and fixed at create, starts again while another process holds it: its
// node is made again, with its state, its port now Docker's choice at
// each start, as #3270 made new clusters' (#3273).
func TestClusterMadeBefore3270RestartsWhenItsAPIPortWasTaken(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	c := fixedPortCluster(t)
	// kind's own configuration: the port kind picks once, at create.
	cfg, err := WriteConfigOptions(t.TempDir(), ConfigOptions{})
	if err != nil {
		t.Fatal(err)
	}
	restartWithPortTaken(t, c, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", `{{json (index .HostConfig.PortBindings "6443/tcp")}}`, c.Name()+"-control-plane").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"HostPort":""`) {
		t.Errorf("the new node's API server binding = %s, want a port Docker chooses at each start", out)
	}
}
