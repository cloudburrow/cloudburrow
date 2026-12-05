package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// valid returns a configuration that passes validation, for tests that then
// break exactly one field.
func valid() Config {
	c := Default()
	c.Mode = ModeEphemeral
	c.StateDir = os.TempDir() // avoids depending on the developer's home dir
	return c
}

func TestValidateAcceptsDefaults(t *testing.T) {
	t.Parallel()
	c := valid()
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestValidateRejects(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		mutate    func(*Config)
		wantField string
		wantMsg   string
	}{
		{
			name:      "empty bind address",
			mutate:    func(c *Config) { c.BindAddress = "" },
			wantField: "bindAddress",
			wantMsg:   "must not be empty",
		},
		{
			name:      "hostname instead of IP",
			mutate:    func(c *Config) { c.BindAddress = "localhost" },
			wantField: "bindAddress",
			wantMsg:   "IP address literal",
		},
		{
			// The security boundary from ADR-0004: binding a routable address
			// exposes an unauthenticated emulator, so it must be confirmed.
			name:      "non-loopback without allow-remote",
			mutate:    func(c *Config) { c.BindAddress = "0.0.0.0" },
			wantField: "bindAddress",
			wantMsg:   "--allow-remote",
		},
		{
			name:      "port too high",
			mutate:    func(c *Config) { c.Endpoints.Run = 70000 },
			wantField: "endpoints.run",
			wantMsg:   "between 0 and 65535",
		},
		{
			name:      "negative port",
			mutate:    func(c *Config) { c.Endpoints.Control = -1 },
			wantField: "endpoints.control",
			wantMsg:   "between 0 and 65535",
		},
		{
			name:      "model garden proxy without a port",
			mutate:    func(c *Config) { c.LocalAI.ModelGardenProxy = "http://172.17.0.1" },
			wantField: "localAI.modelGardenProxy",
			wantMsg:   "http://HOST:PORT",
		},
		{
			name:      "model garden proxy over https",
			mutate:    func(c *Config) { c.LocalAI.ModelGardenProxy = "https://proxy.example:3128" },
			wantField: "localAI.modelGardenProxy",
			wantMsg:   "http://HOST:PORT",
		},
		{
			name:      "duplicate ports",
			mutate:    func(c *Config) { c.Endpoints.Storage = c.Endpoints.Control },
			wantField: "endpoints.storage",
			wantMsg:   "duplicates endpoints.control",
		},
		{
			name:      "unknown mode",
			mutate:    func(c *Config) { c.Mode = "transient" },
			wantField: "mode",
			wantMsg:   "must be",
		},
		{
			name:      "invalid instance name",
			mutate:    func(c *Config) { c.Name = "Has Spaces" },
			wantField: "name",
			wantMsg:   "lowercase alphanumeric",
		},
		{
			name:      "unsupported cluster provider",
			mutate:    func(c *Config) { c.Cluster.Provider = "minikube" },
			wantField: "cluster.provider",
			wantMsg:   "only \"kind\" is supported",
		},
		{
			name:      "zero ready timeout",
			mutate:    func(c *Config) { c.ReadyTimeout = 0 },
			wantField: "readyTimeout",
			wantMsg:   "greater than zero",
		},
		{
			name:      "zero shutdown timeout",
			mutate:    func(c *Config) { c.ShutdownTimeout = 0 },
			wantField: "shutdownTimeout",
			wantMsg:   "greater than zero",
		},
		{
			name:      "negative shutdown timeout",
			mutate:    func(c *Config) { c.ShutdownTimeout = Duration(-time.Second) },
			wantField: "shutdownTimeout",
			wantMsg:   "greater than zero",
		},
		{
			name:      "unknown log level",
			mutate:    func(c *Config) { c.LogLevel = "verbose" },
			wantField: "logLevel",
			wantMsg:   "debug, info, warn, error",
		},
		{
			name:      "unknown service",
			mutate:    func(c *Config) { c.Services = []Service{"cloudcomposer"} },
			wantField: "services",
			wantMsg:   "unknown service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := valid()
			tt.mutate(&c)

			err := c.Validate()
			if err == nil {
				t.Fatal("Validate() = nil, want error")
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("Validate() = %T, want *ValidationError", err)
			}
			found := false
			for _, p := range ve.Problems {
				if p.Field == tt.wantField && strings.Contains(p.Message, tt.wantMsg) {
					found = true
				}
			}
			if !found {
				t.Errorf("no problem for field %q containing %q; got: %v", tt.wantField, tt.wantMsg, err)
			}
		})
	}
}

// Non-loopback binding is allowed once explicitly confirmed.
func TestAllowRemotePermitsNonLoopback(t *testing.T) {
	t.Parallel()
	c := valid()
	c.BindAddress = "0.0.0.0"
	c.AllowRemote = true
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil with AllowRemote", err)
	}
}

