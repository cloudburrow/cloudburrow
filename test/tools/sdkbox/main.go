// Command sdkbox runs the official Python and Node.js client suites
// (test/compat-python, test/compat-node) behind a network-layer egress
// block (#2174): in a container on an internal Docker network (`docker
// network create --internal`), which has no route out, never on the host.
// `make compat-python` and `make compat-node` run them only through it.
// It is test infrastructure: never built into cloudburrow, never shipped.
//
// The suites' own guards (conftest.py, guard.mjs) patch sockets inside the
// process. That is not a block: Python's gRPC clients connect from C, which
// conftest.py cannot see, and a client in a subprocess, or a library that
// opens its own sockets, gets round a patch, as a client got round a proxy
// variable on 2026-11-20. The guards stay as a second layer.
//
// The box is the tools container's design (test/compat/toolscontainer_test.go):
//
//   - the suite's image (test/compat-python/Dockerfile, test/compat-node/
//     Dockerfile) holds the clients from the committed lock files, tagged
//     by the hash of those files;
//   - its entrypoint (init.sh) sends every TCP connection to a loopback
//     address to a relay, and so to the same port on the host's loopback,
//     where the instance listens; answers every DNS query with 198.18.0.1,
//     routed nowhere; and logs and refuses every other connection and
//     datagram (test/compat/testdata/egress/sink). Each is an EGRESS line;
//   - the relay is the one container on both the internal network and the
//     default bridge. It reaches only this process's listener on the host,
//     which dials the host's loopback, and only for a connection that names
//     the run's token;
//   - the suite runs as the caller's uid, with the instance's variables
//     from `cloudburrow env --format json` (or CLOUDBURROW_ENV_JSON) in a
//     file, and no other variable of the caller's environment: no proxy
//     variable is part of the block.
//
// After the suite, the run fails on any EGRESS line, unless the control
// connection a box makes first is missing, which fails it too: an empty log
// proves nothing unless the counter counts. Fail closed: without Docker, or
// with a network Docker does not report as internal, nothing runs.
//
//	go run ./test/tools/sdkbox -suite python -- python -m pytest -p no:cacheprovider -v test/compat-python
//	go run ./test/tools/sdkbox -suite node -- node --import ./guard.mjs --test '*.test.mjs'
//	go run ./test/tools/sdkbox -suite python -probe -allow-escapes
//
// -probe runs the suite's escape probe (probe.py, probe.mjs) instead of a
// command, with no instance; -allow-escapes prints each EGRESS line as
// "ESCAPE <line>" and exits with the command's status, for
// TestSDKBoxBlocksGoogleAtTheNetworkLayer (test/compat), which expects them.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed init.sh
var initScript []byte

//go:embed probe.py
var probePy []byte

//go:embed probe.mjs
var probeMjs []byte

// control is the EGRESS line of the connection every box makes first.
const control = "EGRESS tcp 192.0.2.1:443"

// suite is how one suite runs in its box.
type suite struct {
	src     string   // the suite's directory in the repository: its Dockerfile and lock files
	inputs  []string // the files of dir the image is built from, hashed into its tag
	workdir string   // where the command runs, under the copied tree
	copy    []string // what is copied from the repository into the box's writable tree
	probe   []string // the probe's command
}

var suites = map[string]suite{
	"python": {
		src:     "test/compat-python",
		inputs:  []string{"Dockerfile", "requirements.lock"},
		workdir: ".",
		// test_examples.py runs docs/examples/python.md's snippets.
		copy:  []string{"test/compat-python", "docs/examples"},
		probe: []string{"python", "-I", "/cbsdk/probe.py"},
	},
	"node": {
		src:     "test/compat-node",
		inputs:  []string{"Dockerfile", "package.json", "package-lock.json"},
		workdir: "test/compat-node",
		// examples.test.mjs runs docs/examples/node.md's snippets.
		copy: []string{"test/compat-node", "docs/examples"},
		// ESM resolves packages from the importing file's directory, where
		// the box links node_modules.
		probe: []string{"bash", "-c", "cp /cbsdk/probe.mjs ./sdkbox-probe.mjs && exec node sdkbox-probe.mjs"},
	},
}

