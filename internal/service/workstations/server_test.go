package workstations

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"github.com/gorilla/websocket"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// ---- fakes ----

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeBackend struct {
	mu      sync.Mutex
	running map[string]Spec
	disks   map[string]bool
	deleted []string
	short   *ShortageError
	// cores is how many CPUs the host has free; 0 is unlimited.
	cores   int
	started []Spec
	// target is what Dial connects to.
	target string
}

func newFake() *fakeBackend {
	return &fakeBackend{running: map[string]Spec{}, disks: map[string]bool{}}
}

func (f *fakeBackend) Start(ctx context.Context, sp Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.short != nil {
		return f.short
	}
	if f.cores > 0 {
		used := 0
		for _, r := range f.running {
			used += r.Machine.CPUs
		}
		if used+sp.Machine.CPUs > f.cores {
			return &ShortageError{Resource: "cpu", Detail: "0/1 nodes are available: 1 Insufficient cpu."}
		}
	}
	f.running[sp.Key] = sp
	if sp.DiskKey != "" {
		f.disks[sp.DiskKey] = true
	}
	f.started = append(f.started, sp)
	return ctx.Err()
}

func (f *fakeBackend) Stop(_ context.Context, key string) error {
	f.mu.Lock()
	delete(f.running, key)
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) Running(_ context.Context, key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.running[key]
	return ok, nil
}

func (f *fakeBackend) DeleteDisk(_ context.Context, d string) error {
	f.mu.Lock()
	delete(f.disks, d)
	f.deleted = append(f.deleted, d)
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) Dial(ctx context.Context, key string, port int) (net.Conn, error) {
	f.mu.Lock()
	_, ok := f.running[key]
	target := f.target
	f.mu.Unlock()
	if !ok {
		return nil, ErrNotRunning
	}
	if target == "" {
		return nil, errors.New("nothing listens")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", target)
}

const (
	loc     = "us-central1"
	parent  = "projects/p/locations/" + loc
	cluster = parent + "/workstationClusters/c1"
	config  = cluster + "/workstationConfigs/cfg"
	ws      = config + "/workstations/w1"
)

type env struct {
	s   *Server
	b   *fakeBackend
	clk *clock
	gw  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{b: newFake(), clk: &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}, gw: HostDomain + ":26443"}
	s, err := NewServer(filepath.Join(t.TempDir(), "workstations.json"), Options{Now: e.clk.now, Backend: e.b,
		Gateway: func() string { return e.gw }})
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	t.Cleanup(s.Close)
	return e
}

func ctx() context.Context { return context.Background() }

// wait waits for op and returns its final form.
func (e *env) wait(t *testing.T) func(*longrunningpb.Operation, error) *longrunningpb.Operation {
	return func(op *longrunningpb.Operation, err error) *longrunningpb.Operation {
		t.Helper()
		return e.waitOp(t, op, err)
	}
}

func (e *env) waitOp(t *testing.T, op *longrunningpb.Operation, err error) *longrunningpb.Operation {
	t.Helper()
	if err != nil {
		t.Fatalf("operation: %v", err)
	}
	e.s.Wait()
	got, err := e.s.Operation(op.GetName())
	if err != nil {
		if op.GetDone() {
			return op
		}
		t.Fatal(err)
	}
	if !got.GetDone() {
		t.Fatalf("operation %s not done", op.GetName())
	}
	return got
}

func (e *env) ok(t *testing.T) func(*longrunningpb.Operation, error) *longrunningpb.Operation {
	return func(op *longrunningpb.Operation, err error) *longrunningpb.Operation {
		t.Helper()
		return e.okOp(t, op, err)
	}
}

func (e *env) okOp(t *testing.T, op *longrunningpb.Operation, err error) *longrunningpb.Operation {
	t.Helper()
	got := e.waitOp(t, op, err)
	if got.GetError() != nil {
		t.Fatalf("operation failed: %v", got.GetError())
	}
	return got
}

func (e *env) setup(t *testing.T, cfg *pb.WorkstationConfig) {
	t.Helper()
	e.ok(t)(e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: "c1",
		WorkstationCluster: &pb.WorkstationCluster{}}))
	if cfg == nil {
		cfg = &pb.WorkstationConfig{}
	}
	e.ok(t)(e.s.CreateWorkstationConfig(ctx(), &pb.CreateWorkstationConfigRequest{Parent: cluster, WorkstationConfigId: "cfg",
		WorkstationConfig: cfg}))
	e.ok(t)(e.s.CreateWorkstation(ctx(), &pb.CreateWorkstationRequest{Parent: config, WorkstationId: "w1", Workstation: &pb.Workstation{}}))
}

func code(err error) codes.Code { return status.Code(apierror.Wrap(err)) }

func wantCode(t *testing.T, err error, c codes.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want %v", c)
	}
	if got := apierror.From(err).Code; got != c {
		t.Fatalf("got %v (%v), want %v", got, err, c)
	}
}

// ---- machine types ----

func TestMachineTypes(t *testing.T) {
	for name, want := range map[string][2]int{
		"e2-standard-4": {4, 16 * 1024}, "e2-standard-8": {8, 32 * 1024}, "n2-standard-16": {16, 64 * 1024},
		"e2-medium": {2, 4 * 1024}, "e2-highmem-2": {2, 16 * 1024}, "n1-standard-1": {1, 3840},
		"c4-standard-8": {8, 30 * 1024}, "c4-highmem-2": {2, 15 * 1024},
	} {
		mt, ok := LookupMachineType(name)
		if !ok || mt.CPUs != want[0] || mt.MemoryMiB != want[1] {
			t.Errorf("%s = %+v %v, want %d vCPUs %d MiB", name, mt, ok, want[0], want[1])
		}
	}
	if _, ok := LookupMachineType("e2-standard-3"); ok {
		t.Error("e2-standard-3 accepted")
	}
	if mt, _ := LookupMachineType("a2-highgpu-1g"); mt.GPUs != 1 {
		t.Errorf("a2-highgpu-1g GPUs = %d", mt.GPUs)
	}
}

// ---- clusters ----

