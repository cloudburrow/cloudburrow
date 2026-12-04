//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	computev1 "google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// Compute Engine's VPC resources through `cloudburrow terraform` (#1578,
// round 8): the ones the Compute Engine port serves and the official Go
// client verifies, but no Terraform test had applied. Each test applies a
// module with hashicorp/google (the pin, hash-locked) with egress blocked,
// reads what it made back with the official compute/apiv1 REST client,
// reads the provider's data sources of the same objects, plans clean,
// updates in place where the provider can, imports (importVerify, the
// provider's own ImportStateVerify) and destroys.

// tfOutputs is `terraform output -json`, each output's value.
func (m *tfModule) tfOutputs() map[string]json.RawMessage {
	m.t.Helper()
	var raw map[string]struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "-no-color")), &raw); err != nil {
		m.t.Fatalf("terraform output -json: %v", err)
	}
	out := map[string]json.RawMessage{}
	for k, v := range raw {
		out[k] = v.Value
	}
	return out
}

// tfOutputString is one string output, or "" when it is not a string.
func tfOutputString(outs map[string]json.RawMessage, k string) string {
	var s string
	_ = json.Unmarshal(outs[k], &s)
	return s
}

// tfOutputStrings is one list-of-strings output.
func tfOutputStrings(outs map[string]json.RawMessage, k string) []string {
	var s []string
	_ = json.Unmarshal(outs[k], &s)
	return s
}

