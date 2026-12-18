// Command gocage runs a compat test binary (compat.test, browser.test, the
// e2e and test/k8s binaries) behind a network-layer egress block on a
// Linux host (#2389). Those binaries build Google's official Go clients
// (cloud.google.com/go/..., google.golang.org/api/...) in process, on the
// host, where only configuration kept them local: Harness.requireLocal
// refuses an endpoint variable that is not loopback, and each client is
// built with option.WithEndpoint. A client or library that ignores those
// options (a token source refreshing at a hard-coded host, a metadata
// probe, a metrics exporter) would have reached Google from the host, and
// nothing would have counted it.
//
// The binary cannot run in a container as the Python and Node.js suites
// do (test/tools/sdkbox, #2174): it drives the host's Docker with bind
// mounts of its own temporary directories, starts and restarts the
// instance with the CLI, binds the loopback ports the instance and the
// tools container dial back (the connectors' 127.0.0.1:3307, httptest
// servers, the sdkbox and tools relays), and runs Chrome against the
// console. So it stays on the host, with the host's loopback, and the
// block is put round its process tree instead:
//
//   - the command runs in a cgroup v2 of its own, which every process it
//     starts inherits (Chrome, the CLI, kubectl, kind, go build);
//   - iptables and ip6tables rules match that cgroup's sockets (-m cgroup
//     --path) in OUTPUT, so nothing else on the host is touched: the
//     Actions runner keeps GitHub, and Docker's containers, whose traffic
//     is forwarded rather than sent, keep their own blocks;
//   - a TCP connection or UDP datagram to the loopback (the instance's
//     ports, kind's API server, the relays) or to a private range
//     (10/8, 172.16/12, 192.168/16: Docker's and kind's networks, the
//     Compute Engine VM containers) passes;
//   - every DNS query, to any server, goes to the sink
//     (test/compat/testdata/egress/sink) on the loopback, which logs the
//     name and answers 198.18.0.1, routed nowhere (*.localhost: 127.0.0.1,
//     unlogged; the host's own name, bare and under each search domain
//     of /etc/resolv.conf: the host's address, unlogged, as
//     nss-myhostname answers it, since a runner's name may be in its
//     cloud's DNS alone);
//   - every other TCP connection and UDP datagram goes to the sink, which
//     logs its destination and refuses it; anything else the nat table did
//     not take is refused by the filter table, and counted there;
//   - IPv6 passes only to ::1 and fc00::/7, and anything else is refused
//     and counted;
//   - every DNS query, and the sink's answer, is tracked in a conntrack
//     zone of the cage's own (the raw table), so a process outside the
//     cage that asks the same server from a source port a caged query
//     used meets no entry of the cage's, and is neither redirected nor
//     counted (#3234).
//
// Each attempt is an EGRESS line, or a packet in the filter table's count,
// and fails the run, as the sdkbox's do. Before the command, a control
// connection to 192.0.2.1 is made from inside the cgroup, and the command
// runs only once the sink has counted it: an empty log proves nothing
// unless the counter counts. Fail closed: in -mode require, a host without
// cgroup v2, iptables or root (sudo -n) runs nothing.
//
// The go command inside (the tests' go build of probes and relays) fetches
// modules through a GOPROXY relay on the loopback, which this process,
// outside the cgroup, serves from the caller's GOPROXY: the Go module
// proxy protocol only, never a general proxy, and no proxy variable goes
// in.
//
// The escape probe (TestGoClientsBlockedAtTheNetworkLayer2389) appends
// "GOCAGE-EXPECT <regexp>" lines to the log (CLOUDBURROW_TEST_GOCAGE_LOG)
// before its deliberate attempts and "GOCAGE-EXPECT-END" after them; an
// EGRESS line between the two that matches one of those expressions is the
// probe's, printed as EXPECTED and not counted against the run.
//
// Usage, as go test's -exec or in front of a test binary:
//
//	go test -tags=compat -exec 'bin/gocage' ./test/compat/
//	gocage -mode require ./compat.test -test.v -test.run ...
//
// -mode auto (the default; GOCAGE_MODE) runs the command without the block,
// saying so, where the block cannot be put up: macOS, which has no
// per-process filter short of changing the host's firewall, or a Linux
// host without sudo. -mode require (ci.yml) fails instead.
//
// It is test infrastructure: never built into cloudburrow, never shipped.
// Standard library only.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// control is the EGRESS line of the connection every cage makes first.
const control = "EGRESS tcp 192.0.2.1:443"

// cgroupRoot is the cgroup v2 mount; cgroupBase the cages' parent in it.
const (
	cgroupRoot = "/sys/fs/cgroup"
	cgroupBase = "cloudburrow-gocage"
)

// chainPrefix names each cage's iptables chains: CBGC-<pid>.
const chainPrefix = "CBGC-"

