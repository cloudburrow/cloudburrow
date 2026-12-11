package components

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// warmCluster answers as a cluster with Knative installed at the pin. Each
// Deployment's pods turn Ready once its template carries a restart stamp
// and ready says so (#1610).
type warmCluster struct {
	mu      sync.Mutex
	deploys map[string]string // namespace: the get deployment answer
	stamps  map[string]string // namespace/name: stamp
	order   []string          // namespace/name, as patched
	ready   func(dep string) bool
}

var stampRe = regexp.MustCompile(`"cloudburrow.dev/restarted-at":"([^"]+)"`)

func newWarmCluster(ready func(string) bool) *warmCluster {
	return &warmCluster{
		deploys: map[string]string{
			"knative-serving": "activator=1\nnet-kourier-controller=1\nwebhook=2\n",
			"kube-system":     "coredns=2\nmetrics-server=1\n",
			"kourier-system":  "3scale-kourier-gateway=1\n",
		},
		stamps: map[string]string{},
		ready:  ready,
	}
}

func (w *warmCluster) respond(call string) (string, error) {
	fields := strings.Fields(call)
	ns := ""
	for i, f := range fields {
		if f == "-n" && i+1 < len(fields) {
			ns = fields[i+1]
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case strings.Contains(call, " get deployment -o jsonpath"):
		return w.deploys[ns], nil
	case strings.Contains(call, " patch deployment "):
		m := stampRe.FindStringSubmatch(call)
		if m == nil {
			return "", errors.New("patch without a restart stamp: " + call)
		}
		name := fields[len(fields)-5]
		w.stamps[ns+"/"+name] = m[1]
		w.order = append(w.order, ns+"/"+name)
		return "", nil
	case strings.Contains(call, " get pods -o jsonpath"):
		var b strings.Builder
		for _, line := range strings.Split(strings.TrimSpace(w.deploys[ns]), "\n") {
			name, reps, _ := strings.Cut(line, "=")
			s, ok := w.stamps[ns+"/"+name]
			// The old pod: Ready by its stale status, unstamped.
			fmt.Fprintf(&b, "%s-old-a||True|\n", name)
			if !ok {
				continue
			}
			// One being deleted, and one of a longer-named Deployment.
			fmt.Fprintf(&b, "%s-new-z|%s|True|2026-10-17T00:00:00Z\n", name, s)
			fmt.Fprintf(&b, "%s-x-new-y|%s|True|\n", name, s)
			if w.ready(name) {
				for i := 0; i < int(reps[0]-'0'); i++ {
					fmt.Fprintf(&b, "%s-new-%d|%s|True|\n", name, i, s)
				}
			}
		}
		return b.String(), nil
	}
	return stampedWith(KnativeVersion)(call)
}

func (w *warmCluster) patched() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.order...)
}

func warmComponent(r *recordingRunner) *LifecycleComponent {
	return &LifecycleComponent{installer: newTestInstaller(r),
		services: []config.Service{config.ServiceRun},
		timeout:  time.Minute, out: &strings.Builder{}}
}

