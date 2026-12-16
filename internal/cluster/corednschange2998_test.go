package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// coreDNSRestartCall is the kubectl call that restarts CoreDNS
// (restartCoreDNS): a new mark on its pod template.
const coreDNSRestartCall = `patch deployment coredns --type merge -p {"spec":{"template":{"metadata":{"annotations":{"` + coreDNSRestartAnnotation + `":"`

// coreDNSCluster is a fake cluster's CoreDNS as kubectl sees it: the
// Corefile of its ConfigMap, its Deployment's pod template marks, and the
// Corefile its running pods loaded. A template change starts a rollout,
// which is done once rollout status has been asked for it; a template
// change while one is under way is an overlapping restart. kubectl
// rollout restart is modelled as kubectl does it: its mark is the time to
// the second, and the same mark twice is refused with kubectl's error.
type coreDNSCluster struct {
	mu        sync.Mutex
	corefile  string
	pods      string // the Corefile the running pods loaded
	template  map[string]string
	rolling   bool
	restarts  int
	overlaps  int
	refusals  int
	marks     []string
	readDelay time.Duration
}

func newCoreDNSCluster(corefile string) *coreDNSCluster {
	return &coreDNSCluster{corefile: corefile, pods: corefile, template: map[string]string{}, readDelay: 2 * time.Millisecond}
}

