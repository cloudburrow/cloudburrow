//go:build compat

package compat

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/option"
	sn "google.golang.org/api/servicenetworking/v1"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// The Service Networking API (#2476), served on the Compute Engine port,
// through Google's discovery client (google.golang.org/api/servicenetworking/v1)
// and Terraform's google_service_networking_connection. gcloud services
// vpc-peerings is not tested: gcloud 593.0.0 has no
// api_endpoint_overrides/servicenetworking (unserved.GcloudUnoverridable),
// so no configuration points it at this instance.

const snParent = "services/servicenetworking.googleapis.com"

// snClient is the Service Networking client at addr (Compute Engine's).
func snClient(t *testing.T, addr string) *sn.APIService {
	t.Helper()
	if addr == "" {
		t.Fatal("no Compute Engine endpoint for Service Networking")
	}
	c, err := sn.NewService(context.Background(), option.WithEndpoint("http://"+addr+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// snWait polls an operation to done, failing the test on a call error.
func snWait(t *testing.T, c *sn.APIService) func(*sn.Operation, error) *sn.Operation {
	return func(op *sn.Operation, err error) *sn.Operation {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		for !op.Done {
			if op, err = c.Operations.Get(op.Name).Do(); err != nil {
				t.Fatal(err)
			}
		}
		return op
	}
}

// psaMu serialises the read-modify-write of a network's connection
// between this process's tests.
var psaMu sync.Mutex

// psaConnect adds the allocated range rng to the Service Networking
// connection of project's network, creating the connection if there is
// none, as `gcloud services vpc-peerings connect` (or update --force) does;
// the range leaves the connection when the test ends (the connection
// goes with its last range). On Google a range with no connection is not
// peered (#2476), so Cloud SQL's private IP and AlloyDB need this after
// allocating the range.
func psaConnect(t *testing.T, addr, project, network, rng string) {
	t.Helper()
	c := snClient(t, addr)
	nw := "projects/" + project + "/global/networks/" + network
	set := func(add, remove string) error {
		psaMu.Lock()
		defer psaMu.Unlock()
		l, err := c.Services.Connections.List(snParent).Network(nw).Do()
		if err != nil {
			return err
		}
		var op *sn.Operation
		if len(l.Connections) == 0 {
			if add == "" {
				return nil
			}
			op, err = c.Services.Connections.Create(snParent, &sn.Connection{Network: nw, ReservedPeeringRanges: []string{add}}).Do()
		} else {
			var ranges []string
			for _, r := range l.Connections[0].ReservedPeeringRanges {
				if r != remove && r != add {
					ranges = append(ranges, r)
				}
			}
			if add != "" {
				ranges = append(ranges, add)
			}
			if len(ranges) == 0 {
				op, err = c.Services.Connections.DeleteConnection(snParent+"/connections/servicenetworking-googleapis-com",
					&sn.DeleteConnectionRequest{ConsumerNetwork: nw}).Do()
			} else {
				op, err = c.Services.Connections.Patch(snParent+"/connections/-", &sn.Connection{Network: nw, ReservedPeeringRanges: ranges}).
					UpdateMask("reservedPeeringRanges").Force(true).Do()
			}
		}
		if err != nil {
			return err
		}
		for !op.Done {
			if op, err = c.Operations.Get(op.Name).Do(); err != nil {
				return err
			}
		}
		if op.Error != nil {
			return fmt.Errorf("%d: %s", op.Error.Code, op.Error.Message)
		}
		return nil
	}
	if err := set(rng, ""); err != nil {
		t.Fatalf("connecting %s on %s to Service Networking: %v", rng, nw, err)
	}
	t.Cleanup(func() { _ = set("", rng) })
}

// TestServiceNetworkingConnections2476 drives services.connections
// create, list, patch and deleteConnection, searchRange, peered DNS
// domains and operations.get through Google's client, and checks the
// connection is the network's servicenetworking-googleapis-com peering in
// Compute Engine.
func TestServiceNetworkingConnections2476(t *testing.T) {
	h := New(t)
	addr := sqlComputeEndpoint(h)
	if addr == "" {
		t.Skip("Compute Engine is not served")
	}
	h.requireLocal(addr)
	project := h.Project()
	opts := []option.ClientOption{option.WithEndpoint("http://" + addr), option.WithoutAuthentication()}
	ctx := context.Background()
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gaddrs.Close() })
	nw := tfID("sn-", 20)
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(nw), AutoCreateSubnetworks: proto.Bool(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: project, Network: nw})
	})
	for i, r := range []string{nw + "-a", nw + "-b"} {
		op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
			Name: proto.String(r), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
			Address: proto.String(fmt.Sprintf("10.%d.0.0", 150+i)), PrefixLength: proto.Int32(20), Network: proto.String("global/networks/" + nw)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		r := r
		t.Cleanup(func() {
			_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: project, Address: r})
		})
	}
	c := snClient(t, addr)
	network := "projects/" + project + "/global/networks/" + nw
	got := snWait(t, c)(c.Services.Connections.Create(snParent, &sn.Connection{Network: network, ReservedPeeringRanges: []string{nw + "-a"}}).Do())
	if got.Error != nil {
		t.Fatalf("connections.create: %+v", got.Error)
	}
	l, err := c.Services.Connections.List(snParent).Network(network).Do()
	if err != nil || len(l.Connections) != 1 {
		t.Fatalf("connections.list = %+v, %v", l, err)
	}
	conn := l.Connections[0]
	if conn.Peering != "servicenetworking-googleapis-com" || conn.Service != snParent || !strings.HasSuffix(conn.Network, "/global/networks/"+nw) ||
		strings.Join(conn.ReservedPeeringRanges, ",") != nw+"-a" {
		t.Errorf("connection = %+v", conn)
	}
	// The connection is the network's VPC peering in Compute Engine.
	n, err := nets.Get(ctx, &computepb.GetNetworkRequest{Project: project, Network: nw})
	if err != nil {
		t.Fatal(err)
	}
	if ps := n.GetPeerings(); len(ps) != 1 || ps[0].GetName() != "servicenetworking-googleapis-com" || ps[0].GetState() != "ACTIVE" {
		t.Errorf("peerings = %v", ps)
	}
	// Create again with other ranges: Google's refusal.
	got = snWait(t, c)(c.Services.Connections.Create(snParent, &sn.Connection{Network: conn.Network, ReservedPeeringRanges: []string{nw + "-a", nw + "-b"}}).Do())
	if got.Error == nil || got.Error.Message != "Cannot modify allocated ranges in CreateConnection. Please use UpdateConnection." {
		t.Errorf("create over a connection: %+v", got.Error)
	}
	got = snWait(t, c)(c.Services.Connections.Patch(snParent+"/connections/-", &sn.Connection{Network: conn.Network,
		ReservedPeeringRanges: []string{nw + "-a", nw + "-b"}}).UpdateMask("reservedPeeringRanges").Force(true).Do())
	if got.Error != nil {
		t.Fatalf("connections.patch: %+v", got.Error)
	}
	if l, err := c.Services.Connections.List(snParent).Network(conn.Network).Do(); err != nil || len(l.Connections) != 1 ||
		!slices.Equal(l.Connections[0].ReservedPeeringRanges, []string{nw + "-a", nw + "-b"}) {
		t.Errorf("after patch = %+v, %v", l, err)
	}
	got = snWait(t, c)(c.Services.SearchRange(snParent, &sn.SearchRangeRequest{Network: conn.Network, IpPrefixLength: 24}).Do())
	if got.Error != nil || !strings.Contains(string(got.Response), `"ipCidrRange":"10.150.0.0/24"`) {
		t.Errorf("searchRange = %s, %+v", got.Response, got.Error)
	}
	dparent := snParent + "/" + conn.Network
	snWait(t, c)(c.Services.Projects.Global.Networks.PeeredDnsDomains.Create(dparent, &sn.PeeredDnsDomain{Name: "corp", DnsSuffix: "corp.example."}).Do())
	if dl, err := c.Services.Projects.Global.Networks.PeeredDnsDomains.List(dparent).Do(); err != nil || len(dl.PeeredDnsDomains) != 1 {
		t.Errorf("peeredDnsDomains.list = %+v, %v", dl, err)
	}
	snWait(t, c)(c.Services.Projects.Global.Networks.PeeredDnsDomains.Delete(dparent + "/peeredDnsDomains/corp").Do())
	got = snWait(t, c)(c.Services.Connections.DeleteConnection(snParent+"/connections/servicenetworking-googleapis-com",
		&sn.DeleteConnectionRequest{ConsumerNetwork: conn.Network}).Do())
	if got.Error != nil {
		t.Fatalf("deleteConnection: %+v", got.Error)
	}
	if n, err := nets.Get(ctx, &computepb.GetNetworkRequest{Project: project, Network: nw}); err != nil || len(n.GetPeerings()) != 0 {
		t.Errorf("peerings after deleteConnection = %v, %v", n.GetPeerings(), err)
	}
}

