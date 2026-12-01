//go:build compat

package compat

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestDataprocStoppedNodeKeepsAddress (#2296): a cluster's nodes behave
// as Compute Engine VMs do. A stopped VM keeps its internal IP address
// and its internal DNS name (its records go only when it is deleted), so
// the other nodes still resolve a stopped worker's name, and it comes
// back on the same address. Through the official Go client: a cluster of
// two primary workers, a secondary worker (-sw-0, #2351) and a driver
// node group; -w-1
// stopped (its node's containers, as its VM stopping) still resolves
// from the master and from -w-0, then starts on its address and its
// DataNode reports again. UpdateCluster's resize adds a worker on an
// address of its own and, scaled down, removes workers whose names no
// longer resolve; ResizeNodeGroup does the same for the node group's
// nodes.
//
// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.ClusterController/UpdateCluster, google.cloud.dataproc.v1.NodeGroupController/ResizeNodeGroup
func TestDataprocStoppedNodeKeepsAddress(t *testing.T) {
	h, addr, project := dataprocEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	grpcOpts := append(dataprocGRPC(), option.WithEndpoint(addr))
	cc, err := dataproc.NewClusterControllerClient(ctx, grpcOpts...)
	if err != nil {
		t.Fatal(err)
	}
	// Closed after the cluster's deletion (a t.Cleanup of its own).
	t.Cleanup(func() { _ = cc.Close() })
	ng, err := dataproc.NewNodeGroupControllerClient(ctx, grpcOpts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ng.Close() })
	const region = dataprocHDFSRegion
	name := "addr-" + dataprocSuffix(h, 26)
	up := dataprocClusterUp(t, ctx, h, cc, project, region, &dataprocpb.Cluster{ProjectId: project, ClusterName: name,
		Config: &dataprocpb.ClusterConfig{SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2"},
			WorkerConfig:          &dataprocpb.InstanceGroupConfig{NumInstances: 2},
			SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 1},
			AuxiliaryNodeGroups: []*dataprocpb.AuxiliaryNodeGroup{{NodeGroupId: "drivers", NodeGroup: &dataprocpb.NodeGroup{
				Roles: []dataprocpb.NodeGroup_Role{dataprocpb.NodeGroup_DRIVER}, NodeGroupConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 1}}}}}})
	uuid := up.GetClusterUuid()

	// The cluster's containers, by name.
	containers := func() []string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}}",
			"--filter", "label=cloudburrow.dataproc.cluster="+uuid).Output()
		if err != nil {
			t.Fatalf("docker ps: %v", err)
		}
		return strings.Fields(string(out))
	}
	// node is the container of the node host (labelled with it), the one
	// whose network its daemons share.
	node := func(host string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}} {{.Label \"cloudburrow.dataproc.node\"}} {{.Networks}}",
			"--filter", "label=cloudburrow.dataproc.cluster="+uuid, "--filter", "label=cloudburrow.dataproc.node="+host).Output()
		if err != nil {
			t.Fatalf("docker ps: %v", err)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			// A node's own container is on the cluster's network; its
			// daemons are in its network namespace.
			if f := strings.Fields(l); len(f) == 3 && strings.HasSuffix(f[2], "-net") {
				return f[0]
			}
		}
		t.Fatalf("no node container of %s: %q", host, out)
		return ""
	}
	// ipOf is a running node container's address on the cluster network.
	ipOf := func(ctr string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", ctr).Output()
		if err != nil {
			t.Fatalf("docker inspect %s: %v", ctr, err)
		}
		return strings.TrimSpace(string(out))
	}
	// resolve is host's address as from resolves it ("" when it does
	// not).
	resolve := func(from, host string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "exec", from, "getent", "hosts", host).Output()
		if err != nil {
			return ""
		}
		if f := strings.Fields(string(out)); len(f) > 0 {
			return f[0]
		}
		return ""
	}

	master := node(name + "-m")
	nameNode := master + "-hdfs"
	hosts := []string{name + "-m", name + "-w-0", name + "-w-1", name + "-sw-0"}
	insts := up.GetConfig().GetAuxiliaryNodeGroups()[0].GetNodeGroup().GetNodeGroupConfig().GetInstanceNames()
	if len(insts) != 1 {
		t.Fatalf("the node group's instances: %v", insts)
	}
	hosts = append(hosts, insts[0])
	addrs := map[string]string{}
	seen := map[string]string{}
	for _, host := range hosts {
		ip := ipOf(node(host))
		// From the master, and from a daemon sharing its network (the
		// NameNode's container).
		if got := resolve(master, host); ip == "" || got != ip {
			t.Errorf("%s from the master: %q; its address is %q", host, got, ip)
		}
		if got := resolve(nameNode, host); got != ip {
			t.Errorf("%s from the NameNode's container: %q; its address is %q", host, got, ip)
		}
		if other, dup := seen[ip]; dup {
			t.Errorf("%s and %s share the address %s", host, other, ip)
		}
		seen[ip], addrs[host] = host, ip
	}

	// -w-1 stops, as its VM: its name still resolves, to its address.
	w1 := node(name + "-w-1")
	// The node's own container first: its daemons share its network.
	w1all := []string{w1}
	for _, c := range containers() {
		if c == w1+"-dn" || c == w1+"-nm" || c == w1+"-docker" {
			w1all = append(w1all, c)
		}
	}
	dockerRun(t, ctx, append([]string{"stop", "-t", "2"}, w1all...)...)
	for _, from := range []string{master, nameNode, node(name + "-w-0")} {
		if got := resolve(from, name+"-w-1"); got != addrs[name+"-w-1"] {
			t.Errorf("the stopped %s-w-1 from %s: %q; want its address %s", name, from, got, addrs[name+"-w-1"])
		}
	}
	// Started again, on the same address; its DataNode reports again.
	dockerRun(t, ctx, append([]string{"start"}, w1all...)...)
	if got := ipOf(w1); got != addrs[name+"-w-1"] {
		t.Errorf("%s-w-1 started again on %q; it had %s", name, got, addrs[name+"-w-1"])
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out, _ := exec.CommandContext(ctx, "docker", "exec", "-e", "HADOOP_USER_NAME=hdfs", "-e", "HADOOP_CONF_DIR=/cb-conf", nameNode,
			"/opt/hadoop/bin/hdfs", "dfsadmin", "-report", "-live").CombinedOutput()
		if strings.Contains(string(out), "Hostname: "+name+"-w-1") || strings.Contains(string(out), "("+name+"-w-1)") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s-w-1's DataNode once it is back:\n%s", name, out)
		}
		time.Sleep(5 * time.Second)
	}

	// resize sets the primary (or, secondary, the secondary) workers'
	// number.
	resize := func(secondary bool, n int32) {
		t.Helper()
		cfg, path := &dataprocpb.ClusterConfig{WorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: n}}, "config.worker_config.num_instances"
		if secondary {
			cfg, path = &dataprocpb.ClusterConfig{SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: n}}, "config.secondary_worker_config.num_instances"
		}
		op, err := cc.UpdateCluster(ctx, &dataprocpb.UpdateClusterRequest{ProjectId: project, Region: region, ClusterName: name,
			Cluster: &dataprocpb.Cluster{Config: cfg}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}}})
		if err != nil {
			t.Fatalf("UpdateCluster %s to %d: %v", path, n, err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("UpdateCluster %s to %d: %v", path, n, err)
		}
	}
	// A primary worker more (-w-2: the secondary worker is -sw-0, of its
	// own group): a node of its own, on an address of its own.
	resize(false, 3)
	w3 := name + "-w-2"
	ip3 := ipOf(node(w3))
	if got := resolve(master, w3); ip3 == "" || got != ip3 {
		t.Errorf("the added %s from the master: %q; its address is %q", w3, got, ip3)
	}
	if other, dup := seen[ip3]; dup {
		t.Errorf("the added %s has %s's address %s", w3, other, ip3)
	}
	// Back to two primary workers and no secondary one: the removed
	// nodes' names no longer resolve, the others' keep their addresses.
	resize(false, 2)
	resize(true, 0)
	for _, gone := range []string{name + "-sw-0", w3} {
		if got := resolve(master, gone); got != "" {
			t.Errorf("the removed %s still resolves from the master, to %s", gone, got)
		}
	}
	for _, kept := range []string{name + "-m", name + "-w-0", name + "-w-1", insts[0]} {
		if got := resolve(master, kept); got != addrs[kept] {
			t.Errorf("%s after the resize: %q; it had %s", kept, got, addrs[kept])
		}
	}

	// The node group: a node added on an address of its own, then
	// removed, its name with it.
	groupName := "projects/" + project + "/regions/" + region + "/clusters/" + name + "/nodeGroups/drivers"
	op, err := ng.ResizeNodeGroup(ctx, &dataprocpb.ResizeNodeGroupRequest{Name: groupName, Size: 2})
	if err != nil {
		t.Fatalf("ResizeNodeGroup to 2: %v", err)
	}
	g, err := op.Wait(ctx)
	if err != nil || len(g.GetNodeGroupConfig().GetInstanceNames()) != 2 {
		t.Fatalf("ResizeNodeGroup to 2: %v %v", g, err)
	}
	added := g.GetNodeGroupConfig().GetInstanceNames()[1]
	ipAdded := ipOf(node(added))
	if got := resolve(master, added); ipAdded == "" || got != ipAdded {
		t.Errorf("the node group's added %s from the master: %q; its address is %q", added, got, ipAdded)
	}
	if got := resolve(node(name+"-w-0"), added); got != ipAdded {
		t.Errorf("the node group's added %s from -w-0: %q; its address is %q", added, got, ipAdded)
	}
	op, err = ng.ResizeNodeGroup(ctx, &dataprocpb.ResizeNodeGroupRequest{Name: groupName, Size: 1})
	if err != nil {
		t.Fatalf("ResizeNodeGroup to 1: %v", err)
	}
	if g, err := op.Wait(ctx); err != nil || len(g.GetNodeGroupConfig().GetInstanceNames()) != 1 {
		t.Fatalf("ResizeNodeGroup to 1: %v %v", g, err)
	}
	if got := resolve(master, added); got != "" {
		t.Errorf("the node group's removed %s still resolves from the master, to %s", added, got)
	}
	if got := resolve(master, insts[0]); got != addrs[insts[0]] {
		t.Errorf("the node group's %s after its resize: %q; it had %s", insts[0], got, addrs[insts[0]])
	}
}
