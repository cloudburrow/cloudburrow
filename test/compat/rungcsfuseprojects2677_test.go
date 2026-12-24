//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/logadmin"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	cloudtracepb "cloud.google.com/go/trace/apiv1/tracepb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestRunCloudStorageFUSETelemetryStaysInEachProject2677 (#2677), with the
// official run/apiv2 ServicesClient, Storage client, Cloud Trace v1 client,
// Logging logadmin client and Monitoring MetricClient. On Google Cloud each
// Cloud Run instance runs its own Cloud Storage FUSE, and what it emits is
// the service's, in the service's project. Two projects each deploy a
// service that mounts the same bucket with the same options
// (trace-sampling-ratio=1), and each reads and writes through the mount:
//
//   - each project's Cloud Trace holds gcsfuse's spans: before the fix the
//     two services shared one mounter, whose spans all went to whichever
//     project made it, so the other project had none;
//   - each project's Cloud Logging holds its own service's lines, and none
//     of the other's;
//   - each project's Cloud Monitoring holds its own service's
//     run.googleapis.com/container/instance_count, and none of the other's.
//
// covers: google.cloud.run.v2.Services/CreateService, google.devtools.cloudtrace.v1.TraceService/ListTraces, google.logging.v2.LoggingServiceV2/ListLogEntries, google.monitoring.v3.MetricService/ListTimeSeries
func TestRunCloudStorageFUSETelemetryStaysInEachProject2677(t *testing.T) {
	h := New(t)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	h.Endpoint(EnvRun)
	traceAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_TRACE", EnvTrace)
	logAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_LOGGING", EnvLogging)
	monAddr := runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_MONITORING", EnvMonitoring)
	since := time.Now()
	sc := storageClient(t, h)
	tc := traceV1Clients(t, h, traceAddr)["grpc"]
	rc := runClient(t, h)
	insecureDial := option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(monAddr), option.WithoutAuthentication(), instanceGRPC(), insecureDial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	// Two rollouts, and pulling busybox and gcsfuse, outlast h.Context().
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()

	projects := []string{h.Project(), iamProject(t, h, "fuse2677-")}
	bucket := fuseBucket(t, h, sc, "compat-fuse-2677")
	if err := writeObject(h, sc, bucket, "in.txt", "shared"); err != nil {
		t.Fatalf("write object: %v", err)
	}
	logs := map[string]*logadmin.Client{}
	for _, p := range projects {
		ac, err := logadmin.NewClient(ctx, "projects/"+p, option.WithEndpoint(logAddr), option.WithoutAuthentication(), instanceGRPC(), insecureDial)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ac.Close() })
		logs[p] = ac
	}

	// One service per project, the same volume in each, deployed at once.
	ids, markers := map[string]string{}, map[string]string{}
	uris := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	errs := make([]error, len(projects))
	for i, p := range projects {
		ids[p] = fmt.Sprintf("compat-fuse2677-%c", 'a'+i)
		markers[p] = fmt.Sprintf("fuse2677-%c-%d", 'a'+i, time.Now().UnixNano()%1e9)
		parent := "projects/" + p + "/locations/us-central1"
		name := parent + "/services/" + ids[p]
		t.Cleanup(func() {
			dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer dcancel()
			if op, err := rc.DeleteService(dctx, &runpb.DeleteServiceRequest{Name: name}); err == nil {
				_, _ = op.Wait(dctx)
			}
		})
		script := fmt.Sprintf(`echo "%[1]s read $(cat /mnt/data/in.txt)" && echo %[1]s > /mnt/data/%[1]s.txt &&
mkdir -p /www && echo %[1]s > /www/index.html && exec httpd -f -p 8080 -h /www`, markers[p])
		wg.Add(1)
		go func() {
			defer wg.Done()
			op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: ids[p], Service: &runpb.Service{
				Template: &runpb.RevisionTemplate{
					Volumes: []*runpb.Volume{gcsVolume("data", bucket, false, "trace-sampling-ratio=1")},
					Containers: []*runpb.Container{{Image: serviceBusybox, Command: []string{"sh", "-c"}, Args: []string{script},
						VolumeMounts: []*runpb.VolumeMount{{Name: "data", MountPath: "/mnt/data"}}}}}}})
			if err != nil {
				errs[i] = fmt.Errorf("CreateService in %s: %w", p, err)
				return
			}
			svc, err := waitLRO(ctx, op)
			if err != nil {
				errs[i] = fmt.Errorf("waiting for %s's service: %w", p, err)
				return
			}
			mu.Lock()
			uris[p] = svc.GetUri()
			mu.Unlock()
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	base := ingress(t)
	for _, p := range projects {
		var code int
		var body string
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			if code, body = httpGet(t, base, hostOf(t, uris[p]), "/"); code == http.StatusOK {
				break
			}
		}
		if code != http.StatusOK || strings.TrimSpace(body) != markers[p] {
			t.Errorf("%s's service served %d %q; want %q", p, code, body, markers[p])
		}
		if got, err := fuseObject(ctx, sc, bucket, markers[p]+".txt"); err != nil || strings.TrimSpace(got) != markers[p] {
			t.Errorf("the bucket holds %q (%v); want what %s's service wrote through its mount", got, err, p)
		}
	}

	// Each project's spans, log lines and instance counts. gcsfuse's
	// exporter batches its spans (5 s), the log feeder sweeps every 2 s, and
	// Cloud Run's metrics are sampled once a minute.
	type seen struct {
		spans    int
		logs     map[string]bool // the markers in the project's log lines
		services map[string]bool // the services of its instance counts
	}
	read := func(p string) seen {
		s := seen{logs: map[string]bool{}, services: map[string]bool{}}
		it := tc.ListTraces(ctx, &cloudtracepb.ListTracesRequest{ProjectId: p, View: cloudtracepb.ListTracesRequest_COMPLETE})
		for {
			tr, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("ListTraces(%s): %v", p, err)
			}
			s.spans += len(tr.GetSpans())
		}
		filter := fmt.Sprintf(`resource.type = "cloud_run_revision" AND textPayload:"fuse2677-" AND timestamp >= %q`,
			since.UTC().Format(time.RFC3339))
		eit := logs[p].Entries(ctx, logadmin.Filter(filter))
		for {
			e, err := eit.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("Entries(%s, %s): %v", p, filter, err)
			}
			for _, q := range projects {
				if text, _ := e.Payload.(string); strings.Contains(text, markers[q]) {
					s.logs[markers[q]] = true
				}
			}
		}
		tit := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + p,
			Filter:   `metric.type = "run.googleapis.com/container/instance_count" AND resource.type = "cloud_run_revision"`,
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(since.Add(-time.Minute)), EndTime: timestamppb.Now()},
			View:     monitoringpb.ListTimeSeriesRequest_HEADERS})
		for {
			ts, err := tit.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("ListTimeSeries(%s): %v", p, err)
			}
			if sn := ts.GetResource().GetLabels()["service_name"]; strings.HasPrefix(sn, "compat-fuse2677-") {
				s.services[sn] = true
			}
		}
		return s
	}
	got := map[string]seen{}
	complete := func() bool {
		for _, p := range projects {
			if s := got[p]; s.spans == 0 || !s.logs[markers[p]] || !s.services[ids[p]] {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(150 * time.Second); ; time.Sleep(5 * time.Second) {
		for _, p := range projects {
			got[p] = read(p)
		}
		if complete() || time.Now().After(deadline) {
			break
		}
	}
	for i, p := range projects {
		other := projects[1-i]
		s := got[p]
		t.Logf("%s: %d gcsfuse spans, log markers %v, instance counts of %v", p, s.spans, sortedTrue2677(s.logs), sortedTrue2677(s.services))
		if s.spans == 0 {
			t.Errorf("no span of gcsfuse's is in %s's Cloud Trace: its service's mount is filed under another project", p)
		}
		if !s.logs[markers[p]] {
			t.Errorf("%s's Cloud Logging lacks its service's line %q", p, markers[p])
		}
		if s.logs[markers[other]] {
			t.Errorf("%s's Cloud Logging holds %s's service's line %q", p, other, markers[other])
		}
		if !s.services[ids[p]] {
			t.Errorf("%s's Cloud Monitoring lacks its service's instance count", p)
		}
		if s.services[ids[other]] {
			t.Errorf("%s's Cloud Monitoring holds %s's service's instance count", p, other)
		}
	}
	noCloudTraceEgress(t, since.Unix())
}

func sortedTrue2677(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