func TestClusterCRUD(t *testing.T) {
	e := newEnv(t)
	op := e.ok(t)(e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: "c1",
		WorkstationCluster: &pb.WorkstationCluster{DisplayName: "one", Labels: map[string]string{"a": "b"}}}))
	var c pb.WorkstationCluster
	if err := op.GetResponse().UnmarshalTo(&c); err != nil {
		t.Fatal(err)
	}
	if c.GetName() != cluster || c.GetUid() == "" || c.GetEtag() == "" || c.GetCreateTime() == nil {
		t.Fatalf("created %v", &c)
	}
	_, err := e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: "c1",
		WorkstationCluster: &pb.WorkstationCluster{}})
	wantCode(t, err, codes.AlreadyExists)
	for _, bad := range []string{"", "1abc", "Abc", "a_b", "abc-", strings.Repeat("a", 64)} {
		_, err := e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: bad,
			WorkstationCluster: &pb.WorkstationCluster{}})
		wantCode(t, err, codes.InvalidArgument)
	}
	_, err = e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: "projects/p/locations/mars", WorkstationClusterId: "x",
		WorkstationCluster: &pb.WorkstationCluster{}})
	wantCode(t, err, codes.InvalidArgument)

	l, err := e.s.ListWorkstationClusters(ctx(), &pb.ListWorkstationClustersRequest{Parent: parent})
	if err != nil || len(l.GetWorkstationClusters()) != 1 {
		t.Fatalf("list %v %v", l, err)
	}
	// Update: display name, with the etag; a stale etag is ABORTED.
	upd := &pb.WorkstationCluster{Name: cluster, DisplayName: "two", Etag: c.GetEtag()}
	e.ok(t)(e.s.UpdateWorkstationCluster(ctx(), &pb.UpdateWorkstationClusterRequest{WorkstationCluster: upd,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"displayName"}}}))
	_, err = e.s.UpdateWorkstationCluster(ctx(), &pb.UpdateWorkstationClusterRequest{WorkstationCluster: upd,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	wantCode(t, err, codes.Aborted)
	got, _ := e.s.GetWorkstationCluster(ctx(), &pb.GetWorkstationClusterRequest{Name: cluster})
	if got.GetDisplayName() != "two" || got.GetLabels()["a"] != "b" {
		t.Fatalf("updated %v", got)
	}
	_, err = e.s.UpdateWorkstationCluster(ctx(), &pb.UpdateWorkstationClusterRequest{WorkstationCluster: &pb.WorkstationCluster{Name: cluster, Network: "x"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network"}}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = e.s.UpdateWorkstationCluster(ctx(), &pb.UpdateWorkstationClusterRequest{WorkstationCluster: &pb.WorkstationCluster{Name: cluster}})
	wantCode(t, err, codes.InvalidArgument)
	// allow_missing creates.
	e.ok(t)(e.s.UpdateWorkstationCluster(ctx(), &pb.UpdateWorkstationClusterRequest{AllowMissing: true,
		WorkstationCluster: &pb.WorkstationCluster{Name: parent + "/workstationClusters/c2"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}}))
	// validate_only changes nothing.
	op = e.ok(t)(e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: "c3",
		WorkstationCluster: &pb.WorkstationCluster{}, ValidateOnly: true}))
	if _, err := e.s.GetWorkstationCluster(ctx(), &pb.GetWorkstationClusterRequest{Name: parent + "/workstationClusters/c3"}); code(err) != codes.NotFound {
		t.Fatalf("validate_only created: %v", err)
	}

	// A cluster with configurations is deleted only with force.
	e.ok(t)(e.s.CreateWorkstationConfig(ctx(), &pb.CreateWorkstationConfigRequest{Parent: cluster, WorkstationConfigId: "cfg",
		WorkstationConfig: &pb.WorkstationConfig{}}))
	_, err = e.s.DeleteWorkstationCluster(ctx(), &pb.DeleteWorkstationClusterRequest{Name: cluster})
	wantCode(t, err, codes.FailedPrecondition)
	e.ok(t)(e.s.DeleteWorkstationCluster(ctx(), &pb.DeleteWorkstationClusterRequest{Name: cluster, Force: true}))
	if _, err := e.s.GetWorkstationConfig(ctx(), &pb.GetWorkstationConfigRequest{Name: config}); code(err) != codes.NotFound {
		t.Fatalf("config survived: %v", err)
	}
	_, err = e.s.GetWorkstationCluster(ctx(), &pb.GetWorkstationClusterRequest{Name: cluster})
	wantCode(t, err, codes.NotFound)
}

// ---- configurations ----

func TestConfigDefaults(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{PersistentDirectories: []*pb.WorkstationConfig_PersistentDirectory{{
		DirectoryType: &pb.WorkstationConfig_PersistentDirectory_GcePd{GcePd: &pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{}}}}})
	c, err := e.s.GetWorkstationConfig(ctx(), &pb.GetWorkstationConfigRequest{Name: config})
	if err != nil {
		t.Fatal(err)
	}
	g := c.GetHost().GetGceInstance()
	pd := c.GetPersistentDirectories()[0]
	switch {
	case c.GetIdleTimeout().AsDuration() != 1200*time.Second, c.GetRunningTimeout().AsDuration() != 43200*time.Second:
		t.Errorf("timeouts %v %v", c.GetIdleTimeout(), c.GetRunningTimeout())
	case g.GetMachineType() != "e2-standard-4", g.GetBootDiskSizeGb() != 50:
		t.Errorf("host %v", g)
	case c.GetContainer().GetImage() != "us-central1-docker.pkg.dev/cloud-workstations-images/predefined/code-oss:latest":
		t.Errorf("image %q", c.GetContainer().GetImage())
	case pd.GetMountPath() != "/home", pd.GetGcePd().GetSizeGb() != 200, pd.GetGcePd().GetDiskType() != "pd-standard",
		pd.GetGcePd().GetFsType() != "ext4", pd.GetGcePd().GetReclaimPolicy() != pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_DELETE:
		t.Errorf("persistent directory %v", pd)
	case len(c.GetAllowedPorts()) != 3, len(c.GetReplicaZones()) != 2:
		t.Errorf("ports %v zones %v", c.GetAllowedPorts(), c.GetReplicaZones())
	}
}

func TestConfigValidation(t *testing.T) {
	pdDir := func(pd *pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk) []*pb.WorkstationConfig_PersistentDirectory {
		return []*pb.WorkstationConfig_PersistentDirectory{{MountPath: "/home",
			DirectoryType: &pb.WorkstationConfig_PersistentDirectory_GcePd{GcePd: pd}}}
	}
	host := func(g *pb.WorkstationConfig_Host_GceInstance) *pb.WorkstationConfig_Host {
		return &pb.WorkstationConfig_Host{Config: &pb.WorkstationConfig_Host_GceInstance_{GceInstance: g}}
	}
	for name, tc := range map[string]struct {
		cfg *pb.WorkstationConfig
		ok  bool
	}{
		"n2-standard-16":      {&pb.WorkstationConfig{Host: host(&pb.WorkstationConfig_Host_GceInstance{MachineType: "n2-standard-16"})}, true},
		"unknown machine":     {&pb.WorkstationConfig{Host: host(&pb.WorkstationConfig_Host_GceInstance{MachineType: "e2-standard-3"})}, false},
		"boot disk 29":        {&pb.WorkstationConfig{Host: host(&pb.WorkstationConfig_Host_GceInstance{BootDiskSizeGb: 29})}, false},
		"boot disk 30":        {&pb.WorkstationConfig{Host: host(&pb.WorkstationConfig_Host_GceInstance{BootDiskSizeGb: 30})}, true},
		"nested on e2":        {&pb.WorkstationConfig{Host: host(&pb.WorkstationConfig_Host_GceInstance{EnableNestedVirtualization: true})}, false},
		"nested on n2":        {&pb.WorkstationConfig{Host: host(&pb.WorkstationConfig_Host_GceInstance{MachineType: "n2-standard-4", EnableNestedVirtualization: true})}, true},
		"pd 10 standard":      {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{SizeGb: 10})}, false},
		"pd 10 balanced":      {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{SizeGb: 10, DiskType: "pd-balanced"})}, true},
		"pd 300":              {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{SizeGb: 300})}, false},
		"pd 1000":             {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{SizeGb: 1000})}, true},
		"pd xfs":              {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{FsType: "xfs"})}, false},
		"pd bad type":         {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{DiskType: "pd-extreme"})}, false},
		"pd snapshot w/ size": {&pb.WorkstationConfig{PersistentDirectories: pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{SourceSnapshot: "s", SizeGb: 200})}, false},
		"two pds": {&pb.WorkstationConfig{PersistentDirectories: append(pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{}),
			pdDir(&pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{})...)}, false},
		"negative idle":     {&pb.WorkstationConfig{IdleTimeout: durationpb.New(-time.Second)}, false},
		"idle 0s":           {&pb.WorkstationConfig{IdleTimeout: durationpb.New(0)}, true},
		"cmek running 0":    {&pb.WorkstationConfig{RunningTimeout: durationpb.New(0), EncryptionKey: &pb.WorkstationConfig_CustomerEncryptionKey{KmsKey: "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"}}, false},
		"cmek running 24h":  {&pb.WorkstationConfig{RunningTimeout: durationpb.New(24 * time.Hour), EncryptionKey: &pb.WorkstationConfig_CustomerEncryptionKey{KmsKey: "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"}}, false},
		"cmek running 1h":   {&pb.WorkstationConfig{RunningTimeout: durationpb.New(time.Hour), EncryptionKey: &pb.WorkstationConfig_CustomerEncryptionKey{KmsKey: "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"}}, true},
		"port 23":           {&pb.WorkstationConfig{AllowedPorts: []*pb.WorkstationConfig_PortRange{{First: 23, Last: 23}}}, false},
		"port 8080":         {&pb.WorkstationConfig{AllowedPorts: []*pb.WorkstationConfig_PortRange{{First: 8080, Last: 8090}}}, true},
		"port reversed":     {&pb.WorkstationConfig{AllowedPorts: []*pb.WorkstationConfig_PortRange{{First: 9000, Last: 8000}}}, false},
		"one replica zone":  {&pb.WorkstationConfig{ReplicaZones: []string{"us-central1-a"}}, false},
		"foreign zones":     {&pb.WorkstationConfig{ReplicaZones: []string{"us-east1-b", "us-east1-c"}}, false},
		"two zones":         {&pb.WorkstationConfig{ReplicaZones: []string{"us-central1-b", "us-central1-c"}}, true},
		"negative max":      {&pb.WorkstationConfig{MaxUsableWorkstations: -1}, false},
		"relative ephemera": {&pb.WorkstationConfig{EphemeralDirectories: []*pb.WorkstationConfig_EphemeralDirectory{{MountPath: "tmp"}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.ok(t)(e.s.CreateWorkstationCluster(ctx(), &pb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: "c1",
				WorkstationCluster: &pb.WorkstationCluster{}}))
			_, err := e.s.CreateWorkstationConfig(ctx(), &pb.CreateWorkstationConfigRequest{Parent: cluster, WorkstationConfigId: "cfg",
				WorkstationConfig: tc.cfg})
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok {
				wantCode(t, err, codes.InvalidArgument)
			}
		})
	}
}

