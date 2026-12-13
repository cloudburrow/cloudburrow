package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// AlloyDB Omni is never started without CloudBurrow's model relay
// (#2681). Omni itself never runs here (CloudBurrow never accepts its
// terms): these tests drive the AlloyDB engine's Start with a stand-in
// kubectl that records what would be applied, a relay served on the
// loopback, and a cluster-host publication whose relay Service is
// published when the test says.

// fakeOmniKube is the stand-in kubectl: it records each call and the
// manifests applied, and fails the scale that follows an apply, so Start
// ends there.
type fakeOmniKube struct {
	mu      sync.Mutex
	calls   []string
	applied []string
	// policies are the server's own egress NetworkPolicies (#2573),
	// applied before it and kept apart from the servers' manifests.
	policies []string
}

func (k *fakeOmniKube) Run(_ context.Context, stdin string, args ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, strings.Join(args, " "))
	if strings.Contains(strings.Join(args, " "), "apply") {
		if strings.Contains(stdin, "kind: NetworkPolicy") {
			k.policies = append(k.policies, stdin)
			return "", nil
		}
		k.applied = append(k.applied, stdin)
		return "", nil
	}
	return "", errors.New("the stand-in kubectl stops here")
}

func (k *fakeOmniKube) snapshot() (calls, applied []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.calls...), append([]string(nil), k.applied...)
}

// omniRelayFixture is an AlloyDB service whose engine applies through a
// fakeOmniKube, with the relay served on the loopback and a cluster-host
// publication whose relay Service IP the test sets with publish.
type omniRelayFixture struct {
	svc  *alloyDBService
	kube *fakeOmniKube
	host *clusterHost
	api  *alloydb.Server
}

func newOmniRelayFixture(t *testing.T, serve bool) *omniRelayFixture {
	t.Helper()
	oldWait, oldPoll := alloyDBRelayWait, alloyDBRelayPoll
	alloyDBRelayWait, alloyDBRelayPoll = 2*time.Second, 10*time.Millisecond
	t.Cleanup(func() { alloyDBRelayWait, alloyDBRelayPoll = oldWait, oldPoll })
	cfg := config.Config{Name: "w2681", StateDir: t.TempDir(), BindAddress: "127.0.0.1"}
	cfg.Cluster.Namespace = "cloudburrow"
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	f := &omniRelayFixture{kube: &fakeOmniKube{}, host: &clusterHost{cfg: cfg, serviceIPs: map[string]string{}}, api: api}
	e := newAlloyDBEngine(cfg, nil)
	e.inst.Kube = f.kube
	// The server's egress policy (#2573) reads the kind network: a fake,
	// never this machine's Docker (#2397).
	e.inspectKindNetwork = func(context.Context) (string, error) { return "172.18.0.0/16 172.18.0.1 ", nil }
	f.svc = &alloyDBService{cfg: cfg, api: api, engine: e, host: func() *clusterHost { return f.host }}
	if serve {
		if err := f.svc.serveOmniRelay(api); err != nil {
			t.Fatal(err)
		}
	}
	f.svc.wireOmniML(api)
	t.Cleanup(func() {
		f.svc.relayMu.Lock()
		defer f.svc.relayMu.Unlock()
		if f.svc.omniRelay != nil {
			_ = f.svc.omniRelay.Close()
		}
	})
	return f
}

func (f *omniRelayFixture) publish(ip string) {
	f.host.mu.Lock()
	defer f.host.mu.Unlock()
	f.host.serviceIPs[alloyDBOmniRelayService] = ip
}

