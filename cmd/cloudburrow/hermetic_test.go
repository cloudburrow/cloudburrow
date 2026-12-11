package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/nodocker"
)

// Unit tests never read this machine's Docker (#2397): what its image store
// or kind clusters hold would decide whether they pass. TestMain gives
// every test the fakes below in place of the real kind, docker and doctor
// environment, and runs them under nodocker's guard, which fails the run
// when any test reaches docker all the same. A test that needs another
// answer sets its own fake, as cloudmove_test.go's do. The integration
// build (integrationBuild) and the stand-in tests run against a real
// Docker unguarded.

// integrationBuild is set by hermetic_integration_test.go.
var integrationBuild bool

// errNoHost is every fake's answer to a command it does not stand in for.
var errNoHost = errors.New("unit tests run no command on this machine (#2397)")

// hermeticMain runs m's tests with the fakes installed and the guard on.
func hermeticMain(m *testing.M) int {
	if integrationBuild {
		return m.Run()
	}
	kindClusters = func(context.Context) ([]string, error) { return nil, nil }
	// Running instances are recorded in a directory of the run's own, not
	// this user's (#2576); the `up` processes the tests start inherit it.
	registry, err := os.MkdirTemp("", "cloudburrow-registry-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(registry)
	os.Setenv(instanceRegistryEnv, registry)
	// Nor are this machine's processes read for an instance's up.
	listProcesses = func() ([]process, error) { return nil, nil }
	clusterRunner = noClusterRunner{}
	diagnoseDoctorEnv = func() doctor.Env {
		env := doctor.RealEnv()
		env.LookPath = func(string) (string, error) { return "", exec.ErrNotFound }
		env.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
			return nil, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), errNoHost)
		}
		env.Reach = nil // nor reaches the registries
		return env
	}
	diagnoseRunner = fixedArchRunner("arm64")
	// On-premises sites' loop (#2383) finds no site's containers.
	onPremDocker = func(_ context.Context, args ...string) (string, error) {
		return "", fmt.Errorf("docker %s: %w", strings.Join(args, " "), errNoHost)
	}
	// No kind node runs: Compute Engine's start (its sweep of encrypted
	// disks, #2536) and the loop device releases look at none.
	nodeRunning = func(context.Context, string) bool { return false }
	// The stand-in shard's TestProvisionedCompute* (scripts/
	// remote-compute-shard.sh) run docker against the stand-in host.
	return nodocker.Main(m, "CLOUDBURROW_TEST_REMOTE_STANDIN")
}

// noClusterRunner is newCluster's kind and docker on a machine with no kind
// cluster.
type noClusterRunner struct{}

func (noClusterRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	if name == "kind" && strings.Join(args, " ") == "get clusters" {
		return "", nil
	}
	return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), errNoHost)
}

// fixedArchRunner is a prefetch.Runner whose Docker daemon is of its
// architecture and which runs nothing else.
type fixedArchRunner string

func (a fixedArchRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	if name == "docker" && len(args) > 0 && args[0] == "version" {
		return string(a) + "\n", nil
	}
	return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), errNoHost)
}

func (a fixedArchRunner) RunStdout(ctx context.Context, _ io.Writer, name string, args ...string) error {
	_, err := a.Run(ctx, name, args...)
	return err
}