func TestConfigUpdateAndDelete(t *testing.T) {
	e := newEnv(t)
	e.setup(t, nil)
	e.ok(t)(e.s.UpdateWorkstationConfig(ctx(), &pb.UpdateWorkstationConfigRequest{
		WorkstationConfig: &pb.WorkstationConfig{Name: config, Host: &pb.WorkstationConfig_Host{Config: &pb.WorkstationConfig_Host_GceInstance_{
			GceInstance: &pb.WorkstationConfig_Host_GceInstance{MachineType: "e2-standard-8"}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"host.gceInstance.machineType"}}}))
	c, _ := e.s.GetWorkstationConfig(ctx(), &pb.GetWorkstationConfigRequest{Name: config})
	if g := c.GetHost().GetGceInstance(); g.GetMachineType() != "e2-standard-8" || g.GetBootDiskSizeGb() != 50 {
		t.Fatalf("host %v", g)
	}
	_, err := e.s.UpdateWorkstationConfig(ctx(), &pb.UpdateWorkstationConfigRequest{
		WorkstationConfig: &pb.WorkstationConfig{Name: config, Host: &pb.WorkstationConfig_Host{Config: &pb.WorkstationConfig_Host_GceInstance_{
			GceInstance: &pb.WorkstationConfig_Host_GceInstance{MachineType: "x1-tiny"}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"host.gce_instance.machine_type"}}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = e.s.UpdateWorkstationConfig(ctx(), &pb.UpdateWorkstationConfigRequest{
		WorkstationConfig: &pb.WorkstationConfig{Name: config, ReplicaZones: []string{"us-central1-b", "us-central1-c"}},
		UpdateMask:        &fieldmaskpb.FieldMask{Paths: []string{"replica_zones"}}})
	wantCode(t, err, codes.InvalidArgument)

	// Wildcard list over every cluster.
	l, err := e.s.ListWorkstationConfigs(ctx(), &pb.ListWorkstationConfigsRequest{Parent: parent + "/workstationClusters/-"})
	if err != nil || len(l.GetWorkstationConfigs()) != 1 {
		t.Fatalf("wildcard list %v %v", l, err)
	}
	u, err := e.s.ListUsableWorkstationConfigs(ctx(), &pb.ListUsableWorkstationConfigsRequest{Parent: cluster})
	if err != nil || len(u.GetWorkstationConfigs()) != 1 {
		t.Fatalf("usable %v %v", u, err)
	}

	_, err = e.s.DeleteWorkstationConfig(ctx(), &pb.DeleteWorkstationConfigRequest{Name: config})
	wantCode(t, err, codes.FailedPrecondition)
	e.ok(t)(e.s.DeleteWorkstationConfig(ctx(), &pb.DeleteWorkstationConfigRequest{Name: config, Force: true}))
	_, err = e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
	wantCode(t, err, codes.NotFound)
}

// ---- workstations ----

func TestWorkstationLifecycle(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{
		Host: &pb.WorkstationConfig_Host{Config: &pb.WorkstationConfig_Host_GceInstance_{GceInstance: &pb.WorkstationConfig_Host_GceInstance{MachineType: "e2-standard-4"}}},
		Container: &pb.WorkstationConfig_Container{Image: "img", Command: []string{"/bin/sh"}, Args: []string{"-c", "x"},
			Env: map[string]string{"A": "1", "B": "1"}, WorkingDir: "/w", RunAsUser: 1000},
		PersistentDirectories: []*pb.WorkstationConfig_PersistentDirectory{{MountPath: "/home", DirectoryType: &pb.WorkstationConfig_PersistentDirectory_GcePd{
			GcePd: &pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{}}}},
	})
	w, _ := e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
	if w.GetState() != pb.Workstation_STATE_STOPPED {
		t.Fatalf("new workstation is %v", w.GetState())
	}
	if !strings.HasPrefix(w.GetHost(), "w1.cluster-") || !strings.HasSuffix(w.GetHost(), "."+e.gw) {
		t.Fatalf("host %q", w.GetHost())
	}
	if len(w.GetPersistentDirectories()) != 1 || w.GetPersistentDirectories()[0].GetSizeGb() != 200 {
		t.Fatalf("persistent directories %v", w.GetPersistentDirectories())
	}
	e.ok(t)(e.s.UpdateWorkstation(ctx(), &pb.UpdateWorkstationRequest{Workstation: &pb.Workstation{Name: ws, Env: map[string]string{"B": "2"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"env"}}}))

	op := e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	var started pb.Workstation
	if err := op.GetResponse().UnmarshalTo(&started); err != nil || started.GetState() != pb.Workstation_STATE_RUNNING {
		t.Fatalf("start answered %v %v", &started, err)
	}
	if started.GetStartTime() == nil || started.GetRuntimeHost().GetGceInstanceHost().GetZone() == "" {
		t.Fatalf("started %v", &started)
	}
	sp := e.b.started[0]
	if sp.Machine.CPUs != 4 || sp.Machine.MemoryMiB != 16*1024 || sp.Image != "img" || sp.Env["A"] != "1" || sp.Env["B"] != "2" ||
		sp.RunAsUser != 1000 || sp.WorkingDir != "/w" || sp.MountPath != "/home" || sp.DiskGb != 200 || sp.DiskKey == "" ||
		len(sp.Command) != 1 || len(sp.Args) != 2 {
		t.Fatalf("spec %+v", sp)
	}
	// Starting a running workstation answers it as it is.
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))

	e.ok(t)(e.s.StopWorkstation(ctx(), &pb.StopWorkstationRequest{Name: ws}))
	w, _ = e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
	if w.GetState() != pb.Workstation_STATE_STOPPED || len(e.b.running) != 0 {
		t.Fatalf("stopped: %v, running %v", w.GetState(), e.b.running)
	}
	// The persistent directory's volume is the same one across a stop and
	// start.
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	if e.b.started[1].DiskKey != sp.DiskKey {
		t.Fatalf("disk changed: %q then %q", sp.DiskKey, e.b.started[1].DiskKey)
	}
	// Delete stops it and deletes the volume (reclaim DELETE).
	e.ok(t)(e.s.DeleteWorkstation(ctx(), &pb.DeleteWorkstationRequest{Name: ws}))
	if len(e.b.running) != 0 || len(e.b.deleted) != 1 || e.b.deleted[0] != sp.DiskKey {
		t.Fatalf("after delete: running %v, deleted %v", e.b.running, e.b.deleted)
	}
}

func TestDeleteRetainsDisk(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{PersistentDirectories: []*pb.WorkstationConfig_PersistentDirectory{{DirectoryType: &pb.WorkstationConfig_PersistentDirectory_GcePd{
		GcePd: &pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{ReclaimPolicy: pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_RETAIN}}}}})
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	e.ok(t)(e.s.DeleteWorkstation(ctx(), &pb.DeleteWorkstationRequest{Name: ws}))
	if len(e.b.deleted) != 0 || len(e.s.retained) != 1 {
		t.Fatalf("deleted %v retained %v", e.b.deleted, e.s.retained)
	}
}

