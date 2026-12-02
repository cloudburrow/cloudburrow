//go:build compat

package compat

// Private Service Connect interfaces for Database Migration Service
// (#2257 round 6): Compute Engine's network attachments, through the
// official compute/apiv1 client, gcloud `compute network-attachments` and
// Terraform's google_compute_network_attachment; a private connection
// whose pscInterfaceConfig names one, through the official REST client
// (google.golang.org/api/datamigration/v1, whose types carry it; the gRPC
// client's do not), gcloud `database-migration private-connections create
// --network-attachment` and Terraform's
// google_database_migration_service_private_connection.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	dmsrest "google.golang.org/api/datamigration/v1"
	"google.golang.org/protobuf/proto"
)

// dmsNetAttachFixture makes a network of its own with a regular subnet,
// and answers the clients, the network's link and the subnet's.
func dmsNetAttachFixture(t *testing.T, h *Harness, cidr string) (context.Context, *computeapi.NetworkAttachmentsClient, string, string, func(*computeapi.Operation, error) error) {
	t.Helper()
	shardEndpoint(h, envSQLCompute, EnvCompute) // the sql shards' Compute Engine, as SQL_COMPUTE, for gcloud and Terraform too
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	nas, err := computeapi.NewNetworkAttachmentsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	p := h.Project()
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	wait := func(op *computeapi.Operation, err error) error {
		t.Helper()
		if err != nil {
			return err
		}
		return op.Wait(ctx)
	}
	vpc := "dmsna-" + sfx
	if err := wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(vpc), AutoCreateSubnetworks: proto.Bool(false)}})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = wait(nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: p, Network: vpc}))
	})
	netLink := "projects/" + p + "/global/networks/" + vpc
	if err := wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: "us-central1", SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String("att-" + sfx), Network: proto.String(netLink), IpCidrRange: proto.String(cidr)}})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = wait(subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: p, Region: "us-central1", Subnetwork: "att-" + sfx}))
	})
	return ctx, nas, netLink, "projects/" + p + "/regions/us-central1/subnetworks/att-" + sfx, wait
}