// The cage's own variables, between this process and its child.
const (
	envInside  = "CB_GOCAGE_INSIDE"
	envCgroup  = "CB_GOCAGE_CGROUP"
	envProxy   = "CB_GOCAGE_GOPROXY"
	envLogPath = "CLOUDBURROW_TEST_GOCAGE_LOG" // the probe test reads it
)

// proxyVars are dropped: no proxy variable is part of the block, and one
// would only send a client somewhere the block then refuses.
var proxyVars = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"}

// private are the IPv4 ranges a caged process may reach: the loopback and
// RFC 1918's, where Docker's and kind's networks are. Nothing there is a
// route off the machine's own network.
var private = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

func main() {
	if filepath.Base(os.Args[0]) == "docker" {
		os.Exit(dockerShim())
	}
	if os.Getenv(envInside) == "1" {
		os.Exit(inside())
	}
	os.Exit(run())
}

func run() int {
	mode := os.Getenv("GOCAGE_MODE")
	if mode == "" {
		mode = "auto"
	}
	args := os.Args[1:]
	sinkPath := ""
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		f := args[0]
		args = args[1:]
		switch {
		case f == "--":
			goto done
		case f == "-mode" || f == "-sink":
			if len(args) == 0 {
				fmt.Fprintf(os.Stderr, "gocage: %s needs a value\n", f)
				return 2
			}
			if f == "-mode" {
				mode = args[0]
			} else {
				sinkPath = args[0]
			}
			args = args[1:]
		case strings.HasPrefix(f, "-mode="):
			mode = strings.TrimPrefix(f, "-mode=")
		case strings.HasPrefix(f, "-sink="):
			sinkPath = strings.TrimPrefix(f, "-sink=")
		default:
			fmt.Fprintf(os.Stderr, "gocage: unknown flag %s\nusage: gocage [-mode auto|require] [-sink path] [--] command [args...]\n", f)
			return 2
		}
	}
done:
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: gocage [-mode auto|require] [-sink path] [--] command [args...]")
		return 2
	}
	if mode != "auto" && mode != "require" {
		fmt.Fprintf(os.Stderr, "gocage: -mode must be auto or require, not %q\n", mode)
		return 2
	}
	if why := unavailable(); why != "" {
		if mode == "require" {
			fmt.Fprintf(os.Stderr, "gocage: FAIL: the network-layer block cannot be put up here (%s); -mode require runs nothing without it\n", why)
			return 125
		}
		fmt.Fprintf(os.Stderr, "gocage: no network-layer block on this host (%s): %s runs with the harness's endpoint settings and requireLocal only (#2389)\n", why, filepath.Base(args[0]))
		return passthrough(args)
	}
	c := &cage{sinkPath: sinkPath}
	defer c.teardown()
	rc, err := c.run(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gocage: FAIL: %v\n", err)
		return 125
	}
	return rc
}

// unavailable says why the block cannot be put up on this host, or "".
func unavailable() string {
	if runtime.GOOS != "linux" {
		return runtime.GOOS + " has no per-process network filter the cage can use without changing the host's firewall"
	}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return "no cgroup v2 at " + cgroupRoot
	}
	for _, t := range []string{"iptables", "ip6tables"} {
		if _, err := exec.LookPath(t); err != nil {
			if _, err := os.Stat("/usr/sbin/" + t); err != nil {
				return "no " + t
			}
		}
	}
	if os.Geteuid() != 0 && exec.Command("sudo", "-n", "true").Run() != nil {
		return "not root, and sudo -n is refused"
	}
	return ""
}

// passthrough runs the command as it is, with its status.
func passthrough(args []string) int {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return wait(cmd)
}

// wait starts cmd, passes SIGINT and SIGTERM on to it, and returns its
// exit status (128+signal when a signal ended it).
func wait(cmd *exec.Cmd) int {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "gocage: %v\n", err)
		return 127
	}
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	return status(cmd.Wait())
}

func status(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	fmt.Fprintf(os.Stderr, "gocage: %v\n", err)
	return 127
}

type cage struct {
	sinkPath string

	id      string // CBGC-<pid>
	cgroup  string // cloudburrow-gocage/<pid>, relative to cgroupRoot
	dir     string
	logPath string
	sink    *exec.Cmd
	relay   *http.Server
	fetched atomic.Int64
	docker  *dockerRelay

	rules bool
}

