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

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	cloudtracepb "cloud.google.com/go/trace/apiv1/tracepb"
	"google.golang.org/api/iterator"
)

// TestRunCloudStorageVolumeTracesReachTheLocalCloudTrace2620 (#2620), with
// the official run/apiv2 WorkerPoolsClient, Storage client and Cloud
// Trace v1 client: Cloud Storage FUSE's own traces go to Cloud Trace on
// Google Cloud (its trace-sampling-ratio mount option; Google's Cloud
// Trace exporter, its default, which dials cloudtrace.googleapis.com as
// it starts, whatever the ratio). A worker pool whose bucket is mounted
// with trace-sampling-ratio=1 reads and writes through the mount, and
// gcsfuse's spans are in the instance's Cloud Trace, in the pool's
// project. Behind the kind nodes' egress block (CLOUDBURROW_TEST_KIND_EGRESS),
// no node looked up or dialed Google's Cloud Trace meanwhile: before the
// fix, every gcsfuse pod resolved cloudtrace.googleapis.com (through
// CoreDNS) and dialed the block's sink at port 443, and no span arrived.
// covers: google.cloud.run.v2.WorkerPools/CreateWorkerPool, google.devtools.cloudtrace.v1.TraceService/ListTraces
func TestRunCloudStorageVolumeTracesReachTheLocalCloudTrace2620(t *testing.T) {
	h := New(t)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	h.Endpoint(EnvRun)
	traceAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_TRACE", EnvTrace)
	since := time.Now().Unix()
	sc := storageClient(t, h)
	tc := traceV1Clients(t, h, traceAddr)["grpc"]
	c, err := run.NewWorkerPoolsClient(h.Context(), runClientOptions(h)...)
	if err != nil {
		t.Fatalf("run.NewWorkerPoolsClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// Pulling busybox and gcsfuse outlasts h.Context().
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	bucket := fuseBucket(t, h, sc, "compat-fuse-trace")
	if err := writeObject(h, sc, bucket, "in.txt", "traced"); err != nil {
		t.Fatalf("write object: %v", err)
	}
	id := "compat-fuse-trace"
	name := runParent(h) + "/workerPools/" + id
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer dcancel()
		if op, err := c.DeleteWorkerPool(dctx, &runpb.DeleteWorkerPoolRequest{Name: name}); err == nil {
			_, _ = op.Wait(dctx)
		}
	})
	one := int32(1)
	op, err := c.CreateWorkerPool(ctx, &runpb.CreateWorkerPoolRequest{Parent: runParent(h), WorkerPoolId: id,
		WorkerPool: &runpb.WorkerPool{
			Template: &runpb.WorkerPoolRevisionTemplate{
				Volumes: []*runpb.Volume{gcsVolume("data", bucket, false, "trace-sampling-ratio=1")},
				Containers: []*runpb.Container{{Image: jobImage, Command: []string{"sh", "-c"},
					Args:         []string{`ls /mnt/data >/dev/null; echo "read $(cat /mnt/data/in.txt)" > /mnt/data/out.txt; exec sleep 3600`},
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
	if strings.TrimSpace(got) != "read traced" {
		t.Fatalf("the bucket holds %q (%v); want what the pool wrote through its mount", got, err)
	}
	// gcsfuse's exporter batches its spans (OpenTelemetry's 5 s).
	var spans int
	var names []string
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(3 * time.Second) {
		spans, names = 0, nil
		it := tc.ListTraces(ctx, &cloudtracepb.ListTracesRequest{ProjectId: h.Project(), View: cloudtracepb.ListTracesRequest_COMPLETE})
		for {
			tr, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("ListTraces(%s): %v", h.Project(), err)
			}
			for _, sp := range tr.GetSpans() {
				spans++
				names = append(names, sp.GetName())
			}
		}
		if spans > 0 || time.Now().After(deadline) {
			break
		}
	}
	if spans == 0 {
		t.Errorf("no span of gcsfuse's is in the local Cloud Trace under %s: its exporter did not reach the instance", h.Project())
	} else {
		t.Logf("gcsfuse's spans in the local Cloud Trace: %d (%s)", spans, strings.Join(firstN(names, 8), ", "))
	}
	noCloudTraceEgress(t, since)
}

// noCloudTraceEgress fails on any line of the kind nodes' egress block
// since since that looked up or dialed Google's Cloud Trace names, or
// dialed the block's sink from a Cloud Storage FUSE mounter's pod. It
// does nothing without the block.
func noCloudTraceEgress(t *testing.T, since int64) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv(envKindEgress))
	if dir == "" {
		t.Logf("%s is not set: the egress block's log is not checked", envKindEgress)
		return
	}
	// The mounters' pod addresses, as the sink logs a connection from one.
	var podIPs []string
	if kc := strings.TrimSpace(os.Getenv(envKubeconfig)); kc != "" {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "pods", "-A", "-l", "cloudburrow.dev/gcsfuse",
			"-o", "jsonpath={range .items[*]}{.status.podIP}{\"\\n\"}{end}").Output()
		if err == nil {
			podIPs = strings.Fields(string(out))
		}
	}
	// Give the block's tails a moment to copy the last lines.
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
		bad := strings.Contains(f[2], "cloudtrace.googleapis.com") || strings.Contains(f[2], "telemetry.googleapis.com")
		for _, ip := range podIPs {
			if strings.HasSuffix(f[2], " from "+ip) {
				bad = true
			}
		}
		if bad {
			t.Errorf("the egress block logged Cloud Trace traffic headed for Google: %s", l)
		}
	}
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