// After a warm start, CoreDNS's and Knative's pods are replaced once the
// Service network answers, the gateway only once CoreDNS and its
// configuration server are Ready; and up waits for the new pods, not the
// Deployments' status, which predates the stop (#1610).
func TestAWarmStartRestartsKnativeOnTheNetwork(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	polls := map[string]int{}
	var w *warmCluster
	w = newWarmCluster(func(dep string) bool {
		mu.Lock()
		defer mu.Unlock()
		polls[dep]++
		return polls[dep] > 2
	})
	r := &recordingRunner{respond: w.respond}
	c := warmComponent(r)
	networkUp := false
	c.SetNodeRestart(func() bool { return true }, func(context.Context) error {
		if len(w.patched()) > 0 {
			t.Error("a Deployment was restarted before the Service network answered")
		}
		networkUp = true
		return nil
	})
	if err := c.ensureKnative(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !networkUp {
		t.Fatal("the Service network was not waited for")
	}
	got := strings.Join(w.patched(), " ")
	want := "kube-system/coredns kube-system/metrics-server knative-serving/activator knative-serving/net-kourier-controller " +
		"knative-serving/webhook kourier-system/3scale-kourier-gateway"
	if got != want {
		t.Errorf("restarted %s, want %s", got, want)
	}
	mu.Lock()
	for _, dep := range []string{"activator", "webhook", "3scale-kourier-gateway", "metrics-server"} {
		if polls[dep] < 3 {
			t.Errorf("returned before %s was Ready (%d polls)", dep, polls[dep])
		}
	}
	mu.Unlock()
	if c := r.find("wait --for=condition=Available"); c != "" {
		t.Errorf("waited on the Deployments' stale status: %s", c)
	}
	if r.find("patch configmap/config-deployment") == "" {
		t.Errorf("the install's settings were not applied: %v", r.calls)
	}
}

// A warm start's restart gives CoreDNS, net-kourier-controller and the
// gateway readiness probes that ask from the start, every 2 s, in the same
// strategic merge patch, naming only a container the Deployment has; the
// other Deployments get the stamp alone (#2621).
func TestAWarmStartAsksTheGatesReadinessPromptly(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(string) bool { return true })
	w.deploys = map[string]string{
		"knative-serving": "activator=1=activator\nnet-kourier-controller=1=controller\nwebhook=2=webhook\n",
		"kube-system":     "coredns=2=coredns\nmetrics-server=1=metrics-server\n",
		// A gateway whose container is named otherwise.
		"kourier-system": "3scale-kourier-gateway=1=envoy\n",
	}
	r := &recordingRunner{respond: w.respond}
	if err := newTestInstaller(r).RestartKnative(context.Background(), time.Minute); err != nil {
		t.Fatal(err)
	}
	probe := `"readinessProbe":{"initialDelaySeconds":0,"periodSeconds":2}`
	for _, tc := range []struct{ deploy, container string }{
		{"-n kube-system patch deployment coredns ", "coredns"},
		{"-n knative-serving patch deployment net-kourier-controller ", "controller"},
		{"-n knative-serving patch deployment activator ", ""},
		{"-n kube-system patch deployment metrics-server ", ""},
		{"-n kourier-system patch deployment 3scale-kourier-gateway ", ""},
	} {
		call := r.find(tc.deploy)
		if call == "" {
			t.Errorf("no %s: %v", tc.deploy, r.calls)
			continue
		}
		if !strings.Contains(call, "--type strategic") || !stampRe.MatchString(call) {
			t.Errorf("not a strategic patch with the stamp: %s", call)
		}
		want := tc.container != "" && strings.Contains(call, `{"name":"`+tc.container+`",`+probe+`}`)
		if (tc.container != "") != want || (tc.container == "" && strings.Contains(call, "readinessProbe")) {
			t.Errorf("%s: probe patch %v, want one for container %q", call, strings.Contains(call, "readinessProbe"), tc.container)
		}
	}
}

// The gateway is restarted only once CoreDNS and net-kourier-controller
// have Ready pods of their new templates.
func TestTheGatewayWaitsForItsConfigurationServer(t *testing.T) {
	t.Parallel()
	for _, slow := range []string{"coredns", "net-kourier-controller"} {
		var mu sync.Mutex
		ready := false
		w := newWarmCluster(func(dep string) bool {
			mu.Lock()
			defer mu.Unlock()
			return dep != slow || ready
		})
		r := &recordingRunner{respond: func(call string) (string, error) {
			if strings.Contains(call, "-n kourier-system patch deployment") {
				mu.Lock()
				if !ready {
					t.Errorf("the gateway was restarted before %s was Ready", slow)
				}
				mu.Unlock()
			}
			return w.respond(call)
		}}
		go func() {
			time.Sleep(600 * time.Millisecond)
			mu.Lock()
			ready = true
			mu.Unlock()
		}()
		if err := newTestInstaller(r).RestartKnative(context.Background(), time.Minute); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(w.patched(), " "), "kourier-system/3scale-kourier-gateway") {
			t.Errorf("the gateway was not restarted: %v", w.patched())
		}
	}
}