// TestDataMigrationPSCInterface (#2257 round 6): a network attachment
// (ACCEPT_MANUAL) made with the official compute client; a private
// connection through it, made with the official REST client, is CREATED,
// and the attachment lists the tenant project's connection, with an
// address of its subnet, and the tenant project in its accepted projects;
// validateOnly names that project and creates nothing; an attachment
// rejecting it fails the create; an attachment in another region, a
// missing one and reserved public IPs are refused; a MySQL source profile
// takes the private connection; the attachment cannot be deleted while
// connected; gcloud's `private-connections create --network-attachment`
// and `describe` do the same; deleting the private connections frees the
// attachment.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreatePrivateConnection, google.cloud.clouddms.v1.DataMigrationService/GetPrivateConnection, google.cloud.clouddms.v1.DataMigrationService/ListPrivateConnections, google.cloud.clouddms.v1.DataMigrationService/DeletePrivateConnection, compute.networkAttachments.insert, compute.networkAttachments.get, compute.networkAttachments.list, compute.networkAttachments.aggregatedList, compute.networkAttachments.patch, compute.networkAttachments.delete
func TestDataMigrationPSCInterface(t *testing.T) {
	h := New(t)
	ctx, nas, netLink, subLink, wait := dmsNetAttachFixture(t, h, "10.61.0.0/28")
	s := dmsREST(t, h)
	p := h.Project()
	const region = "us-central1"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	attName := "dms-" + sfx
	if err := wait(nas.Insert(ctx, &computepb.InsertNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachmentResource: &computepb.NetworkAttachment{
		Name: proto.String(attName), ConnectionPreference: proto.String("ACCEPT_MANUAL"), Subnetworks: []string{subLink},
		ProducerAcceptLists: []string{"partner-project"}}})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = wait(nas.Delete(context.Background(), &computepb.DeleteNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName}))
	})
	att, err := nas.Get(ctx, &computepb.GetNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName})
	if err != nil || !strings.HasSuffix(att.GetNetwork(), netLink) || att.GetConnectionPreference() != "ACCEPT_MANUAL" || len(att.GetConnectionEndpoints()) != 0 {
		t.Fatalf("the attachment: %v %v", att, err)
	}
	listed := false
	for it := nas.List(ctx, &computepb.ListNetworkAttachmentsRequest{Project: p, Region: region}); ; {
		a, err := it.Next()
		if err != nil {
			break
		}
		listed = listed || a.GetName() == attName
	}
	inAgg := false
	for it := nas.AggregatedList(ctx, &computepb.AggregatedListNetworkAttachmentsRequest{Project: p}); ; {
		pair, err := it.Next()
		if err != nil {
			break
		}
		for _, a := range pair.Value.GetNetworkAttachments() {
			inAgg = inAgg || (pair.Key == "regions/"+region && a.GetName() == attName)
		}
	}
	if !listed || !inAgg {
		t.Errorf("the attachment listed %v, in the aggregated list %v", listed, inAgg)
	}
	link := "projects/" + p + "/regions/" + region + "/networkAttachments/" + attName
	parent := "projects/" + p + "/locations/" + region
	pcs := s.Projects.Locations.PrivateConnections
	psc := func(l string) *dmsrest.PrivateConnection {
		return &dmsrest.PrivateConnection{DisplayName: "PSC " + sfx, PscInterfaceConfig: &dmsrest.PscInterfaceConfig{NetworkAttachment: l}}
	}

	// validateOnly names the tenant project and creates nothing.
	op, err := pcs.Create(parent, psc(link)).PrivateConnectionId("psc-" + sfx).ValidateOnly(true).Do()
	if err != nil || !op.Done || op.Error != nil || !strings.Contains(string(op.Metadata), "dms-tp-") {
		t.Fatalf("validateOnly: %+v %v", op, err)
	}
	tenant := ""
	if i := strings.Index(string(op.Metadata), "dms-tp-"); i >= 0 {
		tenant = string(op.Metadata)[i : i+len("dms-tp-")+12]
	}
	if _, err := pcs.Get(parent + "/privateConnections/psc-" + sfx).Do(); dmsRESTCode(err) != 404 {
		t.Fatalf("validateOnly created the private connection: %v", err)
	}
	for _, c := range []struct {
		why  string
		pc   *dmsrest.PrivateConnection
		code int
	}{
		{"another region's attachment", psc("projects/" + p + "/regions/us-east1/networkAttachments/" + attName), 400},
		{"a malformed attachment", psc(attName), 400},
		{"a missing attachment", psc("projects/" + p + "/regions/" + region + "/networkAttachments/missing-" + sfx), 400},
		{"reserved public IPs", &dmsrest.PrivateConnection{ReservedPublicIpConfig: &dmsrest.ReservedPublicIpConfig{NatIpsCount: 1}}, 501},
	} {
		if _, err := pcs.Create(parent, c.pc).PrivateConnectionId("bad-" + sfx).Do(); dmsRESTCode(err) != c.code {
			t.Errorf("%s: %v, want %d", c.why, err, c.code)
		}
	}

	// The private connection connects; the attachment lists it.
	op, err = pcs.Create(parent, psc(link)).PrivateConnectionId("psc-" + sfx).Do()
	dmsRESTOp(t, s, "create the private connection", op, err)
	name := parent + "/privateConnections/psc-" + sfx
	t.Cleanup(func() { _, _ = pcs.Delete(name).Do() })
	got, err := pcs.Get(name).Do()
	if err != nil || got.State != "CREATED" || got.PscInterfaceConfig == nil || got.PscInterfaceConfig.NetworkAttachment != link || got.VpcPeeringConfig != nil {
		t.Fatalf("the private connection: %+v %v", got, err)
	}
	list, err := pcs.List(parent).Do()
	listed = false
	for _, pc := range list.PrivateConnections {
		listed = listed || (pc.Name == name && pc.PscInterfaceConfig != nil)
	}
	if err != nil || !listed {
		t.Errorf("list: %v, listed %v", err, listed)
	}
	att, _ = nas.Get(ctx, &computepb.GetNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName})
	eps := att.GetConnectionEndpoints()
	if len(eps) != 1 || eps[0].GetProjectIdOrNum() != tenant || eps[0].GetStatus() != "ACCEPTED" || !strings.HasPrefix(eps[0].GetIpAddress(), "10.61.0.") ||
		eps[0].GetSubnetworkCidrRange() != "10.61.0.0/28" {
		t.Fatalf("connectionEndpoints = %v (tenant %s)", eps, tenant)
	}
	if acc := att.GetProducerAcceptLists(); len(acc) != 2 || acc[1] != tenant {
		t.Errorf("the tenant project was not accepted: %v", acc)
	}
	if err := wait(nas.Delete(ctx, &computepb.DeleteNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName})); computeCode(err) != 400 {
		t.Errorf("deleting a connected attachment: %v", err)
	}

	// A source profile names it.
	op, err = s.Projects.Locations.ConnectionProfiles.Create(parent, &dmsrest.ConnectionProfile{Role: "SOURCE", Mysql: &dmsrest.MySqlConnectionProfile{
		Host: "10.61.0.10", Port: 3306, Username: "root", Password: "pw", PrivateConnectivity: &dmsrest.PrivateConnectivity{PrivateConnection: name}}}).
		ConnectionProfileId("psc-src-" + sfx).Do()
	dmsRESTOp(t, s, "create the source profile", op, err)
	prof := parent + "/connectionProfiles/psc-src-" + sfx
	if got, err := s.Projects.Locations.ConnectionProfiles.Get(prof).Do(); err != nil || got.Mysql == nil || got.Mysql.PrivateConnectivity == nil ||
		got.Mysql.PrivateConnectivity.PrivateConnection != name {
		t.Errorf("the source profile: %+v %v", got, err)
	}
	if _, err := pcs.Delete(name).Do(); dmsRESTCode(err) != 400 {
		t.Errorf("deleting a used private connection: %v", err)
	}
	op, err = s.Projects.Locations.ConnectionProfiles.Delete(prof).Do()
	dmsRESTOp(t, s, "delete the source profile", op, err)

	// gcloud.
	run, try, _ := dmsGcloud(t, h)
	gid := "gpsc-" + sfx
	run("private-connections", "create", gid, "--display-name", "gcloud PSC", "--network-attachment", link)
	out := run("private-connections", "describe", gid, "--format", "json")
	for _, w := range []string{`"networkAttachment": "` + link + `"`, `"state": "CREATED"`} {
		if !strings.Contains(out, w) {
			t.Errorf("gcloud describe lacks %s:\n%s", w, out)
		}
	}
	if out, err := try("private-connections", "create", "gbad-"+sfx, "--display-name", "bad",
		"--network-attachment", "projects/"+p+"/regions/us-east1/networkAttachments/"+attName); err == nil {
		t.Errorf("gcloud created a private connection on another region's attachment:\n%s", out)
	}
	att, _ = nas.Get(ctx, &computepb.GetNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName})
	if n := len(att.GetConnectionEndpoints()); n != 2 {
		t.Errorf("after gcloud's private connection the attachment has %d connections", n)
	}
	run("private-connections", "delete", gid)

	// Rejecting the tenant project refuses new connections and keeps the
	// existing one.
	if err := wait(nas.Patch(ctx, &computepb.PatchNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName,
		NetworkAttachmentResource: &computepb.NetworkAttachment{Fingerprint: att.Fingerprint, ProducerRejectLists: []string{tenant}}})); err != nil {
		t.Fatal(err)
	}
	if _, err := pcs.Create(parent, psc(link)).PrivateConnectionId("rej-" + sfx).Do(); dmsRESTCode(err) != 400 {
		t.Errorf("a rejected tenant project: %v", err)
	}
	if got, _ := pcs.Get(name).Do(); got == nil || got.State != "CREATED" {
		t.Errorf("the existing private connection after the reject list: %+v", got)
	}
	op, err = pcs.Delete(name).Do()
	dmsRESTOp(t, s, "delete the private connection", op, err)
	att, _ = nas.Get(ctx, &computepb.GetNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName})
	if n := len(att.GetConnectionEndpoints()); n != 0 {
		t.Errorf("after the deletes the attachment has %d connections", n)
	}
	if err := wait(nas.Delete(ctx, &computepb.DeleteNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: attName})); err != nil {
		t.Errorf("deleting the freed attachment: %v", err)
	}
}

