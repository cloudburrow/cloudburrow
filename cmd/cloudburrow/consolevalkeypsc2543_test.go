package main

import (
	"testing"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
)

// TestConsoleValkeyPSCConnections2543: the instance page's Connections tab
// holds its endpoints and a table of its Private Service Connect
// connections (#2543), each by its forwarding rule, with the address,
// port, network, project, connection type, IP version and status, from
// endpoints and the deprecated psc_auto_connections alike.
func TestConsoleValkeyPSCConnections2543(t *testing.T) {
	inst := &memorystorepb.Instance{
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{IpAddress: "10.9.0.4", Ports: &memorystorepb.PscAutoConnection_Port{Port: 6379},
			Network: "projects/p/global/networks/net1", ProjectId: "p", PscConnectionId: "123",
			ForwardingRule:      "https://www.googleapis.com/compute/v1/projects/p/regions/us-central1/forwardingRules/sca-auto-fr-0a1b2c3d",
			ConnectionType:      memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY,
			PscConnectionStatus: memorystorepb.PscConnectionStatus_ACTIVE, IpVersion: memorystorepb.IpVersion_IPV4}},
		Endpoints: []*memorystorepb.Instance_InstanceEndpoint{{Connections: []*memorystorepb.Instance_ConnectionDetail{{
			Connection: &memorystorepb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &memorystorepb.PscAutoConnection{
				Network: "projects/p/global/networks/net6", ProjectId: "p", IpVersion: memorystorepb.IpVersion_IPV6,
				ConnectionType:      memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY,
				PscConnectionStatus: memorystorepb.PscConnectionStatus_NOT_FOUND}}}}}},
	}
	sec := valkeyPSCConnections(inst)
	if sec.ID != "psc-connections" || sec.Group != "Connections" || valkeyConnectionsTab(nil).Group != "Connections" || len(sec.Listing.Items) != 2 {
		t.Fatalf("section %+v", sec)
	}
	a, b := sec.Listing.Items[0], sec.Listing.Items[1]
	if a.Name != "sca-auto-fr-0a1b2c3d" || a.Fields["IP address"] != "10.9.0.4" || a.Fields["Port"] != "6379" || a.Fields["Network"] != "net1" ||
		a.Fields["Connection type"] != "Discovery" || a.Fields["PSC connection ID"] != "123" || a.Fields["IP version"] != "IPv4" || a.Fields["Status"] != "Active" {
		t.Errorf("made connection %+v", a)
	}
	if b.Name != "—" || b.Fields["IP address"] != "—" || b.Fields["IP version"] != "IPv6" || b.Fields["Status"] != "Not found" || b.Fields["Connection type"] != "Primary" {
		t.Errorf("unmade connection %+v", b)
	}
}
