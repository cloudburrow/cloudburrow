package filestoreserver

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// routesRunner is one kind node with a VM, and the server containers
// `docker ps` lists by ID; it records the containers given routes.
type routesRunner struct {
	servers string
	routed  []string
}

func (r *routesRunner) Run(_ context.Context, _ io.Reader, stdout io.Writer, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	out := ""
	switch {
	case strings.Contains(line, "label=io.x-k8s.kind.cluster"):
		out = "cb-control-plane cb\n"
	case strings.HasPrefix(line, "docker container inspect"):
		out = "172.18.0.2\n"
	case strings.HasPrefix(line, "docker exec -i cb-control-plane "):
		out = "route 10.128.0.2\n"
	case strings.HasPrefix(line, "docker ps --no-trunc"):
		out = r.servers
	case strings.HasPrefix(line, "docker exec -i ") && strings.Contains(line, "proto 199"):
		r.routed = append(r.routed, args[2])
	}
	if stdout != nil {
		_, _ = io.WriteString(stdout, out)
	}
	return nil
}

// A server made again under the same name, as Ensure does when its
// configuration changes, is a new container with none of the old one's
// routes back to the clients: it gets them, though they did not change.
func TestARecreatedServerGetsTheRoutesBack(t *testing.T) {
	r := &routesRunner{servers: "aaaa\n"}
	d := &Docker{Cluster: "cb", Runner: r, addrs: map[string]string{"10.0.0.2": "172.18.0.200"}}
	src, routes := map[string]string{}, map[string]routesState{}
	ctx := context.Background()
	d.syncSources(ctx, src, routes)
	d.syncSources(ctx, src, routes)
	if strings.Join(r.routed, " ") != "aaaa" {
		t.Fatalf("routes loaded into %v; want aaaa once", r.routed)
	}
	r.servers = "bbbb\n"
	d.syncSources(ctx, src, routes)
	if strings.Join(r.routed, " ") != "aaaa bbbb" {
		t.Errorf("routes loaded into %v; want the new container bbbb too", r.routed)
	}
	if _, ok := routes["aaaa"]; ok {
		t.Errorf("the removed container is still remembered: %v", routes)
	}
}

// dnsRunner is one instance node running the CoreDNS pod 10.244.0.3 and
// one Kubernetes Engine node with a pod of the same address; it records
// what each server container's routes and resolver took.
type dnsRunner struct {
	srcIn          []string
	routes, resolv string
}

func (r *dnsRunner) Run(_ context.Context, stdin io.Reader, stdout io.Writer, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	out := ""
	switch {
	case strings.Contains(line, "label=io.x-k8s.kind.cluster"):
		out = "cb-control-plane cb\ncb-gke-0123abcd-control-plane cb-gke-0123abcd\n"
	case strings.HasPrefix(line, "docker container inspect") && strings.Contains(line, "cb-control-plane"):
		out = "172.18.0.2\n"
	case strings.HasPrefix(line, "docker container inspect"):
		out = "172.18.0.9\n"
	case strings.HasPrefix(line, "docker exec -i cb-control-plane "):
		r.srcIn = append(r.srcIn, in)
		out = "dns 10.244.0.3\n"
	case strings.HasPrefix(line, "docker exec -i cb-gke-"):
		out = "route 10.244.0.3\n"
	case strings.HasPrefix(line, "docker ps --no-trunc"):
		out = "aaaa\n"
	case strings.HasPrefix(line, "docker exec -i aaaa") && strings.Contains(line, "proto 199"):
		r.routes = in
	case strings.HasPrefix(line, "docker exec -i aaaa") && strings.Contains(line, "resolv.conf"):
		r.resolv = in
	}
	if stdout != nil {
		_, _ = io.WriteString(stdout, out)
	}
	return nil
}