// passed are the variables of the caller's environment a suite reads that
// `cloudburrow env` does not export: the signing key CI makes for the
// builtin storage server's run, and the color switches. No other variable
// of the caller's goes into the box.
var passed = []string{"CLOUDBURROW_TEST_SIGNING_KEY", "CLOUDBURROW_TEST_SIGNING_EMAIL", "NO_COLOR", "FORCE_COLOR"}

const labelKey = "cloudburrow.compat"
const labelValue = "sdkbox"

var pidLabel = "cloudburrow.compat.pid=" + strconv.Itoa(os.Getpid())

func main() {
	os.Exit(run())
}

func run() int {
	name := flag.String("suite", "", "python or node")
	repo := flag.String("repo", ".", "the repository's root")
	probe := flag.Bool("probe", false, "run the suite's escape probe, with no instance, instead of a command")
	allow := flag.Bool("allow-escapes", false, "print each EGRESS line as ESCAPE <line> and exit with the command's status")
	flag.Parse()
	s, ok := suites[*name]
	if !ok {
		fmt.Fprintln(os.Stderr, "sdkbox: -suite must be python or node")
		return 2
	}
	cmd := flag.Args()
	if *probe {
		cmd = s.probe
	}
	if len(cmd) == 0 {
		fmt.Fprintln(os.Stderr, "sdkbox: no command: sdkbox -suite <python|node> -- <command...>")
		return 2
	}
	root, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sdkbox: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	b := &box{suite: s, name: *name, root: root, probe: *probe}
	defer b.teardown()
	rc, err := b.run(ctx, cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sdkbox: %v\n", err)
		return 125
	}
	lines, err := b.egress()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sdkbox: %v\n", err)
		return 125
	}
	if !contains(lines, control) {
		fmt.Fprintf(os.Stderr, "sdkbox: the control connection to 192.0.2.1 was not counted, so the count proves nothing; the log has %d lines\n", len(lines))
		return 125
	}
	var escapes []string
	for _, l := range lines {
		if l != control {
			escapes = append(escapes, l)
		}
	}
	escapes = append(escapes, b.muxEscapes()...)
	if *allow {
		for _, l := range escapes {
			fmt.Printf("ESCAPE %s\n", l)
		}
		return rc
	}
	if len(escapes) > 0 {
		fmt.Fprintf(os.Stderr, "sdkbox: a client of the %s suite tried to leave the machine; the box stopped it at the network layer:\n  %s\n",
			*name, strings.Join(escapes, "\n  "))
		if rc == 0 {
			rc = 1
		}
		return rc
	}
	fmt.Fprintf(os.Stderr, "sdkbox: no connection attempt off the machine (the control was counted)\n")
	return rc
}

type box struct {
	suite
	name, root string
	probe      bool

	dir, logDir      string
	image, network   string
	relay, container string
	mux              net.Listener
	token            string

	mu      sync.Mutex
	escapes []string
}

