//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
)

// dataprocHADriverPySpark, the YARN application argv[1], prints its
// driver's host, runs one action, creates the HDFS file argv[2].argv[1],
// waits for the HDFS file argv[2] and runs another; with argv[3], it
// writes the second's result there in HDFS (a cluster mode driver's
// output is not the job's).
const dataprocHADriverPySpark = `import sys, time
from pyspark.sql import SparkSession
spark = SparkSession.builder.appName(sys.argv[1]).getOrCreate()
sc = spark.sparkContext
print("DRIVER", sc.getConf().get("spark.driver.host", ""), flush=True)
print("BEFORE", sc.parallelize(range(100), 2).map(lambda x: x * 2).sum(), flush=True)
jvm = sc._jvm
path = jvm.org.apache.hadoop.fs.Path(sys.argv[2])
fs = path.getFileSystem(sc._jsc.hadoopConfiguration())
fs.create(jvm.org.apache.hadoop.fs.Path(sys.argv[2] + "." + sys.argv[1])).close()
deadline = time.time() + 1500
while not fs.exists(path) and time.time() < deadline:
    time.sleep(3)
after = sc.parallelize(range(100), 2).map(lambda x: x * 3).sum()
print("AFTER", after, flush=True)
if len(sys.argv) > 3:
    sc.parallelize(["AFTER %d" % after], 1).saveAsTextFile(sys.argv[3])
spark.stop()
`

