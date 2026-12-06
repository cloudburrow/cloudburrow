package main

// AlloyDB's Create cluster networking (#2461), as Google's create page has
// it (https://docs.cloud.google.com/alloydb/docs/cluster-create and
// https://docs.cloud.google.com/alloydb/docs/configure-connectivity, read
// 2026-12-03): the Network is one of the project's VPC networks, and a
// network with no private services access needs Set up connection before
// the cluster can be made, since AlloyDB refuses it with NETWORK_NOT_PEERED
// (#2455). Set up connection allocates the range, automatically or a named
// one, as configure-connectivity's Allocate IP range does; Show allocated
// IP range option picks one of a peered network's ranges for the cluster
// (network_config.allocated_ip_range).
//
// Create connection makes the connection there and then (#2466), as
// Google's does: it allocates the range and creates Service Networking's
// connection on the network (compute.ConnectServiceNetworking), before the
// cluster is created. The dialog's wording is Google's Set up connection
// steps for a private IP on Cloud SQL's create page
// (https://docs.cloud.google.com/sql/docs/postgres/configure-private-ip,
// read 2026-12-03), the same console step: Allocate an IP range, Use an
// automatically allocated IP range in your network, Select one or more
// existing IP ranges or create a new one, Create connection, and "Private
// service connection for network VPC_NETWORK_NAME has been successfully
// created". The step's Continue between the range and Create connection
// is not drawn: the dialog ends in Create connection.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// The Set up connection choices.
const (
	alloyDBPSAAuto   = "auto"
	alloyDBPSACustom = "custom"
)

// alloyDBPSAAutoPrefix is the automatic range's prefix length: Google's
// configure-connectivity recommends 16 or less for AlloyDB.
const alloyDBPSAAutoPrefix = 16

// psaNetworks are project's VPC networks (projects/P/global/networks/N),
// sorted, and by network the names of the ranges its private services
// access connection reserves (VPC_PEERING global addresses that Service
// Networking's connection carries, #2476), sorted: a range allocated with
// no connection does not count, as on Google. nil without Compute Engine.
func psaNetworks(api *compute.Server, project string) ([]string, map[string][]string) {
	if api == nil || project == "" {
		return nil, nil
	}
	list, err := api.Call("GET", project, "global/networks", nil, nil)
	if err != nil {
		return nil, nil
	}
	items, _ := list["items"].([]any)
	var nets []string
	ranges := map[string][]string{}
	for _, it := range items {
		o, _ := it.(map[string]any)
		name, _ := o["name"].(string)
		if name == "" {
			continue
		}
		rel := "projects/" + project + "/global/networks/" + name
		nets = append(nets, rel)
		var rs []string
		for n := range api.ConnectedRanges(rel) {
			rs = append(rs, n)
		}
		sort.Strings(rs)
		ranges[rel] = rs
	}
	sort.Strings(nets)
	return nets, ranges
}

// alloyDBComputeAPI is Compute Engine's API beside AlloyDB, nil when the
// instance does not serve it.
func (p alloyDBProvider) alloyDBComputeAPI() *compute.Server {
	if p.compute == nil {
		return nil
	}
	return p.compute()
}

// CreateFormFor is Create cluster for project: its Network one of the
// project's VPC networks, with Set up connection and Show allocated IP
// range option, when Compute Engine is served.
func (p alloyDBProvider) CreateFormFor(_ context.Context, project string) []console.Field {
	_, fields := p.CreateForm()
	nets, ranges := psaNetworks(p.alloyDBComputeAPI(), project)
	if len(nets) == 0 {
		return fields
	}
	out := make([]console.Field, 0, len(fields)+5)
	for _, f := range fields {
		if f.Name != "network" {
			out = append(out, f)
			continue
		}
		out = append(out, alloyDBNetworkFields(f.Section, nets, ranges, true)...)
	}
	return out
}

