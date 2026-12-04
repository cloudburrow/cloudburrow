package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsBuildIsAnImageBuildOnly(t *testing.T) {
	for args, want := range map[string]bool{
		"build -t x .": true,
		"build --platform linux/amd64 -t x -f D dir": true,
		"image build -q .":                           true,
		"builder build .":                            true,
		"buildx build --load -t x .":                 true,
		"buildx --builder b build .":                 true,
		"buildx b .":                                 true,
		"--context ci build .":                       true,
		"-H unix:///x.sock build .":                  true,
		"--host=unix:///x.sock build .":              true,
		"--config /tmp/c --log-level debug build .":  true,
		"-D build .":                                 true,
		"run --rm build":                             false, // an image named build
		"image inspect x":                            false,
		"pull busybox":                               false,
		"buildx imagetools inspect x":                false,
		"buildx ls":                                  false,
		"compose build":                              false,
		"--context build ps":                         false, // a context named build
		"":                                           false,
		"-- build":                                   false,
		"exec -it c sh -c docker build .":            false,
		"save -o build.tar x":                        false,
		"builder prune -f":                           false,
		"image ls":                                   false,
		"--tlscacert build image build .":            true,
		"--tlscacert=build build .":                  true,
		"buildx --builder=build inspect":             false,
	} {
		if got := isBuild(strings.Fields(args)); got != want {
			t.Errorf("isBuild(%q) = %v, want %v", args, got, want)
		}
	}
}

func TestPushesRefusesARegistryOutput(t *testing.T) {
	for args, want := range map[string]bool{
		"build -t x .":                                  false,
		"buildx build --push -t x .":                    true,
		"buildx build --push=true -t x .":               true,
		"buildx build --push=false -t x .":              false,
		"buildx build --output type=registry .":         true,
		"buildx build -o type=image,name=x,push=true .": true,
		"buildx build --output=type=image,push=true .":  true,
		"buildx build -otype=registry .":                true,
		"buildx build --output type=local,dest=out .":   false,
		"buildx build -o out .":                         false,
		"buildx build --load --output type=docker .":    false,
	} {
		if got := pushes(strings.Fields(args)) != ""; got != want {
			t.Errorf("pushes(%q) = %v, want %v", args, got, want)
		}
	}
}

// A relayed build runs the real docker outside, with the caller's
// arguments, working directory, stdin and DOCKER_ variables, and returns
// its output and status; anything that is not a build, or would push, is
// refused without running it.
func TestRelayRunsTheBuildOutsideAndRefusesTheRest(t *testing.T) {
	dir, err := os.MkdirTemp("", "gr") // short: a Unix socket's path is limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ran := filepath.Join(dir, "ran")
	fake := filepath.Join(dir, "fake-docker")
	script := "#!/bin/sh\necho \"$@\" >> " + ran + "\necho \"out $* in $(pwd) $DOCKER_BUILDKIT $(cat)\"\necho err >&2\nexit 3\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r, bin, err := startDockerRelay(dir, fake, "/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	if l, err := os.Readlink(filepath.Join(bin, "docker")); err != nil || l != "/bin/true" {
		t.Errorf("bin/docker = %q, %v; want a link to the cage's binary", l, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "docker.sock")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the socket: %v, %v; want 0600", fi, err)
	}
	work := t.TempDir()
	t.Chdir(work)
	t.Setenv("DOCKER_BUILDKIT", "1")
	sock := filepath.Join(dir, "docker.sock")

	var out, errb bytes.Buffer
	code, err := relayBuild(sock, []string{"build", "-t", "x", "."}, strings.NewReader("ctx"), &out, &errb)
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if code != 3 || !strings.Contains(out.String(), "out build -t x . in "+wd+" 1 ctx") || errb.String() != "err\n" {
		t.Errorf("relayed build: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	for _, args := range [][]string{{"run", "--rm", "busybox"}, {"buildx", "build", "--push", "-t", "x", "."}, {"pull", "busybox"}} {
		out.Reset()
		errb.Reset()
		code, err := relayBuild(sock, args, nil, &out, &errb)
		if err != nil || code != 125 || !strings.Contains(errb.String(), "gocage: the docker build relay") {
			t.Errorf("docker %v through the relay: code %d, %v, stderr %q; want refused", args, code, err, errb.String())
		}
	}
	b, _ := os.ReadFile(ran)
	if got := strings.TrimSpace(string(b)); got != "build -t x ." {
		t.Errorf("the real docker ran %q, want the one build", got)
	}
	if n := r.builds.Load(); n != 1 {
		t.Errorf("builds counted %d, want 1", n)
	}
}

func TestWithPathPutsTheShimFirst(t *testing.T) {
	got := withPath([]string{"A=1", "PATH=/usr/bin:/bin"}, "/cage/bin")
	if strings.Join(got, " ") != "A=1 PATH=/cage/bin:/usr/bin:/bin" {
		t.Errorf("withPath = %v", got)
	}
	if got := withPath([]string{"A=1"}, "/cage/bin"); strings.Join(got, " ") != "A=1 PATH=/cage/bin" {
		t.Errorf("withPath without PATH = %v", got)
	}
}

// A docker shim run with an environment that lost the relay's variables
// finds the real docker and the socket from its bin directory on PATH
// (PR #2456's run 47207823942, alloydb 16: exit 127).
func TestDockerShimFindsItsConfigFromPath(t *testing.T) {
	dir, err := os.MkdirTemp("", "gs") // short: a Unix socket's path is limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, bin, err := startDockerRelay(dir, "/usr/bin/docker-real", self)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	other := t.TempDir()
	real, sock := shimConfig(other + string(os.PathListSeparator) + bin + string(os.PathListSeparator) + "/usr/bin")
	if real != "/usr/bin/docker-real" || sock != filepath.Join(dir, "docker.sock") {
		t.Errorf("shimConfig = %q, %q; want the relay's", real, sock)
	}
	if real, sock := shimConfig(other); real != "" || sock != "" {
		t.Errorf("shimConfig with no shim on PATH = %q, %q", real, sock)
	}
}
