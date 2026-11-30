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
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// Attempts is how many times Build runs docker build before it gives up.
// The builds fetch packages from the distributions' archives and Google's
// package repository: a fetch that failed for good inside apt's or curl's
// own retries (apt-get exit 100, main run 46370230558) fails the build,
// and a later attempt reuses every layer already built.
const Attempts = 3

// retryWait is how long Build waits before attempt n+1 (n from 1).
var retryWait = func(n int) time.Duration { return time.Duration(n) * 15 * time.Second }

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
	if out, err := exec.CommandContext(ctx, "docker", "load", "-q", "-i", path).CombinedOutput(); err != nil {
		return path, false, fmt.Errorf("docker load -i %s: %w: %s", path, err, tail(string(out), 3))
	}
	return path, Built(ctx, img), nil
}

// Built reports whether Docker has img's image.
func Built(ctx context.Context, img compute.PublicImage) bool {
	return exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", img.ImageRef()).Run() == nil
}

// Build builds img's image as img.ImageRef() for this machine's
// architecture, with CloudBurrow's ownership labels and labels (key=value)
// besides, and returns the tag. log, when not nil, has each failed
// attempt's output tail.
func Build(ctx context.Context, img compute.PublicImage, labels []string, log io.Writer) (string, error) {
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
	args := []string{"build", "--platform", "linux/" + runtime.GOARCH, "--build-arg", "BASE=" + img.Base,
		"--label", "cloudburrow.dev/owned=true", "--label", "cloudburrow.dev/vm-image=" + img.Family}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	args = append(args, "-t", ref, dir)
	for n := 1; ; n++ {
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err == nil {
			return ref, nil
		}
		err = fmt.Errorf("build the %s image: docker build: %w: %s", img.Family, err, tail(string(out), 5))
		if n >= Attempts || ctx.Err() != nil {
			return "", err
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

func tail(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}
