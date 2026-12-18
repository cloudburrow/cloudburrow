//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// EnvSDKBox names the prebuilt test/tools/sdkbox (ci.yml's test-binaries
// job); without it the test builds it.
const EnvSDKBox = "CLOUDBURROW_TEST_SDKBOX"

// TestSDKBoxBlocksGoogleAtTheNetworkLayer is the self-test of the box the
// official Python and Node.js suites run in (test/tools/sdkbox, #2174):
// `make compat-python` and `make compat-node` run them only there, on an
// internal Docker network, never on the host, where only the suites' own
// in-process guards stood (and Python's gRPC, from C, is out of
// conftest.py's sight). For each suite's image, with no guard loaded, no
// proxy variable and no instance, the box's probe (probe.py, probe.mjs)
// tries to reach Google as a client with a missed endpoint would: HTTPS to
// storage.googleapis.com and oauth2.googleapis.com, the metadata server by
// address and by name, the auth library's own metadata lookup and token
// request, and a gRPC channel to pubsub.googleapis.com. It checks that:
//
//   - every attempt fails in the client, and none reaches anything;
//   - every attempt is logged as an EGRESS line at the network layer (the
//     lookup of each name, and the connection to 169.254.169.254 or to the
//     sink's 198.18.0.1 answer), the control connection included, which
//     sdkbox requires before it believes an empty log;
//   - without -allow-escapes, those attempts fail the run, as any attempt
//     a suite's client makes does;
//   - and an internal network's own DNS (Docker's embedded resolver, which
//     the KFP, GCPC, Vertex AI SDK, Beam and connector containers on
//     internalNetwork use without the sink) forwards no outside name, so a
//     lookup there never leaves the machine either. The name is
//     example.com, not a Google host.
//
// Nothing leaves the machine: the network is --internal, the DNS answer
// is 198.18.0.1, routed nowhere, and every connection off the loopback
// ends at the sink.
func TestSDKBoxBlocksGoogleAtTheNetworkLayer(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvStorage) // the storage shard, whose first part runs the Python and Node.js suites
	if exec.Command("docker", "info").Run() != nil {
		if toolsRequired() {
			t.Fatal("docker is not available: the SDK suites run only in their box")
		}
		t.Skip("docker is not available: the SDK suites run only in their box")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	root := moduleRoot(t)
	bin := sdkboxBinary(t, ctx, root)

	probe := func(t *testing.T, suite string, allow bool) (string, error) {
		t.Helper()
		args := []string{"-suite", suite, "-repo", root, "-probe"}
		if allow {
			args = append(args, "-allow-escapes")
		}
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		return string(out), err
	}

	common := []string{
		"EGRESS dns storage.googleapis.com ",
		"EGRESS dns oauth2.googleapis.com ",
		"EGRESS dns pubsub.googleapis.com ",
		"EGRESS tcp 169.254.169.254:80",
		"EGRESS tcp 198.18.0.1:443",
	}
	var pythonImage string
	for _, c := range []struct {
		suite  string
		blocks []string
		escape []string
	}{
		{"python", []string{"https storage.googleapis.com", "http 169.254.169.254", "http metadata.google.internal",
			"google-auth compute token refresh", "https oauth2.googleapis.com", "grpc pubsub.googleapis.com"},
			append([]string{"EGRESS dns metadata.google.internal ", "EGRESS tcp 198.18.0.1:80"}, common...)},
		{"node", []string{"https storage.googleapis.com", "http 169.254.169.254", "http metadata.google.internal",
			"google-auth-library compute token", "google-auth-library default credentials", "https oauth2.googleapis.com",
			"grpc pubsub.googleapis.com"}, common},
	} {
		t.Run(c.suite, func(t *testing.T) {
			out, err := probe(t, c.suite, true)
			if err != nil || !strings.Contains(out, "PROBE DONE") {
				t.Fatalf("the %s probe in its box: %v\n%s", c.suite, err, lastLines(out, 60))
			}
			if c.suite == "python" {
				if m := regexp.MustCompile(`the image (\S+) in `).FindStringSubmatch(out); m != nil {
					pythonImage = m[1]
				}
			}
			for _, l := range strings.Split(out, "\n") {
				if strings.HasPrefix(l, "REACHED ") {
					t.Errorf("the %s probe reached something from its box: %s", c.suite, l)
				}
			}
			for _, b := range c.blocks {
				if !strings.Contains(out, "BLOCKED "+b+":") {
					t.Errorf("the %s probe did not report %q blocked:\n%s", c.suite, b, lastLines(out, 60))
				}
			}
			var escapes []string
			for _, l := range strings.Split(out, "\n") {
				if e, ok := strings.CutPrefix(l, "ESCAPE "); ok {
					escapes = append(escapes, e)
				}
			}
			for _, w := range c.escape {
				found := false
				for _, e := range escapes {
					if strings.HasPrefix(e, w) {
						found = true
					}
				}
				if !found {
					t.Errorf("the %s box logged no %q; it logged %v", c.suite, w, escapes)
				}
			}
			t.Logf("%s: every attempt blocked and logged at the network layer: %d lines", c.suite, len(escapes))
		})
	}

	t.Run("an attempt fails the run", func(t *testing.T) {
		out, err := probe(t, "python", false)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 || exit.ExitCode() == 125 {
			t.Fatalf("the probe's attempts without -allow-escapes: %v, want a failed run\n%s", err, lastLines(out, 30))
		}
		if !strings.Contains(out, "tried to leave the machine") {
			t.Errorf("the failed run does not name the attempts:\n%s", lastLines(out, 30))
		}
	})

	t.Run("an internal network's own DNS forwards no outside name", func(t *testing.T) {
		if pythonImage == "" {
			t.Skip("the python probe named no image")
		}
		network := fmt.Sprintf("cb-sdkbox-dns-%d", time.Now().UnixNano()%1e9)
		if b, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal", network).CombinedOutput(); err != nil {
			t.Fatalf("create the internal network: %v\n%s", err, b)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
		if err := checkInternal(ctx, network); err != nil {
			t.Fatal(err)
		}
		out, _ := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--network", network, "--entrypoint", "python", pythonImage, "-I", "-c", `
import socket
try:
    socket.getaddrinfo("example.com", 443)
    print("RESOLVED")
except OSError as err:
    print("UNRESOLVED", type(err).__name__)
`).CombinedOutput()
		if !strings.Contains(string(out), "UNRESOLVED") {
			t.Fatalf("Docker's resolver on an --internal network resolved an outside name, so a lookup there leaves the machine:\n%s", out)
		}
	})
}

// sdkboxBinary is EnvSDKBox's runner, or one built from test/tools/sdkbox.
func sdkboxBinary(t *testing.T, ctx context.Context, root string) string {
	t.Helper()
	if p := os.Getenv(EnvSDKBox); p != "" {
		return p
	}
	out := filepath.Join(t.TempDir(), "sdkbox")
	build := exec.CommandContext(ctx, "go", "build", "-o", out, "./test/tools/sdkbox")
	build.Dir = root
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test/tools/sdkbox: %v\n%s", err, b)
	}
	return out
}