// Against a cluster that was already running, nothing is restarted.
func TestARunningClusterKeepsKnativesPods(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(string) bool { return true })
	r := &recordingRunner{respond: w.respond}
	c := warmComponent(r)
	c.SetNodeRestart(func() bool { return false }, func(context.Context) error {
		t.Error("the Service network was waited for on a running cluster")
		return nil
	})
	if err := c.ensureKnative(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := w.patched(); len(p) > 0 {
		t.Errorf("restarted Knative on a running cluster: %v", p)
	}
	if r.find("wait --for=condition=Available deployment --all") == "" {
		t.Errorf("did not wait for Knative: %v", r.calls)
	}
}

// A Service network that is never confirmed is no reason to fail the
// start: nothing is restarted, and Knative is waited for as before.
func TestAWarmStartWithoutANetworkWaitsAsBefore(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(string) bool { return true })
	r := &recordingRunner{respond: w.respond}
	c := warmComponent(r)
	c.SetNodeRestart(func() bool { return true }, func(context.Context) error {
		return errors.New("the kubernetes Service is not answering")
	})
	if err := c.ensureKnative(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := w.patched(); len(p) > 0 {
		t.Errorf("restarted Knative with no network: %v", p)
	}
	if r.find("wait --for=condition=Available deployment --all") == "" {
		t.Errorf("did not wait for Knative: %v", r.calls)
	}
}

// New pods that never turn Ready time out, naming the Deployment and how
// many did; pods being deleted, and another Deployment's, do not count.
func TestRestartKnativeTimesOut(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(string) bool { return false })
	r := &recordingRunner{respond: w.respond}
	err := newTestInstaller(r).RestartKnative(context.Background(), 300*time.Millisecond)
	if !errors.Is(err, ErrInstallFailed) || !strings.Contains(err.Error(), "kube-system/coredns did not become ready") ||
		!strings.Contains(err.Error(), "0 of 2 new pods Ready") {
		t.Fatalf("RestartKnative = %v", err)
	}
	if p := w.patched(); strings.Contains(strings.Join(p, " "), "kourier-system") {
		t.Errorf("the gateway was restarted before CoreDNS was Ready: %v", p)
	}
}