func (c *cage) run(args []string) (int, error) {
	began := time.Now()
	c.id = chainPrefix + strconv.Itoa(os.Getpid())
	c.cgroup = cgroupBase + "/" + strconv.Itoa(os.Getpid())
	removeStale()
	var err error
	if c.dir, err = os.MkdirTemp("", "cb-gocage-"); err != nil {
		return 0, err
	}
	c.logPath = filepath.Join(c.dir, "egress.log")
	if err := os.WriteFile(c.logPath, nil, 0o600); err != nil {
		return 0, err
	}
	sink, err := c.sinkBinary()
	if err != nil {
		return 0, err
	}
	ports, err := c.startSink(sink)
	if err != nil {
		return 0, err
	}
	proxyURL, err := c.startRelay()
	if err != nil {
		return 0, err
	}
	if err := c.block(ports); err != nil {
		return 0, err
	}
	logf("the block is up in %s: cgroup %s, chains %s; the sink on 127.0.0.1:%d (dns), :%d (tcp), :%d (udp)",
		since(began), c.cgroup, c.id, ports.dns, ports.tcp, ports.udp)

	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	env := append(os.Environ(), envInside+"=1", envCgroup+"="+c.cgroup, envProxy+"="+proxyURL, envLogPath+"="+c.logPath)
	// The docker build relay (dockerrelay.go): the command's docker is
	// this binary, which sends an image build out of the cage, here.
	if real, err := exec.LookPath("docker"); err == nil {
		if real, err = filepath.Abs(real); err != nil {
			return 0, err
		}
		var bin string
		if c.docker, bin, err = startDockerRelay(c.dir, real, self); err != nil {
			return 0, fmt.Errorf("the docker build relay: %v", err)
		}
		env = append(withPath(env, bin), envDockerReal+"="+real, envDockerSock+"="+filepath.Join(c.dir, "docker.sock"))
	}
	cmd := exec.Command(self, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = env
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	// The child waits, running nothing, until it is in the cgroup.
	if err := privileged(fmt.Sprintf("echo %d > %s/%s/cgroup.procs\n", cmd.Process.Pid, cgroupRoot, c.cgroup)); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return 0, fmt.Errorf("move the command into its cgroup: %v", err)
	}
	stopWatch := watchLog(c.logPath, os.Stderr)
	rc := status(cmd.Wait())
	if rc == 125 {
		// inside's own failure: the block was not proven, nothing ran.
		stopWatch()
		return 125, nil
	}
	// The sink logs an attempt as it sees it; a moment for the last one.
	time.Sleep(time.Second)
	stopWatch()
	data, err := os.ReadFile(c.logPath)
	if err != nil {
		return 0, err
	}
	v := judge(string(data))
	if !v.control {
		return 0, fmt.Errorf("the control connection to 192.0.2.1 was not counted, so the count proves nothing; the log has %d EGRESS lines", len(v.escapes)+len(v.expected))
	}
	escapes := append(v.escapes, c.refused()...)
	for _, l := range tally(v.expected) {
		fmt.Fprintf(os.Stderr, "gocage: EXPECTED %s (the escape probe's)\n", l)
	}
	if n := c.fetched.Load(); n > 0 {
		logf("%d module requests went through the GOPROXY relay", n)
	}
	if c.docker != nil {
		if n := c.docker.builds.Load(); n > 0 {
			logf("%d image builds went through the docker build relay, outside the cage", n)
		}
	}
	if len(escapes) > 0 {
		fmt.Fprintf(os.Stderr, "gocage: a process of %s tried to leave the machine; the block stopped it at the network layer:\n  %s\n",
			filepath.Base(args[0]), strings.Join(tally(escapes), "\n  "))
		if rc == 0 {
			rc = 1
		}
		return rc, nil
	}
	logf("no connection attempt off the machine (the control was counted, %d the probe's)", len(v.expected))
	return rc, nil
}