// TestTerraformComputeFirewallRouteAndPeering (#1578): two custom mode
// networks, an ingress and an egress firewall rule (logged, tagged), a
// static route to the internet gateway, a private services access range
// (a global INTERNAL address of purpose VPC_PEERING), a peering of the
// first network to the second made by google_compute_network_peering, the
// reverse peering made by the official client and its custom route
// exchange managed by google_compute_network_peering_routes_config (as for
// a peering another service makes), and a project metadata item. The data
// sources google_compute_network, _networks, _subnetwork, _subnetworks,
// _global_address, _network_peering, _regions and _zones read the same
// objects. The official client reads each; the plan is clean; the rules'
// priorities, ports and descriptions, the route exchange and the metadata
// value change in place; each imports; destroy removes them.
// covers: compute.firewalls.insert, compute.firewalls.get, compute.firewalls.patch, compute.firewalls.delete, compute.routes.insert, compute.routes.get, compute.routes.delete, compute.globalAddresses.insert, compute.globalAddresses.get, compute.globalAddresses.delete, compute.networks.addPeering, compute.networks.updatePeering, compute.networks.removePeering, compute.networks.get, compute.networks.list, compute.subnetworks.list, compute.regions.list, compute.zones.list, compute.projects.get, compute.projects.setCommonInstanceMetadata
func TestTerraformComputeFirewallRouteAndPeering(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	routes, _ := computeapi.NewRoutesRESTClient(ctx, opts...)
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	projects, _ := computeapi.NewProjectsRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	id := tfID("tfvpc", 14)
	const region = "europe-west1"
	key := id + "-key"
	t.Cleanup(func() {
		c := context.Background()
		_, _ = nets.RemovePeering(c, &computepb.RemovePeeringNetworkRequest{Project: p, Network: id + "-b",
			NetworksRemovePeeringRequestResource: &computepb.NetworksRemovePeeringRequest{Name: proto.String(id + "-ba")}})
	})
	module := func(prio int, ports, desc string, export bool, value string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "a" {
  name                    = "%[1]s-a"
  auto_create_subnetworks = false
}
resource "google_compute_network" "b" {
  name                    = "%[1]s-b"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  name          = "%[1]s-s"
  region        = %[2]q
  network       = google_compute_network.a.id
  ip_cidr_range = "10.81.0.0/24"
}
resource "google_compute_firewall" "in" {
  name          = "%[1]s-in"
  network       = google_compute_network.a.name
  description   = %[5]q
  priority      = %[3]d
  direction     = "INGRESS"
  source_ranges = ["10.0.0.0/8"]
  target_tags   = ["web"]
  allow {
    protocol = "tcp"
    ports    = [%[4]s]
  }
  allow {
    protocol = "icmp"
  }
  log_config {
    metadata = "INCLUDE_ALL_METADATA"
  }
}
resource "google_compute_firewall" "out" {
  name               = "%[1]s-out"
  network            = google_compute_network.a.name
  direction          = "EGRESS"
  priority           = 65000
  destination_ranges = ["192.0.2.0/24"]
  deny {
    protocol = "udp"
    ports    = ["53"]
  }
}
resource "google_compute_route" "r" {
  name             = "%[1]s-r"
  network          = google_compute_network.a.name
  dest_range       = "203.0.113.0/24"
  next_hop_gateway = "default-internet-gateway"
  priority         = 800
  tags             = ["web"]
  description      = "to the documentation range"
}
resource "google_compute_global_address" "psa" {
  name          = "%[1]s-psa"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 20
  address       = "10.90.0.0"
  network       = google_compute_network.a.id
}
resource "google_compute_network_peering" "ab" {
  name                 = "%[1]s-ab"
  network              = google_compute_network.a.self_link
  peer_network         = google_compute_network.b.self_link
  export_custom_routes = true
}
resource "google_compute_project_metadata_item" "k" {
  key   = %[7]q
  value = %[8]q
}

data "google_compute_network" "a" {
  name       = google_compute_network.a.name
  depends_on = [google_compute_network_peering.ab]
}
data "google_compute_networks" "all" {
  depends_on = [google_compute_network.a, google_compute_network.b]
}
data "google_compute_subnetwork" "s" {
  name   = google_compute_subnetwork.s.name
  region = %[2]q
}
data "google_compute_subnetworks" "s" {
  region     = %[2]q
  filter     = "name eq %[1]s-s"
  depends_on = [google_compute_subnetwork.s]
}
data "google_compute_global_address" "psa" {
  name = google_compute_global_address.psa.name
}
data "google_compute_network_peering" "ab" {
  name    = google_compute_network_peering.ab.name
  network = google_compute_network.a.self_link
}
data "google_compute_regions" "up" {
  status = "UP"
}
data "google_compute_zones" "z" {
  region = %[2]q
}
output "network_subnets" { value = data.google_compute_network.a.subnetworks_self_links }
output "network_id" { value = tostring(data.google_compute_network.a.network_id) }
output "networks" { value = data.google_compute_networks.all.networks }
output "subnet_cidr" { value = data.google_compute_subnetwork.s.ip_cidr_range }
output "subnets" { value = [for x in data.google_compute_subnetworks.s.subnetworks : x.name] }
output "psa" { value = "${data.google_compute_global_address.psa.address}/${data.google_compute_global_address.psa.prefix_length} ${data.google_compute_global_address.psa.purpose}" }
output "peering_state" { value = data.google_compute_network_peering.ab.state }
output "regions" { value = data.google_compute_regions.up.names }
output "zones" { value = data.google_compute_zones.z.names }
%[6]s`, id, region, prio, ports, desc, routesConfig(id, export), key, value)
	}
	// The reverse peering is made outside Terraform, as Service Networking
	// makes its own, before the routes config takes it over.
	m.write(strings.Replace(module(900, `"22", "80"`, "made by Terraform", true, "one"), routesConfig(id, true), "", 1))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	waitOp := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	waitOp(nets.AddPeering(ctx, &computepb.AddPeeringNetworkRequest{Project: p, Network: id + "-b",
		NetworksAddPeeringRequestResource: &computepb.NetworksAddPeeringRequest{NetworkPeering: &computepb.NetworkPeering{
			Name: proto.String(id + "-ba"), Network: proto.String("projects/" + p + "/global/networks/" + id + "-a"),
			ExchangeSubnetRoutes: proto.Bool(true)}}}))
	m.write(module(900, `"22", "80"`, "made by Terraform", true, "one"))
	m.apply()

	read := func(prio int32, nports int, desc string, export bool, value string) {
		t.Helper()
		in, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: id + "-in"})
		tcp := 0
		for _, a := range in.GetAllowed() {
			if a.GetIPProtocol() == "tcp" {
				tcp = len(a.GetPorts())
			}
		}
		if err != nil || in.GetPriority() != prio || in.GetDescription() != desc || len(in.GetAllowed()) != 2 || tcp != nports || !in.GetLogConfig().GetEnable() || in.GetLogConfig().GetMetadata() != "INCLUDE_ALL_METADATA" ||
			strings.Join(in.GetTargetTags(), ",") != "web" || in.GetDirection() != "INGRESS" {
			t.Errorf("firewall in = %v, %v; want priority %d, %d ports, %q, logged", in, err, prio, nports, desc)
		}
		out, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: id + "-out"})
		if err != nil || out.GetDirection() != "EGRESS" || len(out.GetDenied()) != 1 || strings.Join(out.GetDestinationRanges(), ",") != "192.0.2.0/24" {
			t.Errorf("firewall out = %v, %v", out, err)
		}
		r, err := routes.Get(ctx, &computepb.GetRouteRequest{Project: p, Route: id + "-r"})
		if err != nil || r.GetDestRange() != "203.0.113.0/24" || r.GetPriority() != 800 || !strings.HasSuffix(r.GetNextHopGateway(), "/global/gateways/default-internet-gateway") {
			t.Errorf("route = %v, %v", r, err)
		}
		ga, err := gaddrs.Get(ctx, &computepb.GetGlobalAddressRequest{Project: p, Address: id + "-psa"})
		if err != nil || ga.GetAddress() != "10.90.0.0" || ga.GetPrefixLength() != 20 || ga.GetPurpose() != "VPC_PEERING" {
			t.Errorf("global address = %v, %v", ga, err)
		}
		a, err := nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: id + "-a"})
		if err != nil || len(a.GetPeerings()) != 1 || !a.GetPeerings()[0].GetExportCustomRoutes() || a.GetPeerings()[0].GetState() != "ACTIVE" {
			t.Errorf("network a's peerings = %v, %v; want one ACTIVE exporting custom routes", a.GetPeerings(), err)
		}
		b, err := nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: id + "-b"})
		if err != nil || len(b.GetPeerings()) != 1 || b.GetPeerings()[0].GetImportCustomRoutes() != export || b.GetPeerings()[0].GetExportCustomRoutes() != export {
			t.Errorf("network b's peerings = %v, %v; want custom routes exchanged %v", b.GetPeerings(), err, export)
		}
		pr, err := projects.Get(ctx, &computepb.GetProjectRequest{Project: p})
		got := ""
		for _, it := range pr.GetCommonInstanceMetadata().GetItems() {
			if it.GetKey() == key {
				got = it.GetValue()
			}
		}
		if err != nil || got != value {
			t.Errorf("project metadata %s = %q, %v; want %q", key, got, err, value)
		}
	}
	read(900, 2, "made by Terraform", true, "one")

	outs := m.tfOutputs()
	if g := tfOutputStrings(outs, "network_subnets"); len(g) != 1 || !strings.HasSuffix(g[0], "/regions/"+region+"/subnetworks/"+id+"-s") {
		t.Errorf("data google_compute_network subnetworks_self_links = %v; want the one subnet", g)
	}
	a, _ := nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: id + "-a"})
	if g := tfOutputString(outs, "network_id"); g != fmt.Sprint(a.GetId()) {
		t.Errorf("data google_compute_network network_id = %q; the official client reads %d", g, a.GetId())
	}
	var listed []string
	it := nets.List(ctx, &computepb.ListNetworksRequest{Project: p})
	for {
		n, err := it.Next()
		if err != nil {
			break
		}
		listed = append(listed, n.GetName())
	}
	if g := tfOutputStrings(outs, "networks"); strings.Join(g, ",") != strings.Join(listed, ",") {
		t.Errorf("data google_compute_networks = %v; the official client lists %v", g, listed)
	}
	if g := tfOutputString(outs, "subnet_cidr"); g != "10.81.0.0/24" {
		t.Errorf("data google_compute_subnetwork ip_cidr_range = %q", g)
	}
	if g := tfOutputStrings(outs, "subnets"); strings.Join(g, ",") != id+"-s" {
		t.Errorf("data google_compute_subnetworks (filtered) = %v; want [%s-s]", g, id)
	}
	if g := tfOutputString(outs, "psa"); g != "10.90.0.0/20 VPC_PEERING" {
		t.Errorf("data google_compute_global_address = %q", g)
	}
	if g := tfOutputString(outs, "peering_state"); g != "ACTIVE" {
		t.Errorf("data google_compute_network_peering state = %q; want ACTIVE", g)
	}
	regions, _ := computeapi.NewRegionsRESTClient(ctx, opts...)
	var up []string
	ri := regions.List(ctx, &computepb.ListRegionsRequest{Project: p, Filter: proto.String("status eq UP")})
	for {
		r, err := ri.Next()
		if err != nil {
			break
		}
		up = append(up, r.GetName())
	}
	if g := tfOutputStrings(outs, "regions"); len(g) == 0 || strings.Join(g, ",") != strings.Join(up, ",") {
		t.Errorf("data google_compute_regions = %v; the official client lists %v", g, up)
	}
	if g := tfOutputStrings(outs, "zones"); len(g) == 0 || !strings.HasPrefix(g[0], region+"-") {
		t.Errorf("data google_compute_zones = %v", g)
	}
	m.planClean()

	m.write(module(850, `"22", "80", "443"`, "changed by Terraform", false, "two"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the priority, ports, description, route exchange and metadata change was not in place:\n%s", lastLines(out, 40))
	}
	read(850, 3, "changed by Terraform", false, "two")
	m.planClean()

	m.importVerify("google_compute_firewall.in", "projects/"+p+"/global/firewalls/"+id+"-in")
	m.importVerify("google_compute_firewall.out", "projects/"+p+"/global/firewalls/"+id+"-out")
	m.importVerify("google_compute_route.r", "projects/"+p+"/global/routes/"+id+"-r")
	// labels and terraform_labels as the provider's own import test
	// leaves them out: the import reads only the labels its configuration
	// names, so the next apply puts goog-terraform-provisioned back in the
	// state, in place, with no change at the API.
	m.importVerify("google_compute_global_address.psa", "projects/"+p+"/global/addresses/"+id+"-psa", "labels", "network", "terraform_labels")
	m.importVerify("google_compute_network_peering.ab", p+"/"+id+"-a/"+id+"-ab")
	m.importVerify("google_compute_network_peering_routes_config.ba", "projects/"+p+"/global/networks/"+id+"-b/networkPeerings/"+id+"-ba", "network")
	m.importVerify("google_compute_project_metadata_item.k", key)
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: id + "-in"})
	tfNotFound(t, "the firewall", err)
	_, err = routes.Get(ctx, &computepb.GetRouteRequest{Project: p, Route: id + "-r"})
	tfNotFound(t, "the route", err)
	_, err = gaddrs.Get(ctx, &computepb.GetGlobalAddressRequest{Project: p, Address: id + "-psa"})
	tfNotFound(t, "the global address", err)
	_, err = nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: id + "-a"})
	tfNotFound(t, "network a", err)
	pr, _ := projects.Get(ctx, &computepb.GetProjectRequest{Project: p})
	for _, it := range pr.GetCommonInstanceMetadata().GetItems() {
		if it.GetKey() == key {
			t.Errorf("project metadata %s is still set after destroy", key)
		}
	}
}

// routesConfig is the reverse peering's custom route exchange.
func routesConfig(id string, on bool) string {
	return fmt.Sprintf(`
resource "google_compute_network_peering_routes_config" "ba" {
  network              = google_compute_network.b.name
  peering              = "%[1]s-ba"
  export_custom_routes = %[2]v
  import_custom_routes = %[2]v
}
`, id, on)
}

// TestTerraformComputeRouterAndNAT (#1578): a Cloud Router with custom
// advertisements, a BGP interface and a peer on it (the separate
// google_compute_router_interface and google_compute_router_peer
// resources, which patch the router), and a Cloud NAT gateway for one
// subnet with two reserved external addresses, the first given at create
// (initial_nat_ips) and the set managed by google_compute_router_nat_address.
// The data sources google_compute_router, _router_nat, _router_status,
// _routers and _address read them. The official client reads the router;
// the plan is clean; the router's description, the peer's route priority,
// the NAT's minimum ports and log filter and its addresses change in place;
// each imports; destroy removes them.
// covers: compute.routers.insert, compute.routers.get, compute.routers.patch, compute.routers.list, compute.routers.getRouterStatus, compute.routers.delete, compute.addresses.insert, compute.addresses.get, compute.addresses.delete
func TestTerraformComputeRouterAndNAT(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	routers, err := computeapi.NewRoutersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = routers.Close() })
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	// An id whose a2 the provider sends first, so destroy keeps a2 on the
	// NAT (see google_compute_router_nat.nat's depends_on) every run.
	id := tfID("tfnat", 14)
	for !natIPsHashFirst(id+"-a2", id+"-a1") {
		time.Sleep(time.Microsecond)
		id = tfID("tfnat", 14)
	}
	const region = "europe-west1"
	module := func(desc string, prio, minPorts int, filter string, ips string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = "%[1]s-n"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  name          = "%[1]s-s"
  region        = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.82.0.0/24"
}
resource "google_compute_address" "a1" {
  name   = "%[1]s-a1"
  region = %[2]q
}
resource "google_compute_address" "a2" {
  name   = "%[1]s-a2"
  region = %[2]q
}
resource "google_compute_router" "r" {
  name        = "%[1]s-r"
  region      = %[2]q
  network     = google_compute_network.n.id
  description = %[3]q
  bgp {
    asn               = 64514
    advertise_mode    = "CUSTOM"
    advertised_groups = ["ALL_SUBNETS"]
    advertised_ip_ranges {
      range       = "198.51.100.0/24"
      description = "documentation"
    }
    keepalive_interval = 20
  }
}
resource "google_compute_router_interface" "i" {
  name     = "%[1]s-if"
  router   = google_compute_router.r.name
  region   = %[2]q
  ip_range = "169.254.20.1/30"
}
resource "google_compute_router_peer" "p" {
  name                      = "%[1]s-peer"
  router                    = google_compute_router.r.name
  region                    = %[2]q
  interface                 = google_compute_router_interface.i.name
  peer_ip_address           = "169.254.20.2"
  peer_asn                  = 65020
  advertised_route_priority = %[4]d
}
resource "google_compute_router_nat" "nat" {
  name                               = "%[1]s-nat"
  router                             = google_compute_router.r.name
  region                             = %[2]q
  nat_ip_allocate_option             = "MANUAL_ONLY"
  initial_nat_ips                    = [google_compute_address.a1.self_link]
  # Destroying google_compute_router_nat_address leaves the NAT its first
  # address (natIps[:1], hashicorp/google 8.12.0), in the provider's set
  # order: a2 first for about half the ids. a2 is then in use until the NAT
  # itself is deleted, as against Google, so the NAT is destroyed first.
  depends_on = [google_compute_address.a2]
  source_subnetwork_ip_ranges_to_nat = "LIST_OF_SUBNETWORKS"
  min_ports_per_vm                   = %[5]d
  subnetwork {
    name                    = google_compute_subnetwork.s.id
    source_ip_ranges_to_nat = ["ALL_IP_RANGES"]
  }
  log_config {
    enable = true
    filter = %[6]q
  }
}
resource "google_compute_router_nat_address" "na" {
  router     = google_compute_router.r.name
  router_nat = google_compute_router_nat.nat.name
  region     = %[2]q
  nat_ips    = [%[7]s]
}

data "google_compute_router" "r" {
  name       = google_compute_router.r.name
  network    = google_compute_network.n.name
  region     = %[2]q
  depends_on = [google_compute_router_peer.p, google_compute_router_nat_address.na]
}
data "google_compute_router_nat" "nat" {
  name       = google_compute_router_nat.nat.name
  router     = google_compute_router.r.name
  region     = %[2]q
  depends_on = [google_compute_router_nat_address.na]
}
data "google_compute_router_status" "r" {
  name       = google_compute_router.r.name
  region     = %[2]q
  depends_on = [google_compute_router_peer.p]
}
data "google_compute_routers" "all" {
  region     = %[2]q
  depends_on = [google_compute_router.r]
}
data "google_compute_address" "a1" {
  name       = google_compute_address.a1.name
  region     = %[2]q
  depends_on = [google_compute_router_nat_address.na]
}
output "router_asn" { value = tostring(data.google_compute_router.r.bgp[0].asn) }
output "router_desc" { value = data.google_compute_router.r.description }
output "nat_ips" { value = sort(data.google_compute_router_nat.nat.nat_ips) }
output "nat_min_ports" { value = tostring(data.google_compute_router_nat.nat.min_ports_per_vm) }
output "status_network" { value = data.google_compute_router_status.r.network }
output "routers" { value = [for r in data.google_compute_routers.all.routers : r.name] }
output "a1" { value = "${data.google_compute_address.a1.address} ${data.google_compute_address.a1.address_type} ${data.google_compute_address.a1.status}" }
`, id, region, desc, prio, minPorts, filter, ips)
	}
	one := `google_compute_address.a1.self_link`
	two := `google_compute_address.a1.self_link, google_compute_address.a2.self_link`
	m.write(module("made by Terraform", 100, 64, "ERRORS_ONLY", one))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	read := func(desc string, prio uint32, minPorts int32, filter string, nips int) {
		t.Helper()
		r, err := routers.Get(ctx, &computepb.GetRouterRequest{Project: p, Region: region, Router: id + "-r"})
		if err != nil {
			t.Fatalf("GetRouter: %v", err)
		}
		if r.GetDescription() != desc || r.GetBgp().GetAsn() != 64514 || r.GetBgp().GetAdvertiseMode() != "CUSTOM" ||
			len(r.GetBgp().GetAdvertisedIpRanges()) != 1 || r.GetBgp().GetKeepaliveInterval() != 20 {
			t.Errorf("router = %v; want %q, ASN 64514, custom advertisements", r, desc)
		}
		if len(r.GetInterfaces()) != 1 || r.GetInterfaces()[0].GetIpRange() != "169.254.20.1/30" {
			t.Errorf("router interfaces = %v", r.GetInterfaces())
		}
		if len(r.GetBgpPeers()) != 1 || r.GetBgpPeers()[0].GetPeerAsn() != 65020 || r.GetBgpPeers()[0].GetAdvertisedRoutePriority() != prio ||
			r.GetBgpPeers()[0].GetInterfaceName() != id+"-if" || r.GetBgpPeers()[0].GetPeerIpAddress() != "169.254.20.2" {
			t.Errorf("router peers = %v; want one at priority %d", r.GetBgpPeers(), prio)
		}
		if len(r.GetNats()) != 1 {
			t.Fatalf("router nats = %v", r.GetNats())
		}
		n := r.GetNats()[0]
		if n.GetNatIpAllocateOption() != "MANUAL_ONLY" || n.GetMinPortsPerVm() != minPorts || n.GetLogConfig().GetFilter() != filter ||
			len(n.GetNatIps()) != nips || len(n.GetSubnetworks()) != 1 {
			t.Errorf("router nat = %v; want %d ports, %s, %d addresses", n, minPorts, filter, nips)
		}
		a1, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: id + "-a1"})
		if err != nil || a1.GetStatus() != "IN_USE" || len(a1.GetUsers()) != 1 || !strings.HasSuffix(a1.GetUsers()[0], "/routers/"+id+"-r") {
			t.Errorf("address a1 = %v, %v; want IN_USE by the router", a1, err)
		}
	}
	read("made by Terraform", 100, 64, "ERRORS_ONLY", 1)

	outs := m.tfOutputs()
	if g := tfOutputString(outs, "router_asn"); g != "64514" {
		t.Errorf("data google_compute_router bgp.asn = %q", g)
	}
	if g := tfOutputString(outs, "router_desc"); g != "made by Terraform" {
		t.Errorf("data google_compute_router description = %q", g)
	}
	if g := tfOutputStrings(outs, "nat_ips"); len(g) != 1 || !strings.HasSuffix(g[0], "/addresses/"+id+"-a1") {
		t.Errorf("data google_compute_router_nat nat_ips = %v", g)
	}
	if g := tfOutputString(outs, "nat_min_ports"); g != "64" {
		t.Errorf("data google_compute_router_nat min_ports_per_vm = %q", g)
	}
	if g := tfOutputString(outs, "status_network"); !strings.HasSuffix(g, "/global/networks/"+id+"-n") {
		t.Errorf("data google_compute_router_status network = %q", g)
	}
	var listed []string
	it := routers.List(ctx, &computepb.ListRoutersRequest{Project: p, Region: region})
	for {
		r, err := it.Next()
		if err != nil {
			break
		}
		listed = append(listed, r.GetName())
	}
	if g := tfOutputStrings(outs, "routers"); strings.Join(g, ",") != strings.Join(listed, ",") || !strings.Contains(","+strings.Join(g, ",")+",", ","+id+"-r,") {
		t.Errorf("data google_compute_routers = %v; the official client lists %v", g, listed)
	}
	a1, _ := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: id + "-a1"})
	if g := tfOutputString(outs, "a1"); g != a1.GetAddress()+" EXTERNAL IN_USE" {
		t.Errorf("data google_compute_address = %q; the official client reads %s EXTERNAL IN_USE", g, a1.GetAddress())
	}
	m.planClean()

	m.write(module("changed by Terraform", 200, 128, "ALL", two))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the router, peer, NAT and address changes were not in place:\n%s", lastLines(out, 40))
	}
	read("changed by Terraform", 200, 128, "ALL", 2)
	m.planClean()

	rid := "projects/" + p + "/regions/" + region + "/routers/" + id + "-r"
	m.importVerify("google_compute_router.r", rid, "network", "region")
	m.importVerify("google_compute_router_interface.i", region+"/"+id+"-r/"+id+"-if")
	// The provider's own import tests leave out these virtual fields; the
	// NAT's nat_ips and the address's users are the other resource's to
	// keep (google_compute_router_nat_address), stale in their state until
	// the next refresh.
	m.importVerify("google_compute_router_peer.p", rid+"/"+id+"-peer", "router_appliance_instance", "router", "region",
		"is_advertised_route_priority_set", "zero_advertised_route_priority", "is_custom_learned_priority_set", "zero_custom_learned_route_priority")
	m.importVerify("google_compute_router_nat.nat", rid+"/"+id+"-nat", "auto_network_tier", "initial_nat_ips", "nat_ips")
	m.importVerify("google_compute_router_nat_address.na", rid+"/"+id+"-nat")
	m.importVerify("google_compute_address.a2", "projects/"+p+"/regions/"+region+"/addresses/"+id+"-a2", "labels", "terraform_labels", "users")
	// initial_nat_ips is ForceNew and never read back (hashicorp/google
	// 8.12.0's google_compute_router_nat, read 2026-12-02), so an imported
	// NAT made with it is replaced by the next apply, as against Google;
	// the apply after that puts the NAT address resource's second address
	// back. Then the plan is clean and the NAT has both addresses.
	m.apply()
	m.apply()
	m.planClean()
	read("changed by Terraform", 200, 128, "ALL", 2)

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = routers.Get(ctx, &computepb.GetRouterRequest{Project: p, Region: region, Router: id + "-r"})
	tfNotFound(t, "the router", err)
	_, err = addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: id + "-a1"})
	tfNotFound(t, "address a1", err)
}

