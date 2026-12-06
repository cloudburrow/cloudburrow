package main

// AlloyDB public IP in the console (#2462): Connectivity's Enable Public
// IP and Authorized external networks on Create cluster's primary
// instance, Create primary instance and a primary's Edit, as Google's
// pages have them (https://docs.cloud.google.com/alloydb/docs/connect-public-ip),
// and the primary's public IP address in the cluster's Connectivity.
// Applications outside the cluster's VPC network (the connectors' and the
// Auth Proxy's --public-ip, TestAlloyDBConnectorsSendRealSQL) reach the
// instance there once its network has private services access.

import (
	"fmt"
	"net"
	"strings"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// alloyDBConnectivitySection is the heading Google's instance pages put
// Enable Public IP under.
const alloyDBConnectivitySection = "Connectivity"

// alloyDBPublicIPFields are Connectivity's Enable Public IP and, shown when
// it is checked, Authorized external networks, filled from in (nil for a
// new instance). section is the form's section for them ("" for a form
// without sections).
func alloyDBPublicIPFields(in *alloydbpb.Instance, section string) []console.Field {
	on := "false"
	var nets []string
	if nc := in.GetNetworkConfig(); nc.GetEnablePublicIp() {
		on = "true"
		for _, n := range nc.GetAuthorizedExternalNetworks() {
			nets = append(nets, n.GetCidrRange())
		}
	}
	return []console.Field{
		{Name: "publicIp", Label: "Enable Public IP", Type: "checkbox", Section: section, Default: on,
			Help: "The instance gets a public IP address, which the AlloyDB connectors and the Auth Proxy reach from outside the cluster's VPC network " +
				"(their public IP option); direct connections must come from an authorized external network."},
		{Name: "authorizedNetworks", Label: "Authorized external networks", Type: "text", Section: section, ShowWhen: "publicIp",
			Default: strings.Join(nets, ","), Browse: "my-ip",
			Help: "CIDR ranges, separated by commas, such as 64.233.160.0/16; not a private network. Each update replaces the whole list. " +
				"The connectors and the Auth Proxy need none."},
	}
}

// alloyDBPublicIPConfig is the instance network configuration the fields'
// values ask for, keeping the rest of prev (nil for a new instance): its
// outbound public IP, network and range override. Google's rules: authorized networks need public IP, each is
// a CIDR block and none a private network; clearing Enable Public IP
// clears the list.
func alloyDBPublicIPConfig(values map[string]string, prev *alloydbpb.Instance_InstanceNetworkConfig) (*alloydbpb.Instance_InstanceNetworkConfig, error) {
	nc := &alloydbpb.Instance_InstanceNetworkConfig{}
	if prev != nil {
		nc = proto.Clone(prev).(*alloydbpb.Instance_InstanceNetworkConfig)
	}
	nc.EnablePublicIp, nc.AuthorizedExternalNetworks = on(values["publicIp"]), nil
	if v, ok := values["outboundPublicIp"]; ok {
		// Outbound Public IP Connectivity (#2548), on Edit.
		nc.EnableOutboundPublicIp = on(v)
	}
	list := strings.TrimSpace(values["authorizedNetworks"])
	if !nc.EnablePublicIp {
		// The console clears the list with public IP (connect-public-ip,
		// "Disable public IP").
		return nc, nil
	}
	seen := map[string]bool{}
	for _, raw := range strings.Split(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		ip, n, err := net.ParseCIDR(raw)
		if err != nil {
			return nil, fmt.Errorf("authorized external network %q is not a CIDR range, such as 64.233.160.0/16", raw)
		}
		if ip.IsPrivate() {
			return nil, fmt.Errorf("authorized external network %s is a private network: private networks cannot be authorized", raw)
		}
		if seen[n.String()] {
			return nil, fmt.Errorf("authorized external network %s is listed twice", raw)
		}
		seen[n.String()] = true
		nc.AuthorizedExternalNetworks = append(nc.AuthorizedExternalNetworks,
			&alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{CidrRange: raw})
	}
	return nc, nil
}

// alloyDBPublicIPProperties are the cluster Connectivity's public IP
// rows for the primary in and its connection info's public address.
// UNVERIFIED (docs re-read 2026-12-05:
// https://docs.cloud.google.com/alloydb/docs/connect-public-ip): Google's
// Connectivity page shows "Public IP Connectivity" but connect-public-ip
// does not name the row that holds the address; "Public IP address"
// follows the gcloud field name.
func alloyDBPublicIPProperties(in *alloydbpb.Instance, publicIP string) []console.Property {
	if !in.GetNetworkConfig().GetEnablePublicIp() {
		return append([]console.Property{{Label: "Public IP Connectivity", Value: "Disabled"}}, alloyDBOutboundProperties(in)...)
	}
	var nets []string
	for _, n := range in.GetNetworkConfig().GetAuthorizedExternalNetworks() {
		nets = append(nets, n.GetCidrRange())
	}
	return append([]console.Property{{Label: "Public IP Connectivity", Value: "Enabled"},
		{Label: "Public IP address", Value: kmsOrDash(publicIP)},
		{Label: "Authorized external networks", Value: kmsOrDash(strings.Join(nets, ", "))}}, alloyDBOutboundProperties(in)...)
}
