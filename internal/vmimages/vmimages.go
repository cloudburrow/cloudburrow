// Package vmimages builds the container images Compute Engine's public
// images run as (compute.PublicImages, #1963): the official distribution
// image by digest, with systemd, sshd and the guest scripts, tagged
// PublicImage.ImageRef. The CLI builds one the first time a VM, disk or
// copy pod of its family needs it and Docker has none; tools/vmimages
// builds them ahead of an instance with the same tag, Dockerfile and
// arguments, and saves them for Load (CI builds them once a run and its
// compat parts load them, docs/ci.md).
package vmimages

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// Attempts is how many times Build runs docker build before it gives up.
// The builds fetch packages from the distributions' archives and Google's
// package repository: a fetch that failed for good inside apt's or curl's
// own retries (apt-get exit 100, main run 46370230558) fails the build,
// and a later attempt reuses every layer already built.
const Attempts = 3

// AttemptTimeout bounds each docker build attempt: one that has not
// finished by then is stopped and, while attempts remain, run again. In
// main run 46394824719 the ubuntu-2404-lts build printed nothing for the
// vm-images job's whole 15 minutes, fetching every package from a slow
// snapshot.ubuntu.com, while debian-12 took 2m12s and rocky-linux-9 2m49s
// from nothing cached (locally now, 31s, 5m4s with one attempt stopped,
// and 1m2s). apt's cache mounts (guest/Dockerfile.debian) keep what a
// stopped attempt fetched, but a new attempt fetches the indexes' InRelease
// files again: in main run 47303490173, with snapshot.ubuntu.com answering
// 503 and 10 to 20 s an index, each four-minute attempt spent 2m20s to
// 2m30s in apt-get update and all three were stopped. Five minutes leaves
// an attempt more than half its time for the packages; two attempts with
// their waits and part of a third fit in CI's -timeout 12m30s, inside the
// job's 15 minutes with its setup. CI builds only when an image's inputs
// changed: the vm-images job keeps each family's tar in the Actions cache.
var AttemptTimeout = 5 * time.Minute

// retryWait is how long Build waits before attempt n+1 (n from 1).
var retryWait = func(n int) time.Duration { return time.Duration(n) * 15 * time.Second }

// waitDelay is how long a stopped attempt's output may stay open after
// docker exits: docker's buildx plugin can outlive the docker it ran
// under, holding the output pipe.
var waitDelay = 10 * time.Second

// docker runs docker; tests replace it.
var docker = func(ctx context.Context, args ...string) *exec.Cmd {
	return hostdocker.CommandContext(ctx, "docker", args...)
}

// DirEnv names a directory of images tools/vmimages saved, one
// <family>.tar each (docker save of the family's ImageRef), which Load
// loads instead of building: CI's compat parts set it to the vm-images
// job's artifacts.
const DirEnv = "CLOUDBURROW_VM_IMAGES"

// Load loads img's image from DirEnv's <family>.tar, when there is one,
// and reports whether Docker then has the image: false, with no error,
// when DirEnv is unset or has no file of the family, and false when the
// file holds another build of it (another ImageRef), which Build then
// replaces.
func Load(ctx context.Context, img compute.PublicImage) (string, bool, error) {
	dir := os.Getenv(DirEnv)
	if dir == "" {
		return "", false, nil
	}
	path := filepath.Join(dir, img.Family+".tar")
	if _, err := os.Stat(path); err != nil {
		return path, false, nil
	}
	if out, err := hostdocker.CommandContext(ctx, "docker", "load", "-q", "-i", path).CombinedOutput(); err != nil {
		return path, false, fmt.Errorf("docker load -i %s: %w: %s", path, err, tail(string(out), 3))
	}
	return path, Built(ctx, img), nil
}

// Built reports whether Docker has img's image.
func Built(ctx context.Context, img compute.PublicImage) bool {
	return hostdocker.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", img.ImageRef()).Run() == nil
}

