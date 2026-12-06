package managedkafka

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
)

// fakeConnectProvisioner "runs" Connect workers: running are the worker
// servers that run, agents the service agents' metadata aliases.
type fakeConnectProvisioner struct {
	mu      sync.Mutex
	running map[string]bool
	agents  map[string]bool
	removed []string
	// provisioned counts the ProvisionConnect calls that started workers.
	provisioned int
	// hold, when set, blocks ProvisionConnect until it is closed.
	hold chan struct{}
}

func newFakeConnect() *fakeConnectProvisioner {
	return &fakeConnectProvisioner{running: map[string]bool{}, agents: map[string]bool{}}
}

func (f *fakeConnectProvisioner) ProvisionConnect(ctx context.Context, spec ConnectSpec) (string, error) {
	f.mu.Lock()
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[spec.Server] = true
	f.agents[spec.Kafka.Agent] = true
	f.provisioned++
	return "127.0.0.1:1", nil
}

func (f *fakeConnectProvisioner) RemoveConnect(_ context.Context, spec ConnectSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, spec.Server)
	f.removed = append(f.removed, spec.ConnectCluster)
	return nil
}

func (f *fakeConnectProvisioner) RemoveAgent(_ context.Context, email string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.agents, email)
	return nil
}

func (f *fakeConnectProvisioner) isRunning(server string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running[server]
}

func (f *fakeConnectProvisioner) hasAgent(email string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agents[email]
}

func newConnectTestServer(t *testing.T) (*Server, *fakeProvisioner, *fakeConnectProvisioner) {
	t.Helper()
	p := &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}}
	c := newFakeConnect()
	s, err := NewServer(Options{Provisioner: p, ConnectProvisioner: c})
	if err != nil {
		t.Fatal(err)
	}
	s.fakeBrokers = true
	t.Cleanup(s.Close)
	return s, p, c
}

func waitOp(t *testing.T, s *Server, op string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.WaitDone(ctx, op)
}

// kafkaIn creates and waits for a Kafka cluster in project.
func kafkaIn(t *testing.T, s *Server, project, id string) string {
	t.Helper()
	parent := "projects/" + project + "/locations/us-central1"
	op, err := s.CreateCluster(context.Background(), &mkpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: testCluster(project)})
	if err != nil {
		t.Fatalf("CreateCluster %s: %v", project, err)
	}
	waitOp(t, s, op.GetName())
	return parent + "/clusters/" + id
}

