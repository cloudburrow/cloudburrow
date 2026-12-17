package netfwd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A fake kubectl (#526): the test binary re-executes itself as kubectl,
// reading its world from a directory the test edits:
//
//   - pods.json is what `get pods` answers;
//   - pod-<name> exists while `get pod <name>` finds it, with the content
//     "deleting" for a pod with a deletionTimestamp;
//   - refuse-<name> makes a port-forward to that pod report a failed stream
//     on its first connection, as kubectl does for a pod that is not
//     listening or is gone;
//   - unreadable-<name> makes `get pod <name>` fail as an API server under
//     load does, with an error that is not NotFound;
//   - launches.log records each port-forward's resource, one per line.
//
// `port-forward` listens on the requested host port and holds every
// connection open, which is what a healthy tunnel looks like from outside.
const fakeEnv = "NETFWD_FAKE_KUBECTL"

func TestMain(m *testing.M) {
	if addr := os.Getenv(listenEnv); addr != "" {
		os.Exit(childListen(addr))
	}
	if dir := os.Getenv(fakeEnv); dir != "" {
		os.Exit(fakeKubectl(dir, os.Args[1:]))
	}
	// The tests fake kubectl on PATH; direct_test.go tests the in-process
	// tunnel on its own.
	directForward = false
	os.Exit(m.Run())
}

func fakeKubectl(dir string, args []string) int {
	var rest []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--kubeconfig", "-n", "--address":
			i++
		default:
			rest = append(rest, args[i])
		}
	}
	if len(rest) == 0 {
		return 2
	}
	switch rest[0] {
	case "get":
		switch {
		case rest[1] == "svc":
			fmt.Printf(`{"spec":{"selector":{"app":%q},"ports":[{"port":1,"targetPort":1}]}}`, rest[2])
			return 0
		case rest[1] == "pods":
			b, err := os.ReadFile(filepath.Join(dir, "pods.json"))
			if err != nil {
				return 1
			}
			os.Stdout.Write(b)
			return 0
		case rest[1] == "pod":
			if _, err := os.Stat(filepath.Join(dir, "unreadable-"+rest[2])); err == nil {
				fmt.Fprintln(os.Stderr, "Error from server (InternalError): an error on the server has prevented the request from succeeding")
				return 1
			}
			b, err := os.ReadFile(filepath.Join(dir, "pod-"+rest[2]))
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error from server (NotFound): pods %q not found\n", rest[2])
				return 1
			}
			gen := "1"
			if g, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "containers-"); ok {
				gen = g // "containers-2": the pod's containers were recreated
			}
			if front, emulator, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(string(b)), "two:"), ","); ok {
				// "two:<front>,<emulator>": a pod of two containers, each
				// of its own generation.
				fmt.Printf(`{"metadata":{"name":%q},"status":{"containerStatuses":[{"name":"front","containerID":"containerd://f-%s"},{"name":"emulator","containerID":"containerd://e-%s"}]}}`,
					rest[2], front, emulator)
				return 0
			}
			if strings.TrimSpace(string(b)) == "deleting" {
				fmt.Printf(`{"metadata":{"name":%q,"deletionTimestamp":"2026-01-01T00:00:00Z"}}`, rest[2])
			} else {
				fmt.Printf(`{"metadata":{"name":%q},"status":{"containerStatuses":[{"name":"main","containerID":"containerd://%s-%s"}]}}`, rest[2], rest[2], gen)
			}
			return 0
		}
	case "port-forward":
		resource, spec := rest[1], rest[2]
		f, _ := os.OpenFile(filepath.Join(dir, "launches.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fmt.Fprintln(f, resource)
		f.Close()
		port, _, _ := strings.Cut(spec, ":")
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			// kubectl's own words (client-go's portforward.go), which
			// launch reads to pick another port: a fake that said
			// "unable to listen: ..." failed Start on a port another
			// process had taken, where kubectl's words are retried on a
			// new one (main CI run 49362052346).
			fmt.Fprintf(os.Stderr, "Unable to listen on port %s: Listeners failed to create with the following errors: [unable to create listener: Error %v]\n", port, err)
			fmt.Fprintf(os.Stderr, "error: unable to listen on any of the requested ports: [{%s 1}]\n", port)
			return 1
		}
		fmt.Fprintf(os.Stderr, "Forwarding from 127.0.0.1:%s -> 1\n", port)
		_, refuse := os.Stat(filepath.Join(dir, "refuse-"+strings.TrimPrefix(resource, "pod/")))
		for {
			c, err := ln.Accept()
			if err != nil {
				return 0
			}
			fmt.Fprintf(os.Stderr, "Handling connection for %s\n", port)
			if refuse == nil {
				fmt.Fprintf(os.Stderr, "E0000 portforward.go:522] \"Unhandled Error\" err=\"an error occurred forwarding %s -> 1: error forwarding port 1 to pod abc, uid : connect: connection refused\"\n", port)
				c.Close()
				continue
			}
			go func() { <-time.After(time.Hour); c.Close() }()
		}
	}
	return 2
}

