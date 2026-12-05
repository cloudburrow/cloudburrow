//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/google/uuid"
	adbrest "google.golang.org/api/alloydb/v1"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// resetWorkloads (#2407) lists the instance namespace's objects of the
// kinds a database server runs as whose names mine selects, polling until
// none is left or within passes; it returns those left.
func resetWorkloads(t *testing.T, within time.Duration, mine func(short string) bool) []string {
	t.Helper()
	kc := strings.TrimSpace(os.Getenv(envKubeconfig))
	ns := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_NAMESPACE"))
	if ns == "" {
		ns = "cloudburrow"
	}
	deadline := time.Now().Add(within)
	for {
		var left []string
		for _, kind := range []string{"pods", "statefulsets", "deployments", "services", "persistentvolumeclaims"} {
			out, err := kubectlRun(kc, "", time.Minute, "-n", ns, "get", kind, "-o", "name")
			if err != nil {
				t.Fatalf("kubectl get %s: %v: %s", kind, err, out)
			}
			for _, n := range strings.Fields(out) {
				if mine(n[strings.Index(n, "/")+1:]) {
					left = append(left, n)
				}
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			return left
		}
		time.Sleep(3 * time.Second)
	}
}

// needKubeconfig skips without the instance's kubeconfig.
func needKubeconfig(t *testing.T) {
	t.Helper()
	if strings.TrimSpace(os.Getenv(envKubeconfig)) == "" {
		t.Skipf("%s is not set", envKubeconfig)
	}
}

// TestCloudSQLResetDuringAReadPoolReshape (#2407, #2405): a read pool's
// nodeCount raised from 1 to 3 through the official Go client, and the
// project reset (`/admin/reset?service=sqladmin&project=P`) while the new
// nodes start: once the reset returns, the reshape starts no node, and no
// pod, StatefulSet, Service or claim of the primary or of any pool node is
// left in the instance's namespace; both instances are gone from the API.
//
// The reset is a CloudBurrow admin operation Google has no counterpart
// of; the 404 is sql.instances.get's for an instance that does not exist.
func TestCloudSQLResetDuringAReadPoolReshape(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	control := h.Endpoint(EnvControl)
	needKubeconfig(t)
	svc := sqlAdminService(t, h)
	project := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	primary, pool := "rsp-"+suffix, "rsr-"+suffix
	defer deleteReadPoolInstance(t, svc, project, pool)
	defer deleteReadPoolInstance(t, svc, project, primary)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: "POSTGRES_17",
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	op, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: primary,
		InstanceType: "READ_POOL_INSTANCE", NodeCount: 1,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	mine := func(short string) bool { return strings.Contains(short, primary) || strings.Contains(short, pool) }
	before := resetWorkloads(t, 0, mine)
	if !strings.Contains(strings.Join(before, " "), pool) || !strings.Contains(strings.Join(before, " "), primary) {
		t.Fatalf("before the reshape, the instances' workloads = %v: want the primary's and the pool node's", before)
	}

	// The reshape: two nodes start, and the reset runs while they do.
	if _, err := svc.Instances.Patch(project, pool, &sqladmin.DatabaseInstance{NodeCount: 3}).Do(); err != nil {
		t.Fatalf("patch nodeCount 3: %v", err)
	}
	time.Sleep(3 * time.Second)
	if in, err := svc.Instances.Get(project, pool).Do(); err != nil || len(in.Nodes) == 3 && in.Nodes[2].State == "RUNNABLE" {
		t.Fatalf("the reshape ended before the reset: %+v, %v", in, err)
	}
	code, body := adminReset(t, control, "service=sqladmin&project="+project)
	if code != http.StatusOK {
		t.Fatalf("reset: %d %s", code, body)
	}
	for _, n := range []string{primary, pool} {
		if _, err := svc.Instances.Get(project, n).Do(); err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("instances.get %s after the project's reset = %v, want 404", n, err)
		}
	}
	if left := resetWorkloads(t, 4*time.Minute, mine); len(left) > 0 {
		t.Fatalf("after the project's reset, the namespace still holds %v", left)
	}
	// The reshape, cancelled, starts nothing afterwards.
	time.Sleep(20 * time.Second)
	if left := resetWorkloads(t, 0, mine); len(left) > 0 {
		t.Errorf("after the reset, the reshape started %v", left)
	}
}