// alloyDBNetworkFields are Network, Set up connection's fields (on the
// networks with no range) and, with allocated, Show allocated IP range
// option's (on those with one).
func alloyDBNetworkFields(section string, nets []string, ranges map[string][]string, allocated bool) []console.Field {
	labels := map[string]string{}
	def := nets[0]
	var peered, unpeered []string
	for _, n := range nets {
		labels[n] = n[strings.LastIndex(n, "/")+1:]
		if strings.HasSuffix(n, "/networks/default") {
			def = n
		}
		if len(ranges[n]) > 0 {
			peered = append(peered, n)
		} else {
			unpeered = append(unpeered, n)
		}
	}
	out := []console.Field{{Name: "network", Label: "Network", Type: "select", Section: section, Options: nets, OptionLabels: labels, Default: def,
		Help: "The VPC network the cluster's instances are reached on, by private services access: a range allocated on it for Google's " +
			"services (a global address with purpose VPC_PEERING), from which each instance takes its private IP."}}
	if len(unpeered) > 0 {
		on := strings.Join(unpeered, "|")
		const panel = "Set up connection"
		out = append(out,
			console.Field{Name: "psaAllocation", Label: "Allocate an IP range", Type: "radio", Section: section, Panel: panel,
				PanelSave: "Create connection", PanelCall: "alloydb:" + alloyDBSetUpConnectionCall,
				PanelRequired: "Private service connection required. This network has no private service connection to Google's services, " +
					"and AlloyDB refuses a cluster without one (NETWORK_NOT_PEERED).",
				PanelSavedNote: "Private service connection has been successfully created.",
				Options:        []string{alloyDBPSAAuto, alloyDBPSACustom}, Default: alloyDBPSAAuto,
				OptionLabels: map[string]string{alloyDBPSAAuto: "Use an automatically allocated IP range in your network",
					alloyDBPSACustom: "Select one or more existing IP ranges or create a new one"},
				VisibleWhen: map[string]string{"network": on},
				Help:        fmt.Sprintf("The automatic range is a free /%d of the network, named google-managed-services-NETWORK.", alloyDBPSAAutoPrefix)},
			console.Field{Name: "psaRangeName", Label: "Name", Type: "text", Section: section, Panel: panel, Required: true,
				Pattern:     `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
				VisibleWhen: map[string]string{"network": on, "psaAllocation": alloyDBPSACustom},
				Help:        "The allocated range's name: lower-case letters, numbers and hyphens, starting with a letter."},
			console.Field{Name: "psaRange", Label: "IP range", Type: "text", Section: section, Panel: panel, Required: true,
				Pattern:     `^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$`,
				VisibleWhen: map[string]string{"network": on, "psaAllocation": alloyDBPSACustom},
				Help:        "A CIDR block not used on the network, such as 10.100.0.0/16."},
		)
	}
	if allocated && len(peered) > 0 {
		all := []string{""}
		by := map[string][]string{}
		for _, n := range nets {
			by[n] = append([]string{""}, ranges[n]...)
			all = append(all, ranges[n]...)
		}
		out = append(out, console.Field{Name: "allocatedIpRange", Label: "Allocated IP range", Type: "select", Section: section,
			Panel: "Show allocated IP range option", Options: all, OptionsBy: "network", OptionsFor: by,
			OptionLabels: map[string]string{"": "Use an automatically allocated IP range"},
			VisibleWhen:  map[string]string{"network": strings.Join(peered, "|")},
			Help:         "A range allocated on the network for private services access, which the cluster's instances take their private IPs from."})
	}
	return out
}

// alloyDBSetUpConnectionCall is the Studio call Set up connection's Create
// connection makes (Field.PanelCall).
const alloyDBSetUpConnectionCall = "setupconnection"

// alloyDBCreateConnection is Create connection (#2466): the form's values
// in body, it allocates the network's range as Set up connection asks and
// creates Service Networking's connection with the network's ranges, and
// answers Google's note.
func (p alloyDBProvider) alloyDBCreateConnection(project string, body json.RawMessage) (any, error) {
	api := p.alloyDBComputeAPI()
	if api == nil {
		return nil, fmt.Errorf("Set up connection needs Compute Engine, which this instance does not serve")
	}
	var v map[string]string
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("Set up connection: %w", err)
	}
	network := strings.TrimSpace(v["network"])
	if project == "" || !strings.HasPrefix(network, "projects/"+project+"/global/networks/") {
		return nil, fmt.Errorf("Network: %q is not a network of project %s", network, project)
	}
	if v["psaAllocation"] == "" {
		v["psaAllocation"] = alloyDBPSAAuto
	}
	if err := p.alloyDBSetUpConnection(project, network, v); err != nil {
		return nil, err
	}
	var names []string
	for n := range api.AllocatedRanges(network) {
		names = append(names, n)
	}
	sort.Strings(names)
	if err := api.CreateServiceNetworkingConnection(network, names); err != nil {
		return nil, fmt.Errorf("creating the private service connection: %w", err)
	}
	short := network[strings.LastIndex(network, "/")+1:]
	return map[string]string{"note": "Private service connection for network " + short + " has been successfully created"}, nil
}

// alloyDBSetUpConnection allocates network's private services access range
// as values' Set up connection asks (Create connection), unless the
// network has one. Without Compute Engine it does nothing.
func (p alloyDBProvider) alloyDBSetUpConnection(project, network string, values map[string]string) error {
	choice := values["psaAllocation"]
	api := p.alloyDBComputeAPI()
	if choice == "" || api == nil || network == "" {
		return nil
	}
	if len(api.AllocatedRanges(network)) > 0 {
		return nil
	}
	short := network[strings.LastIndex(network, "/")+1:]
	b := map[string]any{"addressType": "INTERNAL", "purpose": "VPC_PEERING", "network": "global/networks/" + short}
	switch choice {
	case alloyDBPSAAuto:
		b["name"], b["prefixLength"] = "google-managed-services-"+short, float64(alloyDBPSAAutoPrefix)
	case alloyDBPSACustom:
		ip, n, err := net.ParseCIDR(strings.TrimSpace(values["psaRange"]))
		if err != nil || ip.To4() == nil {
			return fmt.Errorf("IP range: %q is not an IPv4 CIDR block", values["psaRange"])
		}
		ones, _ := n.Mask.Size()
		b["name"], b["address"], b["prefixLength"] = strings.TrimSpace(values["psaRangeName"]), n.IP.String(), float64(ones)
	default:
		return fmt.Errorf("Allocate an IP range: %q is not a choice", choice)
	}
	if _, err := api.Call("POST", project, "global/addresses", nil, b); err != nil {
		return fmt.Errorf("setting up the private services access connection: %w", err)
	}
	return nil
}