// fakeWorld puts the fake kubectl first on PATH and returns its directory.
func fakeWorld(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(bin, "kubectl")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeEnv, dir)
	return dir
}

// worldWrite changes one of the fake kubectl's files at once, as the API
// server answers either the old object or the new one, never neither:
// os.WriteFile truncates before it writes, and the fake reading between the
// two saw an empty pod-<name>, a pod of one "main" container. The supervisor
// then saw every container replaced and re-established the tunnel, so it
// never saw the in-place restart (#2991, main run 49527542965).
func worldWrite(name string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(name), ".world-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), perm)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), name)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

type fakePod struct {
	name  string
	ready bool
}

func podsJSON(t *testing.T, dir string, pods ...fakePod) {
	t.Helper()
	items := make([]map[string]any, 0, len(pods))
	for i, p := range pods {
		status := "False"
		if p.ready {
			status = "True"
		}
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": p.name, "creationTimestamp": time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC)},
			"spec":     map[string]any{"containers": []any{}},
			"status":   map[string]any{"conditions": []map[string]any{{"type": "Ready", "status": status}}},
		})
		if err := worldWrite(filepath.Join(dir, "pod-"+p.name), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	if err := worldWrite(filepath.Join(dir, "pods.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func launches(t *testing.T, dir string) []string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "launches.log"))
	return strings.Fields(string(b))
}

// newFakeForwarder returns the forwarder and a reader of what it logged.
func newFakeForwarder(t *testing.T, dir string) (*Forwarder, func() string) {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	f := New(Target{Name: "spanner", Namespace: "cb", ServicePort: 1}, filepath.Join(dir, "kubeconfig"), "127.0.0.1")
	f.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { _ = f.Stop(context.Background()) })
	return f, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(lines, "\n")
	}
}

func waitFor(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("not within %s: %s", within, what)
}

// A tunnel whose pod is deleted while idle is replaced by the supervisor,
// bound to the new Ready pod, without any client tripping over it: kubectl
// itself keeps running after its pod is gone (#526, measured).
func TestATunnelWhosePodIsGoneIsReplacedWithoutAClient(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	f, logged := newFakeForwarder(t, dir)
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })

	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := launches(t, dir); len(got) != 1 || got[0] != "pod/spanner-a" {
		t.Fatalf("first launch bound %v, want pod/spanner-a", got)
	}

	// The pod is deleted and a new one comes up Ready; nobody connects.
	if err := os.Remove(filepath.Join(dir, "pod-spanner-a")); err != nil {
		t.Fatal(err)
	}
	podsJSON(t, dir, fakePod{"spanner-b", true})
	waitFor(t, 30*time.Second, "the tunnel re-established to pod/spanner-b", func() bool {
		got := launches(t, dir)
		return f.Restarts() == 1 && len(got) == 2 && got[1] == "pod/spanner-b"
	})
	if !f.Running() {
		t.Error("the re-established tunnel reports not running")
	}
	// The line is logged after the new kubectl is launched, so the launch
	// above can be seen first; checking the log once then failed on a slow
	// runner with "gone; re-establishing" logged and the next line not yet.
	waitFor(t, 30*time.Second, "the log to say what happened", func() bool {
		joined := logged()
		return strings.Contains(joined, "pod/spanner-a is gone") && strings.Contains(joined, "re-established to pod/spanner-b")
	})
}

