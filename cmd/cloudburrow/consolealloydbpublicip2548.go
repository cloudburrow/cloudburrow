package main

// AlloyDB outbound public IP and an instance's connectivity in the console
// (#2548), as https://docs.cloud.google.com/alloydb/docs/connect-public-ip
// (re-read 2026-12-05) has them: an existing primary or secondary
// instance's Edit has "Outbound Public IP Connectivity" with "Enable
// Outbound Public IP" ("You can only enable outbound public IP for primary
// and secondary instances"); "Connectivity" shows the instance's outbound
// addresses; and each instance under "Instances in your cluster" has
// "View connectivity configuration". The Use my IP button beside
// Authorized external networks is the field's Browse "my-ip".
//
// UNVERIFIED (re-read 2026-12-05): connect-public-ip names the "Outbound Public
// IP" option and the Connectivity page but not the row holding the two
// addresses; "Outbound public IP addresses" follows the API field.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// alloyDBOutboundSubsection is the heading Google's Edit puts Enable
// Outbound Public IP under.
const alloyDBOutboundSubsection = "Outbound Public IP Connectivity"

// alloyDBOutboundField is Edit's Enable Outbound Public IP, filled from
// in.
func alloyDBOutboundField(in *alloydbpb.Instance, section string) console.Field {
	v := "false"
	if in.GetNetworkConfig().GetEnableOutboundPublicIp() {
		v = "true"
	}
	return console.Field{Name: "outboundPublicIp", Label: "Enable Outbound Public IP", Type: "checkbox", Section: section,
		Subsection: alloyDBOutboundSubsection, Default: v,
		Help: "Two static outbound public IP addresses for connections the instance starts to external sources."}
}

// alloyDBOutboundProperties are Connectivity's outbound public IP rows.
func alloyDBOutboundProperties(in *alloydbpb.Instance) []console.Property {
	if !in.GetNetworkConfig().GetEnableOutboundPublicIp() {
		return []console.Property{{Label: "Outbound Public IP", Value: "Disabled"}}
	}
	return []console.Property{{Label: "Outbound Public IP", Value: "Enabled"},
		{Label: "Outbound public IP addresses", Value: kmsOrDash(strings.Join(in.GetOutboundPublicIpAddresses(), ", "))}}
}

// alloyDBConnectivityAction is an instance row's View connectivity
// configuration.
var alloyDBConnectivityAction = console.Action{ID: "view-connectivity", Label: "View connectivity configuration", Reveal: true}

// CanReveal is whether path is an instance's: [cluster, "instances",
// instance], whose connectivity configuration View connectivity
// configuration shows.
func (p alloyDBProvider) CanReveal(path []string) bool {
	return len(path) == 3 && path[1] == "instances"
}

// Reveal is the connectivity configuration of the instance at path, one
// "label: value" line each.
func (p alloyDBProvider) Reveal(ctx context.Context, project string, path []string) (string, string, error) {
	if !p.CanReveal(path) {
		return "", "", fmt.Errorf("not an instance: %s", strings.Join(path, "/"))
	}
	s, c, err := p.cluster(ctx, project, path[0])
	if err != nil {
		return "", "", err
	}
	in, err := s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: c.GetName() + "/instances/" + path[2]})
	if err != nil {
		return "", "", err
	}
	props := alloyDBInstanceConnectivity(ctx, s, in)
	lines := make([]string, 0, len(props))
	for _, pr := range props {
		lines = append(lines, pr.Label+": "+pr.Value)
	}
	return "Connectivity configuration of " + path[2], strings.Join(lines, "\n"), nil
}

// alloyDBInstanceConnectivity are an instance's connectivity rows.
func alloyDBInstanceConnectivity(ctx context.Context, s *alloydb.Server, in *alloydbpb.Instance) []console.Property {
	props := []console.Property{{Label: "Instance URI", Value: in.GetName()}}
	if psc := in.GetPscInstanceConfig().GetPscDnsName(); psc != "" {
		props = append(props, console.Property{Label: "PSC DNS name", Value: psc})
	} else {
		props = append(props, console.Property{Label: "Private IP", Value: kmsOrDash(in.GetIpAddress())})
	}
	props = append(props, console.Property{Label: "Connector port", Value: strconv.Itoa(alloydb.ConnectorPort)})
	public := in.GetPublicIpAddress()
	if info, err := s.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: in.GetName()}); err == nil {
		public = info.GetPublicIpAddress()
	}
	props = append(props, alloyDBPublicIPProperties(in, public)...)
	ssl := "Only allow SSL connections"
	if in.GetClientConnectionConfig().GetSslConfig().GetSslMode() == alloydbpb.SslConfig_ALLOW_UNENCRYPTED_AND_ENCRYPTED {
		ssl = "Allow unencrypted connections"
	}
	props = append(props, console.Property{Label: "SSL", Value: ssl})
	mtls := "Disabled"
	if in.GetClientConnectionConfig().GetRequireConnectors() {
		mtls = "Enabled"
	}
	props = append(props, console.Property{Label: "Enforce mTLS via AlloyDB connectors", Value: mtls})
	if direct, pooler := s.HostPorts(in.GetName()); direct != "" {
		props = append(props, console.Property{Label: alloyDBDirectLabel, Value: direct}, console.Property{Label: alloyDBPoolerLabel, Value: kmsOrDash(pooler)})
	}
	return props
}
