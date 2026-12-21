//go:build compat

package compat

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The tools container (#2174). Every gcloud, gsutil, bq,
// docker-credential-gcloud, Terraform and OpenTofu command the compat tests
// run, runs in a container on an internal Docker network (`docker network
// create --internal`), which has no route out: an egress block at the
// network layer, which a client that ignores HTTPS_PROXY cannot get round,
// as one did on 2026-11-20. No proxy variable is part of the block (#2174):
// toolEnv and withoutProxy set none, and the shim passes none the run
// inherited into the container, so every attempt to reach Google meets the
// network and is counted, where a refusing proxy would have stopped it
// uncounted. (`cloudburrow terraform --intercept-hardcoded` sets its own
// loopback proxy, the feature its tests measure; it refuses all but the
// hosts it serves locally.)
//
//   - testdata/tools/Dockerfile: Google's cloud-sdk 593.0.0 image, by
//     digest, with Terraform 1.16.6, OpenTofu 1.12.6 and the hashicorp/google
//     and google-beta 8.12.0 providers in a filesystem mirror, each checked
//     against a pinned SHA-256 at build time. init never reaches a registry.
//   - testdata/tools/init.sh: the container's nat table sends every TCP
//     connection to a loopback address to the relay, and so to the same port
//     on the host's loopback, where the instance and the tests' own servers
//     listen; answers every DNS query, *.googleapis.com, *.google.com and
//     metadata.google.internal among them, with 198.18.0.1, routed nowhere
//     (a *.localhost name, the instance's, with 127.0.0.1, as on the host);
//     and logs and refuses every other connection and datagram
//     (testdata/egress/sink). Each is an EGRESS line, an escape the test that
//     ran the tool fails on, and the run fails on at the end.
//   - testdata/tools/shim: what PATH names gcloud, terraform and the rest:
//     `docker exec` into the container, with the caller's working directory,
//     environment and uid. Without the container it runs nothing.
//
// The relay is the one container on both the internal network and the
// default bridge. It forwards to toolsMux, a listener of the test process's
// on the host, which dials the host's loopback only, and only for a
// connection that names the run's token.
//
// Fail closed: no Docker, or no internal network, means the tests skip with
// the reason (fail, where CI requires the tools); a tool is never run on the
// host instead.

const toolsImageName = "cloudburrow-compat-tools"

// toolNames are the commands the shim stands in for.
var toolNames = []string{"gcloud", "gsutil", "bq", "docker-credential-gcloud", "terraform", "tofu"}

// toolsShimDir is the directory TestMain put first on PATH, holding the
// shim under each tool's name.
var toolsShimDir string

// inheritedProxies are the proxy variables' values the test process
// started with, which the shim never passes to a tool.
var inheritedProxies []string

type toolsStack struct {
	image, network, relay, container string
	dir, logDir                      string
	// pkg is the package tools' container (pkgtools_test.go), "" until a
	// test asks for npm, Maven or twine.
	pkg   string
	mux   net.Listener
	token string

	mu       sync.Mutex
	escapes  []string     // from the mux itself
	accepted map[int]bool // escapeLines indexes a test expected (expectEscapes)
	remap    map[int]int  // host loopback ports the mux carries a port to instead (remapPort)
}

var (
	toolsOnce  sync.Once
	toolsState *toolsStack
	toolsErr   error
)

// setupToolShims builds the shim into a fresh directory and puts it first
// on PATH, before any test runs, so no test can reach a tool on the host:
// until a test starts the container (toolBinary), the shim refuses.
func setupToolShims() error {
	dir, err := os.MkdirTemp("", "cb-tools-shim-")
	if err != nil {
		return err
	}
	bin := filepath.Join(dir, "toolshim")
	if err := toolBuild(context.Background(), "toolshim", "./testdata/tools/shim", bin, "CGO_ENABLED=0"); err != nil {
		return fmt.Errorf("the tools shim: %v", err)
	}
	for _, n := range toolNames {
		if err := os.Symlink("toolshim", filepath.Join(dir, n)); err != nil {
			return err
		}
	}
	toolsShimDir = dir
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); proxyVariable(k) && v != "" {
			inheritedProxies = append(inheritedProxies, v)
		}
	}
	return os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// EnvToolsPrebuilt names a directory holding the shim (toolshim) and the
