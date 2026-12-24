//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const rmAdmin = "org.apache.hadoop.yarn.client.cli.RMAdminCLI"

// rmHAState is one line of `yarn rmadmin -getAllServiceState`:
// HOST:PORT and the ResourceManager's state.
var rmHAState = regexp.MustCompile(`(?m)^(\S+):8033\s+(active|standby)\s*$`)

// dataprocRMHAPySpark runs one Spark action, waits for the HDFS file
// argv[1], and runs another: a YARN application that lives across a
// ResourceManager failover.
const dataprocRMHAPySpark = `import sys, time
from pyspark.sql import SparkSession
spark = SparkSession.builder.appName("rmha").getOrCreate()
sc = spark.sparkContext
print("APP", sc.applicationId, flush=True)
print("BEFORE", sc.parallelize(range(100), 4).map(lambda x: x * 2).sum(), flush=True)
path = sc._jvm.org.apache.hadoop.fs.Path(sys.argv[1])
fs = path.getFileSystem(sc._jsc.hadoopConfiguration())
deadline = time.time() + 1500
while not fs.exists(path) and time.time() < deadline:
    time.sleep(3)
print("AFTER", sc.parallelize(range(100), 4).map(lambda x: x * 3).sum(), flush=True)
spark.stop()
`

// yarnHA is a High Availability cluster's YARN, through the official
// clients and the Component Gateway.
type yarnHA struct {
	t       *testing.T
	ctx     context.Context
	h       *Harness
	d       *dataprocHDFSClients
	name    string
	uuid    string
	yarnUI  string
	masters []string
}

type yarnApp struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
	Final string `json:"finalStatus"`
}

