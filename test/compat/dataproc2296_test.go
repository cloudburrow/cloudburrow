//go:build compat

package compat

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
)

// TestDataprocHDFSHAStoppedMasters (#2296): HDFS High Availability on a
// fresh High Availability cluster keeps working while masters are
// stopped, as Google's High Availability page has it: the JournalNodes'
// quorum is two of the three masters', and the ZKFailoverControllers fail
// the NameNodes over. A stopped Compute Engine VM keeps its internal IP
// address and its internal DNS name; Hadoop 3.3.6's NameNode refuses a
// JournalNode whose name does not resolve as it becomes active, and shut
// down where the name went with the stopped master.
//
//  1. -m-2 (a JournalNode and a ZooKeeper server, no NameNode) stops for
//     longer than the JVM keeps a name it resolved (30 s): HDFS reads and
//     writes through the nameservice, and a graceful failover makes nn1
//     active, its shared edits on the two JournalNodes left.
//  2. -m-2 back, -m-1 (the active NameNode's node) stops: ZooKeeper's
//     election makes the standby nn0 active, and clients of the nameservice
//     read what was written and write more.
//
// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.JobController/SubmitJob
func TestDataprocHDFSHAStoppedMasters(t *testing.T) {
	h, addr, project := dataprocEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	suffix := dataprocSuffix(h, 26)
	d := newDataprocHDFSClients(t, ctx, h, addr, project, suffix)
	name := "hastop-" + suffix
	up := dataprocClusterUp(t, ctx, h, d.cc, project, dataprocHDFSRegion, &dataprocpb.Cluster{ProjectId: project, ClusterName: name,
		Config: &dataprocpb.ClusterConfig{SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2"},
			MasterConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 3},
			WorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 2}}})
	uuid := up.GetClusterUuid()
	ns := "hdfs://" + name

	// On a failure, every master's containers' logs (NameNode, ZKFC,
	// JournalNode, ZooKeeper) before the cluster is deleted.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, m := range []string{"-m-0", "-m-1", "-m-2"} {
			for _, ctr := range dataprocNodeContainers(t, c, uuid, name+m) {
				out, _ := exec.CommandContext(c, "docker", "logs", "--tail", "150", ctr).CombinedOutput()
				t.Logf("docker logs --tail 150 %s:\n%s", ctr, out)
			}
		}
	})

	in := dataprocPut(t, ctx, bucket(t, h, d.sc), "hastop/words.txt", dataprocWords)
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-mkdir", "-p", ns+"/data")
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cp", in, ns+"/data/words.txt")
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn0"); !strings.Contains(out, "active") {
		t.Fatalf("nn0 on the new cluster: %s", out)
	}
	// -m-0's NameNode container: haadmin as the hdfs superuser there.
	nn0 := ""
	for _, c := range dataprocNodeContainers(t, ctx, uuid, name+"-m-0") {
		if strings.HasSuffix(c, "-m-hdfs") {
			nn0 = c
		}
	}
	if nn0 == "" {
		t.Fatalf("no NameNode container on %s-m-0", name)
	}

	// 1. -m-2 stops, for longer than a resolved name stays cached.
	m2 := dataprocNodeContainers(t, ctx, uuid, name+"-m-2")
	dockerRun(t, ctx, append([]string{"stop", "-t", "2"}, m2...)...)
	time.Sleep(45 * time.Second)
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cat", ns+"/data/words.txt"); !strings.Contains(out, "cherry apple banana") {
		t.Errorf("%s/data/words.txt with -m-2 stopped: %s", ns, out)
	}
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cp", ns+"/data/words.txt", ns+"/data/m2-stopped.txt")
	dockerRun(t, ctx, "exec", "-e", "HADOOP_USER_NAME=hdfs", "-e", "HADOOP_CONF_DIR=/cb-conf", nn0,
		"/opt/hadoop/bin/hdfs", "haadmin", "-failover", "nn0", "nn1")
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn1"); !strings.Contains(out, "active") {
		t.Fatalf("nn1 after the failover with -m-2 stopped: %s", out)
	}
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn0"); !strings.Contains(out, "standby") {
		t.Fatalf("nn0 after the failover with -m-2 stopped: %s", out)
	}
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cp", ns+"/data/words.txt", ns+"/data/nn1-active.txt")

	// -m-2 back: its JournalNode and ZooKeeper server answer again.
	dockerRun(t, ctx, append([]string{"start"}, m2...)...)
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := exec.CommandContext(ctx, "docker", "exec", nn0, "bash", "-c",
			"echo > /dev/tcp/"+name+"-m-2/8485 && echo > /dev/tcp/"+name+"-m-2/2181").Run()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("-m-2's JournalNode and ZooKeeper server once it is back: %v", err)
		}
		time.Sleep(3 * time.Second)
	}

	// 2. -m-1, the active NameNode's node, stops: the standby nn0 takes
	// over, and the nameservice reads and writes.
	m1 := dataprocNodeContainers(t, ctx, uuid, name+"-m-1")
	dockerRun(t, ctx, append([]string{"stop", "-t", "2"}, m1...)...)
	deadline = time.Now().Add(3 * time.Minute)
	for {
		out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn0")
		if strings.Contains(out, "active") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("nn0 after -m-1 stopped: %s", out)
		}
		time.Sleep(5 * time.Second)
	}
	for _, f := range []string{"words.txt", "m2-stopped.txt", "nn1-active.txt"} {
		if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cat", ns+"/data/"+f); !strings.Contains(out, "cherry apple banana") {
			t.Errorf("%s/data/%s after nn0 took over: %s", ns, f, out)
		}
	}
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cp", ns+"/data/words.txt", ns+"/data/nn0-took-over.txt")
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-ls", ns+"/data"); !strings.Contains(out, ns+"/data/nn0-took-over.txt") {
		t.Errorf("%s/data after nn0 took over: %s", ns, out)
	}
}
