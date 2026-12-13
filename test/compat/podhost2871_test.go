package compat

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/doctor"
)

// The unit test for nodeMayAskHostDockerInternal (#2871). This file carries
// no build tag, so `go test ./...` runs it without an instance; the compat
// tests that find where pods reach this machine call the helper.

// nodeMayAskHostDockerInternal reports whether a test may ask the
// instance's kind node for host.docker.internal, as `up`'s clusterHost
// does (#2870): not on Docker Engine on this Linux host, rootful or
// rootless (doctor.Engine.NoHostDockerInternal), where the name is not
// defined and Docker's embedded resolver sent the lookup to the runner's
// upstream DNS server; the kind network's gateway is the host there. When
// `docker info` gives no answer it may ask, as before.
func nodeMayAskHostDockerInternal(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{json .}}").Output()
	if err != nil {
		return true
	}
	return engineMayAskHostDockerInternal(out, runtime.GOOS)
}

// engineMayAskHostDockerInternal is nodeMayAskHostDockerInternal for
// `docker info`'s JSON and the client's OS.
func engineMayAskHostDockerInternal(info []byte, goos string) bool {
	var i doctor.DockerInfo
	if json.Unmarshal(info, &i) != nil {
		return true
	}
	return !doctor.ClassifyEngine(i, goos).NoHostDockerInternal()
}

// The tests that find where pods reach this machine (startOutboundTarget,
// hostRelayArgs, podReachableEndpoint) never ask the kind node for
// host.docker.internal on Docker Engine, as recorded in #2870's fixtures,
// and still ask on Docker Desktop and the other VM engines.
func TestEngineMayAskHostDockerInternal2871(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		fixture, goos string
		want          bool
	}{
		{"docker-engine-linux.json", "linux", false},
		{"rootless-docker-linux.json", "linux", false},
		{"docker-desktop-macos.json", "darwin", true},
		{"docker-desktop-linux.json", "linux", true},
		{"orbstack-macos.json", "darwin", true},
		{"colima-macos.json", "darwin", true},
		{"podman-machine-macos.json", "darwin", true},
	} {
		b, err := os.ReadFile(filepath.Join("..", "..", "internal", "doctor", "testdata", "dockerinfo", c.fixture))
		if err != nil {
			t.Fatal(err)
		}
		if got := engineMayAskHostDockerInternal(b, c.goos); got != c.want {
			t.Errorf("%s on %s: may ask = %v, want %v", c.fixture, c.goos, got, c.want)
		}
	}
	if !engineMayAskHostDockerInternal([]byte("not json"), "linux") {
		t.Error("an unreadable `docker info` stops the lookup; it asks, as before")
	}
}
