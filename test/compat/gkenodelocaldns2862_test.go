//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// NodeLocal DNSCache enabled, then disabled, on a running Standard cluster
// (#2862), as Google documents it (re-read 2026-12-13:
// kubernetes-engine/docs/how-to/nodelocal-dns-cache, concepts/managing-clusters,
// concepts/service-discovery):
//
//   - `--update-addons=NodeLocalDNS=ENABLED|DISABLED` is the cluster's
//     addonsConfig.dnsCacheConfig, and "requires recreating the nodes",
//     which "respect[s] maintenance policies": with an active exclusion
//     the nodes stay as they are, and `gcloud container clusters upgrade
//     --cluster-version` with the pool's own version applies it at once;
//   - the re-created nodes carry addon.gke.io/node-local-dns-ds-ready=true
//     and each runs a kube-system node-local-dns pod;
//   - pods' name server: the kube-dns Service's address on a kube-dns
//     cluster either way; 169.254.20.10 with Cloud DNS and the cache, the
//     metadata server's 169.254.169.254 without.
//
// Each step checks the DaemonSet, the pool nodes' label, a ClusterFirst
// pod's resolv.conf, that it resolves a Service and the metadata server's
// name, and (cache on) that its queries are counted by its node's cache.

func gkeNodeLocalUpdate(t *testing.T, cluster string, dc *containerpb.DNSConfig, nsOn, nsOff string) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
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
	// A NO_UPGRADES exclusion: node maintenance waits for its end.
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
	if c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() {
		t.Fatalf("made with NodeLocal DNSCache: %v", c.GetAddonsConfig())
	}
	kc := gkeKubeconfig(t, c)
	gkeDeployProbe(ctx, t, instance, name, kc)
	kubeDNS := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "service", "kube-dns", "-o", "jsonpath={.spec.clusterIP}"))
	if nsOn == "" {
		nsOn, nsOff = kubeDNS, kubeDNS
	}
	clusterIP := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe", "-o", "jsonpath={.spec.clusterIP}"))

	get := func(path string) string {
		out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kc, "get", "--raw", path).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		return string(out)
	}
	const probe = "/api/v1/namespaces/upgrade/services/probe:80/proxy"
	lookup := func(host string) string {
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		out := get(probe + "/lookup?" + url.Values{"name": {host}}.Encode())
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			return out
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(sortedCopy(v.Addrs), " ")
	}
	poolNodes := func() []string {
		return strings.Fields(gkeKubectl(t, kc, "", "get", "nodes", "-l", "cloud.google.com/gke-nodepool=default-pool", "-o", "jsonpath={.items[*].metadata.name}"))
	}
	labelled := func() []string {
		return strings.Fields(gkeKubectl(t, kc, "", "get", "nodes", "-l", "addon.gke.io/node-local-dns-ds-ready=true", "-o", "jsonpath={.items[*].metadata.name}"))
	}
	// cacheQueries is the queries the node-local-dns pods have counted.
	cacheQueries := func() int {
		pods := strings.Fields(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "pods", "-l", "k8s-app=node-local-dns", "-o", "jsonpath={.items[*].metadata.name}"))
		n := 0
		for _, pod := range pods {
			for _, l := range strings.Split(get("/api/v1/namespaces/kube-system/pods/"+pod+":9253/proxy/metrics"), "\n") {
				if !strings.HasPrefix(l, "coredns_dns_requests_total{") {
					continue
				}
				f := strings.Fields(l)
				v, _ := strconv.ParseFloat(f[len(f)-1], 64)
				n += int(v)
			}
		}
		return n
	}
	check := func(step string, on bool, ns string) {
		t.Helper()
		nodes, marked := poolNodes(), labelled()
		ds := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "daemonset", "node-local-dns", "--ignore-not-found", "-o", "name"))
		if on {
			if strings.Join(sortedCopy(marked), " ") != strings.Join(sortedCopy(nodes), " ") || ds == "" {
				t.Errorf("%s: pool nodes %v, labelled %v, DaemonSet %q", step, nodes, marked, ds)
			}
			gkeKubectl(t, kc, "", "-n", "kube-system", "rollout", "status", "daemonset/node-local-dns", "--timeout=120s")
			// "a node-local-dns Pod for each node" (kubectl get pods -n kube-system -o wide | grep node-local-dns).
			for _, node := range nodes {
				pod := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "pods", "-l", "k8s-app=node-local-dns",
					"--field-selector", "spec.nodeName="+node, "-o", "jsonpath={.items[*].status.phase}"))
				if pod != "Running" {
					t.Errorf("%s: node %s's node-local-dns pod: %q", step, node, pod)
				}
			}
		} else {
			cm := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "configmap", "node-local-dns", "--ignore-not-found", "-o", "name"))
			if len(marked) != 0 || ds != "" || cm != "" {
				t.Errorf("%s: labelled %v, DaemonSet %q, ConfigMap %q", step, marked, ds, cm)
			}
		}
		gkeKubectl(t, kc, "", "-n", "upgrade", "rollout", "status", "deployment/probe", "--timeout=180s")
		raw := get(probe + "/resolvconf")
		if got := parseResolvConf(raw); strings.Join(got.nameservers, " ") != ns {
			t.Errorf("%s: a ClusterFirst pod's /etc/resolv.conf:\n%s\nwant nameserver %s", step, raw, ns)
		}
		before := 0
		if on {
			before = cacheQueries()
		}
		if !dnsEventually(90*time.Second, func() bool { return lookup("probe") == clusterIP }) {
			t.Errorf("%s: a pod resolves the Service's short name probe to %q; want %s", step, lookup("probe"), clusterIP)
		}
		if got := lookup("metadata.google.internal"); got != "169.254.169.254" {
			t.Errorf("%s: a pod resolves metadata.google.internal to %q", step, got)
		}
		if on {
			if after := cacheQueries(); after <= before {
				t.Errorf("%s: the node caches counted %d queries before the lookups and %d after", step, before, after)
			}
		}
	}
	check("before", false, nsOff)

	update := func(enabled bool) {
		t.Helper()
		was := poolNodes()
		op, err := g.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: &containerpb.ClusterUpdate{
			DesiredAddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: enabled}}}})
		if err != nil {
			t.Fatal(err)
		}
		if op.GetOperationType() != containerpb.Operation_UPDATE_CLUSTER {
			t.Errorf("the add-on update is a %v operation", op.GetOperationType())
		}
		gkeWait(t, g, p, zone, op)
		c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() != enabled {
			t.Errorf("addonsConfig after the update: %v", c.GetAddonsConfig())
		}
		// The exclusion holds the re-creation: past the automatic loop's
		// next pass (a minute) the nodes are still the same ones.
		time.Sleep(65 * time.Second)
		if now := poolNodes(); strings.Join(now, " ") != strings.Join(was, " ") {
			t.Errorf("the nodes were re-created during a maintenance exclusion: %v -> %v", was, now)
		}
		// gcloud container clusters upgrade --cluster-version=<the pool's
		// version> --node-pool=default-pool: the re-creation now.
		op, err = g.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: &containerpb.ClusterUpdate{
			DesiredNodeVersion: c.NodePools[0].GetVersion(), DesiredNodePoolId: "default-pool"}})
		if err != nil {
			t.Fatal(err)
		}
		if op.GetOperationType() != containerpb.Operation_UPGRADE_NODES {
			t.Errorf("the same-version upgrade is a %v operation", op.GetOperationType())
		}
		gkeWait(t, g, p, zone, op)
		now := poolNodes()
		for _, n := range was {
			if strings.Contains(" "+strings.Join(now, " ")+" ", " "+n+" ") {
				t.Errorf("node %s was not re-created: %v", n, now)
			}
		}
	}
	update(true)
	check("enabled", true, nsOn)
	update(false)
	check("disabled", false, nsOff)
}

// TestGKENodeLocalDNSUpdateKubeDNS2862: a kube-dns cluster (Standard's
// default). Its pods keep the kube-dns Service's address, which their
// node's cache answers.
func TestGKENodeLocalDNSUpdateKubeDNS2862(t *testing.T) {
	gkeNodeLocalUpdate(t, "nlu-kube", nil, "", "")
}

// TestGKENodeLocalDNSUpdateCloudDNS2862: a Cloud DNS cluster. Its pods
// move to 169.254.20.10 with the cache and back to 169.254.169.254.
func TestGKENodeLocalDNSUpdateCloudDNS2862(t *testing.T) {
	gkeNodeLocalUpdate(t, "nlu-cloud", &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS,
		ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}, "169.254.20.10", "169.254.169.254")
}
