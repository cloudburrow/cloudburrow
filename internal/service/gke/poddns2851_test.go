package gke

import (
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestNodeDNSOf2851: every cluster's nodes get their DNS. A kube-dns
// cluster (Standard's default, a nil dnsConfig) keeps the kube-dns
// Service as its pods' name server, NodeLocal DNSCache or not
// (kubernetes-engine/docs/concepts/service-discovery); a Cloud DNS one
// names the metadata server, or NodeLocal DNSCache's 169.254.20.10 when
// it runs (Autopilot, or Standard's dnsCacheConfig add-on).
func TestNodeDNSOf2851(t *testing.T) {
	cloud := &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS, ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}
	kube := &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_KUBE_DNS}
	for _, tc := range []struct {
		dc        *containerpb.DNSConfig
		nodeLocal bool
		want      NodeDNS
	}{
		{nil, false, NodeDNS{Project: "p1"}},
		{kube, false, NodeDNS{Project: "p1"}},
		{kube, true, NodeDNS{Project: "p1", NodeLocal: true}},
		{cloud, false, NodeDNS{Addr: "169.254.169.254", Domain: "cluster.local", Project: "p1"}},
		{cloud, true, NodeDNS{Addr: "169.254.20.10", Domain: "cluster.local", Project: "p1", NodeLocal: true}},
	} {
		got, ok := nodeDNSOf(tc.dc, tc.nodeLocal, "p1")
		if !ok || got != tc.want {
			t.Errorf("%v nodeLocal=%v: got %+v %v, want %+v", tc.dc, tc.nodeLocal, got, ok, tc.want)
		}
	}
	if _, ok := nodeDNSOf(nil, false, ""); ok {
		t.Error("no project: a NodeDNS")
	}
	std := &containerpb.Cluster{AddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: true}}}
	if !nodeLocalDNS(std) || nodeLocalDNS(&containerpb.Cluster{}) || !nodeLocalDNS(&containerpb.Cluster{Autopilot: &containerpb.Autopilot{Enabled: true}}) {
		t.Error("nodeLocalDNS")
	}
}
