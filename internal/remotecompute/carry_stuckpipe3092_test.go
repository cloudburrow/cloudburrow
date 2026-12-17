package remotecompute

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stuckPipeDocker3092 is a docker CLI for a carry: `volume inspect` finds
// nothing, `volume create` succeeds, `run` (the helper that would untar
// into the volume) runs helper, `src` (a pipe's source) writes without
// end, and `dst` (a pipe's target) runs helper. helper never reads its
// standard input.
func stuckPipeDocker3092(t *testing.T, helper string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
case "$1 $2" in
"volume inspect") exit 1 ;;
"volume create") exit 0 ;;
esac
case "$1" in
src) exec yes 0123456789abcdef0123456789abcdef ;;
run|dst) ` + helper + ` ;;
esac
exit 2
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// returns3092 runs f and fails if it does not return within a minute.
func returns3092(t *testing.T, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatalf("%s never returned: its writer blocks on a pipe the target no longer reads", what)
		return nil
	}
}

func cancelSoon3092(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	time.AfterFunc(200*time.Millisecond, cancel)
	return ctx
}

// bindSource3092 is a directory whose tar is far larger than a pipe's
// buffer.
func bindSource3092(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestBindVolumeCancelled3092 (#3092): a move cancelled while a bind
// mount of this machine was being copied into a volume on the target
// killed the helper, and the tar of the path then blocked for good on a
// pipe nothing read, so the move never ended.
func TestBindVolumeCancelled3092(t *testing.T) {
	c := &Carry{o: CarryOptions{Instance: "t3092", Docker: stuckPipeDocker3092(t, "exec sleep 60")}}
	ctx := cancelSoon3092(t)
	src := bindSource3092(t)
	err := returns3092(t, "bindVolume", func() error { _, err := c.bindVolume(ctx, src); return err })
	if err == nil {
		t.Error("bindVolume with a cancelled helper = nil, want an error")
	}
}

// TestBindVolumeHelperFails3092: a helper that fails without reading the
// tar ends the copy with the helper's error.
func TestBindVolumeHelperFails3092(t *testing.T) {
	c := &Carry{o: CarryOptions{Instance: "t3092", Docker: stuckPipeDocker3092(t, "echo 'tar: no space left' >&2; exit 1")}}
	src := bindSource3092(t)
	err := returns3092(t, "bindVolume", func() error { _, err := c.bindVolume(context.Background(), src); return err })
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("bindVolume with a failing helper = %v, want the helper's error", err)
	}
}

// TestPipeCancelled3092 (#3092): a move cancelled while a volume or image
// was being copied from the source host to the target killed both sides;
// the copy of the source's output then blocked for good on a pipe the
// target no longer read, so the source's Run, and the move, never ended.
func TestPipeCancelled3092(t *testing.T) {
	c := &Carry{o: CarryOptions{Instance: "t3092", Docker: stuckPipeDocker3092(t, "exec sleep 60")}}
	ctx := cancelSoon3092(t)
	err := returns3092(t, "pipe", func() error { return c.pipe(ctx, "volume v", []string{"src"}, []string{"dst"}) })
	if err == nil {
		t.Error("pipe of a cancelled move = nil, want an error")
	}
}

// TestPipeTargetFails3092: a target that fails without reading what the
// source writes ends the copy with the target's error, not the source's
// broken pipe that follows it.
func TestPipeTargetFails3092(t *testing.T) {
	c := &Carry{o: CarryOptions{Instance: "t3092", Docker: stuckPipeDocker3092(t, "echo 'docker: no such image' >&2; exit 1")}}
	err := returns3092(t, "pipe", func() error { return c.pipe(context.Background(), "volume v", []string{"src"}, []string{"dst"}) })
	if err == nil || !strings.HasPrefix(err.Error(), "write volume v") || !strings.Contains(err.Error(), "no such image") {
		t.Errorf("pipe with a failing target = %v, want the target's error", err)
	}
}
