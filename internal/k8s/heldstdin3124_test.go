package k8s

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// heldKubectl puts a kubectl on PATH that reads the 5 bytes it is sent
// (head -c 5), prints them, and then reads its stdin's end, for at most
// heldWait: at once when stdin has ended, heldWait when it is still open.
func heldKubectl(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/usr/bin/env bash\n" +
		"head -c 5\n" +
		"IFS= read -r -t 3 rest\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// heldWait is how long heldKubectl waits on a stdin still open.
const heldWait = 3 * time.Second

// #3124: kubectl exec's stdin that ends can lose its last bytes to the end
// (main run 50141835589: a 206 byte copy arrived empty twice). RunHeld
// keeps kubectl's stdin open until kubectl exits, where Run's ends right
// after the data: the fake reads the data and then waits on the open stdin
// until it gives up and ends by itself, and RunHeld returns then.
func TestRunHeldKeepsStdinOpenUntilKubectlExits3124(t *testing.T) {
	heldKubectl(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	out, err := Subprocess{}.RunHeld(ctx, []byte("hello"), "exec", "-i", "deployment/x", "--", "true")
	if took := time.Since(start); err != nil || out != "hello" || took < heldWait {
		t.Errorf("RunHeld = %q, %v after %s; want the 5 bytes, stdin still open after them (%s)", out, err, took, heldWait)
	}
	start = time.Now()
	out, err = Subprocess{}.Run(ctx, "hello", "exec", "-i", "deployment/x", "--", "true")
	if took := time.Since(start); err != nil || out != "hello" || took >= heldWait {
		t.Errorf("Run = %q, %v after %s; want the 5 bytes and stdin's end right after them (the fake tells the two apart)", out, err, took)
	}

	// Through a Runner: globals first.
	start = time.Now()
	r := NewWith(Subprocess{}, "/k", "", "ns")
	if out, err := r.DoHeld(ctx, []byte("hello"), "exec", "-i", "deployment/x"); err != nil || out != "hello" || time.Since(start) < heldWait {
		t.Errorf("DoHeld = %q, %v after %s", out, err, time.Since(start))
	}
}

// A kubectl that never reads its stdin and fails ends RunHeld with the
// failure, what it printed kept, and no write left blocked on it.
func TestRunHeldReturnsKubectlsFailure3124(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'Error from server (NotFound): deployments.apps \"x\" not found' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := NewWith(Subprocess{}, "", "", "").DoHeld(ctx, make([]byte, 1<<20), "exec", "-i", "deployment/x")
	if !IsNotFound(err) || !strings.Contains(err.Error(), "not found") {
		t.Errorf("DoHeld = %v; want kubectl's NotFound", err)
	}
}

// An Invoker that is not a Holder runs the call with Run, stdin and all.
func TestDoHeldFallsBackToRun3124(t *testing.T) {
	var got string
	inv := invokerFunc(func(_ context.Context, stdin string, args ...string) (string, error) {
		got = stdin + "|" + strings.Join(args, " ")
		return "", nil
	})
	if _, err := NewWith(inv, "", "", "ns").DoHeld(context.Background(), []byte("data"), "exec", "-i", "deployment/x"); err != nil {
		t.Fatal(err)
	}
	if got != "data|-n ns exec -i deployment/x" {
		t.Errorf("Run got %q", got)
	}
}