// sink (sink, linux/amd64), built ahead of the run: ci.yml's test-binaries
// job builds them once beside compat.test, so no compat part compiles them,
// and the standard library under them with no build cache, before its first
// test. Without it they are built here, as before.
const EnvToolsPrebuilt = "CLOUDBURROW_TEST_TOOLS_PREBUILT"

// toolBuild puts the binary of pkg at out: EnvToolsPrebuilt's file name
// when that is set, else go build's, with env added to the environment.
func toolBuild(ctx context.Context, name, pkg, out string, env ...string) error {
	if dir := os.Getenv(EnvToolsPrebuilt); dir != "" {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("%s: %v", EnvToolsPrebuilt, err)
		}
		return os.WriteFile(out, b, 0o755)
	}
	build := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
	build.Env = append(os.Environ(), env...)
	if b, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build %s: %v\n%s", pkg, err, b)
	}
	return nil
}

// teardownTools stops the container, and fails the run (returns 1) on any
// escape it logged, whichever test's tool made it.
func teardownTools(code int) int {
	if toolsState != nil {
		if lines := toolsState.unexpectedSince(0); len(lines) > 0 {
			fmt.Fprintf(os.Stderr, "compat: a tool tried to leave the machine; the tools container stopped it at the network layer:\n  %s\n",
				strings.Join(lines, "\n  "))
			code = 1
		}
		toolsState.stop()
	}
	if toolsShimDir != "" {
		_ = os.RemoveAll(toolsShimDir)
	}
	return code
}

// toolsRequired reports whether the run must have the tools container: CI
// names the tools it requires (EnvGcloud, EnvTofu) in the shards that run
// them, so a missing Docker fails there rather than skipping.
func toolsRequired() bool {
	return os.Getenv(EnvGcloud) != "" || os.Getenv(EnvTofu) != ""
}

// toolBinary is the path of the shim for tool, after starting the tools
// container if this is the first test to ask. It skips (or fails, when
// toolsRequired) without Docker, and fails the test, when it ends, on any
// escape logged meanwhile.
func toolBinary(t *testing.T, tool string) string {
	t.Helper()
	containedTools(t)
	return filepath.Join(toolsShimDir, tool)
}

// containedTools is the tools container, after starting it if this is the
// first test to ask, for a test that runs something in it (a tool through
// the shim, or a binary of its own, as the Auth Proxy tests do): it skips
// (or fails, when toolsRequired) without Docker, and fails the test, when
// it ends, on any escape logged meanwhile that the test did not expect
// (expectEscapes).
func containedTools(t *testing.T) *toolsStack {
	t.Helper()
	s := toolsContainer(t)
	start := s.escapeCount()
	t.Cleanup(func() {
		if lines := s.unexpectedSince(start); len(lines) > 0 {
			t.Errorf("a tool tried to leave the machine during this test (stopped in the tools container, at the network layer):\n  %s",
				strings.Join(lines, "\n  "))
		}
	})
	return s
}

func toolsContainer(t *testing.T) *toolsStack {
	t.Helper()
	if toolsShimDir == "" {
		t.Fatal("TestMain did not set up the tools shim")
	}
	startToolsOnce()
	if toolsErr != nil {
		if toolsRequired() || !errors.Is(toolsErr, errNoDocker) {
			t.Fatalf("the tools container (gcloud and Terraform run only there, never on the host): %v", toolsErr)
		}
		t.Skipf("gcloud and Terraform run only in the tools container, on an internal Docker network: %v", toolsErr)
	}
	return toolsState
}

// startToolsOnce starts the tools container the first time it is called;
// toolsErr says how that went.
func startToolsOnce() {
	toolsOnce.Do(func() {
		toolsState, toolsErr = startTools(context.Background(), toolsMounts())
		if toolsErr == nil {
			toolsErr = toolsState.writeShimConfig()
		}
	})
}

var errNoDocker = errors.New("docker is not available")