// watchLog prints each attempt the sink logs as it comes, with the time,
// so the log of the run shows which test made it: the verdict at the end
// tallies them without times (PR #2456's run 47207823942, storage 5: two
// lookups of the runner's own name, which none of the part's tests could
// be told apart by). The control connection is left out; at most
// watchLogMax lines are printed. stop reads what is left and returns.
func watchLog(path string, w io.Writer) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		var off int64
		var partial string
		printed := 0
		var window []*regexp.Regexp // the probe's open GOCAGE-EXPECT window
		read := func() {
			f, err := os.Open(path)
			if err != nil {
				return
			}
			defer f.Close()
			if _, err := f.Seek(off, io.SeekStart); err != nil {
				return
			}
			b, _ := io.ReadAll(f)
			off += int64(len(b))
			lines := strings.Split(partial+string(b), "\n")
			partial = lines[len(lines)-1]
			for _, l := range lines[:len(lines)-1] {
				switch {
				case strings.HasPrefix(l, "GOCAGE-EXPECT "):
					if re, err := regexp.Compile(strings.TrimPrefix(l, "GOCAGE-EXPECT ")); err == nil {
						window = append(window, re)
					}
					continue
				case l == "GOCAGE-EXPECT-END":
					window = nil
					continue
				}
				if !strings.HasPrefix(l, "EGRESS ") || l == control {
					continue
				}
				// The escape probe's own attempts, in its open window, are
				// tallied by the verdict and use none of the lines: main run
				// 50400369367's probe used all 50 by 23:13:35, and the one
				// unexpected lookup after it had no time (#3234).
				if probes(window, l) {
					continue
				}
				if printed++; printed <= watchLogMax {
					fmt.Fprintf(w, "gocage: %s seen: %s\n", time.Now().UTC().Format("15:04:05"), l)
				} else if printed == watchLogMax+1 {
					fmt.Fprintf(w, "gocage: %s more attempts; the verdict counts them all\n", time.Now().UTC().Format("15:04:05"))
				}
			}
		}
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				read()
				return
			case <-t.C:
				read()
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// probes is whether l matches one of an open window's expressions.
func probes(window []*regexp.Regexp, l string) bool {
	for _, re := range window {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

// watchLogMax is how many attempts watchLog prints.
const watchLogMax = 50

// verdict is what a cage's log says.
type verdict struct {
	control  bool
	expected []string // the escape probe's own attempts
	escapes  []string
}

// judge reads an egress log: the sink's EGRESS lines and the probe's
// GOCAGE-EXPECT windows. A window left open (no GOCAGE-EXPECT-END) excuses
// nothing.
func judge(log string) verdict {
	var v verdict
	lines := strings.Split(log, "\n")
	type window struct {
		start, end int
		res        []*regexp.Regexp
	}
	var windows []window
	cur := -1
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "GOCAGE-EXPECT "):
			re, err := regexp.Compile(strings.TrimPrefix(l, "GOCAGE-EXPECT "))
			if err != nil {
				continue
			}
			if cur < 0 {
				windows = append(windows, window{start: i, end: -1})
				cur = len(windows) - 1
			}
			windows[cur].res = append(windows[cur].res, re)
		case l == "GOCAGE-EXPECT-END":
			if cur >= 0 {
				windows[cur].end = i
				cur = -1
			}
		}
	}
	excused := func(i int, l string) bool {
		for _, w := range windows {
			if w.end < 0 || i < w.start || i > w.end {
				continue
			}
			for _, re := range w.res {
				if re.MatchString(l) {
					return true
				}
			}
		}
		return false
	}
	for i, l := range lines {
		if !strings.HasPrefix(l, "EGRESS ") {
			continue
		}
		switch {
		case l == control:
			// The cage's own, and any the probe makes to check the count.
			v.control = true
		case excused(i, l):
			v.expected = append(v.expected, l)
		default:
			v.escapes = append(v.escapes, l)
		}
	}
	return v
}

// tally is lines, each once in the order first seen, with how many times
// it came when more than once.
func tally(lines []string) []string {
	n := map[string]int{}
	var order []string
	for _, l := range lines {
		if n[l] == 0 {
			order = append(order, l)
		}
		n[l]++
	}
	for i, l := range order {
		if n[l] > 1 {
			order[i] = fmt.Sprintf("%s (x%d)", l, n[l])
		}
	}
	return order
}

// inside is the child: it waits until it is in the cage's cgroup, makes
// the control connection, waits for the sink to count it, and only then
// becomes the command.
func inside() int {
	cg := os.Getenv(envCgroup)
	logPath := os.Getenv(envLogPath)
	args := os.Args[1:]
	deadline := time.Now().Add(15 * time.Second)
	for {
		raw, _ := os.ReadFile("/proc/self/cgroup")
		if strings.TrimSpace(string(raw)) == "0::/"+cg {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "gocage: FAIL: the command was not moved into the cgroup %s (it is in %q); nothing ran\n", cg, strings.TrimSpace(string(raw)))
			return 125
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn, err := net.DialTimeout("tcp", "192.0.2.1:443", 3*time.Second); err == nil {
		conn.Close()
	}
	counted := false
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if data, err := os.ReadFile(logPath); err == nil && strings.Contains(string(data), control+"\n") {
			counted = true
			break
		}
	}
	if !counted {
		fmt.Fprintln(os.Stderr, "gocage: FAIL: the control connection to 192.0.2.1 from inside the cgroup was not counted, so the block is not in place; nothing ran")
		return 125
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "gocage: %v\n", err)
		return 127
	}
	if path, err = filepath.Abs(path); err != nil {
		fmt.Fprintf(os.Stderr, "gocage: %v\n", err)
		return 127
	}
	env := cageEnv(os.Environ(), os.Getenv(envProxy), logPath)
	if err := syscall.Exec(path, args, env); err != nil {
		fmt.Fprintf(os.Stderr, "gocage: exec %s: %v\n", path, err)
		return 127
	}
	return 0
}

// cageEnv is the command's environment: the caller's, less the cage's own
// variables and every proxy variable, with GOPROXY the relay's and the log
// for the probe.
func cageEnv(environ []string, goproxy, logPath string) []string {
	drop := map[string]bool{envInside: true, envCgroup: true, envProxy: true, envLogPath: true, "GOPROXY": true}
	for _, k := range proxyVars {
		drop[k] = true
	}
	var out []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	return append(out, "GOPROXY="+goproxy, envLogPath+"="+logPath)
}

