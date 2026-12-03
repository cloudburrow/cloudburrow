//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
)

// Compute Engine's resources the port serves that round 8 (#1578) left
// without a Terraform test (#1578, round 9): snapshots, regional instance
// templates, target instances, service attachments, network edge security
// services, Shared VPC host and service projects, and the IAM resources of
// disks, regional disks, instances, snapshots, subnetworks and network
// firewall policies (global and regional); the backend service and bucket
// IAM resources are google-beta's only in 8.12.0. Each
// test applies with hashicorp/google (the pin, hash-locked) through
// `cloudburrow terraform` with egress blocked, reads back with the official
// compute/apiv1 REST client, plans clean, updates in place where the
// provider can, imports with the provider's own ImportStateVerifyIgnore
// lists, and destroys.

// TestTerraformComputeSnapshotTemplateAndTargetInstance (#1578): a blank
// zonal disk and a snapshot of it (google_compute_snapshot, made through
// disks.createSnapshot as the provider does), a regional instance template
// (google_compute_region_instance_template), and a VM with a target
// instance in front of it (google_compute_target_instance) that a regional
// forwarding rule sends its traffic to. The data sources
// google_compute_snapshot and google_compute_region_instance_template read
// them. The official client reads each; the plan is clean; the snapshot's
// labels change in place (snapshots.setLabels); each imports; destroy
// removes them.
// covers: compute.disks.insert, compute.disks.createSnapshot, compute.snapshots.get, compute.snapshots.list, compute.snapshots.setLabels, compute.snapshots.delete, compute.regionInstanceTemplates.insert, compute.regionInstanceTemplates.get, compute.regionInstanceTemplates.list, compute.regionInstanceTemplates.delete, compute.targetInstances.insert, compute.targetInstances.get, compute.targetInstances.delete, compute.forwardingRules.insert, compute.forwardingRules.get, compute.forwardingRules.delete
func TestTerraformComputeSnapshotTemplateAndTargetInstance(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	snaps, err := computeapi.NewSnapshotsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snaps.Close() })
	rtpls, _ := computeapi.NewRegionInstanceTemplatesRESTClient(ctx, opts...)
	tis, _ := computeapi.NewTargetInstancesRESTClient(ctx, opts...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	id := tfID("tfsnap", 14)
	const region, zone = "us-central1", "us-central1-a"
	module := func(team string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = "%[1]s-n"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  name          = "%[1]s-s"
  region        = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.84.0.0/24"
}
resource "google_compute_disk" "d" {
  name = "%[1]s-d"
  zone = %[3]q
  size = 10
}
resource "google_compute_snapshot" "s" {
  name        = "%[1]s-s"
  zone        = %[3]q
  source_disk = google_compute_disk.d.id
  description = "made by Terraform"
  labels = {
    team = %[4]q
  }
}
resource "google_compute_region_instance_template" "t" {
  name           = "%[1]s-t"
  region         = %[2]q
  machine_type   = "e2-small"
  can_ip_forward = false
  tags           = ["web"]
  disk {
    source_image = "debian-cloud/debian-12"
    auto_delete  = true
    boot         = true
  }
  network_interface {
    subnetwork = google_compute_subnetwork.s.id
  }
  metadata = {
    role = "web"
  }
  labels = {
    team = "web"
  }
}
resource "google_compute_instance" "vm" {
  name         = "%[1]s-vm"
  zone         = %[3]q
  machine_type = "e2-small"
  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
    }
  }
  network_interface {
    subnetwork = google_compute_subnetwork.s.id
  }
}
resource "google_compute_target_instance" "ti" {
  name        = "%[1]s-ti"
  zone        = %[3]q
  instance    = google_compute_instance.vm.id
  description = "in front of the VM"
}
resource "google_compute_forwarding_rule" "fr" {
  name        = "%[1]s-fr"
  region      = %[2]q
  target      = google_compute_target_instance.ti.id
  ip_protocol = "TCP"
  port_range  = "80"
}

