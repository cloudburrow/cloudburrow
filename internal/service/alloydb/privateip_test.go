package alloydb

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydb/connectors/apiv1alpha/connectorspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeNetworks is Compute Engine's private services access ranges.
type fakeNetworks map[string]map[string]*net.IPNet

func (f fakeNetworks) AllocatedRanges(network string) map[string]*net.IPNet { return f[network] }

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPrivateIP (#2448): on a network with a private services access
// range an instance's ip_address is an address of it, from the top down,
// served at host addresses (PrivateEndpoints) as its own address is: SSL
// required, the connectors' metadata exchange on 5433; public IP stays a
// host address.
func TestPrivateIP(t *testing.T) {
	nets := fakeNetworks{network: {"psa": mustCIDR(t, "10.20.0.0/24"), "other": mustCIDR(t, "10.30.0.0/24")}}
	f := newFixture(t, Options{Networks: func() Networks { return nets }})
	conn, err := f.s.ServeConnector("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network, AllocatedIpRange: "psa"},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, f.s, op, err)
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true}}})
	wait(t, f.s, op, err)
	in, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/primary"})
	if err != nil {
		t.Fatal(err)
	}
	if in.GetIpAddress() != "10.20.0.254" {
		t.Fatalf("ip_address = %q, want 10.20.0.254 (allocated_ip_range psa, from the top)", in.GetIpAddress())
	}
	if ip := net.ParseIP(in.GetPublicIpAddress()); ip == nil || !ip.IsLoopback() {
		t.Errorf("public_ip_address = %q, want the host's", in.GetPublicIpAddress())
	}
	info, err := f.s.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: cluster + "/instances/primary"})
	if err != nil || info.GetIpAddress() != in.GetIpAddress() {
		t.Fatalf("connection info %v, %v; want ip_address %s", info, err, in.GetIpAddress())
	}

	eps := f.s.PrivateEndpoints()
	if len(eps) != 1 || eps[0].IP != "10.20.0.254" || eps[0].Network != network || eps[0].Instance != cluster+"/instances/primary" {
		t.Fatalf("PrivateEndpoints = %+v", eps)
	}
	ep := eps[0]
	hostPort := func(a string) (string, int) {
		h, p, err := net.SplitHostPort(a)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := strconv.Atoi(p)
		return h, n
	}
	h, p := hostPort(ep.Direct)
	if err := direct(h, p, "require"); err != nil {
		t.Errorf("5432 at %s with SSL: %v", ep.Direct, err)
	}
	if err := direct(h, p, "disable"); err == nil || !strings.Contains(err.Error(), "SSL") {
		t.Errorf("5432 at %s without SSL: %v, want refused (ENCRYPTED_ONLY)", ep.Direct, err)
	}
	cert, pool := clientCert(t, f.s, true)
	c, resp := dialConnector(t, ep.Connector, "10.20.0.254", cert, pool, &connectorspb.MetadataExchangeRequest{
		AuthType: connectorspb.MetadataExchangeRequest_DB_NATIVE})
	if resp.GetResponseCode() != connectorspb.MetadataExchangeResponse_OK {
		t.Fatalf("connectors at %s: %v", ep.Connector, resp)
	}
	query(t, c)
	// And at its public IP, the host's.
	c2, resp := dialConnector(t, conn.Addr(), "127.0.0.1", cert, pool, &connectorspb.MetadataExchangeRequest{
		AuthType: connectorspb.MetadataExchangeRequest_DB_NATIVE})
	if resp.GetResponseCode() != connectorspb.MetadataExchangeResponse_OK {
		t.Fatalf("connectors at the public IP: %v", resp)
	}
	query(t, c2)

	// A second instance takes the next address down.
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}}})
	wait(t, f.s, op, err)
	rp, _ := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: cluster + "/instances/pool"})
	if rp.GetIpAddress() != "10.20.0.253" {
		t.Errorf("the read pool's ip_address = %q, want 10.20.0.253", rp.GetIpAddress())
	}
	// Deleting it stops its private IP's listeners.
	op, err = f.s.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: cluster + "/instances/pool"})
	wait(t, f.s, op, err)
	if got := f.s.PrivateEndpoints(); len(got) != 1 {
		t.Errorf("after deleting the read pool PrivateEndpoints = %+v", got)
	}

}

