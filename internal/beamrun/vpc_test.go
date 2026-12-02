package beamrun

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestVPCConf (#2266): the attachment's ranges and internal DNS names are
// written for cbvpc.py as "route" and "host" lines, and rewritten when
// they change (a VM made while the job runs).
func TestVPCConf(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	hosts := []string{"10.30.0.2 broker.us-central1-a.c.p.internal broker"}
	a := &VPCAttachment{Ranges: func() []string { return []string{"10.30.0.0/24"} },
		Hosts: func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(hosts) }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := vpcConf(ctx, dir, a); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "vpc", "conf"))
		return string(b)
	}
	if got, want := read(), "route 10.30.0.0/24\nhost 10.30.0.2 broker.us-central1-a.c.p.internal broker\n"; got != want {
		t.Fatalf("conf = %q, want %q", got, want)
	}
	mu.Lock()
	hosts = append(hosts, "10.30.0.3 late.us-central1-a.c.p.internal late")
	mu.Unlock()
	want := "route 10.30.0.0/24\nhost 10.30.0.2 broker.us-central1-a.c.p.internal broker\nhost 10.30.0.3 late.us-central1-a.c.p.internal late\n"
	for deadline := time.Now().Add(5 * time.Second); read() != want; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("conf = %q, want %q", read(), want)
		}
	}
}

// TestFlexServiceAccountOption (#2266): a launch's serviceAccountEmail is
// its program's runner option, so its job runs as the account.
func TestFlexServiceAccountOption(t *testing.T) {
	f := Flex{Project: "p", Location: "us-central1", JobName: "j", ServiceAccount: "w@p.iam.gserviceaccount.com"}
	if !slices.Contains(f.javaOptions(), "--serviceAccount=w@p.iam.gserviceaccount.com") {
		t.Errorf("javaOptions = %v", f.javaOptions())
	}
	if !slices.Contains(f.pythonOptions(), "--service_account_email=w@p.iam.gserviceaccount.com") {
		t.Errorf("pythonOptions = %v", f.pythonOptions())
	}
	f.ServiceAccount = ""
	for _, o := range append(f.javaOptions(), f.pythonOptions()...) {
		if o == "--serviceAccount=" || o == "--service_account_email=" {
			t.Errorf("an empty account is given: %v", o)
		}
	}
}

// TestVPCAssetWritten (#2266): cbvpc.py is among the assets a job's and a
// launch's directory gets, at the path startVPC runs.
func TestVPCAssetWritten(t *testing.T) {
	dir := t.TempDir()
	if err := writeAssets(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "py", "cbvpc.py")); err != nil {
		t.Fatal(err)
	}
}

// TestFlexWorkerOptions (#2266 round 4): the launch environment's
// machineType, numWorkers, workerZone and workerRegion reach the program
// as its SDK's runner options, as Google's launcher gives them; unset
// ones are not given.
func TestFlexWorkerOptions(t *testing.T) {
	f := Flex{Project: "p", Location: "us-central1", JobName: "j", MachineType: "n1-standard-4", NumWorkers: 2,
		WorkerZone: "us-central1-a", WorkerRegion: "us-central1"}
	for _, want := range []string{"--workerMachineType=n1-standard-4", "--numWorkers=2", "--workerZone=us-central1-a", "--workerRegion=us-central1"} {
		if !slices.Contains(f.javaOptions(), want) {
			t.Errorf("javaOptions = %v; want %s", f.javaOptions(), want)
		}
	}
	for _, want := range []string{"--machine_type=n1-standard-4", "--num_workers=2", "--worker_zone=us-central1-a", "--worker_region=us-central1"} {
		if !slices.Contains(f.pythonOptions(), want) {
			t.Errorf("pythonOptions = %v; want %s", f.pythonOptions(), want)
		}
	}
	for _, o := range append(Flex{JobName: "j"}.javaOptions(), Flex{JobName: "j"}.pythonOptions()...) {
		if strings.Contains(o, "achine") || strings.Contains(o, "orker") {
			t.Errorf("an unset worker option is given: %s", o)
		}
	}
}
