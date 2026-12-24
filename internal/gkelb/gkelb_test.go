package gkelb_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
// server, a datagram a pod that answers with the client it was given.
type nodes struct {
	mu     sync.Mutex
	pod    string // host:port
	health string
	ports  map[string][]int
	udp    map[string][]int
	dials  []string
	// srcs are the clients the dials and flows were given.
	srcs []netip.AddrPort
}

func (n *nodes) InstanceAddr(context.Context, compute.VMSpec, int) (string, error) {
	return "", errors.New("no VMs")
}
func (n *nodes) Ingress() string        { return "" }
func (n *nodes) LocalAPI(string) string { return "" }
func (n *nodes) GKERulePorts(rule string) ([]int, []int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ports[rule], n.udp[rule]
}
func (n *nodes) GKENodeDial(ctx context.Context, node, rule string, port int, src netip.AddrPort) (net.Conn, error) {
	n.mu.Lock()
	addr := n.health
	if rule != "" {
		addr = n.pod
		n.dials = append(n.dials, node)
		n.srcs = append(n.srcs, src)
	}
	n.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}
func (n *nodes) GKENodeUDP(ctx context.Context, node, rule string, port int, src netip.AddrPort) (compute.DatagramConn, error) {
	n.mu.Lock()
	n.dials = append(n.dials, node)
	n.srcs = append(n.srcs, src)
	n.mu.Unlock()
	return &echoFlow{node: node, port: port, out: make(chan []byte, 8)}, nil
}

// echoFlow is a UDP pod's flow: each datagram answered with the node and
// the port it reached.
type echoFlow struct {
	node string
	port int
	out  chan []byte
}

func (e *echoFlow) Send(b []byte) error {
	e.out <- []byte(fmt.Sprintf("%s udp %d: %s", e.node, e.port, b))
	return nil
}
func (e *echoFlow) Recv() ([]byte, error) {
	b, ok := <-e.out
	if !ok {
		return nil, io.EOF
	}
	return b, nil
}
func (e *echoFlow) Close() error { return nil }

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
	f := &nodes{pod: pod.Addr().String(), health: health.Listener.Addr().String(), ports: map[string][]int{}, udp: map[string][]int{}}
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
	Network: nw, Subnetwork: sub, NodeTag: "gke-c-12345678-node", Subsetting: true, Version: "1.36.4-gke.0"}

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
		// Not fatal: a rule whose ports change closes its listener and
		// reopens it at the same address, so a waitFor retries. No caller
		// expects this text, so one that reads once still fails.
		return "dial: " + err.Error()
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	b, _ := io.ReadAll(c)
	return string(b)
}

func get(t *testing.T, s *compute.Server, rel string) map[string]any {
	t.Helper()
	// A link field read back is a full URL, as Google's are.
	rel = strings.TrimPrefix(rel, "https://www.googleapis.com/compute/v1/")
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
			// An external rule's ephemeral address is its own, of the
			// regional external pool (#2365, round 5).
			if c.internal && !strings.HasPrefix(got.IP, "10.0.0.") || !c.internal && !strings.HasPrefix(got.IP, "203.0.113.") {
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
// nothing but the address manager's hold and release of each L4
// controller's Service's address (#2510: ingress-gce reserves the rule's
// address under the rule's name and releases it on every sync,
// pkg/l4/resources/l4.go and pkg/l4/address/manager.go), and the target
// pool load balancer's (#2516: cloud-provider's ensureStaticIP promotes
// the rule's ephemeral address under the load balancer's name, and the
// sync releases it once the rule holds it).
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
	var holds []string
	for _, k := range []string{"default/ilb", "default/local", "default/rbs", "default/tp"} {
		holds = append(holds, "POST regions/us-central1/addresses", "DELETE regions/us-central1/addresses/"+res[k].Rule[strings.LastIndex(res[k].Rule, "/")+1:])
	}
	api.writes = nil
	if _, again, _ := r.Sync(cluster, nodeList, svcs, made); strings.Join(again, ",") != strings.Join(made, ",") || strings.Join(api.writes, ",") != strings.Join(holds, ",") {
		t.Fatalf("the second sync wrote %v, want %v", api.writes, holds)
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

// Two external Services on one port each get an address of their own
// (#2365, round 5), so each one's allow rule admits its own clients only:
// a range without this machine closes one, and the other stays open.
func TestExternalServicesOnOnePortDoNotShareAnAddress(t *testing.T) {
	s, f := fixture(t)
	r := &gkelb.Reconciler{API: s}
	a := gkelb.Service{Namespace: "default", Name: "a", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f6a",
		Ports: []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}, SourceRanges: []string{"192.0.2.0/24"}}
	b := gkelb.Service{Namespace: "default", Name: "b", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f6b", RBS: true,
		Ports: []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30081}}}
	res, _, _ := r.Sync(cluster, nodeList, []gkelb.Service{a, b}, nil)
	ra, rb := res["default/a"], res["default/b"]
	if ra.Err != nil || rb.Err != nil {
		t.Fatal(ra.Err, rb.Err)
	}
	if ra.IP == rb.IP || !strings.HasPrefix(ra.IP, "203.0.113.") || !strings.HasPrefix(rb.IP, "203.0.113.") {
		t.Fatalf("addresses %s and %s", ra.IP, rb.IP)
	}
	f.mu.Lock()
	f.ports[ra.Rule], f.ports[rb.Rule] = []int{80}, []int{80}
	f.mu.Unlock()
	waitFor(t, "b open", func() bool { return read(t, s, rb.Rule) == "hello from the pod\n" })
	for range 3 {
		if got := read(t, s, ra.Rule); got != "" {
			t.Fatalf("a, closed to this machine, read %q", got)
		}
	}
}

