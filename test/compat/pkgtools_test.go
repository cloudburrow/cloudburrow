//go:build compat

package compat

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The package tools (#2366 round 6): npm, Maven and twine, each a format's
// own upload client, in a container beside the tools container, on its
// internal network and sealed by the same init.sh (no route out; a
// loopback connection relayed to the host's; every other attempt an
// EGRESS line in the same log, which fails the test that made it). They
// never run on the host. The image (testdata/pkgtools/Dockerfile) is the
// tools image with the three packages, built the first time a test asks.

const pkgToolsImageName = "cloudburrow-compat-pkgtools"

var (
	pkgToolsOnce sync.Once
	pkgToolsErr  error
)

// packageTools is the tools stack with its package tools' container
// started, for a test that runs npm, mvn or twine (pkgTool).
func packageTools(t *testing.T) *toolsStack {
	t.Helper()
	s := containedTools(t)
	pkgToolsOnce.Do(func() { pkgToolsErr = s.startPackageTools(context.Background()) })
	if pkgToolsErr != nil {
		t.Fatalf("the package tools' container (npm, Maven and twine run only there): %v", pkgToolsErr)
	}
	return s
}

// startPackageTools builds the package tools' image on the tools image
// and starts it on the stack's network.
func (s *toolsStack) startPackageTools(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	began := time.Now()
	src, err := filepath.Abs(filepath.Join("testdata", "pkgtools"))
	if err != nil {
		return err
	}
	df, err := os.ReadFile(filepath.Join(src, "Dockerfile"))
	if err != nil {
		return err
	}
	lock, err := os.ReadFile(filepath.Join(src, "maven-checksums.sha256"))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(append(append(df, lock...), s.image...))
	image := fmt.Sprintf("%s:%x", pkgToolsImageName, sum[:6])
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		// The deploy plugin's Maven downloads from CI's maven-downloads
		// context when there is one (#2916).
		args := append([]string{"build", "--platform", "linux/amd64", "--build-arg", "TOOLS_IMAGE=" + s.image}, mavenDownloadsArgs("pkgtools")...)
		b, err := exec.CommandContext(ctx, "docker", append(args, "-t", image, "-f", filepath.Join(src, "Dockerfile"), src)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("build %s: %v\n%s", image, err, lastLines(string(b), 30))
		}
	}
	setupLogf("the package tools image %s in %s", image, setupSince(began))
	container := s.container + "-pkg"
	if err := s.runToolContainer(ctx, container, image, toolsMounts()); err != nil {
		return err
	}
	s.pkg = container
	// init.sh ends by running the sink, which says so once it listens.
	for deadline := time.Now().Add(2 * time.Minute); ; {
		logs, _ := exec.CommandContext(ctx, "docker", "logs", container).CombinedOutput()
		if strings.Contains(string(logs), "sink ready") {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the package tools' container did not come up:\n%s", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	setupLogf("the package tools' container %s up in %s", container, setupSince(began))
	return nil
}

// pkgTool runs a package tool in the package tools' container, as the
// test's uid, in dir (a t.TempDir, mounted at its own path), with env
// added to the shim's: its combined output, and whether it succeeded.
func pkgTool(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	s := packageTools(t)
	cmd := []string{"exec", "-u", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "-w", dir,
		"-e", "HOME=/home/tools", "-e", "USER=tools", "-e", "TMPDIR=/home/tools"}
	for _, kv := range env {
		cmd = append(cmd, "-e", kv)
	}
	cmd = append(cmd, s.pkg)
	cmd = append(cmd, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", cmd...).CombinedOutput()
	return string(out), err
}
