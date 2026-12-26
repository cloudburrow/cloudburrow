//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// storageGRPCPyImage is the Python Cloud Storage SDK fixture
// (testdata/storagegrpcpy), google-cloud-storage[grpc] pinned.
const storageGRPCPyImage = "dev.local/cloudburrow-storagegrpcpy:test"

// TestStorageGRPCCancelResumableWrite2623 (#2623): CancelResumableWrite
// over the Cloud Storage gRPC API, through the generated google.storage.v2
// client of Google's Python SDK, google-cloud-storage 3.17.2
// (testdata/storagegrpcpy; Google's Go client never calls the method, it
// abandons a session by not finishing it). The SDK runs in a container on an
// internal Docker network whose one route is a relay to the instance's Cloud
// Storage port, over an insecure channel with the instance's token, so nothing it
// does can reach Google. It starts a resumable write in a bucket the official
// Go client made, reads its status (nothing persisted), cancels it, and then,
// as the method's reference says ("Any attempts to write to the resumable
// upload after cancelling the upload will fail"), its status is NOT_FOUND and
// a write to it fails NOT_FOUND; a second session, not cancelled, still
// finishes, and the official Go client reads its object while the cancelled
// object does not exist.
//
// covers: google.storage.v2.Storage/CancelResumableWrite
func TestStorageGRPCCancelResumableWrite2623(t *testing.T) {
	h := New(t)
	endpoint := stripScheme(h.Endpoint(EnvStorage))
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "docker", "build", "-t", storageGRPCPyImage, "testdata/storagegrpcpy")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the Python SDK fixture: %v\n%s", err, out)
	}
	bkt := fmt.Sprintf("%s-cancel-%d", h.Project(), time.Now().UnixNano()%1e6)
	if err := sc.Bucket(bkt).Create(ctx, h.Project(), nil); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	t.Cleanup(func() {
		_ = sc.Bucket(bkt).Object("kept.txt").Delete(context.Background())
		_ = sc.Bucket(bkt).Delete(context.Background())
	})
	_, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	// Cloud Storage's port is on the host's loopback alone, not one `up`
	// publishes to the cluster, so the relay reaches it through the test
	// process (loopbackNetwork), not the kind network's gateway.
	network := loopbackNetwork(t, ctx, storageGRPCPyImage, endpoint)
	run := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--network", network,
		"-v", filepath.Join(moduleRoot(t), "testdata", "storagegrpcpy", "cancel.py")+":/flow/cancel.py:ro",
		"-e", "CB_ENDPOINT=host.docker.internal:"+port, "-e", "CB_BUCKET="+bkt, "-e", "CB_ACCESS_TOKEN",
		storageGRPCPyImage, "/flow/cancel.py")
	// The instance's token (#3413), through the environment, never in the
	// arguments.
	run.Env = append(os.Environ(), "CB_ACCESS_TOKEN="+instanceToken(t, h))
	out, combined, err := runForResult(run)
	if err != nil {
		t.Fatalf("the Python SDK flow: %v\n%s", err, combined)
	}
	var res struct {
		UploadID        bool   `json:"uploadId"`
		PersistedBefore int64  `json:"persistedBefore"`
		CancelResponse  string `json:"cancelResponse"`
		QueryAfter      string `json:"queryAfter"`
		WriteAfter      string `json:"writeAfter"`
		KeptSize        int64  `json:"keptSize"`
	}
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(l, "RESULT "); ok {
			line = s
		}
	}
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("the flow printed no result (%v):\n%s", err, combined)
	}
	t.Logf("Python SDK flow: %s", line)
	if !res.UploadID || res.PersistedBefore != 0 {
		t.Errorf("StartResumableWrite and QueryWriteStatus = upload %v, persisted %d", res.UploadID, res.PersistedBefore)
	}
	if res.CancelResponse != "CancelResumableWriteResponse" {
		t.Errorf("CancelResumableWrite answered %q", res.CancelResponse)
	}
	if res.QueryAfter != "NOT_FOUND" || res.WriteAfter != "NOT_FOUND" {
		t.Errorf("after the cancel, QueryWriteStatus %s and WriteObject %s; want NOT_FOUND for both", res.QueryAfter, res.WriteAfter)
	}
	if res.KeptSize != 4 {
		t.Errorf("the session not cancelled finished with size %d, want 4", res.KeptSize)
	}
	r, err := sc.Bucket(bkt).Object("kept.txt").NewReader(ctx)
	if err != nil {
		t.Fatalf("read the kept object: %v", err)
	}
	b, _ := io.ReadAll(r)
	_ = r.Close()
	if string(b) != "kept" {
		t.Errorf("kept.txt = %q", b)
	}
	if _, err := sc.Bucket(bkt).Object("cancelled.txt").Attrs(ctx); err == nil {
		t.Error("cancelled.txt exists after its session was cancelled")
	}
}
