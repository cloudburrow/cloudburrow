//go:build compat

package compat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/redis/apiv1/redispb"
	sn "google.golang.org/api/servicenetworking/v1"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Peered DNS domains from AlloyDB's and Memorystore for Redis's workloads
// (#2507) and Filestore's (#2514), not Cloud SQL's (#2487, which "doesn't
// support DNS peering", vpc/docs/private-services-access, read
// 2026-12-03): once a peered DNS domain names a
// suffix, "the service producer forwards those queries to your VPC network
// to be resolved" (vpc/docs/configure-private-services-access, read
// 2026-12-03). Memorystore for Valkey and Redis Cluster are not producers
// of a private services access connection: "The only networking
// connectivity method that you can use for Memorystore for Valkey is
// Private Service Connect" (memorystore/docs/valkey/networking, read
// 2026-12-03), and Redis Cluster "supports deploying only Private Service
// Connect endpoints" (memorystore/docs/cluster/networking, read
// 2026-12-03), so neither has a peered DNS domain to resolve.

// snPeeredLookupFromPod checks a producer workload's pod (label app=app
// in the instance's namespace, through kubectl with the instance's own
// kubeconfig) against a peered DNS domain of the consumer network
// projects/project/global/networks/network (snPeeredLookup).
func snPeeredLookupFromPod(t *testing.T, addr, project, network, app, prefix, ip string) {
	t.Helper()
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to look up from the workload's pod", envKubeconfig)
	}
	kubectl := func(args ...string) (string, error) {
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	var pod string
	if !dnsEventually(3*time.Minute, func() bool {
		out, err := kubectl("get", "pods", "-l", "app="+app, "--field-selector=status.phase=Running", "-o", "name")
		pod = strings.TrimSpace(strings.Split(out, "\n")[0])
		return err == nil && strings.HasPrefix(pod, "pod/")
	}) {
		t.Fatalf("no running pod with app=%s", app)
	}
	snPeeredLookup(t, addr, project, network, prefix, ip, pod, func(host string) string {
		out, _ := kubectl("exec", pod, "--", "getent", "ahostsv4", strings.TrimSuffix(host, "."))
		return firstIPv4(out)
	})
}

// firstIPv4 is getent ahostsv4's first address, or "".
func firstIPv4(out string) string {
	if f := strings.Fields(out); len(f) > 0 && strings.Count(f[0], ".") == 3 {
		return f[0]
	}
	return ""
}

// snPeeredLookup checks a producer workload (where, whose lookups resolve
// makes) against a peered DNS domain of the consumer network
// projects/project/global/networks/network: a private zone of the network
// under the suffix answers there only while the peered DNS domain exists,
// and a private zone of the network outside it never does. ip is the
// record's address.
func snPeeredLookup(t *testing.T, addr, project, network, prefix, ip, where string, resolve func(host string) string) {
	t.Helper()
	dnsSvc := dnsServiceAt(t, addr)
	sfx := dnsSuffix()
	nw := "projects/" + project + "/global/networks/" + network
	peered := prefix + "corp" + sfx + ".example."
	other := prefix + "other" + sfx + ".example."
	dnsPrivateZone(t, dnsSvc, project, prefix+"-z-"+sfx, peered, ip, []string{nw}, nil)
	dnsPrivateZone(t, dnsSvc, project, prefix+"-o-"+sfx, other, ip, []string{nw}, nil)
	if got := resolve("db." + peered); got != "" {
		t.Fatalf("db.%s from %s before the peered DNS domain: %q; want no answer", peered, where, got)
	}
	c := snClient(t, addr)
	// Service Networking names the network by its project's number.
	parent := snParent + "/projects/" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "/global/networks/" + network
	name := prefix + "-" + sfx
	op, err := c.Services.Projects.Global.Networks.PeeredDnsDomains.Create(parent, &sn.PeeredDnsDomain{Name: name, DnsSuffix: peered}).Do()
	snDNSOp(t, c, "peeredDnsDomains.create", op, err)
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			_, _ = c.Services.Projects.Global.Networks.PeeredDnsDomains.Delete(parent + "/peeredDnsDomains/" + name).Do()
		}
	})
	if !dnsEventually(90*time.Second, func() bool { return resolve("db."+peered) == ip }) {
		t.Fatalf("db.%s from %s: %q; want %s through the consumer network's private zone", peered, where, resolve("db."+peered), ip)
	}
	if got := resolve("db." + other); got != "" {
		t.Errorf("db.%s (the consumer's zone outside the peered suffix) from %s: %q; want no answer", other, where, got)
	}
	op, err = c.Services.Projects.Global.Networks.PeeredDnsDomains.Delete(parent + "/peeredDnsDomains/" + name).Do()
	snDNSOp(t, c, "peeredDnsDomains.delete", op, err)
	deleted = true
	if !dnsEventually(60*time.Second, func() bool { return resolve("db."+peered) == "" }) {
		t.Errorf("db.%s still resolves from %s after the peered DNS domain was deleted", peered, where)
	}
}

