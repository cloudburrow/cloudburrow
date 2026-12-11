//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
)

// The metadata server's address across the instance's stop and up
// (#2687). A kind node that restarts with the cluster kept starts its
// pods again at once, before `up` serves the metadata server at
// 169.254.169.254 on the node again (cluster-metadata, #2641): a pod that
// asked for the address in that window dialled Google's, which the egress
// block refused and logged, and which on a Linux host on Compute Engine is
// Google's real metadata server. Each restart of the instance in the run
// shard gave one such line, from Cloud Storage FUSE's mounter.
//
// TestMetadataRedirectRestartSetup2687 runs alone just before CI's `stop`,
// and TestMetadataRedirectAcrossRestart2687 after each `up`, as the other
// restart probes (scripts/compat-shards.sh's run shard). The setup leaves
// two Cloud Run worker pools running, each with one instance:
//
//   - one whose container asks 169.254.169.254 for the project every
//     second from its start, so it asks while the restarted node starts;
//   - one with a Cloud Storage FUSE volume, whose mounter asks the
//     metadata server as it starts, and whose container counts in a file
//     of the bucket, through the mount.
//
// After each restart, the probe waits for the count to go on (the pods
// and the mount came back) and then fails on any line of the egress block
// (CLOUDBURROW_TEST_KIND_EGRESS's egress.log) since the setup that names
// 169.254.169.254: the node must keep the address, and refuse it, from
// its boot until `up` points it at the instance's metadata server again.
const (
	envMetadataBootProbe  = "CLOUDBURROW_TEST_METADATA_BOOT_PROBE"
	envMetadataBootExpect = "CLOUDBURROW_TEST_METADATA_BOOT_EXPECT"
)

// metadataBootProbe is what the setup leaves for the probe, in the file
// envMetadataBootProbe names.
type metadataBootProbe struct {
	Bucket  string `json:"bucket"`
	Beat    int    `json:"beat"`
	SetUpAt int64  `json:"setUpAt"`
}

