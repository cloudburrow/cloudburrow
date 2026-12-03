package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Kubernetes Engine's LoadBalancer Services (#2350, round 7). On GKE
// before 1.37, a LoadBalancer Service with no load balancer class and no
// internal or l4-rbs annotation gets "a target pool-based external
// passthrough Network Load Balancer ... whose target pool contains all
// nodes of the cluster" (re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/service-load-balancer);
// CloudBurrow's clusters run 1.36. So for each such Service of a running
// cluster this controller keeps, in the cluster's project and region:
//
//   - a target pool of the cluster's node instances (Compute Engine's
//     instances of its nodes on its network, #2365);
//   - an EXTERNAL forwarding rule of the Service's TCP ports to it, at
//     spec.loadBalancerIP when that is a reserved address, else an
//     ephemeral one (127.0.0.1 here, as every ephemeral external address);
//   - a firewall rule k8s-fw-NAME allowing the ports from
//     spec.loadBalancerSourceRanges (0.0.0.0/0 by default) to the nodes;
//
// all named a + the Service's UID without hyphens, at most 32 characters,
// with the description {"kubernetes.io/service-name":"NAMESPACE/NAME"}
// (UNVERIFIED, re-read 2026-12-02: the page gives neither the names nor
// the description). The Service's status.loadBalancer.ingress is the
// rule's address. Traffic reaches the rule's listener (its
// cloudburrowAddresses) and goes to a node of the pool, which here is a
// tunnel to the Service's port in the cluster (the node's kube-proxy's
// job on Google). Resources are removed when the Service, its type or the
// cluster goes.

