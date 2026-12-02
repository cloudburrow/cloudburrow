//go:build compat

package compat

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestDataprocSecondaryWorkerNames (#2351): a secondary worker is a VM of
// its own instance group, its name the API's secondaryWorkerConfig
// instanceNames' CLUSTER-sw-N, and that is its host name. Through the
// official Go client: a cluster of two primary workers and one
// secondary. CLUSTER-sw-0 is a node of its own, whose host name is
// CLUSTER-sw-0, resolving from the master to its address; there is no
// CLUSTER-w-2. Its NodeManager registers with the ResourceManager as
// CLUSTER-sw-0; it runs no DataNode ("Secondary workers do not store
// data"). A resize of one group adds or removes that group's nodes
// only: the other's keep their names and addresses.
//
// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.ClusterController/UpdateCluster
func TestDataprocSecondaryWorkerNames(t *testing.T) {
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
	const region = dataprocHDFSRegion
	name := "sw-" + dataprocSuffix(h, 28)
	up := dataprocClusterUp(t, ctx, h, cc, project, region, &dataprocpb.Cluster{ProjectId: project, ClusterName: name,
		Config: &dataprocpb.ClusterConfig{SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2"},
			WorkerConfig:          &dataprocpb.InstanceGroupConfig{NumInstances: 2},
			SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 1}}})
	uuid := up.GetClusterUuid()
	if got := strings.Join(up.GetConfig().GetSecondaryWorkerConfig().GetInstanceNames(), ","); got != name+"-sw-0" {
		t.Fatalf("secondaryWorkerConfig.instanceNames: %s", got)
	}

	// node is the container of the node host ("" when there is none).
	node := func(host string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}} {{.Networks}}",
			"--filter", "label=cloudburrow.dataproc.cluster="+uuid, "--filter", "label=cloudburrow.dataproc.node="+host).Output()
		if err != nil {
			t.Fatalf("docker ps: %v", err)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if f := strings.Fields(l); len(f) == 2 && strings.HasSuffix(f[1], "-net") {
				return f[0]
			}
		}
		return ""
	}
	ipOf := func(ctr string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", ctr).Output()
		if err != nil {
			t.Fatalf("docker inspect %s: %v", ctr, err)
		}
		return strings.TrimSpace(string(out))
	}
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
	hostname := func(ctr string) string {
		t.Helper()
		out, _ := exec.CommandContext(ctx, "docker", "exec", ctr, "hostname").Output()
		return strings.TrimSpace(string(out))
	}
	master := node(name + "-m")
	if master == "" {
		t.Fatalf("no master node")
	}
	rm, nameNode := master+"-yarn", master+"-hdfs"
	// yarnNodes are the NodeManagers RUNNING on the ResourceManager.
	yarnNodes := func() string {
		out, _ := exec.CommandContext(ctx, "docker", "exec", rm, "/opt/hadoop/bin/yarn", "node", "-list", "-states", "RUNNING").CombinedOutput()
		return string(out)
	}
	// check is the workers' state: the nodes of want exist, each its own
	// host name, resolving from the master to its address, with a
	// NodeManager registered under it; a DataNode on the primaries only;
	// gone's names do not resolve.
	addrs := map[string]string{}
	check := func(want, gone []string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		var nms string
		for {
			nms = yarnNodes()
			all := true
			for _, h := range want {
				all = all && regexp.MustCompile(`(?m)^\s*`+regexp.QuoteMeta(h)+`:\d+\s+RUNNING`).MatchString(nms)
			}
			if all || time.Now().After(deadline) {
				break
			}
			time.Sleep(5 * time.Second)
		}
		report, _ := exec.CommandContext(ctx, "docker", "exec", "-e", "HADOOP_USER_NAME=hdfs", "-e", "HADOOP_CONF_DIR=/cb-conf", nameNode,
			"/opt/hadoop/bin/hdfs", "dfsadmin", "-report", "-live").CombinedOutput()
		for _, h := range want {
			ctr := node(h)
			if ctr == "" {
				t.Errorf("no node %s", h)
				continue
			}
			ip := ipOf(ctr)
			if got := hostname(ctr); got != h {
				t.Errorf("%s's host name is %q", h, got)
			}
			if got := resolve(master, h); ip == "" || got != ip {
				t.Errorf("%s from the master: %q; its address is %q", h, got, ip)
			}
			if prev, ok := addrs[h]; ok && prev != ip {
				t.Errorf("%s moved from %s to %s", h, prev, ip)
			}
			addrs[h] = ip
			if !regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(h) + `:\d+\s+RUNNING`).MatchString(nms) {
				t.Errorf("no NodeManager RUNNING as %s:\n%s", h, nms)
			}
			secondary := strings.Contains(h, "-sw-")
			hasDN := strings.Contains(string(report), "Hostname: "+h+"\n")
			if secondary && hasDN {
				t.Errorf("the secondary worker %s runs a DataNode:\n%s", h, report)
			}
			if !secondary && !hasDN {
				t.Errorf("the primary worker %s's DataNode is not live:\n%s", h, report)
			}
		}
		for _, h := range gone {
			if got := resolve(master, h); got != "" {
				t.Errorf("%s resolves from the master, to %s", h, got)
			}
			if ctr := node(h); ctr != "" {
				t.Errorf("%s has a node, %s", h, ctr)
			}
		}
	}
	check([]string{name + "-w-0", name + "-w-1", name + "-sw-0"}, []string{name + "-w-2"})

	resize := func(path string, cfg *dataprocpb.ClusterConfig) *dataprocpb.Cluster {
		t.Helper()
		op, err := cc.UpdateCluster(ctx, &dataprocpb.UpdateClusterRequest{ProjectId: project, Region: region, ClusterName: name,
			Cluster: &dataprocpb.Cluster{Config: cfg}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}}})
		if err != nil {
			t.Fatalf("UpdateCluster %s: %v", path, err)
		}
		c, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("UpdateCluster %s: %v", path, err)
		}
		return c
	}
	// A secondary worker more: -sw-1; the primary workers stay as they
	// were.
	c := resize("config.secondary_worker_config.num_instances", &dataprocpb.ClusterConfig{SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 2}})
	if got := strings.Join(c.GetConfig().GetSecondaryWorkerConfig().GetInstanceNames(), ","); got != name+"-sw-0,"+name+"-sw-1" {
		t.Errorf("secondaryWorkerConfig.instanceNames after its resize: %s", got)
	}
	check([]string{name + "-w-0", name + "-w-1", name + "-sw-0", name + "-sw-1"}, []string{name + "-w-2"})
	// A primary worker more: -w-2; the secondary workers keep their names
	// and addresses.
	resize("config.worker_config.num_instances", &dataprocpb.ClusterConfig{WorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 3}})
	check([]string{name + "-w-0", name + "-w-1", name + "-w-2", name + "-sw-0", name + "-sw-1"}, nil)
	// No secondary worker: the -sw- nodes go, the primaries stay.
	c = resize("config.secondary_worker_config.num_instances", &dataprocpb.ClusterConfig{SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 0}})
	if n := len(c.GetConfig().GetSecondaryWorkerConfig().GetInstanceNames()); n != 0 {
		t.Errorf("secondaryWorkerConfig.instanceNames after the resize to 0: %v", c.GetConfig().GetSecondaryWorkerConfig().GetInstanceNames())
	}
	check([]string{name + "-w-0", name + "-w-1", name + "-w-2"}, []string{name + "-sw-0", name + "-sw-1"})
}