// get GETs base+path, as user (basic auth with password) when set, and
// decodes a 200's JSON into v.
func (y *yarnHA) get(base, path, user, password string, v any) (int, string) {
	req, _ := http.NewRequestWithContext(y.ctx, http.MethodGet, strings.TrimSuffix(base, "/")+path, nil)
	req.Header.Set("Accept", "application/json")
	if user != "" {
		req.SetBasicAuth(user, password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if v != nil && resp.StatusCode == http.StatusOK {
		_ = json.Unmarshal(b, v)
	}
	return resp.StatusCode, string(b)
}

// rmStates are the ResourceManagers' states by master, from yarn rmadmin
// run as a Hadoop job.
func (y *yarnHA) rmStates() (map[string]string, string) {
	out := y.d.hadoop(y.h, y.name, dataprocpb.JobStatus_DONE, rmAdmin, "-getAllServiceState")
	st := map[string]string{}
	for _, m := range rmHAState.FindAllStringSubmatch(out, -1) {
		st[m[1]] = m[2]
	}
	return st, out
}

func rmActiveOf(st map[string]string) (string, int) {
	active, standby := "", 0
	for host, s := range st {
		if s == "active" {
			active = host
		} else {
			standby++
		}
	}
	return active, standby
}

// threeRMs checks one active and two standby ResourceManagers, one on
// each master, and returns the active one's master.
func (y *yarnHA) threeRMs() string {
	y.t.Helper()
	st, out := y.rmStates()
	active, standby := rmActiveOf(st)
	if len(st) != 3 || active == "" || standby != 2 {
		y.t.Fatalf("the ResourceManagers' states: %s", out)
	}
	for _, m := range y.masters {
		if _, ok := st[m]; !ok {
			y.t.Fatalf("no ResourceManager on %s: %s", m, out)
		}
	}
	return active
}

// failoverFrom waits, once active's master stopped, for another
// ResourceManager to be active, and returns its master.
func (y *yarnHA) failoverFrom(active string) string {
	y.t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		st, out := y.rmStates()
		next, _ := rmActiveOf(st)
		if next != "" && next != active {
			return next
		}
		if time.Now().After(deadline) {
			y.t.Fatalf("the ResourceManagers once %s stopped: %s", active, out)
		}
		time.Sleep(5 * time.Second)
	}
}

// rejoined waits, once stopped's master is back, for its ResourceManager
// to be a standby beside the active one on next.
func (y *yarnHA) rejoined(stopped, next string) {
	y.t.Helper()
	deadline := time.Now().Add(6 * time.Minute)
	for {
		st, out := y.rmStates()
		a, s := rmActiveOf(st)
		if len(st) == 3 && a == next && s == 2 {
			return
		}
		if time.Now().After(deadline) {
			y.t.Fatalf("the ResourceManagers once %s is back: %s", stopped, out)
		}
		time.Sleep(10 * time.Second)
	}
}

// gatewayFollows waits for the Component Gateway's YARN ResourceManager
// link to reach an active ResourceManager with ZKRMStateStore and both
// NodeManagers, and app (when set) RUNNING in it.
func (y *yarnHA) gatewayFollows(app string) {
	y.t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		var info struct {
			Cluster struct {
				HAState string `json:"haState"`
				Store   string `json:"rmStateStoreName"`
			} `json:"clusterInfo"`
		}
		var metrics struct {
			Metrics struct {
				Active int `json:"activeNodes"`
			} `json:"clusterMetrics"`
		}
		var got struct {
			App yarnApp `json:"app"`
		}
		c1, b1 := y.get(y.yarnUI, "/ws/v1/cluster/info", "", "", &info)
		c2, b2 := y.get(y.yarnUI, "/ws/v1/cluster/metrics", "", "", &metrics)
		c3, b3 := 0, ""
		if app != "" {
			c3, b3 = y.get(y.yarnUI, "/ws/v1/cluster/apps/"+app, "", "", &got)
		}
		if info.Cluster.HAState == "ACTIVE" && strings.HasSuffix(info.Cluster.Store, "ZKRMStateStore") &&
			metrics.Metrics.Active == 2 && (app == "" || got.App.State == "RUNNING") {
			return
		}
		if time.Now().After(deadline) {
			// The nodes the new active one knows, in every state, and the
			// NodeManagers' last lines: which one did not re-register, and why (#2248).
			c4, b4 := y.get(y.yarnUI, "/ws/v1/cluster/nodes?states=NEW,RUNNING,UNHEALTHY,DECOMMISSIONED,LOST,REBOOTED,DECOMMISSIONING,SHUTDOWN", "", "", nil)
			y.t.Fatalf("the new active ResourceManager through the gateway: %d %.300s; %d %s; %d %.500s; nodes %d %.2000s\n%s",
				c1, b1, c2, b2, c3, b3, c4, b4, dataprocNodeManagerLogs(y.ctx, y.uuid))
		}
		time.Sleep(5 * time.Second)
	}
}

// runningApp waits for the RUNNING YARN application named appName.
func (y *yarnHA) runningApp(appName string) yarnApp {
	y.t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for {
		var apps struct {
			Apps struct {
				App []yarnApp `json:"app"`
			} `json:"apps"`
		}
		code, body := y.get(y.yarnUI, "/ws/v1/cluster/apps?states=RUNNING", "", "", &apps)
		for _, a := range apps.Apps.App {
			if a.Name == appName {
				return a
			}
		}
		if time.Now().After(deadline) {
			// Every application, in any state, and the scheduler's queue.
			c2, all := y.get(y.yarnUI, "/ws/v1/cluster/apps", "", "", nil)
			c3, sched := y.get(y.yarnUI, "/ws/v1/cluster/scheduler", "", "", nil)
			y.t.Fatalf("YARN application %s = %d %.800s; all %d %.4000s; scheduler %d %.2000s", appName, code, body, c2, all, c3, sched)
		}
		time.Sleep(5 * time.Second)
	}
}

