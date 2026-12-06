package main

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// Outbound Public IP Connectivity, Use my IP and View connectivity
// configuration (#2548): a primary's and a secondary's Edit have Enable
// Outbound Public IP, a read pool's not; Authorized external networks
// has Use my IP; Connectivity shows the outbound addresses; each
// instance row has View connectivity configuration.
func TestConsoleAlloyDBOutboundPublicIP2548(t *testing.T) {
	ctx := context.Background()
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	c := &alloydbpb.Cluster{Name: "projects/p1/locations/us-central1/clusters/c1", DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16}
	field := func(fs []console.Field, name string) *console.Field {
		for i := range fs {
			if fs[i].Name == name {
				return &fs[i]
			}
		}
		return nil
	}
	in := &alloydbpb.Instance{Name: c.GetName() + "/instances/primary", InstanceType: alloydbpb.Instance_PRIMARY, State: alloydbpb.Instance_READY,
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}, OutboundPublicIpAddresses: []string{"192.0.2.1", "192.0.2.2"},
		NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true, EnableOutboundPublicIp: true}}
	edit := alloyDBInstanceEdit(ctx, api, c, in).Fields
	if f := field(edit, "outboundPublicIp"); f == nil || f.Label != "Enable Outbound Public IP" || f.Subsection != "Outbound Public IP Connectivity" || f.Default != "true" {
		t.Errorf("a primary's Edit: Enable Outbound Public IP %+v", f)
	}
	if f := field(edit, "authorizedNetworks"); f == nil || f.Browse != "my-ip" {
		t.Errorf("Authorized external networks has no Use my IP: %+v", f)
	}
	sec := &alloydbpb.Instance{Name: c.GetName() + "/instances/secondary", InstanceType: alloydbpb.Instance_SECONDARY, State: alloydbpb.Instance_READY,
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}
	if f := field(alloyDBInstanceEdit(ctx, api, c, sec).Fields, "outboundPublicIp"); f == nil || f.Default != "false" {
		t.Errorf("a secondary's Edit: Enable Outbound Public IP %+v", f)
	}
	pool := &alloydbpb.Instance{Name: c.GetName() + "/instances/pool", InstanceType: alloydbpb.Instance_READ_POOL, State: alloydbpb.Instance_READY,
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}}
	if f := field(alloyDBInstanceEdit(ctx, api, c, pool).Fields, "outboundPublicIp"); f != nil {
		t.Errorf("a read pool's Edit has Enable Outbound Public IP: %+v", f)
	}
	var labels []string
	for _, p := range alloyDBOutboundProperties(in) {
		labels = append(labels, p.Label+"="+p.Value)
	}
	if got := strings.Join(labels, "|"); got != "Outbound Public IP=Enabled|Outbound public IP addresses=192.0.2.1, 192.0.2.2" {
		t.Errorf("Connectivity's outbound rows: %s", got)
	}
	nc, err := alloyDBPublicIPConfig(map[string]string{"publicIp": "true", "outboundPublicIp": "false"}, in.GetNetworkConfig())
	if err != nil || nc.GetEnableOutboundPublicIp() || !nc.GetEnablePublicIp() {
		t.Errorf("clearing Enable Outbound Public IP: %v %v", nc, err)
	}
	nc, err = alloyDBPublicIPConfig(map[string]string{"publicIp": "true"}, in.GetNetworkConfig())
	if err != nil || !nc.GetEnableOutboundPublicIp() {
		t.Errorf("a form without the field keeps outbound public IP: %v %v", nc, err)
	}
	acts := alloyDBInstanceRowActions(ctx, api, c, pool)
	if len(acts) != 2 || acts[1].Label != "View connectivity configuration" || !acts[1].Reveal {
		t.Errorf("an instance row's actions: %+v", acts)
	}
	p := alloyDBProvider{}
	if !p.CanReveal([]string{"c1", "instances", "pool"}) || p.CanReveal([]string{"c1"}) || p.CanReveal([]string{"c1", "query", "x"}) {
		t.Error("CanReveal")
	}
}