data "google_compute_snapshot" "s" {
  name = google_compute_snapshot.s.name
}
data "google_compute_region_instance_template" "t" {
  name   = google_compute_region_instance_template.t.name
  region = %[2]q
}
output "snapshot_disk" { value = data.google_compute_snapshot.s.source_disk }
output "snapshot_size" { value = tostring(data.google_compute_snapshot.s.disk_size_gb) }
output "template_machine" { value = data.google_compute_region_instance_template.t.machine_type }
output "template_image" { value = data.google_compute_region_instance_template.t.disk[0].source_image }
`, id, region, zone, team)
	}
	m.write(module("one"))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	read := func(team string) {
		t.Helper()
		s, err := snaps.Get(ctx, &computepb.GetSnapshotRequest{Project: p, Snapshot: id + "-s"})
		if err != nil || !strings.HasSuffix(s.GetSourceDisk(), "/zones/"+zone+"/disks/"+id+"-d") || s.GetLabels()["team"] != team ||
			s.GetDescription() != "made by Terraform" || s.GetDiskSizeGb() != 10 || s.GetStatus() != "READY" {
			t.Errorf("snapshot = %v, %v; want READY of %s-d, team %s", s, err, id, team)
		}
		tp, err := rtpls.Get(ctx, &computepb.GetRegionInstanceTemplateRequest{Project: p, Region: region, InstanceTemplate: id + "-t"})
		pr := tp.GetProperties()
		if err != nil || pr.GetMachineType() != "e2-small" || len(pr.GetDisks()) != 1 || !pr.GetDisks()[0].GetBoot() ||
			!strings.HasSuffix(pr.GetNetworkInterfaces()[0].GetSubnetwork(), "/regions/"+region+"/subnetworks/"+id+"-s") ||
			strings.Join(pr.GetTags().GetItems(), ",") != "web" || pr.GetLabels()["team"] != "web" ||
			!strings.HasSuffix(tp.GetRegion(), "/regions/"+region) {
			t.Errorf("regional instance template = %v, %v", tp, err)
		}
		ti, err := tis.Get(ctx, &computepb.GetTargetInstanceRequest{Project: p, Zone: zone, TargetInstance: id + "-ti"})
		if err != nil || !strings.HasSuffix(ti.GetInstance(), "/zones/"+zone+"/instances/"+id+"-vm") || ti.GetNatPolicy() != "NO_NAT" ||
			ti.GetDescription() != "in front of the VM" {
			t.Errorf("target instance = %v, %v", ti, err)
		}
		fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: id + "-fr"})
		if err != nil || !strings.HasSuffix(fr.GetTarget(), "/zones/"+zone+"/targetInstances/"+id+"-ti") || fr.GetPortRange() != "80-80" {
			t.Errorf("forwarding rule = %v, %v; want one to the target instance", fr, err)
		}
	}
	read("one")
	outs := m.tfOutputs()
	if g := tfOutputString(outs, "snapshot_disk"); !strings.HasSuffix(g, "/disks/"+id+"-d") {
		t.Errorf("data google_compute_snapshot source_disk = %q", g)
	}
	if g := tfOutputString(outs, "snapshot_size"); g != "10" {
		t.Errorf("data google_compute_snapshot disk_size_gb = %q; want 10", g)
	}
	if g := tfOutputString(outs, "template_machine"); g != "e2-small" {
		t.Errorf("data google_compute_region_instance_template machine_type = %q", g)
	}
	if g := tfOutputString(outs, "template_image"); !strings.Contains(g, "debian-12") {
		t.Errorf("data google_compute_region_instance_template disk[0].source_image = %q", g)
	}
	m.planClean()

	m.write(module("two"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the snapshot's labels did not change in place:\n%s", lastLines(out, 40))
	}
	read("two")
	m.planClean()

	m.importVerify("google_compute_snapshot.s", "projects/"+p+"/global/snapshots/"+id+"-s",
		"labels", "params", "snapshot_encryption_key.0.raw_key", "snapshot_encryption_key.0.rsa_encrypted_key", "source_disk",
		"source_disk_encryption_key", "source_instant_snapshot", "terraform_labels", "zone")
	m.importVerify("google_compute_region_instance_template.t", "projects/"+p+"/regions/"+region+"/instanceTemplates/"+id+"-t", "labels", "terraform_labels")
	m.importVerify("google_compute_target_instance.ti", "projects/"+p+"/zones/"+zone+"/targetInstances/"+id+"-ti", "instance", "zone")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = snaps.Get(ctx, &computepb.GetSnapshotRequest{Project: p, Snapshot: id + "-s"})
	tfNotFound(t, "the snapshot", err)
	_, err = rtpls.Get(ctx, &computepb.GetRegionInstanceTemplateRequest{Project: p, Region: region, InstanceTemplate: id + "-t"})
	tfNotFound(t, "the regional instance template", err)
	_, err = tis.Get(ctx, &computepb.GetTargetInstanceRequest{Project: p, Zone: zone, TargetInstance: id + "-ti"})
	tfNotFound(t, "the target instance", err)
}

// TestTerraformComputeServiceAttachmentAndEdgeSecurity (#1578): a
// producer's internal passthrough load balancer published by a service
// attachment (google_compute_service_attachment) over a
// PRIVATE_SERVICE_CONNECT subnet, with a consumer's endpoint (a forwarding
// rule whose target is the attachment) in another network, and a network
// edge security service (google_compute_network_edge_security_service)
// with a CLOUD_ARMOR_NETWORK policy. The official client reads each (the
// consumer's connection ACCEPTED); the plan is clean; the attachment's
// description and proxy protocol and the edge service's description and
// policy change in place; each imports; destroy removes them.
// covers: compute.serviceAttachments.insert, compute.serviceAttachments.get, compute.serviceAttachments.patch, compute.serviceAttachments.delete, compute.networkEdgeSecurityServices.insert, compute.networkEdgeSecurityServices.get, compute.networkEdgeSecurityServices.patch, compute.networkEdgeSecurityServices.delete, compute.regionSecurityPolicies.insert, compute.regionSecurityPolicies.delete
func TestTerraformComputeServiceAttachmentAndEdgeSecurity(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	sas, err := computeapi.NewServiceAttachmentsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sas.Close() })
	ness, _ := computeapi.NewNetworkEdgeSecurityServicesRESTClient(ctx, opts...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	id := tfID("tfpsc", 14)
	const region = "us-west2"
	module := func(desc string, proxy bool, policy string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "prod" {
  name                    = "%[1]s-prod"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "prod" {
  name          = "%[1]s-prod"
  region        = %[2]q
  network       = google_compute_network.prod.id
  ip_cidr_range = "10.85.0.0/24"
}
resource "google_compute_subnetwork" "nat" {
  name          = "%[1]s-nat"
  region        = %[2]q
  network       = google_compute_network.prod.id
  purpose       = "PRIVATE_SERVICE_CONNECT"
  ip_cidr_range = "10.86.0.0/24"
}
resource "google_compute_health_check" "hc" {
  name               = "%[1]s-hc"
  check_interval_sec = 1
  timeout_sec        = 1
  tcp_health_check {
    port = "80"
  }
}
resource "google_compute_region_backend_service" "be" {
  name          = "%[1]s-be"
  region        = %[2]q
  health_checks = [google_compute_health_check.hc.id]
}
resource "google_compute_forwarding_rule" "ilb" {
  name                  = "%[1]s-ilb"
  region                = %[2]q
  load_balancing_scheme = "INTERNAL"
  backend_service       = google_compute_region_backend_service.be.id
  all_ports             = true
  network               = google_compute_network.prod.name
  subnetwork            = google_compute_subnetwork.prod.name
}
resource "google_compute_service_attachment" "sa" {
  name                  = "%[1]s-sa"
  region                = %[2]q
  description           = %[3]q
  enable_proxy_protocol = %[4]v
  connection_preference = "ACCEPT_AUTOMATIC"
  nat_subnets           = [google_compute_subnetwork.nat.id]
  target_service        = google_compute_forwarding_rule.ilb.id
}

resource "google_compute_network" "cons" {
  name                    = "%[1]s-cons"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "cons" {
  name          = "%[1]s-cons"
  region        = %[2]q
  network       = google_compute_network.cons.id
  ip_cidr_range = "10.87.0.0/24"
}
resource "google_compute_address" "ep" {
  name         = "%[1]s-ep"
  region       = %[2]q
  subnetwork   = google_compute_subnetwork.cons.id
  address_type = "INTERNAL"
}
resource "google_compute_forwarding_rule" "ep" {
  name                  = "%[1]s-ep"
  region                = %[2]q
  target                = google_compute_service_attachment.sa.id
  load_balancing_scheme = ""
  network               = google_compute_network.cons.id
  ip_address            = google_compute_address.ep.id
}

resource "google_compute_region_security_policy" "a" {
  name   = "%[1]s-pa"
  region = %[2]q
  type   = "CLOUD_ARMOR_NETWORK"
}
resource "google_compute_region_security_policy" "b" {
  name   = "%[1]s-pb"
  region = %[2]q
  type   = "CLOUD_ARMOR_NETWORK"
}
resource "google_compute_network_edge_security_service" "e" {
  name            = "%[1]s-e"
  region          = %[2]q
  description     = %[3]q
  security_policy = google_compute_region_security_policy.%[5]s.self_link
}
`, id, region, desc, proxy, policy)
	}
	m.write(module("made by Terraform", false, "a"))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	read := func(desc string, proxy bool, policy string) {
		t.Helper()
		sa, err := sas.Get(ctx, &computepb.GetServiceAttachmentRequest{Project: p, Region: region, ServiceAttachment: id + "-sa"})
		accepted := false
		for _, c := range sa.GetConnectedEndpoints() {
			accepted = accepted || c.GetStatus() == "ACCEPTED"
		}
		if err != nil || sa.GetDescription() != desc || sa.GetEnableProxyProtocol() != proxy || sa.GetConnectionPreference() != "ACCEPT_AUTOMATIC" ||
			!strings.HasSuffix(sa.GetTargetService(), "/forwardingRules/"+id+"-ilb") || len(sa.GetNatSubnets()) != 1 || !accepted {
			t.Errorf("service attachment = %v, %v; want %q, proxy protocol %v, the consumer ACCEPTED", sa, err, desc, proxy)
		}
		ep, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: id + "-ep"})
		if err != nil || !strings.HasSuffix(ep.GetTarget(), "/serviceAttachments/"+id+"-sa") || ep.GetPscConnectionStatus() != "ACCEPTED" {
			t.Errorf("consumer endpoint = %v, %v; want ACCEPTED", ep, err)
		}
		e, err := ness.Get(ctx, &computepb.GetNetworkEdgeSecurityServiceRequest{Project: p, Region: region, NetworkEdgeSecurityService: id + "-e"})
		if err != nil || e.GetDescription() != desc || !strings.HasSuffix(e.GetSecurityPolicy(), "/securityPolicies/"+id+"-p"+policy) {
			t.Errorf("network edge security service = %v, %v; want %q with policy %s-p%s", e, err, desc, id, policy)
		}
	}
	read("made by Terraform", false, "a")
	m.planClean()

	m.write(module("changed by Terraform", true, "b"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the attachment's and edge service's change was not in place:\n%s", lastLines(out, 40))
	}
	read("changed by Terraform", true, "b")
	m.planClean()

	m.importVerify("google_compute_service_attachment.sa", "projects/"+p+"/regions/"+region+"/serviceAttachments/"+id+"-sa", "region", "show_nat_ips")
	m.importVerify("google_compute_network_edge_security_service.e", "projects/"+p+"/regions/"+region+"/networkEdgeSecurityServices/"+id+"-e", "params", "region")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = sas.Get(ctx, &computepb.GetServiceAttachmentRequest{Project: p, Region: region, ServiceAttachment: id + "-sa"})
	tfNotFound(t, "the service attachment", err)
	_, err = ness.Get(ctx, &computepb.GetNetworkEdgeSecurityServiceRequest{Project: p, Region: region, NetworkEdgeSecurityService: id + "-e"})
	tfNotFound(t, "the network edge security service", err)
}

