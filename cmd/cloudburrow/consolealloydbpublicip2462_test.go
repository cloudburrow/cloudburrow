package main

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// Connectivity's Enable Public IP and Authorized external networks
// (#2462), with Google's rules (connect-public-ip): the list needs public
// IP, holds CIDR blocks and no private network, and goes with public IP.
func TestConsoleAlloyDBPublicIPConfig2462(t *testing.T) {
	prev := &alloydbpb.Instance_InstanceNetworkConfig{EnableOutboundPublicIp: true, Network: "projects/p/global/networks/n",
		AuthorizedExternalNetworks: []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{{CidrRange: "64.233.160.0/16"}}}
	nc, err := alloyDBPublicIPConfig(map[string]string{"publicIp": "true", "authorizedNetworks": " 64.233.160.0/16, 203.0.113.7/32 "}, prev)
	if err != nil {
		t.Fatal(err)
	}
	if !nc.GetEnablePublicIp() || !nc.GetEnableOutboundPublicIp() || nc.GetNetwork() != prev.GetNetwork() || len(nc.GetAuthorizedExternalNetworks()) != 2 ||
		nc.GetAuthorizedExternalNetworks()[1].GetCidrRange() != "203.0.113.7/32" {
		t.Errorf("config = %v", nc)
	}
	if len(prev.GetAuthorizedExternalNetworks()) != 1 {
		t.Errorf("the instance's own config changed: %v", prev)
	}
	// Clearing Enable Public IP clears the list, as Google's console does.
	nc, err = alloyDBPublicIPConfig(map[string]string{"publicIp": "false", "authorizedNetworks": "64.233.160.0/16"}, prev)
	if err != nil || nc.GetEnablePublicIp() || len(nc.GetAuthorizedExternalNetworks()) != 0 || !nc.GetEnableOutboundPublicIp() {
		t.Errorf("disabled: %v %v", nc, err)
	}
	for _, bad := range []string{"64.233.160.0", "10.0.0.0/8", "192.168.1.0/24", "172.16.0.0/12", "fd00::/8", "1.2.3.0/24,1.2.3.0/24"} {
		if _, err := alloyDBPublicIPConfig(map[string]string{"publicIp": "true", "authorizedNetworks": bad}, nil); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Create cluster and Create primary instance have Connectivity's fields,
// and a primary's Edit (not a read pool's) fills them from the instance.
func TestConsoleAlloyDBPublicIPFields2462(t *testing.T) {
	names := func(fs []console.Field) string {
		var n []string
		for _, f := range fs {
			if f.Name == "publicIp" || f.Name == "authorizedNetworks" {
				n = append(n, f.Label+"@"+f.Section+"?"+f.ShowWhen+"="+f.Default)
			}
		}
		return strings.Join(n, "|")
	}
	_, create := alloyDBProvider{}.CreateForm()
	if got := names(create); got != "Enable Public IP@Connectivity?=false|Authorized external networks@Connectivity?publicIp=" {
		t.Errorf("Create cluster: %s", got)
	}
	ctx := context.Background()
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	c := &alloydbpb.Cluster{Name: "projects/p1/locations/us-central1/clusters/c1", DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16}
	in := &alloydbpb.Instance{Name: c.GetName() + "/instances/primary", InstanceType: alloydbpb.Instance_PRIMARY, State: alloydbpb.Instance_READY,
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true,
			AuthorizedExternalNetworks: []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{{CidrRange: "64.233.160.0/16"}, {CidrRange: "203.0.113.0/24"}}}}
	if got := names(alloyDBInstanceEdit(ctx, api, c, in).Fields); got != "Enable Public IP@Connectivity?=true|Authorized external networks@Connectivity?publicIp=64.233.160.0/16,203.0.113.0/24" {
		t.Errorf("a primary's Edit: %s", got)
	}
	pool := &alloydbpb.Instance{Name: c.GetName() + "/instances/pool", InstanceType: alloydbpb.Instance_READ_POOL, State: alloydbpb.Instance_READY,
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}}
	if got := names(alloyDBInstanceEdit(ctx, api, c, pool).Fields); got != "" {
		t.Errorf("a read pool's Edit: %s", got)
	}
	props := func(ps []console.Property) string {
		var s []string
		for _, p := range ps {
			s = append(s, p.Label+"="+p.Value)
		}
		return strings.Join(s, "|")
	}
	if got := props(alloyDBPublicIPProperties(in, "127.0.0.9")); got != "Public IP Connectivity=Enabled|Public IP address=127.0.0.9|Authorized external networks=64.233.160.0/16, 203.0.113.0/24|Outbound Public IP=Disabled" {
		t.Errorf("Connectivity: %s", got)
	}
	if got := props(alloyDBPublicIPProperties(pool, "")); got != "Public IP Connectivity=Disabled|Outbound Public IP=Disabled" {
		t.Errorf("Connectivity without public IP: %s", got)
	}
}
