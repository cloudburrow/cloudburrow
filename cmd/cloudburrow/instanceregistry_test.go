package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// registryDir points the registry at a directory of the test's own.
func registryDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv(instanceRegistryEnv, d)
	return d
}

func loadCfg(t *testing.T, args ...string) config.Config {
	t.Helper()
	cfg, err := config.Load(config.Options{Args: args})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestStopByNameFindsUpInAnotherStateDir is #2576: an up started with
// --state-dir is found by `stop --name` without it, through the registry,
// and stopped; the default state directory had nothing of it.
func TestStopByNameFindsUpInAnotherStateDir(t *testing.T) {
	reg := registryDir(t)
	t.Setenv(fakeUpEnv, "200ms")
	stateDir := t.TempDir()
	name := "reg-stop"
	upArgs := []string{"--name", name, "--state-dir", stateDir, "--port-control", "0"}
	var out, errOut strings.Builder
	if err := runDetached(upArgs, 20*time.Second, false, &out, &errOut); err != nil {
		t.Fatalf("up --detach: %v\n%s%s", err, out.String(), errOut.String())
	}
	info, ok := running(loadCfg(t, upArgs...))
	if !ok {
		t.Fatal("no running instance after up --detach")
	}
	t.Cleanup(func() { _ = syscall.Kill(info.PID, syscall.SIGKILL) })
	e, ok := registeredUp(name)
	if !ok || e.PID != info.PID || e.StateDir != stateDir {
		t.Fatalf("the registry has %+v, want pid %d in %s", e, info.PID, stateDir)
	}

	// `stop --name` as the issue ran it: no --state-dir. The registry is
	// all that names the up's directory.
	args := []string{"--name", name}
	cfg := loadCfg(t, args...)
	if cfg.StateDir == stateDir || cfg.Source.StateDirSet {
		t.Fatalf("the test's stop has the up's state directory already: %s", cfg.StateDir)
	}
	out.Reset()
	found, err := locateInstance(args, cfg, "stop", &out, &errOut)
	if err != nil || found.StateDir != stateDir || found.Name != name {
		t.Fatalf("locateInstance = %s, %v", found.StateDir, err)
	}
	if !strings.Contains(out.String(), "runs with state directory "+stateDir) {
		t.Errorf("locateInstance said %q", out.String())
	}
	if err := stopRunning(found, &out); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if isOurUp(info) {
		t.Fatal("the up survived stop --name")
	}
	if _, err := os.Stat(filepath.Join(reg, name+".json")); !os.IsNotExist(err) {
		t.Errorf("the registry entry outlived the up: %v", err)
	}
}

// A --state-dir that is not the up's refuses, and touches nothing: the up
// still runs and its entry stays.
func TestStopRefusesAnotherStateDirThanTheUps(t *testing.T) {
	registryDir(t)
	t.Setenv(fakeUpEnv, "200ms")
	stateDir := t.TempDir()
	name := "reg-refuse"
	upArgs := []string{"--name", name, "--state-dir", stateDir, "--port-control", "0"}
	var out, errOut strings.Builder
	if err := runDetached(upArgs, 20*time.Second, false, &out, &errOut); err != nil {
		t.Fatalf("up --detach: %v\n%s%s", err, out.String(), errOut.String())
	}
	info, _ := running(loadCfg(t, upArgs...))
	t.Cleanup(func() { _ = syscall.Kill(info.PID, syscall.SIGKILL) })

	other := t.TempDir()
	args := []string{"--name", name, "--state-dir", other}
	for _, verb := range []string{"stop", "delete"} {
		_, err := locateInstance(args, loadCfg(t, args...), verb, &out, &errOut)
		if !errors.Is(err, errElsewhere) || !strings.Contains(err.Error(), "--state-dir "+stateDir) ||
			!strings.Contains(err.Error(), "cloudburrow "+verb) || !strings.Contains(err.Error(), "Nothing was stopped") {
			t.Errorf("%s with another --state-dir = %v", verb, err)
		}
	}
	// And through runStop and runDelete themselves, before anything.
	if err := runStop(args, &out, &errOut); !errors.Is(err, errElsewhere) {
		t.Errorf("runStop = %v", err)
	}
	if err := runDelete(args, &out, &errOut); !errors.Is(err, errElsewhere) {
		t.Errorf("runDelete = %v", err)
	}
	if !isOurUp(info) {
		t.Fatal("a refused stop stopped the up")
	}
	if _, ok := registeredUp(name); !ok {
		t.Error("a refused stop removed the registry entry")
	}
	// The up's own directory still works.
	if err := stopRunning(loadCfg(t, upArgs...), &out); err != nil || isOurUp(info) {
		t.Errorf("stop with the up's --state-dir: %v", err)
	}
}

// An entry whose up is gone is stale: removed, and the instance is
// treated as not running anywhere.
func TestRegistryStaleEntry(t *testing.T) {
	reg := registryDir(t)
	cfg := loadCfg(t, "--name", "reg-stale", "--state-dir", t.TempDir())
	if err := registerInstance(cfg, runtimeInfo{PID: 999999, ProcStart: "never", Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, ok := registeredUp("reg-stale"); ok {
		t.Fatal("a dead up's entry was taken as running")
	}
	if _, err := os.Stat(filepath.Join(reg, "reg-stale.json")); !os.IsNotExist(err) {
		t.Errorf("the stale entry was left: %v", err)
	}
	args := []string{"--name", "reg-stale"}
	got, err := locateInstance(args, loadCfg(t, args...), "stop", &strings.Builder{}, &strings.Builder{})
	if err != nil || got.StateDir != loadCfg(t, args...).StateDir {
		t.Errorf("locateInstance with a stale entry = %s, %v", got.StateDir, err)
	}
}

// A live up's entry is never replaced by another up of the same name, and
// only its own up removes it.
func TestRegistryKeepsLiveEntry(t *testing.T) {
	registryDir(t)
	self, _ := procStartTime(os.Getpid())
	a := loadCfg(t, "--name", "reg-live", "--state-dir", t.TempDir())
	b := loadCfg(t, "--name", "reg-live", "--state-dir", t.TempDir())
	if err := registerInstance(a, runtimeInfo{PID: os.Getpid(), ProcStart: self}); err != nil {
		t.Fatal(err)
	}
	if err := registerInstance(b, runtimeInfo{PID: 999999, ProcStart: "other"}); err != nil {
		t.Fatal(err)
	}
	unregisterInstance(b, 999999)
	if e, ok := registeredUp("reg-live"); !ok || e.StateDir != a.StateDir {
		t.Errorf("entry %+v, want the live up's in %s", e, a.StateDir)
	}
	unregisterInstance(a, os.Getpid())
	if _, ok := readRegistry("reg-live"); ok {
		t.Error("the up's own unregister left its entry")
	}
}

// An up the registry does not know (a CLI before #2576), with another
// state directory, makes stop refuse; one in the command's own state
// directory, another instance's, or not an up, does not.
func TestStopRefusesUnregisteredUp(t *testing.T) {
	registryDir(t)
	old := listProcesses
	t.Cleanup(func() { listProcesses = old })
	cfg := loadCfg(t, "--name", "w2576")
	elsewhere := t.TempDir()
	for _, tt := range []struct {
		name   string
		procs  []process
		refuse bool
		dir    string
	}{
		{"other state dir", []process{{4242, []string{"/usr/local/bin/cloudburrow", "up", "--name", "w2576", "--state-dir", elsewhere, "-detach"}}}, true, elsewhere},
		{"equals form", []process{{4242, []string{"cloudburrow", "up", "-name=w2576", "--state-dir=" + elsewhere}}}, true, elsewhere},
		{"relative state dir", []process{{4242, []string{"cloudburrow", "up", "--name", "w2576", "--state-dir", "st"}}}, true, ""},
		{"default state dir", []process{{4242, []string{"cloudburrow", "up", "--name", "w2576"}}}, false, ""},
		{"same state dir", []process{{4242, []string{"cloudburrow", "up", "--name", "w2576", "--state-dir", cfg.StateDir}}}, false, ""},
		{"another instance", []process{{4242, []string{"cloudburrow", "up", "--name", "w9", "--state-dir", elsewhere}}}, false, ""},
		{"not up", []process{{4242, []string{"cloudburrow", "status", "--name", "w2576", "--state-dir", elsewhere}}}, false, ""},
		{"not cloudburrow", []process{{4242, []string{"vim", "up", "--name", "w2576", "--state-dir", elsewhere}}}, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listProcesses = func() ([]process, error) { return tt.procs, nil }
			_, err := locateInstance([]string{"--name", "w2576"}, cfg, "stop", &strings.Builder{}, &strings.Builder{})
			if got := errors.Is(err, errElsewhere); got != tt.refuse {
				t.Fatalf("locateInstance = %v, refuse %v", err, tt.refuse)
			}
			if tt.refuse && (!strings.Contains(err.Error(), "pid 4242") || tt.dir != "" && !strings.Contains(err.Error(), tt.dir)) {
				t.Errorf("refusal %q names neither the pid nor %q", err, tt.dir)
			}
		})
	}
	// With --state-dir given, an up with none (the default) is elsewhere.
	given := loadCfg(t, "--name", "w2576", "--state-dir", elsewhere)
	listProcesses = func() ([]process, error) {
		return []process{{4242, []string{"cloudburrow", "up", "--name", "w2576"}}}, nil
	}
	if _, err := locateInstance([]string{"--name", "w2576", "--state-dir", elsewhere}, given, "stop", &strings.Builder{}, &strings.Builder{}); !errors.Is(err, errElsewhere) {
		t.Errorf("an up in the default state directory, stop given another: %v", err)
	}
}

// The configuration records whether the state directory was set.
func TestStateDirSet(t *testing.T) {
	if loadCfg(t, "--name", "x").Source.StateDirSet {
		t.Error("a default state directory counts as set")
	}
	if !loadCfg(t, "--name", "x", "--state-dir", t.TempDir()).Source.StateDirSet {
		t.Error("--state-dir does not count as set")
	}
	t.Setenv(config.EnvPrefix+"STATE_DIR", t.TempDir())
	if !loadCfg(t, "--name", "x").Source.StateDirSet {
		t.Error("CLOUDBURROW_STATE_DIR does not count as set")
	}
}
