package sqladmin

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// serve serves srv over HTTP for the test, in place of Start, and shuts
// both down when the test ends: the test server first, so no request is
// left to start work, then srv, which cancels the operations requests
// started and waits for them, before the test's temporary directories,
// created before serve, are removed.
func serve(t testing.TB, srv *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(srv)
	t.Cleanup(func() {
		ts.Close()
		stopServer(t, srv)
	})
	return ts
}

// stopServer stops srv, failing the test when it does not stop in time.
func stopServer(t testing.TB, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := srv.Stop(ctx); err != nil {
		t.Errorf("stopping the Cloud SQL Admin API: %v", err)
	}
}

// slowDumper's dumps run until their context is cancelled, then write
// their file anyway, as a dump that was mid-write does.
type slowDumper struct {
	fakeDumper
	started chan struct{}
}

func (d *slowDumper) Dump(ctx context.Context, t DumpTarget, dir string) error {
	close(d.started)
	<-ctx.Done()
	if err := d.fakeDumper.Dump(ctx, t, dir); err != nil {
		return err
	}
	return ctx.Err()
}

// TestStopWaitsForBackgroundWork: Stop, without Start, cancels a backup
// run a request started and returns only once it is done, so a stopped
// server writes nothing more to its state directory; a request after Stop
// starts no work and fails its operation.
func TestStopWaitsForBackgroundWork(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	d := &slowDumper{fakeDumper: fakeDumper{data: map[string]string{}}, started: make(chan struct{})}
	if err := srv.EnableBackups(d, dir, true); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	inst := ts.URL + "/v1/projects/proj/instances/pg"
	code, resp := call(t, "POST", inst+"/backupRuns", `{}`)
	if code != 200 {
		t.Fatalf("backupRuns.insert = %d %s", code, resp)
	}
	<-d.started
	ts.Close()
	stopServer(t, srv)
	runs := srv.backups.sortedLocked("", "")
	if len(runs) != 1 || runs[0].Status != "FAILED" || runs[0].EndTime == "" {
		t.Fatalf("the run Stop cancelled: %+v", runs)
	}
	if _, err := os.Stat(filepath.Join(dir, runs[0].ID)); !os.IsNotExist(err) {
		t.Errorf("the cancelled run's dump is still there: %v", err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "backups.json"))
	if err != nil || !strings.Contains(string(before), `"FAILED"`) {
		t.Fatalf("the records after Stop: %v %s", err, before)
	}

	op, _, err := srv.takeBackupRun("https://sqladmin.googleapis.com/v1/", "proj", srv.engine("pg"), "ON_DEMAND", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if op, err := srv.operation("proj", op["name"].(string)); err != nil || op["status"] != "DONE" || op["error"] == nil {
		t.Errorf("a backup asked of a stopped server: %v %v", err, op)
	}
	if n := len(srv.backups.sortedLocked("", "")); n != 2 {
		t.Errorf("runs after a second backup: %d, want 2", n)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			t.Errorf("a stopped server wrote %s", e.Name())
		}
	}
}