// withPath is environ with dir first in PATH.
func withPath(environ []string, dir string) []string {
	out := make([]string, 0, len(environ)+1)
	path := ""
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
			continue
		}
		out = append(out, kv)
	}
	if path == "" {
		return append(out, "PATH="+dir)
	}
	return append(out, "PATH="+dir+string(os.PathListSeparator)+path)
}

// sinkBinary is the sink for this host: -sink, GOCAGE_SINK, CLOUDBURROW_TEST_TOOLS_PREBUILT's
// (linux/amd64, ci.yml's test-binaries job) on amd64, or go build's from
// the repository the working directory is in.
func (c *cage) sinkBinary() (string, error) {
	if c.sinkPath != "" {
		return c.sinkPath, nil
	}
	if p := os.Getenv("GOCAGE_SINK"); p != "" {
		return p, nil
	}
	if dir := os.Getenv("CLOUDBURROW_TEST_TOOLS_PREBUILT"); dir != "" && runtime.GOARCH == "amd64" {
		p := filepath.Join(dir, "sink")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	root, err := repoRoot()
	if err != nil {
		return "", err
	}
	out := filepath.Join(c.dir, "sink")
	build := exec.Command("go", "build", "-o", out, "./test/compat/testdata/egress/sink")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=")
	if data, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the sink: %v\n%s", err, data)
	}
	return out, nil
}

// repoRoot is the nearest directory up from the working directory with
// the sink's source.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "test", "compat", "testdata", "egress", "sink", "main.go")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no sink: pass -sink, set CLOUDBURROW_TEST_TOOLS_PREBUILT, or run from the repository")
		}
		dir = parent
	}
}

type sinkPorts struct{ dns, tcp, udp int }

// selfArg is the sink's -dns-self: the host's own names and its address,
// or "" when either is unknown (each lookup of the name is then logged,
// and fails the run, as before). A process that resolves the machine's own
// name (getaddrinfo of gethostname's, which glibc asks as
// <name>.<search domain> first) asks the cloud's DNS for it where
// /etc/hosts lacks it and no nss-myhostname answers it: an Actions runner
// on EC2 (main run 47239808392, storage 13/13: ip-10-0-138-214.ec2.internal
// type 1 and 28). That is the machine, not a host off it.
func selfArg() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return ""
	}
	resolv, _ := os.ReadFile("/etc/resolv.conf")
	names := selfNames(host, string(resolv))
	addr := outboundAddr()
	if len(names) == 0 || addr == "" {
		return ""
	}
	return strings.Join(names, ",") + "=" + addr
}

// selfNames are host's names as a resolver asks them: itself, its first
// label, and each of those under every search domain (and the domain line)
// of resolv.conf.
func selfNames(host, resolv string) []string {
	host = strings.ToLower(strings.Trim(host, "."))
	if host == "" {
		return nil
	}
	short, _, _ := strings.Cut(host, ".")
	bases := []string{host}
	if short != host {
		bases = append(bases, short)
	}
	var domains []string
	for _, l := range strings.Split(resolv, "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && (f[0] == "search" || f[0] == "domain") {
			domains = append(domains, f[1:]...)
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n = strings.ToLower(strings.Trim(n, ".")); n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, b := range bases {
		add(b)
		for _, d := range domains {
			add(b + "." + d)
		}
	}
	return out
}

// outboundAddr is the IPv4 address this host sends from on its default
// route, as the kernel picks it: a UDP socket's connect sends nothing.
// Run outside the cage.
func outboundAddr() string {
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer c.Close()
	ip := c.LocalAddr().(*net.UDPAddr).IP.To4()
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	return ip.String()
}

// startSink starts the sink on the loopback, on free ports.
func (c *cage) startSink(bin string) (sinkPorts, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		p, err := freePorts()
		if err != nil {
			return p, err
		}
		ready := filepath.Join(c.dir, fmt.Sprintf("ready-%d", attempt))
		sinkArgs := []string{"-log", c.logPath, "-ready", ready,
			"-dns-listen", fmt.Sprintf("127.0.0.1:%d", p.dns),
			"-tcp-listen", fmt.Sprintf("127.0.0.1:%d", p.tcp),
			"-udp-listen", fmt.Sprintf("127.0.0.1:%d", p.udp)}
		if self := selfArg(); self != "" {
			sinkArgs = append(sinkArgs, "-dns-self", self)
		}
		cmd := exec.Command(bin, sinkArgs...)
		var stderr strings.Builder
		cmd.Stdout, cmd.Stderr = io.Discard, &stderr
		if err := cmd.Start(); err != nil {
			return p, fmt.Errorf("start the sink: %v", err)
		}
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(ready); err == nil {
				c.sink = cmd
				go func() { <-exited }()
				return p, nil
			}
			select {
			case err := <-exited:
				lastErr = fmt.Errorf("the sink exited: %v: %s", err, strings.TrimSpace(stderr.String()))
			default:
				continue
			}
			break
		}
		if lastErr == nil {
			_ = cmd.Process.Kill()
			<-exited
			lastErr = errors.New("the sink did not start in 10 s")
		}
	}
	return sinkPorts{}, lastErr
}

