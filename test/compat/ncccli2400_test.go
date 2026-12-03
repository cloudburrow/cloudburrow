//go:build compat

package compat

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// covers: google.cloud.networkconnectivity.v1.HubService/CreateHub, google.cloud.networkconnectivity.v1.HubService/GetHub, google.cloud.networkconnectivity.v1.HubService/ListHubs, google.cloud.networkconnectivity.v1.HubService/DeleteHub, google.cloud.networkconnectivity.v1.HubService/ListHubSpokes, google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.cloud.networkconnectivity.v1.HubService/GetSpoke, google.cloud.networkconnectivity.v1.HubService/DeleteSpoke, google.cloud.networkconnectivity.v1.HubService/ListRouteTables, google.cloud.networkconnectivity.v1.HubService/ListRoutes, google.cloud.networkconnectivity.v1.InternalRangeService/CreateInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/GetInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/DeleteInternalRange, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/CreatePolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/GetPolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/DeletePolicyBasedRoute
//
// TestGcloudNetworkConnectivity2400 (#2400): gcloud network-connectivity
// in a throwaway configuration (gcloud-setup's override of
// networkconnectivity), as the how-to pages run it: hubs create with a
// star topology, spokes linked-vpc-network create in the center group,
// hubs list-spokes, route-tables and routes list, internal-ranges create
// and describe, policy-based-routes create and describe, then the
// deletes, each waited on.
func TestGcloudNetworkConnectivity2400(t *testing.T) {
	h := New(t)
	computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	pr := "--project=" + p
	sfx := time.Now().UnixNano() % 1e6
	net, hub, spoke := fmt.Sprintf("gnc-net-%d", sfx), fmt.Sprintf("gnc-hub-%d", sfx), fmt.Sprintf("gnc-sp-%d", sfx)
	ir, pbr := fmt.Sprintf("gnc-ir-%d", sfx), fmt.Sprintf("gnc-pbr-%d", sfx)
	t.Cleanup(func() {
		_, _ = run("network-connectivity", "policy-based-routes", "delete", pbr, pr)
		_, _ = run("network-connectivity", "internal-ranges", "delete", ir, pr)
		_, _ = run("network-connectivity", "spokes", "delete", spoke, "--global", pr)
		_, _ = run("network-connectivity", "hubs", "delete", hub, pr)
		_, _ = run("compute", "networks", "subnets", "delete", net, "--region=us-central1", pr)
		_, _ = run("compute", "networks", "delete", net, pr)
	})
	gc("compute", "networks", "create", net, "--subnet-mode=custom", pr)
	gc("compute", "networks", "subnets", "create", net, "--network="+net, "--range=10.131.0.0/24", "--region=us-central1", pr)

	gc("network-connectivity", "hubs", "create", hub, "--description=gcloud hub", "--preset-topology=star", pr)
	if got := gc("network-connectivity", "hubs", "describe", hub, "--format=value(presetTopology,description,state)", pr); !strings.Contains(got, "STAR") ||
		!strings.Contains(got, "gcloud hub") {
		t.Errorf("hubs describe: %q", got)
	}
	if got := gc("network-connectivity", "hubs", "list", "--format=value(name)", pr); !strings.Contains(got, hub) {
		t.Errorf("hubs list: %q", got)
	}
	gc("network-connectivity", "spokes", "linked-vpc-network", "create", spoke, "--hub="+hub, "--vpc-network="+net, "--group=center", "--global", pr)
	if got := gc("network-connectivity", "spokes", "describe", spoke, "--global", "--format=value(state,spokeType,group)", pr); !strings.Contains(got, "ACTIVE") ||
		!strings.Contains(got, "VPC_NETWORK") || !strings.Contains(got, "center") {
		t.Errorf("spokes describe: %q", got)
	}
	if got := gc("network-connectivity", "hubs", "list-spokes", hub, "--format=value(name)", pr); !strings.Contains(got, spoke) {
		t.Errorf("hubs list-spokes: %q", got)
	}
	if got := gc("network-connectivity", "hubs", "route-tables", "list", "--hub="+hub, "--format=value(name)", pr); !strings.Contains(got, "center") ||
		!strings.Contains(got, "edge") {
		t.Errorf("route-tables list: %q", got)
	}
	if got := gc("network-connectivity", "hubs", "route-tables", "routes", "list", "--hub="+hub, "--route_table=edge", "--format=value(ipCidrRange)", pr); !strings.Contains(got, "10.131.0.0/24") {
		t.Errorf("the edge table holds the center's route: %q", got)
	}

	gc("network-connectivity", "internal-ranges", "create", ir, "--network="+net, "--ip-cidr-range=10.132.0.0/24", "--description=gcloud range", pr)
	if got := gc("network-connectivity", "internal-ranges", "describe", ir, "--format=value(ipCidrRange,usage,peering)", pr); !strings.Contains(got, "10.132.0.0/24") ||
		!strings.Contains(got, "FOR_VPC") || !strings.Contains(got, "FOR_SELF") {
		t.Errorf("internal-ranges describe: %q", got)
	}
	gc("network-connectivity", "policy-based-routes", "create", pbr, "--network=projects/"+p+"/global/networks/"+net, "--destination-range=10.140.0.0/16",
		"--protocol-version=ipv4", "--next-hop-ilb-ip=10.131.0.250", "--priority=500", pr)
	if got := gc("network-connectivity", "policy-based-routes", "describe", pbr, "--format=value(priority,filter.destRange,nextHopIlbIp,warnings[0].code)", pr); !strings.Contains(got, "500") ||
		!strings.Contains(got, "10.140.0.0/16") || !strings.Contains(got, "RESOURCE_NOT_ACTIVE") {
		t.Errorf("policy-based-routes describe: %q", got)
	}
	gc("network-connectivity", "policy-based-routes", "delete", pbr, pr)
	gc("network-connectivity", "internal-ranges", "delete", ir, pr)
	if out, err := run("network-connectivity", "hubs", "delete", hub, pr); err == nil {
		t.Errorf("a hub with a spoke deleted: %s", out)
	}
	gc("network-connectivity", "spokes", "delete", spoke, "--global", pr)
	gc("network-connectivity", "hubs", "delete", hub, pr)
}

