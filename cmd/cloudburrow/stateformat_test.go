package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/statefmt"
)

// newerStateDir is an instance's state directory a newer release wrote
// (#2624).
func newerStateDir(t *testing.T, name string) string {
	t.Helper()
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kubeconfig"), []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := statefmt.Write(dir, statefmt.Record{Format: statefmt.Current + 1, WrittenBy: "v9.9.9"}); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

// `up` refuses a state directory a newer release wrote before it creates
// or changes anything: no cluster, no kind configuration, and the record
// as it was.
func TestUpRefusesANewerStateFormatBeforeCreatingAnything(t *testing.T) {
	log := fakeTools(t)
	stateDir := newerStateDir(t, "newer")
	args := append([]string{"--state-dir", stateDir, "--name", "newer"}, osAssignedPortsBut("")...)
	err := runUp(context.Background(), args, io.Discard, io.Discard)
	var newer *statefmt.NewerError
	if !errors.As(err, &newer) {
		t.Fatalf("runUp() = %v, want a NewerError", err)
	}
	for _, want := range []string{"v9.9.9", "downgrading is not supported"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not say %q: %v", want, err)
		}
	}
	if got := calls(t, log); got != "" {
		t.Errorf("before refusing, up ran:\n%s", got)
	}
	dir := filepath.Join(stateDir, "newer")
	if _, err := os.Stat(filepath.Join(dir, cluster.ConfigFileName)); !os.IsNotExist(err) {
		t.Errorf("a kind configuration was written: %v", err)
	}
	if rec, err := statefmt.Read(dir); err != nil || rec.Format != statefmt.Current+1 || rec.WrittenBy != "v9.9.9" {
		t.Errorf("the record after the refusal: %+v, %v", rec, err)
	}
}

// `up --detach` refuses it in the terminal, before it starts the
// background process or touches its log.
func TestUpDetachRefusesANewerStateFormatInTheTerminal(t *testing.T) {
	stateDir := newerStateDir(t, "newerbg")
	args := append([]string{"--state-dir", stateDir, "--name", "newerbg"}, osAssignedPortsBut("")...)
	err := runDetached(args, 5*time.Second, false, io.Discard, io.Discard)
	var newer *statefmt.NewerError
	if !errors.As(err, &newer) {
		t.Fatalf("runDetached() = %v, want a NewerError", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "newerbg", "up.log")); !os.IsNotExist(err) {
		t.Errorf("the refusal opened up.log: %v", err)
	}
}

// A legacy directory (v0.15.0 and earlier: no record) is not recorded as
// migrated when a preflight then refuses `up`: an older release can still
// bring it up as it left it.
func TestUpRecordsTheStateFormatOnlyAfterThePreflights(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	port := blocker.Addr().(*net.TCPAddr).Port
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "legacy")
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tasks", "metadata.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--name", "legacy", "--state-dir", stateDir, "--port-resourcemanager", strconv.Itoa(port)},
		osAssignedPortsBut("resourcemanager")...)
	var stderr bytes.Buffer
	if err := runUp(context.Background(), args, io.Discard, &stderr); err == nil {
		t.Fatal("runUp() = nil, want the taken port refused")
	}
	if rec, err := statefmt.Read(dir); err != nil || rec != nil {
		t.Errorf("a refused up recorded the state format: %+v, %v", rec, err)
	}
}

// What `up` says when it migrates, and the record it leaves.
func TestApplyStateFormatSaysWhatItMigrates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "inst")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kubeconfig"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := statefmt.Check(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := applyStateFormat(plan, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"migrating from state format 0", statefmt.LegacyReleases,
		"to state format " + strconv.Itoa(statefmt.Current), "0 -> 1:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not say %q:\n%s", want, out.String())
		}
	}
	if rec, err := statefmt.Read(dir); err != nil || rec == nil || rec.Format != statefmt.Current {
		t.Errorf("record: %+v, %v", rec, err)
	}
	// Already current: nothing said.
	plan, err = statefmt.Check(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := applyStateFormat(plan, &out); err != nil || out.Len() != 0 {
		t.Errorf("a current directory: %q, %v", out.String(), err)
	}
}