func TestStartShortage(t *testing.T) {
	e := newEnv(t)
	e.b.cores = 6
	e.setup(t, nil)
	e.ok(t)(e.s.CreateWorkstation(ctx(), &pb.CreateWorkstationRequest{Parent: config, WorkstationId: "w2", Workstation: &pb.Workstation{}}))
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	// A second e2-standard-4 needs 4 more cores than the 2 left: it fails,
	// and is not started with fewer.
	op := e.wait(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: config + "/workstations/w2"}))
	st := op.GetError()
	if st == nil || codes.Code(st.GetCode()) != codes.Unavailable ||
		!strings.Contains(st.GetMessage(), "does not have enough resources available to fulfill the request") ||
		!strings.Contains(st.GetMessage(), "projects/p/zones/us-central1-") {
		t.Fatalf("shortage answered %v", st)
	}
	var info errdetails.ErrorInfo
	found := false
	for _, d := range st.GetDetails() {
		if d.UnmarshalTo(&info) == nil && info.GetReason() == "ZONE_RESOURCE_POOL_EXHAUSTED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no ZONE_RESOURCE_POOL_EXHAUSTED ErrorInfo in %v", st.GetDetails())
	}
	w, _ := e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: config + "/workstations/w2"})
	if w.GetState() != pb.Workstation_STATE_STOPPED || len(e.b.running) != 1 {
		t.Fatalf("after shortage: %v, running %d", w.GetState(), len(e.b.running))
	}
}

