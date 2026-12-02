package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Kubernetes Engine's LoadBalancer Services (#2365, round 4). GKE's load
// balancer controllers give each a passthrough Network Load Balancer in
// Compute Engine, and so does the loop below, with each sync of the nodes
// (computegkenodes.go): for each cluster on a VPC network it reads the
// Services of type LoadBalancer and has internal/gkelb make, change and
// delete their Compute Engine resources through the instance's compute
// API, with GKE's names; it puts the load balancer's address in the
// Service's status and GKE's finalizer on the Service while the load
// balancer exists, and removes the finalizer once it is gone.
//
// The load balancers' data path (internal/service/compute's lbplane.go)
// sends a Service's connection to a node: gkeLBRoutes, which this loop
// keeps, is the Service's node port for each of the forwarding rule's
// ports, and GKENodeDial connects, inside the node's container, to the
// node's own address on that node port, where kube-proxy takes it to a
// serving pod, as on Google it takes a packet sent to the load balancer's
// address. A health check's probe connects to the node's address on the
// probed port: kube-proxy's health server (10256) for a Cluster Service,
// the Service's healthCheckNodePort for a Local one.

// gkeLBRoutes are the Services' node ports and the nodes' addresses.
type gkeLBRoutes struct {
	mu sync.Mutex
	// byCluster are each cluster's rules: the ports each forwarding rule
	// takes and each port's node port.
	byCluster map[string]map[string]map[int]int
	// underlay is each node's address on Docker's network.
	underlay map[string]string
}

func newGKELBRoutes() *gkeLBRoutes {
	return &gkeLBRoutes{byCluster: map[string]map[string]map[int]int{}, underlay: map[string]string{}}
}

func (r *gkeLBRoutes) rule(rule string) map[int]int {
	for _, rules := range r.byCluster {
		if m, ok := rules[rule]; ok {
			return m
		}
	}
	return nil
}

// GKERulePorts are a Service's forwarding rule's ports.
func (r *gkeLBRoutes) GKERulePorts(rule string) []int {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.rule(rule)
	if m == nil {
		return nil
	}
	out := make([]int, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// target is where in node a connection to rule's port goes: the node's
// address and the Service's node port, or port itself for a probe (rule
// "").
func (r *gkeLBRoutes) target(node, rule string, port int) (string, int, error) {
	if r == nil {
		return "", 0, errors.New("no Kubernetes Engine nodes")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ip := r.underlay[node]
	if ip == "" {
		return "", 0, fmt.Errorf("node %s has no address", node)
	}
	if rule == "" {
		return ip, port, nil
	}
	np := r.rule(rule)[port]
	if np == 0 {
		return "", 0, fmt.Errorf("no node port of %s's port %d", rule, port)
	}
	return ip, np, nil
}

// gkeNodeRelayScript is tcpRelayScript that answers "+" once connected, so
// a node that does not take the connection is an error of the dial, and
// the load balancer tries another.
var gkeNodeRelayScript = strings.Replace(tcpRelayScript, `or die "connect: $!";`, `or exit 1; syswrite(STDOUT,"+");`, 1)

// GKERulePorts implements compute.LBGKENodes.
func (l *computeLB) GKERulePorts(rule string) []int { return l.gke.GKERulePorts(rule) }

// GKENodeDial implements compute.LBGKENodes: a connection, through docker
// exec into the node's container, to the node's address on the Service's
// node port.
func (l *computeLB) GKENodeDial(ctx context.Context, node, rule string, port int) (net.Conn, error) {
	ip, p, err := l.gke.target(node, rule, port)
	if err != nil {
		return nil, err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	bg, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(bg, "docker", "exec", "-i", node, "perl", "-e", gkeNodeRelayScript, ip, strconv.Itoa(p))
	cmd.Stdin, cmd.Stdout = inR, outW
	if err := cmd.Start(); err != nil {
		cancel()
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	inR.Close()
	outW.Close()
	go func() { _ = cmd.Wait() }()
	c := &gkeNodeConn{execConn: &execConn{in: inW, out: outR, cancel: cancel, remote: net.JoinHostPort(ip, strconv.Itoa(p))}, out: outR}
	// The relay's "+": connected.
	ack := make(chan error, 1)
	go func() {
		b := make([]byte, 1)
		_, err := outR.Read(b)
		if err == nil && b[0] != '+' {
			err = errors.New("unexpected relay answer")
		}
		ack <- err
	}()
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case err = <-ack:
	case <-ctx.Done():
		err = ctx.Err()
	case <-t.C:
		err = errors.New("timed out")
	}
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("node %s, %s:%d: %w", node, ip, p, err)
	}
	return c, nil
}

// gkeNodeConn is an execConn whose writing side closes on its own (the
// relay then half-closes the socket), and whose Close closes its reading
// side too.
type gkeNodeConn struct {
	*execConn
	out *os.File
}

func (c *gkeNodeConn) CloseWrite() error { return c.in.Close() }

func (c *gkeNodeConn) Close() error {
	err := c.execConn.Close()
	_ = c.out.Close()
	return err
}

// gkeServiceLBs is the loop's state.
type gkeServiceLBs struct {
	svc    *computeService
	routes *gkeLBRoutes
	// file keeps made, so a restarted instance deletes what it made for
	// a cluster deleted meanwhile.
	file string
	// made are the relative names of each cluster's load balancers'
	// resources.
	made map[string][]string
	// uids are each kind cluster's kube-system UID.
	uids map[string]string
	// errs are the last error each Service's load balancer met, logged
	// once.
	errs map[string]string
}

func newGKEServiceLBs(svc *computeService, routes *gkeLBRoutes, file string) *gkeServiceLBs {
	l := &gkeServiceLBs{svc: svc, routes: routes, file: file, made: map[string][]string{}, uids: map[string]string{}, errs: map[string]string{}}
	if file != "" {
		if b, err := os.ReadFile(file); err == nil {
			_ = json.Unmarshal(b, &l.made)
		}
	}
	return l
}

func (l *gkeServiceLBs) save() {
	if l.file == "" {
		return
	}
	b, _ := json.MarshalIndent(l.made, "", "  ")
	tmp := l.file + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, l.file)
	}
}

// k8sService is what the loop reads of a Service.
type k8sService struct {
	Metadata struct {
		Name, Namespace, UID string
		Annotations          map[string]string
		Finalizers           []string
		DeletionTimestamp    string
	}
	Spec struct {
		Type                     string
		LoadBalancerClass        *string
		LoadBalancerIP           string
		LoadBalancerSourceRanges []string
		ExternalTrafficPolicy    string
		HealthCheckNodePort      int
		SessionAffinity          string
		Ports                    []struct {
			Protocol       string
			Port, NodePort int
		}
	}
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP     string
				IPMode string
			}
		}
	}
}

