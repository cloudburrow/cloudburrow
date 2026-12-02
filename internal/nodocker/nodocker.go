// Package nodocker keeps a package's unit tests off this machine's Docker
// (#2397). A unit test that reads the host's image store or asks its
// daemon passes or fails by what happens to be there: one AlloyDB test
// failed once another branch's image had been built, and passed before.
// Unit tests take fakes (an image lister, a builder, a runner) instead.
//
// A package's TestMain runs its tests through Main, which puts a docker of
// its own first on PATH: it answers every call with a failure and records
// it, and the run fails naming each call once the tests are done. kind,
// which runs docker from PATH, is caught the same way. Child processes the
// tests start inherit the PATH, so a test binary re-run as the CLI is
// guarded too.
package nodocker

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// EnvAllow, set to 1, lets a run reach this machine's Docker: for an
// opt-in test that needs it, run alone (`go test -run`).
const EnvAllow = "CLOUDBURROW_TEST_REAL_DOCKER"

// Guard is the docker installed ahead of the real one on PATH.
type Guard struct {
	dir, log, path string
}

// Install puts the guard's docker first on PATH until Close.
func Install() (*Guard, error) {
	dir, err := os.MkdirTemp("", "nodocker-")
	if err != nil {
		return nil, err
	}
	g := &Guard{dir: dir, log: filepath.Join(dir, "calls"), path: os.Getenv("PATH")}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"docker $*\" >> '" + g.log + "'\n" +
		"echo 'a unit test reached this machine'\"'\"'s Docker (#2397): give it a fake' >&2\n" +
		"exit 125\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+g.path); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return g, nil
}

// Calls are the docker command lines the guard answered, in order.
func (g *Guard) Calls() []string {
	raw, err := os.ReadFile(g.log)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
}

// Close restores PATH and removes the guard.
func (g *Guard) Close() {
	_ = os.Setenv("PATH", g.path)
	_ = os.RemoveAll(g.dir)
}

// Main runs m's tests under a Guard and returns the exit code for os.Exit:
// m.Run's, or 1 when a test reached docker. The tests run unguarded with
// EnvAllow set to 1, with any of allow set (the variables an opt-in test
// that needs Docker is given, such as a stand-in host's), or on Windows,
// where the guard's script cannot run.
func Main(m *testing.M, allow ...string) int {
	unguarded := os.Getenv(EnvAllow) == "1" || runtime.GOOS == "windows"
	for _, v := range allow {
		unguarded = unguarded || os.Getenv(v) != ""
	}
	if unguarded {
		return m.Run()
	}
	g, err := Install()
	if err != nil {
		fmt.Fprintf(os.Stderr, "nodocker: %v\n", err)
		return 1
	}
	code := m.Run()
	calls := g.Calls()
	g.Close()
	if len(calls) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: unit tests reached this machine's Docker (#2397); give them a fake (or set %s=1 for an opt-in test that needs it):\n  %s\n",
			EnvAllow, strings.Join(calls, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	return code
}