// TestDataMigrationNetworkAttachmentsGcloud (#2257 round 6): gcloud `compute
// network-attachments create` (ACCEPT_AUTOMATIC, then ACCEPT_MANUAL with
// accept and reject lists), `describe`, `list` (the aggregated list),
// `update` of the lists and `delete`; an unknown connection preference is
// refused.
// covers: compute.networkAttachments.insert, compute.networkAttachments.get, compute.networkAttachments.aggregatedList, compute.networkAttachments.patch, compute.networkAttachments.delete
func TestDataMigrationNetworkAttachmentsGcloud(t *testing.T) {
	h := New(t)
	_, _, _, subLink, _ := dmsNetAttachFixture(t, h, "10.62.0.0/24")
	g := newGcloudSession(t, h)
	run := func(a ...string) (string, error) {
		args := append([]string{"compute", "network-attachments"}, a...)
		if a[0] != "list" { // list takes --regions, and without it is the aggregated list
			args = append(args, "--region", "us-central1")
		}
		return g.run(nil, append(args, "--project", h.Project(), "--quiet")...)
	}
	must := func(a ...string) string {
		t.Helper()
		out, err := run(a...)
		if err != nil {
			t.Fatalf("gcloud compute network-attachments %s: %v\n%s", strings.Join(a, " "), err, out)
		}
		return out
	}
	sub := subLink[strings.LastIndex(subLink, "/")+1:]
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	auto, manual := "ga-"+sfx, "gm-"+sfx
	must("create", auto, "--connection-preference", "ACCEPT_AUTOMATIC", "--subnets", sub)
	must("create", manual, "--connection-preference", "ACCEPT_MANUAL", "--subnets", sub,
		"--producer-accept-list", "proj-a,proj-b", "--producer-reject-list", "proj-c")
	out := must("describe", manual, "--format", "json")
	for _, w := range []string{`"connectionPreference": "ACCEPT_MANUAL"`, `"proj-b"`, `"proj-c"`, `"kind": "compute#networkAttachment"`} {
		if !strings.Contains(out, w) {
			t.Errorf("describe lacks %s:\n%s", w, out)
		}
	}
	if out := must("list", "--format", "value(name)"); !strings.Contains(out, auto) || !strings.Contains(out, manual) {
		t.Errorf("list:\n%s", out)
	}
	must("update", manual, "--producer-accept-list", "proj-d")
	if out := must("describe", manual, "--format", "value(producerAcceptLists)"); !strings.Contains(out, "proj-d") || strings.Contains(out, "proj-a") {
		t.Errorf("after update: %s", out)
	}
	if out, err := run("create", "gx-"+sfx, "--connection-preference", "ACCEPT_SOMETIMES", "--subnets", sub); err == nil {
		t.Errorf("an unknown preference was accepted:\n%s", out)
	}
	must("delete", auto)
	must("delete", manual)
}

