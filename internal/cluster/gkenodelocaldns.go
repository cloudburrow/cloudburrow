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
	"time"
)

// NodeLocal DNSCache on a GKE cluster's nodes (#2862), as Google documents
// it (re-read 2026-12-13:
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/nodelocal-dns-cache,
// https://docs.cloud.google.com/kubernetes-engine/docs/concepts/service-discovery):
//
//   - "GKE implements NodeLocal DNSCache as a DaemonSet that runs a DNS
//     cache on each node"; `kubectl get pods -n kube-system -o wide | grep
//     node-local-dns` lists one node-local-dns pod per node;
//   - "When a Pod makes a DNS request, the request goes to the DNS cache
//     that runs on the same node as the Pod"; "all queries for the
//     cluster DNS domain (cluster.local) are forwarded to kube-dns" (over
//     TCP: "NodeLocal DNSCache accesses kube-dns Pods by using TCP"), and
//     "all other queries are forwarded to the local metadata server",
//     which "accesses Cloud DNS";
//   - answers are cached for "The record's time to live (TTL), or 30
//     seconds if the TTL is more than 30 seconds", and "5 seconds if the
//     DNS response is NXDOMAIN";
//   - "NodeLocal DNSCache Pods listen on port 53, 9253, 9353, and 8080 on
//     the nodes";
//   - "After GKE re-creates the nodes, GKE automatically adds the
//     addon.gke.io/node-local-dns-ds-ready=true label to the nodes";
//   - pods' name server (service-discovery): the kube-dns Service's
//     address on a kube-dns cluster, with or without the cache; with
//     Cloud DNS, 169.254.20.10 with the cache and 169.254.169.254 without.
//
// Here the DaemonSet, kube-system/node-local-dns, runs the cluster's own
// CoreDNS image on the host network of every node labelled
// NodeLocalLabel. Its node has 169.254.20.10 on its loopback interface
// and, on a kube-dns cluster, the kube-dns Service's address too, whose
// DNS traffic is kept out of connection tracking, so kube-proxy never
// rewrites it and a pod's query to kube-dns reaches its own node's cache.
// UNVERIFIED (re-read 2026-12-13): Google does not document how its cache
// takes the pods' queries to the kube-dns address; this is how the
// upstream Kubernetes NodeLocal DNSCache does it (its iptables rules and
// its kube-dns-upstream Service, through which the cache reaches kube-dns
// pods). The cache asks Cloud DNS with the cluster's view and the asking
// pod's address, as the node DNS server (gkeclouddns.go) does, so a
// pod's question is answered as its own. Port 9353 is not served.

// NodeLocalAddr is NodeLocal DNSCache's address on each node.
const NodeLocalAddr = "169.254.20.10"

// NodeLocalLabel marks a node that runs NodeLocal DNSCache.
const NodeLocalLabel = "addon.gke.io/node-local-dns-ds-ready"

// nodeLocalName is the DaemonSet's and its ConfigMap's name in kube-system;
// nodeLocalUpstream is the Service through which it reaches kube-dns.
const (
	nodeLocalName     = "node-local-dns"
	nodeLocalUpstream = "kube-dns-upstream"
)

// nodeLocalAddrs are the addresses a node's cache listens on: none when
// the node runs no cache; NodeLocalAddr, and on a kube-dns cluster the
// kube-dns Service's address.
func nodeLocalAddrs(d NodeDNS, local bool) []string {
	if !local {
		return nil
	}
	if d.Addr == "" && d.KubeDNS != "" {
		return []string{NodeLocalAddr, d.KubeDNS}
	}
	return []string{NodeLocalAddr}
}

// NodeLocalCorefile is the cache's Corefile. upstream is the
// kube-dns-upstream Service's address ("" on a Cloud DNS cluster, which
// has no kube-dns: everything goes to Cloud DNS); local are the kind
// cluster's own names, sent to the node's resolver (NodeDNSCorefile).
func NodeLocalCorefile(d NodeDNS, upstream string, local ...string) (string, error) {
	binds := nodeLocalAddrs(d, true)
	for _, v := range append(append([]string{d.View, d.Target}, binds...), local...) {
		if v == "" || strings.ContainsAny(v, " \t\n{}#\"") {
			return "", fmt.Errorf("%q cannot be a Corefile token", v)
		}
	}
	if strings.ContainsAny(upstream, " \t\n{}#\"") {
		return "", fmt.Errorf("%q cannot be a Corefile token", upstream)
	}
	// googleapis.com names are answered as the node DNS server and the
	// cluster's CoreDNS answer them (gkeGoogleAPIs, #2689): the relay's
	// Service or NXDOMAIN, never Cloud DNS, which would ask public DNS.
	if d.GoogleAPIs != "" && net.ParseIP(d.GoogleAPIs) == nil {
		return "", fmt.Errorf("%q is not an address", d.GoogleAPIs)
	}
	var apis strings.Builder
	for _, l := range gkeGoogleAPIs(d.GoogleAPIs) {
		apis.WriteString("    " + l + "\n")
	}
	bind := strings.Join(binds, " ")
	const cache = `    cache {
        success 9984 30
        denial 9984 5
    }
`
	var b strings.Builder
	for _, n := range local {
		fmt.Fprintf(&b, "%s:53 {\n    bind %s\n    errors\n    forward . /host/etc/resolv.conf\n}\n", strings.TrimSuffix(n, "."), bind)
	}
	if upstream != "" {
		domain := d.Domain
		if domain == "" {
			domain = "cluster.local"
		}
		fmt.Fprintf(&b, "%s:53 {\n    bind %s\n    errors\n%s    forward . %s {\n        force_tcp\n    }\n    prometheus :9253\n}\n",
			domain, bind, cache, upstream)
	}
	fmt.Fprintf(&b, `.:53 {
    bind %s
    errors
%s%s    rewrite continue edns0 local set %s %s
    rewrite edns0 subnet set 32 128
%s    }
    health %s:8080
    prometheus :9253
    reload 2s 1s
}
`, bind, apis.String(), cache, dnsViewOption, d.View, forwardViewTo("    ", d.Target, "/host/etc/resolv.conf", ""), NodeLocalAddr)
	return b.String(), nil
}

