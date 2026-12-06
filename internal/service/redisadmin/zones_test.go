package redisadmin

import (
	"reflect"
	"testing"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/grpc/codes"
)

// TestZoneDistribution (#1908): the checks, and each node's zone.
func TestZoneDistribution(t *testing.T) {
	for _, z := range []zoneDist{
		{Mode: "SINGLE_ZONE"},
		{Mode: "SINGLE_ZONE", Zone: "europe-west1-b"},
		{Mode: "SINGLE_ZONE", Zone: "us-central1"},
		{Mode: "MULTI_ZONE", Zones: []string{"us-central1-a", "us-east1-b"}},
		{Mode: "MULTI_ZONE", Zones: []string{"us-central1-a", "us-central1-a"}},
		{Mode: "BOTH"},
	} {
		if code(z.check("us-central1")) != codes.InvalidArgument {
			t.Errorf("%+v: want INVALID_ARGUMENT", z)
		}
	}
	for _, z := range []zoneDist{{Mode: "ZONE_DISTRIBUTION_MODE_UNSPECIFIED"}, {Mode: "SINGLE_ZONE", Zone: "us-central1-f"}, {Mode: "MULTI_ZONE", Zone: "ignored"}} {
		if err := z.check("us-central1"); err != nil {
			t.Errorf("%+v: %v", z, err)
		}
	}
	if !(zoneDist{Mode: "ZONE_DISTRIBUTION_MODE_UNSPECIFIED"}).same(zoneDist{Mode: "MULTI_ZONE"}) || (zoneDist{Mode: "MULTI_ZONE"}).same(zoneDist{Mode: "SINGLE_ZONE", Zone: "us-central1-a"}) {
		t.Error("same")
	}
	r := &clusterRecord{Name: "projects/p/locations/us-central1/clusters/c"}
	for sh := 0; sh < 2; sh++ {
		for k := 0; k < 3; k++ {
			r.Nodes = append(r.Nodes, &clusterNode{Shard: sh, Primary: k == 0})
		}
	}
	var got []string
	for _, n := range r.Nodes {
		got = append(got, r.nodeZone(n))
	}
	want := []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-b", "us-central1-c", "us-central1-a"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("multi-zone node zones %v, want %v", got, want)
	}
	r.ZoneDistribution = `{"mode":2,"zone":"us-central1-f"}`
	if z := r.activeZones(); !reflect.DeepEqual(z, []string{"us-central1-f"}) {
		t.Errorf("single-zone active zones %v", z)
	}
	if sameClusterZones(r.ZoneDistribution, nil) {
		t.Error("a change from SINGLE_ZONE to the default is not refused")
	}

	// A cluster's zones (#2433, googleapis' cluster v1 proto): its
	// nodes are placed in them, and active_zones reports where they are.
	z := &clusterpb.ZoneDistributionConfig{Mode: clusterpb.ZoneDistributionConfig_MULTI_ZONE, Zones: []string{"us-central1-f", "us-central1-c"}}
	if err := clusterZoneDist(z).check("us-central1"); err != nil {
		t.Errorf("zones in the region: %v", err)
	}
	z.Zones = []string{"us-east1-b"}
	if code(clusterZoneDist(z).check("us-central1")) != codes.InvalidArgument {
		t.Error("a zone of another region is not refused")
	}
	r.ZoneDistribution = `{"mode":1,"zones":["us-central1-f","us-central1-c"]}`
	if got := r.activeZones(); !reflect.DeepEqual(got, []string{"us-central1-c", "us-central1-f"}) {
		t.Errorf("active zones of zones f and c = %v", got)
	}
	c := &clusters{api: newTestServer(nil)}
	if got := c.render(r).GetZoneDistributionConfig(); !reflect.DeepEqual(got.GetActiveZones(), []string{"us-central1-c", "us-central1-f"}) ||
		!reflect.DeepEqual(got.GetZones(), []string{"us-central1-f", "us-central1-c"}) {
		t.Errorf("rendered zone distribution = %v", got)
	}
	if sameClusterZones(r.ZoneDistribution, &clusterpb.ZoneDistributionConfig{Mode: clusterpb.ZoneDistributionConfig_MULTI_ZONE}) {
		t.Error("a change of zones is not refused")
	}
}