// TestServersAskTheInstancesCoreDNS2514: the servers' resolver is the
// instance's CoreDNS pods (Resolvers), each routed through the instance's
// own node that runs it, not a Kubernetes Engine node's pod of the same
// address, so CoreDNS sees the server's own address; a CoreDNS pod no
// instance node runs is left out.
func TestServersAskTheInstancesCoreDNS2514(t *testing.T) {
	r := &dnsRunner{}
	d := &Docker{Cluster: "cb", Runner: r, addrs: map[string]string{"10.0.0.2": "172.18.0.200"},
		Resolvers: func(context.Context) ([]string, error) { return []string{"10.244.0.4", "10.244.0.3", "not-an-ip"}, nil }}
	d.syncSources(context.Background(), map[string]string{}, map[string]routesState{})
	if len(r.srcIn) != 1 || !strings.Contains(r.srcIn[0], "dns 10.244.0.3\n") || !strings.Contains(r.srcIn[0], "dns 10.244.0.4\n") {
		t.Errorf("the instance node's input %q; want both CoreDNS pods", r.srcIn)
	}
	if !strings.Contains(r.routes, "10.244.0.3 172.18.0.2\n") {
		t.Errorf("the server's routes %q; want 10.244.0.3 through the instance's node 172.18.0.2", r.routes)
	}
	want := "# CloudBurrow: the instance's CoreDNS, then Docker's (#2514)\nnameserver 10.244.0.3\nnameserver 127.0.0.11\noptions ndots:0\n"
	if r.resolv != want {
		t.Errorf("the server's resolv.conf %q; want %q", r.resolv, want)
	}
	if ResolvConf(nil) != "" {
		t.Error("ResolvConf without CoreDNS: want Docker's left alone")
	}
	if got := ResolvConf([]string{"10.244.0.3", "10.244.0.4", "10.244.0.5"}); strings.Count(got, "nameserver ") != 3 {
		t.Errorf("ResolvConf of three pods %q; want two and Docker's (glibc's MAXNS)", got)
	}
}

// slowRoutesRunner is routesRunner whose docker commands each take a
// while, as docker exec into a kind node does.
type slowRoutesRunner struct {
	mu sync.Mutex
	routesRunner
}

func (r *slowRoutesRunner) Run(ctx context.Context, stdin io.Reader, stdout io.Writer, name string, args ...string) error {
	time.Sleep(20 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.routesRunner.Run(ctx, stdin, stdout, name, args...)
}

func (r *slowRoutesRunner) routedTo() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.routed...)
}

// An instance is READY when Ensure returns, and on Google its clients
// reach it from their VPC addresses from then on: the nodes' source rules
// and the server's routes back to them are loaded first, not by the loop
// some time after (main CI run 47703074587).
func TestOwnedAddressIsRoutedBeforeEnsureReturns(t *testing.T) {
	r := &slowRoutesRunner{routesRunner: routesRunner{servers: "aaaa\n"}}
	d := &Docker{Cluster: "cb", Runner: r}
	t.Cleanup(d.endLoop)
	d.own("k", "10.0.0.2", "172.18.0.200")
	d.waitSynced(context.Background())
	if got := r.routedTo(); strings.Join(got, " ") != "aaaa" {
		t.Fatalf("when the address is owned, the server's routes went to %v; want aaaa", got)
	}
	// A second address waits for a pass that started after it.
	r.mu.Lock()
	r.servers = "aaaa\nbbbb\n"
	r.mu.Unlock()
	d.own("k2", "10.0.0.3", "172.18.0.201")
	d.waitSynced(context.Background())
	if got := r.routedTo(); !slices.Contains(got, "bbbb") {
		t.Fatalf("the second server's routes went to %v; want bbbb among them", got)
	}
}

// Without a cluster there is no loop, and nothing to wait for.
func TestWaitSyncedWithoutAClusterReturns(t *testing.T) {
	d := &Docker{}
	d.own("k", "10.0.0.2", "172.18.0.200")
	done := make(chan struct{})
	go func() { d.waitSynced(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("waitSynced waited with no loop")
	}
}