func (b *box) run(ctx context.Context, cmd []string) (int, error) {
	if exec.CommandContext(ctx, "docker", "info").Run() != nil {
		return 0, errors.New("docker is not available: the suite runs only in its box, on an internal Docker network, never on the host")
	}
	removeStale(ctx)
	began := time.Now()
	var err error
	if b.image, err = b.buildImage(ctx); err != nil {
		return 0, err
	}
	logf("the image %s in %s", b.image, since(began))
	if b.dir, err = os.MkdirTemp("", "cb-sdkbox-"); err != nil {
		return 0, err
	}
	b.logDir = filepath.Join(b.dir, "log")
	if err := os.Mkdir(b.logDir, 0o777); err != nil {
		return 0, err
	}
	_ = os.Chmod(b.logDir, 0o777)
	if err := b.sink(ctx); err != nil {
		return 0, err
	}
	for f, data := range map[string][]byte{"init.sh": initScript, "probe.py": probePy, "probe.mjs": probeMjs} {
		if err := os.WriteFile(filepath.Join(b.dir, f), data, 0o755); err != nil {
			return 0, err
		}
	}
	env := []string{"-e", "CB_SDK_WORKDIR=" + b.workdir, "-e", "CB_SDK_COPY=" + strings.Join(b.copy, " ")}
	var mounts []string
	if !b.probe {
		vars, err := instanceEnv(ctx)
		if err != nil {
			return 0, err
		}
		raw, err := json.Marshal(vars)
		if err != nil {
			return 0, err
		}
		if err := os.WriteFile(filepath.Join(b.dir, "env.json"), raw, 0o644); err != nil {
			return 0, err
		}
		env = append(env, "-e", "CLOUDBURROW_ENV_JSON=/cbsdk/env.json")
		paths := []string{}
		for _, v := range vars {
			paths = append(paths, v)
		}
		for _, k := range passed {
			if v := os.Getenv(k); v != "" {
				env = append(env, "-e", k+"="+v)
				paths = append(paths, v)
			}
		}
		if mounts, err = fileMounts(paths); err != nil {
			return 0, err
		}
	}
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return 0, err
	}
	b.token = hex.EncodeToString(tok)

	hostIP := "127.0.0.1"
	if runtime.GOOS == "linux" {
		if hostIP, err = bridgeGateway(ctx); err != nil {
			return 0, err
		}
	}
	if b.mux, err = net.Listen("tcp", net.JoinHostPort(hostIP, "0")); err != nil {
		return 0, fmt.Errorf("listen on %s for the relay: %v", hostIP, err)
	}
	go b.serveMux()
	_, muxPort, _ := net.SplitHostPort(b.mux.Addr().String())

	suffix := fmt.Sprintf("%d-%s", os.Getpid(), b.token[:6])
	network := "cb-sdkbox-" + suffix
	if out, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal",
		"--label", labelKey+"="+labelValue, "--label", pidLabel, network).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("create the internal network: %v\n%s", err, out)
	}
	b.network = network
	if err := checkInternal(ctx, network); err != nil {
		return 0, err
	}

	relay := "cb-sdkbox-relay-" + suffix
	args := []string{"run", "-d", "--name", relay, "--label", labelKey + "=" + labelValue, "--label", pidLabel,
		"-v", b.dir + ":/cbsdk:ro", "--entrypoint", "/cbsdk/sink"}
	if runtime.GOOS == "linux" {
		args = append(args, "--add-host", "host.docker.internal:"+hostIP)
	}
	args = append(args, b.image, "-forward", "0.0.0.0:7000=host.docker.internal:"+muxPort)
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("start the relay: %v\n%s", err, out)
	}
	b.relay = relay
	if out, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", "relay", network, relay).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("connect the relay: %v\n%s", err, out)
	}

	b.container = "cb-sdkbox-" + suffix
	args = []string{"run", "--rm", "--name", b.container, "--label", labelKey + "=" + labelValue, "--label", pidLabel,
		"--network", network, "--cap-add", "NET_ADMIN", "-e", "CB_SDK_TOKEN=" + b.token,
		"-e", fmt.Sprintf("CB_SDK_UID=%d", os.Getuid()), "-e", fmt.Sprintf("CB_SDK_GID=%d", os.Getgid()),
		"-v", b.dir + ":/cbsdk:ro", "-v", b.logDir + ":/cblog", "-v", b.root + ":/repo:ro"}
	args = append(args, env...)
	for _, m := range mounts {
		args = append(args, "-v", m+":"+m+":ro")
	}
	args = append(append(args, "--entrypoint", "bash", b.image, "/cbsdk/init.sh"), cmd...)
	logf("the %s suite starts in %s on %s (internal), %s", b.name, b.container, network, since(began))
	c := exec.Command("docker", args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Start(); err != nil {
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = exec.Command("docker", "rm", "-f", "-v", b.container).Run()
		<-done
		return 0, ctx.Err()
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		if exit.ExitCode() == 125 {
			return 0, errors.New("the box did not start (exit 125); its setup failed")
		}
		return exit.ExitCode(), nil
	default:
		return 0, err
	}
}