func TestBoostConfig(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{Host: &pb.WorkstationConfig_Host{Config: &pb.WorkstationConfig_Host_GceInstance_{GceInstance: &pb.WorkstationConfig_Host_GceInstance{
		BoostConfigs: []*pb.WorkstationConfig_Host_GceInstance_BoostConfig{{Id: "big", MachineType: "e2-standard-8"}}}}}})
	_, err := e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws, BoostConfig: "huge"})
	wantCode(t, err, codes.InvalidArgument)
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws, BoostConfig: "big"}))
	if e.b.started[0].Machine.CPUs != 8 {
		t.Fatalf("boost ran %+v", e.b.started[0].Machine)
	}
}

func TestMaxUsableWorkstations(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{MaxUsableWorkstations: 1})
	_, err := e.s.CreateWorkstation(ctx(), &pb.CreateWorkstationRequest{Parent: config, WorkstationId: "w2", Workstation: &pb.Workstation{}})
	wantCode(t, err, codes.FailedPrecondition)
}

func TestTimeouts(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{IdleTimeout: durationpb.New(10 * time.Minute), RunningTimeout: durationpb.New(time.Hour)})
	state := func() pb.Workstation_State {
		e.s.Wait()
		w, _ := e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
		return w.GetState()
	}
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	// Traffic keeps it from idling; the running timeout stops it anyway.
	for i := 0; i < 6; i++ {
		e.clk.add(9 * time.Minute)
		e.s.Touch(ws)
		e.s.Sweep()
		if got := state(); got != pb.Workstation_STATE_RUNNING {
			t.Fatalf("after %d min of traffic: %v", (i+1)*9, got)
		}
	}
	e.clk.add(7 * time.Minute)
	e.s.Sweep()
	if got := state(); got != pb.Workstation_STATE_STOPPED {
		t.Fatalf("past the running timeout: %v", got)
	}
	// Idle: no traffic for the idle timeout stops it.
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	e.clk.add(9 * time.Minute)
	e.s.Sweep()
	if got := state(); got != pb.Workstation_STATE_RUNNING {
		t.Fatalf("before the idle timeout: %v", got)
	}
	e.clk.add(time.Minute)
	e.s.Sweep()
	if got := state(); got != pb.Workstation_STATE_STOPPED {
		t.Fatalf("past the idle timeout: %v", got)
	}
}

func TestTimeoutZeroIsNever(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{IdleTimeout: durationpb.New(0), RunningTimeout: durationpb.New(0)})
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	e.clk.add(100 * time.Hour)
	e.s.Sweep()
	e.s.Wait()
	w, _ := e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
	if w.GetState() != pb.Workstation_STATE_RUNNING {
		t.Fatalf("0s timeouts stopped it: %v", w.GetState())
	}
}

func TestPersistenceAndResume(t *testing.T) {
	dir := t.TempDir()
	b := newFake()
	s, err := NewServer(filepath.Join(dir, "ws.json"), Options{Backend: b})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{s: s, b: b, clk: &clock{t: time.Now()}}
	e.setup(t, nil)
	e.ok(t)(e.s.CreateWorkstation(ctx(), &pb.CreateWorkstationRequest{Parent: config, WorkstationId: "w2", Workstation: &pb.Workstation{}}))
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: config + "/workstations/w2"}))
	if _, err := (&iamServer{s: s}).SetIamPolicy(ctx(), &iampb.SetIamPolicyRequest{Resource: ws,
		Policy: &iampb.Policy{Bindings: []*iampb.Binding{{Role: "roles/workstations.user", Members: []string{"user:a@example.com"}}}}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	// w2's container went away while CloudBurrow was down.
	_ = b.Stop(ctx(), key(config+"/workstations/w2"))

	s2, err := NewServer(filepath.Join(dir, "ws.json"), Options{Backend: b})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.Resume(ctx())
	w1, _ := s2.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
	w2, _ := s2.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: config + "/workstations/w2"})
	if w1.GetState() != pb.Workstation_STATE_RUNNING || w2.GetState() != pb.Workstation_STATE_STOPPED {
		t.Fatalf("after resume: w1 %v, w2 %v", w1.GetState(), w2.GetState())
	}
	p, err := (&iamServer{s: s2}).GetIamPolicy(ctx(), &iampb.GetIamPolicyRequest{Resource: ws})
	if err != nil || len(p.GetBindings()) != 1 {
		t.Fatalf("policy after restart %v %v", p, err)
	}
}