// TestDataMigrationPSCInterfaceTerraform (#2257 round 6): with the official
// hashicorp/google provider through `cloudburrow terraform`, a
// google_compute_network_attachment and a
// google_database_migration_service_private_connection whose
// psc_interface_config names it apply; the official REST client reads the
// private connection back CREATED; the plan is empty, and destroy removes
// both.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreatePrivateConnection, google.cloud.clouddms.v1.DataMigrationService/GetPrivateConnection, google.cloud.clouddms.v1.DataMigrationService/DeletePrivateConnection, compute.networkAttachments.insert, compute.networkAttachments.get, compute.networkAttachments.delete
func TestDataMigrationPSCInterfaceTerraform(t *testing.T) {
	h := New(t)
	_, _, _, subLink, _ := dmsNetAttachFixture(t, h, "10.63.0.0/28")
	s := dmsREST(t, h)
	m := newTFModule(t)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	m.write(fmt.Sprintf(`
resource "google_compute_network_attachment" "dms" {
  project               = %q
  region                = "us-central1"
  name                  = "tf-dms-%s"
  connection_preference = "ACCEPT_MANUAL"
  subnetworks           = [%q]
  producer_accept_lists = ["partner-project"]
  lifecycle {
    ignore_changes = [producer_accept_lists]
  }
}

resource "google_database_migration_service_private_connection" "psc" {
  project               = %q
  location              = "us-central1"
  private_connection_id = "tf-psc-%s"
  display_name          = "Terraform PSC"
  psc_interface_config {
    network_attachment = google_compute_network_attachment.dms.id
  }
}
`, m.project, sfx, subLink, m.project, sfx))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	name := "projects/" + m.project + "/locations/us-central1/privateConnections/tf-psc-" + sfx
	got, err := s.Projects.Locations.PrivateConnections.Get(name).Do()
	if err != nil || got.State != "CREATED" || got.PscInterfaceConfig == nil ||
		!strings.HasSuffix(got.PscInterfaceConfig.NetworkAttachment, "/networkAttachments/tf-dms-"+sfx) {
		t.Fatalf("the private connection: %+v %v", got, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := s.Projects.Locations.PrivateConnections.Get(name).Do(); dmsRESTCode(err) != 404 {
		t.Errorf("after destroy: %v", err)
	}
}