// After a restart the tunnel binds only a Ready pod, never the Service:
// while the new pod is not Ready it waits, and a terminating pod is skipped.
func TestRelaunchWaitsForAReadyPodInsteadOfTheService(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	f, _ := newFakeForwarder(t, dir)
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The old pod is terminating and the new one is not Ready yet.
	podsJSON(t, dir, fakePod{"spanner-a", true}, fakePod{"spanner-b", false})
	if err := worldWrite(filepath.Join(dir, "pod-spanner-a"), []byte("deleting"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "pods.json"))
	s := strings.Replace(string(b), `"name":"spanner-a"`, `"name":"spanner-a","deletionTimestamp":"2026-01-01T00:00:00Z"`, 1)
	_ = worldWrite(filepath.Join(dir, "pods.json"), []byte(s), 0o644)

	waitFor(t, 30*time.Second, "the supervisor noticed the terminating pod", func() bool { return !f.Running() })
	time.Sleep(1200 * time.Millisecond) // several retry rounds with nothing Ready
	for _, l := range launches(t, dir)[1:] {
		t.Errorf("launched %s while no pod was Ready; a relaunch must wait, never fall back to the Service", l)
	}

	podsJSON(t, dir, fakePod{"spanner-b", true})
	waitFor(t, 30*time.Second, "the tunnel re-established to pod/spanner-b", func() bool {
		got := launches(t, dir)
		return len(got) == 2 && got[1] == "pod/spanner-b" && f.Running()
	})
}

// A launch whose stream fails is not a tunnel: kubectl accepting a
// connection it cannot carry is retried until the pod answers.
func TestALaunchWhoseStreamFailsIsRetried(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	f, logged := newFakeForwarder(t, dir)
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The pod restarts into one that is Ready but refuses its port.
	if err := worldWrite(filepath.Join(dir, "refuse-spanner-b"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "pod-spanner-a"))
	podsJSON(t, dir, fakePod{"spanner-b", true})
	waitFor(t, 30*time.Second, "a launch to pod/spanner-b was refused and logged", func() bool {
		return strings.Contains(logged(), "accepts but does not carry")
	})
	if f.Running() {
		t.Error("a tunnel whose stream fails reports running")
	}

	// The pod starts listening; the next retry carries.
	_ = os.Remove(filepath.Join(dir, "refuse-spanner-b"))
	waitFor(t, 30*time.Second, "the tunnel carried after the pod started listening", func() bool {
		return f.Running() && f.Restarts() == 1
	})
	if n := len(launches(t, dir)); n < 3 {
		t.Errorf("%d launches, want the first, a refused one and a carrying one", n)
	}
}

// Start waits for a Ready pod rather than binding the Service at once, so
// the tunnel can be watched from the start.
func TestStartWaitsBrieflyForAReadyPod(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", false})
	f, logged := newFakeForwarder(t, dir)
	old := startPodWait
	startPodWait = 3 * time.Second
	t.Cleanup(func() { startPodWait = old })
	go func() {
		time.Sleep(700 * time.Millisecond)
		podsJSON(t, dir, fakePod{"spanner-a", true})
	}()
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := launches(t, dir); len(got) != 1 || got[0] != "pod/spanner-a" {
		t.Errorf("Start launched %v; want one launch, to pod/spanner-a once it was Ready", got)
	}
	if !strings.Contains(logged(), "bound to pod/spanner-a") {
		t.Errorf("the start was not logged:\n%s", logged())
	}
}

