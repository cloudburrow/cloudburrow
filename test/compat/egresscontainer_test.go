//go:build compat

package compat

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestServedClientsSendNothingOffTheMachine runs a served Cloud KMS client
// in Go, Node and Python, over gRPC and REST, each with the ADC fixture
// `cloudburrow env` exports as its only credential, and counts every
// connection attempt it makes to a non-loopback address (#1981).
//
// The count is taken at the network layer, never by a proxy (gaxios on
// Node's fetch ignores HTTPS_PROXY): each client runs in a container on an
// internal Docker network, which has no route out, and its nat table
// redirects every TCP connection and UDP datagram to a non-loopback address,
// and every DNS query, to a sink that logs it and answers nothing real
// (testdata/egress). A relay container, the only one that can reach the
// host, forwards the instance's KMS and token ports; the sink serves them
// on the container's loopback, where the fixture names them. A control
// connection to 192.0.2.1 must be counted first, or a zero proves nothing.
//
// The instance listens on the host's loopback, which a container reaches
// only on Docker Desktop (host.docker.internal). On Linux the relay reaches
// the host at its bridge network's gateway, where nothing of the instance
// listens, so this test forwards each port from that gateway to the
// loopback for its own duration (hostForwarder); on CI every client got EOF
// or a timeout without it.
//
// Each client also gets the variables `cloudburrow env` exports to turn off
// the auth libraries' Regional Access Boundary lookup (#1981), which goes to
// iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/<email>/allowedLocations,
// a URL built from the constant googleapis.com that no endpoint setting
// moves: GOOGLE_SDK_EXPERIMENTAL_PYTHON_REGIONAL_ACCESS_BOUNDARY_LOOKUP_ENABLED
// (Python's google-auth 2.63.0 and later look up only when it is truthy)
// and GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED (Go's cloud.google.com/go/auth
// looks up only when it is "true" or "1"). With them every client must make
// no attempt. Two controls turn each lookup back on and require it to be
// seen, stopped in the container, so a zero is not the counter missing it
// and the exported value is what keeps it local. google-auth 2.55.0 to
// 2.62.2 look up whatever the environment says (docs/security.md).
func TestServedClientsSendNothingOffTheMachine(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvKMS)
	fixture := credentialsFixture(t)
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available")
	}
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var adc struct {
		ProjectID string `json:"project_id"`
		TokenURI  string `json:"token_uri"`
	}
	if err := json.Unmarshal(raw, &adc); err != nil {
		t.Fatalf("read the fixture: %v", err)
	}
	tok, err := url.Parse(adc.TokenURI)
	if err != nil || adc.ProjectID == "" {
		t.Fatalf("the fixture has no usable token_uri or project_id (%v)", err)
	}
	h.requireLocal(tok.Host)
	// The lookup switches, as `cloudburrow env` exports them.
	exported := envVarsFromCLI(t)
	var rabEnv []string
	for _, k := range []string{pythonRABVariable, goRABVariable} {
		if exported[k] != "false" {
			t.Fatalf("cloudburrow env exports %s=%q, want false (#1981)", k, exported[k])
		}
		rabEnv = append(rabEnv, "-e", k+"="+exported[k])
	}
	_, kmsPort, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	image, dir := egressImage(ctx, t)
	if err := os.WriteFile(filepath.Join(dir, "adc.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	network, relay := "cb-egress-"+suffix, "cb-egress-relay-"+suffix
	if b, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal", network).CombinedOutput(); err != nil {
		t.Fatalf("create the internal network: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	args := []string{"run", "-d", "--name", relay, "-v", dir + ":/egress:ro", "--entrypoint", "/egress/sink"}
	hostIP := "127.0.0.1"
	if runtime.GOOS == "linux" {
		hostIP = bridgeGateway(ctx, t)
		args = append(args, "--add-host", "host.docker.internal:"+hostIP)
	}
	args = append(args, image,
		"-forward", "0.0.0.0:"+kmsPort+"=host.docker.internal:"+hostForwarder(t, hostIP, "127.0.0.1:"+kmsPort),
		"-forward", "0.0.0.0:"+tok.Port()+"=host.docker.internal:"+hostForwarder(t, hostIP, tok.Host))
	if b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("start the relay: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", relay).Run() })
	if b, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", "relay", network, relay).CombinedOutput(); err != nil {
		t.Fatalf("connect the relay: %v\n%s", err, b)
	}

	// run runs one client with env (docker run -e arguments, the later
	// value of a variable winning) and returns its results.
	run := func(t *testing.T, client string, env ...string) (ok, failed, attempts []string) {
		t.Helper()
		a := []string{"run", "--rm", "--network", network, "--cap-add", "NET_ADMIN",
			"-v", dir + ":/egress:ro",
			"-e", "EGRESS_KMS=127.0.0.1:" + kmsPort,
			"-e", "EGRESS_PARENT=projects/" + adc.ProjectID + "/locations/global",
			"-e", "EGRESS_PORTS=" + kmsPort + " " + tok.Port(),
			"-e", "GOOGLE_APPLICATION_CREDENTIALS=/egress/adc.json"}
		a = append(a, env...)
		a = append(a, "--entrypoint", "bash", image, "/egress/run.sh", "self", client)
		out, err := exec.CommandContext(ctx, "docker", a...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "DONE") {
			t.Fatalf("the %s probe: %v\n%s", client, err, out)
		}
		control := false
		for _, l := range strings.Split(string(out), "\n") {
			switch {
			case l == "OK self":
			case strings.HasPrefix(l, "OK "):
				ok = append(ok, l)
			case strings.HasPrefix(l, "FAIL "):
				failed = append(failed, l)
			case l == "EGRESS tcp 192.0.2.1:443":
				control = true
			case strings.HasPrefix(l, "EGRESS "):
				attempts = append(attempts, strings.TrimPrefix(l, "EGRESS "))
			}
		}
		if !control {
			t.Fatalf("the control connection to 192.0.2.1 was not counted, so the count proves nothing:\n%s", out)
		}
		if len(failed) > 0 || len(ok) != 2 {
			t.Errorf("served %s clients: %d worked, want 2 (gRPC and REST); failures: %v\n%s", client, len(ok), failed, out)
		}
		return ok, failed, attempts
	}

	for _, client := range []string{"go", "node", "python"} {
		t.Run(client, func(t *testing.T) {
			ok, _, attempts := run(t, client, rabEnv...)
			if len(attempts) > 0 {
				t.Errorf("served %s clients tried to leave the machine %d times (stopped in the container): %v", client, len(attempts), attempts)
			}
			t.Logf("%v; no connection attempt off the machine", ok)
		})
	}

	// The controls: each lookup turned back on must be seen, and nothing
	// else. Each runs the same probe with the exported variables, then the
	// one switch set to true.
	for _, c := range []struct{ client, variable string }{
		{"python", pythonRABVariable},
		{"go", goRABVariable},
	} {
		t.Run("control: "+c.client+" with "+c.variable+"=true", func(t *testing.T) {
			ok, _, attempts := run(t, c.client, append(append([]string{}, rabEnv...), "-e", c.variable+"=true")...)
			lookups := 0
			for _, a := range attempts {
				switch {
				case strings.HasPrefix(a, "dns iamcredentials.googleapis.com "):
					lookups++
				case a == "tcp 198.18.0.1:443":
					// The sink's answer to that lookup.
				default:
					t.Errorf("a served %s client tried to leave the machine (stopped in the container): %s", c.client, a)
				}
			}
			if lookups == 0 {
				t.Fatalf("with %s=true the %s client made no Regional Access Boundary lookup, so the zero above proves "+
					"nothing about the exported value: %v %v", c.variable, c.client, ok, attempts)
			}
			t.Logf("%v; with the lookup on, %d lookups of iamcredentials.googleapis.com (all stopped in the container)", ok, lookups)
		})
	}
}