// TestDataprocHAJobDrivers (#2296): on a High Availability cluster a
// Jobs API job's driver runs on a master, and, as Google's High
// Availability page has it, jobs submitted through the Jobs API "will
// still be terminated on failure of the master node that runs the
// corresponding job driver programs"; a job survives the failure when it
// runs "without a synchronous driver" or its driver "inside a YARN
// container", or when it is restartable (Restartable jobs: restarted
// after "unexpected Compute Engine virtual machine reboots"). Through
// the official Go clients, with three PySpark jobs waiting on a file:
//
//   - a client mode job's driver is on -m-0 (spark.driver.host); -m-0
//     stops, as its VM would, and the job is ERROR, a signal having ended
//     its driver;
//   - a restartable one (scheduling.maxFailuresPerHour 1) on -m-0 is
//     ATTEMPT_FAILURE and runs again on -m-1, the first master running,
//     and ends DONE;
//   - a cluster mode one with spark.yarn.submit.waitAppCompletion false
//     is DONE once submitted, its YARN application goes on across -m-0's
//     stop and writes its result to HDFS.
//
// -m-0's stop also stops nn0 and rm0: hdfs haadmin and yarn rmadmin
// report nn1 and another ResourceManager active. Once -m-0 is back, nn0
// and rm0 are standbys and a new job's driver is on -m-0 again.
//
// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.JobController/SubmitJob, google.cloud.dataproc.v1.JobController/GetJob
func TestDataprocHAJobDrivers(t *testing.T) {
	h, addr, project := dataprocEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	suffix := dataprocSuffix(h, 26)
	d := newDataprocHDFSClients(t, ctx, h, addr, project, suffix)
	bh := bucket(t, h, d.sc)
	name := "hadrv-" + suffix
	y := newYARNHA(t, ctx, h, d, project, name, &dataprocpb.ClusterConfig{SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2"}})
	m0, m1 := y.masters[0], y.masters[1]
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn0"); !strings.Contains(out, "active") {
		t.Fatalf("nn0 on the new cluster: %s", out)
	}
	y.threeRMs()

	main := dataprocPut(t, ctx, bh, "hadrv/driver.py", dataprocHADriverPySpark)
	// Small containers, so the three applications run side by side on
	// the two workers.
	small := map[string]string{"spark.executor.instances": "1", "spark.executor.memory": "512m"}
	submit := func(id string, extra map[string]string, sched *dataprocpb.JobScheduling, args ...string) {
		t.Helper()
		props := map[string]string{}
		for k, v := range small {
			props[k] = v
		}
		for k, v := range extra {
			props[k] = v
		}
		if _, err := d.jc.SubmitJob(ctx, &dataprocpb.SubmitJobRequest{ProjectId: project, Region: dataprocHDFSRegion, Job: &dataprocpb.Job{
			Placement: &dataprocpb.JobPlacement{ClusterName: name}, Reference: &dataprocpb.JobReference{JobId: id}, Scheduling: sched,
			TypeJob: &dataprocpb.Job_PysparkJob{PysparkJob: &dataprocpb.PySparkJob{MainPythonFileUri: main, Args: args, Properties: props}}}}); err != nil {
			t.Fatalf("SubmitJob %s: %v", id, err)
		}
	}
	plain, restartable, clusterMode := "hadrv-client-"+suffix, "hadrv-restart-"+suffix, "hadrv-cluster-"+suffix
	submit(plain, nil, nil, "hadrv-client", "/tmp/hadrv-go")
	submit(restartable, nil, &dataprocpb.JobScheduling{MaxFailuresPerHour: 1}, "hadrv-restart", "/tmp/hadrv-go")
	submit(clusterMode, map[string]string{"spark.submit.deployMode": "cluster",
		"spark.yarn.submit.waitAppCompletion": "false", "spark.driver.memory": "512m"}, nil, "hadrv-cluster", "/tmp/hadrv-go", "/tmp/hadrv-cluster-out")

	// The cluster mode job is DONE once YARN has its application.
	cm, err := dataprocWaitJob(ctx, d.jc, project, dataprocHDFSRegion, clusterMode)
	if err != nil || cm.GetStatus().GetState() != dataprocpb.JobStatus_DONE {
		t.Fatalf("the cluster mode job without waitAppCompletion: %v %v\n%s", cm.GetStatus(), err,
			dataprocGSText(t, ctx, d.sc, cm.GetDriverOutputResourceUri()))
	}
	// A cluster mode application is named before the script runs: the
	// job's spark-submit --name.
	clusterApp := y.runningApp(clusterMode)
	// Each job's first action done: its file in HDFS.
	deadline := time.Now().Add(10 * time.Minute)
	for {
		out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-ls", "/tmp")
		if strings.Contains(out, "/tmp/hadrv-go.hadrv-client") && strings.Contains(out, "/tmp/hadrv-go.hadrv-restart") &&
			strings.Contains(out, "/tmp/hadrv-go.hadrv-cluster") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the jobs' first actions: %s", out)
		}
		time.Sleep(5 * time.Second)
	}

	// -m-0 stops, as its VM would.
	start := y.stopNode(m0)

	// The client mode job, its driver on -m-0, is terminated.
	j, err := dataprocWaitJob(ctx, d.jc, project, dataprocHDFSRegion, plain)
	if err != nil {
		t.Fatalf("job %s: %v", plain, err)
	}
	out := dataprocGSText(t, ctx, d.sc, j.GetDriverOutputResourceUri())
	if j.GetStatus().GetState() != dataprocpb.JobStatus_ERROR || !strings.Contains(j.GetStatus().GetDetails(), "Driver received SIGTERM/SIGKILL signal") ||
		!strings.Contains(out, "DRIVER "+m0+"\n") || !strings.Contains(out, "BEFORE 9900") || strings.Contains(out, "AFTER") {
		t.Fatalf("the client mode job once -m-0 stopped: %v\n%s", j.GetStatus(), out)
	}

	// The restartable job failed an attempt and runs again, on -m-1.
	deadline = time.Now().Add(5 * time.Minute)
	for {
		r, err := d.jc.GetJob(ctx, &dataprocpb.GetJobRequest{ProjectId: project, Region: dataprocHDFSRegion, JobId: restartable})
		if err != nil {
			t.Fatal(err)
		}
		failed := false
		for _, s := range r.GetStatusHistory() {
			if s.GetState() == dataprocpb.JobStatus_ATTEMPT_FAILURE && strings.Contains(s.GetDetails(), "Driver received SIGTERM/SIGKILL signal") {
				failed = true
			}
		}
		if failed && r.GetStatus().GetState() == dataprocpb.JobStatus_RUNNING {
			break
		}
		if r.GetDone() || time.Now().After(deadline) {
			t.Fatalf("the restartable job once -m-0 stopped: %v %v", r.GetStatus(), r.GetStatusHistory())
		}
		time.Sleep(3 * time.Second)
	}

	// HDFS and YARN fail over: nn1 and a ResourceManager of -m-1 or -m-2.
	deadline = time.Now().Add(3 * time.Minute)
	for {
		out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn1")
		if strings.Contains(out, "active") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("nn1 after -m-0 stopped: %s", out)
		}
		time.Sleep(5 * time.Second)
	}
	y.failoverFrom(m0)
	y.gatewayFollows("")

	// The file the jobs wait for: the restartable job's second attempt
	// and the cluster mode job's application finish.
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-touchz", "/tmp/hadrv-go")
	r, err := dataprocWaitJob(ctx, d.jc, project, dataprocHDFSRegion, restartable)
	if err != nil {
		t.Fatalf("job %s: %v", restartable, err)
	}
	first := dataprocGSText(t, ctx, d.sc, r.GetDriverOutputResourceUri()+".000000000")
	second := dataprocGSText(t, ctx, d.sc, r.GetDriverOutputResourceUri()+".000000001")
	if r.GetStatus().GetState() != dataprocpb.JobStatus_DONE || !strings.Contains(first, "DRIVER "+m0+"\n") ||
		!strings.Contains(second, "DRIVER "+m1+"\n") || !strings.Contains(second, "AFTER 14850") {
		t.Fatalf("the restartable job: %v\nattempt 0:\n%s\nattempt 1:\n%s", r.GetStatus(), first, second)
	}
	deadline = time.Now().Add(5 * time.Minute)
	for {
		var got struct {
			App yarnApp `json:"app"`
		}
		code, body := y.get(y.yarnUI, "/ws/v1/cluster/apps/"+clusterApp.ID, "", "", &got)
		if got.App.State == "FINISHED" {
			if got.App.Final != "SUCCEEDED" {
				t.Fatalf("the cluster mode job's application: %s", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster mode job's application = %d %.500s\n%s", code, body, dataprocAppLogs(ctx, y.uuid, clusterApp.ID))
		}
		time.Sleep(5 * time.Second)
	}
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-cat", "/tmp/hadrv-cluster-out/part-*"); !strings.Contains(out, "AFTER 14850") {
		t.Errorf("the cluster mode job's result: %s", out)
	}

	// -m-0 back: nn0 and its ResourceManager are standbys, and a job's
	// driver runs on -m-0 again.
	start()
	deadline = time.Now().Add(5 * time.Minute)
	for {
		out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getAllServiceState")
		st, rmOut := y.rmStates()
		a, s := rmActiveOf(st)
		if strings.Contains(out, m0+":8020") && strings.Contains(out, m1+":8020") && strings.Count(out, "active") == 1 &&
			strings.Count(out, "standby") == 1 && len(st) == 3 && a != "" && a != m0 && s == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the NameNodes and ResourceManagers once -m-0 is back: %s\n%s", out, rmOut)
		}
		time.Sleep(10 * time.Second)
	}
	if out := d.hadoop(h, name, dataprocpb.JobStatus_DONE, haAdmin, "-getServiceState", "nn0"); !strings.Contains(out, "standby") {
		t.Errorf("nn0 once -m-0 is back: %s", out)
	}
	again := dataprocRunJob(t, ctx, d.jc, project, dataprocHDFSRegion, &dataprocpb.Job{Placement: &dataprocpb.JobPlacement{ClusterName: name},
		Reference: &dataprocpb.JobReference{JobId: "hadrv-again-" + suffix},
		TypeJob:   &dataprocpb.Job_PysparkJob{PysparkJob: &dataprocpb.PySparkJob{MainPythonFileUri: main, Args: []string{"hadrv-again", "/tmp/hadrv-go"}, Properties: small}}})
	if out := dataprocGSText(t, ctx, d.sc, again.GetDriverOutputResourceUri()); again.GetStatus().GetState() != dataprocpb.JobStatus_DONE ||
		!strings.Contains(out, "DRIVER "+m0+"\n") || !strings.Contains(out, "AFTER 14850") {
		t.Errorf("a job once -m-0 is back: %v\n%s", again.GetStatus(), out)
	}
}

// dataprocAppLogs are the last lines of a YARN application's container
// logs on the cluster's NodeManagers, for a failure's message.
func dataprocAppLogs(ctx context.Context, uuid, app string) string {
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", "{{.Names}}", "--filter", "label=cloudburrow.dataproc.cluster="+uuid).Output()
	if err != nil {
		return "docker ps: " + err.Error()
	}
	var b strings.Builder
	for _, n := range strings.Fields(string(out)) {
		if !strings.HasSuffix(n, "-nm") {
			continue
		}
		logs, _ := exec.CommandContext(ctx, "docker", "exec", n, "sh", "-c",
			"for f in /tmp/yarn-logs/"+app+"/*/stderr /tmp/yarn-logs/"+app+"/*/stdout; do [ -f \"$f\" ] && echo \"-- $f\" && tail -n 60 \"$f\"; done").CombinedOutput()
		fmt.Fprintf(&b, "== %s\n%s\n", n, logs)
	}
	return b.String()
}