// covers: google.cloud.networkconnectivity.v1.HubService/CreateHub, google.cloud.networkconnectivity.v1.HubService/GetHub, google.cloud.networkconnectivity.v1.HubService/UpdateHub, google.cloud.networkconnectivity.v1.HubService/DeleteHub, google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.cloud.networkconnectivity.v1.HubService/GetSpoke, google.cloud.networkconnectivity.v1.HubService/UpdateSpoke, google.cloud.networkconnectivity.v1.HubService/DeleteSpoke, google.cloud.networkconnectivity.v1.HubService/GetGroup, google.cloud.networkconnectivity.v1.HubService/UpdateGroup, google.cloud.networkconnectivity.v1.InternalRangeService/CreateInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/GetInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/DeleteInternalRange, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/CreatePolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/GetPolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/DeletePolicyBasedRoute
//
// TestTerraformNetworkConnectivityCenter2400 (#2400): a module with
// google_network_connectivity_hub, _spoke (a VPC spoke with an exclude
// range), _group (the hub's default group auto-accepting a project),
// _internal_range and _policy_based_route through
// network_connectivity_custom_endpoint on the Compute Engine port; the
// official clients read them, the plan is clean, the hub's description
// and the spoke's exclude range change in place, and destroy removes
// them.
func TestTerraformNetworkConnectivityCenter2400(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	m := newTFModule(t)
	n := tfID("tf-ncc-", 24)
	module := func(desc, exclude string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = %[1]q
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "s" {
  name          = %[1]q
  ip_cidr_range = "10.141.0.0/24"
  region        = "us-central1"
  network       = google_compute_network.n.id
}

resource "google_compute_subnetwork" "s2" {
  name          = "%[1]s-2"
  ip_cidr_range = "10.141.1.0/24"
  region        = "us-central1"
  network       = google_compute_network.n.id
}

resource "google_network_connectivity_hub" "h" {
  name        = %[1]q
  description = %[2]q
}

resource "google_network_connectivity_group" "default" {
  hub  = google_network_connectivity_hub.h.id
  name = "default"
  auto_accept {
    auto_accept_projects = ["tf-accepted-project"]
  }
}

resource "google_network_connectivity_spoke" "s" {
  name     = %[1]q
  location = "global"
  hub      = google_network_connectivity_hub.h.id
  linked_vpc_network {
    uri                   = google_compute_network.n.self_link
    exclude_export_ranges = [%[3]q]
  }
  depends_on = [google_compute_subnetwork.s, google_compute_subnetwork.s2]
}

resource "google_network_connectivity_internal_range" "r" {
  name          = %[1]q
  network       = google_compute_network.n.id
  usage         = "FOR_VPC"
  peering       = "FOR_SELF"
  ip_cidr_range = "10.142.0.0/24"
}

resource "google_network_connectivity_policy_based_route" "p" {
  name     = %[1]q
  network  = google_compute_network.n.id
  priority = 300
  filter {
    protocol_version = "IPV4"
    ip_protocol      = "TCP"
    dest_range       = "10.150.0.0/16"
  }
  virtual_machine {
    tags = ["pbr"]
  }
  next_hop_other_routes = "DEFAULT_ROUTING"
}
`, n, desc, exclude)
	}
	m.write(module("tf hub", "10.141.1.0/24"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	g := "projects/" + m.project + "/locations/global"
	hub, err := c.hub.GetHub(h.Context(), &ncpb.GetHubRequest{Name: g + "/hubs/" + n})
	if err != nil || hub.GetDescription() != "tf hub" {
		t.Fatalf("GetHub = %v, %v", hub, err)
	}
	grp, err := c.hub.GetGroup(h.Context(), &ncpb.GetGroupRequest{Name: g + "/hubs/" + n + "/groups/default"})
	if err != nil || strings.Join(grp.GetAutoAccept().GetAutoAcceptProjects(), ",") != "tf-accepted-project" {
		t.Fatalf("GetGroup = %v, %v", grp, err)
	}
	spoke := func() *ncpb.Spoke {
		t.Helper()
		sp, err := c.hub.GetSpoke(h.Context(), &ncpb.GetSpokeRequest{Name: g + "/spokes/" + n})
		if err != nil || sp.GetState() != ncpb.State_ACTIVE {
			t.Fatalf("GetSpoke = %v, %v", sp, err)
		}
		return sp
	}
	if ex := spoke().GetLinkedVpcNetwork().GetExcludeExportRanges(); strings.Join(ex, ",") != "10.141.1.0/24" {
		t.Errorf("the spoke's exclude ranges: %v", ex)
	}
	if r, err := c.ranges.GetInternalRange(h.Context(), &ncpb.GetInternalRangeRequest{Name: g + "/internalRanges/" + n}); err != nil || r.GetIpCidrRange() != "10.142.0.0/24" {
		t.Fatalf("GetInternalRange = %v, %v", r, err)
	}
	if r, err := c.pbr.GetPolicyBasedRoute(h.Context(), &ncpb.GetPolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/" + n}); err != nil || r.GetPriority() != 300 ||
		r.GetNextHopOtherRoutes() != ncpb.PolicyBasedRoute_DEFAULT_ROUTING || strings.Join(r.GetVirtualMachine().GetTags(), ",") != "pbr" {
		t.Fatalf("GetPolicyBasedRoute = %v, %v", r, err)
	}
	m.planClean()
	m.write(module("tf hub edited", "10.141.0.0/24"))
	m.apply()
	if hub, _ = c.hub.GetHub(h.Context(), &ncpb.GetHubRequest{Name: g + "/hubs/" + n}); hub.GetDescription() != "tf hub edited" {
		t.Errorf("after the update the hub is %v", hub)
	}
	if ex := spoke().GetLinkedVpcNetwork().GetExcludeExportRanges(); strings.Join(ex, ",") != "10.141.0.0/24" {
		t.Errorf("after the update the spoke's exclude ranges are %v", ex)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.hub.GetHub(h.Context(), &ncpb.GetHubRequest{Name: g + "/hubs/" + n}); status.Code(err) != codes.NotFound {
		t.Errorf("GetHub after destroy = %v; want NOT_FOUND", err)
	}
	if _, err := c.ranges.GetInternalRange(h.Context(), &ncpb.GetInternalRangeRequest{Name: g + "/internalRanges/" + n}); status.Code(err) != codes.NotFound {
		t.Errorf("GetInternalRange after destroy = %v; want NOT_FOUND", err)
	}
}