// TestTerraformComputeSharedVPC (#1578): two projects in the local
// organization made by google_project, one made a Shared VPC host by
// google_compute_shared_vpc_host_project and the other attached to it by
// google_compute_shared_vpc_service_project. The official client reads the
// host's xpnProjectStatus, its service projects and the service project's
// host; the plan is clean; each imports; destroy detaches the service
// project and disables the host before the projects go.
// covers: compute.projects.enableXpnHost, compute.projects.disableXpnHost, compute.projects.enableXpnResource, compute.projects.disableXpnResource, compute.projects.get, compute.projects.getXpnHost, compute.projects.getXpnResources
func TestTerraformComputeSharedVPC(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	projects, err := computeapi.NewProjectsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = projects.Close() })
	m := newTFModule(t)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	host, svc := "tfxh-"+sfx, "tfxs-"+sfx
	m.write(fmt.Sprintf(`
resource "google_project" "host" {
  project_id      = %[1]q
  name            = "Shared VPC host"
  org_id          = %[3]q
  deletion_policy = "DELETE"
}
resource "google_project" "svc" {
  project_id      = %[2]q
  name            = "Shared VPC service"
  org_id          = %[3]q
  deletion_policy = "DELETE"
}
resource "google_compute_shared_vpc_host_project" "host" {
  project = google_project.host.project_id
}
resource "google_compute_shared_vpc_service_project" "svc" {
  host_project    = google_compute_shared_vpc_host_project.host.project
  service_project = google_project.svc.project_id
}
`, host, svc, strings.TrimPrefix(localOrg, "organizations/")))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	hp, err := projects.Get(ctx, &computepb.GetProjectRequest{Project: host})
	if err != nil || hp.GetXpnProjectStatus() != "HOST" {
		t.Errorf("host project's xpnProjectStatus = %q, %v; want HOST", hp.GetXpnProjectStatus(), err)
	}
	var attached []string
	it := projects.GetXpnResources(ctx, &computepb.GetXpnResourcesProjectsRequest{Project: host})
	for {
		r, err := it.Next()
		if err != nil {
			break
		}
		attached = append(attached, r.GetType()+":"+r.GetId())
	}
	if strings.Join(attached, ",") != "PROJECT:"+svc {
		t.Errorf("the host's service projects = %v; want [PROJECT:%s]", attached, svc)
	}
	if got, err := projects.GetXpnHost(ctx, &computepb.GetXpnHostProjectRequest{Project: svc}); err != nil || got.GetName() != host {
		t.Errorf("the service project's host = %v, %v; want %s", got.GetName(), err, host)
	}
	m.planClean()

	m.importVerify("google_compute_shared_vpc_host_project.host", host)
	m.importVerify("google_compute_shared_vpc_service_project.svc", host+"/"+svc)
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if hp, err := projects.Get(ctx, &computepb.GetProjectRequest{Project: host}); err == nil && hp.GetXpnProjectStatus() == "HOST" {
		t.Errorf("the host project is still a Shared VPC host after destroy")
	}
}