// labelNodeLocal labels node as running NodeLocal DNSCache.
func (g *GKE) labelNodeLocal(ctx context.Context, kind, node string) error {
	if _, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "label", "node", node, NodeLocalLabel+"=true", "--overwrite"); err != nil {
		return fmt.Errorf("label node %s: %w", node, err)
	}
	return nil
}

// applyNodeLocalDNS applies the cache's DaemonSet while any node runs it
// or new nodes are to (d.NodeLocal), and deletes it, its ConfigMap and
// its upstream Service once no node does: a cluster's nodes keep the
// cache until they are re-created after it is disabled.
func (g *GKE) applyNodeLocalDNS(ctx context.Context, kind string, d NodeDNS) error {
	nodes, err := g.nodeZones(ctx, kind)
	if err != nil {
		return err
	}
	running := d.NodeLocal
	for _, n := range nodes {
		running = running || n.local
	}
	r := g.runner()
	kc := []string{"--kubeconfig", g.kubeconfig(kind), "-n", "kube-system"}
	if !running {
		if _, err := r.Run(ctx, "kubectl", append(kc, "delete", "daemonset/"+nodeLocalName, "configmap/"+nodeLocalName, "service/"+nodeLocalUpstream, "--ignore-not-found")...); err != nil {
			return fmt.Errorf("delete NodeLocal DNSCache: %w", err)
		}
		return nil
	}
	if d.Target == "" {
		return nil
	}
	upstream := ""
	if d.Addr == "" {
		svc, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"name": nodeLocalUpstream, "namespace": "kube-system", "labels": map[string]string{"k8s-app": "kube-dns"}},
			"spec": map[string]any{"selector": map[string]string{"k8s-app": "kube-dns"}, "ports": []any{
				map[string]any{"name": "dns", "port": 53, "protocol": "UDP", "targetPort": 53},
				map[string]any{"name": "dns-tcp", "port": 53, "protocol": "TCP", "targetPort": 53}}}})
		file := filepath.Join(g.Dir, kind, nodeLocalUpstream+".json")
		if err := os.WriteFile(file, svc, 0o600); err != nil {
			return err
		}
		if _, err := r.Run(ctx, "kubectl", append(kc, "apply", "-f", file)...); err != nil {
			return fmt.Errorf("apply the kube-dns-upstream Service: %w", err)
		}
		ip, err := r.Run(ctx, "kubectl", append(kc, "get", "service", nodeLocalUpstream, "-o", "jsonpath={.spec.clusterIP}")...)
		if err != nil || strings.TrimSpace(ip) == "" {
			return errors.Join(fmt.Errorf("read the kube-dns-upstream Service's address"), err)
		}
		upstream = strings.TrimSpace(ip)
	}
	corefile, err := NodeLocalCorefile(d, upstream, kind+"-control-plane")
	if err != nil {
		return err
	}
	image, err := r.Run(ctx, "kubectl", append(kc, "get", "deployment", "coredns", "-o", "jsonpath={.spec.template.spec.containers[0].image}")...)
	if err != nil || strings.TrimSpace(image) == "" {
		return errors.Join(fmt.Errorf("read CoreDNS's image"), err)
	}
	sum := sha256.Sum256([]byte(corefile))
	manifest := nodeLocalManifest(corefile, strings.TrimSpace(image), fmt.Sprintf("%x", sum[:8]))
	file := filepath.Join(g.Dir, kind, nodeLocalName+".json")
	if err := os.WriteFile(file, []byte(manifest), 0o600); err != nil {
		return err
	}
	if _, err := r.Run(ctx, "kubectl", append(kc, "apply", "-f", file)...); err != nil {
		return fmt.Errorf("apply NodeLocal DNSCache: %w", err)
	}
	return nil
}

