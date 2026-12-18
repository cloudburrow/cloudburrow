package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeForward is a dial that fails each node's first fails[node] probes.
type fakeForward struct {
	mu    sync.Mutex
	fails map[string]int
	calls map[string]int
}

func (f *fakeForward) dial(_ context.Context, node, ip string, port int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ip != "10.96.0.9" || port != dmsTunnelPort {
		return fmt.Errorf("dialled %s:%d", ip, port)
	}
	f.calls[node]++
	if f.calls[node] <= f.fails[node] {
		return errors.New("exit status 124")
	}
	return nil
}

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// TestTunnelForwardedWaitsForEveryNode (#3155): a node whose probes time
// out while its kube-proxy has not written the Service's rules is probed
// again, with a new connection each time, until it connects; a node that
// connected is not probed again; and the wait is logged.
func TestTunnelForwardedWaitsForEveryNode(t *testing.T) {
	f := &fakeForward{fails: map[string]int{"n1": 3, "n2": 1}, calls: map[string]int{}}
	var l logLines
	if err := waitForwarded(context.Background(), []string{"n1", "n2", "n3"}, "10.96.0.9", dmsTunnelPort, f.dial, 10*time.Second, l.logf); err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"n1": 4, "n2": 2, "n3": 1}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("probes per node = %v, want %v", f.calls, want)
	}
	if len(l.lines) != 1 || !strings.Contains(l.lines[0], "10.96.0.9:5000 is forwarded on every node") || !strings.Contains(l.lines[0], "4 probe(s) failed first") ||
		!strings.Contains(l.lines[0], "node n1: exit status 124") {
		t.Errorf("logged %q, want one line saying how long the wait was and its last failure", l.lines)
	}
}

// TestTunnelForwardedAtOnceLogsNothing: a Service every node forwards at
// the first probe is one round, and nothing is logged.
func TestTunnelForwardedAtOnceLogsNothing(t *testing.T) {
	f := &fakeForward{fails: map[string]int{}, calls: map[string]int{}}
	var l logLines
	if err := waitForwarded(context.Background(), []string{"n1"}, "10.96.0.9", dmsTunnelPort, f.dial, time.Second, l.logf); err != nil {
		t.Fatal(err)
	}
	if f.calls["n1"] != 1 || len(l.lines) != 0 {
		t.Errorf("%d probes, logged %q; want 1 probe and nothing logged", f.calls["n1"], l.lines)
	}
}

// TestTunnelForwardedIsBounded: a Service a node never forwards is an
// error once the bound runs out, naming the node and its last failure.
func TestTunnelForwardedIsBounded(t *testing.T) {
	f := &fakeForward{fails: map[string]int{"n2": 1 << 30}, calls: map[string]int{}}
	var l logLines
	start := time.Now()
	err := waitForwarded(context.Background(), []string{"n1", "n2"}, "10.96.0.9", dmsTunnelPort, f.dial, 1200*time.Millisecond, l.logf)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s past a 1.2 s bound", took)
	}
	if err == nil || !strings.Contains(err.Error(), "not forwarded on n2 after 1.2s") || !strings.Contains(err.Error(), "node n2: exit status 124") {
		t.Fatalf("err = %v, want the bound's error naming n2 and its last failure", err)
	}
	if f.calls["n1"] != 1 || f.calls["n2"] < 3 {
		t.Errorf("probes per node = %v, want n1 once and n2 each round", f.calls)
	}
}

// TestTunnelForwardedStopsWithTheContext: a cancelled request ends the
// wait at once.
func TestTunnelForwardedStopsWithTheContext(t *testing.T) {
	f := &fakeForward{fails: map[string]int{"n1": 1 << 30}, calls: map[string]int{}}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := waitForwarded(ctx, []string{"n1"}, "10.96.0.9", dmsTunnelPort, f.dial, time.Minute, (&logLines{}).logf)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's", err)
	}
	if err := waitForwarded(context.Background(), nil, "10.96.0.9", dmsTunnelPort, f.dial, time.Minute, (&logLines{}).logf); err == nil {
		t.Error("no node: want an error")
	}
}

// TestTunnelForwardedProbesFromTheInstancesNodes: the nodes are the
// instance's kind cluster's containers, and a probe is one connection
// from the node's own network namespace, bounded by timeout.
func TestTunnelForwardedProbesFromTheInstancesNodes(t *testing.T) {
	var mu sync.Mutex
	var got [][]string
	run := func(_ context.Context, name string, args ...string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "ps" {
			return "cloudburrow-x-control-plane\ncloudburrow-x-worker\n", nil
		}
		return "", nil
	}
	nodes, err := dmsTunnelNodes(context.Background(), run, "cloudburrow-x")
	if err != nil || !reflect.DeepEqual(nodes, []string{"cloudburrow-x-control-plane", "cloudburrow-x-worker"}) {
		t.Fatalf("nodes = %v, %v", nodes, err)
	}
	if err := dmsNodeDialer(run)(context.Background(), "cloudburrow-x-worker", "10.96.0.9", 5000); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"docker", "ps", "--filter", "label=io.x-k8s.kind.cluster=cloudburrow-x", "--format", "{{.Names}}"},
		{"docker", "exec", "cloudburrow-x-worker", "timeout", "2", "bash", "-c", dmsForwardScript, "10.96.0.9", "5000"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	none := func(context.Context, string, ...string) (string, error) { return "\n", nil }
	if _, err := dmsTunnelNodes(context.Background(), none, "cloudburrow-x"); err == nil {
		t.Error("no running node: want an error")
	}
}

// TestTunnelForwardedScriptConnects: the probe's script, run by bash,
// succeeds against a listening port and fails against a closed one.
func TestTunnelForwardedScriptConnects(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	probe := func() error {
		return exec.Command(bash, "-c", dmsForwardScript, "127.0.0.1", strconv.Itoa(port)).Run()
	}
	if err := probe(); err != nil {
		t.Errorf("a listening port: %v", err)
	}
	_ = l.Close()
	if err := probe(); err == nil {
		t.Error("a closed port: the probe succeeded")
	}
}
