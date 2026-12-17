package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
)

// drainKube is a cluster's kubectl that records each call; services is
// what `get services` answers, and a patch fails when failPatch is set.
type drainKube struct {
	mu        sync.Mutex
	calls     []string
	services  string
	failPatch bool
}

func (k *drainKube) Run(_ context.Context, _ string, args ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	call := strings.Join(args, " ")
	k.calls = append(k.calls, call)
	switch {
	case strings.Contains(call, " patch ") && k.failPatch:
		return "", errors.New(`Error from server (Invalid): the Service is invalid`)
	case strings.Contains(call, " get services "):
		return k.services, nil
	}
	return "", nil
}

// find is the calls that contain each of parts.
func (k *drainKube) find(parts ...string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []string
next:
	for _, c := range k.calls {
		for _, p := range parts {
			if !strings.Contains(c, p) {
				continue next
			}
		}
		out = append(out, c)
	}
	return out
}

func (k *drainKube) all() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.Join(k.calls, "\n")
}

// waitFor waits up to d for a call that contains each of parts.
func (k *drainKube) waitFor(d time.Duration, parts ...string) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if len(k.find(parts...)) > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// freePort is a loopback port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// drainProvisioner is an opened provisioner of the instance "inst" on
// kube, with a tunnel for each of servers, on a free port.
func drainProvisioner(t *testing.T, kube *drainKube, servers ...string) (*memorystoreProvisioner, map[string]int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var cfg config.Config
	cfg.Name = "inst"
	cfg.Cluster.Namespace = "cloudburrow"
	p := newMemorystoreProvisioner(cfg, ctx)
	p.installer = &components.Installer{Namespace: "cloudburrow", Kube: kube}
	close(p.ready)
	ports := map[string]int{}
	for _, s := range servers {
		ports[s] = freePort(t)
		p.tunnels[s] = netfwd.New(netfwd.Target{Name: s, HostPort: ports[s]}, "", "127.0.0.1")
	}
	return p, ports
}

// patchOf decodes a `kubectl patch --type=json -p` call's patch.
func patchOf(t *testing.T, call string) map[string]any {
	t.Helper()
	i := strings.Index(call, " -p ")
	if i < 0 {
		t.Fatalf("no patch in %q", call)
	}
	var ops []struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	if err := json.Unmarshal([]byte(call[i+4:]), &ops); err != nil {
		t.Fatalf("patch of %q: %v", call, err)
	}
	out := map[string]any{}
	for _, o := range ops {
		out[o.Op+" "+o.Path] = o.Value
	}
	return out
}