// newYARNHA creates a High Availability cluster with two workers and the
// Component Gateway, config's other fields set.
func newYARNHA(t *testing.T, ctx context.Context, h *Harness, d *dataprocHDFSClients, project, name string, config *dataprocpb.ClusterConfig) *yarnHA {
	t.Helper()
	config.EndpointConfig = &dataprocpb.EndpointConfig{EnableHttpPortAccess: true}
	config.MasterConfig = &dataprocpb.InstanceGroupConfig{NumInstances: 3}
	config.WorkerConfig = &dataprocpb.InstanceGroupConfig{NumInstances: 2}
	up := dataprocClusterUp(t, ctx, h, d.cc, project, dataprocHDFSRegion, &dataprocpb.Cluster{ProjectId: project, ClusterName: name, Config: config})
	got, err := d.cc.GetCluster(ctx, &dataprocpb.GetClusterRequest{ProjectId: project, Region: dataprocHDFSRegion, ClusterName: name})
	if err != nil {
		t.Fatal(err)
	}
	yarnUI := got.GetConfig().GetEndpointConfig().GetHttpPorts()["YARN ResourceManager"]
	if !strings.HasPrefix(yarnUI, "http") || !strings.Contains(yarnUI, "/component-gateway/") {
		t.Fatalf("httpPorts: %v", got.GetConfig().GetEndpointConfig().GetHttpPorts())
	}
	return &yarnHA{t: t, ctx: ctx, h: h, d: d, name: name, uuid: up.GetClusterUuid(), yarnUI: yarnUI,
		masters: []string{name + "-m-0", name + "-m-1", name + "-m-2"}}
}

// stopNode stops a node's containers, as its VM stops, and returns a
// function starting them again (also run at the test's end). As a VM's
// shutdown does, its daemons stop before its network goes: their
// clients see their connections closed (a NameNode's HDFS clients fail
// over at once), not a peer that stopped answering, which an HDFS client
// waits out for TCP's retransmission timeout (ipc.client.rpc-timeout.ms
// is 0).
func (y *yarnHA) stopNode(host string) func() {
	y.t.Helper()
	node := dataprocNodeContainers(y.t, y.ctx, y.uuid, host)
	dockerRun(y.t, y.ctx, append([]string{"stop", "-t", "2"}, node[1:]...)...)
	dockerRun(y.t, y.ctx, "stop", "-t", "2", node[0])
	stopped := true
	y.t.Cleanup(func() {
		if stopped {
			_ = exec.CommandContext(y.h.Context(), "docker", append([]string{"start"}, node...)...).Run()
		}
	})
	return func() {
		y.t.Helper()
		dockerRun(y.t, y.ctx, append([]string{"start"}, node...)...)
		stopped = false
	}
}

