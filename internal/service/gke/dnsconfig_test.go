package gke

import (
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestDNSConfig (#2350, round 6): Cloud DNS for GKE's create-time rules
// and defaults, and which updates a Standard cluster may make.
func TestDNSConfig(t *testing.T) {
	const cloud, kube = containerpb.DNSConfig_CLOUD_DNS, containerpb.DNSConfig_KUBE_DNS
	const cluster, vpc = containerpb.DNSConfig_CLUSTER_SCOPE, containerpb.DNSConfig_VPC_SCOPE
	if dc, err := normalizeDNSConfig("f", nil, true); err != nil || dc.ClusterDns != cloud || dc.ClusterDnsScope != cluster {
		t.Fatalf("Autopilot's default: %v %v", dc, err)
	}
	if dc, err := normalizeDNSConfig("f", nil, false); err != nil || dc != nil {
		t.Fatalf("Standard's default: %v %v", dc, err)
	}
	if dc, err := normalizeDNSConfig("f", &containerpb.DNSConfig{ClusterDns: cloud}, false); err != nil || dc.ClusterDnsScope != cluster {
		t.Fatalf("CLOUD_DNS's default scope: %v %v", dc, err)
	}
	if dc, err := normalizeDNSConfig("f", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "vpc.example."}, false); err != nil || dc.ClusterDnsDomain != "vpc.example" {
		t.Fatalf("VPC scope: %v %v", dc, err)
	}
	bad := []struct {
		name      string
		dc        *containerpb.DNSConfig
		autopilot bool
	}{
		{"a scope without Cloud DNS", &containerpb.DNSConfig{ClusterDns: kube, ClusterDnsScope: cluster}, false},
		{"VPC scope without a domain", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc}, false},
		{"VPC scope on Autopilot", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "a.example"}, true},
		{"a domain with cluster scope", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster, ClusterDnsDomain: "a.example"}, false},
		{"additive with VPC scope", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "a.example", AdditiveVpcScopeDnsDomain: "b.example"}, false},
		{"additive with kube-dns", &containerpb.DNSConfig{ClusterDns: kube, AdditiveVpcScopeDnsDomain: "b.example"}, false},
		{"a bad domain", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "a..example"}, false},
	}
	for _, b := range bad {
		if _, err := normalizeDNSConfig("f", b.dc, b.autopilot); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v; want INVALID_ARGUMENT", b.name, err)
		}
	}
	withDNS := func(dc *containerpb.DNSConfig, autopilot bool) *containerpb.Cluster {
		return &containerpb.Cluster{NetworkConfig: &containerpb.NetworkConfig{DnsConfig: dc}, Autopilot: &containerpb.Autopilot{Enabled: autopilot}}
	}
	updates := []struct {
		name      string
		cur       *containerpb.DNSConfig
		want      *containerpb.DNSConfig
		autopilot bool
		code      codes.Code
		checkNet  bool
	}{
		{"kube-dns to cluster scope", nil, &containerpb.DNSConfig{ClusterDns: cloud}, false, codes.OK, false},
		{"kube-dns to VPC scope", nil, &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "v.example"}, false, codes.OK, true},
		{"cluster scope back to kube-dns", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster}, &containerpb.DNSConfig{ClusterDns: kube}, false, codes.OK, false},
		{"additive enabled", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster},
			&containerpb.DNSConfig{ClusterDns: cloud, AdditiveVpcScopeDnsDomain: "a.example"}, false, codes.OK, true},
		{"additive enabled, the provider left out", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster},
			&containerpb.DNSConfig{AdditiveVpcScopeDnsDomain: "a.example"}, false, codes.OK, true},
		{"additive disabled by an empty config", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster, AdditiveVpcScopeDnsDomain: "a.example"},
			&containerpb.DNSConfig{}, false, codes.OK, false},
		{"additive disabled", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster, AdditiveVpcScopeDnsDomain: "a.example"},
			&containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster}, false, codes.OK, false},
		{"additive's domain changed", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster, AdditiveVpcScopeDnsDomain: "a.example"},
			&containerpb.DNSConfig{ClusterDns: cloud, AdditiveVpcScopeDnsDomain: "b.example"}, false, codes.FailedPrecondition, false},
		{"cluster scope to VPC scope", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster},
			&containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "v.example"}, false, codes.FailedPrecondition, false},
		{"VPC scope to kube-dns", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "v.example"},
			&containerpb.DNSConfig{ClusterDns: kube}, false, codes.FailedPrecondition, false},
		{"VPC scope's domain changed", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "v.example"},
			&containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "w.example"}, false, codes.FailedPrecondition, false},
		{"VPC scope kept, its domain left out", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: vpc, ClusterDnsDomain: "v.example"},
			&containerpb.DNSConfig{ClusterDns: cloud}, false, codes.OK, false},
		{"Autopilot", &containerpb.DNSConfig{ClusterDns: cloud, ClusterDnsScope: cluster},
			&containerpb.DNSConfig{ClusterDns: cloud, AdditiveVpcScopeDnsDomain: "a.example"}, true, codes.FailedPrecondition, false},
	}
	for _, u := range updates {
		_, checkNet, err := nextDNSConfig(withDNS(u.cur, u.autopilot), u.want)
		if status.Code(err) != u.code || (err == nil && checkNet != u.checkNet) {
			t.Errorf("%s: %v, network checked %v; want %v, %v", u.name, err, checkNet, u.code, u.checkNet)
		}
	}
	if got := clusterNetworkName(&containerpb.Cluster{Network: "n1"}, "p"); got != "projects/p/global/networks/n1" {
		t.Errorf("network name: %s", got)
	}
}