// With no pod Ready in time, Start binds the Service and says so.
func TestStartFallsBackToTheServiceAndSaysSo(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", false})
	f, logged := newFakeForwarder(t, dir)
	old := startPodWait
	startPodWait = 600 * time.Millisecond
	t.Cleanup(func() { startPodWait = old })
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := launches(t, dir); len(got) != 1 || got[0] != "svc/spanner" {
		t.Errorf("Start launched %v; want svc/spanner after the wait", got)
	}
	if !strings.Contains(logged(), "bound to the Service") {
		t.Errorf("the fallback was not logged:\n%s", logged())
	}
}

// A first launch that binds a Ready pod and does not carry used to fail
// Start, and so `up`, at once: after stop and up a pod keeps its name and
// its Ready condition for a moment while its sandbox is recreated (#572).
// Start now retries within its pod wait, as it does when no pod is Ready.
func TestStartRetriesALaunchThatDoesNotCarry(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	if err := worldWrite(filepath.Join(dir, "refuse-spanner-a"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f, logged := newFakeForwarder(t, dir)
	old := startPodWait
	startPodWait = 20 * time.Second // one launch is seconds under -race
	t.Cleanup(func() { startPodWait = old })
	// The pod starts listening once the first launch has been refused: the
	// fake reads the refusal when it starts, so lifting it earlier would
	// let the first launch carry.
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(logged(), "retrying") {
			time.Sleep(50 * time.Millisecond)
		}
		_ = os.Remove(filepath.Join(dir, "refuse-spanner-a"))
	}()
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start failed on a launch that did not carry at first: %v", err)
	}
	if n := len(launches(t, dir)); n < 2 {
		t.Errorf("%d launches, want a refused one and a carrying one", n)
	}
	if !strings.Contains(logged(), "does not carry") || !strings.Contains(logged(), "retrying") {
		t.Errorf("the retry was not logged:\n%s", logged())
	}
	if !strings.Contains(logged(), "bound to pod/spanner-a") {
		t.Errorf("the start was not logged:\n%s", logged())
	}
}