// freePorts picks three loopback ports, the first free for UDP and TCP.
func freePorts() (sinkPorts, error) {
	var p sinkPorts
	for p.dns == 0 {
		u, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			return p, err
		}
		port := u.LocalAddr().(*net.UDPAddr).Port
		t, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		u.Close()
		if err == nil {
			t.Close()
			p.dns = port
		}
	}
	t, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return p, err
	}
	p.tcp = t.Addr().(*net.TCPAddr).Port
	t.Close()
	u, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return p, err
	}
	p.udp = u.LocalAddr().(*net.UDPAddr).Port
	u.Close()
	return p, nil
}

// upstreamProxy is the first proxy URL of the caller's GOPROXY:
// proxy.golang.org's when it is unset, as for go itself, and "" when it
// names none (off, direct), which the relay then refuses.
func upstreamProxy(goproxy string) string {
	if strings.TrimSpace(goproxy) == "" {
		return "https://proxy.golang.org"
	}
	for _, f := range strings.FieldsFunc(goproxy, func(r rune) bool { return r == ',' || r == '|' }) {
		f = strings.TrimSpace(f)
		if strings.HasPrefix(f, "https://") || strings.HasPrefix(f, "http://") {
			return strings.TrimRight(f, "/")
		}
	}
	return ""
}

// startRelay serves the Go module proxy protocol on the loopback from the
// caller's GOPROXY, for the go command in the cage. It answers GET and
// HEAD of a module path and nothing else.
func (c *cage) startRelay() (string, error) {
	upstream := upstreamProxy(os.Getenv("GOPROXY"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 10 * time.Minute}
	c.relay = &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "gocage: the GOPROXY relay serves GET and HEAD only", http.StatusMethodNotAllowed)
			return
		}
		if upstream == "" {
			http.Error(w, "gocage: the caller's GOPROXY names no proxy", http.StatusNotFound)
			return
		}
		if !moduleRequest(r.URL) {
			http.Error(w, "gocage: not a module proxy request", http.StatusNotFound)
			return
		}
		c.fetched.Add(1)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.EscapedPath(), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "gocage: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "Last-Modified", "ETag"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})}
	go func() { _ = c.relay.Serve(ln) }()
	return "http://" + ln.Addr().String(), nil
}

// moduleRequest is whether u is a request of the module proxy protocol
// (go help goproxy): $module/@v/..., $module/@latest, or the checksum
// database's /sumdb/<host>/... through the proxy. No query, no fragment.
func moduleRequest(u *url.URL) bool {
	if u.RawQuery != "" || u.Fragment != "" || strings.Contains(u.Path, "..") {
		return false
	}
	p := u.Path
	return strings.Contains(p, "/@v/") || strings.HasSuffix(p, "/@latest") || strings.HasPrefix(p, "/sumdb/")
}

// block creates the cgroup and puts up the rules round it.
func (c *cage) block(p sinkPorts) error {
	var b strings.Builder
	cg := cgroupRoot + "/" + c.cgroup
	fmt.Fprintf(&b, "set -e\nmkdir -p %s\n", cg)
	nat := []string{
		fmt.Sprintf("-p udp --dport 53 -j REDIRECT --to-ports %d", p.dns),
		fmt.Sprintf("-p tcp --dport 53 -j REDIRECT --to-ports %d", p.dns),
	}
	filter := []string{}
	for _, r := range private {
		nat = append(nat, "-d "+r+" -j RETURN")
		filter = append(filter, "-d "+r+" -j RETURN")
	}
	// Multicast and broadcast stay on the local segment (Chrome's mDNS and
	// SSDP): dropped, not counted.
	nat = append(nat, "-d 224.0.0.0/4 -j RETURN", "-d 255.255.255.255/32 -j RETURN",
		fmt.Sprintf("-p tcp -j REDIRECT --to-ports %d", p.tcp),
		fmt.Sprintf("-p udp -j REDIRECT --to-ports %d", p.udp))
	filter = append(filter, "-d 224.0.0.0/4 -j DROP", "-d 255.255.255.255/32 -j DROP",
		"-p tcp -j REJECT --reject-with tcp-reset", "-j REJECT")
	filter6 := []string{"-d ::1/128 -j RETURN", "-d fc00::/7 -j RETURN", "-d ff00::/8 -j DROP",
		"-p tcp -j REJECT --reject-with tcp-reset", "-j REJECT"}
	add := func(tool, table string, rules []string) {
		fmt.Fprintf(&b, "%s -w 30 -t %s -N %s\n", tool, table, c.id)
		for _, r := range rules {
			fmt.Fprintf(&b, "%s -w 30 -t %s -A %s %s\n", tool, table, c.id, r)
		}
		fmt.Fprintf(&b, "%s -w 30 -t %s -I OUTPUT 1 -m cgroup --path %s -j %s\n", tool, table, c.cgroup, c.id)
	}
	add("iptables", "nat", nat)
	add("iptables", "filter", filter)
	add("ip6tables", "filter", filter6)
	// The conntrack zone of the cage's DNS (#3234; zoneRules).
	raw, sinkSide := zoneRules(ctZone(os.Getpid()), p)
	add("iptables", "raw", raw)
	fmt.Fprintf(&b, "iptables -w 30 -t raw -N %s\n", c.id+sinkSuffix)
	for _, r := range sinkSide {
		fmt.Fprintf(&b, "iptables -w 30 -t raw -A %s %s\n", c.id+sinkSuffix, r)
	}
	fmt.Fprintf(&b, "iptables -w 30 -t raw -I OUTPUT 1 -s 127.0.0.1/32 -j %s\n", c.id+sinkSuffix)
	c.rules = true
	if err := privileged(b.String()); err != nil {
		return fmt.Errorf("put up the block (iptables -m cgroup, cgroup v2): %v", err)
	}
	return nil
}