// buildImage builds the suite's image from its directory, tagged by the
// hash of the files it is built from, so a change to a lock rebuilds it.
func (b *box) buildImage(ctx context.Context) (string, error) {
	dir := filepath.Join(b.root, b.src)
	h := sha256.New()
	for _, f := range b.inputs {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s %d\n", f, len(data))
		h.Write(data)
	}
	image := fmt.Sprintf("cloudburrow-compat-sdk-%s:%x", b.name, h.Sum(nil)[:6])
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() == nil {
		return image, nil
	}
	out, err := exec.CommandContext(ctx, "docker", "build", "-t", image, dir).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build %s: %v\n%s", image, err, lastLines(string(out), 30))
	}
	id, _ := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image).Output()
	logf("built %s (%s)", image, strings.TrimSpace(string(id)))
	return image, nil
}

// sink puts the sink, built for the daemon's platform, in the box's
// directory: CLOUDBURROW_TEST_TOOLS_PREBUILT's (linux/amd64, ci.yml's
// test-binaries job) when the daemon is amd64, else go build's.
func (b *box) sink(ctx context.Context) error {
	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		return fmt.Errorf("docker version: %v", err)
	}
	goarch := strings.TrimSpace(string(arch))
	out := filepath.Join(b.dir, "sink")
	if dir := os.Getenv("CLOUDBURROW_TEST_TOOLS_PREBUILT"); dir != "" && goarch == "amd64" {
		data, err := os.ReadFile(filepath.Join(dir, "sink"))
		if err != nil {
			return fmt.Errorf("CLOUDBURROW_TEST_TOOLS_PREBUILT: %v", err)
		}
		return os.WriteFile(out, data, 0o755)
	}
	build := exec.CommandContext(ctx, "go", "build", "-o", out, "./test/compat/testdata/egress/sink")
	build.Dir = b.root
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goarch, "CGO_ENABLED=0", "GOFLAGS=")
	if data, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build the sink: %v\n%s", err, data)
	}
	return nil
}

// instanceEnv is the instance's variables: CLOUDBURROW_ENV_JSON's file, or
// `cloudburrow env --format json` with CLOUDBURROW_ARGS (CLOUDBURROW_BIN
// names the CLI), as the suites read them on the host before. Never
// printed: it names the instance's fixture and tokens.
func instanceEnv(ctx context.Context) (map[string]string, error) {
	var raw []byte
	if p := os.Getenv("CLOUDBURROW_ENV_JSON"); p != "" {
		var err error
		if raw, err = os.ReadFile(p); err != nil {
			return nil, fmt.Errorf("CLOUDBURROW_ENV_JSON: %v", err)
		}
	} else {
		bin := os.Getenv("CLOUDBURROW_BIN")
		if bin == "" {
			bin = "cloudburrow"
		}
		cmd := exec.CommandContext(ctx, bin, append([]string{"env", "--format", "json"}, strings.Fields(os.Getenv("CLOUDBURROW_ARGS"))...)...)
		cmd.Stderr = io.Discard
		var err error
		if raw, err = cmd.Output(); err != nil {
			return nil, fmt.Errorf("cannot read the instance's environment from `cloudburrow env` (CLOUDBURROW_BIN, CLOUDBURROW_ARGS): %v", err)
		}
	}
	var vars map[string]string
	if err := json.Unmarshal(raw, &vars); err != nil {
		return nil, fmt.Errorf("the instance's environment is not a JSON object of strings: %v", err)
	}
	return vars, nil
}

