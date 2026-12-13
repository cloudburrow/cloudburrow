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

// NodeDNS is Cloud DNS for GKE's data plane of a cluster.
type NodeDNS struct {
	// Addr is the address pods are given as their name server.
	Addr string `json:"addr"`
	// Domain is the kubelet's cluster domain.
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
}

// nodeDNSFile is where a cluster's NodeDNS is kept, beside its kubeconfig.
func (g *GKE) nodeDNSFile(kind string) string {
	return filepath.Join(g.Dir, kind, "clouddns-node.json")
}

// nodeDNS is a cluster's NodeDNS, false when it has none.
func (g *GKE) nodeDNS(kind string) (NodeDNS, bool) {
	b, err := os.ReadFile(g.nodeDNSFile(kind))
	if err != nil {
		return NodeDNS{}, false
	}
	var d NodeDNS
	if json.Unmarshal(b, &d) != nil || d.Addr == "" {
		return NodeDNS{}, false
	}
	return d, true
}

// nodeResolvConf is the kubelet's resolvConf on a node of Cloud DNS's
// data plane: the node's own name server and search path.
const nodeResolvConf = "/etc/cloudburrow/resolv.conf"

// nodeResolv is a node's resolvConf file. The search path is a Compute
// Engine VM's with zonal DNS (UNVERIFIED, re-read 2026-12-02: the Cloud
// DNS for GKE pages do not give a pod's search path).
func nodeResolv(d NodeDNS, zone string) string {
	var search []string
	if zone != "" {
		search = append(search, zone+".c."+d.Project+".internal")
	}
	search = append(search, "c."+d.Project+".internal", "google.internal")
	return "nameserver " + d.Addr + "\nsearch " + strings.Join(search, " ") + "\n"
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
		case strings.HasPrefix(l, "clusterDNS:"):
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
	if !seen["clusterDNS"] {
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
	if prev, ok := g.nodeDNS(kind); ok {
		if d.Target == "" {
			d.Target = prev.Target
		}
		if d.GoogleAPIs == "" {
			d.GoogleAPIs = prev.GoogleAPIs
		}
	}
	b, _ := json.Marshal(d)
	if err := os.MkdirAll(filepath.Dir(g.nodeDNSFile(kind)), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(g.nodeDNSFile(kind), b, 0o600); err != nil {
		return err
	}
	r := g.runner()
	kc := []string{"--kubeconfig", g.kubeconfig(kind), "-n", "kube-system"}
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
	zones, err := g.nodeZones(ctx, kind)
	if err != nil {
		return err
	}
	for node, zone := range zones {
		if err := g.configureNodeDNS(ctx, node, zone, d, existing); err != nil {
			return err
		}
	}
	return g.applyNodeDNSServer(ctx, kind, d)
}

// SetNodeDNSTarget is Cloud DNS's server as cluster kind's nodes reach it:
// the DaemonSet's forward is rewritten when it changes. A cluster with no
// NodeDNS is left alone.
func (g *GKE) SetNodeDNSTarget(ctx context.Context, kind, target string) error {
	d, ok := g.nodeDNS(kind)
	if !ok {
		return nil
	}
	if d.Target == target {
		return g.applyNodeDNSServer(ctx, kind, d)
	}
	d.Target = target
	b, _ := json.Marshal(d)
	if err := os.WriteFile(g.nodeDNSFile(kind), b, 0o600); err != nil {
		return err
	}
	return g.applyNodeDNSServer(ctx, kind, d)
}

// HasNodeDNS is whether cluster kind has Cloud DNS's data plane.
func (g *GKE) HasNodeDNS(kind string) bool {
	_, ok := g.nodeDNS(kind)
	return ok
}

// nodeZones are the cluster's nodes (their containers' names) and each
// one's zone label, "" for none.
func (g *GKE) nodeZones(ctx context.Context, kind string) (map[string]string, error) {
	out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{"\t"}{.metadata.labels.topology\.kubernetes\.io/zone}{"\n"}{end}`)
	if err != nil {
		return nil, fmt.Errorf("list the nodes: %w", err)
	}
	zones := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(l, "\t", 2)
		if f[0] == "" {
			continue
		}
		z := ""
		if len(f) == 2 {
			z = strings.TrimSpace(f[1])
		}
		zones[f[0]] = z
	}
	return zones, nil
}

// configureNodeDNS puts d on node: the address on its loopback interface,
// its resolvConf file, and (with kubelet) its kubelet's configuration,
// the kubelet restarted when that changed.
func (g *GKE) configureNodeDNS(ctx context.Context, node, zone string, d NodeDNS, kubelet bool) error {
	r := g.runner()
	if _, err := r.Run(ctx, "docker", "exec", node, "sh", "-c",
		`ip addr replace "$1/32" dev lo && mkdir -p "$(dirname "$2")" && printf '%s' "$3" > "$2"`,
		"sh", d.Addr, nodeResolvConf, nodeResolv(d, zone)); err != nil {
		return fmt.Errorf("node %s's Cloud DNS address: %w", node, err)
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
	for _, v := range append([]string{d.Addr, d.View, d.Target}, local...) {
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
	var b strings.Builder
	for _, n := range local {
		fmt.Fprintf(&b, `%s:53 {
    bind %s
    errors
    forward . /host/etc/resolv.conf
}
`, strings.TrimSuffix(n, "."), d.Addr)
	}
	fmt.Fprintf(&b, `.:53 {
    bind %s
    errors
%s    rewrite continue edns0 local set %s %s
    rewrite edns0 subnet set 32 128
%s    }
    reload 2s 1s
}
`, d.Addr, apis.String(), dnsViewOption, d.View, forwardViewTo("    ", d.Target, "/host/etc/resolv.conf", ""))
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
						map[string]any{"name": "host-resolv", "hostPath": map[string]any{"path": "/etc/resolv.conf", "type": "File"}},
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