func omniSpec(server string) alloydb.ServerSpec {
	return alloydb.ServerSpec{Server: server, Project: "p1", Location: "us-central1", Version: "POSTGRES_16", Flags: map[string]string{},
		Omni: &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-12-11T00:00:00Z", Via: alloydb.OmniViaFlag}}
}

// The relay's Service is not published when the Omni server's start
// begins: the start waits, applies nothing meanwhile, and goes on once it
// is, with Google's names pinned to the relay's cluster IP.
func TestAlloyDBOmniStartWaitsForTheRelay2681(t *testing.T) {
	f := newOmniRelayFixture(t, true)
	done := make(chan error, 1)
	go func() { done <- f.svc.engine.Start(context.Background(), omniSpec("alloydb-wait")) }()
	time.Sleep(200 * time.Millisecond)
	if calls, _ := f.kube.snapshot(); len(calls) != 0 {
		t.Fatalf("the Omni server was applied before the relay was published: %q", calls)
	}
	select {
	case err := <-done:
		t.Fatalf("Start returned before the relay was published: %v", err)
	default:
	}
	f.publish("10.96.0.81")
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not go on once the relay was published")
	}
	if err == nil || !strings.Contains(err.Error(), "stand-in kubectl stops here") {
		t.Fatalf("Start: %v, want the stand-in's stop after the apply", err)
	}
	_, applied := f.kube.snapshot()
	if len(applied) != 1 {
		t.Fatalf("%d manifests applied", len(applied))
	}
	f.kube.mu.Lock()
	policies := len(f.kube.policies)
	f.kube.mu.Unlock()
	if policies != 1 {
		t.Errorf("%d egress policies applied before the server, want 1 (no outbound public IP, #2573)", policies)
	}
	m := applied[0]
	for _, want := range []string{components.AlloyDBOmni16Image, `- ip: "10.96.0.81"`, `"aiplatform.googleapis.com"`,
		`"oauth2.googleapis.com"`, `"omni_enable_ml_agent_process=on"`} {
		if !strings.Contains(m, want) {
			t.Errorf("the applied manifest has no %q", want)
		}
	}
}

// The relay's Service is never published: the start fails within its
// bound, naming the relay and its Service, and Omni is never applied.
func TestAlloyDBOmniStartFailsWithoutTheRelay2681(t *testing.T) {
	f := newOmniRelayFixture(t, true)
	t0 := time.Now()
	err := f.svc.engine.Start(context.Background(), omniSpec("alloydb-never"))
	took := time.Since(t0)
	if err == nil {
		t.Fatal("an Omni server started without its model relay")
	}
	for _, want := range []string{"alloydb-never", "model relay", dedicatedServiceName(alloyDBOmniRelayService), "not published", "never reach Google"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not say %q", err, want)
		}
	}
	if took < alloyDBRelayWait || took > alloyDBRelayWait+3*time.Second {
		t.Errorf("Start failed after %s, want its bound %s", took, alloyDBRelayWait)
	}
	if calls, _ := f.kube.snapshot(); len(calls) != 0 {
		t.Errorf("kubectl was run for an Omni server without its relay: %q", calls)
	}
	// A cancelled start stops waiting at once, and still applies nothing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.svc.engine.Start(ctx, omniSpec("alloydb-cancelled")); err == nil || !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled start: %v", err)
	}
	if calls, _ := f.kube.snapshot(); len(calls) != 0 {
		t.Errorf("kubectl was run: %q", calls)
	}
	// An engine with no relay at all (no AlloyDB service wired it) does
	// not start Omni either.
	e := newAlloyDBEngine(config.Config{}, nil)
	e.inst.Kube = f.kube
	if err := e.Start(context.Background(), omniSpec("alloydb-unwired")); err == nil || !strings.Contains(err.Error(), "relay is not configured") {
		t.Errorf("no relay wired: %v", err)
	}
	if calls, _ := f.kube.snapshot(); len(calls) != 0 {
		t.Errorf("kubectl was run: %q", calls)
	}
}

// The relay did not start at `up`: an Omni server's start serves it again
// and goes on with it; after Stop it is not served again, and the start
// fails naming the relay. A Service published again at a new address is
// what the next start is given.
func TestAlloyDBOmniRelayComingBackIsPickedUp2681(t *testing.T) {
	f := newOmniRelayFixture(t, false)
	if f.svc.OmniRelayAddr() != "" {
		t.Fatal("the relay serves before any start")
	}
	f.publish("10.96.0.82")
	if err := f.svc.engine.Start(context.Background(), omniSpec("alloydb-back")); err == nil || !strings.Contains(err.Error(), "stand-in kubectl stops here") {
		t.Fatalf("Start: %v", err)
	}
	if f.svc.OmniRelayAddr() == "" {
		t.Error("the relay was not served again by the Omni server's start")
	}
	f.publish("10.96.0.83")
	_ = f.svc.engine.Start(context.Background(), omniSpec("alloydb-back2"))
	_, applied := f.kube.snapshot()
	if len(applied) != 2 || !strings.Contains(applied[0], `- ip: "10.96.0.82"`) || !strings.Contains(applied[1], `- ip: "10.96.0.83"`) {
		t.Fatalf("the relay's addresses applied: %d manifests", len(applied))
	}
	// Stop closes the relay; nothing serves it again.
	f.svc.relayMu.Lock()
	_ = f.svc.omniRelay.Close()
	f.svc.omniRelay, f.svc.relayStopped = nil, true
	f.svc.relayMu.Unlock()
	err := f.svc.engine.Start(context.Background(), omniSpec("alloydb-stopped"))
	if err == nil || !strings.Contains(err.Error(), "model relay is not running") {
		t.Errorf("after Stop: %v", err)
	}
	if f.svc.OmniRelayAddr() != "" {
		t.Error("the relay was served again after Stop")
	}
}