func (c *coreDNSCluster) Run(_ context.Context, name string, args ...string) (string, error) {
	if name != "kubectl" || len(args) < 5 || args[0] != "--kubeconfig" || args[2] != "-n" || args[3] != "kube-system" {
		return "", fmt.Errorf("unexpected call %s %v", name, args)
	}
	cmd := strings.Join(args[4:], " ")
	switch {
	case strings.HasPrefix(cmd, "get configmap coredns -o json"):
		c.mu.Lock()
		cur := c.corefile
		c.mu.Unlock()
		// The time a real read takes: another writer can run meanwhile.
		time.Sleep(c.readDelay)
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": cur}})
		return string(b), nil
	case strings.HasPrefix(cmd, "patch configmap coredns --type merge -p "):
		var p struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal([]byte(args[len(args)-1]), &p); err != nil {
			return "", err
		}
		c.mu.Lock()
		c.corefile = p.Data["Corefile"]
		c.mu.Unlock()
		return "", nil
	case strings.HasPrefix(cmd, "annotate pods -l k8s-app=kube-dns"):
		return "", nil
	case strings.HasPrefix(cmd, "patch deployment coredns --type merge -p "):
		var p struct {
			Spec struct {
				Template struct {
					Metadata struct {
						Annotations map[string]string `json:"annotations"`
					} `json:"metadata"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := json.Unmarshal([]byte(args[len(args)-1]), &p); err != nil {
			return "", err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		changed := false
		for k, v := range p.Spec.Template.Metadata.Annotations {
			if c.template[k] != v {
				c.template[k], changed = v, true
			}
			if k == coreDNSRestartAnnotation {
				c.marks = append(c.marks, v)
			}
		}
		if changed {
			c.restartLocked()
		}
		return "", nil
	case cmd == "rollout restart deployment coredns":
		c.mu.Lock()
		defer c.mu.Unlock()
		at := time.Now().UTC().Format(time.RFC3339)
		if c.template["kubectl.kubernetes.io/restartedAt"] == at {
			c.refusals++
			return "", errors.New("kubectl: exit status 1: error: failed to create patch for coredns: if restart has already been triggered within the past second, please wait before attempting to trigger another")
		}
		c.template["kubectl.kubernetes.io/restartedAt"] = at
		c.restartLocked()
		return "", nil
	case strings.HasPrefix(cmd, "rollout status deployment coredns"):
		// The new pods come up with the ConfigMap's Corefile of now.
		time.Sleep(time.Millisecond)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.rolling {
			c.pods = c.corefile
			c.rolling = false
		}
		return "", nil
	}
	return "", fmt.Errorf("unexpected kubectl %s", cmd)
}

func (c *coreDNSCluster) restartLocked() {
	if c.rolling {
		c.overlaps++
	}
	c.rolling = true
	c.restarts++
}

// TestConcurrentCoreDNSWritersMergeAndRestartInTurn2998: up's metadata
// server (SetGoogleDNS) and Cloud DNS's first write (SetDNSForwards) to
// the instance's CoreDNS at the same moment, as since #2990 (main run
// 49711450474: "restart CoreDNS: ... if restart has already been
// triggered within the past second"). Both succeed, the Corefile has
// both edits, each change restarted CoreDNS once and never while another
// restart rolled out, and CoreDNS's pods run the newest Corefile.
func TestConcurrentCoreDNSWritersMergeAndRestartInTurn2998(t *testing.T) {
	t.Parallel()
	must := func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	fwd := InstanceDNSForward("10.96.0.20:53", []string{"googleapis.com."}, "cloud.goog.")
	google := func(c string) string {
		return must(CorefileWithGoogleAPIs(must(CorefileWithGoogle(c)), relayTarget2689))
	}
	googleFirst := must(CorefileWithDNS(google(kindCorefile136), fwd))
	dnsFirst := google(must(CorefileWithDNS(kindCorefile136, fwd)))
	for i := range 30 {
		c := newCoreDNSCluster(kindCorefile136)
		kc := filepath.Join(t.TempDir(), "kubeconfig")
		var wg sync.WaitGroup
		var gerr, derr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, gerr = SetGoogleDNS(context.Background(), c, kc, relayTarget2689)
		}()
		go func() {
			defer wg.Done()
			<-start
			derr = SetDNSForwards(context.Background(), c, kc, fwd)
		}()
		close(start)
		wg.Wait()
		if gerr != nil || derr != nil {
			t.Fatalf("round %d: SetGoogleDNS: %v; SetDNSForwards: %v", i, gerr, derr)
		}
		c.mu.Lock()
		got, pods, restarts, overlaps, refusals := c.corefile, c.pods, c.restarts, c.overlaps, c.refusals
		c.mu.Unlock()
		if got != googleFirst && got != dnsFirst {
			t.Fatalf("round %d: a write lost the other's lines:\n%s", i, got)
		}
		if pods != got {
			t.Fatalf("round %d: CoreDNS's pods run an older Corefile:\n%s\nnot\n%s", i, pods, got)
		}
		if overlaps != 0 || refusals != 0 {
			t.Fatalf("round %d: %d overlapping restarts, %d refused", i, overlaps, refusals)
		}
		// Each writer's change restarts CoreDNS once: the google change
		// always, Cloud DNS's first write while kind's plain reload line
		// is there, which the google change keeps.
		if restarts != 2 {
			t.Fatalf("round %d: %d restarts, want 2", i, restarts)
		}
	}
}

// TestCoreDNSRestartsInTheSameSecond2998: restarts right after one
// another, well inside a second, are each a new rollout, each ending with
// the pods on the Corefile just written; kubectl rollout restart's mark
// would have been refused.
func TestCoreDNSRestartsInTheSameSecond2998(t *testing.T) {
	t.Parallel()
	c := newCoreDNSCluster(kindCorefile136)
	c.readDelay = 0
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	for i := range 5 {
		line := fmt.Sprintf("    # change %d\n", i)
		cur, next, err := changeCoreDNS(context.Background(), c, kc, coreDNSChange{
			edit:    func(cur string) (string, error) { return cur + line, nil },
			restart: func(cur, next string) bool { return cur != next },
			wait:    "5s",
		})
		if err != nil || cur == next {
			t.Fatalf("change %d: %v", i, err)
		}
		c.mu.Lock()
		pods := c.pods
		c.mu.Unlock()
		if pods != next {
			t.Fatalf("change %d: the pods run\n%s\nnot\n%s", i, pods, next)
		}
	}
	c.mu.Lock()
	restarts, marks := c.restarts, c.marks
	if c.restarts != 5 || c.overlaps != 0 || c.refusals != 0 {
		t.Errorf("%d restarts, %d overlapping, %d refused; want 5, 0, 0", c.restarts, c.overlaps, c.refusals)
	}
	c.mu.Unlock()
	seen := map[string]bool{}
	for _, m := range marks {
		if seen[m] {
			t.Fatalf("restart mark %q written twice: %v", m, marks)
		}
		seen[m] = true
	}
	// The same Corefile again changes nothing and restarts nothing.
	if _, _, err := changeCoreDNS(context.Background(), c, kc, coreDNSChange{
		edit:    func(cur string) (string, error) { return cur, nil },
		restart: func(cur, next string) bool { return cur != next },
		wait:    "5s",
	}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	after := c.restarts
	c.mu.Unlock()
	if after != restarts {
		t.Fatalf("an unchanged Corefile restarted CoreDNS: %d restarts", after)
	}
}

// TestRestartMarksAreUnique2998: a restart mark is never one written
// before, however close together they are written.
func TestRestartMarksAreUnique2998(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 1000 {
		m := restartMark("d")
		if seen[m] {
			t.Fatalf("restart mark %q twice", m)
		}
		seen[m] = true
	}
}

// TestCoreDNSChangeWaitsForTheOneBefore2998: a change waits for the
// cluster's change under way, and gives up with its context without
// calling kubectl; another cluster's change does not wait.
func TestCoreDNSChangeWaitsForTheOneBefore2998(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kc := filepath.Join(dir, "kubeconfig")
	unlock, err := lockCoreDNS(context.Background(), kc)
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// The same cluster, named another way.
	if err := SetDNSForwards(ctx, r, filepath.Join(dir, ".", "kubeconfig"), DNSForward{Target: "10.96.0.20:53", Root: true}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SetDNSForwards while another change runs: %v", err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("kubectl ran while another change held the cluster: %v", r.calls)
	}
	other := newCoreDNSCluster(kindCorefile136)
	if _, err := SetGoogleDNS(context.Background(), other, filepath.Join(dir, "other"), ""); err != nil {
		t.Fatalf("another cluster's change: %v", err)
	}
	unlock()
	c := newCoreDNSCluster(kindCorefile136)
	if err := SetDNSForwards(context.Background(), c, kc, DNSForward{Target: "10.96.0.20:53", Root: true}); err != nil {
		t.Fatalf("after the change before it: %v", err)
	}
}
