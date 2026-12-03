package alloydb

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestHostPorts (#2386): an instance with no address of its own takes two
// ports of its own at the shared address, in order from InstancePorts,
// which serve its 5432 and its pooler's 6432 as an address of its own
// does (TLS by default, require_connectors); it keeps them across a
// restart of this server, and frees them when deleted.
func TestHostPorts(t *testing.T) {
	ctx := context.Background()
	base := freePort(t, "127.0.0.1")
	var ports []int
	for p := base; p < base+50; p++ {
		ports = append(ports, p)
	}
	f := newFixture(t, Options{InstancePorts: ports})
	conn, err := f.s.ServeConnector("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.cluster(t, false)
	op, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ConnectionPoolConfig: &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true}}})
	wait(t, f.s, op, err)
	primary := cluster + "/instances/primary"
	d, p := f.s.HostPorts(primary)
	dPort, pPort := portOf(t, d), portOf(t, p)
	if !strings.HasPrefix(d, "127.0.0.1:") || dPort < base || dPort >= base+50 || pPort < base || pPort >= base+50 || dPort == pPort {
		t.Fatalf("the primary's ports: %s and %s; want two of 127.0.0.1:%d-%d", d, p, base, base+49)
	}

	// 5432's port needs TLS by default (ENCRYPTED_ONLY); 6432's is the
	// pooler, which the fake engine serves on its own fake server.
	if err := direct("127.0.0.1", dPort, "disable"); err == nil || !strings.Contains(err.Error(), "requires SSL") {
		t.Errorf("a plaintext connection to the primary's 5432: %v, want refused", err)
	}
	if err := direct("127.0.0.1", dPort, "require"); err != nil {
		t.Errorf("a TLS connection to the primary's 5432: %v", err)
	}
	before := len(f.eng.pool.queries)
	if err := direct("127.0.0.1", pPort, "require"); err != nil {
		t.Errorf("a TLS connection to the primary's 6432: %v", err)
	}
	if len(f.eng.pool.queries) == before {
		t.Error("the connection to the primary's 6432 did not reach the pooler")
	}

	// A second instance takes the next free ports.
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}}})
	wait(t, f.s, op, err)
	pd, pp := f.s.HostPorts(cluster + "/instances/pool")
	if pd == "" || pd == d || pd == p || pp == d || pp == p {
		t.Fatalf("the read pool's ports %s and %s; want two others than the primary's %s and %s", pd, pp, d, p)
	}

	// require_connectors refuses direct connections there too.
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary,
		ClientConnectionConfig: &alloydbpb.Instance_ClientConnectionConfig{RequireConnectors: true}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"client_connection_config.require_connectors"}}})
	wait(t, f.s, op, err)
	if err := direct("127.0.0.1", dPort, "require"); err == nil || !strings.Contains(err.Error(), "require_connectors") {
		t.Errorf("a direct connection with require_connectors: %v, want refused", err)
	}

	// A restart of this server keeps them.
	conn.Close()
	s2, err := NewServer(f.s.state, "", Options{Engine: f.eng, ConnectorHost: "127.0.0.1", InstancePorts: ports})
	if err != nil {
		t.Fatal(err)
	}
	conn2, err := s2.ServeConnector("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if d2, p2 := s2.HostPorts(primary); d2 != d || p2 != p {
		t.Errorf("after a restart the primary's ports are %s and %s, want %s and %s", d2, p2, d, p)
	}

	// Deleting the read pool frees its ports.
	op, err = s2.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: cluster + "/instances/pool"})
	wait(t, s2, op, err)
	if l, err := net.Listen("tcp", pd); err != nil {
		t.Errorf("the deleted read pool's 5432 port still listens: %v", err)
	} else {
		l.Close()
	}
	if a, _ := s2.HostPorts(cluster + "/instances/pool"); a != "" {
		t.Errorf("the deleted read pool still has a port: %s", a)
	}
}

func portOf(t *testing.T, addr string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("%q: %v", addr, err)
	}
	n, _ := strconv.Atoi(p)
	return n
}
