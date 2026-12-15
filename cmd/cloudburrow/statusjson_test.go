package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

func goldenConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load(config.Options{
		Args:   []string{"--name", "golden", "--state-dir", t.TempDir(), "--services", "storage,pubsub,tasks,secretmanager,bigquery"},
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func goldenCase(t *testing.T, name string, r statusReport, code int) {
	t.Helper()
	var out bytes.Buffer
	err := writeStatusJSON(&out, r, code)
	// The pins are replaced by placeholders, so a release that bumps one
	// does not read as a change of shape.
	got := bytes.ReplaceAll(bytes.ReplaceAll(out.Bytes(),
		[]byte(components.KnativeVersion), []byte("<pinned knative>")),
		[]byte(config.DefaultNodeImage), []byte("<pinned node image>"))
	path := filepath.Join("testdata", "status_"+name+".golden.json")
	if *updateGolden {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("%v (run go test -update to create it)", rerr)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: the report changed shape. If deliberate, bump statusSchemaVersion and run -update.\ngot:\n%s\nwant:\n%s",
			name, got, want)
	}
	var exit *exitError
	switch {
	case code == statusExitReady && err != nil:
		t.Errorf("%s: a ready report returned %v", name, err)
	case code != statusExitReady && (!errors.As(err, &exit) || exit.code != code || !exit.quiet):
		t.Errorf("%s: returned %v, want a quiet exit %d", name, err, code)
	}
}

// TestStatusJSONGolden pins the schema, schema_version included, in each
// state a caller branches on, with the exit status each maps to.
func TestStatusJSONGolden(t *testing.T) {
	cfg := goldenConfig(t)
	live := func(rd *readiness) *liveState {
		return &liveState{info: runtimeInfo{PID: 4242, Control: "127.0.0.1:49152", Endpoints: map[string]string{
			"control": "127.0.0.1:49152", "console": "127.0.0.1:9090", "storage": "127.0.0.1:49153", "pubsub": "127.0.0.1:49154",
			"tasks": "127.0.0.1:9003", "secretmanager": "127.0.0.1:9004", "bigquery": "127.0.0.1:9014",
		}}, readiness: rd}
	}
	for _, c := range []struct {
		name string
		live *liveState
		code int
	}{
		{"not_running", nil, statusExitNotRunning},
		{"starting", live(&readiness{State: "starting", Components: map[string]bool{
			"control": true, "cluster": true, "components": false, "forward:storage": false, "tasks": true, "secretmanager": true,
		}}), statusExitNotReady},
		{"failed", live(&readiness{State: "failed", Error: "components: pubsub did not become ready", Components: map[string]bool{
			"control": true, "cluster": true, "components": false,
		}}), statusExitNotReady},
		{"ready", live(&readiness{Ready: true, State: "running", Components: map[string]bool{
			"control": true, "cluster": true, "components": true, "forward:storage": true, "storage-image": true,
			"forward:pubsub": true, "tasks": true, "secretmanager": true, "forward:bigquery": true, "forward:bigquery-storage": true,
		}}), statusExitReady},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := "running"
			if c.live == nil {
				state = "stopped"
			}
			r, code := buildStatusReport(cfg, c.live, state, "")
			if c.live != nil {
				// A running cluster's stamp (#601), as runStatusJSON reads it.
				r.Cluster.Versions = stampVersions(cluster.Stamp{Present: true, CLIVersion: "v0.9.0",
					NodeImage: config.DefaultNodeImage, KnativeVersion: components.KnativeVersion})
			}
			if code != c.code {
				t.Errorf("exit status %d, want %d", code, c.code)
			}
			goldenCase(t, c.name, r, code)
		})
	}
}

// A service is only as ready as the components it depends on, and says which
// one it is waiting for.
func TestStatusJSONNamesWhatAServiceIsWaitingFor(t *testing.T) {
	cfg := goldenConfig(t)
	r, _ := buildStatusReport(cfg, &liveState{info: runtimeInfo{PID: 1, Control: "x"}, readiness: &readiness{
		State: "starting", Components: map[string]bool{"cluster": true, "components": true, "forward:storage": true, "storage-image": false, "tasks": true},
	}}, "running", "")
	byID := map[string]statusService{}
	for _, s := range r.Services {
		byID[s.ID] = s
	}
	if s := byID["storage"]; s.Ready || s.Reason != "not ready: storage-image" {
		t.Errorf("storage = %+v, want not ready, waiting for storage-image", s)
	}
	if s := byID["tasks"]; !s.Ready {
		t.Errorf("tasks = %+v, want ready", s)
	}
}