// udpRead sends a datagram to the rule's listener for port and returns
// the answer, "" for none.
func udpRead(t *testing.T, s *compute.Server, rule string, port int) string {
	t.Helper()
	o := get(t, s, rule)
	var addr string
	l, _ := o["cloudburrowAddresses"].([]any)
	for _, e := range l {
		if k, v, ok := strings.Cut(fmt.Sprint(e), "="); ok && k == fmt.Sprint(port) {
			addr = v
		}
	}
	if addr == "" {
		t.Fatalf("no listener of port %d: %v", port, o)
	}
	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, _ := c.Read(buf)
	return string(buf[:n])
}

// A Service of TCP and UDP ports (#2365, round 5) gets one L3_DEFAULT
// forwarding rule for every port over an UNSPECIFIED backend service, an
// allow rule of each protocol's ports, and both protocols carried to the
// nodes; on an older control plane, or with a load balancer that does not
// take mixed protocols, it gets none.
func TestMixedProtocolServices(t *testing.T) {
	for _, c := range []struct {
		name string
		svc  gkelb.Service
	}{{"internal", gkelb.Service{Internal: true}}, {"external", gkelb.Service{RBS: true}}} {
		t.Run(c.name, func(t *testing.T) {
			s, f := fixture(t)
			r := &gkelb.Reconciler{API: s}
			svc := c.svc
			svc.Namespace, svc.Name, svc.UID = "default", "dns", "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f60"
			svc.Ports = []gkelb.Port{{Protocol: "TCP", Port: 53, NodePort: 30053}, {Protocol: "UDP", Port: 53, NodePort: 30053}}
			res, made, _ := r.Sync(cluster, nodeList, []gkelb.Service{svc}, nil)
			got := res["default/dns"]
			if got.Err != nil {
				t.Fatal(got.Err)
			}
			if !strings.Contains(got.Rule, "/forwardingRules/k8s2-l3-") {
				t.Fatalf("rule %s", got.Rule)
			}
			fr := get(t, s, got.Rule)
			if fr["IPProtocol"] != "L3_DEFAULT" || fr["allPorts"] != true {
				t.Fatalf("rule %v", fr)
			}
			if bs := get(t, s, fmt.Sprint(fr["backendService"])); bs["protocol"] != "UNSPECIFIED" {
				t.Fatalf("backend service %v", bs)
			}
			var allowed string
			for _, rel := range made {
				if fw := get(t, s, rel); strings.Contains(rel, "/firewalls/") && fmt.Sprint(fw["destinationRanges"]) == "["+got.IP+"]" && fw["allowed"] != nil {
					allowed = fmt.Sprint(fw["allowed"])
				}
			}
			if allowed != "[map[IPProtocol:tcp ports:[53]] map[IPProtocol:udp ports:[53]]]" {
				t.Fatalf("allow rule's allowed %s", allowed)
			}
			f.mu.Lock()
			f.ports[got.Rule], f.udp[got.Rule] = []int{53}, []int{53}
			f.mu.Unlock()
			// The rule's TCP and UDP listeners for 53 share one host port.
			waitFor(t, "the rule's listeners", func() bool { return get(t, s, got.Rule)["cloudburrowAddress"] != nil })
			waitFor(t, "TCP through the rule", func() bool { return read(t, s, got.Rule) == "hello from the pod\n" })
			waitFor(t, "UDP through the rule", func() bool { return strings.Contains(udpRead(t, s, got.Rule, 53), "udp 53: ping") })
			if l, _ := get(t, s, got.Rule)["cloudburrowAddresses"].([]any); len(l) != 1 {
				t.Errorf("listeners %v", l)
			}
			f.mu.Lock()
			srcs := f.srcs
			f.mu.Unlock()
			for _, a := range srcs {
				if !a.Addr().IsLoopback() {
					t.Errorf("a client of this machine given as %s", a)
				}
			}
		})
	}
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	mixed := []gkelb.Port{{Protocol: "TCP", Port: 53, NodePort: 30053}, {Protocol: "UDP", Port: 53, NodePort: 30053}}
	old := cluster
	old.Version = "1.35.9-gke.0"
	for _, c := range []struct {
		name string
		cl   gkelb.Cluster
		svc  gkelb.Service
		want string
	}{
		{"target pool", cluster, gkelb.Service{}, "backend service based"},
		{"legacy internal", func() gkelb.Cluster { c := cluster; c.Subsetting = false; return c }(), gkelb.Service{Internal: true}, "GKE subsetting"},
		{"internal before 1.36.2", old, gkelb.Service{Internal: true}, "need GKE 1.36.2-gke.1498000"},
		{"external before 1.34.1", func() gkelb.Cluster { c := cluster; c.Version = "1.34.1-gke.2189999"; return c }(), gkelb.Service{RBS: true}, "need GKE 1.36.2-gke.1498000"},
	} {
		svc := c.svc
		svc.Namespace, svc.Name, svc.UID, svc.Ports = "default", "m", "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f61", mixed
		res, made, _ := r.Sync(c.cl, nodeList, []gkelb.Service{svc}, nil)
		if err := res["default/m"].Err; err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		_, _, _ = r.Sync(c.cl, nodeList, nil, made)
	}
}