// TestAlloyDBResetDuringAnAutoscale (#2407, #2405): a read pool of
// node_count 1 whose autoscaling schedule (official REST client) holds it
// at 3 nodes, and the project reset (`/admin/reset?service=alloydb&project=P`)
// while the autoscaler's resize starts them: once the reset returns, no
// pod, StatefulSet, Service or claim of the pool's nodes or of the primary
// is left in the instance's namespace, none starts afterwards, and the
// cluster is gone from the API.
//
// unverified: google.cloud.alloydb.v1.AlloyDBAdmin/GetCluster NOT_FOUND: a cluster removed by a project-scoped /admin/reset during an autoscale
// Docs re-read 2026-12-03, a CloudBurrow admin operation Google has no counterpart of: https://docs.cloud.google.com/alloydb/docs/instance-read-pool-scale
func TestAlloyDBResetDuringAnAutoscale(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	control := h.Endpoint(EnvControl)
	needKubeconfig(t)
	rs, err := adbrest.NewService(h.Context(), option.WithEndpoint("http://"+h.Endpoint(EnvAlloyDB)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("ars-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, iop); err != nil {
		t.Fatal(err)
	}
	pool := name + "/instances/pool"
	// node_count 1, the schedule's window open (every minute, an hour
	// long): the autoscaler resizes it to 3 on its next pass.
	cop, err := rs.Projects.Locations.Clusters.Instances.Create(name, &adbrest.Instance{InstanceType: "READ_POOL",
		MachineConfig: &adbrest.MachineConfig{CpuCount: 2},
		ReadPoolConfig: &adbrest.ReadPoolConfig{NodeCount: 1, AutoScalingConfig: &adbrest.AutoScalingConfig{
			Policy: &adbrest.Policy{Enabled: true, MaxNodeCount: 3},
			Schedules: []*adbrest.Schedule{{Name: "always", CronExpression: "* * * * *", DurationSec: 3600, MinNodeCount: 3,
				TimeZone: "America/New_York"}}}}}).InstanceId("pool").Context(ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	for !cop.Done {
		time.Sleep(2 * time.Second)
		if cop, err = rs.Projects.Locations.Operations.Get(cop.Name).Context(ctx).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if cop.Error != nil {
		t.Fatalf("create the pool: %v", cop.Error.Message)
	}
	prim, poolSrv := alloydb.ServerOf(name+"/instances/primary"), alloydb.ServerOf(pool)
	mine := func(short string) bool {
		for _, s := range []string{prim, poolSrv} {
			if short == s || strings.HasPrefix(short, s+"-") {
				return true
			}
		}
		return false
	}
	// The resize: reconciling, its nodes starting.
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		in, err := rs.Projects.Locations.Clusters.Instances.Get(pool).Context(ctx).Do()
		if err != nil {
			t.Fatal(err)
		}
		if in.Reconciling {
			break
		}
		if len(in.Nodes) == 3 {
			t.Fatalf("the resize ended before it was seen: %+v", in.Nodes)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the autoscaler did not resize the pool: %d nodes", len(in.Nodes))
		}
	}
	time.Sleep(3 * time.Second)
	if before := strings.Join(resetWorkloads(t, 0, mine), " "); !strings.Contains(before, poolSrv) || !strings.Contains(before, prim) {
		t.Fatalf("before the reset, the cluster's workloads = %s: want the primary's and the pool's", before)
	}
	code, body := adminReset(t, control, "service=alloydb&project="+project)
	if code != http.StatusOK {
		t.Fatalf("reset: %d %s", code, body)
	}
	if _, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after the project's reset = %v, want NotFound", err)
	}
	if left := resetWorkloads(t, 3*time.Minute, mine); len(left) > 0 {
		t.Fatalf("after the project's reset, the namespace still holds %v", left)
	}
	time.Sleep(20 * time.Second)
	if left := resetWorkloads(t, 0, mine); len(left) > 0 {
		t.Errorf("after the reset, the resize started %v", left)
	}
}

// TestVertexAIResetRemovesARunningCustomJob (#2407, #2405): through the
// official Go clients, a dataset, a Vector Search index and a custom job
// whose replica (the trainer fixture, from the instance's Artifact
// Registry) is RUNNING; the project reset
// (`/admin/reset?service=aiplatform&project=P`) returns with the
// replica's container gone, and the job, the dataset and the index are
// NOT_FOUND.
//
// unverified: google.cloud.aiplatform.v1.JobService/GetCustomJob NOT_FOUND: a custom job removed by a project-scoped /admin/reset
// Docs re-read 2026-12-03, a CloudBurrow admin operation Google has no counterpart of: https://docs.cloud.google.com/vertex-ai/docs/training/create-custom-job
func TestVertexAIResetRemovesARunningCustomJob(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	scaleShardEndpoint(h, envScaleRun, EnvRun)
	control := h.Endpoint(EnvControl)
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	trainer := pushTrainer(t, ctx, h)
	opts := vertexOpts(endpoint)
	jc, err := aiplatform.NewJobClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer jc.Close()
	dc, err := aiplatform.NewDatasetClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	ic, err := aiplatform.NewIndexClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	parent := runParent(h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]

	dop, err := dc.CreateDataset(ctx, &aiplatformpb.CreateDatasetRequest{Parent: parent, Dataset: &aiplatformpb.Dataset{
		DisplayName: "reset-" + suffix, MetadataSchemaUri: dsSchema + "metadata/image_1.0.0.yaml"}})
	if err != nil {
		t.Fatalf("CreateDataset: %v", err)
	}
	ds, err := dop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateDataset's operation: %v", err)
	}
	ix := vsStreamIndex(ctx, t, ic, parent, "reset-"+suffix, "")

	job, err := jc.CreateCustomJob(ctx, &aiplatformpb.CreateCustomJobRequest{Parent: parent, CustomJob: &aiplatformpb.CustomJob{
		DisplayName: "reset-" + suffix, JobSpec: &aiplatformpb.CustomJobSpec{
			WorkerPoolSpecs: []*aiplatformpb.WorkerPoolSpec{trainerPool(trainer, "sleep 600")}}}})
	if err != nil {
		t.Fatalf("CreateCustomJob: %v", err)
	}
	t.Cleanup(func() {
		_ = jc.CancelCustomJob(context.Background(), &aiplatformpb.CancelCustomJobRequest{Name: job.GetName()})
	})
	label := "label=cloudburrow.custom-job=" + path.Base(job.GetName())
	containers := func() []string {
		out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "-q", "--filter", label).CombinedOutput()
		if err != nil {
			t.Fatalf("docker ps: %v: %s", err, out)
		}
		return strings.Fields(string(out))
	}
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
		got, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job.GetName()})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetState() == aiplatformpb.JobState_JOB_STATE_RUNNING && len(containers()) > 0 {
			break
		}
		if !customJobMayRun(got.GetState()) || time.Now().After(deadline) {
			t.Fatalf("the job = %v %v, its containers %v: want RUNNING with its replica", got.GetState(), got.GetError(), containers())
		}
	}

	code, body := adminReset(t, control, "service=aiplatform&project="+h.Project())
	if code != http.StatusOK {
		t.Fatalf("reset: %d %s", code, body)
	}
	// The reset waits for the job's run: its container is gone already.
	if left := containers(); len(left) > 0 {
		t.Errorf("after the project's reset, the job's containers %v are left", left)
	}
	if _, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCustomJob after the project's reset = %v, want NotFound", err)
	}
	if _, err := dc.GetDataset(ctx, &aiplatformpb.GetDatasetRequest{Name: ds.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetDataset after the project's reset = %v, want NotFound", err)
	}
	if _, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetIndex after the project's reset = %v, want NotFound", err)
	}
}

// customJobMayRun reports whether a job in state s may still reach RUNNING.
func customJobMayRun(s aiplatformpb.JobState) bool {
	switch s {
	case aiplatformpb.JobState_JOB_STATE_QUEUED, aiplatformpb.JobState_JOB_STATE_PENDING, aiplatformpb.JobState_JOB_STATE_RUNNING:
		return true
	}
	return false
}