// toolsMounts are the host directories the container mounts at the same
// paths: the temporary directory (every test's t.TempDir, gcloud
// configuration and Terraform module), the repository, and the instance's
// state directory, fixture and kubeconfig. Nothing under the developer's
// home is mounted unless it is one of those.
func toolsMounts() []string {
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		p, err := filepath.Abs(p)
		if err != nil {
			return
		}
		out = append(out, filepath.Clean(p))
		if r, err := filepath.EvalSymlinks(p); err == nil && r != p {
			out = append(out, r)
		}
	}
	add(os.TempDir())
	add(filepath.Join("..", ".."))
	args := cliArgs()
	for i, a := range args {
		if (a == "--state-dir" || a == "-state-dir") && i+1 < len(args) {
			add(args[i+1])
		} else if v, ok := strings.CutPrefix(a, "--state-dir="); ok {
			add(v)
		}
	}
	for _, v := range []string{"CLOUDBURROW_TEST_CREDENTIALS", "CLOUDBURROW_TEST_KUBECONFIG"} {
		if p := os.Getenv(v); p != "" {
			add(filepath.Dir(p))
		}
	}
	return out
}

// deniedPaths are the developer's own gcloud configuration and ADC, which
// the shim refuses to pass to a tool.
func deniedPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	p := filepath.Join(home, ".config", "gcloud")
	out := []string{p}
	if r, err := filepath.EvalSymlinks(p); err == nil && r != p {
		out = append(out, r)
	}
	return out
}

// toolsImage builds testdata/tools (tagged by the hash of its files, so a
// change rebuilds it), for linux/amd64, the one platform Google's image is
// published for.
func toolsImage(ctx context.Context) (string, error) {
	src, err := filepath.Abs(filepath.Join("testdata", "tools"))
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, f := range []string{"Dockerfile"} {
		b, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			return "", err
		}
		h.Write(b)
	}
	image := fmt.Sprintf("%s:%x", toolsImageName, h.Sum(nil)[:6])
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() == nil {
		return image, nil
	}
	b, err := exec.CommandContext(ctx, "docker", "build", "--platform", "linux/amd64", "-t", image, "-f",
		filepath.Join(src, "Dockerfile"), src).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build %s: %v\n%s", image, err, lastLines(string(b), 30))
	}
	return image, nil
}