// After a warm start without Cloud Run, CoreDNS's pods are replaced once
// the Service network answers, and the new ones are waited for: up was
// ready some 30 s before the cluster's DNS was, and the bigquery front
// could not reach Resource Manager by name (#1781).
func TestAWarmStartWithoutCloudRunRestartsTheClusterDNS(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	polls := 0
	w := newWarmCluster(func(dep string) bool {
		mu.Lock()
		defer mu.Unlock()
		if dep == "coredns" {
			polls++
		}
		return polls > 2
	})
	r := &recordingRunner{respond: w.respond}
	c := &LifecycleComponent{installer: newTestInstaller(r), services: []config.Service{config.ServiceBigQuery},
		timeout: time.Minute, out: &strings.Builder{}}
	networkUp := false
	c.SetNodeRestart(func() bool { return true }, func(context.Context) error {
		if len(w.patched()) > 0 {
			t.Error("CoreDNS was restarted before the Service network answered")
		}
		networkUp = true
		return nil
	})
	if err := c.waitClusterDNS(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !networkUp {
		t.Fatal("the Service network was not waited for")
	}
	if got := strings.Join(w.patched(), " "); got != "kube-system/coredns" {
		t.Errorf("restarted %q, want kube-system/coredns alone", got)
	}
	mu.Lock()
	if polls < 3 {
		t.Errorf("returned before CoreDNS's new pods were Ready (%d polls)", polls)
	}
	mu.Unlock()
	if c := r.find("wait --for=condition=Available"); c != "" {
		t.Errorf("waited on CoreDNS's stale status: %s", c)
	}
}

// On a cluster this up did not restart, CoreDNS's Deployment is waited
// for; with Cloud Run after a warm start, RestartKnative restarts it, and
// nothing more is done here (#1781).
func TestTheClusterDNSIsWaitedForOnARunningCluster(t *testing.T) {
	t.Parallel()
	w := newWarmCluster(func(string) bool { return true })
	r := &recordingRunner{respond: w.respond}
	c := &LifecycleComponent{installer: newTestInstaller(r), services: []config.Service{config.ServiceBigQuery},
		timeout: time.Minute, out: &strings.Builder{}}
	c.SetNodeRestart(func() bool { return false }, func(context.Context) error {
		t.Error("the Service network was waited for on a running cluster")
		return nil
	})
	if err := c.waitClusterDNS(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.find("-n kube-system wait --for=condition=Available deployment/coredns") == "" {
		t.Errorf("did not wait for CoreDNS: %v", r.calls)
	}
	if p := w.patched(); len(p) > 0 {
		t.Errorf("restarted %v on a running cluster", p)
	}

	r = &recordingRunner{respond: w.respond}
	c = warmComponent(r)
	c.SetNodeRestart(func() bool { return true }, func(context.Context) error { return nil })
	if err := c.waitClusterDNS(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) > 0 {
		t.Errorf("with Cloud Run, the cluster's DNS is RestartKnative's; called %v", r.calls)
	}
}

// A warm start deletes the leader election leases last renewed before this
// boot's kube-apiserver started, and keeps those renewed since; with no
// start time to compare against it deletes none (#2621).
func TestAWarmStartReleasesLeasesHeldBeforeTheRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		boot string
		want []string
	}{
		{"2026-12-07T05:14:05Z", []string{"-n knative-serving delete lease controller.service", "-n kourier-system delete lease gateway"}},
		{"", nil},
		{"not-a-time", nil},
	} {
		w := newWarmCluster(func(string) bool { return true })
		r := &recordingRunner{respond: func(call string) (string, error) {
			switch {
			case strings.Contains(call, "-l component=kube-apiserver"):
				return tc.boot + "\n", nil
			case strings.Contains(call, "-n knative-serving get lease"):
				return "controller.service|2026-12-07T05:13:56.585214Z\nwebhook.defaulting|2026-12-07T05:14:20.5Z\nautoscaler-bucket|\n", nil
			case strings.Contains(call, "-n kourier-system get lease"):
				return "gateway|2026-12-07T05:14:04.999999Z\n", nil
			}
			return w.respond(call)
		}}
		if err := newTestInstaller(r).RestartKnative(context.Background(), time.Minute); err != nil {
			t.Fatal(err)
		}
		var deleted []string
		for _, c := range r.calls {
			if strings.Contains(c, " delete lease ") {
				deleted = append(deleted, c)
			}
		}
		if len(deleted) != len(tc.want) {
			t.Errorf("boot %q: deleted %q, want %q", tc.boot, deleted, tc.want)
			continue
		}
		for k, want := range tc.want {
			if !strings.Contains(deleted[k], want) {
				t.Errorf("boot %q: deleted %q, want %q", tc.boot, deleted, tc.want)
			}
		}
		// Before any pod is replaced, so the new ones find the leases free.
		if len(deleted) > 0 && indexOfCall(r.calls, deleted[len(deleted)-1]) > indexOfCall(r.calls, " patch deployment ") {
			t.Errorf("a lease was deleted after the restart began: %q", r.calls)
		}
	}
}

func indexOfCall(calls []string, sub string) int {
	for i, c := range calls {
		if strings.Contains(c, sub) {
			return i
		}
	}
	return -1
}