// googleHostRE matches a Google host name: an API's, an account's, the
// metadata server's, a registry's.
var googleHostRE = regexp.MustCompile(`(?i)\b(?:[a-z0-9-]+\.)*(?:googleapis\.com|google\.com|google\.internal|gcr\.io|pkg\.dev|gstatic\.com)\b`)

// No Google host is in what an Omni server is given unpinned: every Google
// name in its manifest (its arguments, environment, files, the key file
// the relay made) resolves to the relay's cluster IP through its
// hostAliases, every hostAlias is the relay's, and the image is Docker
// Hub's google/alloydbomni, not a Google registry.
func TestAlloyDBOmniConfigHasNoGoogleHost2681(t *testing.T) {
	f := newOmniRelayFixture(t, true)
	f.publish("10.96.0.84")
	_ = f.svc.engine.Start(context.Background(), omniSpec("alloydb-hosts"))
	_, applied := f.kube.snapshot()
	if len(applied) != 1 {
		t.Fatalf("%d manifests applied", len(applied))
	}
	m := applied[0]
	// The hostAliases: one entry, the relay's address, with its names.
	i := strings.Index(m, "hostAliases:")
	if i < 0 {
		t.Fatal("no hostAliases")
	}
	if n := strings.Count(m, "- ip: "); n != 1 || !strings.Contains(m, `- ip: "10.96.0.84"`) {
		t.Errorf("%d hostAliases entries; want the relay's alone", n)
	}
	pinned := map[string]bool{}
	for _, n := range alloydb.OmniPinnedNames() {
		pinned[strings.ToLower(n)] = true
		if !strings.Contains(m, `"`+n+`"`) {
			t.Errorf("%s is not pinned to the relay in the manifest", n)
		}
	}
	// The key file is written by the init container from an environment
	// value, its JSON escaped: unescape so its URLs are read too.
	body := strings.ReplaceAll(strings.ReplaceAll(m, `\"`, `"`), `\/`, `/`)
	// The key file's universe_domain is the bare googleapis.com, as
	// Google's keys have it: a domain clients build API names under, not a
	// host; the names the ML agent builds (the token endpoint, Vertex AI's)
	// are pinned.
	const universe = `"universe_domain": "googleapis.com"`
	if !strings.Contains(body, universe) {
		t.Errorf("the key file has no %s", universe)
	}
	body = strings.ReplaceAll(body, universe, "")
	seen := map[string]bool{}
	for _, h := range googleHostRE.FindAllString(body, -1) {
		h = strings.ToLower(h)
		seen[h] = true
		if !pinned[h] {
			t.Errorf("the Omni server's configuration names %s, which is not pinned to the relay", h)
		}
	}
	for _, want := range []string{"oauth2.googleapis.com", "accounts.google.com", "www.googleapis.com"} {
		if !seen[want] {
			t.Errorf("the key file's %s was not found in the manifest (the scan missed it)", want)
		}
	}
	if !strings.HasPrefix(components.AlloyDBOmni16Image, "google/alloydbomni:") {
		t.Errorf("the Omni image %s", components.AlloyDBOmni16Image)
	}
}

// omniRelaySettings reads the relay's Service again on every poll, so an
// address published while it waits is what it gives.
func TestOmniRelaySettingsPollsUntilPublished2681(t *testing.T) {
	var n int
	ip := func() string {
		n++
		if n < 4 {
			return ""
		}
		return "10.96.0.85"
	}
	key := func(string, string) ([]byte, error) { return []byte(`{"type":"service_account"}`), nil }
	ml, err := omniRelaySettings(context.Background(), omniSpec("s"), key, ip, "CA", time.Second, time.Millisecond)
	if err != nil || ml.RelayIP != "10.96.0.85" || n != 4 || ml.CAPEM != "CA" || len(ml.Key) == 0 {
		t.Fatalf("%+v %v after %d polls", ml, err, n)
	}
	// A key the relay cannot make fails at once.
	_, err = omniRelaySettings(context.Background(), omniSpec("s"), func(string, string) ([]byte, error) { return nil, errors.New("no key") },
		ip, "", time.Second, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "model relay") {
		t.Errorf("no key: %v", err)
	}
}