// Port 0 means "OS-assigned", so several zero ports are not duplicates. This is
// what lets compatibility tests run in parallel.
func TestZeroPortsAreNotDuplicates(t *testing.T) {
	t.Parallel()
	c := valid()
	c.Endpoints = Endpoints{} // all zero
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil for all OS-assigned ports", err)
	}
}

func TestValidateReportsEveryProblemAtOnce(t *testing.T) {
	t.Parallel()
	c := valid()
	c.BindAddress = "not-an-ip"
	c.Mode = "nonsense"
	c.LogLevel = "chatty"
	c.ShutdownTimeout = 0

	err := c.Validate()
	if err == nil {
		t.Fatal("Validate() = nil, want error")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("Validate() = %T, want *ValidationError", err)
	}
	// Fixing configuration one restart at a time is miserable; all four
	// problems must surface together.
	if len(ve.Problems) != 4 {
		t.Errorf("got %d problems, want 4: %v", len(ve.Problems), err)
	}
	for _, want := range []string{"bindAddress", "mode", "logLevel", "shutdownTimeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}
}

func TestStateDirValidation(t *testing.T) {
	t.Parallel()

	t.Run("file where a directory is expected", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := valid()
		c.StateDir = path
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Validate() = %v, want 'not a directory'", err)
		}
	})

	t.Run("empty state dir is rejected", func(t *testing.T) {
		t.Parallel()
		c := valid()
		c.StateDir = ""
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "stateDir") {
			t.Fatalf("Validate() = %v, want a stateDir problem", err)
		}
	})

	t.Run("nonexistent directory is acceptable and created later", func(t *testing.T) {
		t.Parallel()
		c := valid()
		c.StateDir = filepath.Join(t.TempDir(), "does", "not", "exist")
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil for a not-yet-created directory", err)
		}
	})
}

// Pub/Sub must never be described as persistent: the upstream audit measured
// Google's emulator losing state across a restart even with --data-dir. The
// model is not allowed to express a guarantee the backend lacks.
func TestPubSubIsNeverPersistent(t *testing.T) {
	t.Parallel()
	if got := ServicePubSub.Persistence(); got != PersistenceNone {
		t.Errorf("ServicePubSub.Persistence() = %v, want %v", got, PersistenceNone)
	}
	c := valid()
	c.Mode = ModePersistent
	found := false
	for _, s := range c.EphemeralServices() {
		if s == ServicePubSub {
			found = true
		}
	}
	if !found {
		t.Error("EphemeralServices() omitted pubsub in persistent mode; its state does not survive restart")
	}
}

func TestEphemeralModeMakesEverythingEphemeral(t *testing.T) {
	t.Parallel()
	c := valid()
	c.Mode = ModeEphemeral
	if got, want := len(c.EphemeralServices()), len(AllServices()); got != want {
		t.Errorf("EphemeralServices() = %d services, want all %d in ephemeral mode", got, want)
	}
}

func TestInstanceScoping(t *testing.T) {
	t.Parallel()
	a, b := valid(), valid()
	a.Name, b.Name = "alpha", "beta"
	if a.ClusterName() == b.ClusterName() {
		t.Errorf("two instances share a cluster name: %s", a.ClusterName())
	}
	for _, c := range []Config{a, b, valid()} {
		if !strings.HasPrefix(c.ClusterName(), "cloudburrow") {
			t.Errorf("ClusterName() = %q, want a cloudburrow prefix so ownership is identifiable", c.ClusterName())
		}
	}
	if got := valid().ClusterName(); got != "cloudburrow" {
		t.Errorf("default ClusterName() = %q, want %q without a doubled prefix", got, "cloudburrow")
	}
	if a.KubeconfigPath() == b.KubeconfigPath() {
		t.Error("two instances share a kubeconfig path")
	}
	if a.OwnerLabels()["cloudburrow.dev/instance"] != "alpha" {
		t.Errorf("OwnerLabels() = %v, want the instance name", a.OwnerLabels())
	}
}

func TestNodeImageMustBePinned(t *testing.T) {
	t.Parallel()
	tests := []struct {
		image string
		ok    bool
	}{
		{"kindest/node:v1.36.4", true},
		{"kindest/node@sha256:" + strings.Repeat("a", 64), true},
		{"kindest/node:v1.36.4@sha256:" + strings.Repeat("a", 64), true}, // the default's form (#597)
		{DefaultNodeImage, true},
		{"kindest/node:v1.36.4@sha256:abc", false}, // a digest that is not one
		{"kindest/node", false},                    // mutable: resolves to latest
		{"kindest/node:", false},                   // empty tag
		{"", false},                                // unset
	}
	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			t.Parallel()
			c := valid()
			c.Cluster.NodeImage = tt.image
			err := c.Validate()
			if tt.ok && err != nil {
				t.Errorf("Validate() = %v, want nil for %q", err, tt.image)
			}
			if !tt.ok && err == nil {
				t.Errorf("Validate() = nil, want rejection of unpinned image %q", tt.image)
			}
		})
	}
}