// The variables that turn the auth libraries' Regional Access Boundary
// lookup on (#1981): Python's google-auth 2.63.0 and later, and Go's
// cloud.google.com/go/auth (and google-auth up to 2.54.0).
const (
	pythonRABVariable = "GOOGLE_SDK_EXPERIMENTAL_PYTHON_REGIONAL_ACCESS_BOUNDARY_LOOKUP_ENABLED"
	goRABVariable     = "GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED"
)

// bridgeGateway is the host's address on Docker's default bridge network,
// where the relay starts.
func bridgeGateway(ctx context.Context, t *testing.T) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "bridge", "--format",
		"{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		t.Fatalf("docker network inspect bridge: %v", err)
	}
	for _, f := range strings.Fields(string(out)) {
		if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
			return f
		}
	}
	t.Fatalf("the bridge network has no IPv4 gateway: %q", out)
	return ""
}

// hostForwarder listens on ip, at a port the system picks, and forwards each
// connection to target, an address of the instance on the host's loopback,
// until the test ends. It returns the port.
func hostForwarder(t *testing.T, ip, target string) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatalf("listen on %s for the relay: %v", ip, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				u, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer u.Close()
				done := make(chan struct{}, 2)
				pipe := func(dst, src net.Conn) {
					_, _ = io.Copy(dst, src)
					if tc, ok := dst.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
					done <- struct{}{}
				}
				go pipe(u, c)
				go pipe(c, u)
				<-done
				<-done
			}()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

// egressImage builds the no-egress container's image (testdata/egress's
// Dockerfile, tagged by its hash so a change rebuilds it) and a directory
// holding the sink, the Go probe built for the daemon's architecture, and
// the scripts, to mount at /egress.
func egressImage(ctx context.Context, t *testing.T) (string, string) {
	t.Helper()
	src, err := filepath.Abs(filepath.Join("testdata", "egress"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(src, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	image := fmt.Sprintf("cloudburrow-compat-egress:%x", sha256.Sum256(dockerfile))[:len("cloudburrow-compat-egress:")+12]
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		if b, err := exec.CommandContext(ctx, "docker", "build", "-t", image, src).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", image, err, b)
		}
	}

	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	dir := t.TempDir()
	for _, pkg := range []string{"sink", "goprobe"} {
		build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, pkg), "./"+filepath.ToSlash(filepath.Join("testdata", "egress", pkg)))
		build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0")
		if b, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, b)
		}
	}
	for _, f := range []string{"run.sh", "probe.py", "probe.js"} {
		b, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return image, dir
}