// sinkSuffix names the raw table chain that puts the sink's answers in the
// cage's conntrack zone: CBGC-<pid>-S.
const sinkSuffix = "-S"

// ctZone is the conntrack zone of the cage of process pid: never 0, the
// host's.
func ctZone(pid int) int { return 1 + pid%65534 }

// zoneRules are the raw table's rules that keep the cage's DNS out of the
// host's conntrack zone (#3234): raw, for the cage's chain (jumped to from
// OUTPUT for the cgroup's sockets), puts every query, which the nat table
// sends to the sink whatever its server, in zone; sinkSide, for the chain
// jumped to from OUTPUT for packets from 127.0.0.1, puts the sink's answers
// from its DNS port there too, so they meet the query's entry and are
// un-NATed.
//
// Without a zone, a query the nat table redirected stays in the conntrack
// table after its socket closes (30 s for UDP), and the nat table is
// consulted only for a connection's first packet: a process outside the
// cage that sent from the same source port to the same server (the host's
// own resolver, 127.0.0.53:53, from 127.0.0.1, as every process on the
// runner asks it) met the cage's entry and went to the sink as if the cage
// had asked (TestCageKeepsAHostSocketOut). Main run 50400369367, storage
// 4/13: hosted-compute-request-orchestrator-prod-eus-01.githubapp.com, a
// name of the runner's own provisioner (the Hosted Compute Agent, by the
// job's log), type 1 alone where every lookup the cage made was asked as
// 1 and 28, counted as compat.test's.
//
// DNS alone: it is the one destination the cage and the host share. The
// cage's other attempts go to the address a name resolved to, the sink's
// 198.18.0.1, or one off the machine that is already an escape; the sink
// reads their original destination with SO_ORIGINAL_DST, which looks in
// the host's zone only; and its traffic to the loopback and the private
// ranges stays in the host's zone, where Docker's DNAT of a published port,
// and its answer, are tracked.
func zoneRules(zone int, p sinkPorts) (raw, sinkSide []string) {
	ct := fmt.Sprintf("-j CT --zone %d", zone)
	raw = []string{"-p udp --dport 53 " + ct, "-p tcp --dport 53 " + ct}
	sinkSide = []string{fmt.Sprintf("-p udp --sport %d %s", p.dns, ct), fmt.Sprintf("-p tcp --sport %d %s", p.dns, ct)}
	return raw, sinkSide
}

// refused is the filter table's count of what it refused, the packets the
// nat table did not hand to the sink, as escapes.
func (c *cage) refused() []string {
	var out []string
	for _, tool := range []string{"iptables", "ip6tables"} {
		raw, err := privilegedOutput(fmt.Sprintf("%s -w 30 -t filter -L %s -v -x -n\n", tool, c.id))
		if err != nil {
			out = append(out, fmt.Sprintf("%s: the filter table's count could not be read: %v", tool, err))
			continue
		}
		if n := rejectedPackets(raw); n > 0 {
			out = append(out, fmt.Sprintf("%s: %d packets refused by the filter table (no sink line: ICMP, another protocol, or IPv6)", tool, n))
		}
	}
	return out
}

// rejectedPackets sums the packet counts of the REJECT rules in an
// `iptables -L <chain> -v -x -n` listing.
func rejectedPackets(listing string) int {
	n := 0
	sc := bufio.NewScanner(strings.NewReader(listing))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 || f[2] != "REJECT" {
			continue
		}
		if k, err := strconv.Atoi(f[0]); err == nil {
			n += k
		}
	}
	return n
}