// A launch that never carries within the pod wait still fails Start, with
// the reason: Start does not wait forever, and it does not fall back to the
// Service for a pod that answers nothing.
func TestStartGivesUpOnALaunchThatNeverCarries(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	if err := worldWrite(filepath.Join(dir, "refuse-spanner-a"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := newFakeForwarder(t, dir)
	old := startPodWait
	startPodWait = 5 * time.Second // room for more than one launch under -race
	t.Cleanup(func() { startPodWait = old })
	err := f.Start(context.Background())
	if !errors.Is(err, ErrForwardFailed) {
		t.Fatalf("Start = %v, want ErrForwardFailed after the pod wait", err)
	}
	if n := len(launches(t, dir)); n < 2 {
		t.Errorf("%d launches, want more than one attempt within the wait", n)
	}
}

// the old stream hangs rather than fails, so identity is the only signal.
func TestATunnelWhosePodRestartedItsContainersIsReplaced(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	f, logged := newFakeForwarder(t, dir)
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := worldWrite(filepath.Join(dir, "pod-spanner-a"), []byte("containers-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Generous: under -race the fake kubectl is the instrumented test binary
	// re-executing itself, and a relaunch makes several such calls.
	waitFor(t, 20*time.Second, "the tunnel re-established to the restarted pod", func() bool {
		return f.Restarts() == 1 && f.Running() && len(launches(t, dir)) == 2
	})
	if !strings.Contains(logged(), "restarted its containers") {
		t.Errorf("the log does not say why:\n%s", logged())
	}
	time.Sleep(1500 * time.Millisecond)
	if f.Restarts() != 1 {
		t.Errorf("restarts = %d after the re-establishment; the new identity must be the baseline", f.Restarts())
	}
}

// TestATunnelIsKeptWhenOneContainerRestartsInPlace (#1136): when one of a
// pod's containers restarts and another keeps running, the sandbox and its
// network are the same, so the tunnel is kept, and a connection made
// through it since is not ended; when every container is new, it is
// replaced (#566).
func TestATunnelIsKeptWhenOneContainerRestartsInPlace(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	write := func(s string) {
		if err := worldWrite(filepath.Join(dir, "pod-spanner-a"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("two:1,1")
	f, logged := newFakeForwarder(t, dir)
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", f.HostAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	write("two:2,1") // the front restarted alone
	waitFor(t, 20*time.Second, "the in-place restart noticed", func() bool {
		return strings.Contains(logged(), "in place; the tunnel is kept")
	})
	time.Sleep(1500 * time.Millisecond)
	if f.Restarts() != 0 || len(launches(t, dir)) != 1 {
		t.Fatalf("restarts = %d, launches %v; the tunnel must be kept", f.Restarts(), launches(t, dir))
	}
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); err == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection made before ended: %v", err)
	}
	write("two:3,2") // every container new: a new sandbox
	waitFor(t, 20*time.Second, "the tunnel re-established to the new sandbox", func() bool {
		return f.Restarts() == 1 && f.Running() && len(launches(t, dir)) == 2
	})
	if !strings.Contains(logged(), "restarted its containers; re-establishing") {
		t.Errorf("the log does not say why:\n%s", logged())
	}
}

// A launch that could not read its pod's containers (#2991) takes the
// supervisor's first read since as the baseline: before, a tunnel without
// one never noticed a container restart for as long as it ran.
func TestATunnelLaunchedWithoutItsContainersStillNoticesARestart(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	write := func(s string) {
		if err := worldWrite(filepath.Join(dir, "pod-spanner-a"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("two:1,1")
	unreadable := filepath.Join(dir, "unreadable-spanner-a")
	if err := worldWrite(unreadable, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f, logged := newFakeForwarder(t, dir)
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	launched := f.containers
	f.mu.Unlock()
	if launched != "" {
		t.Fatalf("the launch read containers %q through an unreadable pod", launched)
	}
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "the supervisor read the pod's containers", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.containers == "emulator=containerd://e-1,front=containerd://f-1"
	})
	write("two:2,1") // the front restarted alone
	waitFor(t, 20*time.Second, "the in-place restart noticed", func() bool {
		return strings.Contains(logged(), "in place; the tunnel is kept")
	})
	write("two:3,2") // every container new: a new sandbox
	waitFor(t, 20*time.Second, "the tunnel re-established to the new sandbox", func() bool {
		return f.Restarts() == 1 && f.Running() && len(launches(t, dir)) == 2
	})
}

// Another process may take the kubectl port between New choosing it and the
// launch binding it: Go tests in other packages, Docker and kind all bind
// ephemeral ports. Start then picks another port and goes on, as real
// kubectl's "unable to listen on" tells it to (main CI run 49362052346:
// TestStartWaitsBrieflyForAReadyPod failed Start on "bind: address already
// in use").
func TestStartRepicksAKubectlPortAnotherProcessTook(t *testing.T) {
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	f, logged := newFakeForwarder(t, dir)
	old := startPodWait
	startPodWait = 20 * time.Second // one launch is seconds under -race
	t.Cleanup(func() { startPodWait = old })
	f.mu.Lock()
	taken := f.kubePort
	f.mu.Unlock()
	other, err := net.Listen("tcp", net.JoinHostPort(kubeBind, strconv.Itoa(taken)))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start failed on a kubectl port another process held: %v", err)
	}
	f.mu.Lock()
	now := f.kubePort
	f.mu.Unlock()
	if now == taken {
		t.Errorf("kubectl still listens on %d, the port another process holds", taken)
	}
	if !strings.Contains(logged(), fmt.Sprintf("kubectl could not listen on %d", taken)) {
		t.Errorf("the new port was not logged:\n%s", logged())
	}
}
