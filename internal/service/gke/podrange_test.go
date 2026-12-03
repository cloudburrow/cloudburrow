package gke

import (
	"strconv"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
)

type rangeNets struct{ subs []UsableSubnet }

func (rangeNets) HasNetwork(string, string) bool                   { return true }
func (rangeNets) Subnetwork(string, string, string) (string, bool) { return "", false }
func (n rangeNets) UsableSubnetworks(string) []UsableSubnet        { return n.subs }

// TestPodRangeAvoidsSubnetsAndClusters (#2365): a new cluster's pods take
// a /14 of 10.0.0.0/8 that no subnet of the project (primary or
// secondary) and no other cluster's pods use.
func TestPodRangeAvoidsSubnetsAndClusters(t *testing.T) {
	nets := rangeNets{subs: []UsableSubnet{{IPCIDRRange: "10.0.0.0/24"}, {IPCIDRRange: "10.128.0.0/20", Secondary: [][2]string{{"pods", "10.4.0.0/16"}}}}}
	s := &Server{opts: Options{Networks: func() Networks { return nets }}, clusters: map[string]*entry{
		"a": {cluster: &containerpb.Cluster{ClusterIpv4Cidr: "10.8.0.0/14"}},
	}}
	if got := s.pickPodRangeLocked("p", ""); got != "10.12.0.0/14" {
		t.Errorf("pod range %s, want 10.12.0.0/14", got)
	}
	var subs []UsableSubnet
	for i := 0; i < 96; i += 4 {
		subs = append(subs, UsableSubnet{IPCIDRRange: "10." + strconv.Itoa(i) + ".0.0/16"})
	}
	s.opts.Networks = func() Networks { return rangeNets{subs: subs} }
	if got := s.pickPodRangeLocked("p", ""); got != legacyPodRange {
		t.Errorf("with every /14 taken: %s, want %s", got, legacyPodRange)
	}
}