// TestMetadataRedirectRestartSetup2687 starts the two worker pools and
// waits for the mount's count.
func TestMetadataRedirectRestartSetup2687(t *testing.T) {
	path := os.Getenv(envMetadataBootProbe)
	if path == "" {
		t.Skipf("%s is not set: CI runs this alone, just before stop", envMetadataBootProbe)
	}
	h := New(t)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	h.Endpoint(EnvRun)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	c, err := run.NewWorkerPoolsClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	p := metadataBootProbe{Bucket: "mdboot-" + suffix, SetUpAt: time.Now().Unix()}
	if err := sc.Bucket(p.Bucket).Create(ctx, h.Project(), nil); err != nil {
		t.Fatal(err)
	}
	one := int32(1)
	pool := func(id string, tmpl *runpb.WorkerPoolRevisionTemplate) {
		t.Helper()
		op, err := c.CreateWorkerPool(ctx, &runpb.CreateWorkerPoolRequest{Parent: runParent(h), WorkerPoolId: id,
			WorkerPool: &runpb.WorkerPool{Template: tmpl, Scaling: &runpb.WorkerPoolScaling{ManualInstanceCount: &one}}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("worker pool %s: %v", id, err)
		}
	}
	// The address itself, as gcsfuse and Google's other clients dial it,
	// never GCE_METADATA_HOST.
	pool("mdboot-dial-"+suffix, &runpb.WorkerPoolRevisionTemplate{Containers: []*runpb.Container{{Image: jobImage,
		Command: []string{"sh", "-c"},
		Args: []string{`while :; do wget -q -T 2 -O /dev/null --header 'Metadata-Flavor: Google' ` +
			`http://169.254.169.254/computeMetadata/v1/project/project-id; sleep 1; done`}}}})
	pool("mdboot-fuse-"+suffix, &runpb.WorkerPoolRevisionTemplate{
		Volumes: []*runpb.Volume{gcsVolume("data", p.Bucket, false)},
		Containers: []*runpb.Container{{Image: jobImage, Command: []string{"sh", "-c"},
			Args:         []string{`i=$(cat /mnt/data/beat.txt 2>/dev/null || echo 0); while :; do i=$((i+1)); echo $i > /mnt/data/beat.txt; sleep 1; done`},
			VolumeMounts: []*runpb.VolumeMount{{Name: "data", MountPath: "/mnt/data"}}}}})
	for deadline := time.Now().Add(3 * time.Minute); p.Beat == 0; time.Sleep(2 * time.Second) {
		got, err := fuseObject(ctx, sc, p.Bucket, "beat.txt")
		if n, cerr := strconv.Atoi(strings.TrimSpace(got)); err == nil && cerr == nil && n > 0 {
			p.Beat = n
		} else if time.Now().After(deadline) {
			t.Fatalf("the mount's count did not start: %q %v", got, err)
		}
	}
	b, _ := json.Marshal(p)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("worker pools mdboot-dial-%s and mdboot-fuse-%s; count %d", suffix, suffix, p.Beat)
}

// TestMetadataRedirectAcrossRestart2687 is the probe: after a persistent
// restart the mount's count goes on, and no line of the egress block since
// the setup names 169.254.169.254. After the ephemeral one (the
// `present` restart's lines still count) the same holds of the egress log.
// With crash, a developer's check after the setup, a kill -9 of `up`'s
// process (the node runs on) and `up` again, it is checked as present.
func TestMetadataRedirectAcrossRestart2687(t *testing.T) {
	expect := os.Getenv(envMetadataBootExpect)
	if expect == "" {
		t.Skipf("%s is not set: this runs only after CI restarts the instance", envMetadataBootExpect)
	}
	dir := strings.TrimSpace(os.Getenv(envKindEgress))
	if dir == "" {
		// scripts/verify-local.sh runs the restart probes without the
		// block; ci.yml's compat job always has it, and counts this
		// probe's passes.
		t.Skipf("%s is not set: the instance's kind nodes are not behind test/tools/kindblock's block, whose log the probe reads", envKindEgress)
	}
	b, err := os.ReadFile(os.Getenv(envMetadataBootProbe))
	if err != nil {
		t.Fatalf("the probe TestMetadataRedirectRestartSetup2687 left: %v", err)
	}
	var p metadataBootProbe
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	switch expect {
	case "present", "absent", "crash":
	default:
		t.Fatalf("%s must be present, absent or crash, not %q", envMetadataBootExpect, expect)
	}
	h := New(t)
	if expect != "absent" {
		shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
		sc := storageClient(t, h)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		// The count goes on past what it was before the restart and
		// when the probe started: the pod and its mount are back.
		first := -1
		for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(2 * time.Second) {
			got, err := fuseObject(ctx, sc, p.Bucket, "beat.txt")
			n, cerr := strconv.Atoi(strings.TrimSpace(got))
			if err == nil && cerr == nil {
				if first < 0 {
					first = max(n, p.Beat)
				}
				if n > first+2 {
					t.Logf("the mount's count went on: %d before the restart, %d when the probe started, %d now", p.Beat, first, n)
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("the mount's count did not go on after the restart: %d before, %d at the start, now %q %v", p.Beat, first, got, err)
			}
		}
	}
	// The block's tails copy the nodes' lines within a second or two.
	time.Sleep(3 * time.Second)
	raw, err := os.ReadFile(filepath.Join(dir, "egress.log"))
	if err != nil {
		t.Fatal(err)
	}
	var bad []string
	for _, l := range strings.Split(string(raw), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || !strings.Contains(l, "169.254.169.254") {
			continue
		}
		if at, err := strconv.ParseInt(f[0], 10, 64); err == nil && at >= p.SetUpAt {
			bad = append(bad, l)
		}
	}
	if len(bad) > 0 {
		t.Fatalf("%s: since the setup, the kind nodes sent %d packets for Google's metadata server, which the egress block refused:\n%s",
			expect, len(bad), strings.Join(bad, "\n"))
	}
}