// TestNetworkNotPeered (#2455): with Compute Engine served, a cluster on
// a network with no private services access range is refused as Google
// refuses it, FAILED_PRECONDITION with NETWORK_NOT_PEERED, and so is a
// secondary cluster's, a restore's, and an instance of a cluster whose
// network has lost its range. A Private Service Connect cluster needs no
// range, and with Compute Engine not served nothing is checked.
func TestNetworkNotPeered(t *testing.T) {
	nets := fakeNetworks{network: {"psa": mustCIDR(t, "10.20.0.0/24")}}
	f := newFixture(t, Options{Networks: func() Networks { return nets }})
	ctx := context.Background()
	lonely := "projects/p1/global/networks/lonely"
	notPeered := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "NETWORK_NOT_PEERED") || !strings.Contains(err.Error(), lonely) {
			t.Errorf("%s: %v, want FAILED_PRECONDITION NETWORK_NOT_PEERED for %s", what, err, lonely)
		}
	}
	_, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c2", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: lonely},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	notPeered("a cluster on a network with no range", err)
	_, err = f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c2", ValidateOnly: true, Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: "lonely"}}})
	notPeered("validate_only, the network by its bare name", err)
	if _, err := f.s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/c2"}); status.Code(err) != codes.NotFound {
		t.Errorf("the refused cluster: %v, want NotFound", err)
	}

	// The peered network's cluster and primary.
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, f.s, op, err)
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	wait(t, f.s, op, err)

	// A secondary cluster on the network with no range.
	_, err = f.s.CreateSecondaryCluster(ctx, &alloydbpb.CreateSecondaryClusterRequest{Parent: "projects/p1/locations/us-east1", ClusterId: "s1",
		Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: lonely},
			SecondaryConfig: &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: cluster}}})
	notPeered("a secondary cluster on a network with no range", err)

	// A PSC cluster needs none (and has no ip_address).
	op, err = f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "psc", Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, f.s, op, err)

	// The range deleted: a new instance of c1 is refused.
	delete(nets, network)
	lonely = network
	_, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}}})
	notPeered("an instance after the network's range is deleted", err)

	// Compute Engine not served: nothing to check, the loopback address.
	g := newFixture(t, Options{})
	op, err = g.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c3", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: "projects/p1/global/networks/lonely"},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, g.s, op, err)
	op, err = g.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: loc + "/clusters/c3", InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	wait(t, g.s, op, err)
	in, _ := g.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: loc + "/clusters/c3/instances/primary"})
	if ip := net.ParseIP(in.GetIpAddress()); ip == nil || !ip.IsLoopback() {
		t.Errorf("Compute Engine not served: ip_address = %q, want a loopback address", in.GetIpAddress())
	}
}

// TestPrivateIPRestart: an instance's private IP is served again when the
// listeners start over its recorded state.
func TestPrivateIPRestart(t *testing.T) {
	nets := fakeNetworks{network: {"psa": mustCIDR(t, "10.20.0.0/28")}}
	f := newFixture(t, Options{Networks: func() Networks { return nets }})
	f.cluster(t, false)
	f.primary(t)
	conn, err := f.s.ServeConnector("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	eps := f.s.PrivateEndpoints()
	if len(eps) != 1 || eps[0].IP != "10.20.0.14" {
		t.Fatalf("PrivateEndpoints = %+v, want 10.20.0.14", eps)
	}
	h, p, _ := net.SplitHostPort(eps[0].Direct)
	n, _ := strconv.Atoi(p)
	if err := direct(h, n, "require"); err != nil {
		t.Errorf("5432 at %s: %v", eps[0].Direct, err)
	}
}
