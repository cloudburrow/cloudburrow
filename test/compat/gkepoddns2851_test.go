//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// A GKE pod's and node's resolver (#2851). On GKE a ClusterFirst pod's
// /etc/resolv.conf is
//
//	search NAMESPACE.svc.cluster.local svc.cluster.local cluster.local c.PROJECT_ID.internal google.internal
//	nameserver KUBE_DNS_IP (169.254.169.254 with Cloud DNS)
//	options ndots:5
//
// (kubernetes-engine/docs/concepts/kube-dns, troubleshooting/kube-dns and
// concepts/service-discovery, re-read 2026-12-13); a hostNetwork or
// dnsPolicy Default pod has the node's name server, 169.254.169.254; the
// node itself is a Compute Engine VM with zonal DNS (compute/docs/internal-dns).

// resolvConf is a resolv.conf's name servers, search domains and options.
type resolvConf struct{ nameservers, search, options []string }

func parseResolvConf(s string) resolvConf {
	var r resolvConf
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			r.nameservers = append(r.nameservers, f[1:]...)
		case "search":
			r.search = append(r.search, f[1:]...)
		case "options":
			r.options = append(r.options, f[1:]...)
		}
	}
	return r
}

// gkePodDNS makes a cluster with dc (nil: kube-dns), a VM of its network
// in its region, and a ClusterFirst, a dnsPolicy Default and a hostNetwork
// probe pod, and checks each one's resolv.conf, the node's, and what the
// pods resolve. podNS is the ClusterFirst pods' name server, "" for the
// kube-dns Service's address.
func gkePodDNS(t *testing.T, cluster string, dc *containerpb.DNSConfig, podNS string) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	h.Endpoint(EnvCompute)   // the VM
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the probe is loaded into the cluster by kind")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone = "us-central1-c"
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(),
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		// Without NodeLocal DNSCache, on by default from
		// 1.34.1-gke.3720000 (#2880): this test is the cache-less path.
		AddonsConfig:  &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: false}},
		NodePools:     []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}},
		NetworkConfig: &containerpb.NetworkConfig{DnsConfig: dc}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, c)

	// A VM of the cluster's network, in its region: its short name is in
	// the pods' search path (c.PROJECT.internal; under zonal DNS a VM's
	// global name answers in its region, compute/docs/internal-dns).
	vms := newVPCVMs(ctx, t, h, zone)
	vm := "pdns-" + dnsSuffix()
	ips := vms.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String("global/networks/default")}})

	gkeDeployProbe(ctx, t, instance, name, kc)
	gkeKubectl(t, kc, `apiVersion: v1
kind: Pod
metadata: {name: probe-default, namespace: upgrade}
spec:
  dnsPolicy: Default
  containers:
  - name: probe
    image: `+eventProbeImage+`
    imagePullPolicy: Never
    env: [{name: PORT, value: "8080"}]
    readinessProbe: {httpGet: {path: /events, port: 8080}, periodSeconds: 1}
---
apiVersion: v1
kind: Pod
metadata: {name: probe-host, namespace: upgrade}
spec:
  hostNetwork: true
  containers:
  - name: probe
    image: `+eventProbeImage+`
    imagePullPolicy: Never
    env: [{name: PORT, value: "28851"}]
    readinessProbe: {httpGet: {path: /events, port: 28851}, periodSeconds: 1}
`, "apply", "-f", "-")
	gkeKubectl(t, kc, "", "-n", "upgrade", "wait", "--for=condition=Ready", "pod/probe-default", "pod/probe-host", "--timeout=180s")

	get := func(path string) string {
		out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kc, "get", "--raw", path).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		return string(out)
	}
	pods := map[string]string{
		"ClusterFirst": "/api/v1/namespaces/upgrade/services/probe:80/proxy",
		"Default":      "/api/v1/namespaces/upgrade/pods/probe-default:8080/proxy",
		"hostNetwork":  "/api/v1/namespaces/upgrade/pods/probe-host:28851/proxy",
	}
	lookup := func(pod, host string) string {
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		out := get(pods[pod] + "/lookup?" + url.Values{"name": {host}}.Encode())
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			return out
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(sortedCopy(v.Addrs), " ")
	}

	kubeDNS := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "service", "kube-dns", "-o", "jsonpath={.spec.clusterIP}"))
	if podNS == "" {
		podNS = kubeDNS
	}
	global := []string{"c." + p + ".internal", "google.internal"}
	want := map[string]resolvConf{
		"ClusterFirst": {nameservers: []string{podNS},
			search:  append([]string{"upgrade.svc.cluster.local", "svc.cluster.local", "cluster.local"}, global...),
			options: []string{"ndots:5"}},
		"Default":     {nameservers: []string{"169.254.169.254"}, search: global},
		"hostNetwork": {nameservers: []string{"169.254.169.254"}, search: global},
	}
	for pod, w := range want {
		raw := get(pods[pod] + "/resolvconf")
		got := parseResolvConf(raw)
		if strings.Join(got.nameservers, " ") != strings.Join(w.nameservers, " ") || strings.Join(got.search, " ") != strings.Join(w.search, " ") ||
			strings.Join(got.options, " ") != strings.Join(w.options, " ") {
			t.Errorf("a %s pod's /etc/resolv.conf:\n%s\nwant nameserver %v, search %v, options %v", pod, raw, w.nameservers, w.search, w.options)
		}
	}

	// Each pool node's own /etc/resolv.conf: a Compute Engine VM's of
	// zonal DNS. (The kind control plane is no GKE node: Google runs it
	// outside the cluster.)
	nodes := strings.Fields(gkeKubectl(t, kc, "", "get", "nodes", "-l", "cloud.google.com/gke-nodepool", "-o", "jsonpath={.items[*].metadata.name}"))
	if len(nodes) == 0 {
		t.Fatal("no pool node")
	}
	for _, node := range nodes {
		out, err := exec.CommandContext(ctx, "docker", "exec", node, "cat", "/etc/resolv.conf").CombinedOutput()
		if err != nil {
			t.Fatalf("read node %s's /etc/resolv.conf: %v\n%s", node, err, out)
		}
		got := parseResolvConf(string(out))
		if strings.Join(got.nameservers, " ") != "169.254.169.254" || strings.Join(got.search, " ") != zone+".c."+p+".internal c."+p+".internal google.internal" {
			t.Errorf("node %s's /etc/resolv.conf:\n%s", node, out)
		}
	}

	// Short names through the search path.
	clusterIP := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe", "-o", "jsonpath={.spec.clusterIP}"))
	if !dnsEventually(90*time.Second, func() bool { return lookup("ClusterFirst", "probe") == clusterIP }) {
		t.Errorf("a ClusterFirst pod resolves the Service's short name probe to %q; want %s", lookup("ClusterFirst", "probe"), clusterIP)
	}
	for _, pod := range []string{"ClusterFirst", "Default", "hostNetwork"} {
		if !dnsEventually(90*time.Second, func() bool { return lookup(pod, vm) == ips[vm] }) {
			t.Errorf("a %s pod resolves the VM's short name %s to %q; want %s", pod, vm, lookup(pod, vm), ips[vm])
		}
		if got := lookup(pod, "metadata.google.internal"); got != "169.254.169.254" {
			t.Errorf("a %s pod resolves metadata.google.internal to %q", pod, got)
		}
	}
	// On a kube-dns cluster the node's resolver (the metadata server) knows
	// no Service: cluster.local is kube-dns's. (On a Cloud DNS cluster the
	// metadata server is Cloud DNS for GKE, which answers it.)
	if kubeDNSCluster := dc.GetClusterDns() != containerpb.DNSConfig_CLOUD_DNS; !kubeDNSCluster {
		return
	}
	if got := lookup("Default", "probe.upgrade.svc.cluster.local"); !strings.HasPrefix(got, "error:") {
		t.Errorf("a dnsPolicy Default pod resolves probe.upgrade.svc.cluster.local to %q; want no answer", got)
	}
}

// TestGKEPodDNSKubeDNS2851 is a kube-dns cluster's (Standard's default).
func TestGKEPodDNSKubeDNS2851(t *testing.T) {
	gkePodDNS(t, "pdns-kube", nil, "")
}

// TestGKEPodDNSCloudDNS2851 is a Cloud DNS cluster's, cluster scope: the
// pods' name server is the metadata server's address.
func TestGKEPodDNSCloudDNS2851(t *testing.T) {
	gkePodDNS(t, "pdns-cloud", &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS,
		ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}, "169.254.169.254")
}