// TestDataprocYARNHighAvailability (#2189): a High Availability cluster
// (masterConfig.numInstances 3) runs a YARN ResourceManager on every
// master, as Google's High Availability page documents ("all masters run
// ResourceManager"), with ZooKeeper-based automatic failover, and, with
// RANGER, Ranger's YARN plugin in each. Through the official Go clients:
// yarn rmadmin (a Hadoop job) reports one active and two standby
// ResourceManagers on -m-0, -m-1 and -m-2; Ranger's Admin server lists the
// yarn-dataproc plugin of each master; when the active ResourceManager's
// master stops, as a VM stops, another ResourceManager becomes active, the
// NodeManagers register with it and the Component Gateway's YARN
// ResourceManager link follows it. Once the master is back, its
// ResourceManager is a standby, and a yarn-dataproc deny policy is
// enforced by the active ResourceManager on another master.
// TestDataprocYARNHighAvailabilityJobs has a job across the failover
// (#2254: the two were one test of 485 s).
//
// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.ClusterController/GetCluster, google.cloud.dataproc.v1.JobController/SubmitJob, google.cloud.dataproc.v1.JobController/GetJob
func TestDataprocYARNHighAvailability(t *testing.T) {
	h, addr, project := dataprocEnv(t)
	kmsAddr := h.Endpoint(EnvKMS)
	if kmsAddr == "" {
		t.Skip("Cloud KMS is not served: RANGER's admin password is KMS-encrypted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	suffix := dataprocSuffix(h, 26)
	d := newDataprocHDFSClients(t, ctx, h, addr, project, suffix)
	bh := bucket(t, h, d.sc)

	// RANGER's admin password, encrypted with a Cloud KMS key.
	kc, err := kms.NewKeyManagementClient(ctx, option.WithEndpoint(kmsAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kc.Close() })
	parent := "projects/" + project + "/locations/global"
	ring := "rmha-" + suffix
	if _, err := kc.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: parent, KeyRingId: ring}); err != nil {
		t.Fatalf("CreateKeyRing: %v", err)
	}
	key, err := kc.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: parent + "/keyRings/" + ring, CryptoKeyId: "ranger",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatalf("CreateCryptoKey: %v", err)
	}
	const password = "Ranger2189x"
	enc, err := kc.Encrypt(ctx, &kmspb.EncryptRequest{Name: key.GetName(), Plaintext: []byte(password + "\n")})
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	pw := bh.Object("rmha/admin-password.encrypted").NewWriter(ctx)
	if _, err := pw.Write(enc.GetCiphertext()); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}

	name := "rmha-" + suffix
	y := newYARNHA(t, ctx, h, d, project, name, &dataprocpb.ClusterConfig{
		SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2",
			OptionalComponents: []dataprocpb.Component{dataprocpb.Component_SOLR, dataprocpb.Component_RANGER},
			Properties: map[string]string{"dataproc:ranger.kms.key.uri": key.GetName(),
				"dataproc:ranger.admin.password.uri": "gs://" + bh.BucketName() + "/rmha/admin-password.encrypted"}}})
	got, err := d.cc.GetCluster(ctx, &dataprocpb.GetClusterRequest{ProjectId: project, Region: dataprocHDFSRegion, ClusterName: name})
	if err != nil {
		t.Fatal(err)
	}
	rangerUI := got.GetConfig().GetEndpointConfig().GetHttpPorts()["Ranger"]
	if !strings.HasPrefix(rangerUI, "http") {
		t.Fatalf("httpPorts: %v", got.GetConfig().GetEndpointConfig().GetHttpPorts())
	}
	masters := y.masters
	active := y.threeRMs()

	// Ranger's YARN plugin in every ResourceManager: each master's
	// yarn-dataproc plugin has its policies from the Admin server.
	deadline := time.Now().Add(5 * time.Minute)
	for {
		var infos struct {
			List []struct {
				Service string `json:"serviceName"`
				Host    string `json:"hostName"`
				App     string `json:"appType"`
			} `json:"pluginInfoList"`
		}
		code, body := y.get(rangerUI, "/service/plugins/plugins/info", "admin", password, &infos)
		hosts := map[string]bool{}
		for _, p := range infos.List {
			if p.Service == "yarn-dataproc" && p.App == "yarn" {
				hosts[p.Host] = true
			}
		}
		if hosts[masters[0]] && hosts[masters[1]] && hosts[masters[2]] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Ranger's YARN plugins = %d %.1500s", code, body)
		}
		time.Sleep(10 * time.Second)
	}

	// The active ResourceManager's master stops, as its VM would: another
	// one becomes active, and the gateway's link follows it.
	start := y.stopNode(active)
	next := y.failoverFrom(active)
	y.gatewayFollows("")

	// The master back: its ResourceManager rejoins as a standby.
	start()
	y.rejoined(active, next)

	// The active ResourceManager, on another master than before, enforces
	// a yarn-dataproc deny policy with its Ranger plugin.
	rest := func(method, path string, body any) (int, string) {
		bs, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(rangerUI, "/")+path, bytes.NewReader(bs))
		req.SetBasicAuth("admin", password)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	deadline = time.Now().Add(5 * time.Minute)
	for {
		code, body := rest(http.MethodPost, "/service/public/v2/api/policy", map[string]any{"service": "yarn-dataproc",
			"name": "cb-rmha-deny", "isEnabled": true,
			"resources": map[string]any{"queue": map[string]any{"values": []string{"root.default"}}},
			"denyPolicyItems": []any{map[string]any{"users": []string{"root"}, "accesses": []any{
				map[string]any{"type": "submit-app", "isAllowed": true}, map[string]any{"type": "admin-queue", "isAllowed": true}}}}})
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("create the YARN deny policy = %d %.500s", code, body)
		}
		time.Sleep(10 * time.Second)
	}
	in := dataprocPut(t, ctx, bh, "rmha/in/words.txt", dataprocWords)
	var refusal string
	for i := 0; i < 8; i++ {
		d.n++
		j := dataprocRunJob(t, ctx, d.jc, project, dataprocHDFSRegion, &dataprocpb.Job{Placement: &dataprocpb.JobPlacement{ClusterName: name},
			Reference: &dataprocpb.JobReference{JobId: fmt.Sprintf("rmha-wc%d-%s", d.n, suffix)},
			TypeJob: &dataprocpb.Job_HadoopJob{HadoopJob: &dataprocpb.HadoopJob{
				Driver: &dataprocpb.HadoopJob_MainJarFileUri{MainJarFileUri: "file:///usr/lib/hadoop-mapreduce/hadoop-mapreduce-examples.jar"},
				Args:   []string{"wordcount", strings.TrimSuffix(in, "words.txt"), fmt.Sprintf("gs://%s/rmha/wc%d", bh.BucketName(), i)}}}})
		refusal = dataprocGSText(t, ctx, d.sc, j.GetDriverOutputResourceUri())
		if j.GetStatus().GetState() == dataprocpb.JobStatus_ERROR && strings.Contains(refusal, "does not have permission to submit") {
			break
		}
		time.Sleep(10 * time.Second)
	}
	if !strings.Contains(refusal, "User root does not have permission to submit") || !strings.Contains(refusal, "to queue default") {
		t.Fatalf("a job the yarn-dataproc policy denies, on the ResourceManager of %s:\n%s", next, refusal)
	}
}

