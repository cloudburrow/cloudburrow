package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// The services an instance like demo runs: many more than the defaults.
var manyServices = []config.Service{
	config.ServiceStorage, config.ServicePubSub, config.ServiceTasks, config.ServiceRun, config.ServiceSecrets,
	config.ServiceFirestore, config.ServiceDatastore, config.ServiceBigtable, config.ServiceSpanner,
	config.ServiceCloudSQL, config.ServiceBigQuery, config.ServiceMemorystore, config.ServiceCloudSQLMySQL,
	config.ServiceScheduler, config.ServiceLogging, config.ServiceKMS,
}

// writeLiveRuntime records a running `up` for name in dir, as the runtime file
// a live up writes: this test process and its start time, the services it
// serves and the addresses it bound.
func writeLiveRuntime(t *testing.T, dir, name string, services []config.Service, endpoints map[string]string) {
	t.Helper()
	cfg, err := config.Load(config.Options{Args: []string{"--name", name, "--state-dir", dir}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(runtimeInfo{PID: os.Getpid(), ProcStart: selfStart(t), Control: "127.0.0.1:1",
		Services: services, Endpoints: endpoints})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimePath(cfg), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// `status --name x`, run without the --services `up` was given, lists every
// service the running instance serves, with its persistence and the address
// up bound, not the defaults its own flags select (#2333).
func TestStatusListsEveryServiceARunningInstanceServes(t *testing.T) {
	if len(manyServices) <= len(config.AllServices()) {
		t.Fatalf("the test needs more services than the %d defaults", len(config.AllServices()))
	}
	dir := t.TempDir()
	endpoints := map[string]string{}
	port := 27100
	for _, s := range manyServices {
		for _, e := range configuredEndpoints(config.Default(), s) {
			endpoints[e.name] = "127.0.0.1:" + strconv.Itoa(port)
			port++
		}
	}
	writeLiveRuntime(t, dir, "many", manyServices, endpoints)

	var out strings.Builder
	_ = runStatus([]string{"--name", "many", "--state-dir", dir}, &out, io.Discard)
	text := out.String()
	_, rest, ok := strings.Cut(text, "service persistence:\n")
	if !ok {
		t.Fatalf("no service persistence section:\n%s", text)
	}
	persist, eps, ok := strings.Cut(rest, "endpoints (as bound by the running `up`):\n")
	if !ok {
		t.Fatalf("no endpoints section for the running instance:\n%s", text)
	}
	for _, s := range manyServices {
		if !strings.Contains(persist, "  "+padRight(string(s), 16)+" ") {
			t.Errorf("service persistence does not list %s:\n%s", s, persist)
		}
	}
	for name, addr := range endpoints {
		if !strings.Contains(eps, "  "+padRight(name, 16)+" "+addr+"\n") {
			t.Errorf("endpoints do not list %s at %s:\n%s", name, addr, eps)
		}
	}
	if strings.Contains(eps, "as configured") {
		t.Errorf("an endpoint the running up recorded was reported as configured:\n%s", eps)
	}

	// --format json reads the same source.
	cfg, err := config.Load(config.Options{Args: []string{"--name", "many", "--state-dir", dir}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := buildStatusReport(cfg, liveStatus(cfg), "running", "")
	got := map[string]string{}
	for _, s := range r.Services {
		got[s.ID] = s.Endpoint
	}
	if len(got) != len(manyServices) {
		t.Errorf("status --format json lists %d services, want %d: %v", len(got), len(manyServices), got)
	}
	for _, s := range manyServices {
		if a, ok := got[string(s)]; !ok || a != endpoints[string(s)] {
			t.Errorf("status --format json: %s endpoint = %q (listed %v), want %q", s, a, ok, endpoints[string(s)])
		}
	}
}

// A running instance that serves fewer services than the defaults is listed
// as it is too: nothing it does not serve.
func TestStatusOmitsServicesARunningInstanceDoesNotServe(t *testing.T) {
	dir := t.TempDir()
	writeLiveRuntime(t, dir, "one", []config.Service{config.ServiceScheduler},
		map[string]string{"scheduler": "127.0.0.1:27199"})
	var out strings.Builder
	_ = runStatus([]string{"--name", "one", "--state-dir", dir}, &out, io.Discard)
	text := out.String()
	if !strings.Contains(text, "  scheduler        127.0.0.1:27199\n") {
		t.Errorf("status did not list the scheduler endpoint up bound:\n%s", text)
	}
	for _, s := range []string{"storage", "pubsub", "tasks", "run", "secretmanager"} {
		if strings.Contains(text, "  "+padRight(s, 16)+" ") {
			t.Errorf("status lists %s, which the running instance does not serve:\n%s", s, text)
		}
	}
}

func padRight(s string, n int) string { return fmt.Sprintf("%-*s", n, s) }
