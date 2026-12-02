package gkelb_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// nodes stands for the nodes' containers: a Service's connection reaches
// a pod that answers with the node's name, a probe kube-proxy's health
// server.
type nodes struct {
	mu     sync.Mutex
	pod    string // host:port
	health string
	ports  map[string][]int
	dials  []string
}

func (n *nodes) InstanceAddr(context.Context, compute.VMSpec, int) (string, error) {
	return "", errors.New("no VMs")
}
func (n *nodes) Ingress() string        { return "" }
func (n *nodes) LocalAPI(string) string { return "" }
func (n *nodes) GKERulePorts(rule string) []int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ports[rule]
}
func (n *nodes) GKENodeDial(ctx context.Context, node, rule string, port int) (net.Conn, error) {
	n.mu.Lock()
	addr := n.health
	if rule != "" {
		addr = n.pod
		n.dials = append(n.dials, node)
	}
	n.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// noVMs serves the instance groups' API, which needs a VM backend; no VM
// is made.
type noVMs struct{ compute.VMBackend }

const (
	nw  = "projects/proj/global/networks/vpc"
	sub = "projects/proj/regions/us-central1/subnetworks/sub"
)

func fixture(t *testing.T) (*compute.Server, *nodes) {
	t.Helper()
	pod, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pod.Close() })
	go func() {
		for {
			c, err := pod.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "hello from the pod\n")
			c.Close()
		}
	}()
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(health.Close)
	f := &nodes{pod: pod.Addr().String(), health: health.Listener.Addr().String(), ports: map[string][]int{}}
	s, err := compute.New(compute.Options{LB: f, VMs: noVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	must := func(method, path string, body map[string]any) {
		if _, err := s.Call(method, "proj", path, nil, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	must("POST", "global/networks", map[string]any{"name": "vpc", "autoCreateSubnetworks": false})
	must("POST", "regions/us-central1/subnetworks", map[string]any{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"})
	st := s.SetGKENodes([]compute.GKENode{
		{Name: "gke-c-pool-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: "projects/proj/locations/us-central1/clusters/c", Pool: "pool", Tags: []string{"gke-c-12345678-node"}},
		{Name: "gke-c-pool-2", Project: "proj", Zone: "us-central1-b", Network: nw, Subnetwork: sub, Cluster: "projects/proj/locations/us-central1/clusters/c", Pool: "pool", Tags: []string{"gke-c-12345678-node"}},
	})
	if len(st) != 2 {
		t.Fatalf("nodes %v", st)
	}
	return s, f
}

var cluster = gkelb.Cluster{Project: "proj", Region: "us-central1", ClusterID: "0123abcd4567ef89", KubeSystemUID: "kubesystem-uid1",
	Network: nw, Subnetwork: sub, NodeTag: "gke-c-12345678-node", Subsetting: true}

var nodeList = []gkelb.Node{{Name: "gke-c-pool-1", Zone: "us-central1-a"}, {Name: "gke-c-pool-2", Zone: "us-central1-b"}}

// names are the last segments of rels, sorted.
func names(rels []string) string {
	var out []string
	for _, r := range rels {
		out = append(out, r[strings.LastIndex(r, "/")+1:]+"("+strings.Split(r, "/")[len(strings.Split(r, "/"))-2]+")")
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// read connects to the rule's listener and reads what comes back: "" when
// the connection is closed with nothing.
func read(t *testing.T, s *compute.Server, rule string) string {
	t.Helper()
	p := strings.SplitN(rule, "/", 3)
	o, err := s.Call("GET", p[1], p[2], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := o["cloudburrowAddress"].(string)
	if addr == "" {
		t.Fatalf("no listener: %v", o)
	}
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	b, _ := io.ReadAll(c)
	return string(b)
}

func get(t *testing.T, s *compute.Server, rel string) map[string]any {
	t.Helper()
	p := strings.SplitN(rel, "/", 3)
	o, err := s.Call("GET", p[1], p[2], nil, nil)
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return o
}

// Each of GKE's four load balancers is made with Google's names, carries a
// connection to a node, is closed by its firewall rule to sources outside
// loadBalancerSourceRanges, and is gone with the Service.
func TestServiceLoadBalancers(t *testing.T) {
	for _, c := range []struct {
		name     string
		svc      gkelb.Service
		cl       func(gkelb.Cluster) gkelb.Cluster
		want     string
		internal bool
	}{
		{"internal subsetting", gkelb.Service{Internal: true}, func(c gkelb.Cluster) gkelb.Cluster { return c },
			"k8s2-7kpbhpki-default-web-t6t5xmrk(backendServices) k8s2-7kpbhpki-default-web-t6t5xmrk(firewalls) " +
				"k8s2-7kpbhpki-default-web-t6t5xmrk(networkEndpointGroups) k8s2-7kpbhpki-default-web-t6t5xmrk(networkEndpointGroups) " +
				"k8s2-7kpbhpki-default-web-t6t5xmrk-deny(firewalls) k8s2-7kpbhpki-l4-shared-hc(healthChecks) " +
				"k8s2-7kpbhpki-l4-shared-hc-fw(firewalls) k8s2-tcp-7kpbhpki-default-web-t6t5xmrk(forwardingRules)", true},
		{"internal legacy", gkelb.Service{Internal: true}, func(c gkelb.Cluster) gkelb.Cluster { c.Subsetting = false; return c },
			"a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6(backendServices) a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6(forwardingRules) " +
				"k8s-0123abcd4567ef89-node(healthChecks) k8s-0123abcd4567ef89-node-hc(firewalls) " +
				"k8s-fw-a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6(firewalls) k8s-ig--0123abcd4567ef89(instanceGroups) " +
				"k8s-ig--0123abcd4567ef89(instanceGroups)", true},
		{"external backend service", gkelb.Service{RBS: true}, func(c gkelb.Cluster) gkelb.Cluster { return c },
			"k8s2-7kpbhpki-default-web-t6t5xmrk(backendServices) k8s2-7kpbhpki-default-web-t6t5xmrk(firewalls) " +
				"k8s2-7kpbhpki-default-web-t6t5xmrk(networkEndpointGroups) k8s2-7kpbhpki-default-web-t6t5xmrk(networkEndpointGroups) " +
				"k8s2-7kpbhpki-default-web-t6t5xmrk-deny(firewalls) k8s2-7kpbhpki-l4-shared-hc(healthChecks) " +
				"k8s2-7kpbhpki-l4-shared-hc-fw(firewalls) k8s2-tcp-7kpbhpki-default-web-t6t5xmrk(forwardingRules)", false},
		{"external target pool", gkelb.Service{}, func(c gkelb.Cluster) gkelb.Cluster { return c },
			"a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6(forwardingRules) a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6(targetPools) " +
				"k8s-0123abcd4567ef89-node(httpHealthChecks) k8s-0123abcd4567ef89-node-http-hc(firewalls) " +
				"k8s-fw-a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6(firewalls) k8s-fw-a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6-deny(firewalls)", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, f := fixture(t)
			r := &gkelb.Reconciler{API: s}
			cl := c.cl(cluster)
			svc := c.svc
			svc.Namespace, svc.Name, svc.UID = "default", "web", "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f60"
			svc.Ports = []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}
			res, made, _ := r.Sync(cl, nodeList, []gkelb.Service{svc}, nil)
			got := res["default/web"]
			if got.Err != nil {
				t.Fatal(got.Err)
			}
			if n := names(made); n != c.want {
				t.Fatalf("made\n%s\nwant\n%s", n, c.want)
			}
			f.mu.Lock()
			f.ports[got.Rule] = []int{80}
			f.mu.Unlock()
			if c.internal && !strings.HasPrefix(got.IP, "10.0.0.") || !c.internal && got.IP != "127.0.0.1" {
				t.Fatalf("address %s", got.IP)
			}
			// Every rule targets the node tag; the Service's allow rule is
			// to the address, from anywhere.
			for _, rel := range made {
				if strings.Contains(rel, "/firewalls/") {
					fw := get(t, s, rel)
					if fmt.Sprint(fw["targetTags"]) != "[gke-c-12345678-node]" {
						t.Errorf("%s targets %v", rel, fw["targetTags"])
					}
				}
			}
			// A second sync changes nothing.
			if _, again, _ := r.Sync(cl, nodeList, []gkelb.Service{svc}, made); strings.Join(again, ",") != strings.Join(made, ",") {
				t.Fatalf("second sync holds %v", again)
			}
			// The health check's probes reach kube-proxy's health port on
			// each node, which its firewall rule admits.
			waitFor(t, "healthy nodes", func() bool { return healthy(t, s, made) })
			waitFor(t, "a connection through the load balancer", func() bool { return read(t, s, got.Rule) == "hello from the pod\n" })

			// loadBalancerSourceRanges without this machine: the node's
			// firewall closes the connection.
			svc.SourceRanges = []string{"203.0.113.0/24"}
			if res, _, _ := r.Sync(cl, nodeList, []gkelb.Service{svc}, made); res["default/web"].Err != nil {
				t.Fatal(res["default/web"].Err)
			}
			var allow string
			for _, rel := range made {
				if fw := get(t, s, rel); strings.Contains(rel, "/firewalls/k8s") && fmt.Sprint(fw["destinationRanges"]) == "["+got.IP+"]" &&
					fw["allowed"] != nil && !strings.Contains(rel, "-hc") {
					allow = fmt.Sprint(fw["sourceRanges"])
				}
			}
			if allow != "[203.0.113.0/24]" {
				t.Fatalf("allow rule's sources %s", allow)
			}
			f.mu.Lock()
			f.dials = nil
			f.mu.Unlock()
			if b := read(t, s, got.Rule); b != "" {
				t.Fatalf("denied connection read %q", b)
			}
			f.mu.Lock()
			if len(f.dials) != 0 {
				t.Errorf("a denied connection reached %v", f.dials)
			}
			f.mu.Unlock()

			// The Service is deleted: everything goes.
			_, left, _ := r.Sync(cl, nodeList, nil, made)
			if len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			for _, rel := range made {
				p := strings.SplitN(rel, "/", 3)
				if _, err := s.Call("GET", p[1], p[2], nil, nil); err == nil {
					t.Errorf("%s is still there", rel)
				}
			}
		})
	}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// healthy is whether the load balancer's getHealth has every node HEALTHY.
func healthy(t *testing.T, s *compute.Server, made []string) bool {
	t.Helper()
	n := 0
	for _, rel := range made {
		p := strings.SplitN(rel, "/", 3)
		var outs []map[string]any
		switch {
		case strings.Contains(rel, "/backendServices/"):
			for _, g := range made {
				if strings.Contains(g, "/networkEndpointGroups/") || strings.Contains(g, "/instanceGroups/") {
					o, err := s.Call("POST", p[1], p[2]+"/getHealth", nil, map[string]any{"group": g})
					if err != nil {
						t.Fatalf("getHealth: %v", err)
					}
					outs = append(outs, o)
				}
			}
		case strings.Contains(rel, "/targetPools/"):
			for _, node := range nodeList {
				o, err := s.Call("POST", p[1], p[2]+"/getHealth", nil, map[string]any{"instance": "projects/proj/zones/" + node.Zone + "/instances/" + node.Name})
				if err != nil {
					t.Fatalf("getHealth: %v", err)
				}
				outs = append(outs, o)
			}
		}
		for _, o := range outs {
			l, _ := o["healthStatus"].([]any)
			for _, e := range l {
				if m, _ := e.(map[string]any); m["healthState"] != "HEALTHY" {
					return false
				}
				n++
			}
		}
	}
	return n == len(nodeList)
}

// counting counts the API's writes.
type counting struct {
	gkelb.API
	writes []string
}

func (c *counting) Call(method, project, path string, query map[string][]string, body map[string]any) (map[string]any, error) {
	if method != "GET" && !strings.HasSuffix(path, "/listNetworkEndpoints") && !strings.HasSuffix(path, "/listInstances") {
		c.writes = append(c.writes, method+" "+path)
	}
	return c.API.Call(method, project, path, query, body)
}

// Services of every mode on one cluster share its health check and its
// rule without changing them back and forth: a second sync writes
// nothing.
func TestSyncOfEveryModeIsSteady(t *testing.T) {
	s, _ := fixture(t)
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	var svcs []gkelb.Service
	for i, sv := range []gkelb.Service{{Name: "ilb", Internal: true}, {Name: "rbs", RBS: true}, {Name: "tp"}, {Name: "local", RBS: true, Local: true, HealthCheckNodePort: 31000}} {
		sv.Namespace, sv.UID = "default", fmt.Sprintf("6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f6%d", i)
		sv.Ports = []gkelb.Port{{Protocol: "TCP", Port: 80 + i, NodePort: 30080 + i}}
		svcs = append(svcs, sv)
	}
	res, made, _ := r.Sync(cluster, nodeList, svcs, nil)
	for k, v := range res {
		if v.Err != nil {
			t.Fatalf("%s: %v", k, v.Err)
		}
	}
	api.writes = nil
	if _, again, _ := r.Sync(cluster, nodeList, svcs, made); strings.Join(again, ",") != strings.Join(made, ",") || len(api.writes) != 0 {
		t.Fatalf("the second sync wrote %v", api.writes)
	}
	// One Service gone: its resources only.
	_, left, _ := r.Sync(cluster, nodeList, svcs[1:], made)
	for _, rel := range left {
		if strings.Contains(rel, "-default-ilb-") {
			t.Errorf("%s kept", rel)
		}
	}
	if !strings.Contains(strings.Join(left, ","), "l4-shared-hc-fw") {
		t.Errorf("the shared health check's rule went with one Service: %v", left)
	}
}