// TestDataprocYARNHighAvailabilityJobs (#2189, #2254): on a High
// Availability cluster, a PySpark job's YARN application keeps running
// when the active ResourceManager's master stops, as a VM stops: another
// ResourceManager becomes active, recovers the application (one attempt:
// its ApplicationMaster kept running; work-preserving recovery from
// ZKRMStateStore), the NodeManagers register with it, the Component
// Gateway's YARN ResourceManager link follows it, and the job ends DONE.
// (TestDataprocYARNHighAvailability has the master's ResourceManager
// rejoining as a standby once it is back.) The job's
// driver runs on -m-0 (#2296), so the master that stops is another one:
// when -m-0's ResourceManager is the active one, it is restarted first,
// as `systemctl restart hadoop-yarn-resourcemanager` would, and another
// takes over.
//
// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.ClusterController/GetCluster, google.cloud.dataproc.v1.JobController/SubmitJob, google.cloud.dataproc.v1.JobController/GetJob
func TestDataprocYARNHighAvailabilityJobs(t *testing.T) {
	h, addr, project := dataprocEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	suffix := dataprocSuffix(h, 26)
	d := newDataprocHDFSClients(t, ctx, h, addr, project, suffix)
	bh := bucket(t, h, d.sc)
	name := "rmhaj-" + suffix
	y := newYARNHA(t, ctx, h, d, project, name, &dataprocpb.ClusterConfig{SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2"}})
	active := y.threeRMs()
	if active == y.masters[0] {
		// -m-0 runs the job's driver: its ResourceManager restarted, one
		// on another master takes over and it rejoins as a standby.
		rm0 := ""
		for _, c := range dataprocNodeContainers(t, ctx, y.uuid, y.masters[0]) {
			if strings.HasSuffix(c, "-m-yarn") {
				rm0 = c
			}
		}
		if rm0 == "" {
			t.Fatalf("no ResourceManager container on %s", y.masters[0])
		}
		dockerRun(t, ctx, "restart", "-t", "2", rm0)
		active = y.failoverFrom(y.masters[0])
		y.rejoined(y.masters[0], active)
	}

	// A PySpark job, its first action run, waits for /tmp/rmha-go in HDFS.
	main := dataprocPut(t, ctx, bh, "rmha/survive.py", dataprocRMHAPySpark)
	jobID := "rmha-spark-" + suffix
	if _, err := d.jc.SubmitJob(ctx, &dataprocpb.SubmitJobRequest{ProjectId: project, Region: dataprocHDFSRegion, Job: &dataprocpb.Job{
		Placement: &dataprocpb.JobPlacement{ClusterName: name}, Reference: &dataprocpb.JobReference{JobId: jobID},
		TypeJob: &dataprocpb.Job_PysparkJob{PysparkJob: &dataprocpb.PySparkJob{MainPythonFileUri: main, Args: []string{"/tmp/rmha-go"}}}}}); err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	app := y.runningApp("rmha")

	// The active ResourceManager's master stops, as its VM would.
	y.stopNode(active)
	y.failoverFrom(active)
	// The gateway's link follows the new active ResourceManager, which
	// recovered the application and has both NodeManagers.
	y.gatewayFollows(app.ID)

	// The job goes on: its second action runs on the new active
	// ResourceManager's containers.
	d.hadoop(h, name, dataprocpb.JobStatus_DONE, fsShell, "-touchz", "/tmp/rmha-go")
	done, err := dataprocWaitJob(ctx, d.jc, project, dataprocHDFSRegion, jobID)
	if err != nil {
		t.Fatalf("job %s: %v", jobID, err)
	}
	driver := dataprocGSText(t, ctx, d.sc, done.GetDriverOutputResourceUri())
	if done.GetStatus().GetState() != dataprocpb.JobStatus_DONE || !strings.Contains(driver, "APP "+app.ID) ||
		!strings.Contains(driver, "BEFORE 9900") || !strings.Contains(driver, "AFTER 14850") {
		t.Fatalf("the PySpark job across the failover: %v\n%s", done.GetStatus(), driver)
	}
	var attempts struct {
		Attempts struct {
			Attempt []struct {
				ID int `json:"id"`
			} `json:"appAttempt"`
		} `json:"appAttempts"`
	}
	var final struct {
		App yarnApp `json:"app"`
	}
	if code, body := y.get(y.yarnUI, "/ws/v1/cluster/apps/"+app.ID, "", "", &final); final.App.State != "FINISHED" || final.App.Final != "SUCCEEDED" {
		t.Errorf("the application after the job = %d %.500s", code, body)
	}
	if code, body := y.get(y.yarnUI, "/ws/v1/cluster/apps/"+app.ID+"/appattempts", "", "", &attempts); len(attempts.Attempts.Attempt) != 1 {
		t.Errorf("the application's attempts (its ApplicationMaster kept running) = %d %.500s", code, body)
	}
}

// dataprocNodeManagerLogs are the last lines of the cluster's
// NodeManagers' logs, for a failure's message.
func dataprocNodeManagerLogs(ctx context.Context, uuid string) string {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}}", "--filter", "label=cloudburrow.dataproc.cluster="+uuid).Output()
	if err != nil {
		return "docker ps: " + err.Error()
	}
	var b strings.Builder
	for _, n := range strings.Fields(string(out)) {
		if !strings.HasSuffix(n, "-nm") {
			continue
		}
		logs, _ := exec.CommandContext(ctx, "docker", "logs", "--tail", "40", n).CombinedOutput()
		fmt.Fprintf(&b, "== %s\n%s\n", n, logs)
	}
	return b.String()
}
