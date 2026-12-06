//go:build compat

package compat

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// alloyDBNets are authorized external networks.
func alloyDBNets(cidrs ...string) []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork {
	var out []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork
	for _, c := range cidrs {
		out = append(out, &alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{CidrRange: c})
	}
	return out
}

// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance
//
// TestAlloyDBPublicIPAuthorizedNetworks2548 (#2548): through the official
// Go client, network_config is checked as connect-public-ip says
// (authorized external networks need public IP, are CIDR blocks, never a
// private network; disabling public IP alone leaves the list and fails
// INVALID_ARGUMENT; outbound public IP is for primary and secondary
// instances, which report two outbound_public_ip_addresses); and on the
// server a direct PostgreSQL connection at the public IP is refused from
// an address outside the authorized networks and accepted once the
// address is in them, while the official Go connector at the public IP
// needs no authorized network.
func TestAlloyDBPublicIPAuthorizedNetworks2548(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvAlloyDB)
	if alloyDBComputeAddr(h) == "" {
		// Without private services access the public IP is the instance's
		// only address, and nothing tells a public connection apart.
		t.Skip("Compute Engine is not served: no private services access, so no separate public IP")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	c := alloyDBClients(t, h)["grpc"]
	name, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "adpub", &alloydbpb.Instance{
		NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true, EnableOutboundPublicIp: true,
			AuthorizedExternalNetworks: alloyDBNets("198.51.100.0/24")}})
	pname := name + "/instances/primary"
	if net.ParseIP(primary.GetPublicIpAddress()) == nil || primary.GetPublicIpAddress() == primary.GetIpAddress() {
		t.Fatalf("public_ip_address %q, ip_address %q: want a public IP apart from the private IP", primary.GetPublicIpAddress(), primary.GetIpAddress())
	}
	out := primary.GetOutboundPublicIpAddresses()
	if len(out) != 2 || out[0] == out[1] || net.ParseIP(out[0]) == nil || net.ParseIP(out[1]) == nil {
		t.Errorf("outbound_public_ip_addresses = %q, want two addresses", out)
	}

	invalid := func(what string, err error) {
		t.Helper()
		if alloyDBCode(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want INVALID_ARGUMENT", what, err)
		}
	}
	for what, nc := range map[string]*alloydbpb.Instance_InstanceNetworkConfig{
		"authorized networks without public IP": {AuthorizedExternalNetworks: alloyDBNets("64.233.160.0/16")},
		"not in CIDR format":                    {EnablePublicIp: true, AuthorizedExternalNetworks: alloyDBNets("64.233.160.7")},
		"a private network":                     {EnablePublicIp: true, AuthorizedExternalNetworks: alloyDBNets("10.10.0.0/16")},
	} {
		_, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "pool", ValidateOnly: true,
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
				MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}, NetworkConfig: nc}})
		invalid(what, err)
	}
	_, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "pool", ValidateOnly: true,
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
			MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
			NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnableOutboundPublicIp: true}}})
	if alloyDBCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "primary and secondary") {
		t.Errorf("a read pool with outbound public IP: %v, want INVALID_ARGUMENT", err)
	}

	update := func(nc *alloydbpb.Instance_InstanceNetworkConfig, paths ...string) (*alloydbpb.Instance, error) {
		op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
			Instance: &alloydbpb.Instance{Name: pname, NetworkConfig: nc}})
		if err != nil {
			return nil, err
		}
		return waitLRO(ctx, op)
	}
	_, err = update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.enable_public_ip")
	invalid("disabling public IP with the authorized networks left", err)

	// The server: a direct connection from the host (127.0.0.1) at the
	// public IP is refused; the connector is not checked.
	direct, _ := alloyDBInstancePorts(t, h, name, primary)
	if direct == "" {
		t.Fatalf("no direct address for %s", pname)
	}
	dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
	if conn, err := alloyDBDirectErrAt(dctx, direct, "postgres", "burrow-pw", "require"); err == nil {
		_ = conn.Close(ctx)
		t.Errorf("a direct connection from 127.0.0.1 to the public IP (%s) with only 198.51.100.0/24 authorized: accepted, want refused", direct)
	}
	dcancel()
	var one int
	if err := alloyDBConn(ctx, t, alloyDBDialer(t, h), pname, "postgres", "burrow-pw").QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Errorf("the connector at the public IP: %d, %v", one, err)
	}

	// The host's address authorized: the direct connection is served.
	in, err := update(&alloydbpb.Instance_InstanceNetworkConfig{AuthorizedExternalNetworks: alloyDBNets("198.51.100.0/24", "127.0.0.1/32")},
		"network_config.authorized_external_networks")
	if err != nil {
		t.Fatal(err)
	}
	if !in.GetNetworkConfig().GetEnablePublicIp() || !in.GetNetworkConfig().GetEnableOutboundPublicIp() || len(in.GetOutboundPublicIpAddresses()) != 2 {
		t.Errorf("replacing the list changed the rest of network_config: %v, outbound %q", in.GetNetworkConfig(), in.GetOutboundPublicIpAddresses())
	}
	direct, _ = alloyDBInstancePorts(t, h, name, in)
	pg := alloyDBDirectAt(ctx, t, direct, "postgres", "burrow-pw", "require")
	if err := pg.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Errorf("SELECT 1 directly at the public IP from an authorized network: %d, %v", one, err)
	}

	// Disabling public IP with the list cleared in the same mask.
	in, err = update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.enable_public_ip", "network_config.authorized_external_networks")
	if err != nil {
		t.Fatalf("disabling public IP and clearing the list: %v", err)
	}
	if in.GetPublicIpAddress() != "" || len(in.GetNetworkConfig().GetAuthorizedExternalNetworks()) != 0 {
		t.Errorf("after disabling public IP: public_ip_address %q, networks %v", in.GetPublicIpAddress(), in.GetNetworkConfig().GetAuthorizedExternalNetworks())
	}
	// Outbound public IP off takes its addresses away.
	in, err = update(&alloydbpb.Instance_InstanceNetworkConfig{}, "network_config.enable_outbound_public_ip")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: pname}); err != nil || len(got.GetOutboundPublicIpAddresses()) != 0 || len(in.GetOutboundPublicIpAddresses()) != 0 {
		t.Errorf("outbound public IP off: %v, %v", got.GetOutboundPublicIpAddresses(), err)
	}
}
