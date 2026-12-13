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
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func authNets(cidrs ...string) []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork {
	var out []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork
	for _, c := range cidrs {
		out = append(out, &alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{CidrRange: c})
	}
	return out
}

// TestPublicIPNetworkConfig2548: CreateInstance and UpdateInstance check
// network_config as connect-public-ip says: authorized external networks
// need public IP, are CIDR blocks and never private networks; disabling
// public IP by enable_public_ip alone leaves the list and fails
// INVALID_ARGUMENT, with the list cleared in the mask it succeeds;
// outbound public IP is for primary and secondary instances, which get
// two addresses.
func TestPublicIPNetworkConfig2548(t *testing.T) {
	nets := fakeNetworks{network: {"psa": mustCIDR(t, "10.20.0.0/24")}}
	f := newFixture(t, Options{Networks: func() Networks { return nets }})
	ctx := context.Background()
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, f.s, op, err)
	create := func(nc *alloydbpb.Instance_InstanceNetworkConfig) error {
		_, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary", ValidateOnly: true,
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, NetworkConfig: nc}})
		return err
	}
	for what, nc := range map[string]*alloydbpb.Instance_InstanceNetworkConfig{
		"networks without public IP": {AuthorizedExternalNetworks: authNets("64.233.160.0/16")},
		"not CIDR":                   {EnablePublicIp: true, AuthorizedExternalNetworks: authNets("64.233.160.1")},
		"garbage":                    {EnablePublicIp: true, AuthorizedExternalNetworks: authNets("example.com/8")},
		"10/8":                       {EnablePublicIp: true, AuthorizedExternalNetworks: authNets("64.233.160.0/16", "10.1.0.0/16")},
		"172.16/12":                  {EnablePublicIp: true, AuthorizedExternalNetworks: authNets("172.20.0.0/16")},
		"192.168/16":                 {EnablePublicIp: true, AuthorizedExternalNetworks: authNets("192.168.1.0/24")},
		"IPv6":                       {EnablePublicIp: true, AuthorizedExternalNetworks: authNets("2001:db8::/32")},
	} {
		if err := create(nc); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "network_config") {
			t.Errorf("%s: %v, want INVALID_ARGUMENT naming network_config", what, err)
		}
	}
	if err := create(&alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true, AuthorizedExternalNetworks: authNets("64.233.160.0/16", "127.0.0.1/32")}); err != nil {
		t.Errorf("public networks: %v", err)
	}

	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, OutboundPublicIpAddresses: []string{"1.2.3.4"},
			NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true, EnableOutboundPublicIp: true,
				AuthorizedExternalNetworks: authNets("64.233.160.0/16")}}})
	wait(t, f.s, op, err)
	name := cluster + "/instances/primary"
	get := func() *alloydbpb.Instance {
		in, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	in := get()
	out := in.GetOutboundPublicIpAddresses()
	if len(out) != 2 || out[0] == out[1] || !outboundPool.Contains(net.ParseIP(out[0])) || !outboundPool.Contains(net.ParseIP(out[1])) {
		t.Fatalf("outbound_public_ip_addresses = %q, want two addresses of %s", out, outboundPool)
	}

	update := func(nc *alloydbpb.Instance_InstanceNetworkConfig, paths ...string) error {
		op, err := f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
			Instance: &alloydbpb.Instance{Name: name, NetworkConfig: nc}})
		if err != nil {
			return err
		}
		wait(t, f.s, op, nil)
		return nil
	}
	// Disabling public IP alone leaves the list: INVALID_ARGUMENT.
	if err := update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.enable_public_ip"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("disabling public IP with the list left: %v, want INVALID_ARGUMENT", err)
	}
	// Replacing the list alone keeps public IP and outbound public IP.
	if err := update(&alloydbpb.Instance_InstanceNetworkConfig{AuthorizedExternalNetworks: authNets("8.8.8.0/24")},
		"networkConfig.authorizedExternalNetworks"); err != nil {
		t.Fatal(err)
	}
	in = get()
	if !in.GetNetworkConfig().GetEnablePublicIp() || !in.GetNetworkConfig().GetEnableOutboundPublicIp() ||
		len(in.GetNetworkConfig().GetAuthorizedExternalNetworks()) != 1 || in.GetNetworkConfig().GetAuthorizedExternalNetworks()[0].GetCidrRange() != "8.8.8.0/24" {
		t.Errorf("after replacing the list: %v", in.GetNetworkConfig())
	}
	if got := in.GetOutboundPublicIpAddresses(); len(got) != 2 || got[0] != out[0] || got[1] != out[1] {
		t.Errorf("an update changed the outbound addresses %q to %q", out, got)
	}
	if err := update(&alloydbpb.Instance_InstanceNetworkConfig{AuthorizedExternalNetworks: authNets("192.168.0.0/16")},
		"network_config.authorized_external_networks"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a private network by update: %v, want INVALID_ARGUMENT", err)
	}
	if err := update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.bogus"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("network_config.bogus: %v, want INVALID_ARGUMENT", err)
	}
	// With the list cleared in the same mask, public IP goes.
	if err := update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.enable_public_ip", "network_config.authorized_external_networks"); err != nil {
		t.Fatalf("disabling public IP and clearing the list: %v", err)
	}
	in = get()
	if in.GetPublicIpAddress() != "" || in.GetNetworkConfig().GetEnablePublicIp() || len(in.GetNetworkConfig().GetAuthorizedExternalNetworks()) != 0 {
		t.Errorf("after disabling public IP: %v, public_ip_address %q", in.GetNetworkConfig(), in.GetPublicIpAddress())
	}
	// Outbound public IP off takes the addresses away.
	if err := update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.enable_outbound_public_ip"); err != nil {
		t.Fatal(err)
	}
	if got := get().GetOutboundPublicIpAddresses(); len(got) != 0 {
		t.Errorf("outbound public IP off: addresses %q", got)
	}

	// A read pool cannot have outbound public IP.
	_, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
			NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnableOutboundPublicIp: true}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "primary and secondary") {
		t.Errorf("a read pool with outbound public IP: %v, want INVALID_ARGUMENT", err)
	}
}

