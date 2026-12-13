//go:build compat

package compat

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestGKENodeLocalDNSDefault2880 (#2880): "NodeLocal DNSCache is enabled
// by default on new Standard GKE clusters which are created running
// version 1.34.1-gke.3720000 or later" (GKE release notes, January 07,
// 2026; how-to/nodelocal-dns-cache, re-read 2026-12-13), "but you can
// disable it" at creation. Every version CloudBurrow serves is past the
// cutoff, so through the official container client:
//
//   - a Standard Cloud DNS cluster made with no addonsConfig reads back
//     addonsConfig.dnsCacheConfig.enabled true, its nodes carry
//     addon.gke.io/node-local-dns-ds-ready=true and each runs a Running
//     node-local-dns pod, and a ClusterFirst pod's name server is
//     169.254.20.10 (concepts/service-discovery);
//   - one made with dnsCacheConfig {enabled: false} reads back false and
//     runs no node-local-dns DaemonSet, and its pods' name server is the
//     metadata server's 169.254.169.254.
func TestGKENodeLocalDNSDefault2880(t *testing.T) {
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
	cloudDNS := &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}

	run := func(cluster string, addons *containerpb.AddonsConfig, wantOn bool, wantNS string) {
		t.Helper()
		name := parent + "/clusters/" + cluster
		t.Cleanup(func() {
			if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
				gkeWait(t, g, p, zone, op)
			}
		})
		op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(), AddonsConfig: addons,
			MasterAuth:    &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
			NodePools:     []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}},
			NetworkConfig: &containerpb.NetworkConfig{DnsConfig: cloudDNS}}})
		if err != nil {
			t.Fatal(err)
		}
		gkeWait(t, g, p, zone, op)
		c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		dcc := c.GetAddonsConfig().GetDnsCacheConfig()
		if dcc == nil || dcc.GetEnabled() != wantOn {
			t.Errorf("%s (version %s): addonsConfig.dnsCacheConfig %v, want enabled %v", cluster, c.GetInitialClusterVersion(), dcc, wantOn)
		}
		kc := gkeKubeconfig(t, c)
		gkeDeployProbe(ctx, t, instance, name, kc)
		nodes := strings.Fields(gkeKubectl(t, kc, "", "get", "nodes", "-l", "cloud.google.com/gke-nodepool=default-pool", "-o", "jsonpath={.items[*].metadata.name}"))
		marked := strings.Fields(gkeKubectl(t, kc, "", "get", "nodes", "-l", "addon.gke.io/node-local-dns-ds-ready=true", "-o", "jsonpath={.items[*].metadata.name}"))
		ds := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "daemonset", "node-local-dns", "--ignore-not-found", "-o", "name"))
		if wantOn {
			if len(nodes) == 0 || strings.Join(sortedCopy(marked), " ") != strings.Join(sortedCopy(nodes), " ") || ds == "" {
				t.Errorf("%s: pool nodes %v, labelled %v, DaemonSet %q", cluster, nodes, marked, ds)
			}
			gkeKubectl(t, kc, "", "-n", "kube-system", "rollout", "status", "daemonset/node-local-dns", "--timeout=120s")
			for _, node := range nodes {
				phase := strings.TrimSpace(gkeKubectl(t, kc, "", "-n", "kube-system", "get", "pods", "-l", "k8s-app=node-local-dns",
					"--field-selector", "spec.nodeName="+node, "-o", "jsonpath={.items[*].status.phase}"))
				if phase != "Running" {
					t.Errorf("%s: node %s's node-local-dns pod: %q", cluster, node, phase)
				}
			}
		} else if len(marked) != 0 || ds != "" {
			t.Errorf("%s: labelled %v, DaemonSet %q", cluster, marked, ds)
		}
		gkeKubectl(t, kc, "", "-n", "upgrade", "rollout", "status", "deployment/probe", "--timeout=180s")
		out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kc, "get", "--raw",
			"/api/v1/namespaces/upgrade/services/probe:80/proxy/resolvconf").CombinedOutput()
		if err != nil {
			t.Fatalf("%s: the probe's resolv.conf: %v: %s", cluster, err, out)
		}
		if got := parseResolvConf(string(out)); strings.Join(got.nameservers, " ") != wantNS {
			t.Errorf("%s: a ClusterFirst pod's /etc/resolv.conf:\n%s\nwant nameserver %s", cluster, out, wantNS)
		}
		op, err = g.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		gkeWait(t, g, p, zone, op)
	}
	run("nld-default", nil, true, "169.254.20.10")
	run("nld-off", &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: false}}, false, "169.254.169.254")
}
