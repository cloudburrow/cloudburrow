//go:build compat

package compat

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestRunCloudStorageVolumeMetricsReachTheLocalCloudMonitoring2798 (#2798),
// with the official run/apiv2 WorkerPoolsClient, Storage client and Cloud
// Monitoring v3 MetricClient: Cloud Run documents the
// stackdriver-export-interval mount option, which starts gcsfuse's
// Cloud Monitoring exporter (Google's opentelemetry-operations-go
// exporter/metric: project and token from the metadata server, then
// monitoring.googleapis.com:443), and Cloud Storage FUSE's metrics page
// names what it writes (fs/ops_count, as
// custom.googleapis.com/gcsfuse/fs/ops_count). A worker pool in a project
// of its own, not the instance's default, mounts a bucket with the option,
// reads and writes through the mount, and gcsfuse's metrics are in the
// instance's Cloud Monitoring under the pool's project, and none under the
// default project. Behind the kind nodes' egress block
// (CLOUDBURROW_TEST_KIND_EGRESS), no node looked up or dialed Google's
// Cloud Monitoring or Cloud Trace names meanwhile, and no mounter's pod
// dialed the block's sink.
// covers: google.cloud.run.v2.WorkerPools/CreateWorkerPool, google.monitoring.v3.MetricService/ListTimeSeries
func TestRunCloudStorageVolumeMetricsReachTheLocalCloudMonitoring2798(t *testing.T) {
	h := New(t)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	h.Endpoint(EnvRun)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_TRACE", EnvTrace)
	monAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_MONITORING", EnvMonitoring)
	since := time.Now().Unix()
	sc := storageClient(t, h)
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(monAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	c, err := run.NewWorkerPoolsClient(h.Context(), runClientOptions(h)...)
	if err != nil {
		t.Fatalf("run.NewWorkerPoolsClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// Pulling busybox and gcsfuse outlasts h.Context().
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	project := iamProject(t, h, "fuse2798-")
	bucket := fuseBucket(t, h, sc, "compat-fuse-metrics")
	if err := writeObject(h, sc, bucket, "in.txt", "measured"); err != nil {
		t.Fatalf("write object: %v", err)
	}
	parent := "projects/" + project + "/locations/us-central1"
	name := parent + "/workerPools/compat-fuse-metrics"
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer dcancel()
		if op, err := c.DeleteWorkerPool(dctx, &runpb.DeleteWorkerPoolRequest{Name: name}); err == nil {
			_, _ = op.Wait(dctx)
		}
	})
	one := int32(1)
	op, err := c.CreateWorkerPool(ctx, &runpb.CreateWorkerPoolRequest{Parent: parent, WorkerPoolId: "compat-fuse-metrics",
		WorkerPool: &runpb.WorkerPool{
			Template: &runpb.WorkerPoolRevisionTemplate{
				Volumes: []*runpb.Volume{gcsVolume("data", bucket, false, "stackdriver-export-interval=5s")},
				Containers: []*runpb.Container{{Image: jobImage, Command: []string{"sh", "-c"},
					Args: []string{`ls /mnt/data >/dev/null; echo "read $(cat /mnt/data/in.txt)" > /mnt/data/out.txt;
while true; do cat /mnt/data/in.txt >/dev/null; ls /mnt/data >/dev/null; sleep 2; done`},
					VolumeMounts: []*runpb.VolumeMount{{Name: "data", MountPath: "/mnt/data"}}}}},
			Scaling: &runpb.WorkerPoolScaling{ManualInstanceCount: &one}}})
	if err != nil {
		t.Fatalf("CreateWorkerPool: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("waiting for the worker pool: %v", err)
	}
	var got string
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if got, err = fuseObject(ctx, sc, bucket, "out.txt"); err == nil {
			break
		}
	}
	if strings.TrimSpace(got) != "read measured" {
		t.Fatalf("the bucket holds %q (%v); want what the pool wrote through its mount", got, err)
	}
	const metric = "custom.googleapis.com/gcsfuse/fs/ops_count"
	series := func(p string) (int, []string) {
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + p,
			Filter:   `metric.type = "` + metric + `"`,
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(time.Unix(since-60, 0)), EndTime: timestamppb.Now()},
			View:     monitoringpb.ListTimeSeriesRequest_FULL})
		n := 0
		var ops []string
		for {
			ts, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if status.Code(err) == codes.NotFound {
				// No descriptor of the metric yet in p: nothing written.
				break
			}
			if err != nil {
				t.Fatalf("ListTimeSeries(%s): %v", p, err)
			}
			n++
			ops = append(ops, ts.GetMetric().GetLabels()["fs_op"]+"@"+ts.GetResource().GetType())
		}
		return n, ops
	}
	// gcsfuse exports every 5 s.
	var n int
	var ops []string
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(3 * time.Second) {
		if n, ops = series(project); n > 0 || time.Now().After(deadline) {
			break
		}
	}
	if n == 0 {
		t.Errorf("no %s series is in the local Cloud Monitoring under %s: gcsfuse's exporter did not reach the instance", metric, project)
	} else {
		t.Logf("gcsfuse's %s in the local Cloud Monitoring under %s: %d series (%s)", metric, project, n, strings.Join(firstN(ops, 8), ", "))
	}
	if n, _ := series(h.Project()); n > 0 {
		t.Errorf("%d series of %s are under the default project %s; want them in the pool's project only", n, metric, h.Project())
	}
	noGoogleTelemetryEgress(t, since)
}

// noGoogleTelemetryEgress fails on any line of the kind nodes' egress
// block since since that looked up or dialed Google's Cloud Monitoring or
// Cloud Trace names, or dialed the block's sink from a Cloud Storage FUSE
// mounter's pod. It does nothing without the block.
func noGoogleTelemetryEgress(t *testing.T, since int64) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv(envKindEgress))
	if dir == "" {
		t.Logf("%s is not set: the egress block's log is not checked", envKindEgress)
		return
	}
	var podIPs []string
	if kc := strings.TrimSpace(os.Getenv(envKubeconfig)); kc != "" {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "pods", "-A", "-l", "cloudburrow.dev/gcsfuse",
			"-o", "jsonpath={range .items[*]}{.status.podIP}{\"\\n\"}{end}").Output()
		if err == nil {
			podIPs = strings.Fields(string(out))
		}
	}
	time.Sleep(2 * time.Second)
	b, err := os.ReadFile(filepath.Join(dir, "egress.log"))
	if err != nil {
		t.Fatalf("read kindblock's egress.log: %v", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.SplitN(strings.TrimSpace(l), " ", 3)
		if len(f) < 3 {
			continue
		}
		if at, err := strconv.ParseInt(f[0], 10, 64); err != nil || at < since {
			continue
		}
		bad := false
		for _, n := range []string{"monitoring.googleapis.com", "cloudtrace.googleapis.com", "telemetry.googleapis.com", "logging.googleapis.com", "oauth2.googleapis.com"} {
			bad = bad || strings.Contains(f[2], n)
		}
		for _, ip := range podIPs {
			if strings.HasSuffix(f[2], " from "+ip) {
				bad = true
			}
		}
		if bad {
			t.Errorf("the egress block logged telemetry headed for Google: %s", l)
		}
	}
}

// gcsFuseSpecCompat is the mounter spec version the instance renders
// (run.gcsFuseSpec): 3 since #2798.
const gcsFuseSpecCompat = "3"