// startTools builds the image, the sink and the entrypoint's directory,
// starts the host end of the relay, makes the internal network, and starts
// the relay and the tools container, with mounts at their own paths.
func startTools(ctx context.Context, mounts []string) (*toolsStack, error) {
	if exec.CommandContext(ctx, "docker", "info").Run() != nil {
		return nil, errNoDocker
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	removeStaleTools(ctx)
	began := time.Now()
	image, err := toolsImage(ctx)
	if err != nil {
		return nil, err
	}
	setupLogf("the tools image %s in %s", image, setupSince(began))
	s := &toolsStack{image: image}
	ok := false
	defer func() {
		if !ok {
			s.stop()
		}
	}()
	if s.dir, err = os.MkdirTemp("", "cb-tools-"); err != nil {
		return nil, err
	}
	s.logDir = filepath.Join(s.dir, "log")
	if err := os.Mkdir(s.logDir, 0o777); err != nil {
		return nil, err
	}
	_ = os.Chmod(s.logDir, 0o777)
	if err := toolBuild(ctx, "sink", "./testdata/egress/sink", filepath.Join(s.dir, "sink"), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"); err != nil {
		return nil, fmt.Errorf("the sink: %v", err)
	}
	initSh, err := os.ReadFile(filepath.Join("testdata", "tools", "init.sh"))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(s.dir, "init.sh"), initSh, 0o755); err != nil {
		return nil, err
	}
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	s.token = hex.EncodeToString(tok)

	hostIP := "127.0.0.1"
	if runtime.GOOS == "linux" {
		if hostIP, err = bridgeGatewayIP(ctx); err != nil {
			return nil, err
		}
	}
	if s.mux, err = net.Listen("tcp", net.JoinHostPort(hostIP, "0")); err != nil {
		return nil, fmt.Errorf("listen on %s for the relay: %v", hostIP, err)
	}
	go s.serveMux()
	_, muxPort, _ := net.SplitHostPort(s.mux.Addr().String())

	suffix := fmt.Sprintf("%d-%s", os.Getpid(), s.token[:6])
	network := "cb-tools-" + suffix
	if b, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal",
		"--label", "cloudburrow.compat=tools", "--label", pidLabel, network).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("create the internal network: %v\n%s", err, b)
	}
	s.network = network
	if err := checkInternal(ctx, network); err != nil {
		return nil, err
	}

	relay := "cb-tools-relay-" + suffix
	args := []string{"run", "--pull=never", "-d", "--platform", "linux/amd64", "--name", relay, "--label", "cloudburrow.compat=tools", "--label", pidLabel,
		"-v", s.dir + ":/cbtools:ro", "--entrypoint", "/cbtools/sink"}
	if runtime.GOOS == "linux" {
		args = append(args, "--add-host", "host.docker.internal:"+hostIP)
	}
	args = append(args, image, "-forward", "0.0.0.0:7000=host.docker.internal:"+muxPort)
	if b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("start the relay: %v\n%s", err, b)
	}
	s.relay = relay
	if b, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", "relay", network, relay).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("connect the relay: %v\n%s", err, b)
	}
	// Each stage's time, so a slow start names its stage: main run
	// 50769867176's sqlreplicas 22/27 took 1m9.3s here (about 10 s in its
	// other parts), with nothing to say where (#3313).
	setupLogf("the tools network %s and relay %s in %s", network, relay, setupSince(began))

	container := "cb-tools-" + suffix
	if err := s.runToolContainer(ctx, container, image, mounts); err != nil {
		return nil, err
	}
	s.container = container
	setupLogf("the tools container %s started in %s; waiting for its init.sh", container, setupSince(began))
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if _, err := os.Stat(filepath.Join(s.logDir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
			return nil, fmt.Errorf("the tools container did not come up:\n%s", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	setupLogf("the tools container %s up in %s", container, setupSince(began))
	ok = true
	return s, nil
}

// runToolContainer starts a container of image on the stack's internal
// network, as init.sh seals it: the tools container, and the package
// tools' beside it (pkgtools_test.go), whose EGRESS lines go to the same
// log.
func (s *toolsStack) runToolContainer(ctx context.Context, container, image string, mounts []string) error {
	args := []string{"run", "--pull=never", "-d", "--platform", "linux/amd64", "--name", container, "--label", "cloudburrow.compat=tools", "--label", pidLabel,
		"--network", s.network, "--cap-add", "NET_ADMIN", "-e", "CB_TOOLS_TOKEN=" + s.token,
		"-e", fmt.Sprintf("CB_TOOLS_UID=%d", os.Getuid()), "-e", fmt.Sprintf("CB_TOOLS_GID=%d", os.Getgid()),
		"-v", s.dir + ":/cbtools:ro", "-v", s.logDir + ":/cblog"}
	tmp := []string{filepath.Clean(os.TempDir())}
	if r, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		tmp = append(tmp, r)
	}
	seen := map[string]bool{}
	for _, m := range mounts {
		if seen[m] {
			continue
		}
		seen[m] = true
		mode := ":ro"
		for _, d := range tmp {
			if within(m, d) {
				mode = "" // the tools write their configuration and state here
			}
		}
		args = append(args, "-v", m+":"+m+mode)
	}
	args = append(args, "--entrypoint", "bash", image, "/cbtools/init.sh")
	if b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("start the tools container %s: %v\n%s", container, err, b)
	}
	return nil
}

// pidLabel names the test process that made a container or network, so a
// later run removes those a run killed by go test's -timeout (which skips
// TestMain's teardown) left behind, and only those.
var pidLabel = "cloudburrow.compat.pid=" + strconv.Itoa(os.Getpid())

