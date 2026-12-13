//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestGKEMaxPodsPerNode2575 (#2575), with the official Go client: a
// cluster made with defaultMaxPodsConstraint 16 in a /24 pod range gives
// its default pool 16 pods per node and a /27 each (podIpv4CidrSize 27);
// node pools of 8 and 64 pods get /28s and a /25; a pool of 110 pods (a
// /24) no longer fits and is refused with GKE's exhausted IP space. On
// the cluster each node's podCIDR is a range of the pod range of its
// pool's size, no two overlap, its kubelet's pod capacity is the pool's
// maximum, the control plane's node takes no range of the pod range, and
// kube-dns's pods, as every pod not on its node's network, have
// addresses of it. A node of 8 pods runs 8 and no
// more: the rest of a Deployment pinned to it stays Pending ("Too many
// pods").
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/CreateNodePool, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/GetNodePool, google.container.v1.ClusterManager/DeleteCluster
func TestGKEMaxPodsPerNode2575(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone = "us-central1-a"
	name := fmt.Sprintf("mp-%d", time.Now().UnixNano()%1e6)
	parent := "projects/" + p + "/locations/" + zone
	full := parent + "/clusters/" + name
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: name, InitialNodeCount: 1,
		IpAllocationPolicy:       &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterIpv4CidrBlock: "/24"},
		DefaultMaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 16},
		MasterAuth:               &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, g, p, zone, op)
	pool := func(n string, q int64) {
		t.Helper()
		op, err := g.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: full, NodePool: &containerpb.NodePool{
			Name: n, InitialNodeCount: 1, MaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: q}}})
		if err != nil {
			t.Fatalf("CreateNodePool %s: %v", n, err)
		}
		gkeWait(t, g, p, zone, op)
	}
	pool("eight", 8)
	pool("wide", 64)
	// 32 + 16 + 128 of the /24's 256 addresses: a node of 110 pods needs
	// a /24 of its own.
	_, err = g.CreateNodePool(ctx, &containerpb.CreateNodePoolRequest{Parent: full, NodePool: &containerpb.NodePool{
		Name: "full", InitialNodeCount: 1, MaxPodsConstraint: &containerpb.MaxPodsConstraint{MaxPodsPerNode: 110}}})
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(fmt.Sprint(err), "is exhausted") {
		t.Errorf("a pool of 110 pods in the rest of a /24: %v, want RESOURCE_EXHAUSTED (IP space exhausted)", err)
	}

	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	if c.GetDefaultMaxPodsConstraint().GetMaxPodsPerNode() != 16 {
		t.Errorf("defaultMaxPodsConstraint = %v, want 16", c.GetDefaultMaxPodsConstraint())
	}
	cluster, err := netip.ParsePrefix(c.GetClusterIpv4Cidr())
	if err != nil || cluster.Bits() != 24 {
		t.Fatalf("the cluster's pod range %q, want a /24", c.GetClusterIpv4Cidr())
	}
	want := map[string][2]int64{"default-pool": {16, 27}, "eight": {8, 28}, "wide": {64, 25}}
	for n, w := range want {
		np, err := g.GetNodePool(ctx, &containerpb.GetNodePoolRequest{Name: full + "/nodePools/" + n})
		if err != nil {
			t.Fatalf("GetNodePool %s: %v", n, err)
		}
		if np.GetMaxPodsConstraint().GetMaxPodsPerNode() != w[0] || int64(np.GetPodIpv4CidrSize()) != w[1] {
			t.Errorf("pool %s: maxPodsConstraint %v, podIpv4CidrSize %d; want %d, %d", n, np.GetMaxPodsConstraint(), np.GetPodIpv4CidrSize(), w[0], w[1])
		}
	}

	// The nodes as the cluster has them.
	kc := gkeKubeconfig(t, c)
	out, err := kubectlRun(kc, "", time.Minute, "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.metadata.name}|{.metadata.labels.cloud\.google\.com/gke-nodepool}|{.spec.podCIDR}|{.status.capacity.pods}{"\n"}{end}`)
	if err != nil {
		t.Fatalf("kubectl get nodes: %v\n%s", err, out)
	}
	var ranges []netip.Prefix
	eightNode, seen := "", map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), "|")
		if len(f) != 4 {
			continue
		}
		r, err := netip.ParsePrefix(f[2])
		if err != nil {
			t.Errorf("node %s has no pod range: %q", f[0], f[2])
			continue
		}
		if f[1] == "" {
			// The control plane's node: no GKE node, it takes none of
			// the cluster's range.
			if r.Overlaps(cluster) {
				t.Errorf("the control plane's node takes %s of the cluster's pod range %s", r, cluster)
			}
			continue
		}
		w, ok := want[f[1]]
		if !ok {
			t.Errorf("node %s of an unexpected pool %q", f[0], f[1])
			continue
		}
		seen[f[1]] = true
		if int64(r.Bits()) != w[1] || !cluster.Contains(r.Addr()) {
			t.Errorf("node %s (%s): pod range %s, want a /%d of %s", f[0], f[1], r, w[1], cluster)
		}
		if f[3] != strconv.FormatInt(w[0], 10) {
			t.Errorf("node %s (%s): pod capacity %q, want %d", f[0], f[1], f[3], w[0])
		}
		for _, o := range ranges {
			if o.Overlaps(r) {
				t.Errorf("node %s's pod range %s overlaps %s", f[0], r, o)
			}
		}
		ranges = append(ranges, r)
		if f[1] == "eight" {
			eightNode = f[0]
		}
	}
	if len(seen) != len(want) || eightNode == "" {
		t.Fatalf("the nodes' pools %v, want %d pools:\n%s", seen, len(want), out)
	}

	// kube-dns's pods, on the nodes, have addresses of the pod range.
	var ips string
	if !gkeEventually(3*time.Minute, func() bool {
		ips, _ = kubectlRun(kc, "", time.Minute, "get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-dns",
			"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].status.podIP}")
		return strings.TrimSpace(ips) != ""
	}) {
		t.Errorf("kube-dns has no running pod")
	}
	for _, ip := range strings.Fields(ips) {
		if a, err := netip.ParseAddr(ip); err != nil || !cluster.Contains(a) {
			t.Errorf("a kube-dns pod's address %q is not in %s", ip, cluster)
		}
	}

	// No pod of the cluster has an address outside its pod range: the
	// control plane's node runs none on the pod network.
	out, err = kubectlRun(kc, "", time.Minute, "get", "pods", "-A", "-o",
		`jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}|{.spec.nodeName}|{.status.podIP}|{.status.hostIP}{"\n"}{end}`)
	if err != nil {
		t.Fatalf("kubectl get pods: %v\n%s", err, out)
	}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), "|")
		if len(f) != 4 || f[2] == "" || f[2] == f[3] {
			continue
		}
		if a, err := netip.ParseAddr(f[2]); err != nil || !cluster.Contains(a) {
			t.Errorf("pod %s on %s has address %s, outside the pod range %s", f[0], f[1], f[2], cluster)
		}
	}

	// The node of 8 pods runs 8: its DaemonSets' pods and as many of the
	// Deployment's as fit; the rest wait.
	if out, err := kubectlRun(kc, `apiVersion: apps/v1
kind: Deployment
metadata: {name: fill, namespace: default}
spec:
  replicas: 10
  selector: {matchLabels: {app: fill}}
  template:
    metadata: {labels: {app: fill}}
    spec:
      nodeSelector: {cloud.google.com/gke-nodepool: eight}
      terminationGracePeriodSeconds: 0
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.10
        imagePullPolicy: Never
        resources: {requests: {cpu: 1m, memory: 1Mi}}
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	onNode := func() (all, fill, pending int) {
		o, _ := kubectlRun(kc, "", time.Minute, "get", "pods", "-A", "--field-selector=spec.nodeName="+eightNode, "-o",
			`jsonpath={range .items[*]}{.status.phase}{"\n"}{end}`)
		for _, l := range strings.Fields(o) {
			if l == "Running" || l == "Pending" {
				all++
			}
		}
		o, _ = kubectlRun(kc, "", time.Minute, "get", "pods", "-l", "app=fill", "-o",
			`jsonpath={range .items[*]}{.spec.nodeName}|{.status.phase}{"\n"}{end}`)
		for _, l := range strings.Fields(o) {
			n, ph, _ := strings.Cut(l, "|")
			switch {
			case n == eightNode && ph == "Running":
				fill++
			case n == "" && ph == "Pending":
				pending++
			}
		}
		return
	}
	var all, fill, pending int
	full8 := gkeEventually(3*time.Minute, func() bool {
		all, fill, pending = onNode()
		return all == 8 && fill > 0 && fill+pending == 10 && pending > 0
	})
	if !full8 {
		t.Fatalf("the node of 8 pods runs %d pods (%d of the Deployment's), %d wait; want 8 in all and the rest waiting", all, fill, pending)
	}
	ev, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector=reason=FailedScheduling", "-o", "jsonpath={.items[*].message}")
	if !strings.Contains(ev, "Too many pods") {
		t.Errorf("the waiting pods' FailedScheduling events %q, want \"Too many pods\"", ev)
	}
}

// TestTerraformContainerMaxPodsPerNode2575 (#2575): google_container_cluster
// with default_max_pods_per_node and a /23 pod range, and a
// google_container_node_pool with max_pods_per_node = 8, apply through
// `cloudburrow terraform`: the API reports both, the pool's node takes a
// /28 of the pod range and its kubelet 8 pods; the plan stays clean and
// destroy removes both.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/CreateNodePool, google.container.v1.ClusterManager/GetNodePool, google.container.v1.ClusterManager/DeleteNodePool, google.container.v1.ClusterManager/DeleteCluster
func TestTerraformContainerMaxPodsPerNode2575(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	name := fmt.Sprintf("tfmp-%d", time.Now().UnixNano()%1e6)
	const zone = "us-central1-a"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	m.write(fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project                   = %[1]q
  name                      = %[2]q
  location                  = %[3]q
  remove_default_node_pool  = true
  initial_node_count        = 1
  deletion_protection       = false
  default_max_pods_per_node = 32
  ip_allocation_policy {
    cluster_ipv4_cidr_block = "/23"
  }
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
resource "google_container_node_pool" "p" {
  project           = %[1]q
  name              = "eight"
  location          = %[3]q
  cluster           = google_container_cluster.c.name
  node_count        = 1
  max_pods_per_node = 8
  node_config {
    machine_type = "e2-medium"
  }
}
output "pod_range" { value = google_container_cluster.c.cluster_ipv4_cidr }
output "default_max_pods" { value = google_container_cluster.c.default_max_pods_per_node }
`, m.project, name, zone))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	if v := strings.TrimSpace(m.must("output", "-raw", "default_max_pods")); v != "32" {
		t.Errorf("default_max_pods_per_node read back %q, want 32", v)
	}
	cluster, err := netip.ParsePrefix(strings.TrimSpace(m.must("output", "-raw", "pod_range")))
	if err != nil || cluster.Bits() != 23 {
		t.Fatalf("the pod range %v (%v), want a /23", cluster, err)
	}
	np, err := c.GetNodePool(ctx, &containerpb.GetNodePoolRequest{Name: clusterName + "/nodePools/eight"})
	if err != nil || np.GetMaxPodsConstraint().GetMaxPodsPerNode() != 8 || np.GetPodIpv4CidrSize() != 28 {
		t.Fatalf("the pool Terraform made: %v, podIpv4CidrSize %d, %v; want 8 pods, 28", np.GetMaxPodsConstraint(), np.GetPodIpv4CidrSize(), err)
	}
	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, got)
	nodes := gkeNodes(t, kc, "eight")
	if len(nodes) != 1 {
		t.Fatalf("the pool's nodes %v, want 1", nodes)
	}
	out, err := kubectlRun(kc, "", time.Minute, "get", "node", nodes[0], "-o", `jsonpath={.spec.podCIDR} {.status.capacity.pods}`)
	f := strings.Fields(out)
	if err != nil || len(f) != 2 {
		t.Fatalf("kubectl get node: %v %q", err, out)
	}
	if r, err := netip.ParsePrefix(f[0]); err != nil || r.Bits() != 28 || !cluster.Contains(r.Addr()) || f[1] != "8" {
		t.Errorf("the node's pod range %s and pod capacity %s, want a /28 of %s and 8", f[0], f[1], cluster)
	}
	gkePlanClean(t, m)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
		t.Errorf("the cluster survived destroy")
	}
}