// natIPsHashFirst: hashicorp/google's nat_ips sets
// (computeRouterNatIPsHash, 8.12.0) list an address by the decimal string
// of the CRC-32 of its name, in string order; a comes before b.
func natIPsHashFirst(a, b string) bool {
	code := func(s string) string {
		v := int(crc32.ChecksumIEEE([]byte(s)))
		if v < 0 {
			v = -v
		}
		return strconv.Itoa(v)
	}
	return code(a) < code(b)
}

// TestTerraformComputeGlobalLoadBalancer (#1578): a global external
// Application Load Balancer's pieces the earlier Terraform tests did not
// apply: legacy HTTP and HTTPS health checks, a backend bucket with Cloud
// CDN and a signed URL key, a URL map routing a host to the bucket, target
// HTTP and HTTPS proxies, a self-managed and a Google-managed SSL
// certificate, an SSL policy, a reserved global address with two global
// forwarding rules, a Cloud Armor security policy with a rule of its own
// (google_compute_security_policy_rule) beside the default rule Google
// makes, an internet NEG with an endpoint,
// and the proxy network load balancers' target TCP and SSL proxies and a
// proxyless gRPC target proxy. The data sources google_compute_backend_bucket,
// _backend_service, _ssl_certificate, _ssl_policy, _global_forwarding_rule,
// _target_https_proxy, _security_policy, _health_check and _lb_ip_ranges
// read them. The official client reads each; the plan is clean; the health
// checks' intervals, the bucket's description, the path rule, the SSL
// profile, QUIC, the proxy header, the forwarding rule's labels and the
// Armor rule change in place; each imports; destroy removes them.
// covers: compute.httpHealthChecks.insert, compute.httpHealthChecks.get, compute.httpHealthChecks.patch, compute.httpHealthChecks.delete, compute.httpsHealthChecks.insert, compute.httpsHealthChecks.get, compute.httpsHealthChecks.patch, compute.httpsHealthChecks.delete, compute.backendBuckets.insert, compute.backendBuckets.get, compute.backendBuckets.patch, compute.backendBuckets.update, compute.backendBuckets.delete, compute.backendBuckets.addSignedUrlKey, compute.backendBuckets.deleteSignedUrlKey, compute.urlMaps.insert, compute.urlMaps.get, compute.urlMaps.update, compute.urlMaps.delete, compute.targetHttpProxies.insert, compute.targetHttpProxies.get, compute.targetHttpProxies.delete, compute.targetHttpsProxies.insert, compute.targetHttpsProxies.get, compute.targetHttpsProxies.setQuicOverride, compute.targetHttpsProxies.setSslPolicy, compute.targetHttpsProxies.delete, compute.sslCertificates.insert, compute.sslCertificates.get, compute.sslCertificates.delete, compute.sslPolicies.insert, compute.sslPolicies.get, compute.sslPolicies.patch, compute.sslPolicies.delete, compute.globalForwardingRules.insert, compute.globalForwardingRules.get, compute.globalForwardingRules.setLabels, compute.globalForwardingRules.delete, compute.securityPolicies.insert, compute.securityPolicies.get, compute.securityPolicies.addRule, compute.securityPolicies.getRule, compute.securityPolicies.patchRule, compute.securityPolicies.removeRule, compute.securityPolicies.delete, compute.globalNetworkEndpointGroups.insert, compute.globalNetworkEndpointGroups.get, compute.globalNetworkEndpointGroups.attachNetworkEndpoints, compute.globalNetworkEndpointGroups.listNetworkEndpoints, compute.globalNetworkEndpointGroups.detachNetworkEndpoints, compute.globalNetworkEndpointGroups.delete, compute.targetTcpProxies.insert, compute.targetTcpProxies.get, compute.targetTcpProxies.delete, compute.targetSslProxies.insert, compute.targetSslProxies.get, compute.targetSslProxies.setProxyHeader, compute.targetSslProxies.delete, compute.targetGrpcProxies.insert, compute.targetGrpcProxies.get, compute.targetGrpcProxies.delete
func TestTerraformComputeGlobalLoadBalancer(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	buckets, err := computeapi.NewBackendBucketsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = buckets.Close() })
	// The legacy health checks are only in the discovery-based client:
	// compute/apiv1 has no service for them.
	legacy, err := computev1.NewService(ctx, append(opts, option.WithEndpoint("http://"+h.Endpoint(EnvCompute)+"/compute/v1/"))...)
	if err != nil {
		t.Fatal(err)
	}
	urlMaps, _ := computeapi.NewUrlMapsRESTClient(ctx, opts...)
	httpsProxies, _ := computeapi.NewTargetHttpsProxiesRESTClient(ctx, opts...)
	sslPolicies, _ := computeapi.NewSslPoliciesRESTClient(ctx, opts...)
	certs, _ := computeapi.NewSslCertificatesRESTClient(ctx, opts...)
	gfrs, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, opts...)
	armor, _ := computeapi.NewSecurityPoliciesRESTClient(ctx, opts...)
	gnegs, _ := computeapi.NewGlobalNetworkEndpointGroupsRESTClient(ctx, opts...)
	sslProxies, _ := computeapi.NewTargetSslProxiesRESTClient(ctx, opts...)
	tcpProxies, _ := computeapi.NewTargetTcpProxiesRESTClient(ctx, opts...)
	grpcProxies, _ := computeapi.NewTargetGrpcProxiesRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	id := tfID("tflb", 13)
	crt, key := compatSelfSigned(t, "www."+id+".example.com")
	type knobs struct {
		interval            int
		desc, path, profile string
		quic, header, env   string
		action              string
	}
	module := func(k knobs) string {
		return fmt.Sprintf(`
resource "google_compute_health_check" "hc" {
  name = "%[1]s-hc"
  http_health_check {
    port = 80
  }
}
resource "google_compute_http_health_check" "legacy" {
  name               = "%[1]s-legacy"
  request_path       = "/healthz"
  check_interval_sec = %[2]d
  timeout_sec        = 1
}
resource "google_compute_https_health_check" "legacys" {
  name               = "%[1]s-legacys"
  request_path       = "/healthz"
  check_interval_sec = %[2]d
  timeout_sec        = 1
}
resource "google_compute_backend_service" "web" {
  name                  = "%[1]s-web"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "HTTP"
  health_checks         = [google_compute_health_check.hc.id]
}
resource "google_compute_backend_bucket" "static" {
  name        = "%[1]s-static"
  bucket_name = "%[1]s-static-bucket"
  description = %[3]q
  enable_cdn  = true
  cdn_policy {
    cache_mode  = "CACHE_ALL_STATIC"
    default_ttl = 3600
    client_ttl  = 3600
    max_ttl     = 86400
  }
}
resource "google_compute_backend_bucket_signed_url_key" "k" {
  name           = "%[1]s-key"
  key_value      = "pPsVemX8GM46QVeezid6Rw=="
  backend_bucket = google_compute_backend_bucket.static.name
}
resource "google_compute_url_map" "um" {
  name            = "%[1]s-um"
  default_service = google_compute_backend_service.web.id
  host_rule {
    hosts        = ["static.%[1]s.example.com"]
    path_matcher = "static"
  }
  path_matcher {
    name            = "static"
    default_service = google_compute_backend_bucket.static.id
    path_rule {
      paths   = [%[4]q]
      service = google_compute_backend_bucket.static.id
    }
  }
}
resource "google_compute_target_http_proxy" "http" {
  name    = "%[1]s-http"
  url_map = google_compute_url_map.um.id
}
resource "google_compute_ssl_certificate" "cert" {
  name        = "%[1]s-cert"
  private_key = %[10]q
  certificate = %[11]q
}
resource "google_compute_managed_ssl_certificate" "mcert" {
  name = "%[1]s-mcert"
  managed {
    domains = ["www.%[1]s.example.com."]
  }
}
resource "google_compute_ssl_policy" "pol" {
  name            = "%[1]s-pol"
  profile         = %[5]q
  min_tls_version = "TLS_1_2"
}
resource "google_compute_target_https_proxy" "https" {
  name             = "%[1]s-https"
  url_map          = google_compute_url_map.um.id
  ssl_certificates = [google_compute_ssl_certificate.cert.id, google_compute_managed_ssl_certificate.mcert.id]
  ssl_policy       = google_compute_ssl_policy.pol.id
  quic_override    = %[6]q
}
resource "google_compute_global_address" "ip" {
  name = "%[1]s-ip"
}
resource "google_compute_global_forwarding_rule" "http" {
  name                  = "%[1]s-fr-http"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_address            = google_compute_global_address.ip.id
  port_range            = "80"
  target                = google_compute_target_http_proxy.http.id
  labels                = { env = %[8]q }
}
resource "google_compute_global_forwarding_rule" "https" {
  name                  = "%[1]s-fr-https"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_address            = google_compute_global_address.ip.id
  port_range            = "443"
  target                = google_compute_target_https_proxy.https.id
}
# No rule block: Google makes the default rule, and the deny rule is a
# resource of its own, which an inline rule list would remove.
resource "google_compute_security_policy" "sp" {
  name        = "%[1]s-sp"
  description = "made by Terraform"
}
resource "google_compute_security_policy_rule" "deny" {
  security_policy = google_compute_security_policy.sp.name
  priority        = 1000
  action          = %[9]q
  description     = "the documentation range"
  match {
    versioned_expr = "SRC_IPS_V1"
    config {
      src_ip_ranges = ["192.0.2.0/24"]
    }
  }
}
resource "google_compute_global_network_endpoint_group" "fqdn" {
  name                  = "%[1]s-fqdn"
  network_endpoint_type = "INTERNET_FQDN_PORT"
  default_port          = 443
}
resource "google_compute_global_network_endpoint" "e" {
  global_network_endpoint_group = google_compute_global_network_endpoint_group.fqdn.name
  fqdn                          = "www.example.com"
  port                          = 443
}
resource "google_compute_backend_service" "tcp" {
  name                  = "%[1]s-tcp"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "TCP"
  health_checks         = [google_compute_health_check.hc.id]
}
resource "google_compute_target_tcp_proxy" "tcp" {
  name            = "%[1]s-tcp"
  backend_service = google_compute_backend_service.tcp.id
}
resource "google_compute_backend_service" "ssl" {
  name                  = "%[1]s-ssl"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "SSL"
  health_checks         = [google_compute_health_check.hc.id]
}
resource "google_compute_target_ssl_proxy" "ssl" {
  name             = "%[1]s-ssl"
  backend_service  = google_compute_backend_service.ssl.id
  ssl_certificates = [google_compute_ssl_certificate.cert.id]
  proxy_header     = %[7]q
}
resource "google_compute_health_check" "grpc" {
  name = "%[1]s-grpc-hc"
  grpc_health_check {
    port = 8080
  }
}
resource "google_compute_backend_service" "grpc" {
  name                  = "%[1]s-grpc"
  load_balancing_scheme = "INTERNAL_SELF_MANAGED"
  protocol              = "GRPC"
  health_checks         = [google_compute_health_check.grpc.id]
}
resource "google_compute_url_map" "grpc" {
  name            = "%[1]s-grpc"
  default_service = google_compute_backend_service.grpc.id
}
resource "google_compute_target_grpc_proxy" "grpc" {
  name                   = "%[1]s-grpc"
  url_map                = google_compute_url_map.grpc.id
  validate_for_proxyless = true
}

data "google_compute_backend_bucket" "static" {
  name       = google_compute_backend_bucket.static.name
  depends_on = [google_compute_backend_bucket_signed_url_key.k]
}
data "google_compute_backend_service" "web" {
  name = google_compute_backend_service.web.name
}
data "google_compute_ssl_certificate" "cert" {
  name = google_compute_ssl_certificate.cert.name
}
data "google_compute_ssl_policy" "pol" {
  name = google_compute_ssl_policy.pol.name
}
data "google_compute_global_forwarding_rule" "http" {
  name = google_compute_global_forwarding_rule.http.name
}
data "google_compute_target_https_proxy" "https" {
  name = google_compute_target_https_proxy.https.name
}
data "google_compute_security_policy" "sp" {
  name       = google_compute_security_policy.sp.name
  depends_on = [google_compute_security_policy_rule.deny]
}
data "google_compute_health_check" "hc" {
  name = google_compute_health_check.hc.name
}
data "google_compute_lb_ip_ranges" "ranges" {}
output "bucket" { value = "${data.google_compute_backend_bucket.static.bucket_name} ${data.google_compute_backend_bucket.static.enable_cdn}" }
output "service_hcs" { value = data.google_compute_backend_service.web.health_checks }
output "cert_expiry" { value = data.google_compute_ssl_certificate.cert.expire_time }
output "ssl_features" { value = data.google_compute_ssl_policy.pol.enabled_features }
output "fr" { value = "${data.google_compute_global_forwarding_rule.http.ip_address}:${data.google_compute_global_forwarding_rule.http.port_range}" }
output "proxy_certs" { value = length(data.google_compute_target_https_proxy.https.ssl_certificates) }
output "armor_rules" { value = sort([for r in data.google_compute_security_policy.sp.rule : tostring(r.priority)]) }
output "hc_port" { value = tostring(data.google_compute_health_check.hc.http_health_check[0].port) }
output "lb_ranges" { value = data.google_compute_lb_ip_ranges.ranges.http_ssl_tcp_internal }
`, id, k.interval, k.desc, k.path, k.profile, k.quic, k.header, k.env, k.action, key, crt)
	}
	first := knobs{5, "made by Terraform", "/img/*", "MODERN", "ENABLE", "NONE", "dev", "deny(403)"}
	m.write(module(first))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	read := func(k knobs) {
		t.Helper()
		hc, err := legacy.HttpHealthChecks.Get(p, id+"-legacy").Context(ctx).Do()
		if err != nil || hc.CheckIntervalSec != int64(k.interval) || hc.RequestPath != "/healthz" {
			t.Errorf("http health check = %v, %v; want every %d s", hc, err, k.interval)
		}
		hcs, err := legacy.HttpsHealthChecks.Get(p, id+"-legacys").Context(ctx).Do()
		if err != nil || hcs.CheckIntervalSec != int64(k.interval) {
			t.Errorf("https health check = %v, %v", hcs, err)
		}
		bb, err := buckets.Get(ctx, &computepb.GetBackendBucketRequest{Project: p, BackendBucket: id + "-static"})
		if err != nil || bb.GetDescription() != k.desc || !bb.GetEnableCdn() || bb.GetCdnPolicy().GetCacheMode() != "CACHE_ALL_STATIC" ||
			strings.Join(bb.GetCdnPolicy().GetSignedUrlKeyNames(), ",") != id+"-key" {
			t.Errorf("backend bucket = %v, %v; want %q, CDN, the signed URL key", bb, err, k.desc)
		}
		um, err := urlMaps.Get(ctx, &computepb.GetUrlMapRequest{Project: p, UrlMap: id + "-um"})
		if err != nil || len(um.GetPathMatchers()) != 1 || len(um.GetPathMatchers()[0].GetPathRules()) != 1 ||
			strings.Join(um.GetPathMatchers()[0].GetPathRules()[0].GetPaths(), ",") != k.path {
			t.Errorf("url map = %v, %v; want path %s", um, err, k.path)
		}
		px, err := httpsProxies.Get(ctx, &computepb.GetTargetHttpsProxyRequest{Project: p, TargetHttpsProxy: id + "-https"})
		if err != nil || len(px.GetSslCertificates()) != 2 || px.GetQuicOverride() != k.quic || !strings.HasSuffix(px.GetSslPolicy(), "/sslPolicies/"+id+"-pol") {
			t.Errorf("https proxy = %v, %v; want two certificates, QUIC %s, the policy", px, err, k.quic)
		}
		pol, err := sslPolicies.Get(ctx, &computepb.GetSslPolicyRequest{Project: p, SslPolicy: id + "-pol"})
		if err != nil || pol.GetProfile() != k.profile || pol.GetMinTlsVersion() != "TLS_1_2" || len(pol.GetEnabledFeatures()) == 0 {
			t.Errorf("ssl policy = %v, %v; want %s", pol, err, k.profile)
		}
		c, err := certs.Get(ctx, &computepb.GetSslCertificateRequest{Project: p, SslCertificate: id + "-cert"})
		if err != nil || c.GetType() != "SELF_MANAGED" || c.GetCertificate() == "" || c.GetExpireTime() == "" {
			t.Errorf("ssl certificate = %v, %v", c, err)
		}
		mc, err := certs.Get(ctx, &computepb.GetSslCertificateRequest{Project: p, SslCertificate: id + "-mcert"})
		if err != nil || mc.GetType() != "MANAGED" || strings.Join(mc.GetManaged().GetDomains(), ",") != "www."+id+".example.com." {
			t.Errorf("managed ssl certificate = %v, %v", mc, err)
		}
		fr, err := gfrs.Get(ctx, &computepb.GetGlobalForwardingRuleRequest{Project: p, ForwardingRule: id + "-fr-http"})
		if err != nil || fr.GetLabels()["env"] != k.env || fr.GetPortRange() != "80-80" || !strings.HasSuffix(fr.GetTarget(), "/targetHttpProxies/"+id+"-http") {
			t.Errorf("global forwarding rule = %v, %v; want env %s", fr, err, k.env)
		}
		sp, err := armor.Get(ctx, &computepb.GetSecurityPolicyRequest{Project: p, SecurityPolicy: id + "-sp"})
		var deny *computepb.SecurityPolicyRule
		for _, r := range sp.GetRules() {
			if r.GetPriority() == 1000 {
				deny = r
			}
		}
		if err != nil || len(sp.GetRules()) != 2 || deny.GetAction() != k.action {
			t.Errorf("security policy = %v, %v; want the default rule and %s at 1000", sp, err, k.action)
		}
		var eps []string
		it := gnegs.ListNetworkEndpoints(ctx, &computepb.ListNetworkEndpointsGlobalNetworkEndpointGroupsRequest{Project: p, NetworkEndpointGroup: id + "-fqdn"})
		for {
			e, err := it.Next()
			if err != nil {
				break
			}
			eps = append(eps, fmt.Sprintf("%s:%d", e.GetNetworkEndpoint().GetFqdn(), e.GetNetworkEndpoint().GetPort()))
		}
		if strings.Join(eps, ",") != "www.example.com:443" {
			t.Errorf("internet NEG endpoints = %v; want www.example.com:443", eps)
		}
		sx, err := sslProxies.Get(ctx, &computepb.GetTargetSslProxyRequest{Project: p, TargetSslProxy: id + "-ssl"})
		if err != nil || sx.GetProxyHeader() != k.header || len(sx.GetSslCertificates()) != 1 {
			t.Errorf("ssl proxy = %v, %v; want header %s", sx, err, k.header)
		}
		tx, err := tcpProxies.Get(ctx, &computepb.GetTargetTcpProxyRequest{Project: p, TargetTcpProxy: id + "-tcp"})
		if err != nil || !strings.HasSuffix(tx.GetService(), "/backendServices/"+id+"-tcp") {
			t.Errorf("tcp proxy = %v, %v", tx, err)
		}
		gx, err := grpcProxies.Get(ctx, &computepb.GetTargetGrpcProxyRequest{Project: p, TargetGrpcProxy: id + "-grpc"})
		if err != nil || !gx.GetValidateForProxyless() || !strings.HasSuffix(gx.GetUrlMap(), "/urlMaps/"+id+"-grpc") {
			t.Errorf("grpc proxy = %v, %v", gx, err)
		}
	}
	read(first)

	outs := m.tfOutputs()
	if g := tfOutputString(outs, "bucket"); g != id+"-static-bucket true" {
		t.Errorf("data google_compute_backend_bucket = %q", g)
	}
	if g := tfOutputStrings(outs, "service_hcs"); len(g) != 1 || !strings.HasSuffix(g[0], "/healthChecks/"+id+"-hc") {
		t.Errorf("data google_compute_backend_service health_checks = %v", g)
	}
	c, _ := certs.Get(ctx, &computepb.GetSslCertificateRequest{Project: p, SslCertificate: id + "-cert"})
	if g := tfOutputString(outs, "cert_expiry"); g == "" || g != c.GetExpireTime() {
		t.Errorf("data google_compute_ssl_certificate expire_time = %q; the official client reads %q", g, c.GetExpireTime())
	}
	pol, _ := sslPolicies.Get(ctx, &computepb.GetSslPolicyRequest{Project: p, SslPolicy: id + "-pol"})
	if g := tfOutputStrings(outs, "ssl_features"); len(g) != len(pol.GetEnabledFeatures()) {
		t.Errorf("data google_compute_ssl_policy enabled_features = %v; the official client reads %v", g, pol.GetEnabledFeatures())
	}
	fr, _ := gfrs.Get(ctx, &computepb.GetGlobalForwardingRuleRequest{Project: p, ForwardingRule: id + "-fr-http"})
	if g := tfOutputString(outs, "fr"); g != fr.GetIPAddress()+":80-80" {
		t.Errorf("data google_compute_global_forwarding_rule = %q; the official client reads %s:80-80", g, fr.GetIPAddress())
	}
	if g := string(outs["proxy_certs"]); g != "2" {
		t.Errorf("data google_compute_target_https_proxy ssl_certificates = %s; want 2", g)
	}
	if g := tfOutputStrings(outs, "armor_rules"); strings.Join(g, ",") != "1000,2147483647" {
		t.Errorf("data google_compute_security_policy rules = %v", g)
	}
	if g := tfOutputString(outs, "hc_port"); g != "80" {
		t.Errorf("data google_compute_health_check port = %q", g)
	}
	if g := tfOutputStrings(outs, "lb_ranges"); len(g) == 0 {
		t.Errorf("data google_compute_lb_ip_ranges http_ssl_tcp_internal is empty")
	}
	m.planClean()

	second := knobs{10, "changed by Terraform", "/static/*", "RESTRICTED", "DISABLE", "PROXY_V1", "prod", "deny(404)"}
	m.write(module(second))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the load balancer's changes were not in place:\n%s", lastLines(out, 40))
	}
	read(second)
	m.planClean()

	g := "projects/" + p + "/global/"
	m.refreshOnly()
	m.importVerify("google_compute_http_health_check.legacy", g+"httpHealthChecks/"+id+"-legacy")
	m.importVerify("google_compute_https_health_check.legacys", g+"httpsHealthChecks/"+id+"-legacys")
	m.importVerify("google_compute_backend_bucket.static", g+"backendBuckets/"+id+"-static", "params")
	m.importVerify("google_compute_url_map.um", g+"urlMaps/"+id+"-um", "default_service")
	m.importVerify("google_compute_target_http_proxy.http", g+"targetHttpProxies/"+id+"-http", "url_map")
	m.importVerify("google_compute_target_https_proxy.https", g+"targetHttpsProxies/"+id+"-https", "server_tls_policy", "ssl_policy", "url_map")
	m.importVerifyKeep("google_compute_ssl_certificate.cert", g+"sslCertificates/"+id+"-cert", "name_prefix", "private_key", "private_key_wo", "private_key_wo_version")
	m.importVerify("google_compute_managed_ssl_certificate.mcert", g+"sslCertificates/"+id+"-mcert")
	m.importVerify("google_compute_ssl_policy.pol", g+"sslPolicies/"+id+"-pol")
	m.importVerify("google_compute_global_forwarding_rule.http", g+"forwardingRules/"+id+"-fr-http",
		"backend_service", "labels", "network", "no_automate_dns_zone", "port_range", "subnetwork", "target", "terraform_labels")
	m.importVerify("google_compute_security_policy.sp", g+"securityPolicies/"+id+"-sp", "labels", "terraform_labels")
	m.importVerify("google_compute_security_policy_rule.deny", g+"securityPolicies/"+id+"-sp/priority/1000", "security_policy")
	m.importVerify("google_compute_global_network_endpoint_group.fqdn", g+"networkEndpointGroups/"+id+"-fqdn")
	m.importVerify("google_compute_target_tcp_proxy.tcp", g+"targetTcpProxies/"+id+"-tcp", "backend_service")
	m.importVerify("google_compute_target_ssl_proxy.ssl", g+"targetSslProxies/"+id+"-ssl", "backend_service", "ssl_policy")
	m.importVerify("google_compute_target_grpc_proxy.grpc", g+"targetGrpcProxies/"+id+"-grpc")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = buckets.Get(ctx, &computepb.GetBackendBucketRequest{Project: p, BackendBucket: id + "-static"})
	tfNotFound(t, "the backend bucket", err)
	_, err = httpsProxies.Get(ctx, &computepb.GetTargetHttpsProxyRequest{Project: p, TargetHttpsProxy: id + "-https"})
	tfNotFound(t, "the https proxy", err)
	_, err = armor.Get(ctx, &computepb.GetSecurityPolicyRequest{Project: p, SecurityPolicy: id + "-sp"})
	tfNotFound(t, "the security policy", err)
	_, err = gnegs.Get(ctx, &computepb.GetGlobalNetworkEndpointGroupRequest{Project: p, NetworkEndpointGroup: id + "-fqdn"})
	tfNotFound(t, "the internet NEG", err)
	_, err = grpcProxies.Get(ctx, &computepb.GetTargetGrpcProxyRequest{Project: p, TargetGrpcProxy: id + "-grpc"})
	tfNotFound(t, "the grpc proxy", err)
}