// fileMounts are the directories of the values that name a file (the ADC
// fixture, a signing key), mounted read-only at their own paths so the
// variables hold in the box. The developer's own gcloud configuration is
// refused: no value of the instance's names it, and none may.
func fileMounts(values []string) ([]string, error) {
	var denied []string
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".config", "gcloud")
		denied = append(denied, p)
		if r, err := filepath.EvalSymlinks(p); err == nil {
			denied = append(denied, r)
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if !filepath.IsAbs(v) {
			continue
		}
		st, err := os.Stat(v)
		if err != nil || st.IsDir() {
			continue
		}
		dirs := []string{filepath.Dir(filepath.Clean(v))}
		if r, err := filepath.EvalSymlinks(v); err == nil {
			dirs = append(dirs, filepath.Dir(r))
		}
		for _, d := range dirs {
			for _, n := range denied {
				if within(d, n) || within(n, d) {
					return nil, fmt.Errorf("a variable names a file in %s, the developer's gcloud configuration: refused", d)
				}
			}
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func within(p, dir string) bool {
	p, dir = filepath.Clean(p), filepath.Clean(dir)
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// egress is the box's EGRESS lines, in order.
func (b *box) egress() ([]string, error) {
	data, err := os.ReadFile(filepath.Join(b.logDir, "egress.log"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, "EGRESS ") {
			out = append(out, l)
		}
	}
	return out, nil
}

func (b *box) muxEscapes() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.escapes...)
}

// serveMux is the relay's host end: each connection begins "CBTOOLS <token>
// <port>" (the sink's -loopback header), and is carried to that port on the
// host's loopback. Anything else is an escape.
func (b *box) serveMux() {
	for {
		c, err := b.mux.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			r := bufio.NewReader(c)
			line, err := r.ReadString('\n')
			f := strings.Fields(line)
			var port int
			var perr error = errors.New("no port")
			if len(f) == 3 {
				port, perr = strconv.Atoi(f[2])
			}
			if err != nil || len(f) != 3 || f[0] != "CBTOOLS" || f[1] != b.token || perr != nil || port <= 0 || port > 65535 {
				b.mu.Lock()
				b.escapes = append(b.escapes, fmt.Sprintf("relay: a connection without the run's token, from %s", c.RemoteAddr()))
				b.mu.Unlock()
				return
			}
			_ = c.SetReadDeadline(time.Time{})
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

// teardown removes the box, the relay, the network and the directory. The
// image stays, as the tools image does, for the next run.
func (b *box) teardown() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if b.mux != nil {
		_ = b.mux.Close()
	}
	for _, c := range []string{b.container, b.relay} {
		if c != "" {
			_ = exec.CommandContext(ctx, "docker", "rm", "-f", "-v", c).Run()
		}
	}
	if b.network != "" {
		_ = exec.CommandContext(ctx, "docker", "network", "rm", b.network).Run()
	}
	if b.dir != "" {
		_ = os.RemoveAll(b.dir)
	}
}

// removeStale removes the boxes, relays and networks a killed run left,
// whose process is gone, and only those.
func removeStale(ctx context.Context) {
	for _, kind := range []string{"container", "network"} {
		args := []string{"network", "ls", "--filter", "label=" + labelKey + "=" + labelValue, "--format", `{{.Name}} {{.Label "cloudburrow.compat.pid"}}`}
		if kind == "container" {
			args = []string{"ps", "-a", "--filter", "label=" + labelKey + "=" + labelValue, "--format", `{{.Names}} {{.Label "cloudburrow.compat.pid"}}`}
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

// checkInternal fails unless Docker reports the network as internal, with
// no route out, which the block rests on.
func checkInternal(ctx context.Context, network string) error {
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", network, "--format", "{{.Internal}}").Output()
	if err != nil {
		return fmt.Errorf("docker network inspect %s: %v", network, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("the network %s is not --internal (Internal=%s); nothing runs on it", network, strings.TrimSpace(string(out)))
	}
	return nil
}

// bridgeGateway is the host's address on Docker's default bridge network,
// where the relay reaches this process on Linux.
func bridgeGateway(ctx context.Context) (string, error) {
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

func contains(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}
	return false
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sdkbox: %s %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func since(t time.Time) time.Duration { return time.Since(t).Round(100 * time.Millisecond) }