// gkeLBEntry is one Service's load balancer.
type gkeLBEntry struct {
	Cluster   string `json:"cluster"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Project   string `json:"project"`
	Region    string `json:"region"`
	// LB is the forwarding rule's, target pool's and (k8s-fw-) firewall
	// rule's name.
	LB string `json:"lb"`
}

func (e gkeLBEntry) pool() string {
	return "projects/" + e.Project + "/regions/" + e.Region + "/targetPools/" + e.LB
}

// gkeLB is the controller.
type gkeLB struct {
	cfg      config.Config
	compute  *compute.Server
	clusters *cluster.GKE
	state    string

	mu sync.Mutex
	// owned are the Services' load balancers, by target pool.
	owned   map[string]gkeLBEntry
	tunnels map[string]*netfwd.Forwarder
}

// gkeLBs is the controller, once Cloud DNS has started (computeLB reads it).
var gkeLBs atomic.Pointer[gkeLB]

func newGKELB(cfg config.Config, api *compute.Server, clusters *cluster.GKE) *gkeLB {
	l := &gkeLB{cfg: cfg, compute: api, clusters: clusters, owned: map[string]gkeLBEntry{}, tunnels: map[string]*netfwd.Forwarder{}}
	if cfg.Mode == config.ModePersistent {
		l.state = filepath.Join(gkeDir(cfg), "loadbalancers.json")
		if b, err := os.ReadFile(l.state); err == nil {
			_ = json.Unmarshal(b, &l.owned)
		}
	}
	return l
}

func (l *gkeLB) saveLocked() {
	if l.state == "" {
		return
	}
	b, _ := json.MarshalIndent(l.owned, "", "  ")
	_ = os.MkdirAll(filepath.Dir(l.state), 0o700)
	_ = os.WriteFile(l.state, b, 0o600)
}

// gkeLBName is a Service's load balancer name: a + its UID without
// hyphens, at most 32 characters.
func gkeLBName(uid string) string {
	n := "a" + strings.ReplaceAll(uid, "-", "")
	if len(n) > 32 {
		n = n[:32]
	}
	return n
}

// gkeLBWanted is whether a Service gets a target pool-based load
// balancer: type LoadBalancer, no load balancer class but the legacy
// one, not internal, not backend service-based.
func gkeLBWanted(sv k8sService) bool {
	if sv.Spec.Type != "LoadBalancer" || sv.Metadata.UID == "" {
		return false
	}
	if c := sv.Spec.LoadBalancerClass; c != "" && c != "networking.gke.io/l4-regional-external-legacy" {
		return false
	}
	a := sv.Metadata.Annotations
	if strings.EqualFold(a["networking.gke.io/load-balancer-type"], "Internal") || a["cloud.google.com/l4-rbs"] == "enabled" {
		return false
	}
	return len(gkeLBPorts(sv)) > 0
}

// gkeLBPorts are a Service's TCP ports, sorted.
func gkeLBPorts(sv k8sService) []int {
	var out []int
	for _, p := range sv.Spec.Ports {
		if (p.Protocol == "" || p.Protocol == "TCP") && p.Port > 0 {
			out = append(out, int(p.Port))
		}
	}
	sort.Ints(out)
	return out
}

func computeStatus(err error) int {
	if e, ok := err.(interface{ Status() (int, string) }); ok {
		c, _ := e.Status()
		return c
	}
	return 0
}

// sync keeps the running clusters' load balancers: svcs are each running
// cluster's Services, by cluster; known are every cluster's name, whose
// entries are kept while it is not running.
func (l *gkeLB) sync(ctx context.Context, svcs map[string][]k8sService, clusters map[string]gke.DNSCluster) []string {
	var problems []string
	seen := map[string]bool{}
	for name, list := range svcs {
		cl := clusters[name]
		for _, sv := range list {
			if !gkeLBWanted(sv) {
				continue
			}
			e, err := l.ensure(ctx, cl, sv)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: Service %s/%s's load balancer: %v", name, sv.Metadata.Namespace, sv.Metadata.Name, err))
			}
			if e.LB != "" {
				seen[e.pool()] = true
			}
		}
	}
	l.mu.Lock()
	var gone []gkeLBEntry
	for pool, e := range l.owned {
		_, running := svcs[e.Cluster]
		_, exists := clusters[e.Cluster]
		if seen[pool] || (exists && !running) {
			continue
		}
		gone = append(gone, e)
	}
	l.mu.Unlock()
	for _, e := range gone {
		if err := l.remove(e); err != nil {
			problems = append(problems, fmt.Sprintf("remove load balancer %s: %v", e.LB, err))
		}
	}
	return problems
}

// ensure makes or updates one Service's load balancer and its status.
func (l *gkeLB) ensure(ctx context.Context, cl gke.DNSCluster, sv k8sService) (gkeLBEntry, error) {
	p := strings.Split(cl.Name, "/")
	if len(p) < 6 {
		return gkeLBEntry{}, fmt.Errorf("bad cluster name %q", cl.Name)
	}
	e := gkeLBEntry{Cluster: cl.Name, Kind: cl.Kind, Namespace: sv.Metadata.Namespace, Name: sv.Metadata.Name,
		Project: cl.Project, Region: dnsRegionOf(p[3]), LB: gkeLBName(sv.Metadata.UID)}
	l.mu.Lock()
	l.owned[e.pool()] = e
	l.saveLocked()
	l.mu.Unlock()
	desc, _ := json.Marshal(map[string]string{"kubernetes.io/service-name": e.Namespace + "/" + e.Name})
	region := "regions/" + e.Region
	insts, tags := l.compute.GKENodeInstances(cl.Name)
	var inRegion []string
	for _, in := range insts {
		if z := strings.Split(in, "/"); len(z) == 6 && dnsRegionOf(z[3]) == e.Region {
			inRegion = append(inRegion, in)
		}
	}
	affinity := "NONE"
	if sv.Spec.SessionAffinity == "ClientIP" {
		affinity = "CLIENT_IP"
	}
	pool, err := l.compute.Call(http.MethodGet, e.Project, region+"/targetPools/"+e.LB, nil, nil)
	switch {
	case computeStatus(err) == http.StatusNotFound:
		body := map[string]any{"name": e.LB, "description": string(desc), "sessionAffinity": affinity}
		if len(inRegion) > 0 {
			body["instances"] = toAnySlice(inRegion)
		}
		if _, err := l.compute.Call(http.MethodPost, e.Project, region+"/targetPools", nil, body); err != nil {
			return e, fmt.Errorf("target pool: %w", err)
		}
	case err != nil:
		return e, err
	default:
		// The pool holds the cluster's nodes as they are now.
		have := map[string]bool{}
		for _, v := range anyStrings(asAnySlice(pool["instances"])) {
			have[compute.Rel(v, e.Project)] = true
		}
		var add, del []any
		want := map[string]bool{}
		for _, in := range inRegion {
			want[in] = true
			if !have[in] {
				add = append(add, map[string]any{"instance": in})
			}
		}
		for in := range have {
			if !want[in] {
				del = append(del, map[string]any{"instance": in})
			}
		}
		if len(add) > 0 {
			if _, err := l.compute.Call(http.MethodPost, e.Project, region+"/targetPools/"+e.LB+"/addInstance", nil, map[string]any{"instances": add}); err != nil {
				return e, fmt.Errorf("target pool's nodes: %w", err)
			}
		}
		if len(del) > 0 {
			if _, err := l.compute.Call(http.MethodPost, e.Project, region+"/targetPools/"+e.LB+"/removeInstance", nil, map[string]any{"instances": del}); err != nil {
				return e, fmt.Errorf("target pool's nodes: %w", err)
			}
		}
	}
	ports := gkeLBPorts(sv)
	rule, err := l.compute.Call(http.MethodGet, e.Project, region+"/forwardingRules/"+e.LB, nil, nil)
	if computeStatus(err) == http.StatusNotFound {
		body := map[string]any{"name": e.LB, "description": string(desc), "IPProtocol": "TCP", "loadBalancingScheme": "EXTERNAL",
			"portRange": strconv.Itoa(ports[0]) + "-" + strconv.Itoa(ports[len(ports)-1]), "target": e.pool(), "networkTier": "PREMIUM"}
		if ip := sv.Spec.LoadBalancerIP; ip != "" {
			body["IPAddress"] = ip
		}
		rule, err = l.compute.Call(http.MethodPost, e.Project, region+"/forwardingRules", nil, body)
		if err == nil {
			rule, err = l.compute.Call(http.MethodGet, e.Project, region+"/forwardingRules/"+e.LB, nil, nil)
		}
	}
	if err != nil {
		return e, fmt.Errorf("forwarding rule: %w", err)
	}
	if cl.Network != "" {
		fw := "k8s-fw-" + e.LB
		if _, err := l.compute.Call(http.MethodGet, e.Project, "global/firewalls/"+fw, nil, nil); computeStatus(err) == http.StatusNotFound {
			src := sv.Spec.LoadBalancerSourceRanges
			if len(src) == 0 {
				src = []string{"0.0.0.0/0"}
			}
			var pp []any
			for _, x := range ports {
				pp = append(pp, strconv.Itoa(x))
			}
			body := map[string]any{"name": fw, "description": string(desc), "network": cl.Network, "direction": "INGRESS",
				"sourceRanges": toAnySlice(src), "allowed": []any{map[string]any{"IPProtocol": "tcp", "ports": pp}}}
			if t := gkeNodeTag(tags); t != "" {
				body["targetTags"] = []any{t}
			}
			if _, err := l.compute.Call(http.MethodPost, cl.Project, "global/firewalls", nil, body); err != nil {
				return e, fmt.Errorf("firewall rule: %w", err)
			}
		}
	}
	ip, _ := rule["IPAddress"].(string)
	if ip != "" && (len(sv.Status.LoadBalancer.Ingress) != 1 || sv.Status.LoadBalancer.Ingress[0].IP != ip) {
		patch, _ := json.Marshal(map[string]any{"status": map[string]any{"loadBalancer": map[string]any{
			"ingress": []any{map[string]any{"ip": ip, "ipMode": "VIP"}}}}})
		if err := l.clusters.PatchServiceStatus(ctx, cl.Kind, e.Namespace, e.Name, string(patch)); err != nil {
			return e, fmt.Errorf("the Service's status: %w", err)
		}
	}
	return e, nil
}

// gkeNodeTag is GKE's node tag of tags (gke-CLUSTER-HASH-node), else the
// first.
func gkeNodeTag(tags []string) string {
	for _, t := range tags {
		if strings.HasPrefix(t, "gke-") && strings.HasSuffix(t, "-node") {
			return t
		}
	}
	if len(tags) > 0 {
		return tags[0]
	}
	return ""
}

// remove deletes a load balancer's resources and tunnels.
func (l *gkeLB) remove(e gkeLBEntry) error {
	region := "regions/" + e.Region
	for _, path := range []string{region + "/forwardingRules/" + e.LB, region + "/targetPools/" + e.LB, "global/firewalls/k8s-fw-" + e.LB} {
		if _, err := l.compute.Call(http.MethodDelete, e.Project, path, nil, nil); err != nil && computeStatus(err) != http.StatusNotFound {
			return err
		}
	}
	l.mu.Lock()
	delete(l.owned, e.pool())
	l.saveLocked()
	var fs []*netfwd.Forwarder
	prefix := e.pool() + "|"
	for k, f := range l.tunnels {
		if strings.HasPrefix(k, prefix) {
			fs = append(fs, f)
			delete(l.tunnels, k)
		}
	}
	l.mu.Unlock()
	for _, f := range fs {
		_ = f.Stop(context.Background())
	}
	return nil
}

// GKENodeAddr is a host address reaching the Service of the load
// balancer whose target pool is group, at port: a tunnel to the Service's
// port in its cluster, started on first use. Until it is up an error is
// answered, so the connection goes to another node or fails, rather than
// waiting.
func (l *gkeLB) GKENodeAddr(_ context.Context, _, group string, port int) (string, error) {
	l.mu.Lock()
	e, ok := l.owned[group]
	if !ok {
		l.mu.Unlock()
		return "", fmt.Errorf("target pool %s is no Kubernetes Engine Service's", group)
	}
	key := group + "|" + strconv.Itoa(port)
	f := l.tunnels[key]
	if f == nil {
		kubeconfig := filepath.Join(gkeDir(l.cfg), e.Kind, "kubeconfig")
		f = netfwd.New(netfwd.Target{Name: e.Name, Namespace: e.Namespace, ServicePort: port, Label: "gkelb-" + e.LB + "-" + strconv.Itoa(port)},
			kubeconfig, l.cfg.BindAddress)
		l.tunnels[key] = f
		go func() {
			if err := f.Start(context.Background()); err != nil {
				l.mu.Lock()
				if l.tunnels[key] == f {
					delete(l.tunnels, key)
				}
				l.mu.Unlock()
			}
		}()
	}
	l.mu.Unlock()
	if a := f.HostAddr(); a != "" && f.Running() {
		if h, p, err := net.SplitHostPort(a); err == nil && net.ParseIP(h) != nil && net.ParseIP(h).IsUnspecified() {
			a = net.JoinHostPort("127.0.0.1", p)
		}
		return a, nil
	}
	return "", fmt.Errorf("the tunnel to Service %s/%s's port %d is not up yet", e.Namespace, e.Name, port)
}

// stop ends the tunnels.
func (l *gkeLB) stop() {
	l.mu.Lock()
	fs := make([]*netfwd.Forwarder, 0, len(l.tunnels))
	for k, f := range l.tunnels {
		fs = append(fs, f)
		delete(l.tunnels, k)
	}
	l.mu.Unlock()
	for _, f := range fs {
		_ = f.Stop(context.Background())
	}
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func asAnySlice(v any) []any {
	l, _ := v.([]any)
	return l
}