func TestVersionAtLeast(t *testing.T) {
	for v, want := range map[string]bool{"1.36.4-gke.0": true, "1.36.2-gke.1498000": true, "1.36.2-gke.1497999": false,
		"1.35.9-gke.0": false, "1.37.0-gke.1": true, "2.0.0-gke.0": true, "bad": false} {
		if got := gkelb.VersionAtLeast(v, gkelb.MixedProtocolVersion); got != want {
			t.Errorf("%s: %v", v, got)
		}
	}
}

// An external mixed-protocol Service on 1.34.1-gke.2190000 up to
// 1.36.2-gke.1498000 gets ingress-gce's split form: a TCP and a UDP
// forwarding rule (k8s2-tcp-, k8s2-udp-) of their own ports on one
// address, reserved under aUID and released once both hold it, and the
// tcp- and udp-forwarding-rule annotations; each carries its protocol.
func TestSplitMixedProtocolService(t *testing.T) {
	s, f := fixture(t)
	r := &gkelb.Reconciler{API: s}
	c := cluster
	c.Version = "1.35.9-gke.0"
	svc := gkelb.Service{Namespace: "default", Name: "dns", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f62", RBS: true,
		Ports: []gkelb.Port{{Protocol: "TCP", Port: 53, NodePort: 30053}, {Protocol: "UDP", Port: 53, NodePort: 30053},
			{Protocol: "UDP", Port: 5353, NodePort: 30054}}}
	if !gkelb.SplitMixed(c, svc) || gkelb.SplitMixed(cluster, svc) {
		t.Fatal("SplitMixed")
	}
	res, made, _ := r.Sync(c, nodeList, []gkelb.Service{svc}, nil)
	got := res["default/dns"]
	if got.Err != nil {
		t.Fatal(got.Err)
	}
	if len(got.Rules) != 2 || !strings.Contains(got.Rules[0], "/forwardingRules/k8s2-tcp-") || !strings.Contains(got.Rules[1], "/forwardingRules/k8s2-udp-") {
		t.Fatalf("rules %v", got.Rules)
	}
	if fmt.Sprint(gkelb.ForwardingRulesOf(c, svc)) != fmt.Sprint(got.Rules) {
		t.Fatalf("ForwardingRulesOf %v", gkelb.ForwardingRulesOf(c, svc))
	}
	tcp, udp := get(t, s, got.Rules[0]), get(t, s, got.Rules[1])
	if tcp["IPProtocol"] != "TCP" || fmt.Sprint(tcp["ports"]) != "[53]" || udp["IPProtocol"] != "UDP" || fmt.Sprint(udp["ports"]) != "[53 5353]" {
		t.Fatalf("rules %v %v", tcp, udp)
	}
	if tcp["IPAddress"] != got.IP || udp["IPAddress"] != got.IP || !strings.HasPrefix(got.IP, "203.0.113.") {
		t.Fatalf("addresses %v %v %s", tcp["IPAddress"], udp["IPAddress"], got.IP)
	}
	if !strings.Contains(fmt.Sprint(tcp["description"]), `"networking.gke.io/service-ip":"`+got.IP+`"`) {
		t.Errorf("description %v", tcp["description"])
	}
	// The reservation is released: the rules keep the address.
	if _, err := s.Call("GET", "proj", "regions/us-central1/addresses/"+gkelb.LegacyName(svc.UID), nil, nil); err == nil {
		t.Error("the reservation is still there")
	}
	a := got.Annotations
	if a["service.kubernetes.io/tcp-forwarding-rule"] != got.Rules[0][strings.LastIndex(got.Rules[0], "/")+1:] ||
		a["service.kubernetes.io/udp-forwarding-rule"] != got.Rules[1][strings.LastIndex(got.Rules[1], "/")+1:] ||
		a["service.kubernetes.io/l3-forwarding-rule"] != "" || a["service.kubernetes.io/firewall-rule-deny"] == "" {
		t.Fatalf("annotations %v", a)
	}
	// Again: nothing changes, the address is kept.
	res2, made2, _ := r.Sync(c, nodeList, []gkelb.Service{svc}, made)
	// The released reservation, kept in made the first time, is no more.
	if res2["default/dns"].Err != nil || res2["default/dns"].IP != got.IP ||
		names(made2) != strings.Replace(names(made), gkelb.LegacyName(svc.UID)+"(addresses) ", "", 1) {
		t.Fatalf("second sync %v %v", res2["default/dns"], names(made2))
	}
	f.mu.Lock()
	f.ports[got.Rules[0]], f.udp[got.Rules[1]] = []int{53}, []int{53, 5353}
	f.mu.Unlock()
	waitFor(t, "TCP through the TCP rule", func() bool { return read(t, s, got.Rules[0]) == "hello from the pod\n" })
	waitFor(t, "UDP through the UDP rule", func() bool { return strings.Contains(udpRead(t, s, got.Rules[1], 5353), "udp 5353: ping") })
	// Upgraded to 1.36.2: one L3_DEFAULT rule replaces them.
	res3, made3, _ := r.Sync(cluster, nodeList, []gkelb.Service{svc}, made2)
	if g := res3["default/dns"]; g.Err != nil || len(g.Rules) != 1 || !strings.Contains(g.Rule, "/forwardingRules/k8s2-l3-") ||
		g.Annotations["service.kubernetes.io/l3-forwarding-rule"] == "" || g.Annotations["service.kubernetes.io/tcp-forwarding-rule"] != "" {
		t.Fatalf("upgraded %+v", g)
	}
	for _, rel := range got.Rules {
		if _, err := s.Call("GET", "proj", strings.SplitN(rel, "/", 3)[2], nil, nil); err == nil {
			t.Errorf("%s is still there", rel)
		}
	}
	if _, left, _ := r.Sync(cluster, nodeList, nil, made3); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// GKE subsetting's internal Service gets ingress-gce's annotations, its
// deny rule's not among them; a legacy one gets none.
func TestResourceAnnotations(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	ilb := gkelb.Service{Namespace: "default", Name: "web", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f63", Internal: true,
		Ports: []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}}
	tp := gkelb.Service{Namespace: "default", Name: "tp", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f64",
		Ports: []gkelb.Port{{Protocol: "UDP", Port: 80, NodePort: 30081}}}
	res, made, _ := r.Sync(cluster, nodeList, []gkelb.Service{ilb, tp}, nil)
	n := gkelb.NewL4Namer(cluster.KubeSystemUID)
	want := map[string]string{
		"service.kubernetes.io/backend-service":      n.Backend("default", "web"),
		"service.kubernetes.io/firewall-rule":        n.Backend("default", "web"),
		"service.kubernetes.io/healthcheck":          n.HealthCheck("default", "web", true),
		"service.kubernetes.io/firewall-rule-for-hc": n.HealthCheckFirewall("default", "web", true),
		"service.kubernetes.io/tcp-forwarding-rule":  n.ForwardingRule("default", "web", "TCP"),
	}
	if g := res["default/web"]; g.Err != nil || fmt.Sprint(g.Annotations) != fmt.Sprint(want) {
		t.Fatalf("internal %v\nwant %v", g.Annotations, want)
	}
	if g := res["default/tp"]; g.Err != nil || g.Annotations != nil {
		t.Fatalf("target pool %+v", g)
	}
	for k := range want {
		found := false
		for _, a := range gkelb.ResourceAnnotations {
			found = found || a == k
		}
		if !found {
			t.Errorf("%s not in ResourceAnnotations", k)
		}
	}
	_, _, _ = r.Sync(cluster, nodeList, nil, made)
}