// TestDrainedNodeServiceLeadsToItsShard3112 (#3112): a retired cluster
// node's Service is kept, pointed at the node it drains to, at that node's
// port, before the node's Deployment is deleted, and labelled with the
// drain's end; it is deleted when the drain ends, not before.
func TestDrainedNodeServiceLeadsToItsShard3112(t *testing.T) {
	kube := &drainKube{}
	p, ports := drainProvisioner(t, kube, "old", "new")
	const drain = 1500 * time.Millisecond
	start := time.Now()
	if err := p.Retire(context.Background(), "old", "new", drain); err != nil {
		t.Fatalf("Retire: %v", err)
	}

	patches := kube.find("-n cloudburrow patch service/old --type=json")
	if len(patches) != 1 {
		t.Fatalf("patches of old's Service = %d, want 1; calls:\n%s", len(patches), kube.all())
	}
	got := patchOf(t, patches[0])
	if sel, _ := got["replace /spec/selector"].(map[string]any); len(sel) != 1 || sel["app"] != "new" {
		t.Errorf("old's Service's selector = %v, want app=new", got["replace /spec/selector"])
	}
	if tp, _ := got["replace /spec/ports/0/targetPort"].(float64); int(tp) != ports["new"] {
		t.Errorf("old's Service's targetPort = %v, want new's port %d", got["replace /spec/ports/0/targetPort"], ports["new"])
	}
	if v := got["add /metadata/labels/cloudburrow.dev~1instance"]; v != "inst" {
		t.Errorf("old's Service's instance label = %v, want inst", v)
	}
	until, _ := strconv.ParseInt(fmt.Sprint(got["add /metadata/labels/cloudburrow.dev~1memorystore-drain-until"]), 10, 64)
	if end := start.Add(drain).Unix(); until < end-1 || until > end+1 {
		t.Errorf("old's Service's drain-until label = %d, want about %d", until, end)
	}

	deletes := kube.find("delete deployment/old")
	if len(deletes) != 1 {
		t.Fatalf("deletes of old's Deployment = %d, want 1; calls:\n%s", len(deletes), kube.all())
	}
	if strings.Contains(deletes[0], "service/old") {
		t.Errorf("old's Service is deleted with its Deployment during the drain: %q", deletes[0])
	}
	if !strings.Contains(deletes[0], "persistentvolumeclaim/old-data") {
		t.Errorf("old's volume is not deleted with its Deployment: %q", deletes[0])
	}
	calls := strings.Split(kube.all(), "\n")
	pi, di := -1, -1
	for i, c := range calls {
		if strings.Contains(c, "patch service/old") && pi < 0 {
			pi = i
		}
		if strings.Contains(c, "delete deployment/old") && di < 0 {
			di = i
		}
	}
	if pi > di {
		t.Errorf("old's Service is pointed at new only after old's Deployment is deleted; calls:\n%s", kube.all())
	}

	time.Sleep(time.Until(start.Add(drain / 2)))
	if d := kube.find("delete service/old"); len(d) > 0 {
		t.Fatalf("old's Service is deleted during the drain: %q", d)
	}
	if !kube.waitFor(time.Until(start.Add(drain+3*time.Second)), "-n cloudburrow delete service/old --ignore-not-found") {
		t.Fatalf("old's Service is not deleted when the drain ends; calls:\n%s", kube.all())
	}
	if time.Since(start) < drain {
		t.Errorf("old's Service is deleted %s after the drain began, before its %s end", time.Since(start), drain)
	}
	p.mu.Lock()
	left := len(p.drains)
	p.mu.Unlock()
	if left != 0 {
		t.Errorf("%d drains are still recorded after the drain ended", left)
	}
}