// TestTerraformServiceNetworkingConnection2476: Terraform's
// google_service_networking_connection on an allocated range applies,
// reads back (by project number), plans clean, takes a second range in
// place, and destroys (deleteConnection).
func TestTerraformServiceNetworkingConnection2476(t *testing.T) {
	h := New(t)
	addr := sqlComputeEndpoint(h)
	if addr == "" {
		t.Skip("Compute Engine is not served")
	}
	h.requireLocal(addr)
	m := newTFModule(t)
	nw := tfID("tf-sn-", 24)
	module := func(both bool) string {
		ranges := "[google_compute_global_address.a.name]"
		if both {
			ranges = "[google_compute_global_address.a.name, google_compute_global_address.b.name]"
		}
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = %[1]q
  auto_create_subnetworks = false
}

resource "google_compute_global_address" "a" {
  name          = "%[1]s-a"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  address       = "10.160.0.0"
  prefix_length = 20
  network       = google_compute_network.n.id
}

resource "google_compute_global_address" "b" {
  name          = "%[1]s-b"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  address       = "10.161.0.0"
  prefix_length = 20
  network       = google_compute_network.n.id
}

resource "google_service_networking_connection" "c" {
  network                 = google_compute_network.n.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = %[2]s
}
`, nw, ranges)
	}
	m.write(module(false))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	c := snClient(t, addr)
	network := "projects/" + m.project + "/global/networks/" + nw
	read := func() []string {
		t.Helper()
		l, err := c.Services.Connections.List(snParent).Network(network).Do()
		if err != nil || len(l.Connections) != 1 {
			t.Fatalf("connections.list = %+v, %v", l, err)
		}
		return l.Connections[0].ReservedPeeringRanges
	}
	if r := read(); strings.Join(r, ",") != nw+"-a" {
		t.Errorf("after apply the ranges are %v", r)
	}
	m.planClean()
	m.write(module(true))
	m.apply()
	if r := read(); strings.Join(r, ",") != nw+"-a,"+nw+"-b" {
		t.Errorf("after the update the ranges are %v", r)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if l, err := c.Services.Connections.List(snParent).Network(network).Do(); err == nil && len(l.Connections) != 0 {
		t.Errorf("connections after destroy = %+v", l.Connections)
	}
}

// TestRangeWithoutConnectionIsNotPeered2476: on Google a VPC_PEERING range
// with no Service Networking connection is not private services access.
// Cloud SQL's instances.insert on the network and AlloyDB's CreateCluster
// are refused with NETWORK_NOT_PEERED until the connection is made; with
// it, AlloyDB creates the cluster.
func TestRangeWithoutConnectionIsNotPeered2476(t *testing.T) {
	h := New(t)
	addr := sqlComputeEndpoint(h)
	if addr == "" {
		t.Skip("Compute Engine is not served")
	}
	h.requireLocal(addr)
	adb := alloyDBClients(t, h)["grpc"]
	svc := sqlAdminService(t, h)
	project := h.Project()
	ctx := context.Background()
	opts := []option.ClientOption{option.WithEndpoint("http://" + addr), option.WithoutAuthentication()}
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gaddrs.Close() })
	nw := tfID("nc-", 20)
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(nw), AutoCreateSubnetworks: proto.Bool(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: project, Network: nw})
	})
	rng := nw + "-psa"
	op, err = gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		Address: proto.String("10.170.0.0"), PrefixLength: proto.Int32(20), Network: proto.String("global/networks/" + nw)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: project, Address: rng})
	})
	network := "projects/" + project + "/global/networks/" + nw

	_, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "nc-refused", DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
			IpConfiguration: &sqladmin.IpConfiguration{PrivateNetwork: network}}}).Do()
	if err == nil || !strings.Contains(err.Error(), "NETWORK_NOT_PEERED") {
		t.Errorf("Cloud SQL on a range with no connection = %v, want NETWORK_NOT_PEERED", err)
	}
	cluster := func() (*alloydbpb.Cluster, error) {
		cop, err := adb.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: "projects/" + project + "/locations/us-central1", ClusterId: nw,
			Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
				InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "Root-pass1"}}})
		if err != nil {
			return nil, err
		}
		return cop.Wait(ctx)
	}
	if _, err := cluster(); alloyDBCode(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "NETWORK_NOT_PEERED") {
		t.Errorf("AlloyDB on a range with no connection = %v, want FAILED_PRECONDITION NETWORK_NOT_PEERED", err)
	}
	psaConnect(t, addr, project, nw, rng)
	c, err := cluster()
	if err != nil {
		t.Fatalf("AlloyDB on a connected range: %v", err)
	}
	t.Cleanup(func() {
		if dop, err := adb.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: c.GetName(), Force: true}); err == nil {
			_ = dop.Wait(context.Background())
		}
	})
	if c.GetNetworkConfig().GetNetwork() != network {
		t.Errorf("cluster network = %q", c.GetNetworkConfig().GetNetwork())
	}
}
