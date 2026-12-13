package main

import (
	"strings"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
)

func TestGKEAdditionalRangesUpdate2665(t *testing.T) {
	c := &containerpb.Cluster{IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true,
		AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"a", "b"}}}}
	if u := gkeAdditionalRangesUpdate(c, " b, a "); u != nil {
		t.Errorf("no change made an update: %v", u)
	}
	u := gkeAdditionalRangesUpdate(c, "a,c\nd")
	if got := strings.Join(u.GetAdditionalPodRangesConfig().GetPodRangeNames(), ","); got != "c,d" {
		t.Errorf("added %q, want c,d", got)
	}
	if got := strings.Join(u.GetRemovedAdditionalPodRangesConfig().GetPodRangeNames(), ","); got != "b" {
		t.Errorf("removed %q, want b", got)
	}
	if a := gkeAdditionalRangesAction(c); a.Unavailable != "" || a.Fields[0].Default != "a, b" {
		t.Errorf("the dialog %+v", a)
	}
	if a := gkeAdditionalRangesAction(&containerpb.Cluster{}); a.Unavailable == "" {
		t.Error("a routes-based cluster's dialog is offered")
	}
}

func TestGKEPoolNetworkConfig2665(t *testing.T) {
	if nc := gkePoolNetworkConfig(map[string]string{"podRange": "x"}); nc != nil {
		t.Errorf("unchecked: %v", nc)
	}
	nc := gkePoolNetworkConfig(map[string]string{"ownRange": "true", "rangeMode": gkeExistingPodRange, "podRange": " extra "})
	if nc.GetPodRange() != "extra" || nc.GetCreatePodRange() {
		t.Errorf("existing: %v", nc)
	}
	nc = gkePoolNetworkConfig(map[string]string{"ownRange": "on", "rangeMode": gkeNewPodRange, "newRangeName": "mine", "podCidr": "/20"})
	if !nc.GetCreatePodRange() || nc.GetPodRange() != "mine" || nc.GetPodIpv4CidrBlock() != "/20" {
		t.Errorf("new: %v", nc)
	}
	np := &containerpb.NodePool{NetworkConfig: &containerpb.NodeNetworkConfig{PodRange: "extra", PodIpv4CidrBlock: "10.74.0.0/22", PodIpv4RangeUtilization: 0.25}}
	if r, u := gkePoolRangeText(np); r != "extra (10.74.0.0/22)" || u != "25%" {
		t.Errorf("the pool's range %q %q", r, u)
	}
	ip := &containerpb.IPAllocationPolicy{AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"more"},
		PodRangeInfo: []*containerpb.RangeInfo{{RangeName: "more", Utilization: 0.5}}}}
	if got := gkeAdditionalRangesText(ip); got != "more (50% used)" {
		t.Errorf("additional ranges %q", got)
	}
}