// TestDrainedNodeServiceFollowsAChain3112 (#3112): when the node a Service
// drains to is itself replaced during the drain, the Service is pointed
// on at that node's replacement, and keeps its own end.
func TestDrainedNodeServiceFollowsAChain3112(t *testing.T) {
	kube := &drainKube{}
	p, ports := drainProvisioner(t, kube, "old", "mid", "newest")
	if err := p.Retire(context.Background(), "old", "mid", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := p.Retire(context.Background(), "mid", "newest", time.Minute); err != nil {
		t.Fatal(err)
	}
	patches := kube.find("patch service/old")
	if len(patches) != 2 {
		t.Fatalf("patches of old's Service = %d, want 2; calls:\n%s", len(patches), kube.all())
	}
	got := patchOf(t, patches[1])
	if sel, _ := got["replace /spec/selector"].(map[string]any); sel["app"] != "newest" {
		t.Errorf("old's Service's selector after mid's replacement = %v, want app=newest", got["replace /spec/selector"])
	}
	if tp, _ := got["replace /spec/ports/0/targetPort"].(float64); int(tp) != ports["newest"] {
		t.Errorf("old's Service's targetPort after mid's replacement = %v, want %d", tp, ports["newest"])
	}
	for k := range got {
		if strings.Contains(k, "drain-until") {
			t.Errorf("old's Service's drain end changed with its node: %s", k)
		}
	}
	if d := kube.find("delete service/old"); len(d) > 0 {
		t.Errorf("old's Service is deleted when the node it drained to was replaced: %q", d)
	}
	if d := kube.find("delete deployment/mid"); len(d) != 1 || strings.Contains(d[0], "service/mid") {
		t.Errorf("mid's removal = %q, want its Deployment without its Service, which drains", d)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := p.drains["old"]; d == nil || d.to != "newest" {
		t.Errorf("old's drain = %+v, want to newest", d)
	}
}

// TestDrainedNodeServiceEndsWithItsNode3112 (#3112): when the node a
// Service drains to goes without a replacement (its instance deleted),
// the Service is deleted at once.
func TestDrainedNodeServiceEndsWithItsNode3112(t *testing.T) {
	kube := &drainKube{}
	p, _ := drainProvisioner(t, kube, "old", "new")
	if err := p.Retire(context.Background(), "old", "new", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := p.Remove(context.Background(), "new"); err != nil {
		t.Fatal(err)
	}
	if !kube.waitFor(3*time.Second, "delete service/old --ignore-not-found") {
		t.Fatalf("old's Service is kept after new, which it drained to, was removed; calls:\n%s", kube.all())
	}
	if d := kube.find("delete deployment/new"); len(d) != 1 || !strings.Contains(d[0], "service/new") {
		t.Errorf("new's removal = %q, want its Deployment and Service", d)
	}
}

// TestDrainedNodeServiceUnpatchableIsDeleted3112 (#3112): a Service that
// cannot be pointed at the node it would drain to is deleted with its
// node, as before the drain.
func TestDrainedNodeServiceUnpatchableIsDeleted3112(t *testing.T) {
	kube := &drainKube{failPatch: true}
	p, _ := drainProvisioner(t, kube, "old", "new")
	if err := p.Retire(context.Background(), "old", "new", time.Minute); err != nil {
		t.Fatal(err)
	}
	if d := kube.find("delete deployment/old"); len(d) != 1 || !strings.Contains(d[0], "service/old") {
		t.Errorf("old's removal = %q, want its Deployment and Service", d)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.drains) != 0 {
		t.Errorf("drains recorded for an unpatched Service: %v", p.drains)
	}
}

// TestDrainedServicesTidiedOnStart3112 (#3112): a run that starts while
// a drain the last run began still lasts keeps its Service until it ends,
// when the node it leads to is kept; it deletes at once one whose drain
// is over, one that leads to a node no instance keeps, and one whose end
// it cannot read.
func TestDrainedServicesTidiedOnStart3112(t *testing.T) {
	now := time.Now()
	svc := func(name, to, until string) string {
		return fmt.Sprintf(`{"metadata":{"name":%q,"labels":{"cloudburrow.dev/instance":"inst","cloudburrow.dev/memorystore-drain-until":%q}},"spec":{"selector":{"app":%q}}}`, name, until, to)
	}
	secs := func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
	kube := &drainKube{services: `{"items":[` + strings.Join([]string{
		svc("lasting", "live", secs(now.Add(2*time.Second))),
		svc("over", "live", secs(now.Add(-time.Minute))),
		svc("orphan", "gone", secs(now.Add(time.Minute))),
		svc("unreadable", "live", "soon"),
	}, ",") + `]}`}
	p, _ := drainProvisioner(t, kube)
	p.tidy(context.Background(), []string{"live"})

	if q := kube.find("get services", "-l cloudburrow.dev/instance=inst,cloudburrow.dev/memorystore-drain-until"); len(q) != 1 {
		t.Fatalf("drained Services listed %d times by their labels, want 1; calls:\n%s", len(q), kube.all())
	}
	for _, s := range []string{"over", "orphan", "unreadable"} {
		if len(kube.find("delete service/"+s+" ")) != 1 {
			t.Errorf("Service %s is not deleted at the start; calls:\n%s", s, kube.all())
		}
	}
	if d := kube.find("delete service/lasting "); len(d) > 0 {
		t.Fatalf("Service lasting is deleted before its drain ends: %q", d)
	}
	if !kube.waitFor(5*time.Second, "delete service/lasting ") {
		t.Fatalf("Service lasting is not deleted when its drain ends; calls:\n%s", kube.all())
	}
	if time.Now().Before(now.Add(time.Second)) {
		t.Errorf("Service lasting is deleted before its drain's end")
	}
}
