package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Cloud DNS for GKE's data plane on a cluster's nodes (#2350, round 7).
// On Google a cluster that uses Cloud DNS has no kube-dns: its pods'
// resolv.conf names the node's metadata server, "169.254.169.254 as the
// nameserver", "the metadata server where the Cloud DNS data plane listens
// for requests", or with Autopilot's NodeLocal DNSCache "169.254.20.10",
// and "The metadata server runs locally on the node, sending cache misses
// to Cloud DNS" (re-read 2026-12-02:
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/cloud-dns,
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-cloud-dns).
//
// Here each node of such a cluster gets:
//
//   - the address on its loopback interface;
//   - the kubelet's clusterDNS set to it, its clusterDomain to the
//     cluster's (VPC scope's custom domain), and its resolvConf to a file
//     of the node's own search path, ZONE.c.PROJECT.internal
//     c.PROJECT.internal google.internal, as a Compute Engine VM's;
//   - a DNS server on the address (a DaemonSet of the cluster's own
//     CoreDNS image on the host network, kube-system/cloud-dns-node),
//     forwarding every query to CloudBurrow's Cloud DNS server marked with
//     the cluster (the EDNS local option) and the asking pod (EDNS Client
//     Subnet), whose node's zone decides the zonal resources it sees;
//     a name Cloud DNS does not answer goes to the node's own resolver.
//
// The kubelet-config ConfigMap carries the same settings, so a node that
// joins later has them from its start. Pods made before a node had the
// settings keep kube-dns's (CoreDNS's) address, as on Google pods keep
// theirs until their node is re-created.
//
// Since #2851 a kube-dns cluster's nodes get the same node DNS server, on
// the metadata server's address only (NodeDNS.Addr ""): the kubelet keeps
// kube-dns's Service address as clusterDNS and the cluster's domain, and
// its resolvConf is the node's metadata server and Compute Engine's
// search path, so a ClusterFirst pod's resolv.conf is GKE's:
//
//	search NAMESPACE.svc.cluster.local svc.cluster.local cluster.local c.PROJECT_ID.internal google.internal
//	nameserver KUBE_DNS_SERVICE_IP
//	options ndots:5
//
// (re-read 2026-12-13: kubernetes-engine/docs/concepts/kube-dns, "Default
// Pod DNS configuration", and troubleshooting/kube-dns, whose examples
// have that search line). A pod with dnsPolicy Default, and a
// hostNetwork pod not on ClusterFirstWithHostNet, gets the kubelet's
// resolvConf: nameserver 169.254.169.254 ("Pods that are using a host
// network should use the values in the node's /etc/resolv.conf file. The
// name server should be 169.254.169.254", troubleshooting/kube-dns). The
// node's own /etc/resolv.conf is a Compute Engine VM's: the metadata
// server and zonal DNS's search path, ZONE.c.PROJECT_ID.internal
// c.PROJECT_ID.internal google.internal (compute/docs/internal-dns: "The
// default internal DNS type is zonal DNS").

// NodeDNS is the DNS of a cluster's nodes: Cloud DNS for GKE's data
// plane, or the metadata server's DNS of a kube-dns cluster (#2851).
type NodeDNS struct {
	// Addr is the address pods are given as their name server (the
	// kubelet's clusterDNS); "" keeps kube-dns's Service address (a
	// kube-dns cluster, #2851).
	Addr string `json:"addr"`
	// Domain is the kubelet's cluster domain, "" to keep it.
	Domain string `json:"domain"`
	// Project is the cluster's project, of the nodes' search path.
	Project string `json:"project"`
	// View marks each query with the cluster (internal/service/dns.GKEView
	// and the kind cluster's name); Target is Cloud DNS's server as the
	// nodes reach it, host:port, "" before it is known.
	View   string `json:"view"`
	Target string `json:"target,omitempty"`
	// GoogleAPIs is the cluster's Service for the shared Google API relay
	// (#2689, SetGoogleAPIs): its cluster IP, "" before it has one.
	GoogleAPIs string `json:"googleapis,omitempty"`
	// NodeLocal is whether the nodes made from now on run NodeLocal
	// DNSCache (gkenodelocaldns.go, #2862); the nodes already there keep
	// what they were made with until they are re-created.
	NodeLocal bool `json:"nodeLocal,omitempty"`
	// KubeDNS is the kube-dns Service's address on a kube-dns cluster
	// whose nodes run NodeLocal DNSCache: the cache listens on it too.
	KubeDNS string `json:"kubeDNS,omitempty"`
	// V is the record's version: 2 since #2862, when NodeLocal DNSCache
	// moved from the node DNS server to its own DaemonSet.
	V int `json:"v,omitempty"`
}