// nodeLocalManifest is the cache's ConfigMap and DaemonSet, as JSON (a
// List): on the host network of the nodes labelled NodeLocalLabel.
func nodeLocalManifest(corefile, image, digest string) string {
	labels := map[string]string{"k8s-app": nodeLocalName}
	cm := map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": nodeLocalName, "namespace": "kube-system", "labels": labels},
		"data":     map[string]string{"Corefile": corefile}}
	ds := map[string]any{"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"name": nodeLocalName, "namespace": "kube-system", "labels": labels},
		"spec": map[string]any{
			"selector":       map[string]any{"matchLabels": labels},
			"updateStrategy": map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxUnavailable": "10%"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels, "annotations": map[string]string{dnsAnnotation: digest}},
				"spec": map[string]any{
					"hostNetwork":       true,
					"dnsPolicy":         "Default",
					"priorityClassName": "system-node-critical",
					"nodeSelector":      map[string]string{NodeLocalLabel: "true"},
					"tolerations":       []any{map[string]any{"operator": "Exists"}},
					"containers": []any{map[string]any{
						"name": "node-cache", "image": image, "imagePullPolicy": "IfNotPresent",
						"args":            []string{"-conf", "/etc/coredns/Corefile"},
						"resources":       map[string]any{"requests": map[string]string{"cpu": "25m", "memory": "5Mi"}},
						"securityContext": map[string]any{"capabilities": map[string]any{"add": []string{"NET_BIND_SERVICE"}}},
						"ports": []any{
							map[string]any{"name": "dns", "containerPort": 53, "protocol": "UDP"},
							map[string]any{"name": "dns-tcp", "containerPort": 53, "protocol": "TCP"},
							map[string]any{"name": "metrics", "containerPort": 9253, "protocol": "TCP"},
						},
						"livenessProbe": map[string]any{"httpGet": map[string]any{"host": NodeLocalAddr, "path": "/health", "port": 8080},
							"initialDelaySeconds": 60, "timeoutSeconds": 5},
						"volumeMounts": []any{
							map[string]any{"name": "config", "mountPath": "/etc/coredns", "readOnly": true},
							map[string]any{"name": "host-resolv", "mountPath": "/host/etc/resolv.conf", "readOnly": true},
						},
					}},
					"volumes": []any{
						map[string]any{"name": "config", "configMap": map[string]any{"name": nodeLocalName}},
						map[string]any{"name": "host-resolv", "hostPath": map[string]any{"path": nodeUpstreamResolv, "type": "File"}},
					},
				},
			},
		}}
	b, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{cm, ds}})
	return string(b)
}

// SyncNodeLocalDNS applies or deletes cluster kind's NodeLocal DNSCache
// for the nodes it has now: after a pool's nodes are re-created (#2862).
// A cluster with no NodeDNS is left alone.
func (g *GKE) SyncNodeLocalDNS(ctx context.Context, kind string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	defer g.lockNodeDNS(kind)()
	d, ok := g.nodeDNS(kind)
	if !ok {
		return nil
	}
	return g.applyNodeLocalDNS(ctx, kind, d)
}

// migrateNodeLocal moves a record made before #2862 (V < 2) to the
// cache's DaemonSet: a cluster whose pods were given 169.254.20.10 by the
// node DNS server keeps that address on every pool node, now the cache's.
func (g *GKE) migrateNodeLocal(ctx context.Context, kind string, d *NodeDNS) error {
	if d.Addr == NodeLocalAddr {
		d.NodeLocal = true
		nodes, err := g.nodeZones(ctx, kind)
		if err != nil {
			return err
		}
		for node, n := range nodes {
			if !n.takesPods() || n.local {
				continue
			}
			if err := g.labelNodeLocal(ctx, kind, node); err != nil {
				return err
			}
		}
	}
	d.V = 2
	b, _ := json.Marshal(*d)
	return os.WriteFile(g.nodeDNSFile(kind), b, 0o600)
}

// waitNodeLocal waits for node's cache pod to be Ready, so the pods a
// re-creation moves to the node find their name server answering.
func (g *GKE) waitNodeLocal(ctx context.Context, kind, node string) error {
	ds, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "-n", "kube-system", "get", "daemonset", nodeLocalName,
		"--ignore-not-found", "-o", "name")
	if err != nil || strings.TrimSpace(ds) == "" {
		// Not applied yet (Cloud DNS's server not known): nothing to
		// wait for.
		return nil
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "-n", "kube-system", "get", "pods",
			"-l", "k8s-app="+nodeLocalName, "--field-selector", "spec.nodeName="+node, "-o",
			`jsonpath={.items[*].status.conditions[?(@.type=="Ready")].status}`)
		if err == nil && strings.TrimSpace(out) == "True" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node %s's NodeLocal DNSCache pod is not Ready", node)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