func connectReq(project, id, kafka string) *mkpb.CreateConnectClusterRequest {
	return &mkpb.CreateConnectClusterRequest{Parent: "projects/" + project + "/locations/us-central1", ConnectClusterId: id,
		ConnectCluster: &mkpb.ConnectCluster{KafkaCluster: kafka,
			CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{AccessConfig: &mkpb.ConnectAccessConfig{
				NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}}
}

// connectIn creates and waits for a Connect cluster in project on kafka.
func connectIn(t *testing.T, s *Server, project, id, kafka string) string {
	t.Helper()
	op, err := s.Connect().CreateConnectCluster(context.Background(), connectReq(project, id, kafka))
	if err != nil {
		t.Fatalf("CreateConnectCluster %s: %v", project, err)
	}
	waitOp(t, s, op.GetName())
	return "projects/" + project + "/locations/us-central1/connectClusters/" + id
}

// A project's reset removes its Connect clusters' workers, connectors
// and service agent alias, its brokers and its operations, and leaves
// another project's alone (#2401).
func TestResetProjectRemovesConnectWorkers(t *testing.T) {
	t.Parallel()
	s, p, c := newConnectTestServer(t)
	kp := kafkaIn(t, s, "p", "k")
	kq := kafkaIn(t, s, "q", "k")
	cp := connectIn(t, s, "p", "c", kp)
	cq := connectIn(t, s, "q", "c", kq)
	if !c.isRunning(ConnectServerName(cp)) || !c.isRunning(ConnectServerName(cq)) {
		t.Fatalf("workers not running: %v", c.running)
	}
	s.mu.Lock()
	s.connectors[cp+"/connectors/x"] = &connectorRecord{C: &mkpb.Connector{Name: cp + "/connectors/x"}}
	s.connectors[cq+"/connectors/x"] = &connectorRecord{C: &mkpb.Connector{Name: cq + "/connectors/x"}}
	s.mu.Unlock()

	if err := s.ResetProject(context.Background(), "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if c.isRunning(ConnectServerName(cp)) {
		t.Errorf("p's Connect workers still run after its reset")
	}
	if c.hasAgent(serviceAgent("p")) {
		t.Errorf("p's service agent alias still exists")
	}
	if !c.isRunning(ConnectServerName(cq)) || !c.hasAgent(serviceAgent("q")) {
		t.Errorf("q's Connect workers or alias went with p's reset")
	}
	if !slices.Contains(p.removed, ServerName(kp)) || slices.Contains(p.removed, ServerName(kq)) {
		t.Errorf("brokers removed = %v, want p's only", p.removed)
	}
	if _, err := s.Connect().GetConnectCluster(context.Background(), &mkpb.GetConnectClusterRequest{Name: cp}); err == nil {
		t.Errorf("p's Connect cluster is still served")
	}
	if _, err := s.Connect().GetConnectCluster(context.Background(), &mkpb.GetConnectClusterRequest{Name: cq}); err != nil {
		t.Errorf("q's Connect cluster: %v", err)
	}
	s.mu.Lock()
	_, pConn := s.connectors[cp+"/connectors/x"]
	_, qConn := s.connectors[cq+"/connectors/x"]
	var pOps int
	for n := range s.ops {
		if len(n) > len("projects/p/") && n[:len("projects/p/")] == "projects/p/" {
			pOps++
		}
	}
	s.mu.Unlock()
	if pConn || !qConn {
		t.Errorf("connectors after p's reset: p's kept %v, q's kept %v", pConn, qConn)
	}
	if pOps != 0 {
		t.Errorf("%d of p's operations kept", pOps)
	}
}

// A Connect cluster of another project on a reset project's Kafka cluster
// is DETACHED and its workers stopped, as when its cluster is deleted; a
// reset project's Connect cluster on another project's Kafka cluster goes
// (#2401).
func TestResetProjectAcrossProjects(t *testing.T) {
	t.Parallel()
	s, _, c := newConnectTestServer(t)
	kp := kafkaIn(t, s, "p", "k")
	kq := kafkaIn(t, s, "q", "k")
	onP := connectIn(t, s, "q", "on-p", kp)
	onQ := connectIn(t, s, "p", "on-q", kq)
	keep := connectIn(t, s, "q", "keep", kq)

	if err := s.ResetProject(context.Background(), "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	got, err := s.Connect().GetConnectCluster(context.Background(), &mkpb.GetConnectClusterRequest{Name: onP})
	if err != nil {
		t.Fatalf("q's Connect cluster on p's Kafka cluster: %v", err)
	}
	if got.GetState() != connectDetached {
		t.Errorf("state = %v, want DETACHED", got.GetState())
	}
	if c.isRunning(ConnectServerName(onP)) {
		t.Errorf("the DETACHED Connect cluster's workers still run")
	}
	if c.isRunning(ConnectServerName(onQ)) {
		t.Errorf("p's Connect cluster on q's Kafka cluster still runs")
	}
	if !c.isRunning(ConnectServerName(keep)) {
		t.Errorf("q's own Connect cluster stopped")
	}
	if c.hasAgent(serviceAgent("p")) {
		t.Errorf("p's service agent alias kept: no Connect cluster runs as it")
	}
	if !c.hasAgent(serviceAgent("q")) {
		t.Errorf("q's service agent alias removed while %s runs as it", keep)
	}

	// A full reset removes the rest.
	if err := s.ResetProject(context.Background(), ""); err != nil {
		t.Fatalf("ResetProject(\"\"): %v", err)
	}
	if c.isRunning(ConnectServerName(keep)) || c.hasAgent(serviceAgent("q")) {
		t.Errorf("a full reset left workers %v, aliases %v", c.running, c.agents)
	}
}

// A Connect cluster being created when its project is reset has its
// workers removed once they start (#2401).
func TestResetProjectDuringConnectCreate(t *testing.T) {
	t.Parallel()
	s, _, c := newConnectTestServer(t)
	kp := kafkaIn(t, s, "p", "k")
	hold := make(chan struct{})
	c.mu.Lock()
	c.hold = hold
	c.mu.Unlock()
	if _, err := s.Connect().CreateConnectCluster(context.Background(), connectReq("p", "c", kp)); err != nil {
		t.Fatal(err)
	}
	name := "projects/p/locations/us-central1/connectClusters/c"
	if err := s.ResetProject(context.Background(), "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	close(hold)
	// The reset dropped the operation, so it cannot be waited on: wait
	// for the create's workers to start, and then for them to go.
	deadline := time.Now().Add(10 * time.Second)
	settled := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.provisioned > 0 && !c.running[ConnectServerName(name)]
	}
	for !settled() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	c.mu.Lock()
	provisioned, running := c.provisioned, c.running[ConnectServerName(name)]
	c.mu.Unlock()
	if provisioned == 0 {
		t.Fatalf("the create never started its workers")
	}
	if running {
		t.Errorf("the workers a create started after the reset still run")
	}
	if _, err := s.Connect().GetConnectCluster(context.Background(), &mkpb.GetConnectClusterRequest{Name: name}); err == nil {
		t.Errorf("the reset Connect cluster came back")
	}
}

// A Kafka cluster being created when its project is reset has its
// brokers removed once they start (#2401).
func TestResetProjectDuringKafkaCreate(t *testing.T) {
	t.Parallel()
	p := &heldProvisioner{fakeProvisioner: fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}}, hold: make(chan struct{})}
	s := newTestServer(t, p)
	op, err := s.CreateCluster(context.Background(), &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: "k", Cluster: testCluster("p")})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResetProject(context.Background(), "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	p.mu.Lock()
	p.removed = nil
	p.mu.Unlock()
	close(p.hold)
	waitOp(t, s, op.GetName())
	server := ServerName("projects/p/locations/us-central1/clusters/k")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		done := slices.Contains(p.removed, server)
		p.mu.Unlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("the brokers a create started after the reset were not removed")
}

type heldProvisioner struct {
	fakeProvisioner
	hold chan struct{}
}

func (p *heldProvisioner) Provision(ctx context.Context, spec Spec) ([]string, string, error) {
	select {
	case <-p.hold:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	return p.fakeProvisioner.Provision(ctx, spec)
}