// nodeDNSFile is where a cluster's NodeDNS is kept, beside its kubeconfig.
func (g *GKE) nodeDNSFile(kind string) string {
	return filepath.Join(g.Dir, kind, "clouddns-node.json")
}

// nodeDNSLocks are lockNodeDNS's, a *sync.Mutex by record file.
var nodeDNSLocks sync.Map

// lockNodeDNS holds cluster kind's node DNS record and the manifests
// applied from it (the node DNS server's, NodeLocal DNSCache's) until the
// returned function is called. Its writers run concurrently (Cloud DNS's
// target, the Google API relay's address, a node pool's re-creation):
// unheld, one wrote a record read before another's change, and one's
// kubectl apply read a manifest file another was rewriting (main run
// 49184785455: "error: no objects passed to apply"). They hold GKE values
// of their own (Cloud DNS's and Kubernetes Engine's), so the lock is the
// record file's, process-wide.
func (g *GKE) lockNodeDNS(kind string) func() {
	v, _ := nodeDNSLocks.LoadOrStore(g.nodeDNSFile(kind), &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// nodeDNS is a cluster's NodeDNS, false when it has none.
func (g *GKE) nodeDNS(kind string) (NodeDNS, bool) {
	b, err := os.ReadFile(g.nodeDNSFile(kind))
	if err != nil {
		return NodeDNS{}, false
	}
	var d NodeDNS
	if json.Unmarshal(b, &d) != nil || d.Project == "" && d.Addr == "" {
		return NodeDNS{}, false
	}
	return d, true
}

// MetadataDNS is the metadata server's address, a Compute Engine VM's and
// a GKE node's name server (compute/docs/internal-dns: "169.254.169.254
// for IPv4-only and dual-stack instances"). The node DNS server listens
// on it on every node of a cluster with a NodeDNS.
const MetadataDNS = "169.254.169.254"

// binds are the addresses the node DNS server listens on: the metadata
// server's. NodeLocal DNSCache's 169.254.20.10 is its own DaemonSet's
// since #2862 (gkenodelocaldns.go).
func (d NodeDNS) binds() []string {
	return []string{MetadataDNS}
}

// nodeResolvConf is the kubelet's resolvConf on a node with a NodeDNS:
// the node's name server and the search path the kubelet gives pods.
const nodeResolvConf = "/etc/cloudburrow/resolv.conf"

// nodeUpstreamResolv is a copy of the resolv.conf Docker and kind gave the
// node, saved before the node's own /etc/resolv.conf becomes a GKE
// node's: the node DNS server's fallback (the host-resolv volume) and
// where the kind control plane's name is looked up.
const nodeUpstreamResolv = "/etc/cloudburrow/upstream-resolv.conf"

// nodeResolv is the kubelet's resolvConf file: the metadata server, and
// Compute Engine's global search path c.PROJECT.internal google.internal,
// which follows the cluster's domains in every ClusterFirst pod's search
// line on GKE (kubernetes-engine/docs/concepts/kube-dns and
// troubleshooting/kube-dns, re-read 2026-12-13; Cloud DNS for GKE has
// the same pod search path, #2851). UNVERIFIED (re-read 2026-12-13): Google
// documents no kubelet resolvConf, and its pod examples carry no zonal
// ZONE.c.PROJECT.internal domain although the node's own search path
// (nodeHostResolv) has one; the kubelet's file is modelled to give the
// documented pod search line.
func nodeResolv(d NodeDNS) string {
	return "nameserver " + MetadataDNS + "\nsearch c." + d.Project + ".internal google.internal\n"
}

// nodeHostResolv is the node's own /etc/resolv.conf, a Compute Engine
// VM's: the metadata server, and zonal DNS's search path when the node
// has a zone (compute/docs/internal-dns, re-read 2026-12-13: "search
// ZONE.c.PROJECT_ID.internal. c.PROJECT_ID.internal. google.internal.",
// global DNS's "search c.PROJECT_ID.internal google.internal").
func nodeHostResolv(d NodeDNS, zone string) string {
	var search []string
	if zone != "" {
		search = append(search, zone+".c."+d.Project+".internal")
	}
	search = append(search, "c."+d.Project+".internal", "google.internal")
	return "nameserver " + MetadataDNS + "\nsearch " + strings.Join(search, " ") + "\n"
}

// KubeletConfigWithDNS is a kubelet configuration (YAML, as kubeadm
// writes it) with clusterDNS, clusterDomain and resolvConf set to d's.
func KubeletConfigWithDNS(conf string, d NodeDNS) string {
	lines := strings.Split(strings.TrimRight(conf, "\n"), "\n")
	var out []string
	seen := map[string]bool{}
	skip := false
	for _, l := range lines {
		if skip && strings.HasPrefix(l, "- ") {
			continue
		}
		skip = false
		switch {
		case strings.HasPrefix(l, "clusterDNS:") && d.Addr != "":
			out = append(out, "clusterDNS:", "- "+d.Addr)
			seen["clusterDNS"], skip = true, true
		case strings.HasPrefix(l, "clusterDomain:") && d.Domain != "":
			out = append(out, "clusterDomain: "+d.Domain)
			seen["clusterDomain"] = true
		case strings.HasPrefix(l, "resolvConf:"):
			out = append(out, "resolvConf: "+nodeResolvConf)
			seen["resolvConf"] = true
		default:
			out = append(out, l)
		}
	}
	if !seen["clusterDNS"] && d.Addr != "" {
		out = append(out, "clusterDNS:", "- "+d.Addr)
	}
	if !seen["clusterDomain"] && d.Domain != "" {
		out = append(out, "clusterDomain: "+d.Domain)
	}
	if !seen["resolvConf"] {
		out = append(out, "resolvConf: "+nodeResolvConf)
	}
	return strings.Join(out, "\n") + "\n"
}

// SetNodeDNS gives cluster kind Cloud DNS's data plane d: the
// kubelet-config ConfigMap, each node's address and resolvConf file
// (with existing, each node's kubelet too), and the DaemonSet (when d has
// its Target). It is kept for the nodes that join later.
func (g *GKE) SetNodeDNS(ctx context.Context, kind string, d NodeDNS, existing bool) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	defer g.lockNodeDNS(kind)()
	prev, _ := g.nodeDNS(kind)
	if d.Target == "" {
		d.Target = prev.Target
	}
	if d.GoogleAPIs == "" {
		d.GoogleAPIs = prev.GoogleAPIs
	}
	d.V = 2
	r := g.runner()
	kc := []string{"--kubeconfig", g.kubeconfig(kind), "-n", "kube-system"}
	if d.Addr == "" {
		// A kube-dns cluster's cache listens on the kube-dns Service's
		// address too, which its pods keep (gkenodelocaldns.go).
		d.KubeDNS = prev.KubeDNS
		if d.KubeDNS == "" && d.NodeLocal {
			ip, err := r.Run(ctx, "kubectl", append(kc, "get", "service", "kube-dns", "-o", "jsonpath={.spec.clusterIP}")...)
			if err != nil || strings.TrimSpace(ip) == "" {
				return errors.Join(fmt.Errorf("read the kube-dns Service's address"), err)
			}
			d.KubeDNS = strings.TrimSpace(ip)
		}
	}
	b, _ := json.Marshal(d)
	if err := os.MkdirAll(filepath.Dir(g.nodeDNSFile(kind)), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(g.nodeDNSFile(kind), b, 0o600); err != nil {
		return err
	}
	out, err := r.Run(ctx, "kubectl", append(kc, "get", "configmap", "kubelet-config", "-o", "json")...)
	if err != nil {
		return fmt.Errorf("read the kubelet-config ConfigMap: %w", err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return fmt.Errorf("read the kubelet-config ConfigMap: %w", err)
	}
	if cur, ok := cm.Data["kubelet"]; ok {
		if next := KubeletConfigWithDNS(cur, d); next != cur {
			patch, _ := json.Marshal(map[string]any{"data": map[string]string{"kubelet": next}})
			if _, err := r.Run(ctx, "kubectl", append(kc, "patch", "configmap", "kubelet-config", "--type", "merge", "-p", string(patch))...); err != nil {
				return fmt.Errorf("write the kubelet-config ConfigMap: %w", err)
			}
		}
	}
	nodes, err := g.nodeZones(ctx, kind)
	if err != nil {
		return err
	}
	for node, n := range nodes {
		// A new cluster's nodes run NodeLocal DNSCache as it does; an
		// update's reach the nodes only as they are re-created (#2862).
		local := n.local
		if existing {
			local = d.NodeLocal && n.takesPods()
		}
		// A node without the cache gives its pods the metadata server.
		nd := d
		if !local && nd.Addr == NodeLocalAddr {
			nd.Addr = MetadataDNS
		}
		if err := g.configureNodeDNS(ctx, kind, node, n.zone, nd, existing, local); err != nil {
			return err
		}
		if local && !n.local {
			if err := g.labelNodeLocal(ctx, kind, node); err != nil {
				return err
			}
		}
	}
	if err := g.applyNodeDNSServer(ctx, kind, d); err != nil {
		return err
	}
	return g.applyNodeLocalDNS(ctx, kind, d)
}

// reconfigureNodes puts d on every node of cluster kind again, its
// kubelet left alone: the addresses and resolv.conf files a node loses
// when its container restarts, and the upstream file of a node set up
// before #2851.
func (g *GKE) reconfigureNodes(ctx context.Context, kind string, d NodeDNS) error {
	nodes, err := g.nodeZones(ctx, kind)
	if err != nil {
		return err
	}
	for node, n := range nodes {
		if err := g.configureNodeDNS(ctx, kind, node, n.zone, d, false, n.local); err != nil {
			return err
		}
	}
	return nil
}

// SetNodeDNSTarget is Cloud DNS's server as cluster kind's nodes reach it:
// the DaemonSet's forward is rewritten when it changes. A cluster with no
// NodeDNS is left alone.
func (g *GKE) SetNodeDNSTarget(ctx context.Context, kind, target string) error {
	defer g.lockNodeDNS(kind)()
	d, ok := g.nodeDNS(kind)
	if !ok {
		return nil
	}
	if d.V < 2 {
		// Made before #2862, when the node DNS server itself listened on
		// NodeLocal DNSCache's address: its nodes run the cache's
		// DaemonSet now.
		if err := g.migrateNodeLocal(ctx, kind, &d); err != nil {
			return err
		}
	}
	if err := g.reconfigureNodes(ctx, kind, d); err != nil {
		return err
	}
	if d.Target != target {
		d.Target = target
		b, _ := json.Marshal(d)
		if err := os.WriteFile(g.nodeDNSFile(kind), b, 0o600); err != nil {
			return err
		}
	}
	if err := g.applyNodeDNSServer(ctx, kind, d); err != nil {
		return err
	}
	return g.applyNodeLocalDNS(ctx, kind, d)
}

// HasNodeDNS is whether cluster kind has a node DNS server: Cloud DNS's
// data plane, or a kube-dns cluster's metadata server DNS (#2851).
func (g *GKE) HasNodeDNS(kind string) bool {
	_, ok := g.nodeDNS(kind)
	return ok
}

// nodeInfo is a node's zone label ("" for none), whether it runs
// NodeLocal DNSCache (NodeLocalLabel, #2862), and whether it keeps
// workloads off (the control-plane taint: a Standard cluster's kind
// control plane, which is no GKE node; Autopilot's takes workloads).
type nodeInfo struct {
	zone   string
	local  bool
	noPods bool
}

// takesPods is whether a node runs workloads, and so NodeLocal DNSCache
// when its cluster does: every pool node, and an Autopilot cluster's
// untainted control plane.
func (n nodeInfo) takesPods() bool { return !n.noPods }

// nodeZones are the cluster's nodes (their containers' names), each
// one's zone and NodeLocal DNSCache.
func (g *GKE) nodeZones(ctx context.Context, kind string) (map[string]nodeInfo, error) {
	out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{"\t"}{.metadata.labels.topology\.kubernetes\.io/zone}{"\t"}{.metadata.labels.addon\.gke\.io/node-local-dns-ds-ready}{"\t"}{.spec.taints[*].key}{"\n"}{end}`)
	if err != nil {
		return nil, fmt.Errorf("list the nodes: %w", err)
	}
	nodes := map[string]nodeInfo{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(l, "\t")
		if f[0] == "" {
			continue
		}
		var n nodeInfo
		if len(f) >= 2 {
			n.zone = strings.TrimSpace(f[1])
		}
		if len(f) >= 3 {
			n.local = strings.TrimSpace(f[2]) == "true"
		}
		if len(f) >= 4 {
			n.noPods = strings.Contains(" "+f[3]+" ", " node-role.kubernetes.io/control-plane ")
		}
		nodes[f[0]] = n
	}
	return nodes, nil
}

// nodeDNSScript sets a node's DNS up; its arguments are nodeDNSArgs'.
// The node's /etc/resolv.conf (a file Docker bind-mounts, so it is
// rewritten in place) is saved as the upstream file while it is still
// Docker's; one already a GKE node's is first put back from the saved
// copy. The kind control plane's name, which the node's kubelet and
// kubeadm reach the API server by, is then looked up through Docker's
// resolver and pinned in /etc/hosts, so the node never needs the node
// DNS server (a pod the kubelet starts) to reach its control plane.
// Last come the kubelet's resolvConf and the node's own resolv.conf.
const nodeDNSScript = `set -e
cp="$1"; kubelet="$2"; kubeletfile="$3"; upstream="$4"; host="$5"; intercept="$6"
shift 6
for a in "$@" $intercept; do ip addr replace "$a/32" dev lo; done
for a in $intercept; do
  for p in udp tcp; do
    iptables -t raw -C PREROUTING -d "$a/32" -p $p --dport 53 -j NOTRACK 2>/dev/null || iptables -t raw -I PREROUTING 1 -d "$a/32" -p $p --dport 53 -j NOTRACK
    iptables -t raw -C OUTPUT -d "$a/32" -p $p --dport 53 -j NOTRACK 2>/dev/null || iptables -t raw -I OUTPUT 1 -d "$a/32" -p $p --dport 53 -j NOTRACK
    iptables -t raw -C OUTPUT -s "$a/32" -p $p --sport 53 -j NOTRACK 2>/dev/null || iptables -t raw -I OUTPUT 1 -s "$a/32" -p $p --sport 53 -j NOTRACK
    iptables -t filter -C INPUT -d "$a/32" -p $p --dport 53 -j ACCEPT 2>/dev/null || iptables -t filter -I INPUT 1 -d "$a/32" -p $p --dport 53 -j ACCEPT
    iptables -t filter -C OUTPUT -s "$a/32" -p $p --sport 53 -j ACCEPT 2>/dev/null || iptables -t filter -I OUTPUT 1 -s "$a/32" -p $p --sport 53 -j ACCEPT
  done
done
mkdir -p "$(dirname "$upstream")" "$(dirname "$kubeletfile")"
if grep -q '^nameserver 169\.254\.169\.254$' /etc/resolv.conf; then
  if [ -s "$upstream" ]; then cat "$upstream" > /etc/resolv.conf; fi
else
  cat /etc/resolv.conf > "$upstream"
fi
grep -v "[[:space:]]$cp\$" /etc/hosts > /etc/hosts.cloudburrow || true
cat /etc/hosts.cloudburrow > /etc/hosts
rm -f /etc/hosts.cloudburrow
ip=$(getent hosts "$cp" | awk '{ print $1; exit }') || true
if [ -n "$ip" ]; then printf '%s\t%s\n' "$ip" "$cp" >> /etc/hosts; fi
printf '%s' "$kubelet" > "$kubeletfile"
if [ -s "$upstream" ]; then printf '%s' "$host" > /etc/resolv.conf; fi
`

// nodeDNSArgs are nodeDNSScript's arguments for a node of cluster kind in
// zone; local is whether it runs NodeLocal DNSCache, whose addresses it
// then has, their DNS traffic kept out of connection tracking and away
// from kube-proxy (gkenodelocaldns.go).
func nodeDNSArgs(kind, zone string, d NodeDNS, local bool) []string {
	return append([]string{kind + "-control-plane", nodeResolv(d), nodeResolvConf, nodeUpstreamResolv, nodeHostResolv(d, zone),
		strings.Join(nodeLocalAddrs(d, local), " ")}, d.binds()...)
}

// configureNodeDNS puts d on node of cluster kind: the addresses on its
// loopback interface, the kubelet's resolvConf file, the node's own
// /etc/resolv.conf (nodeDNSScript), and (with kubelet) its kubelet's
// configuration, the kubelet restarted when that changed. local is
// whether the node runs NodeLocal DNSCache.
func (g *GKE) configureNodeDNS(ctx context.Context, kind, node, zone string, d NodeDNS, kubelet, local bool) error {
	r := g.runner()
	if _, err := r.Run(ctx, "docker", append([]string{"exec", node, "sh", "-c", nodeDNSScript, "sh"}, nodeDNSArgs(kind, zone, d, local)...)...); err != nil {
		return fmt.Errorf("node %s's DNS: %w", node, err)
	}
	if !kubelet {
		return nil
	}
	const path = "/var/lib/kubelet/config.yaml"
	cur, err := r.Run(ctx, "docker", "exec", node, "cat", path)
	if err != nil {
		return fmt.Errorf("read node %s's kubelet configuration: %w", node, err)
	}
	next := KubeletConfigWithDNS(cur, d)
	if next == cur {
		return nil
	}
	if _, err := r.Run(ctx, "docker", "exec", node, "sh", "-c", `printf '%s' "$2" > "$1" && systemctl restart kubelet`,
		"sh", path, next); err != nil {
		return fmt.Errorf("write node %s's kubelet configuration: %w", node, err)
	}
	return nil
}

// nodeDNSName is the DaemonSet's and its ConfigMap's name in kube-system.
const nodeDNSName = "cloud-dns-node"

// NodeDNSCorefile is the node DNS server's Corefile: every googleapis.com
// name answered as the cluster's CoreDNS answers it (gkeGoogleAPIs,
// #2689), the relay's Service's address or NXDOMAIN, never by Cloud DNS,
// which would ask public DNS, nor by the node's resolver; every other
// query to Cloud DNS, marked with the cluster and the asking pod, over
// TCP; then the node's resolver, when Cloud DNS answers REFUSED
// (forwardViewTo).
//
// The kind cluster's own names (local: its control plane's container
// name) go to the node's resolver alone (#2794 follow-up). kind's
// kube-proxy and kindnet are host-network pods whose DNS is the kubelet's
// resolvConf, this server, and they reach the API server by the control
// plane's container name. That name is one label with hyphens, which
// Cloud DNS answers NXDOMAIN as GCP does a hyphenated top-level domain
// (#2755), not REFUSED: a new node's kube-proxy then never reached the
// API server, kindnet never wrote the node's CNI configuration, and the
// node stayed NotReady ("cni plugin not initialized"; main run
// 49089741994, the three 2350 Cloud DNS clusters). A GKE node reaches its
// control plane by address, so no name of Google's is answered here.
func NodeDNSCorefile(d NodeDNS, local ...string) (string, error) {
	for _, v := range append(append([]string{d.View, d.Target}, d.binds()...), local...) {
		if v == "" || strings.ContainsAny(v, " \t\n{}#\"") {
			return "", fmt.Errorf("%q cannot be a Corefile token", v)
		}
	}
	for _, n := range local {
		if strings.ContainsAny(n, ":/") {
			return "", fmt.Errorf("%q cannot be a Corefile zone", n)
		}
	}
	if d.GoogleAPIs != "" && net.ParseIP(d.GoogleAPIs) == nil {
		return "", fmt.Errorf("%q is not an address", d.GoogleAPIs)
	}
	var apis strings.Builder
	for _, l := range gkeGoogleAPIs(d.GoogleAPIs) {
		apis.WriteString("    " + l + "\n")
	}
	bind := strings.Join(d.binds(), " ")
	var b strings.Builder
	for _, n := range local {
		fmt.Fprintf(&b, `%s:53 {
    bind %s
    errors
    forward . /host/etc/resolv.conf
}
`, strings.TrimSuffix(n, "."), bind)
	}
	fmt.Fprintf(&b, `.:53 {
    bind %s
    errors
%s    rewrite continue edns0 local set %s %s
    rewrite edns0 subnet set 32 128
%s    }
    reload 2s 1s
}
`, bind, apis.String(), dnsViewOption, d.View, forwardViewTo("    ", d.Target, "/host/etc/resolv.conf", ""))
	return b.String(), nil
}

// applyNodeDNSServer applies the DaemonSet and its ConfigMap, once d has
// its Target. The image is the cluster's own CoreDNS's, which every node
// already has.
func (g *GKE) applyNodeDNSServer(ctx context.Context, kind string, d NodeDNS) error {
	if d.Target == "" {
		return nil
	}
	corefile, err := NodeDNSCorefile(d, kind+"-control-plane")
	if err != nil {
		return err
	}
	r := g.runner()
	kc := []string{"--kubeconfig", g.kubeconfig(kind), "-n", "kube-system"}
	image, err := r.Run(ctx, "kubectl", append(kc, "get", "deployment", "coredns", "-o", "jsonpath={.spec.template.spec.containers[0].image}")...)
	if err != nil || strings.TrimSpace(image) == "" {
		return errors.Join(fmt.Errorf("read CoreDNS's image"), err)
	}
	sum := sha256.Sum256([]byte(corefile))
	manifest := nodeDNSManifest(corefile, strings.TrimSpace(image), fmt.Sprintf("%x", sum[:8]))
	file := filepath.Join(g.Dir, kind, nodeDNSName+".json")
	if err := os.WriteFile(file, []byte(manifest), 0o600); err != nil {
		return err
	}
	if _, err := r.Run(ctx, "kubectl", append(kc, "apply", "-f", file)...); err != nil {
		return fmt.Errorf("apply the node DNS server: %w", err)
	}
	return nil
}

// nodeDNSManifest is the ConfigMap and DaemonSet, as JSON (a List).
func nodeDNSManifest(corefile, image, digest string) string {
	labels := map[string]string{"k8s-app": nodeDNSName}
	cm := map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": nodeDNSName, "namespace": "kube-system", "labels": labels},
		"data":     map[string]string{"Corefile": corefile}}
	ds := map[string]any{"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"name": nodeDNSName, "namespace": "kube-system", "labels": labels},
		"spec": map[string]any{
			"selector":       map[string]any{"matchLabels": labels},
			"updateStrategy": map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxUnavailable": "100%"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels, "annotations": map[string]string{dnsAnnotation: digest}},
				"spec": map[string]any{
					"hostNetwork":       true,
					"dnsPolicy":         "Default",
					"priorityClassName": "system-node-critical",
					"tolerations":       []any{map[string]any{"operator": "Exists"}},
					"containers": []any{map[string]any{
						"name": "dns", "image": image, "imagePullPolicy": "IfNotPresent",
						"args":            []string{"-conf", "/etc/coredns/Corefile"},
						"resources":       map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "16Mi"}},
						"securityContext": map[string]any{"capabilities": map[string]any{"add": []string{"NET_BIND_SERVICE"}}},
						"volumeMounts": []any{
							map[string]any{"name": "config", "mountPath": "/etc/coredns", "readOnly": true},
							map[string]any{"name": "host-resolv", "mountPath": "/host/etc/resolv.conf", "readOnly": true},
						},
					}},
					"volumes": []any{
						map[string]any{"name": "config", "configMap": map[string]any{"name": nodeDNSName}},
						map[string]any{"name": "host-resolv", "hostPath": map[string]any{"path": nodeUpstreamResolv, "type": "File"}},
					},
				},
			},
		}}
	b, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{cm, ds}})
	return string(b)
}

// PatchServiceStatus merges patch (JSON) into a Service's status in
// cluster kind: a LoadBalancer Service's ingress (#2350, round 7).
func (g *GKE) PatchServiceStatus(ctx context.Context, kind, namespace, name, patch string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	_, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "-n", namespace, "patch", "service", name,
		"--subresource=status", "--type=merge", "-p", patch)
	return err
}