func TestEnabledServicesIsDeterministic(t *testing.T) {
	t.Parallel()
	c := valid()
	c.Services = []Service{ServiceRun, ServiceStorage, ServiceTasks}
	want := []Service{ServiceStorage, ServiceTasks, ServiceRun}
	for i := 0; i < 20; i++ {
		got := c.EnabledServices()
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("EnabledServices() = %v, want %v", got, want)
			}
		}
	}
}

func TestDurationRoundTrip(t *testing.T) {
	t.Parallel()
	d := Duration(90 * time.Second)
	b, err := d.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"1m30s"` {
		t.Errorf("MarshalJSON() = %s, want \"1m30s\"", b)
	}
	var back Duration
	if err := back.UnmarshalJSON(b); err != nil {
		t.Fatal(err)
	}
	if back != d {
		t.Errorf("round trip = %s, want %s", back, d)
	}
}

// Optional services must be selectable but never started by default: a
// developer should not pay for databases they did not ask for.
func TestOptionalServicesAreOptIn(t *testing.T) {
	t.Parallel()
	defaults := valid().EnabledServices()
	for _, opt := range OptionalServices() {
		for _, d := range defaults {
			if d == opt {
				t.Errorf("%s is started by default; optional services must be opt-in", opt)
			}
		}
		if !opt.IsOptional() {
			t.Errorf("%s is not reported as optional", opt)
		}
	}

	c := valid()
	c.Services = []Service{ServiceStorage, ServiceFirestore, ServiceSpanner}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() rejected optional services: %v", err)
	}
	got := c.EnabledServices()
	if len(got) != 3 {
		t.Fatalf("EnabledServices() = %v, want 3", got)
	}
}

// Every optional emulator is in-memory, so none may be described as durable.
// TestEmulatorBackedOptionalServicesAreNeverPersistent keeps the durability
// model honest about what is behind each optional service.
//
// It used to assert that *every* optional service was in-memory, which was
// true while all four were Google emulators that are. Cloud SQL is not an
// emulator — Google publishes none — it is a real PostgreSQL, so it can
// genuinely keep its data and is given a volume to do it with. The rule is
// therefore about the backend, not about being optional.
func TestEmulatorBackedOptionalServicesAreNeverPersistent(t *testing.T) {
	t.Parallel()
	// Datastore is not here: its emulator has an on-disk store, and a
	// restart was measured to keep an entity (#307). Nor is Firestore: its
	// front exports the documents to a volume (#1615).
	emulatorBacked := []Service{
		ServiceBigtable, ServiceSpanner, ServiceBigQuery,
	}
	for _, opt := range emulatorBacked {
		if opt.Persistence() != PersistenceNone {
			t.Errorf("%s reports %v; these emulators are in-memory", opt, opt.Persistence())
		}
	}
	// And the one that is not emulator-backed must not be lumped in with
	// them: claiming a real database loses its data on restart would be as
	// wrong as claiming an in-memory emulator keeps it.
	if got := ServiceCloudSQL.Persistence(); got != PersistenceVolume {
		t.Errorf("cloudsql reports %v; it is a real PostgreSQL with a volume", got)
	}
	if got := ServiceDatastore.Persistence(); got != PersistenceVolume {
		t.Errorf("datastore reports %v; its on-disk store is on a volume in persistent mode", got)
	}
	if got := ServiceFirestore.Persistence(); got != PersistenceVolume {
		t.Errorf("firestore reports %v; its documents are exported to a volume in persistent mode", got)
	}

	c := valid()
	c.Mode = ModePersistent
	c.Services = emulatorBacked
	eph := c.EphemeralServices()
	if len(eph) != len(emulatorBacked) {
		t.Errorf("EphemeralServices() = %v; every emulator-backed service must be listed "+
			"even in persistent mode", eph)
	}
}

// TestDefaultProjectIsAlwaysAValidProjectID.
//
// The instance name used to be the default project unconditionally, and the two
// follow different rules. `up --name demo` started a healthy instance whose own
// default project every Cloud Run and Cloud Tasks call refused as a malformed
// resource name, with nothing pointing at the name as the cause (#255).
func TestDefaultProjectIsAlwaysAValidProjectID(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		// A name that already qualifies is used unchanged, which is what keeps
		// every instance that worked before working the same way.
		{"cloudburrow", "cloudburrow"},
		{"my-dev-box", "my-dev-box"},
		// Too short: the smallest change that qualifies, still recognisable.
		{"demo", "demo-local"},
		{"ci", "ci-local"},
		{"a", "a-local"},
		// Starts with a digit.
		{"1box", "cb-1box"},
		{"9", "cb-9-local"},
		// Too long: the instance-name rule allows 32, the project rule 30.
		{strings.Repeat("a", 31), strings.Repeat("a", 30)},
		{strings.Repeat("a", 32), strings.Repeat("a", 30)},
		// Truncation must not leave a trailing hyphen, which no project ID may end
		// with.
		{strings.Repeat("a", 29) + "-bc", strings.Repeat("a", 29)},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			cfg := valid()
			cfg.Name = c.name
			if err := cfg.Validate(); err != nil {
				t.Fatalf("the name itself is not a valid instance name, so the case is wrong: %v", err)
			}
			got := cfg.DefaultProject()
			if got != c.want {
				t.Errorf("DefaultProject() for %q = %q, want %q", c.name, got, c.want)
			}
			if !resource.ValidProjectID(got) {
				t.Errorf("DefaultProject() for %q = %q, which is not a valid project ID", c.name, got)
			}
			// Deterministic: the same name must always yield the same project,
			// or state written under one start is invisible to the next.
			if again := cfg.DefaultProject(); again != got {
				t.Errorf("DefaultProject() is not stable: %q then %q", got, again)
			}
		})
	}
}

// TestEveryAcceptedNameYieldsAProjectEveryServiceAccepts.
//
// The table above covers the shapes someone thought of. This covers the ones
// nobody did: every instance name Validate accepts, across the whole space of
// short names and a sample of long ones, must produce a project ID the shared
// resource rule accepts — because that rule is what Cloud Run and Cloud Tasks
// check every request against.
func TestEveryAcceptedNameYieldsAProjectEveryServiceAccepts(t *testing.T) {
	const alphabet = "abz09-"
	var names []string
	var grow func(prefix string, n int)
	grow = func(prefix string, n int) {
		if n == 0 {
			names = append(names, prefix)
			return
		}
		for _, r := range alphabet {
			grow(prefix+string(r), n-1)
		}
	}
	for n := 1; n <= 5; n++ {
		grow("", n)
	}
	// Long names at and around both limits, with hyphens where truncation cuts.
	for _, n := range []int{28, 29, 30, 31, 32} {
		names = append(names,
			strings.Repeat("a", n),
			"a"+strings.Repeat("-", n-2)+"b",
			"9"+strings.Repeat("a", n-1),
			strings.Repeat("ab-", n/3+1)[:n-1]+"z")
	}

	checked := 0
	for _, name := range names {
		cfg := valid()
		cfg.Name = name
		if cfg.Validate() != nil {
			continue // not an instance name anyone can start
		}
		checked++
		if p := cfg.DefaultProject(); !resource.ValidProjectID(p) {
			t.Errorf("instance name %q yields project %q, which services would refuse", name, p)
		}
	}
	if checked < 1000 {
		t.Fatalf("only %d accepted names were checked; the generator is not covering the space", checked)
	}
}

// TestAnExplicitProjectMustBeValid.
//
// An explicit project is refused at load, not at the first API call — which is
// where an invalid project used to surface, as a malformed resource name far
// from its cause.
func TestAnExplicitProjectMustBeValid(t *testing.T) {
	cfg := valid()
	cfg.Name = "demo"
	cfg.Project = "my-project-1"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a valid explicit project was refused: %v", err)
	}
	if got := cfg.DefaultProject(); got != "my-project-1" {
		t.Errorf("an explicit project did not win over the derived one: %q", got)
	}

	for _, bad := range []string{"demo", "1project", "Project-One", "trailing-", strings.Repeat("a", 31)} {
		cfg.Project = bad
		err := cfg.Validate()
		if err == nil {
			t.Errorf("explicit project %q was accepted", bad)
			continue
		}
		if !strings.Contains(err.Error(), "project") {
			t.Errorf("the refusal of %q does not name the field: %v", bad, err)
		}
	}
}

// An invalid log level is reported with the other problems, not on its own.
func TestInvalidLogLevelIsReportedWithOtherErrors(t *testing.T) {
	t.Parallel()
	c := valid()
	c.LogLevel = "loud"
	c.Mode = "sometimes"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "logLevel") || !strings.Contains(err.Error(), "mode") ||
		!strings.Contains(err.Error(), "trace, debug, info, warn, error") {
		t.Errorf("Validate = %v, want both problems, naming the levels", err)
	}
}