func TestResetProject(t *testing.T) {
	e := newEnv(t)
	e.setup(t, &pb.WorkstationConfig{PersistentDirectories: []*pb.WorkstationConfig_PersistentDirectory{{DirectoryType: &pb.WorkstationConfig_PersistentDirectory_GcePd{
		GcePd: &pb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{}}}}})
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	if err := e.s.ResetProject(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	if len(e.b.running) != 0 || len(e.b.disks) != 0 {
		t.Fatalf("after reset: running %v disks %v", e.b.running, e.b.disks)
	}
	_, err := e.s.GetWorkstationCluster(ctx(), &pb.GetWorkstationClusterRequest{Name: cluster})
	wantCode(t, err, codes.NotFound)
}

func TestNoBackendRefusesStart(t *testing.T) {
	s, _ := NewServer("", Options{})
	defer s.Close()
	e := &env{s: s, clk: &clock{t: time.Now()}}
	e.setup(t, nil)
	_, err := s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws})
	wantCode(t, err, codes.FailedPrecondition)
}

// ---- access tokens ----

func TestGenerateAccessToken(t *testing.T) {
	e := newEnv(t)
	e.setup(t, nil)
	r, err := e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: ws})
	if err != nil || r.GetAccessToken() == "" || !r.GetExpireTime().AsTime().Equal(e.clk.now().Add(time.Hour)) {
		t.Fatalf("default token %v %v", r, err)
	}
	r, err = e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: ws, Expiration: &pb.GenerateAccessTokenRequest_Ttl{Ttl: durationpb.New(2 * time.Hour)}})
	if err != nil || !r.GetExpireTime().AsTime().Equal(e.clk.now().Add(2*time.Hour)) {
		t.Fatalf("ttl token %v %v", r, err)
	}
	for name, req := range map[string]*pb.GenerateAccessTokenRequest{
		"ttl 25h":     {Workstation: ws, Expiration: &pb.GenerateAccessTokenRequest_Ttl{Ttl: durationpb.New(25 * time.Hour)}},
		"expire past": {Workstation: ws, Expiration: &pb.GenerateAccessTokenRequest_ExpireTime{ExpireTime: timestamppb.New(e.clk.now().Add(-time.Minute))}},
		"expire 25h":  {Workstation: ws, Expiration: &pb.GenerateAccessTokenRequest_ExpireTime{ExpireTime: timestamppb.New(e.clk.now().Add(25 * time.Hour))}},
		"port 70000":  {Workstation: ws, Port: 70000},
	} {
		_, err := e.s.GenerateAccessToken(ctx(), req)
		if code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err = e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: config + "/workstations/nope"})
	wantCode(t, err, codes.NotFound)
}

// ---- gateway ----

func gatewayEnv(t *testing.T, cfg *pb.WorkstationConfig) (*env, *httptest.Server, string) {
	t.Helper()
	e := newEnv(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "path=%s auth=%q cookie=%q query=%s", r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.URL.RawQuery)
	}))
	t.Cleanup(upstream.Close)
	e.b.target = upstream.Listener.Addr().String()
	e.setup(t, cfg)
	gw := httptest.NewServer(e.s.Gateway())
	t.Cleanup(gw.Close)
	w, _ := e.s.GetWorkstation(ctx(), &pb.GetWorkstationRequest{Name: ws})
	host := strings.TrimSuffix(w.GetHost(), ":26443")
	return e, gw, host
}

func get(t *testing.T, gw *httptest.Server, host, path string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", gw.URL+path, nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestGatewayAuth(t *testing.T) {
	e, gw, host := gatewayEnv(t, nil)
	e.s.opts.AuthorizeURL = func() string { return "http://localhost:26091/workstations/authorize" }
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	tok, _ := e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: ws})

	// No credentials: sent to sign in, with the state naming the workstation.
	resp, _ := get(t, gw, host, "/", nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
	u, _ := url.Parse(resp.Header.Get("Location"))
	state, _ := base64.URLEncoding.DecodeString(u.Query().Get("state"))
	var st map[string]string
	_ = json.Unmarshal(state, &st)
	if u.Path != "/workstations/authorize" || st["workstation"] != ws || st["hostname"] != host {
		t.Fatalf("redirect %s state %v", u, st)
	}
	// A wrong token is refused.
	resp, _ = get(t, gw, host, "/", map[string]string{"Authorization": "Bearer nope"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	// The bearer token opens it, and does not reach the workstation.
	resp, body := get(t, gw, host, "/x", map[string]string{"Authorization": "Bearer " + tok.GetAccessToken()})
	if resp.StatusCode != 200 || !strings.Contains(body, "path=/x") || !strings.Contains(body, `auth=""`) {
		t.Fatalf("bearer: %d %s", resp.StatusCode, body)
	}
	// The URL parameter sets the cookie and is stripped.
	resp, body = get(t, gw, host, "/?"+TokenParam+"="+tok.GetAccessToken()+"&a=b", nil)
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == tokenCookie {
			cookie = c
		}
	}
	if resp.StatusCode != 200 || cookie == nil || strings.Contains(body, TokenParam) || !strings.Contains(body, "query=a=b") {
		t.Fatalf("param: %d %s cookie %v", resp.StatusCode, body, cookie)
	}
	resp, body = get(t, gw, host, "/", map[string]string{"Cookie": tokenCookie + "=" + cookie.Value + "; other=1"})
	if resp.StatusCode != 200 || !strings.Contains(body, `cookie="other=1"`) {
		t.Fatalf("cookie: %d %s", resp.StatusCode, body)
	}
	// Another workstation's token does not open this one.
	e.ok(t)(e.s.CreateWorkstation(ctx(), &pb.CreateWorkstationRequest{Parent: config, WorkstationId: "w2", Workstation: &pb.Workstation{}}))
	other, _ := e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: config + "/workstations/w2"})
	resp, _ = get(t, gw, host, "/", map[string]string{"Authorization": "Bearer " + other.GetAccessToken()})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("other workstation's token: %d", resp.StatusCode)
	}
	// A token for port 80 does not open port 8080.
	p80, _ := e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: ws, Port: 80})
	resp, _ = get(t, gw, "8080-"+host, "/", map[string]string{"Authorization": "Bearer " + p80.GetAccessToken()})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("port-80 token on 8080: %d", resp.StatusCode)
	}
	resp, _ = get(t, gw, "8080-"+host, "/", map[string]string{"Authorization": "Bearer " + tok.GetAccessToken()})
	if resp.StatusCode != 200 {
		t.Fatalf("8080: %d", resp.StatusCode)
	}
	// Ports outside allowed_ports are refused.
	resp, _ = get(t, gw, "81-"+host, "/", map[string]string{"Authorization": "Bearer " + tok.GetAccessToken()})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("port 81: %d", resp.StatusCode)
	}
	// An expired token is refused.
	e.clk.add(2 * time.Hour)
	resp, _ = get(t, gw, host, "/", map[string]string{"Authorization": "Bearer " + tok.GetAccessToken()})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired: %d", resp.StatusCode)
	}
	// Unknown hosts are not served.
	resp, _ = get(t, gw, "nope."+host, "/", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown host: %d", resp.StatusCode)
	}
}