// The human form is unchanged by default: the same lines, and --format text
// is the same as no flag at all.
func TestStatusHumanOutputIsUnchangedByDefault(t *testing.T) {
	dir := t.TempDir()
	args := []string{"--name", "human", "--state-dir", dir}
	var plain, text strings.Builder
	_ = runStatus(args, &plain, &strings.Builder{})
	_ = runStatus(append([]string{"--format", "text"}, args...), &text, &strings.Builder{})
	if plain.String() != text.String() {
		t.Errorf("--format text differs from the default:\n%s\n---\n%s", plain.String(), text.String())
	}
	for _, want := range []string{"instance:   human\n", "project:    ", "service persistence:\n", "endpoints (as configured):\n"} {
		if !strings.Contains(plain.String(), want) {
			t.Errorf("the human output lost %q:\n%s", want, plain.String())
		}
	}
	if strings.Contains(plain.String(), "schema_version") {
		t.Error("the default output is JSON")
	}
	if err := runStatus(append([]string{"--format", "yaml"}, args...), &strings.Builder{}, &strings.Builder{}); !errors.Is(err, errUsage) {
		t.Errorf("--format yaml returned %v, want a usage error", err)
	}
}

// Persistence is what this instance keeps: volume only in persistent mode.
func TestStatusPersistenceFollowsTheMode(t *testing.T) {
	for mode, want := range map[config.Mode]string{config.ModePersistent: "volume", config.ModeEphemeral: "none"} {
		cfg := config.Default()
		cfg.Mode = mode
		cfg.StateDir = t.TempDir()
		cfg.Services = []config.Service{config.ServiceStorage, config.ServiceDatastore}
		r, _ := buildStatusReport(cfg, nil, "unknown", "")
		for _, s := range r.Services {
			if s.ID == "datastore" && s.Persistence != want {
				t.Errorf("%s mode: datastore persistence = %q, want %q", mode, s.Persistence, want)
			}
		}
	}
}

// The ready line lists the components that took at least a second, slowest
// first by their exact time, and shows each rounded to the second. The timings
// are fixed rather than measured, so a loaded runner cannot reorder two
// components that both round to 1s (#2995).
func TestReadySummaryListsTheSlowComponents(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	order := []string{"cluster", "fast", "components"}
	timings := map[string]lifecycle.Timing{
		"cluster":    {StartedAt: t0, ReadyAfter: 1100 * time.Millisecond},
		"fast":       {StartedAt: t0.Add(1100 * time.Millisecond)},
		"components": {StartedAt: t0.Add(1100 * time.Millisecond), ReadyAfter: 1200 * time.Millisecond},
	}
	if got, want := formatReadySummary(order, timings), "ready in 2s: components 1s, cluster 1s"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

// Ordering is by exact duration, then start order for exact ties; the total
// spans the earliest start to the latest ready, so components that start
// together count once.
func TestReadySummaryOrderIsDeterministic(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		name    string
		order   []string
		timings map[string]lifecycle.Timing
		want    string
	}{
		{"exact tie keeps start order", []string{"b", "a"}, map[string]lifecycle.Timing{
			"b": {StartedAt: t0, ReadyAfter: 3 * time.Second},
			"a": {StartedAt: t0, ReadyAfter: 3 * time.Second},
		}, "ready in 3s: b 3s, a 3s"},
		{"slower later component comes first", []string{"a", "b", "c"}, map[string]lifecycle.Timing{
			"a": {StartedAt: t0, ReadyAfter: 1400 * time.Millisecond},
			"b": {StartedAt: t0, ReadyAfter: 1499 * time.Millisecond},
			"c": {StartedAt: t0, ReadyAfter: 5 * time.Second},
		}, "ready in 5s: c 5s, b 1s, a 1s"},
		{"under a second is left out", []string{"x"}, map[string]lifecycle.Timing{
			"x": {StartedAt: t0, ReadyAfter: 999 * time.Millisecond},
		}, "ready in 1s"},
	} {
		if got := formatReadySummary(c.order, c.timings); got != c.want {
			t.Errorf("%s: summary = %q, want %q", c.name, got, c.want)
		}
	}
}

// readySummary reads the coordinator's own timings: components that are
// ready at once take under a second and are not listed.
func TestReadySummaryReadsTheCoordinator(t *testing.T) {
	c := lifecycle.New(time.Second)
	c.Register(instant{"cluster"}, instant{"components"})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readySummary(c); !strings.HasPrefix(got, "ready in ") || strings.Contains(got, ":") {
		t.Errorf("summary = %q, want a total and no component listed", got)
	}
}

type instant struct{ name string }

func (s instant) Name() string                { return s.name }
func (s instant) Start(context.Context) error { return nil }
func (s instant) Stop(context.Context) error  { return nil }