func removeStaleTools(ctx context.Context) {
	for _, kind := range []string{"container", "network"} {
		args := []string{kind, "ls", "--filter", "label=cloudburrow.compat=tools", "--format", `{{.Name}} {{.Label "cloudburrow.compat.pid"}}`}
		if kind == "container" {
			args = []string{"ps", "-a", "--filter", "label=cloudburrow.compat=tools", "--format", `{{.Names}} {{.Label "cloudburrow.compat.pid"}}`}
		}
		out, err := exec.CommandContext(ctx, "docker", args...).Output()
		if err != nil {
			continue
		}
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.Fields(l)
			if len(f) != 2 {
				continue
			}
			pid, err := strconv.Atoi(f[1])
			if err != nil || pid <= 0 || syscall.Kill(pid, 0) != syscall.ESRCH {
				continue // running, or not ours to judge
			}
			if kind == "container" {
				_ = exec.CommandContext(ctx, "docker", "rm", "-f", "-v", f[0]).Run()
			} else {
				_ = exec.CommandContext(ctx, "docker", "network", "rm", f[0]).Run()
			}
		}
	}
}

func within(p, dir string) bool {
	p, dir = filepath.Clean(p), filepath.Clean(dir)
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// checkInternal fails unless Docker reports the network as internal, with
// no route out, which the block rests on.
func checkInternal(ctx context.Context, network string) error {
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", network, "--format", "{{.Internal}}").Output()
	if err != nil {
		return fmt.Errorf("docker network inspect %s: %v", network, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("the network %s is not --internal (Internal=%s); no tool runs on it", network, strings.TrimSpace(string(out)))
	}
	return nil
}

// bridgeGatewayIP is the host's address on Docker's default bridge network,
// where the relay starts (Linux: the instance listens on the loopback, which
// a container cannot reach, so the mux listens here).
func bridgeGatewayIP(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "bridge", "--format",
		"{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		return "", fmt.Errorf("docker network inspect bridge: %v", err)
	}
	for _, f := range strings.Fields(string(out)) {
		if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
			return f, nil
		}
	}
	return "", fmt.Errorf("the bridge network has no IPv4 gateway: %q", out)
}

// serveMux is the relay's host end: each connection begins "CBTOOLS <token>
// <port>", and is carried to that port on the host's loopback. Anything
// else is an escape.
func (s *toolsStack) serveMux() {
	for {
		c, err := s.mux.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			r := bufio.NewReader(c)
			line, err := r.ReadString('\n')
			f := strings.Fields(line)
			port, perr := strconv.Atoi(lastField(f))
			if err != nil || len(f) != 3 || f[0] != "CBTOOLS" || f[1] != s.token || perr != nil || port <= 0 || port > 65535 {
				s.mu.Lock()
				s.escapes = append(s.escapes, fmt.Sprintf("relay: a connection without the run's token, from %s", c.RemoteAddr()))
				s.mu.Unlock()
				return
			}
			_ = c.SetReadDeadline(time.Time{})
			s.mu.Lock()
			if to, ok := s.remap[port]; ok {
				port = to
			}
			s.mu.Unlock()
			u, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				return
			}
			defer u.Close()
			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(u, r)
				if tc, ok := u.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(c, u)
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}()
			<-done
			<-done
		}()
	}
}

// remapPort makes the mux carry a container's connection to the loopback
// port from to the host's port to instead, until the test ends: for a
// client with a port it always dials (the Auth Proxy's 3307) where the
// instance listens elsewhere, as an instance beside the demo's must.
func (s *toolsStack) remapPort(t *testing.T, from, to int) {
	t.Helper()
	s.mu.Lock()
	if s.remap == nil {
		s.remap = map[int]int{}
	}
	if _, ok := s.remap[from]; ok {
		s.mu.Unlock()
		t.Fatalf("the tools container's port %d is remapped already", from)
	}
	s.remap[from] = to
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		delete(s.remap, from)
		s.mu.Unlock()
	})
}

func lastField(f []string) string {
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

// escapeLines are the container's EGRESS lines so far, then the mux's.
func (s *toolsStack) escapeLines() []string {
	var out []string
	if b, err := os.ReadFile(filepath.Join(s.logDir, "egress.log")); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if l != "" {
				out = append(out, l)
			}
		}
	}
	s.mu.Lock()
	out = append(out, s.escapes...)
	s.mu.Unlock()
	return out
}

