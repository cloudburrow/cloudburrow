package networkconnectivity

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
)

// v6Compute is fakeCompute whose subnet s1 gives IPv4 endpoints only.
type v6Compute struct {
	*fakeCompute
	asked []string
}

func (f *v6Compute) CreateAutoEndpoint(e Endpoint) (EndpointResult, error) {
	f.asked = append(f.asked, e.IPVersion)
	if e.IPVersion == "IPV6" {
		return EndpointResult{}, ErrNoCompatibleSubnet
	}
	return f.fakeCompute.CreateAutoEndpoint(e)
}

// TestMemorystoreConsumersIPVersion (#2543): Memorystore for Valkey's
// consumers, of service class gcp-memorystore, are made with their
// ip_version, which the map's consumer configuration, the connection and
// the policy's connection answer; an IPv6 one whose policy has no
// compatible subnetwork fails, NO_COMPATIBLE_SUBNETWORK, and makes no
// endpoint; PolicySubnetworks answers the policy's subnetworks.
func TestMemorystoreConsumersIPVersion(t *testing.T) {
	ctx := context.Background()
	fc := &v6Compute{fakeCompute: &fakeCompute{made: map[string]string{}, free: 4}}
	s, err := NewServer(Options{State: filepath.Join(t.TempDir(), "nc.json"), Compute: func() Compute { return fc }})
	if err != nil {
		t.Fatal(err)
	}
	net := "projects/p/global/networks/net1"
	if _, ok := s.PolicySubnetworks(net, "us-central1", MemorystoreServiceClass); ok {
		t.Fatal("PolicySubnetworks before the policy")
	}
	pol := policy(nil)
	pol.ServiceClass = MemorystoreServiceClass
	if _, err := s.CreateServiceConnectionPolicy(ctx, &ncpb.CreateServiceConnectionPolicyRequest{Parent: parentP, ServiceConnectionPolicyId: "ms",
		ServiceConnectionPolicy: pol}); err != nil {
		t.Fatal(err)
	}
	if subs, ok := s.PolicySubnetworks(net, "us-central1", MemorystoreServiceClass); !ok || strings.Join(subs, ",") != "projects/p/regions/us-central1/subnetworks/s1" {
		t.Fatalf("PolicySubnetworks = %v, %v", subs, ok)
	}
	if _, ok := s.PolicySubnetworks(net, "us-central1", CloudSQLServiceClass); ok {
		t.Fatal("PolicySubnetworks of another class")
	}
	v4 := "projects/p/regions/us-central1/serviceAttachments/vk-0"
	v6 := "projects/p/regions/us-central1/serviceAttachments/vk6-0"
	if err := s.SetProducer(MemorystoreServiceClass, v4, "p", "vk", []Consumer{{Network: net, Project: "p", IPVersion: "IPV4"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProducer(MemorystoreServiceClass, v6, "p", "vk6", []Consumer{{Network: net, Project: "p", IPVersion: "IPV6"}}); err != nil {
		t.Fatal(err)
	}
	if got := s.Producer(v4); len(got) != 1 || got[0].Status != "ACTIVE" || got[0].IP == "" || got[0].PSCConnectionID != "1" || got[0].Error != "" {
		t.Fatalf("IPv4 endpoint %+v", got)
	}
	got := s.Producer(v6)
	if len(got) != 1 || got[0].Status != "FAILED" || got[0].IP != "" || got[0].NetworkStatus != "VALID" || got[0].Error == "" {
		t.Fatalf("IPv6 endpoint %+v", got)
	}
	if strings.Join(fc.asked, ",") != "IPV4,IPV6" {
		t.Fatalf("Compute Engine was asked for %v", fc.asked)
	}
	name, _ := producerMap(v6)
	m, err := s.GetServiceConnectionMap(ctx, &ncpb.GetServiceConnectionMapRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	cn := m.GetConsumerPscConnections()
	if m.GetConsumerPscConfigs()[0].GetIpVersion() != ncpb.IPVersion_IPV6 || len(cn) != 1 || cn[0].GetIpVersion() != ncpb.IPVersion_IPV6 ||
		cn[0].GetErrorInfo().GetReason() != "NO_COMPATIBLE_SUBNETWORK" {
		t.Fatalf("map %v", m)
	}
	p, _ := s.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: parentP + "/serviceConnectionPolicies/ms"})
	if len(p.GetPscConnections()) != 1 || p.GetPscConnections()[0].GetIpVersion() != ncpb.IPVersion_IPV4 {
		t.Fatalf("policy connections %v", p.GetPscConnections())
	}
}