// Storage waits for its image and its tunnel (#518, #519), never for a
// storage-notify component, which no longer exists.
func TestStatusJSONStorageComponents(t *testing.T) {
	storage := func(comps map[string]bool) statusService {
		t.Helper()
		r, _ := buildStatusReport(goldenConfig(t), &liveState{info: runtimeInfo{PID: 1, Control: "x"},
			readiness: &readiness{State: "starting", Components: comps}}, "running", "")
		for _, s := range r.Services {
			if s.ID == "storage" {
				return s
			}
		}
		t.Fatal("no storage service in the report")
		return statusService{}
	}
	if s := storage(map[string]bool{"cluster": true, "storage-image": false, "components": true, "forward:storage": true}); s.Ready || s.Reason != "not ready: storage-image" {
		t.Errorf("storage before its image = %+v, want waiting for storage-image", s)
	}
	if s := storage(map[string]bool{"cluster": true, "storage-image": true, "components": true, "forward:storage": true}); !s.Ready {
		t.Errorf("storage with its image, Deployment and tunnel = %+v, want ready", s)
	}
	for _, c := range componentsOf(config.ServiceStorage) {
		if c == "storage-notify" {
			t.Error("storage depends on storage-notify")
		}
	}
}

// The human status says what the cluster is stamped with and what the next
// `up` does about a difference from the pins (#601).
func TestStatusPrintsStampedVersions(t *testing.T) {
	t.Parallel()
	cfg := goldenConfig(t)
	for _, c := range []struct {
		name  string
		stamp cluster.Stamp
		want  []string
	}{
		{"unstamped", cluster.Stamp{}, []string{"not recorded", "the next `up` records it"}},
		{"current", cluster.Stamp{Present: true, CLIVersion: "v0.9.0", NodeImage: cfg.Cluster.NodeImage, KnativeVersion: components.KnativeVersion},
			[]string{"stamped by cloudburrow v0.9.0", cfg.Cluster.NodeImage, components.KnativeVersion}},
		{"drifted", cluster.Stamp{Present: true, NodeImage: "kindest/node:v1.30.0", KnativeVersion: "knative-v1.22.0"},
			[]string{"`up` refuses until `cloudburrow delete`", "`up` with run enabled applies it in place"}},
		{"newer knative", cluster.Stamp{Present: true, KnativeVersion: "knative-v9.0.0"},
			[]string{"refuses to downgrade it"}},
	} {
		var out bytes.Buffer
		printStampedVersions(&out, cfg, c.stamp)
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s: output lacks %q:\n%s", c.name, w, out.String())
			}
		}
		if c.name == "current" && strings.Contains(out.String(), "differs") {
			t.Errorf("current: reported a difference:\n%s", out.String())
		}
	}
}

// Cloud Run waits for Knative, which installs in the background beside the
// backends and is ready as its own component (#1588).
func TestStatusJSONRunWaitsForKnative(t *testing.T) {
	cfg, err := config.Load(config.Options{
		Args:   []string{"--name", "golden", "--state-dir", t.TempDir(), "--services", "run"},
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	run := func(comps map[string]bool) statusService {
		t.Helper()
		r, _ := buildStatusReport(cfg, &liveState{info: runtimeInfo{PID: 1, Control: "x"},
			readiness: &readiness{State: "starting", Components: comps}}, "running", "")
		for _, s := range r.Services {
			if s.ID == "run" {
				return s
			}
		}
		t.Fatal("no run service in the report")
		return statusService{}
	}
	if s := run(map[string]bool{"cluster": true, "components": true, "knative": false, "run": true}); s.Ready || s.Reason != "not ready: knative" {
		t.Errorf("run before Knative = %+v, want waiting for knative", s)
	}
	if s := run(map[string]bool{"cluster": true, "components": true, "knative": true, "run": true}); !s.Ready {
		t.Errorf("run with Knative = %+v, want ready", s)
	}
}

// Every service waits for a created cluster's nodes to be Ready, which
// `kind create --wait` covered when it was part of the cluster (#1588).
func TestStatusJSONWaitsForTheClusterNodes(t *testing.T) {
	cfg, err := config.Load(config.Options{
		Args:   []string{"--name", "golden", "--state-dir", t.TempDir(), "--services", "storage,tasks"},
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	report := func(comps map[string]bool) map[string]statusService {
		r, _ := buildStatusReport(cfg, &liveState{info: runtimeInfo{PID: 1, Control: "x"},
			readiness: &readiness{State: "starting", Components: comps}}, "running", "")
		m := map[string]statusService{}
		for _, s := range r.Services {
			m[s.ID] = s
		}
		return m
	}
	all := map[string]bool{"cluster": true, "cluster-nodes": false, "storage-image": true, "components": true, "forward:storage": true, "tasks": true}
	for id, s := range report(all) {
		if s.Ready || !strings.Contains(s.Reason, "cluster-nodes") {
			t.Errorf("%s before the nodes are Ready = %+v, want waiting for cluster-nodes", id, s)
		}
	}
	all["cluster-nodes"] = true
	for id, s := range report(all) {
		if !s.Ready {
			t.Errorf("%s with the nodes Ready = %+v, want ready", id, s)
		}
	}
}
