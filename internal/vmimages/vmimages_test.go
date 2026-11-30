package vmimages

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestLoadWithoutASavedImage: with CLOUDBURROW_VM_IMAGES unset, or naming
// a directory without the family's tar, Load loads nothing and says so,
// so the CLI builds the image as before.
func TestLoadWithoutASavedImage(t *testing.T) {
	img := compute.PublicImages[0]
	t.Setenv(DirEnv, "")
	if path, ok, err := Load(context.Background(), img); path != "" || ok || err != nil {
		t.Fatalf("unset: %q %v %v", path, ok, err)
	}
	dir := t.TempDir()
	t.Setenv(DirEnv, dir)
	path, ok, err := Load(context.Background(), img)
	if want := filepath.Join(dir, img.Family+".tar"); path != want || ok || err != nil {
		t.Fatalf("empty directory: %q %v %v, want %q false nil", path, ok, err, want)
	}
}

// fakeDocker makes Build run script (sh -c) in docker's place, attempt n
// with $N set to n, and returns the arguments of each attempt.
func fakeDocker(t *testing.T, script string) *[][]string {
	t.Helper()
	var calls [][]string
	oldDocker, oldWait, oldTimeout, oldDelay := docker, retryWait, AttemptTimeout, waitDelay
	t.Cleanup(func() { docker, retryWait, AttemptTimeout, waitDelay = oldDocker, oldWait, oldTimeout, oldDelay })
	docker = func(ctx context.Context, args ...string) *exec.Cmd {
		calls = append(calls, args)
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append(os.Environ(), fmt.Sprintf("N=%d", len(calls)))
		return cmd
	}
	retryWait = func(int) time.Duration { return 0 }
	waitDelay = time.Second
	return &calls
}

// TestBuildStopsAHungAttemptAndRetries: an attempt that runs past
// AttemptTimeout (main run 46394824719: ubuntu-2404-lts printed nothing
// for 15 minutes) is stopped and run again, and the build succeeds when a
// later attempt does; its output, step by step, reaches BuildStreaming's
// writer as it runs.
func TestBuildStopsAHungAttemptAndRetries(t *testing.T) {
	// The first attempt ignores the stop (SIGINT) and is killed waitDelay
	// later.
	calls := fakeDocker(t, `trap '' INT; echo "#10 attempt $N apt-get update"; if [ "$N" = 1 ]; then sleep 30; fi; echo "#11 DONE"`)
	AttemptTimeout = 500 * time.Millisecond
	img := compute.PublicImages[0]
	var out bytes.Buffer
	start := time.Now()
	ref, err := BuildStreaming(context.Background(), img, nil, &out)
	if err != nil {
		t.Fatalf("BuildStreaming: %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %s: the hung attempt was not stopped", took)
	}
	if ref != img.ImageRef() || len(*calls) != 2 {
		t.Fatalf("ref %q after %d attempts, want %q after 2", ref, len(*calls), img.ImageRef())
	}
	for _, want := range []string{"#10 attempt 1 apt-get update", "did not finish in 500ms", "attempt 1 of 3 failed, retrying", "#10 attempt 2 apt-get update", "#11 DONE"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if !slices.Contains((*calls)[0], "--progress=plain") {
		t.Errorf("docker %v: no --progress=plain", (*calls)[0])
	}
}

// TestBuildFailsAfterTheLastAttempt: when every attempt hangs or fails,
// Build stops after Attempts and returns an error naming the family, the
// attempt count and the output's tail; it does not succeed quietly.
func TestBuildFailsAfterTheLastAttempt(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		// The sleep is sh's child, not sh itself, and outlives it holding the
		// output, as docker's buildx plugin can: waitDelay ends the wait.
		// It traps the stop (SIGINT) and prints what docker prints then;
		// the error quotes what ran before it.
		{"hung", `trap 'echo "#10 CANCELED"; exit 1' INT; echo "#10 attempt $N snapshot.ubuntu.com"; sleep 5; true`, "did not finish in 300ms, stopped: #10 attempt 3 snapshot.ubuntu.com"},
		{"failed", `echo "E: attempt $N failed to fetch" >&2; exit 100`, "exit status 100: E: attempt 3 failed to fetch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := fakeDocker(t, tc.script)
			AttemptTimeout = 300 * time.Millisecond
			img := compute.PublicImages[1]
			var log bytes.Buffer
			_, err := Build(context.Background(), img, nil, &log)
			if err == nil {
				t.Fatal("Build succeeded")
			}
			if len(*calls) != Attempts {
				t.Fatalf("%d attempts, want %d", len(*calls), Attempts)
			}
			for _, want := range []string{img.Family, tc.want, fmt.Sprintf("attempt %d of %d", Attempts, Attempts)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			// Build, unlike BuildStreaming, logs only the failed attempts.
			if got := strings.Count(log.String(), "failed, retrying"); got != Attempts-1 {
				t.Errorf("log has %d retries, want %d:\n%s", got, Attempts-1, log.String())
			}
		})
	}
}

// TestTailBufferKeepsTheEnd: a long build's output is not all kept, only
// its end, which the error's tail reads.
func TestTailBufferKeepsTheEnd(t *testing.T) {
	var b tailBuffer
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if len(b.String()) > 64<<10 {
		t.Fatalf("kept %d bytes", len(b.String()))
	}
	if got := tail(b.String(), 2); got != "line 19998\nline 19999" {
		t.Fatalf("tail %q", got)
	}
}

// TestBuildStopsAtTheCallersDeadline: the caller's deadline (tools/vmimages
// -timeout, inside CI's job timeout) stops the attempt running and the
// build fails at once, with where it was, without trying again.
func TestBuildStopsAtTheCallersDeadline(t *testing.T) {
	calls := fakeDocker(t, `echo "#10 attempt $N noble-updates InRelease"; exec sleep 30`)
	AttemptTimeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := Build(ctx, compute.PublicImages[1], nil, nil)
	if err == nil || len(*calls) != 1 {
		t.Fatalf("err %v after %d attempts, want an error after 1", err, len(*calls))
	}
	if want := "stopped (context deadline exceeded): #10 attempt 1 noble-updates InRelease"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q lacks %q", err, want)
	}
}

// TestFailureNamesTheError: a failed build's error quotes its error
// lines, not the Dockerfile excerpt --progress=plain prints after them.
func TestFailureNamesTheError(t *testing.T) {
	out := `#11 28.6 Reading package lists...
#11 238.3 E: Failed to fetch https://snapshot.ubuntu.com/ubuntu/20261120T000000Z/dists/noble-updates/main/binary-arm64/Packages  503  Service Unavailable
#11 ERROR: process "/bin/sh -c sh /cloudburrow/apt-install systemd" did not complete successfully: exit code: 100
------
Dockerfile:66
--------------------
  65 |     RUN --mount=type=cache,id=x \
  66 | >>>     sh /cloudburrow/apt-install systemd
  67 |     # Google's Ops Agent (#2139)
--------------------
`
	got := failure(out)
	if !strings.Contains(got, "503  Service Unavailable") || !strings.Contains(got, "exit code: 100") || strings.Contains(got, "Ops Agent") {
		t.Fatalf("failure: %q", got)
	}
	if got := failure("a\nb\nc"); got != "a\nb\nc" {
		t.Fatalf("no error lines: %q", got)
	}
}