// TestServiceNetworkingPeeredDNSDomainFromAlloyDB2507 (#2507), through the
// official alloydb/apiv1, servicenetworking/v1 and dns/v1 clients: an
// AlloyDB primary with a private IP on its cluster's network (the default
// network's private services access range) resolves, inside its server's
// pod, a name under the network's peered DNS domain through the network's
// private zone, and nothing else of the network.
func TestServiceNetworkingPeeredDNSDomainFromAlloyDB2507(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvAlloyDB)
	addr := alloyDBComputeAddr(h)
	if addr == "" {
		t.Skip("no Compute Engine beside AlloyDB: no private services access")
	}
	if strings.TrimSpace(os.Getenv(envKubeconfig)) == "" {
		t.Skipf("%s is required to look up from the instance's pod", envKubeconfig)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	name, _ := alloyDBPrivateCluster(ctx, t, h, "adpd", nil)
	// The primary's server: "alloydb-" and a hash of the instance's name
	// (internal/service/alloydb's serverName), its pod's app label.
	sum := sha256.Sum256([]byte(name + "/instances/primary"))
	snPeeredLookupFromPod(t, addr, h.Project(), "default", "alloydb-"+hex.EncodeToString(sum[:6]), "adpd", "10.74.0.77")
}

// TestServiceNetworkingPeeredDNSDomainFromMemorystore2507 (#2507), through
// the official redis/apiv1, compute, servicenetworking/v1 and dns/v1
// clients: a Memorystore for Redis instance with connect mode
// PRIVATE_SERVICE_ACCESS resolves, inside its server's pod, a name under
// its authorized network's peered DNS domain through the network's
// private zone, and nothing else of the network.
func TestServiceNetworkingPeeredDNSDomainFromMemorystore2507(t *testing.T) {
	h := New(t)
	c, project := memorystoreAdminClient(t, h)
	addr := memorystoreComputeAddr(h)
	if addr == "" {
		t.Skip("no Compute Engine beside Memorystore: no private services access")
	}
	if strings.TrimSpace(os.Getenv(envKubeconfig)) == "" {
		t.Skipf("%s is required to look up from the instance's pod", envKubeconfig)
	}
	ctx := memorystoreWait(t)
	sfx := dnsSuffix()
	network, rng := "mr-pdd-"+sfx, "mr-pdd-r-"+sfx
	computeNetwork(t, addr, project, network, "10.75.0.0/24", rng)
	parent := "projects/" + project + "/locations/us-central1"
	id := "mr-pdd-" + sfx
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	op, err := c.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &redispb.Instance{
		Tier: redispb.Instance_BASIC, MemorySizeGb: 1, AuthorizedNetwork: "projects/" + project + "/global/networks/" + network,
		ConnectMode: redispb.Instance_PRIVATE_SERVICE_ACCESS, ReservedIpRange: rng}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	// Its server: "redis-", the ID and a hash of the name
	// (redisadmin.ServerName), its pod's app label.
	sum := sha256.Sum256([]byte(name))
	snPeeredLookupFromPod(t, addr, project, network, fmt.Sprintf("redis-%s-%s", id, hex.EncodeToString(sum[:4])), "mrpd", "10.75.0.77")
}