func (s *toolsStack) escapeCount() int { return len(s.escapeLines()) }

func (s *toolsStack) escapesSince(n int) []string {
	l := s.escapeLines()
	if n >= len(l) {
		return nil
	}
	return l[n:]
}

// unexpectedSince is escapesSince(n) without the lines a test expected and
// asserted (expectEscapes): every other attempt fails the test that made it
// and the run.
func (s *toolsStack) unexpectedSince(n int) []string {
	l := s.escapeLines()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i := n; i < len(l); i++ {
		if !s.accepted[i] {
			out = append(out, l[i])
		}
	}
	return out
}

// toolEscapes watches the tools container from now: the returned function
// is every escape logged since, expected or not, for a test that asserts a
// tool sent nothing off the machine.
func toolEscapes(t *testing.T) func() []string {
	t.Helper()
	s := toolsContainer(t)
	start := s.escapeCount()
	return func() []string { return s.escapesSince(start) }
}

// expectEscapes is for a test that measures a tool trying to reach Google
// (a gap, such as a provider's hard-coded host): from now, the returned
// function is the escapes that attempt made, blocked at the network layer
// and logged, and marks them expected, so they fail neither the test nor
// the run. They are a DNS query for one of hosts, and, once there is one,
// TCP connections to the sink's answer, 198.18.0.1, on the given ports. Any
// other escape (another host, an address dialled without a lookup) stays
// unexpected and fails the test. The test must call it, and assert on its
// result, before it ends.
func expectEscapes(t *testing.T, hosts []string, ports ...int) func() []string {
	t.Helper()
	s := toolsContainer(t)
	start := s.escapeCount()
	return func() []string {
		l := s.escapeLines()
		var got []string
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.accepted == nil {
			s.accepted = map[int]bool{}
		}
		looked := false
		for i := start; i < len(l); i++ {
			ok := false
			for _, h := range hosts {
				if strings.HasPrefix(l[i], "EGRESS dns "+h+" ") || strings.HasPrefix(l[i], "EGRESS dns "+h+". ") {
					ok, looked = true, true
				}
			}
			for _, p := range ports {
				if looked && l[i] == fmt.Sprintf("EGRESS tcp 198.18.0.1:%d", p) {
					ok = true
				}
			}
			if ok {
				s.accepted[i] = true
				got = append(got, l[i])
			}
		}
		return got
	}
}

func (s *toolsStack) writeShimConfig() error {
	return s.writeShimConfigTo(toolsShimDir, toolsMounts(), inheritedProxies)
}

// writeShimConfigTo writes the shim.json that the shim in dir reads: this
// stack's container, the test's uid, the mounts, the denied paths and the
// proxies it drops.
func (s *toolsStack) writeShimConfigTo(dir string, mounts, proxies []string) error {
	b, err := json.Marshal(map[string]any{
		"container": s.container,
		"user":      fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"mounts":    mounts,
		"denied":    deniedPaths(),
		"proxies":   proxies,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "shim.json"), b, 0o644)
}

// proxyVariable reports whether k names a proxy a tool would send its
// requests through: the curl/Go/Python convention, any case, gRPC's, and
// gcloud's proxy properties. The shim drops the same ones (proxyVariable in
// testdata/tools/shim).
func proxyVariable(k string) bool {
	switch strings.ToUpper(k) {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY", "GRPC_PROXY", "GRPC_NO_PROXY":
		return true
	}
	return strings.HasPrefix(strings.ToUpper(k), "CLOUDSDK_PROXY_")
}

// withoutProxy is env with every proxy variable removed: a tool's requests
// go where it sends them, and the tools container's network, not a proxy,
// stops and counts any bound off the machine (#2174).
func withoutProxy(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !proxyVariable(k) {
			out = append(out, kv)
		}
	}
	return out
}

