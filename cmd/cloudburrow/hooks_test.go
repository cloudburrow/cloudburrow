package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

// eventLog records what happened in what order, across components and
// scripts.
type eventLog struct {
	mu     sync.Mutex
	events []string
	file   string
}

func (e *eventLog) add(s string) {
	e.mu.Lock()
	e.events = append(e.events, s)
	e.mu.Unlock()
}

// all merges the components' events with the lines scripts appended.
func (e *eventLog) all(t *testing.T) []string {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	b, _ := os.ReadFile(e.file)
	var out []string
	out = append(out, e.events...)
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// fakeCluster stands in for what the hooks depend on.
type orderedComponent struct {
	name string
	log  *eventLog
}

func (c orderedComponent) Name() string                { return c.name }
func (c orderedComponent) Start(context.Context) error { c.log.add(c.name + " started"); return nil }
func (c orderedComponent) Stop(context.Context) error {
	// Written to the same file the scripts write to, so one sequence holds
	// both, in the order they happened.
	f, _ := os.OpenFile(c.log.file, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	_, _ = f.WriteString(c.name + " stopped\n")
	_ = f.Close()
	return nil
}

func hookScript(t *testing.T, dir, stage, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, stage), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stage, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestHooksRunAfterStartupAndBeforeShutdown: ready.d runs once every other
// component has started and sees the instance's environment; shutdown.d runs
// before the cluster is stopped; init is a readiness component.
func TestHooksRunAfterStartupAndBeforeShutdown(t *testing.T) {
	dir := t.TempDir()
	log := &eventLog{file: filepath.Join(t.TempDir(), "events")}
	hookScript(t, dir, "ready.d", "10-ready.sh", `echo "ready hook saw $STORAGE_EMULATOR_HOST" >> `+log.file)
	hookScript(t, dir, "shutdown.d", "10-bye.sh", `echo "shutdown hook ran" >> `+log.file)

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Services = []config.Service{config.ServiceStorage}
	cfg.HooksDir = dir
	cfg.HookTimeout = config.Duration(10 * time.Second)
	live := func() map[string]string { return map[string]string{"storage": "127.0.0.1:43210"} }

	coord := lifecycle.New(10 * time.Second)
	coord.Register(orderedComponent{"cluster", log}, orderedComponent{"components", log},
		&hooksComponent{cfg: cfg, env: hookEnvironment(cfg, live, ""), out: &strings.Builder{}})
	if err := coord.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	names, ready := coord.SortedReady()
	if !strings.Contains(strings.Join(names, ","), "init") || !ready["init"] {
		t.Errorf("init is not a ready component: %v %v", names, ready)
	}
	if err := coord.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := strings.Join(log.all(t), "\n")
	want := strings.Join([]string{
		"cluster started", "components started",
		"ready hook saw http://127.0.0.1:43210",
		"shutdown hook ran", "components stopped", "cluster stopped",
	}, "\n")
	if got != want {
		t.Errorf("order:\n%s\nwant:\n%s", got, want)
	}
}

// A hooks directory that does not exist changes nothing.
func TestNoHooksDirectoryIsNoHooks(t *testing.T) {
	cfg := config.Default()
	cfg.HooksDir = filepath.Join(t.TempDir(), "absent")
	var out strings.Builder
	h := &hooksComponent{cfg: cfg, env: func() []string { return nil }, out: &out}
	if err := h.Start(context.Background()); err != nil || out.Len() != 0 {
		t.Errorf("an absent hooks directory printed %q (%v)", out.String(), err)
	}
}

// TestHookEnvironmentIsAllowListed: a hook sees the allow-list, what
// --hook-env names and the instance's variables, and nothing else of the
// shell `up` was started from (#598).
func TestHookEnvironmentIsAllowListed(t *testing.T) {
	t.Setenv("CB_TEST_SECRET_TOKEN", "leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "leak")
	t.Setenv("RUNNER_TEMP", "/runner/tmp")
	t.Setenv("LC_ALL", "C")
	t.Setenv("STORAGE_EMULATOR_HOST", "http://elsewhere:1")

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Services = []config.Service{config.ServiceStorage, config.ServiceBigQuery}
	cfg.HookEnv = []string{"RUNNER_TEMP"}
	live := func() map[string]string { return map[string]string{"storage": "127.0.0.1:43210"} }
	env := hookEnvironment(cfg, live, "/adc.json")()

	allowed := map[string]bool{"RUNNER_TEMP": true}
	for _, k := range hookEnvBase {
		allowed[k] = true
	}
	// What `env` exports (#3413, #3441): the gcloud credential and bq's
	// flags file too, so gcloud, bq and curl have the instance's credential.
	_, vars, err := exportedEnv(withLivePorts(cfg, live()), runtimeInfo{}, false)
	if err != nil {
		t.Fatal(err)
	}
	// And the gcloud refusals `env` exports (#1977).
	for _, v := range append(vars, gcloudRefusalVars(withLivePorts(cfg, live()), vars)...) {
		allowed[v.Name] = true
	}
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = v
		if !allowed[k] && !strings.HasPrefix(k, "LC_") {
			t.Errorf("a hook would see %s from the parent environment", k)
		}
	}
	if got["RUNNER_TEMP"] != "/runner/tmp" || got["LC_ALL"] != "C" || got["PATH"] == "" {
		t.Errorf("an allowed variable is missing: RUNNER_TEMP=%q LC_ALL=%q PATH=%q", got["RUNNER_TEMP"], got["LC_ALL"], got["PATH"])
	}
	if !strings.Contains(got["CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWS"], "/_cloudburrow/unserved/workflows/") {
		t.Errorf("a hook's gcloud would send workflows to Google: CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWS = %q", got["CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWS"])
	}
	for _, v := range vars {
		if got[v.Name] != v.Value {
			t.Errorf("a hook gets %s=%q, env exports %q", v.Name, got[v.Name], v.Value)
		}
	}
	for _, n := range []string{"CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE", "CLOUDSDK_AUTH_TOKEN_HOST", "BIGQUERYRC", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if got[n] == "" {
			t.Errorf("a hook gets no %s: gcloud, bq or a library in it would have no credential of the instance's", n)
		}
	}
	if got["STORAGE_EMULATOR_HOST"] != "http://127.0.0.1:43210" {
		t.Errorf("STORAGE_EMULATOR_HOST = %q, want the instance's", got["STORAGE_EMULATOR_HOST"])
	}
}
