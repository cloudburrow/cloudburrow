//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
)

// TestServiceNetworkingPeeredDNSDomainFromFilestore2514 (#2514), through
// the official filestore/apiv1, compute, servicenetworking/v1 and dns/v1
// clients: a Filestore instance with connect mode PRIVATE_SERVICE_ACCESS is
// a producer workload of its network's private services access
// connection. Filestore is among the supported services, which "support
// DNS peering, with the exception of Cloud SQL"
// (vpc/docs/configure-private-services-access, read 2026-12-03), and once a
// peered DNS domain names a suffix "the service producer forwards those
// queries to your VPC network to be resolved" (the same page). So a lookup
// inside the instance's NFS server (getent, docker exec on the instance's
// own container, found by its share under /export/fs) resolves a record
// of the consumer network's private zone under the suffix only while the
// peered DNS domain exists, and a private zone of the network outside the
// suffix never.
func TestServiceNetworkingPeeredDNSDomainFromFilestore2514(t *testing.T) {
	h := New(t)
	g, _ := filestoreClients(t, h)
	addr := h.Endpoint(EnvCompute)
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if cluster == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is required to find the instance's NFS server")
	}
	instance := strings.TrimPrefix(cluster, "cloudburrow-")
	project := h.Project()
	suffix := time.Now().UnixNano() % 1e6
	network, rng := fmt.Sprintf("fs-pdd-%d", suffix), fmt.Sprintf("fs-pdd-r-%d", suffix)
	unconnectedRange(t, addr, project, network, rng, "10.237.0.0")
	psaConnect(t, addr, project, network, rng)
	zone := "projects/" + project + "/locations/us-central1-a"
	id, share := fmt.Sprintf("fs-pdd-%d", suffix), fmt.Sprintf("pdd%d", suffix)
	got := fsInstance(t, g, zone, id, &filestorepb.Instance{Tier: filestorepb.Instance_BASIC_HDD, FileShares: fsShare(share, 1024),
		Networks: []*filestorepb.NetworkConfig{{Network: network, Modes: []filestorepb.NetworkConfig_AddressMode{filestorepb.NetworkConfig_MODE_IPV4},
			ConnectMode: filestorepb.NetworkConfig_PRIVATE_SERVICE_ACCESS, ReservedIpRange: rng}}})
	t.Cleanup(func() {
		if op, err := g.DeleteInstance(context.Background(), &filestorepb.DeleteInstanceRequest{Name: got.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	// The instance's server: the container of this CloudBurrow instance
	// that holds the share.
	server := ""
	out, err := exec.CommandContext(ctx, "docker", "ps", "--filter", "label=io.cloudburrow.filestore="+instance, "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	for _, n := range strings.Fields(string(out)) {
		if strings.HasSuffix(n, "-deleted") {
			continue
		}
		if exec.CommandContext(ctx, "docker", "exec", n, "test", "-d", "/export/fs/"+share).Run() == nil {
			server = n
			break
		}
	}
	if server == "" {
		t.Fatalf("no NFS server container of instance %s holds /export/fs/%s", instance, share)
	}
	snPeeredLookup(t, addr, project, network, "fspd", "10.237.0.77", server, func(host string) string {
		out, _ := exec.CommandContext(ctx, "docker", "exec", server, "getent", "ahostsv4", strings.TrimSuffix(host, ".")).CombinedOutput()
		return firstIPv4(string(out))
	})
}