// toolDial connects to addr as the test sees it: a listener a tool opened,
// gcloud start-iap-tunnel's --local-host-port among them, is on the tools
// container's loopback, not the host's. Within the container it is root's
// connection (init.sh leaves root's loopback traffic in the container), carried
// over `docker exec`'s stdin and stdout. Without the container it is a plain
// dial.
// toolReadFile reads the file at p in the tools container: a path a tool
// reports (gcloud's sdk_root) is the container's, which the host may also
// have, holding something else (a runner's own gcloud). A missing file is
// os.ErrNotExist.
func toolReadFile(t *testing.T, p string) ([]byte, error) {
	t.Helper()
	s := toolsContainer(t)
	var stderr bytes.Buffer
	cmd := exec.Command("docker", "exec", s.container, "sh", "-c", `[ -f "$1" ] || exit 3; cat "$1"`, "sh", p)
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 3 {
		return nil, fmt.Errorf("%s in the tools container: %w", p, os.ErrNotExist)
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s in the tools container: %v: %s", p, err, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

func toolDial(addr string, timeout time.Duration) (net.Conn, error) {
	s := toolsState
	if s == nil || s.container == "" {
		return net.DialTimeout("tcp", addr, timeout)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if _, err := strconv.Atoi(port); err != nil || net.ParseIP(host) == nil {
		return nil, fmt.Errorf("toolDial %q: want IP:PORT", addr)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_, _ = inR.Close(), inW.Close()
		return nil, err
	}
	script := fmt.Sprintf("exec 3<>/dev/tcp/%s/%s || exit 7; echo CB-DIAL-OK; cat <&3 & cat >&3; wait", host, port)
	cmd := exec.Command("docker", "exec", "-i", "-u", "0", s.container, "bash", "-c", script)
	cmd.Stdin, cmd.Stdout = inR, outW
	if err := cmd.Start(); err != nil {
		_, _, _, _ = inR.Close(), inW.Close(), outR.Close(), outW.Close()
		return nil, err
	}
	_, _ = inR.Close(), outW.Close()
	c := &execConn{cmd: cmd, r: outR, w: inW, addr: addr}
	_ = outR.SetReadDeadline(time.Now().Add(timeout))
	var ok [len("CB-DIAL-OK\n")]byte
	if _, err := io.ReadFull(outR, ok[:]); err != nil || string(ok[:]) != "CB-DIAL-OK\n" {
		_ = c.Close()
		return nil, fmt.Errorf("dial %s in the tools container: connection refused", addr)
	}
	_ = outR.SetReadDeadline(time.Time{})
	return c, nil
}

// execConn is a connection made in the tools container, carried over a
// docker exec's stdin and stdout.
type execConn struct {
	cmd  *exec.Cmd
	r, w *os.File
	addr string
	once sync.Once
}

func (c *execConn) Read(b []byte) (int, error)  { return c.r.Read(b) }
func (c *execConn) Write(b []byte) (int, error) { return c.w.Write(b) }
func (c *execConn) Close() error {
	c.once.Do(func() {
		_, _ = c.w.Close(), c.r.Close()
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	})
	return nil
}
func (c *execConn) LocalAddr() net.Addr  { return execAddr("tools-container") }
func (c *execConn) RemoteAddr() net.Addr { return execAddr(c.addr) }
func (c *execConn) SetDeadline(t time.Time) error {
	_ = c.r.SetReadDeadline(t)
	return c.w.SetWriteDeadline(t)
}
func (c *execConn) SetReadDeadline(t time.Time) error  { return c.r.SetReadDeadline(t) }
func (c *execConn) SetWriteDeadline(t time.Time) error { return c.w.SetWriteDeadline(t) }

type execAddr string

func (a execAddr) Network() string { return "tools-container" }
func (a execAddr) String() string  { return string(a) }

// stop removes the containers and the network, by the names this run gave
// them.
func (s *toolsStack) stop() {
	for _, c := range []string{s.pkg, s.container, s.relay} {
		if c != "" {
			_ = exec.Command("docker", "rm", "-f", "-v", c).Run()
		}
	}
	if s.network != "" {
		_ = exec.Command("docker", "network", "rm", s.network).Run()
	}
	if s.mux != nil {
		_ = s.mux.Close()
	}
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}