func TestGatewayStopped(t *testing.T) {
	e, gw, host := gatewayEnv(t, nil)
	tok, _ := e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: ws})
	resp, _ := get(t, gw, host, "/", map[string]string{"Authorization": "Bearer " + tok.GetAccessToken()})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("stopped: %d", resp.StatusCode)
	}
	// With a launch URL, a browser is sent there to start it.
	c, _ := e.s.GetWorkstationCluster(ctx(), &pb.GetWorkstationClusterRequest{Name: cluster})
	e.ok(t)(e.s.UpdateWorkstationCluster(ctx(), &pb.UpdateWorkstationClusterRequest{WorkstationCluster: &pb.WorkstationCluster{Name: cluster,
		WorkstationLaunchUrl: "https://launch.example/start", Etag: c.GetEtag()}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"workstation_launch_url"}}}))
	resp, _ = get(t, gw, host, "/", nil)
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "https://launch.example/start?") {
		t.Fatalf("launch redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestGatewayTCPTunnel(t *testing.T) {
	// An echo server stands for the workstation's sshd.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	e, gw, host := gatewayEnv(t, nil)
	e.b.target = ln.Addr().String()
	e.ok(t)(e.s.StartWorkstation(ctx(), &pb.StartWorkstationRequest{Name: ws}))
	tok, _ := e.s.GenerateAccessToken(ctx(), &pb.GenerateAccessTokenRequest{Workstation: ws})

	dial := func(token string) (*websocket.Conn, *http.Response, error) {
		d := websocket.Dialer{NetDial: func(string, string) (net.Conn, error) { return net.Dial("tcp", gw.Listener.Addr().String()) }}
		h := http.Header{}
		if token != "" {
			h.Set("Authorization", "Bearer "+token)
		}
		return d.Dial("ws://"+host+"/_workstation/tcp/22", h)
	}
	if _, resp, err := dial("nope"); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token tunnel: %v", err)
	}
	c, _, err := dial(tok.GetAccessToken())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// gcloud sends text frames.
	if err := c.WriteMessage(websocket.TextMessage, []byte("SSH-2.0-test\r\n")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, got, err := c.ReadMessage()
	if err != nil || string(got) != "SSH-2.0-test\r\n" {
		t.Fatalf("echo %q %v", got, err)
	}

	// A configuration that disables TCP connections refuses tunnels.
	cfg, _ := e.s.GetWorkstationConfig(ctx(), &pb.GetWorkstationConfigRequest{Name: config})
	e.ok(t)(e.s.UpdateWorkstationConfig(ctx(), &pb.UpdateWorkstationConfigRequest{WorkstationConfig: &pb.WorkstationConfig{Name: config,
		DisableTcpConnections: true, Etag: cfg.GetEtag()}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"disable_tcp_connections"}}}))
	if _, resp, err := dial(tok.GetAccessToken()); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled tunnel: %v", err)
	}
}

// ---- operations, IAM, JSON API ----

func TestIAM(t *testing.T) {
	e := newEnv(t)
	e.setup(t, nil)
	i := e.s.IAMPolicy()
	for _, res := range []string{config, ws} {
		p, err := i.SetIamPolicy(ctx(), &iampb.SetIamPolicyRequest{Resource: res, Policy: &iampb.Policy{Bindings: []*iampb.Binding{
			{Role: "roles/workstations.user", Members: []string{"user:a@example.com"}}}}})
		if err != nil || len(p.GetEtag()) == 0 {
			t.Fatalf("set %s: %v %v", res, p, err)
		}
		got, err := i.GetIamPolicy(ctx(), &iampb.GetIamPolicyRequest{Resource: res})
		if err != nil || !proto.Equal(got, p) {
			t.Fatalf("get %s: %v %v", res, got, err)
		}
		tp, err := i.TestIamPermissions(ctx(), &iampb.TestIamPermissionsRequest{Resource: res, Permissions: []string{"workstations.workstations.use"}})
		if err != nil || len(tp.GetPermissions()) != 1 {
			t.Fatalf("test %s: %v %v", res, tp, err)
		}
	}
	_, err := i.GetIamPolicy(ctx(), &iampb.GetIamPolicyRequest{Resource: cluster})
	wantCode(t, err, codes.InvalidArgument)
	_, err = i.GetIamPolicy(ctx(), &iampb.GetIamPolicyRequest{Resource: config + "/workstations/nope"})
	wantCode(t, err, codes.NotFound)
}

func TestOperations(t *testing.T) {
	e := newEnv(t)
	e.setup(t, nil)
	o := &operations{s: e.s}
	l, err := o.ListOperations(ctx(), &longrunningpb.ListOperationsRequest{Name: parent})
	if err != nil || len(l.GetOperations()) != 3 {
		t.Fatalf("list %v %v", l, err)
	}
	var md pb.OperationMetadata
	if err := l.GetOperations()[0].GetMetadata().UnmarshalTo(&md); err != nil || md.GetApiVersion() != "v1" || md.GetEndTime() == nil {
		t.Fatalf("metadata %v %v", &md, err)
	}
	_, err = o.GetOperation(ctx(), &longrunningpb.GetOperationRequest{Name: parent + "/operations/nope"})
	wantCode(t, err, codes.NotFound)
	got, err := o.WaitOperation(ctx(), &longrunningpb.WaitOperationRequest{Name: l.GetOperations()[0].GetName()})
	if err != nil || !got.GetDone() {
		t.Fatalf("wait %v %v", got, err)
	}
}

