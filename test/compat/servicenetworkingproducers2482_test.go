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
	"cloud.google.com/go/filestore/apiv1/filestorepb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/api/option"
	sn "google.golang.org/api/servicenetworking/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// unconnectedRange makes a custom mode network and a VPC_PEERING range
// on it, with no Service Networking connection, through the official
// client; both go when the test ends.
func unconnectedRange(t *testing.T, addr, project, network, rng, start string) {
	t.Helper()
	computeNetwork(t, addr, project, network, "", "")
	ctx := context.Background()
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"), Address: proto.String(start),
		PrefixLength: proto.Int32(24), Network: proto.String("projects/" + project + "/global/networks/" + network)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: project, Address: rng})
	})
}

// TestMemorystorePrivateServiceAccessNeedsTheConnection2482, with the
// official redis/apiv1 client beside Compute Engine: an instance with
// connect mode PRIVATE_SERVICE_ACCESS on a network whose range has no
// Service Networking connection is FAILED_PRECONDITION, with the range
// named or not ("you must establish a private services access connection",
// docs.cloud.google.com/memorystore/docs/redis/networking, read
// 2026-12-03); once `services.connections.create` connects the range the
// same instance is created on it.
func TestMemorystorePrivateServiceAccessNeedsTheConnection2482(t *testing.T) {
	h := New(t)
	c, project := memorystoreAdminClient(t, h)
	addr := memorystoreComputeAddr(h)
	if addr == "" {
		t.Skip("no Compute Engine beside Memorystore: nothing to connect")
	}
	ctx := memorystoreWait(t)
	suffix := time.Now().UnixNano() % 1e6
	network, rng := fmt.Sprintf("mr-psa-%d", suffix), fmt.Sprintf("mr-psa-r-%d", suffix)
	unconnectedRange(t, addr, project, network, rng, "10.233.0.0")
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("mr-psa-%d", suffix)
	in := func(r string) *redispb.Instance {
		return &redispb.Instance{Tier: redispb.Instance_BASIC, MemorySizeGb: 1, AuthorizedNetwork: "projects/" + project + "/global/networks/" + network,
			ConnectMode: redispb.Instance_PRIVATE_SERVICE_ACCESS, ReservedIpRange: r}
	}
	for _, r := range []string{rng, ""} {
		_, err := c.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: in(r)})
		wantRedisCode(t, fmt.Sprintf("PRIVATE_SERVICE_ACCESS with reserved_ip_range %q and no connection", r), err, codes.FailedPrecondition)
	}
	psaConnect(t, addr, project, network, rng)
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	op, err := c.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: in(rng)})
	if err != nil {
		t.Fatalf("CreateInstance once connected: %v", err)
	}
	got, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetConnectMode() != redispb.Instance_PRIVATE_SERVICE_ACCESS || got.GetReservedIpRange() != rng {
		t.Errorf("the connected instance: connect_mode %v, reserved_ip_range %q", got.GetConnectMode(), got.GetReservedIpRange())
	}
}

// TestFilestorePrivateServiceAccessNeedsTheConnection2482, with the
// official filestore/apiv1 client beside Compute Engine: an instance with
// connect mode PRIVATE_SERVICE_ACCESS on a network whose range has no
// Service Networking connection is FAILED_PRECONDITION, and a named range
// INVALID_ARGUMENT (Filestore's private services access "requires a
// private services access connection",
// docs.cloud.google.com/filestore/docs/creating-instances, read
// 2026-12-03); once the range is connected the instance is created with
// its address in the range.
func TestFilestorePrivateServiceAccessNeedsTheConnection2482(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute)
	g, _ := filestoreClients(t, h)
	project := h.Project()
	ctx := fsCtx(t)
	suffix := time.Now().UnixNano() % 1e6
	network, rng := fmt.Sprintf("fs-psa-%d", suffix), fmt.Sprintf("fs-psa-r-%d", suffix)
	unconnectedRange(t, addr, project, network, rng, "10.234.0.0")
	zone := "projects/" + project + "/locations/us-central1-a"
	id := fmt.Sprintf("fs-psa-%d", suffix)
	in := func(r string) *filestorepb.Instance {
		return &filestorepb.Instance{Tier: filestorepb.Instance_BASIC_HDD, FileShares: fsShare("vol1", 1024),
			Networks: []*filestorepb.NetworkConfig{{Network: network, Modes: []filestorepb.NetworkConfig_AddressMode{filestorepb.NetworkConfig_MODE_IPV4},
				ConnectMode: filestorepb.NetworkConfig_PRIVATE_SERVICE_ACCESS, ReservedIpRange: r}}}
	}
	_, err := g.CreateInstance(ctx, &filestorepb.CreateInstanceRequest{Parent: zone, InstanceId: id, Instance: in("")})
	wantPrivateCACode(t, "PRIVATE_SERVICE_ACCESS and no connection", err, codes.FailedPrecondition)
	_, err = g.CreateInstance(ctx, &filestorepb.CreateInstanceRequest{Parent: zone, InstanceId: id, Instance: in(rng)})
	wantPrivateCACode(t, "PRIVATE_SERVICE_ACCESS with an unconnected range", err, codes.InvalidArgument)
	psaConnect(t, addr, project, network, rng)
	got := fsInstance(t, g, zone, id, in(rng))
	ips := got.GetNetworks()[0].GetIpAddresses()
	if got.GetNetworks()[0].GetConnectMode() != filestorepb.NetworkConfig_PRIVATE_SERVICE_ACCESS || len(ips) != 1 || !strings.HasPrefix(ips[0], "10.234.0.") {
		t.Errorf("the connected instance's network: %v", got.GetNetworks()[0])
	}
}