// TestTerraformComputeRegionalProxiesAndGroups (#1578): a regional internal
// Application Load Balancer's HTTPS proxy with a regional SSL certificate
// and SSL policy, a regional internal proxy Network Load Balancer's target
// TCP proxy, a regional Cloud Armor policy with a rule of its own, a zonal
// hybrid NEG with endpoints made by google_compute_network_endpoint and
// google_compute_network_endpoints, a regional internet NEG with an
// endpoint, a target pool with a legacy health check, and an unmanaged
// instance group with a named port made by
// google_compute_instance_group_named_port. The data sources
// google_compute_region_ssl_certificate, _region_ssl_policy,
// _region_target_https_proxy, _region_security_policy,
// _network_endpoint_group, _region_network_endpoint_group, _instance_group
// and _instance_groups read them. The official client reads each; the plan
// is clean; the SSL profile, the Armor rule, the endpoints and the pool's
// health check change in place, and the TCP proxy (proxy_header) and the
// named port (port), ForceNew in the provider, are replaced; each imports;
// destroy removes them.
// covers: compute.regionSslCertificates.insert, compute.regionSslCertificates.get, compute.regionSslCertificates.delete, compute.regionSslPolicies.insert, compute.regionSslPolicies.get, compute.regionSslPolicies.patch, compute.regionSslPolicies.delete, compute.regionTargetHttpsProxies.insert, compute.regionTargetHttpsProxies.get, compute.regionTargetHttpsProxies.delete, compute.regionTargetTcpProxies.insert, compute.regionTargetTcpProxies.get, compute.regionTargetTcpProxies.delete, compute.regionSecurityPolicies.insert, compute.regionSecurityPolicies.get, compute.regionSecurityPolicies.addRule, compute.regionSecurityPolicies.getRule, compute.regionSecurityPolicies.patchRule, compute.regionSecurityPolicies.removeRule, compute.regionSecurityPolicies.delete, compute.networkEndpointGroups.insert, compute.networkEndpointGroups.get, compute.networkEndpointGroups.attachNetworkEndpoints, compute.networkEndpointGroups.detachNetworkEndpoints, compute.networkEndpointGroups.listNetworkEndpoints, compute.networkEndpointGroups.delete, compute.regionNetworkEndpointGroups.insert, compute.regionNetworkEndpointGroups.get, compute.regionNetworkEndpointGroups.attachNetworkEndpoints, compute.regionNetworkEndpointGroups.listNetworkEndpoints, compute.regionNetworkEndpointGroups.detachNetworkEndpoints, compute.regionNetworkEndpointGroups.delete, compute.targetPools.insert, compute.targetPools.get, compute.targetPools.addHealthCheck, compute.targetPools.removeHealthCheck, compute.targetPools.delete, compute.instanceGroups.insert, compute.instanceGroups.get, compute.instanceGroups.list, compute.instanceGroups.setNamedPorts, compute.instanceGroups.delete
func TestTerraformComputeRegionalProxiesAndGroups(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	rcerts, err := computeapi.NewRegionSslCertificatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rcerts.Close() })
	rpols, _ := computeapi.NewRegionSslPoliciesRESTClient(ctx, opts...)
	rhttps, _ := computeapi.NewRegionTargetHttpsProxiesRESTClient(ctx, opts...)
	rtcp, _ := computeapi.NewRegionTargetTcpProxiesRESTClient(ctx, opts...)
	rarmor, _ := computeapi.NewRegionSecurityPoliciesRESTClient(ctx, opts...)
	negs, _ := computeapi.NewNetworkEndpointGroupsRESTClient(ctx, opts...)
	rnegs, _ := computeapi.NewRegionNetworkEndpointGroupsRESTClient(ctx, opts...)
	pools, _ := computeapi.NewTargetPoolsRESTClient(ctx, opts...)
	groups, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	id := tfID("tfrlb", 14)
	const region, zone = "europe-west1", "europe-west1-b"
	crt, key := compatSelfSigned(t, "internal."+id+".example.com")
	type knobs struct {
		profile, header, action string
		endpoints               string
		hc, port                int
	}
	module := func(k knobs) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = "%[1]s-n"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  name          = "%[1]s-s"
  region        = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.83.0.0/24"
}
resource "google_compute_subnetwork" "proxy" {
  name          = "%[1]s-proxy"
  region        = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.84.0.0/24"
  purpose       = "REGIONAL_MANAGED_PROXY"
  role          = "ACTIVE"
}
resource "google_compute_region_health_check" "hc" {
  name   = "%[1]s-hc"
  region = %[2]q
  http_health_check {
    port = 80
  }
}
resource "google_compute_region_backend_service" "web" {
  name                  = "%[1]s-web"
  region                = %[2]q
  load_balancing_scheme = "INTERNAL_MANAGED"
  protocol              = "HTTP"
  health_checks         = [google_compute_region_health_check.hc.id]
}
resource "google_compute_region_url_map" "um" {
  name            = "%[1]s-um"
  region          = %[2]q
  default_service = google_compute_region_backend_service.web.id
}
resource "google_compute_region_ssl_certificate" "cert" {
  name        = "%[1]s-cert"
  region      = %[2]q
  private_key = %[9]q
  certificate = %[10]q
}
resource "google_compute_region_ssl_policy" "pol" {
  name            = "%[1]s-pol"
  region          = %[2]q
  profile         = %[3]q
  min_tls_version = "TLS_1_2"
}
resource "google_compute_region_target_https_proxy" "https" {
  name             = "%[1]s-https"
  region           = %[2]q
  url_map          = google_compute_region_url_map.um.id
  ssl_certificates = [google_compute_region_ssl_certificate.cert.id]
  ssl_policy       = google_compute_region_ssl_policy.pol.id
  depends_on       = [google_compute_subnetwork.proxy]
}
resource "google_compute_region_backend_service" "tcp" {
  name                  = "%[1]s-tcp"
  region                = %[2]q
  load_balancing_scheme = "INTERNAL_MANAGED"
  protocol              = "TCP"
  health_checks         = [google_compute_region_health_check.hc.id]
}
resource "google_compute_region_target_tcp_proxy" "tcp" {
  name            = "%[1]s-tcp"
  region          = %[2]q
  backend_service = google_compute_region_backend_service.tcp.id
  proxy_header    = %[4]q
  depends_on      = [google_compute_subnetwork.proxy]
}
resource "google_compute_region_security_policy" "sp" {
  name        = "%[1]s-sp"
  region      = %[2]q
  description = "made by Terraform"
  type        = "CLOUD_ARMOR"
}
resource "google_compute_region_security_policy_rule" "deny" {
  region          = %[2]q
  security_policy = google_compute_region_security_policy.sp.name
  priority        = 100
  action          = %[5]q
  description     = "the documentation range"
  match {
    versioned_expr = "SRC_IPS_V1"
    config {
      src_ip_ranges = ["192.0.2.0/24"]
    }
  }
}
resource "google_compute_network_endpoint_group" "hybrid" {
  name                  = "%[1]s-hybrid"
  zone                  = %[11]q
  network               = google_compute_network.n.id
  network_endpoint_type = "NON_GCP_PRIVATE_IP_PORT"
  default_port          = 80
}
resource "google_compute_network_endpoint" "one" {
  network_endpoint_group = google_compute_network_endpoint_group.hybrid.name
  zone                   = %[11]q
  ip_address             = "192.168.10.1"
  port                   = 80
}
resource "google_compute_network_endpoint_group" "many" {
  name                  = "%[1]s-many"
  zone                  = %[11]q
  network               = google_compute_network.n.id
  network_endpoint_type = "NON_GCP_PRIVATE_IP_PORT"
  default_port          = 8080
}
resource "google_compute_network_endpoints" "many" {
  network_endpoint_group = google_compute_network_endpoint_group.many.name
  zone                   = %[11]q
  %[6]s
}
resource "google_compute_region_network_endpoint_group" "fqdn" {
  name                  = "%[1]s-fqdn"
  region                = %[2]q
  network               = google_compute_network.n.id
  network_endpoint_type = "INTERNET_FQDN_PORT"
}
resource "google_compute_region_network_endpoint" "e" {
  region                        = %[2]q
  region_network_endpoint_group = google_compute_region_network_endpoint_group.fqdn.name
  fqdn                          = "www.example.com"
  port                          = 443
}
resource "google_compute_http_health_check" "a" {
  name = "%[1]s-hca"
}
resource "google_compute_http_health_check" "b" {
  name = "%[1]s-hcb"
}
resource "google_compute_target_pool" "pool" {
  name             = "%[1]s-pool"
  region           = %[2]q
  session_affinity = "CLIENT_IP"
  health_checks    = [%[7]s]
}
resource "google_compute_instance_group" "ig" {
  name        = "%[1]s-ig"
  zone        = %[11]q
  network     = google_compute_network.n.id
  description = "no instances yet"
  # Its named ports are google_compute_instance_group_named_port's, as
  # the provider's documentation of that resource says.
  lifecycle {
    ignore_changes = [named_port]
  }
}
resource "google_compute_instance_group_named_port" "admin" {
  group = google_compute_instance_group.ig.id
  zone  = %[11]q
  name  = "admin"
  port  = %[8]d
}