// TestPublicIPAuthorizedNetworks2548: a direct connection at an
// instance's public IP comes only from an authorized external network;
// one at its private IP, and the connectors', are not checked.
func TestPublicIPAuthorizedNetworks2548(t *testing.T) {
	nets := fakeNetworks{network: {"psa": mustCIDR(t, "10.20.0.0/24")}}
	f := newFixture(t, Options{Networks: func() Networks { return nets }})
	conn, err := f.s.ServeConnector("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, f.s, op, err)
	name := cluster + "/instances/primary"
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true, AuthorizedExternalNetworks: authNets("203.0.113.0/24")}}})
	wait(t, f.s, op, err)
	hp := func(a string) (string, int) {
		h, p, err := net.SplitHostPort(a)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := strconv.Atoi(p)
		return h, n
	}
	pub, _ := f.s.HostPorts(name)
	if pub == "" {
		t.Fatal("no direct address for the primary")
	}
	h, p := hp(pub)
	if err := direct(h, p, "require"); err == nil {
		t.Errorf("a direct connection from 127.0.0.1 at the public IP %s with 203.0.113.0/24 authorized: accepted, want refused", pub)
	}
	// The private IP is not checked.
	eps := f.s.PrivateEndpoints()
	if len(eps) != 1 {
		t.Fatalf("PrivateEndpoints = %+v", eps)
	}
	if h2, p2 := hp(eps[0].Direct); direct(h2, p2, "require") != nil {
		t.Errorf("a direct connection at the private IP %s: refused", eps[0].Direct)
	}
	// The connectors need no authorized network.
	cert, pool := clientCert(t, f.s, true)
	c, resp := dialConnector(t, conn.Addr(), "127.0.0.1", cert, pool, &connectorspb.MetadataExchangeRequest{
		AuthType: connectorspb.MetadataExchangeRequest_DB_NATIVE})
	if resp.GetResponseCode() != connectorspb.MetadataExchangeResponse_OK {
		t.Fatalf("connectors at the public IP: %v", resp)
	}
	query(t, c)

	// Authorizing the loopback range lets it in.
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network_config.authorized_external_networks"}},
		Instance: &alloydbpb.Instance{Name: name, NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{AuthorizedExternalNetworks: authNets("203.0.113.0/24", "127.0.0.1/32")}}})
	wait(t, f.s, op, err)
	pub, _ = f.s.HostPorts(name)
	h, p = hp(pub)
	if err := direct(h, p, "require"); err != nil {
		t.Errorf("a direct connection from 127.0.0.1 with 127.0.0.1/32 authorized: %v", err)
	}
	// An empty list: no direct connection at the public IP at all.
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network_config.authorized_external_networks"}},
		Instance: &alloydbpb.Instance{Name: name, NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{}}})
	wait(t, f.s, op, err)
	if err := direct(h, p, "require"); err == nil {
		t.Errorf("a direct connection with no authorized networks: accepted, want refused")
	}
}