// TestServiceNetworkingConsumerConfig2482, through Google's discovery
// client (google.golang.org/api/servicenetworking/v1):
// services.projects.global.networks.get answers 404 before the connection
// and then the ConsumerConfig (the reserved range with its address and
// prefix length, the consumer peering active, the producer network);
// updateConsumerConfig sets the custom routes flags, which networks.get
// and the peering in Compute Engine read back; enableVpcServiceControls
// and disableVpcServiceControls switch what getVpcServiceControls reads.
func TestServiceNetworkingConsumerConfig2482(t *testing.T) {
	h := New(t)
	addr := sqlComputeEndpoint(h)
	if addr == "" {
		t.Skip("Compute Engine is not served")
	}
	h.requireLocal(addr)
	project := h.Project()
	suffix := time.Now().UnixNano() % 1e6
	network, rng := fmt.Sprintf("sn-cfg-%d", suffix), fmt.Sprintf("sn-cfg-r-%d", suffix)
	unconnectedRange(t, addr, project, network, rng, "10.235.0.0")
	c := snClient(t, addr)
	wait := snWait(t, c)
	name := snParent + "/projects/" + project + "/global/networks/" + network
	if _, err := c.Services.Projects.Global.Networks.Get(name).Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("networks.get before the connection = %v, want 404", err)
	}
	psaConnect(t, addr, project, network, rng)
	cfg, err := c.Services.Projects.Global.Networks.Get(name).IncludeUsedIpRanges(true).Do()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ConsumerPeeringActive || len(cfg.ReservedRanges) != 1 || cfg.ReservedRanges[0].Name != rng || cfg.ReservedRanges[0].Address != "10.235.0.0" ||
		cfg.ReservedRanges[0].IpPrefixLength != 24 || cfg.ProducerNetwork == "" || len(cfg.UsedIpRanges) != 0 || cfg.ConsumerExportCustomRoutes {
		t.Errorf("networks.get = %+v", cfg)
	}
	op := wait(c.Services.Projects.Global.Networks.UpdateConsumerConfig(name, &sn.UpdateConsumerConfigRequest{ConsumerConfig: &sn.ConsumerConfig{
		ConsumerExportCustomRoutes: true, ConsumerImportCustomRoutes: true}}).Do())
	if op.Error != nil {
		t.Fatalf("updateConsumerConfig: %+v", op.Error)
	}
	if cfg, err = c.Services.Projects.Global.Networks.Get(name).Do(); err != nil || !cfg.ConsumerExportCustomRoutes || !cfg.ConsumerImportCustomRoutes {
		t.Errorf("networks.get after updateConsumerConfig = %+v, %v", cfg, err)
	}
	nets, err := computeapi.NewNetworksRESTClient(context.Background(), option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	n, err := nets.Get(context.Background(), &computepb.GetNetworkRequest{Project: project, Network: network})
	if err != nil {
		t.Fatal(err)
	}
	routes := false
	for _, p := range n.GetPeerings() {
		if p.GetName() == "servicenetworking-googleapis-com" {
			routes = p.GetExportCustomRoutes() && p.GetImportCustomRoutes()
		}
	}
	if !routes {
		t.Errorf("Compute Engine's servicenetworking-googleapis-com peering does not export and import custom routes: %v", n.GetPeerings())
	}
	consumer := "projects/" + project + "/global/networks/" + network
	for _, on := range []bool{true, false} {
		if on {
			wait(c.Services.EnableVpcServiceControls(snParent, &sn.EnableVpcServiceControlsRequest{ConsumerNetwork: consumer}).Do())
		} else {
			wait(c.Services.DisableVpcServiceControls(snParent, &sn.DisableVpcServiceControlsRequest{ConsumerNetwork: consumer}).Do())
		}
		got, err := c.Services.Projects.Global.Networks.GetVpcServiceControls(name).Do()
		if err != nil || got.Enabled != on {
			t.Errorf("getVpcServiceControls after enabled=%v: %+v, %v", on, got, err)
		}
	}
}