data "google_compute_region_ssl_certificate" "cert" {
  name   = google_compute_region_ssl_certificate.cert.name
  region = %[2]q
}
data "google_compute_region_ssl_policy" "pol" {
  name   = google_compute_region_ssl_policy.pol.name
  region = %[2]q
}
data "google_compute_region_target_https_proxy" "https" {
  name   = google_compute_region_target_https_proxy.https.name
  region = %[2]q
}
data "google_compute_region_security_policy" "sp" {
  name       = google_compute_region_security_policy.sp.name
  region     = %[2]q
  depends_on = [google_compute_region_security_policy_rule.deny]
}
data "google_compute_network_endpoint_group" "hybrid" {
  name       = google_compute_network_endpoint_group.hybrid.name
  zone       = %[11]q
  depends_on = [google_compute_network_endpoint.one]
}
data "google_compute_region_network_endpoint_group" "fqdn" {
  name   = google_compute_region_network_endpoint_group.fqdn.name
  region = %[2]q
}
data "google_compute_instance_group" "ig" {
  name       = google_compute_instance_group.ig.name
  zone       = %[11]q
  depends_on = [google_compute_instance_group_named_port.admin]
}
data "google_compute_instance_groups" "z" {
  zone       = %[11]q
  filter     = "name eq %[1]s-ig"
  depends_on = [google_compute_instance_group.ig]
}
output "cert" { value = tostring(data.google_compute_region_ssl_certificate.cert.certificate_id) }
output "profile" { value = data.google_compute_region_ssl_policy.pol.profile }
output "proxy_certs" { value = length(data.google_compute_region_target_https_proxy.https.ssl_certificates) }
output "armor_rules" { value = sort([for r in data.google_compute_region_security_policy.sp.rules : tostring(r.priority)]) }
output "neg_size" { value = tostring(data.google_compute_network_endpoint_group.hybrid.size) }
output "fqdn_type" { value = data.google_compute_region_network_endpoint_group.fqdn.network_endpoint_type }
output "ig_ports" { value = [for np in data.google_compute_instance_group.ig.named_port : "${np.name}:${np.port}"] }
output "igs" { value = [for g in data.google_compute_instance_groups.z.instance_groups : g.name] }
`, id, region, k.profile, k.header, k.action, k.endpoints, poolChecks(k.hc), k.port, key, crt, zone)
	}
	eps := func(ips ...string) string {
		var b strings.Builder
		for _, ip := range ips {
			fmt.Fprintf(&b, "network_endpoints {\n    ip_address = %q\n    port       = 8080\n  }\n  ", ip)
		}
		return b.String()
	}
	first := knobs{"COMPATIBLE", "NONE", "deny(403)", eps("192.168.20.1", "192.168.20.2"), 1, 8081}
	m.write(module(first))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	read := func(k knobs, nmany int) {
		t.Helper()
		c, err := rcerts.Get(ctx, &computepb.GetRegionSslCertificateRequest{Project: p, Region: region, SslCertificate: id + "-cert"})
		if err != nil || c.GetCertificate() == "" || c.GetType() != "SELF_MANAGED" {
			t.Errorf("region ssl certificate = %v, %v", c, err)
		}
		pol, err := rpols.Get(ctx, &computepb.GetRegionSslPolicyRequest{Project: p, Region: region, SslPolicy: id + "-pol"})
		if err != nil || pol.GetProfile() != k.profile {
			t.Errorf("region ssl policy = %v, %v; want %s", pol, err, k.profile)
		}
		px, err := rhttps.Get(ctx, &computepb.GetRegionTargetHttpsProxyRequest{Project: p, Region: region, TargetHttpsProxy: id + "-https"})
		if err != nil || len(px.GetSslCertificates()) != 1 || !strings.HasSuffix(px.GetSslPolicy(), "/sslPolicies/"+id+"-pol") {
			t.Errorf("region https proxy = %v, %v", px, err)
		}
		tx, err := rtcp.Get(ctx, &computepb.GetRegionTargetTcpProxyRequest{Project: p, Region: region, TargetTcpProxy: id + "-tcp"})
		if err != nil || tx.GetProxyHeader() != k.header {
			t.Errorf("region tcp proxy = %v, %v; want header %s", tx, err, k.header)
		}
		sp, err := rarmor.Get(ctx, &computepb.GetRegionSecurityPolicyRequest{Project: p, Region: region, SecurityPolicy: id + "-sp"})
		var deny *computepb.SecurityPolicyRule
		for _, r := range sp.GetRules() {
			if r.GetPriority() == 100 {
				deny = r
			}
		}
		if err != nil || deny.GetAction() != k.action {
			t.Errorf("region security policy = %v, %v; want %s at 100", sp, err, k.action)
		}
		count := func(neg string) int {
			n := 0
			it := negs.ListNetworkEndpoints(ctx, &computepb.ListNetworkEndpointsNetworkEndpointGroupsRequest{Project: p, Zone: zone, NetworkEndpointGroup: neg})
			for {
				if _, err := it.Next(); err != nil {
					return n
				}
				n++
			}
		}
		if n := count(id + "-hybrid"); n != 1 {
			t.Errorf("hybrid NEG endpoints = %d; want 1", n)
		}
		if n := count(id + "-many"); n != nmany {
			t.Errorf("the second NEG's endpoints = %d; want %d", n, nmany)
		}
		var fq []string
		ri := rnegs.ListNetworkEndpoints(ctx, &computepb.ListNetworkEndpointsRegionNetworkEndpointGroupsRequest{Project: p, Region: region, NetworkEndpointGroup: id + "-fqdn"})
		for {
			e, err := ri.Next()
			if err != nil {
				break
			}
			fq = append(fq, fmt.Sprintf("%s:%d", e.GetNetworkEndpoint().GetFqdn(), e.GetNetworkEndpoint().GetPort()))
		}
		if strings.Join(fq, ",") != "www.example.com:443" {
			t.Errorf("regional internet NEG endpoints = %v", fq)
		}
		tp, err := pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: p, Region: region, TargetPool: id + "-pool"})
		want := map[int]string{1: "-hca", 2: "-hcb"}[k.hc]
		if err != nil || tp.GetSessionAffinity() != "CLIENT_IP" || len(tp.GetHealthChecks()) != 1 || !strings.HasSuffix(tp.GetHealthChecks()[0], "/httpHealthChecks/"+id+want) {
			t.Errorf("target pool = %v, %v; want health check %s%s", tp, err, id, want)
		}
		ig, err := groups.Get(ctx, &computepb.GetInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: id + "-ig"})
		if err != nil || len(ig.GetNamedPorts()) != 1 || ig.GetNamedPorts()[0].GetName() != "admin" || ig.GetNamedPorts()[0].GetPort() != int32(k.port) {
			t.Errorf("instance group = %v, %v; want admin:%d", ig, err, k.port)
		}
	}
	read(first, 2)

	outs := m.tfOutputs()
	c, _ := rcerts.Get(ctx, &computepb.GetRegionSslCertificateRequest{Project: p, Region: region, SslCertificate: id + "-cert"})
	if g := tfOutputString(outs, "cert"); g != fmt.Sprint(c.GetId()) {
		t.Errorf("data google_compute_region_ssl_certificate certificate_id = %q; the official client reads %d", g, c.GetId())
	}
	if g := tfOutputString(outs, "profile"); g != "COMPATIBLE" {
		t.Errorf("data google_compute_region_ssl_policy profile = %q", g)
	}
	if g := string(outs["proxy_certs"]); g != "1" {
		t.Errorf("data google_compute_region_target_https_proxy ssl_certificates = %s", g)
	}
	if g := tfOutputStrings(outs, "armor_rules"); len(g) == 0 || g[0] != "100" {
		t.Errorf("data google_compute_region_security_policy rules = %v; want 100 among them", g)
	}
	if g := tfOutputString(outs, "neg_size"); g != "1" {
		t.Errorf("data google_compute_network_endpoint_group size = %q; want 1", g)
	}
	if g := tfOutputString(outs, "fqdn_type"); g != "INTERNET_FQDN_PORT" {
		t.Errorf("data google_compute_region_network_endpoint_group type = %q", g)
	}
	if g := tfOutputStrings(outs, "ig_ports"); strings.Join(g, ",") != "admin:8081" {
		t.Errorf("data google_compute_instance_group named_port = %v", g)
	}
	if g := tfOutputStrings(outs, "igs"); strings.Join(g, ",") != id+"-ig" {
		t.Errorf("data google_compute_instance_groups = %v", g)
	}
	m.planClean()

	second := knobs{"MODERN", "PROXY_V1", "deny(404)", eps("192.168.20.1", "192.168.20.3", "192.168.20.4"), 2, 8082}
	m.write(module(second))
	// A regional target TCP proxy's proxy_header and a named port's port
	// are ForceNew in hashicorp/google 8.12.0 (read 2026-12-02), so those
	// two are replaced, as against Google; the rest change in place.
	plan := m.stdout("plan", "-input=false", "-no-color")
	var replaced []string
	for _, l := range strings.Split(plan, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "# ") && strings.HasSuffix(l, " must be replaced") {
			replaced = append(replaced, strings.TrimSuffix(strings.TrimPrefix(l, "# "), " must be replaced"))
		}
	}
	if strings.Join(replaced, ",") != "google_compute_instance_group_named_port.admin,google_compute_region_target_tcp_proxy.tcp" {
		t.Errorf("replaced = %v; want only the named port and the TCP proxy:\n%s", replaced, lastLines(plan, 60))
	}
	if !strings.Contains(plan, "Plan: 2 to add,") || !strings.Contains(plan, " 2 to destroy.") {
		t.Errorf("plan summary:\n%s", lastLines(plan, 20))
	}
	m.apply()
	read(second, 3)
	m.planClean()

	r := "projects/" + p + "/regions/" + region + "/"
	z := "projects/" + p + "/zones/" + zone + "/"
	m.refreshOnly()
	m.importVerifyKeep("google_compute_region_ssl_certificate.cert", r+"sslCertificates/"+id+"-cert", "name_prefix", "private_key", "private_key_wo", "private_key_wo_version", "region")
	m.importVerify("google_compute_region_ssl_policy.pol", r+"sslPolicies/"+id+"-pol", "region")
	m.importVerify("google_compute_region_target_https_proxy.https", r+"targetHttpsProxies/"+id+"-https", "region", "server_tls_policy", "ssl_policy", "url_map")
	m.importVerify("google_compute_region_target_tcp_proxy.tcp", r+"targetTcpProxies/"+id+"-tcp", "backend_service", "region")
	m.importVerify("google_compute_region_security_policy.sp", r+"securityPolicies/"+id+"-sp", "region")
	m.importVerify("google_compute_region_security_policy_rule.deny", r+"securityPolicies/"+id+"-sp/priority/100", "region", "security_policy")
	m.importVerify("google_compute_network_endpoint_group.hybrid", z+"networkEndpointGroups/"+id+"-hybrid", "network", "subnetwork", "zone")
	m.importVerify("google_compute_network_endpoint.one", z+"networkEndpointGroups/"+id+"-hybrid//192.168.10.1/80")
	m.importVerify("google_compute_region_network_endpoint_group.fqdn", r+"networkEndpointGroups/"+id+"-fqdn", "network", "psc_data.0.producer_port", "region", "subnetwork")
	m.importVerify("google_compute_target_pool.pool", r+"targetPools/"+id+"-pool")
	m.importVerify("google_compute_instance_group.ig", z+"instanceGroups/"+id+"-ig")
	m.importVerify("google_compute_instance_group_named_port.admin", z+"instanceGroups/"+id+"-ig/8082/admin", "group", "zone")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = rhttps.Get(ctx, &computepb.GetRegionTargetHttpsProxyRequest{Project: p, Region: region, TargetHttpsProxy: id + "-https"})
	tfNotFound(t, "the region https proxy", err)
	_, err = rarmor.Get(ctx, &computepb.GetRegionSecurityPolicyRequest{Project: p, Region: region, SecurityPolicy: id + "-sp"})
	tfNotFound(t, "the region security policy", err)
	_, err = negs.Get(ctx, &computepb.GetNetworkEndpointGroupRequest{Project: p, Zone: zone, NetworkEndpointGroup: id + "-hybrid"})
	tfNotFound(t, "the hybrid NEG", err)
	_, err = pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: p, Region: region, TargetPool: id + "-pool"})
	tfNotFound(t, "the target pool", err)
	_, err = groups.Get(ctx, &computepb.GetInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: id + "-ig"})
	tfNotFound(t, "the instance group", err)
}

// poolChecks is the target pool's one legacy health check, a or b.
func poolChecks(n int) string {
	if n == 2 {
		return "google_compute_http_health_check.b.name"
	}
	return "google_compute_http_health_check.a.name"
}

// refreshOnly writes a refresh to the state: hashicorp/google's SDK keeps
// the planned value of a computed attribute an update changes without
// marking it unknown (an SSL policy's enabled_features after its profile
// changes, a security policy's rules after a rule resource changes one), so
// the state holds the old value until a refresh, as against Google; the
// provider's acceptance tests refresh before they verify an import.
func (m *tfModule) refreshOnly() {
	m.t.Helper()
	m.must("apply", "-refresh-only", "-auto-approve", "-input=false", "-no-color")
}

// importVerifyKeep verifies an import, then puts back the applied state:
// for a resource whose ForceNew argument the provider never reads back (an
// SSL certificate's private_key), an imported one is replaced by the next
// apply, as against Google, and a certificate in use cannot be deleted
// first.
func (m *tfModule) importVerifyKeep(addr, id string, ignore ...string) {
	m.t.Helper()
	path := filepath.Join(m.dir, "terraform.tfstate")
	saved, err := os.ReadFile(path)
	if err != nil {
		m.t.Fatal(err)
	}
	m.importVerify(addr, id, ignore...)
	if err := os.WriteFile(path, saved, 0o644); err != nil {
		m.t.Fatal(err)
	}
}