func TestREST(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(NewRESTHandler(e.s))
	defer srv.Close()
	do := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if c, out := do("POST", "/v1/"+parent+"/workstationClusters?workstationClusterId=c1", `{"displayName":"x"}`); c != 200 || out["done"] != true {
		t.Fatalf("create cluster %d %v", c, out)
	}
	if c, out := do("POST", "/v1/"+cluster+"/workstationConfigs?workstationConfigId=cfg",
		`{"host":{"gceInstance":{"machineType":"e2-standard-8"}},"idleTimeout":"600s"}`); c != 200 || out["done"] != true {
		t.Fatalf("create config %d %v", c, out)
	}
	c, out := do("GET", "/v1/"+config, "")
	if c != 200 || out["idleTimeout"] != "600s" || out["host"].(map[string]any)["gceInstance"].(map[string]any)["machineType"] != "e2-standard-8" {
		t.Fatalf("get config %d %v", c, out)
	}
	if c, out := do("POST", "/v1/"+config+"/workstations?workstationId=w1", `{}`); c != 200 || out["done"] != true {
		t.Fatalf("create workstation %d %v", c, out)
	}
	if c, out := do("PATCH", "/v1/"+config+"?updateMask=displayName", `{"displayName":"y"}`); c != 200 || out["done"] != true {
		t.Fatalf("patch config %d %v", c, out)
	}
	if c, out := do("POST", "/v1/"+ws+":generateAccessToken", `{"ttl":"60s"}`); c != 200 || out["accessToken"] == "" {
		t.Fatalf("token %d %v", c, out)
	}
	if c, out := do("POST", "/v1/"+ws+":start", `{}`); c != 200 || out["name"] == nil {
		t.Fatalf("start %d %v", c, out)
	}
	e.s.Wait()
	if c, out := do("GET", "/v1/"+ws, ""); c != 200 || out["state"] != "STATE_RUNNING" {
		t.Fatalf("get workstation %d %v", c, out)
	}
	if c, out := do("GET", "/v1/"+cluster+"/workstationConfigs/-/workstations:listUsable", ""); c != 200 || len(out["workstations"].([]any)) != 1 {
		t.Fatalf("listUsable %d %v", c, out)
	}
	if c, out := do("POST", "/v1/"+ws+":setIamPolicy", `{"policy":{"bindings":[{"role":"roles/workstations.user","members":["user:a@example.com"]}]}}`); c != 200 || out["etag"] == nil {
		t.Fatalf("setIamPolicy %d %v", c, out)
	}
	if c, _ := do("GET", "/v1/"+config+":getIamPolicy", ""); c != 200 {
		t.Fatalf("getIamPolicy %d", c)
	}
	if c, out := do("GET", "/v1/projects/p/locations", ""); c != 200 || len(out["locations"].([]any)) == 0 {
		t.Fatalf("locations %d %v", c, out)
	}
	if c, out := do("GET", "/v1/"+parent+"/operations", ""); c != 200 || len(out["operations"].([]any)) == 0 {
		t.Fatalf("operations %d %v", c, out)
	}
	// suspend is in the REST reference but not the v1 client's proto: 501.
	if c, _ := do("POST", "/v1/"+ws+":suspend", `{}`); c != http.StatusNotImplemented {
		t.Fatalf("suspend %d", c)
	}
	if c, _ := do("GET", "/v1/"+parent+"/workstationClusters/nope", ""); c != http.StatusNotFound {
		t.Fatalf("missing cluster %d", c)
	}
}

func TestRoutesCoverTheAPI(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range Routes() {
		seen[r.Service+"."+r.MethodName] = true
	}
	for _, m := range []string{"CreateWorkstationCluster", "GetWorkstationCluster", "ListWorkstationClusters", "UpdateWorkstationCluster",
		"DeleteWorkstationCluster", "CreateWorkstationConfig", "ListUsableWorkstationConfigs", "StartWorkstation", "StopWorkstation",
		"GenerateAccessToken", "ListUsableWorkstations"} {
		if !seen["google.cloud.workstations.v1.Workstations."+m] {
			t.Errorf("no route for %s", m)
		}
	}
}

// One port serves the API and, over TLS with the CA's certificates or by
// Host, the gateway.
func TestSplitPort(t *testing.T) {
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api, gw := Split(ln, ca.TLSConfig())
	defer api.Close()
	serve := func(l net.Listener, name string) {
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s tls=%v host=%s", name, r.TLS != nil, r.Host)
		})}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
	}
	serve(api, "api")
	serve(gw, "gateway")
	addr := ln.Addr().String()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.PEM())
	host := "w1.cluster-0123456789abcdef0123." + HostDomain
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig: &tls.Config{RootCAs: pool}}}
	for u, want := range map[string]string{
		"https://" + host + "/":      "gateway tls=true host=" + host,
		"https://8080-" + host + "/": "gateway tls=true host=8080-" + host,
		"http://" + host + "/":       "gateway tls=false host=" + host,
		"http://localhost:9083/v1/x": "api tls=false host=localhost:9083",
		"http://127.0.0.1:9083/v1/x": "api tls=false host=127.0.0.1:9083",
	} {
		resp, err := client.Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != want {
			t.Errorf("%s: %q, want %q", u, b, want)
		}
	}
	// A name outside the CA's domain gets no certificate.
	bad := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"}}}
	if _, err := bad.Get("https://example.com/"); err == nil {
		t.Error("served a certificate for example.com")
	}
	// The CA is the same one the next run loads.
	again, err := LoadCA(filepath.Dir(ca.Path))
	if err != nil || string(again.PEM()) != string(ca.PEM()) {
		t.Fatalf("reloaded CA differs: %v", err)
	}
}