// TestTerraformComputeResourceIAM (#1578): the *_iam_member, *_iam_binding
// and *_iam_policy resources and the *_iam_policy data sources of zonal and
// regional disks, instances, snapshots, subnetworks, and global and
// regional network firewall policies, on resources the module makes,
// through the phases of
// runTFIAMPhases; each policy is read back with the official client's
// getIamPolicy. Stored, not enforced, on this instance (ADR-0006).
// covers: compute.disks.getIamPolicy, compute.disks.setIamPolicy, compute.regionDisks.getIamPolicy, compute.regionDisks.setIamPolicy, compute.instances.getIamPolicy, compute.instances.setIamPolicy, compute.snapshots.getIamPolicy, compute.snapshots.setIamPolicy, compute.subnetworks.getIamPolicy, compute.subnetworks.setIamPolicy, compute.networkFirewallPolicies.getIamPolicy, compute.networkFirewallPolicies.setIamPolicy, compute.regionNetworkFirewallPolicies.getIamPolicy, compute.regionNetworkFirewallPolicies.setIamPolicy
func TestTerraformComputeResourceIAM(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	disks, err := computeapi.NewDisksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disks.Close() })
	rdisks, _ := computeapi.NewRegionDisksRESTClient(ctx, opts...)
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	snaps, _ := computeapi.NewSnapshotsRESTClient(ctx, opts...)
	subnets, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	fps, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	rfps, _ := computeapi.NewRegionNetworkFirewallPoliciesRESTClient(ctx, opts...)
	m := newTFModule(t)
	p := m.project
	id := tfID("tfciam", 14)
	const region, zone = "us-central1", "us-central1-a"
	base := fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = "%[1]s-n"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  name          = "%[1]s-s"
  region        = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.88.0.0/24"
}
resource "google_compute_disk" "d" {
  name = "%[1]s-d"
  zone = %[3]q
  size = 10
}
resource "google_compute_region_disk" "rd" {
  name          = "%[1]s-rd"
  region        = %[2]q
  type          = "pd-balanced"
  size          = 10
  replica_zones = ["us-central1-a", "us-central1-b"]
}
resource "google_compute_snapshot" "sn" {
  name        = "%[1]s-sn"
  zone        = %[3]q
  source_disk = google_compute_disk.d.id
}
resource "google_compute_instance" "vm" {
  name         = "%[1]s-vm"
  zone         = %[3]q
  machine_type = "e2-small"
  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
    }
  }
  network_interface {
    subnetwork = google_compute_subnetwork.s.id
  }
}
resource "google_compute_network_firewall_policy" "fp" {
  name = "%[1]s-fp"
}
resource "google_compute_region_network_firewall_policy" "rfp" {
  name   = "%[1]s-rfp"
  region = %[2]q
}
`, id, region, zone)

	bindings := func(pol *computepb.Policy, err error) map[string][]string {
		t.Helper()
		if err != nil {
			t.Fatalf("getIamPolicy: %v", err)
		}
		out := map[string][]string{}
		for _, b := range pol.GetBindings() {
			out[b.GetRole()] = b.GetMembers()
		}
		return out
	}
	q := func(s string) string { return fmt.Sprintf("%q", s) }
	targets := []tfIAMTarget{
		{kind: "google_compute_disk", label: "d", policyData: true,
			ref: map[string]string{"project": q(p), "zone": q(zone), "name": "google_compute_disk.d.name"},
			read: func() map[string][]string {
				return bindings(disks.GetIamPolicy(ctx, &computepb.GetIamPolicyDiskRequest{Project: p, Zone: zone, Resource: id + "-d"}))
			}},
		{kind: "google_compute_region_disk", label: "rd", policyData: true,
			ref: map[string]string{"project": q(p), "region": q(region), "name": "google_compute_region_disk.rd.name"},
			read: func() map[string][]string {
				return bindings(rdisks.GetIamPolicy(ctx, &computepb.GetIamPolicyRegionDiskRequest{Project: p, Region: region, Resource: id + "-rd"}))
			}},
		{kind: "google_compute_instance", label: "vm", policyData: true,
			ref: map[string]string{"project": q(p), "zone": q(zone), "instance_name": "google_compute_instance.vm.name"},
			read: func() map[string][]string {
				return bindings(insts.GetIamPolicy(ctx, &computepb.GetIamPolicyInstanceRequest{Project: p, Zone: zone, Resource: id + "-vm"}))
			}},
		{kind: "google_compute_snapshot", label: "sn", policyData: true,
			ref: map[string]string{"project": q(p), "name": "google_compute_snapshot.sn.name"},
			read: func() map[string][]string {
				return bindings(snaps.GetIamPolicy(ctx, &computepb.GetIamPolicySnapshotRequest{Project: p, Resource: id + "-sn"}))
			}},
		{kind: "google_compute_subnetwork", label: "s", policyData: true,
			ref: map[string]string{"project": q(p), "region": q(region), "subnetwork": "google_compute_subnetwork.s.name"},
			read: func() map[string][]string {
				return bindings(subnets.GetIamPolicy(ctx, &computepb.GetIamPolicySubnetworkRequest{Project: p, Region: region, Resource: id + "-s"}))
			}},
		{kind: "google_compute_network_firewall_policy", label: "fp", policyData: true,
			ref: map[string]string{"project": q(p), "name": "google_compute_network_firewall_policy.fp.name"},
			read: func() map[string][]string {
				return bindings(fps.GetIamPolicy(ctx, &computepb.GetIamPolicyNetworkFirewallPolicyRequest{Project: p, Resource: id + "-fp"}))
			}},
		{kind: "google_compute_region_network_firewall_policy", label: "rfp", policyData: true,
			ref: map[string]string{"project": q(p), "region": q(region), "name": "google_compute_region_network_firewall_policy.rfp.name"},
			read: func() map[string][]string {
				return bindings(rfps.GetIamPolicy(ctx, &computepb.GetIamPolicyRegionNetworkFirewallPolicyRequest{Project: p, Region: region, Resource: id + "-rfp"}))
			}},
	}
	runTFIAMPhases(t, m, base, [2]string{"roles/compute.viewer", "roles/compute.admin"}, targets)

	_, err = disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: zone, Disk: id + "-d"})
	tfNotFound(t, "the disk", err)
	_, err = snaps.Get(ctx, &computepb.GetSnapshotRequest{Project: p, Snapshot: id + "-sn"})
	tfNotFound(t, "the snapshot", err)
}