// Build builds img's image as img.ImageRef() for this machine's
// architecture, with CloudBurrow's ownership labels and labels (key=value)
// besides, and returns the tag. log, when not nil, has each failed
// attempt's output tail.
func Build(ctx context.Context, img compute.PublicImage, labels []string, log io.Writer) (string, error) {
	return build(ctx, img, labels, log, nil)
}

// BuildStreaming is Build with docker build's whole output, step by step
// (--progress=plain), written to out as it runs, so a build that stalls
// shows where (tools/vmimages, CI's vm-images job).
func BuildStreaming(ctx context.Context, img compute.PublicImage, labels []string, out io.Writer) (string, error) {
	return build(ctx, img, labels, out, out)
}

func build(ctx context.Context, img compute.PublicImage, labels []string, log, progress io.Writer) (string, error) {
	ref := img.ImageRef()
	dir, err := os.MkdirTemp("", "cloudburrow-vm-image-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	for p, c := range img.BuildContext() {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return "", err
		}
		mode := os.FileMode(0o644)
		if strings.HasPrefix(p, "root/usr/lib/cloudburrow/") {
			mode = 0o755
		}
		if err := os.WriteFile(full, c, mode); err != nil {
			return "", err
		}
	}
	args := []string{"build", "--progress=plain", "--platform", "linux/" + runtime.GOARCH, "--build-arg", "BASE=" + img.Base,
		"--label", "cloudburrow.dev/owned=true", "--label", "cloudburrow.dev/vm-image=" + img.Family}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	args = append(args, "-t", ref, dir)
	for n := 1; ; n++ {
		err := attempt(ctx, args, progress)
		if err == nil {
			return ref, nil
		}
		err = fmt.Errorf("build the %s image: %w", img.Family, err)
		if n >= Attempts || ctx.Err() != nil {
			return "", fmt.Errorf("%w (attempt %d of %d)", err, n, Attempts)
		}
		if log != nil {
			fmt.Fprintf(log, "cloudburrow: Compute Engine: attempt %d of %d failed, retrying: %v\n", n, Attempts, err)
		}
		select {
		case <-time.After(retryWait(n)):
		case <-ctx.Done():
			return "", err
		}
	}
}

// attempt runs docker build once, for at most AttemptTimeout, with its
// output copied to progress when not nil.
func attempt(ctx context.Context, args []string, progress io.Writer) error {
	actx, cancel := context.WithTimeout(ctx, AttemptTimeout)
	defer cancel()
	cmd := docker(actx, args...)
	// Stopped as Ctrl-C stops it, so docker cancels the build in BuildKit,
	// and killed when it has not exited waitDelay later.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = waitDelay
	var out tailBuffer
	w := io.Writer(&out)
	if progress != nil {
		w = io.MultiWriter(&out, progress)
	}
	cmd.Stdout, cmd.Stderr = w, w
	// What the build was doing when it was stopped, before docker's own
	// cancellation messages.
	var stopped atomic.Pointer[string]
	defer context.AfterFunc(actx, func() { s := out.String(); stopped.Store(&s) })()
	err := cmd.Run()
	at := out.String()
	if p := stopped.Load(); p != nil {
		at = *p
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("docker build stopped (%v): %s", context.Cause(ctx), tail(at, 5))
	}
	if actx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("docker build did not finish in %s, stopped: %s", AttemptTimeout, tail(at, 5))
	}
	return fmt.Errorf("docker build: %w: %s", err, failure(out.String()))
}

// failure is what a failed build's output says went wrong: its last
// error lines (a RUN's "E: " from apt, BuildKit's "ERROR"), which
// --progress=plain follows with an excerpt of the Dockerfile, or else its
// last lines.
func failure(s string) string {
	var errs []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "E: ") || strings.Contains(l, "ERROR") || strings.Contains(l, "Error: ") {
			errs = append(errs, strings.TrimSpace(l))
		}
	}
	if len(errs) == 0 {
		return tail(s, 5)
	}
	return tail(strings.Join(errs, "\n"), 4)
}

// tailBuffer keeps the last 64 KiB written to it, all of the output
// tail reads.
type tailBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - 64<<10; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

func tail(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}
