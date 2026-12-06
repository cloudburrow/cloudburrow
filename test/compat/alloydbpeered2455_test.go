//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	betapb "cloud.google.com/go/alloydb/apiv1beta/alloydbpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// AlloyDB needs private services access on a cluster's VPC network (#2455):
// Google refuses a cluster on a network with no VPC peering to Service
// Networking, NETWORK_NOT_PEERED (alloydb/docs/troubleshoot/
// troubleshoot-network-configuration-errors, read 2026-12-03), so a test
// sets it up first, as Google's own setup does (configure-connectivity):
// a global INTERNAL address of purpose VPC_PEERING on the network. Its
// instances then have an ip_address of that range, reached only from the
// network, so a test that connects from the host enables public IP, as
// an application outside the VPC must on Google.

// alloyDBPSAName is the name of the range alloyDBPeered allocates.
const alloyDBPSAName = "alloydb-psa"

// alloyDBComputeAddr is Compute Engine's address beside AlloyDB, "" when
// the shard serves none: the shards with AlloyDB export it as SQL_COMPUTE
// (the sql shards) or COMPUTE (dataflow). Without Compute Engine the
// instance has no networks to check, and accepts any.
func alloyDBComputeAddr(h *Harness) string {
	for _, v := range []string{envSQLCompute, EnvCompute} {
		if a := strings.TrimSpace(os.Getenv(v)); a != "" {
			h.requireLocal(a)
			return a
		}
	}
	return ""
}

// alloyDBPeered allocates a /20 private services access range on project's
// default network through the official Compute Engine client, unless it
// is there already (a second call, or a subtest's), and returns it; nil
// where Compute Engine is not served. It is deleted when the test ends,
// after the clusters made since (cleanups run last first).
func alloyDBPeered(t *testing.T, h *Harness, project string) *net.IPNet {
	t.Helper()
	addr := alloyDBComputeAddr(h)
	if addr == "" {
		return nil
	}
	ctx := context.Background()
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gaddrs.Close() })
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
		Name: proto.String(alloyDBPSAName), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(20), Network: proto.String("global/networks/default")}})
	switch {
	case err == nil:
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: project, Address: alloyDBPSAName})
		})
	case computeCode(err) != 409:
		t.Fatalf("allocating the private services access range %s on %s's default network: %v", alloyDBPSAName, project, err)
	}
	// A range is peered only once Service Networking connects it, as
	// `gcloud services vpc-peerings connect` does (#2476).
	psaConnect(t, addr, project, "default", alloyDBPSAName)
	r, err := gaddrs.Get(ctx, &computepb.GetGlobalAddressRequest{Project: project, Address: alloyDBPSAName})
	if err != nil {
		t.Fatal(err)
	}
	_, n, err := net.ParseCIDR(fmt.Sprintf("%s/%d", r.GetAddress(), r.GetPrefixLength()))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// alloyDBPublic is in with public IP enabled (and returns it): an instance
// on a peered network is otherwise reached only from the network, not from
// the host the test runs on. The host's loopback range is its authorized
// external network, since a direct connection to a public IP comes only
// from one (#2548); the connectors need none.
func alloyDBPublic(in *alloydbpb.Instance) *alloydbpb.Instance {
	if in.NetworkConfig == nil {
		in.NetworkConfig = &alloydbpb.Instance_InstanceNetworkConfig{}
	}
	in.NetworkConfig.EnablePublicIp = true
	if len(in.NetworkConfig.AuthorizedExternalNetworks) == 0 {
		in.NetworkConfig.AuthorizedExternalNetworks = []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{{CidrRange: alloyDBHostNetwork}}
	}
	return in
}

// alloyDBHostNetwork is the range the host's direct connections to an
// instance's public IP come from.
const alloyDBHostNetwork = "127.0.0.0/8"

// alloyDBPublicBeta is alloyDBPublic for the v1beta client.
func alloyDBPublicBeta(in *betapb.Instance) *betapb.Instance {
	if in.NetworkConfig == nil {
		in.NetworkConfig = &betapb.Instance_InstanceNetworkConfig{}
	}
	in.NetworkConfig.EnablePublicIp = true
	if len(in.NetworkConfig.AuthorizedExternalNetworks) == 0 {
		in.NetworkConfig.AuthorizedExternalNetworks = []*betapb.Instance_InstanceNetworkConfig_AuthorizedNetwork{{CidrRange: alloyDBHostNetwork}}
	}
	return in
}
