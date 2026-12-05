//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/option"
	sn "google.golang.org/api/servicenetworking/v1"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestGKEPodResolvesServiceNetworkingDNSZone2508 (#2508, gke shard), through the
// official container/apiv1, compute and servicenetworking/v1 clients: a
// producer DNS zone (services.dnsZones.add, "private DNS zones in the
// shared producer host project and matching peering zones in the consumer
// project", services.dnsZones/add, read 2026-12-03) of the network a
// Kubernetes Engine cluster is on resolves from the cluster's pod (through
// its cluster's CoreDNS; a lookup by the probe, through kubectl with the
// cluster's own kubeconfig), as from the network's VMs (#2502): the
// record set added with services.dnsRecordSets.add, its update, and no
// longer its name once removed.
func TestGKEPodResolvesServiceNetworkingDNSZone2508(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h)
	addr := h.Endpoint(EnvCompute)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the probe is loaded into the cluster by kind")
	}
	ctx := context.Background()
	p := h.Project()
	sfx := dnsSuffix()
	// The cluster's network: the default network, connected through a
	// range of its own.
	rng := "ct-pdg-r-" + sfx
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gaddrs.Close() })
	aop, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"), Address: proto.String("10.76.0.0"),
		PrefixLength: proto.Int32(24), Network: proto.String("projects/" + p + "/global/networks/default")}})
	if err == nil {
		err = aop.Wait(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: rng})
	})
	psaConnect(t, addr, p, "default", rng)

	const zone, cluster = "us-central1-c", "dns-2508"
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(),
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		NodePools:  []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if n := c.GetNetworkConfig().GetNetwork(); n != "projects/"+p+"/global/networks/default" {
		t.Fatalf("the cluster's network is %q; want the default network", n)
	}
	kc := gkeKubeconfig(t, c)
	gkeDeployProbe(ctx, t, instance, name, kc)
	lookup := func(host string) string {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "--raw",
			"/api/v1/namespaces/upgrade/services/probe:80/proxy/lookup?name="+url.QueryEscape(strings.TrimSuffix(host, "."))).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		if err := json.Unmarshal(out, &v); err != nil {
			return string(out)
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(v.Addrs, ",")
	}

	// Service Networking names the network by its project's number.
	nw := "projects/" + strconv.FormatInt(resource.ProjectNumber(p), 10) + "/global/networks/default"
	s := snClient(t, addr)
	suffix := "gke" + sfx + ".producer.example."
	dz := "ct-pdg-" + sfx
	sop, err := s.Services.DnsZones.Add(snParent, &sn.AddDnsZoneRequest{ConsumerNetwork: nw, Name: dz, DnsSuffix: suffix}).Do()
	snDNSOp(t, s, "dnsZones.add", sop, err)
	t.Cleanup(func() {
		_, _ = s.Services.DnsZones.Remove(snParent, &sn.RemoveDnsZoneRequest{ConsumerNetwork: nw, Name: dz}).Do()
	})
	rs := &sn.DnsRecordSet{Domain: "db." + suffix, Type: "A", Ttl: "5s", Data: []string{"10.76.8.91"}}
	sop, err = s.Services.DnsRecordSets.Add(snParent, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: dz, DnsRecordSet: rs}).Do()
	snDNSOp(t, s, "dnsRecordSets.add", sop, err)
	if !dnsEventually(90*time.Second, func() bool { return lookup(rs.Domain) == "10.76.8.91" }) {
		t.Fatalf("%s from the cluster's pod: %q; want 10.76.8.91", rs.Domain, lookup(rs.Domain))
	}
	next := &sn.DnsRecordSet{Domain: rs.Domain, Type: "A", Ttl: "5s", Data: []string{"10.76.8.92"}}
	sop, err = s.Services.DnsRecordSets.Update(snParent, &sn.UpdateDnsRecordSetRequest{ConsumerNetwork: nw, Zone: dz,
		ExistingDnsRecordSet: rs, NewDnsRecordSet: next}).Do()
	snDNSOp(t, s, "dnsRecordSets.update", sop, err)
	if !dnsEventually(60*time.Second, func() bool { return lookup(rs.Domain) == "10.76.8.92" }) {
		t.Errorf("%s after dnsRecordSets.update: %q; want 10.76.8.92", rs.Domain, lookup(rs.Domain))
	}
	sop, err = s.Services.DnsRecordSets.Remove(snParent, &sn.RemoveDnsRecordSetRequest{ConsumerNetwork: nw, Zone: dz, DnsRecordSet: next}).Do()
	snDNSOp(t, s, "dnsRecordSets.remove", sop, err)
	if !dnsEventually(60*time.Second, func() bool { return !strings.Contains(lookup(rs.Domain), "10.76.8.9") }) {
		t.Errorf("%s still resolves from the cluster's pod after dnsRecordSets.remove: %q", rs.Domain, lookup(rs.Domain))
	}
}