func (k k8sService) key() string { return k.Metadata.Namespace + "/" + k.Metadata.Name }

// wanted is whether GKE gives the Service a load balancer: of type
// LoadBalancer, of no other loadBalancerClass, not being deleted.
func (k k8sService) wanted() bool {
	return k.Spec.Type == "LoadBalancer" && k.Spec.LoadBalancerClass == nil && k.Metadata.DeletionTimestamp == ""
}

// lbServiceOf is k's load balancer's Service.
func lbServiceOf(k k8sService) gkelb.Service {
	a := k.Metadata.Annotations
	s := gkelb.Service{Namespace: k.Metadata.Namespace, Name: k.Metadata.Name, UID: k.Metadata.UID,
		Internal: strings.EqualFold(a["networking.gke.io/load-balancer-type"], "Internal") ||
			strings.EqualFold(a["cloud.google.com/load-balancer-type"], "Internal"),
		RBS:                 a["cloud.google.com/l4-rbs"] == "enabled",
		Local:               k.Spec.ExternalTrafficPolicy == "Local",
		HealthCheckNodePort: k.Spec.HealthCheckNodePort,
		SourceRanges:        k.Spec.LoadBalancerSourceRanges,
		IP:                  k.Spec.LoadBalancerIP,
		ClientIP:            k.Spec.SessionAffinity == "ClientIP",
		GlobalAccess:        a["networking.gke.io/internal-load-balancer-allow-global-access"] == "true",
		Subnet:              a["networking.gke.io/internal-load-balancer-subnet"],
	}
	if len(s.SourceRanges) == 0 && a["service.beta.kubernetes.io/load-balancer-source-ranges"] != "" {
		// Kubernetes' older form, which the controllers read when the
		// field is empty.
		for _, r := range strings.Split(a["service.beta.kubernetes.io/load-balancer-source-ranges"], ",") {
			if r = strings.TrimSpace(r); r != "" {
				s.SourceRanges = append(s.SourceRanges, r)
			}
		}
	}
	for _, p := range k.Spec.Ports {
		s.Ports = append(s.Ports, gkelb.Port{Protocol: p.Protocol, Port: p.Port, NodePort: p.NodePort})
	}
	return s
}

// finalizersPatch is a merge patch setting k's finalizers to its own less
// GKE's load balancer ones, and add when it is not "".
func finalizersPatch(k k8sService, add string) (string, bool) {
	var out []string
	changed := false
	for _, f := range k.Metadata.Finalizers {
		ours := false
		for _, g := range gkelb.Finalizers {
			ours = ours || f == g
		}
		if ours && f != add {
			changed = true
			continue
		}
		if f == add {
			add = ""
		}
		out = append(out, f)
	}
	if add != "" {
		out = append(out, add)
		changed = true
	}
	if out == nil {
		out = []string{}
	}
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"finalizers": out}})
	return string(b), changed
}

// statusPatch is the status that shows the load balancer's address: Proxy
// for 127.0.0.1, an external load balancer's ephemeral address on this
// machine, which the nodes must not take as their own.
func statusPatch(k k8sService, ip string) (string, bool) {
	mode := "VIP"
	if ip == "127.0.0.1" {
		mode = "Proxy"
	}
	in := k.Status.LoadBalancer.Ingress
	if len(in) == 1 && in[0].IP == ip && in[0].IPMode == mode {
		return "", false
	}
	b, _ := json.Marshal(map[string]any{"status": map[string]any{"loadBalancer": map[string]any{
		"ingress": []any{map[string]any{"ip": ip, "ipMode": mode}}}}})
	return string(b), true
}