// teardown takes the rules down, stops the sink and the relay, and removes
// the cgroup if nothing is left in it. A process the command left running
// (an instance a test restarted) stays where it is, unblocked once the
// rules are gone, and the cgroup with it.
func (c *cage) teardown() {
	if c.rules {
		var b strings.Builder
		for _, t := range [][2]string{{"iptables", "nat"}, {"iptables", "filter"}, {"ip6tables", "filter"}, {"iptables", "raw"}} {
			fmt.Fprintf(&b, "%s -w 30 -t %s -D OUTPUT -m cgroup --path %s -j %s 2>/dev/null || true\n", t[0], t[1], c.cgroup, c.id)
			fmt.Fprintf(&b, "%s -w 30 -t %s -F %s 2>/dev/null || true\n", t[0], t[1], c.id)
			fmt.Fprintf(&b, "%s -w 30 -t %s -X %s 2>/dev/null || true\n", t[0], t[1], c.id)
		}
		s := c.id + sinkSuffix
		fmt.Fprintf(&b, "iptables -w 30 -t raw -D OUTPUT -s 127.0.0.1/32 -j %s 2>/dev/null || true\n", s)
		fmt.Fprintf(&b, "iptables -w 30 -t raw -F %s 2>/dev/null || true\niptables -w 30 -t raw -X %s 2>/dev/null || true\n", s, s)
		fmt.Fprintf(&b, "rmdir %s/%s 2>/dev/null || true\n", cgroupRoot, c.cgroup)
		if err := privileged(b.String()); err != nil {
			fmt.Fprintf(os.Stderr, "gocage: take the block down: %v\n", err)
		}
		if raw, err := os.ReadFile(filepath.Join(cgroupRoot, c.cgroup, "cgroup.procs")); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			logf("left running from the command, now outside any block: pids %s", strings.Join(strings.Fields(string(raw)), " "))
		}
	}
	if c.sink != nil && c.sink.Process != nil {
		_ = c.sink.Process.Kill()
	}
	if c.relay != nil {
		_ = c.relay.Close()
	}
	c.docker.close()
	if c.dir != "" {
		_ = os.RemoveAll(c.dir)
	}
}

// removeStale takes down the chains and cgroups a killed cage left, whose
// process is gone, and only those.
func removeStale() {
	chains := func(tool, table string) []string {
		out, err := privilegedOutput(fmt.Sprintf("%s -w 30 -t %s -S\n", tool, table))
		if err != nil {
			return nil
		}
		var ids []string
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) == 2 && f[0] == "-N" && strings.HasPrefix(f[1], chainPrefix) {
				ids = append(ids, f[1])
			}
		}
		return ids
	}
	var b strings.Builder
	for _, t := range [][2]string{{"iptables", "nat"}, {"iptables", "filter"}, {"ip6tables", "filter"}, {"iptables", "raw"}} {
		for _, id := range chains(t[0], t[1]) {
			pid, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(id, chainPrefix), sinkSuffix))
			if err != nil || pid <= 0 || syscall.Kill(pid, 0) != syscall.ESRCH {
				continue
			}
			if strings.HasSuffix(id, sinkSuffix) {
				fmt.Fprintf(&b, "%s -w 30 -t %s -D OUTPUT -s 127.0.0.1/32 -j %s 2>/dev/null || true\n", t[0], t[1], id)
			} else {
				fmt.Fprintf(&b, "%s -w 30 -t %s -D OUTPUT -m cgroup --path %s/%d -j %s 2>/dev/null || true\n", t[0], t[1], cgroupBase, pid, id)
			}
			fmt.Fprintf(&b, "%s -w 30 -t %s -F %s 2>/dev/null || true\n%s -w 30 -t %s -X %s 2>/dev/null || true\n", t[0], t[1], id, t[0], t[1], id)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(cgroupRoot, cgroupBase)); err == nil {
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || !e.IsDir() || syscall.Kill(pid, 0) != syscall.ESRCH {
				continue
			}
			fmt.Fprintf(&b, "rmdir %s/%s/%d 2>/dev/null || true\n", cgroupRoot, cgroupBase, pid)
		}
	}
	if b.Len() > 0 {
		_ = privileged(b.String())
	}
}

// privileged runs a shell script as root: directly when this process is,
// else through sudo -n. The scripts are this file's, with numbers and
// names it made; nothing of the caller's is interpolated.
func privileged(script string) error {
	_, err := privilegedOutput(script)
	return err
}

func privilegedOutput(script string) (string, error) {
	var cmd *exec.Cmd
	if os.Geteuid() == 0 {
		cmd = exec.Command("sh", "-s")
	} else {
		cmd = exec.Command("sudo", "-n", "sh", "-s")
	}
	cmd.Stdin = strings.NewReader(script)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "gocage: %s %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func since(t time.Time) time.Duration { return time.Since(t).Round(100 * time.Millisecond) }