// TestPoolingNotOverPublicIP2574: "Managed connection pooling isn't
// supported for public IP connections". 6432 at an instance's public IP
// resets every connection, from an authorized network too, while 5432
// there takes it; the private IP's 6432 pools, and HostPorts names it
// for the pooler.
func TestPoolingNotOverPublicIP2574(t *testing.T) {
	nets := fakeNetworks{network: {"psa": mustCIDR(t, "10.20.0.0/24")}}
	f := newFixture(t, Options{Networks: func() Networks { return nets }})
	conn, err := f.s.ServeConnector("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()
	op, err := f.s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
	wait(t, f.s, op, err)
	name := cluster + "/instances/primary"
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			ConnectionPoolConfig: &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true},
			NetworkConfig:        &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true, AuthorizedExternalNetworks: authNets("127.0.0.1/32")}}})
	wait(t, f.s, op, err)
	hp := func(a string) (string, int) {
		h, p, err := net.SplitHostPort(a)
		if err != nil {
			t.Fatalf("%q: %v", a, err)
		}
		n, _ := strconv.Atoi(p)
		return h, n
	}
	eps := f.s.PrivateEndpoints()
	if len(eps) != 1 {
		t.Fatalf("PrivateEndpoints = %+v", eps)
	}
	pub, pooler := f.s.HostPorts(name)
	publicPooler := f.s.PublicPooler(name)
	if pooler != eps[0].Pooler {
		t.Errorf("HostPorts' pooler %q, want the private IP's 6432 %q", pooler, eps[0].Pooler)
	}
	if publicPooler == "" || publicPooler == pooler {
		t.Fatalf("PublicPooler %q (pooler %q), want the public IP's 6432", publicPooler, pooler)
	}
	if h, p := hp(pub); direct(h, p, "require") != nil {
		t.Errorf("5432 at the public IP %s from an authorized network: refused", pub)
	}
	h, p := hp(publicPooler)
	err = direct(h, p, "require")
	// The reset reaches the client as ECONNRESET on a read, or, when it
	// arrives before the client's SSLRequest write completes (as it can
	// on macOS), as EPIPE ("broken pipe") on that write: both are the
	// peer's RST.
	if err == nil || !(strings.Contains(err.Error(), "reset") || strings.Contains(err.Error(), "broken pipe")) {
		t.Errorf("6432 at the public IP %s: %v, want the connection reset", publicPooler, err)
	}
	// Plaintext is reset too, before anything is read.
	if err := direct(h, p, "disable"); err == nil {
		t.Errorf("6432 at the public IP %s without SSL: accepted", publicPooler)
	}
	if h, p := hp(pooler); direct(h, p, "require") != nil {
		t.Errorf("6432 at the private IP %s: refused", pooler)
	}

	// Public IP off: the instance's address is no public IP, and its 6432
	// pools there again.
	op, err = f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network_config"}},
		Instance: &alloydbpb.Instance{Name: name, NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{}}})
	wait(t, f.s, op, err)
	if a := f.s.PublicPooler(name); a != "" {
		t.Errorf("PublicPooler without public IP: %q, want none", a)
	}
	if err := direct(h, p, "require"); err != nil {
		t.Errorf("6432 at the instance's address %s without public IP: %v", publicPooler, err)
	}
}

// TestOutboundPublicIPEgress2573: a server runs with its own connections
// let out only while its instance has outbound public IP. Start is given
// it with the spec; turning it on or off is an operation that sets the
// running server's egress (Egress) without restarting it; a read pool's
// servers never have it.
func TestOutboundPublicIPEgress2573(t *testing.T) {
	f := newFixture(t, Options{})
	ctx := context.Background()
	f.cluster(t, false)
	name := cluster + "/instances/primary"
	op, err := f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnableOutboundPublicIp: true}}})
	wait(t, f.s, op, err)
	server := serverName(name)
	spec := func(s string) ServerSpec {
		f.eng.mu.Lock()
		defer f.eng.mu.Unlock()
		return f.eng.running[s]
	}
	if !spec(server).OutboundPublicIP {
		t.Errorf("a primary created with outbound public IP started with its egress closed")
	}
	op, err = f.s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "pool",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
			MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
	wait(t, f.s, op, err)
	if spec(nodeServer(cluster+"/instances/pool", 0)).OutboundPublicIP {
		t.Errorf("a read pool's server started with its egress open")
	}

	set := func(on bool) *alloydbpb.Instance {
		t.Helper()
		op, err := f.s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network_config.enable_outbound_public_ip"}},
			Instance: &alloydbpb.Instance{Name: name, NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnableOutboundPublicIp: on}}})
		wait(t, f.s, op, err)
		in, err := f.s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	in := set(false)
	if spec(server).OutboundPublicIP || !f.eng.called("outbound "+server+" false") || len(in.GetOutboundPublicIpAddresses()) != 0 || in.GetReconciling() {
		t.Errorf("outbound public IP off: egress open %v, calls %v, addresses %q, reconciling %v", spec(server).OutboundPublicIP, f.eng.calls,
			in.GetOutboundPublicIpAddresses(), in.GetReconciling())
	}
	if f.eng.called("restart " + server) {
		t.Errorf("turning outbound public IP off restarted the server: %v", f.eng.calls)
	}
	in = set(true)
	if !spec(server).OutboundPublicIP || !f.eng.called("outbound "+server+" true") || len(in.GetOutboundPublicIpAddresses()) != 2 {
		t.Errorf("outbound public IP on: egress open %v, calls %v, addresses %q", spec(server).OutboundPublicIP, f.eng.calls, in.GetOutboundPublicIpAddresses())
	}
	// A change that leaves it as it was sets nothing.
	n := len(f.eng.calls)
	set(true)
	f.eng.mu.Lock()
	extra := f.eng.calls[n:]
	f.eng.mu.Unlock()
	for _, c := range extra {
		if strings.HasPrefix(c, "outbound ") {
			t.Errorf("an update that kept outbound public IP on set the egress again: %v", extra)
		}
	}
}