// sync keeps the load balancers of the clusters nns, whose nodes the
// compute API took are states.
func (l *gkeServiceLBs) sync(ctx context.Context, nns []gke.NodeNetwork, states []compute.GKENodeState) {
	api := l.svc.API()
	g := l.svc.gke
	if api == nil || g == nil || g.kind == nil {
		return
	}
	l.routes.mu.Lock()
	for _, st := range states {
		l.routes.underlay[st.Name] = st.Underlay
	}
	l.routes.mu.Unlock()
	r := &gkelb.Reconciler{API: api}
	changed := false
	seen := map[string]bool{}
	for _, nn := range nns {
		seen[nn.Cluster] = true
		before := strings.Join(l.made[nn.Cluster], ",")
		l.syncCluster(ctx, r, nn, states)
		changed = changed || before != strings.Join(l.made[nn.Cluster], ",")
	}
	// A deleted cluster's load balancers go with it.
	for c, made := range l.made {
		if seen[c] {
			continue
		}
		_, left, _ := r.Sync(gkelb.Cluster{}, nil, nil, made)
		if len(left) == 0 {
			delete(l.made, c)
		} else {
			l.made[c] = left
		}
		l.routes.mu.Lock()
		delete(l.routes.byCluster, c)
		l.routes.mu.Unlock()
		changed = true
	}
	if changed {
		l.save()
	}
}

func (l *gkeServiceLBs) logf(key, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if l.errs[key] == msg {
		return
	}
	l.errs[key] = msg
	fmt.Println("cloudburrow: Kubernetes Engine load balancer", key+":", msg)
}

func (l *gkeServiceLBs) syncCluster(ctx context.Context, r *gkelb.Reconciler, nn gke.NodeNetwork, states []compute.GKENodeState) {
	kind := l.svc.gke.kind
	uid := l.uids[nn.Kind]
	if uid == "" {
		u, err := kind.KubeSystemUID(ctx, nn.Kind)
		if err != nil {
			return // the cluster's API is not up: its load balancers stay
		}
		uid, l.uids[nn.Kind] = u, u
	}
	raw, err := kind.Get(ctx, nn.Kind, "/api/v1/services")
	if err != nil {
		return
	}
	var list struct{ Items []k8sService }
	if err := json.Unmarshal(raw, &list); err != nil {
		return
	}
	c := gkelb.Cluster{Project: nn.Project, Region: nn.Region, ClusterID: nn.ClusterID, KubeSystemUID: uid,
		Network: nn.Network, Subnetwork: nn.Subnetwork, NodeTag: nn.NodeTag, Subsetting: nn.L4Subsetting}
	var nodes []gkelb.Node
	for _, st := range states {
		if st.Cluster == nn.Cluster {
			nodes = append(nodes, gkelb.Node{Name: st.Name, Zone: st.Zone})
		}
	}
	var svcs []gkelb.Service
	byKey := map[string]k8sService{}
	rules := map[string]map[int]int{}
	for _, k := range list.Items {
		byKey[k.key()] = k
		if !k.wanted() {
			continue
		}
		s := lbServiceOf(k)
		// The finalizer first, so the Service is not deleted before its
		// load balancer is.
		if p, ok := finalizersPatch(k, gkelb.Finalizer(gkelb.ModeOf(c, s))); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, false, p); err != nil {
				l.logf(nn.Cluster+"/"+k.key(), "cannot set the finalizer: %v", err)
				continue
			}
		}
		svcs = append(svcs, s)
		m := map[int]int{}
		for _, p := range s.Ports {
			if p.NodePort > 0 {
				m[p.Port] = p.NodePort
			}
		}
		rules[gkelb.ForwardingRuleOf(c, s)] = m
	}
	l.routes.mu.Lock()
	l.routes.byCluster[nn.Cluster] = rules
	l.routes.mu.Unlock()
	results, holding, left := r.Sync(c, nodes, svcs, l.made[nn.Cluster])
	if len(holding) == 0 {
		delete(l.made, nn.Cluster)
	} else {
		l.made[nn.Cluster] = holding
	}
	for key, res := range results {
		k := byKey[key]
		if res.Err != nil {
			l.logf(nn.Cluster+"/"+key, "%v", res.Err)
			continue
		}
		delete(l.errs, nn.Cluster+"/"+key)
		if p, ok := statusPatch(k, res.IP); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, true, p); err != nil {
				l.logf(nn.Cluster+"/"+key, "cannot set the status: %v", err)
			}
		}
	}
	if len(left) > 0 {
		return // a Service's resources are not all gone: its finalizer stays
	}
	for _, k := range list.Items {
		if k.wanted() {
			continue
		}
		if p, ok := finalizersPatch(k, ""); ok {
			if err := kind.PatchService(ctx, nn.Kind, k.Metadata.Namespace, k.Metadata.Name, false, p); err != nil {
				l.logf(nn.Cluster+"/"+k.key(), "cannot remove the finalizer: %v", err)
			}
		}
	}
}
