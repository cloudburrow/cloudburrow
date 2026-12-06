//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	memorystorebeta "cloud.google.com/go/memorystore/apiv1beta"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance, google.cloud.memorystore.v1beta.Memorystore/CreateInstance, google.cloud.memorystore.v1beta.Memorystore/GetInstance, google.cloud.memorystore.v1beta.Memorystore/UpdateInstance
//
// TestValkeyPscIPv6_2513 (#2513): PscAutoConnection.ip_version IPV6
// (memorystore v1.9.0, v1 and v1beta). Network Connectivity documents an
// automated IPv6 endpoint's subnet ("Dual-stack subnets support both IPv4
// and IPv6 endpoints. IPv6-only subnets support IPv6 endpoints." and "If
// the service connection policy doesn't have a compatible subnet, the
// request fails, and no endpoint is created",
// vpc/docs/about-service-connection-policies); Memorystore for Valkey's
// own pages name no IPv6 endpoint (re-read 2026-12-05).
//   - Compute Engine (compute/apiv1): a custom mode network with ULA
//     internal IPv6 and a dual-stack INTERNAL subnetwork in us-central1;
//   - v1 gRPC: an IPV6 instance on it, with a replica; every connection
//     answers IPV6 and an IPv6 address, on which a Valkey client writes
//     through the primary and reads through the reader; the v1beta REST
//     client reads IPV6 too;
//   - v1 gRPC: a CLUSTER mode IPV6 instance, whose discovery connection
//     is IPv6, through which a cluster client writes and reads;
//   - gcloud 593 beta memorystore instances create --endpoints with
//     ipVersion=ipv6 on it: described as IPV6; an endpoints update of
//     that network to IPV4 (v1beta gRPC) is refused, ip_version being
//     immutable;
//   - on the default network (auto mode: no IPv6 subnetwork), IPV6 is
//     refused (v1 REST, v1beta gRPC, gcloud beta) and nothing is made.
func TestValkeyPscIPv6_2513(t *testing.T) {
	h := New(t)
	// Compute Engine as the memorystore shard's MEMORYSTORE_COMPUTE: COMPUTE
	// is exported only where Memorystore is not, so this ran in no shard
	// (main CI 47605371460).
	addr := runShardEndpoint(h, envMemorystoreCompute, EnvCompute) // skips without it
	opts := []option.ClientOption{option.WithEndpoint("http://" + addr), option.WithoutAuthentication()}
	beta, vc, project := valkeyBetaClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	rest := "http://" + stripScheme(endpoint) + "/memorystore"
	v1REST, err := memorystore.NewRESTClient(ctx, option.WithEndpoint(rest), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v1REST.Close() })
	betaREST, err := memorystorebeta.NewRESTClient(ctx, option.WithEndpoint(rest), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = betaREST.Close() })
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e6

	// The consumer network: ULA internal IPv6, a dual-stack subnetwork.
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = subs.Close() })
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	nw := fmt.Sprintf("vk6-%d", sfx)
	dual := "projects/" + project + "/global/networks/" + nw
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(nw), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	t.Cleanup(func() {
		if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: project, Network: nw}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: "us-central1", SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(nw + "-ds"), Network: proto.String(dual), IpCidrRange: proto.String("10.61.0.0/24"),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("INTERNAL")}}))
	t.Cleanup(func() {
		if op, err := subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: project, Region: "us-central1", Subnetwork: nw + "-ds"}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	deleteLater := func(name string) {
		t.Cleanup(func() {
			if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
				_ = waitLRODone(context.Background(), op)
			}
		})
	}

	// v1 gRPC: IPV6, with a replica.
	id := fmt.Sprintf("vk6a-%d", sfx)
	deleteLater(parent + "/instances/" + id)
	op, err := vc.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id,
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: dual,
				IpVersion: memorystorepb.IpVersion_IPV6}}}})
	if err != nil {
		t.Fatalf("v1 CreateInstance, IPV6: %v", err)
	}
	inst, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("v1 CreateInstance's Wait: %v", err)
	}
	if len(inst.GetPscAutoConnections()) != 2 {
		t.Fatalf("PSC auto connections = %v; want the primary's and the reader's", inst.GetPscAutoConnections())
	}
	for _, p := range inst.GetPscAutoConnections() {
		if ip := net.ParseIP(p.GetIpAddress()); p.GetIpVersion() != memorystorepb.IpVersion_IPV6 || ip == nil || ip.To4() != nil || p.GetNetwork() != dual {
			t.Errorf("connection %v: want IPV6, an IPv6 address, network %s", p, dual)
		}
	}
	rc := valkeyPrimary(t, inst)
	if err := rc.Set(ctx, "ipv6", "yes", 0).Err(); err != nil {
		t.Fatalf("SET through the IPv6 primary endpoint %s: %v", valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY), err)
	}
	valkeyEventually(t, ctx, rc, "ipv6", "yes")
	reader := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_READER)})
	defer reader.Close()
	valkeyEventually(t, ctx, reader, "ipv6", "yes")
	if got, err := betaREST.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: parent + "/instances/" + id}); err != nil ||
		len(got.GetPscAutoConnections()) == 0 || got.GetPscAutoConnections()[0].GetIpVersion() != memorystorebetapb.IpVersion_IPV6 {
		t.Errorf("v1beta REST GetInstance = %v, %v; want IPV6", got, err)
	}

	// CLUSTER mode: the discovery connection is IPV6, and a cluster
	// client finds the nodes through it and writes.
	cid := fmt.Sprintf("vk6c-%d", sfx)
	deleteLater(parent + "/instances/" + cid)
	cop, err := vc.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: cid,
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER, ShardCount: 1, ReplicaCount: proto.Int32(0),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: dual,
				IpVersion: memorystorepb.IpVersion_IPV6}}}})
	if err != nil {
		t.Fatalf("v1 CreateInstance, CLUSTER, IPV6: %v", err)
	}
	cinst, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("v1 CreateInstance (CLUSTER)'s Wait: %v", err)
	}
	disc := valkeyEndpoint(t, cinst, memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY)
	if h, _, _ := net.SplitHostPort(disc); net.ParseIP(h) == nil || net.ParseIP(h).To4() != nil {
		t.Errorf("CLUSTER discovery connection %s is not IPv6", disc)
	}
	cc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{disc}})
	defer cc.Close()
	if err := cc.Set(ctx, "ipv6-cluster", "yes", 0).Err(); err != nil {
		t.Fatalf("cluster SET through the IPv6 discovery endpoint %s: %v", disc, err)
	}
	if got, err := cc.Get(ctx, "ipv6-cluster").Result(); err != nil || got != "yes" {
		t.Errorf("cluster GET = %q, %v; want yes", got, err)
	}

	// gcloud beta, ipVersion=ipv6 on the dual-stack network.
	p, loc := "--project="+project, "--location=us-central1"
	eps := func(network, v string) string {
		return `--endpoints=[{"connections":[{"pscAutoConnection":{"projectId":"` + project + `","network":"` + network + `","ipVersion":"` + v + `"}}]}]`
	}
	small := []string{p, loc, "--mode=cluster-disabled", "--shard-count=1", "--replica-count=0", "--node-type=shared-core-nano", "--quiet"}
	gid := fmt.Sprintf("vk6g-%d", sfx)
	gname := parent + "/instances/" + gid
	deleteLater(gname)
	g.must(append([]string{"beta", "memorystore", "instances", "create", gid, eps(dual, "ipv6")}, small...)...)
	got := strings.Fields(g.must("beta", "memorystore", "instances", "describe", gid, p, loc,
		"--format=value(endpoints[0].connections[0].pscAutoConnection.ipVersion,endpoints[0].connections[0].pscAutoConnection.ipAddress)"))
	if len(got) != 2 || got[0] != "IPV6" || net.ParseIP(got[1]) == nil || net.ParseIP(got[1]).To4() != nil {
		t.Errorf("gcloud beta describe = %q; want IPV6 and an IPv6 address", got)
	}
	// Immutable.
	_, err = beta.UpdateInstance(ctx, &memorystorebetapb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"endpoints"}},
		Instance: &memorystorebetapb.Instance{Name: gname,
			Endpoints: []*memorystorebetapb.Instance_InstanceEndpoint{{Connections: []*memorystorebetapb.Instance_ConnectionDetail{{
				Connection: &memorystorebetapb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &memorystorebetapb.PscAutoConnection{
					ProjectId: project, Network: dual, IpVersion: memorystorebetapb.IpVersion_IPV4}}}}}}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("v1beta endpoints update of an IPV6 network to IPV4: %v; want InvalidArgument", err)
	}

	// The default network has no IPv6 subnetwork: refused, nothing made.
	def := "projects/" + project + "/global/networks/default"
	v6 := fmt.Sprintf("vk6n-%d", sfx)
	if _, err := v1REST.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: v6,
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: def,
				IpVersion: memorystorepb.IpVersion_IPV6}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("v1 REST create with IPV6 on the default network: %v; want InvalidArgument", err)
	}
	if _, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: parent, InstanceId: v6,
		Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorebetapb.Instance_SHARED_CORE_NANO,
			PscAutoConnections: []*memorystorebetapb.PscAutoConnection{{ProjectId: project, Network: def,
				IpVersion: memorystorebetapb.IpVersion_IPV6}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("v1beta create with IPV6 on the default network: %v; want InvalidArgument", err)
	}
	out, err := g.run(nil, append([]string{"beta", "memorystore", "instances", "create", v6, eps(def, "ipv6")}, small...)...)
	if err == nil || !strings.Contains(out, "internal IPv6") {
		t.Errorf("gcloud beta create with ipVersion=ipv6 on the default network: %v\n%s\nwant the refusal", err, out)
	}
	if _, err := vc.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: parent + "/instances/" + v6}); status.Code(err) != codes.NotFound {
		t.Errorf("the refused instance: %v; want NotFound", err)
	}
}
