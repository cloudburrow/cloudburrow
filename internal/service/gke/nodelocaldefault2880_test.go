package gke

import (
	"context"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestNodeLocalDNSCacheDefaultVersion2880: the default starts at
// 1.34.1-gke.3720000, build number included.
func TestNodeLocalDNSCacheDefaultVersion2880(t *testing.T) {
	for v, want := range map[string]bool{
		"1.34.1-gke.3720000": true,
		"1.34.1-gke.3720001": true,
		"1.34.1-gke.3719999": false,
		"1.34.1-gke.0":       false,
		"1.34.1":             false,
		"1.34.0-gke.9999999": false,
		"1.34.2-gke.0":       true,
		"1.33.9-gke.1000000": false,
		"1.35.8-gke.0":       true,
		"1.36.4-gke.0":       true,
	} {
		if got := NodeLocalDNSCacheDefault(v); got != want {
			t.Errorf("NodeLocalDNSCacheDefault(%s) = %v, want %v", v, got, want)
		}
	}
}

// TestCreateClusterNodeLocalDNSCacheDefault2880: a new Standard cluster
// made at 1.34.1-gke.3720000 or later with no addonsConfig runs NodeLocal
// DNSCache (its nodes get it from the start); one made earlier does not;
// an explicit enabled false or true is kept at either version; Autopilot
// is left as it was. An upgrade across the cutoff changes nothing: the
// rule is "new ... clusters which are created running" the version.
func TestCreateClusterNodeLocalDNSCacheDefault2880(t *testing.T) {
	const above, below = "1.34.1-gke.3720000", "1.34.1-gke.3719000"
	f := &nlFake{upFake: newUpFake()}
	s, err := NewServer(f, Options{Instance: "cloudburrow-t", AutoUpgradeInterval: -1,
		Versions: []Version{{GKE: above, Image: newImg}, {GKE: below, Image: oldImg}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ctx := context.Background()
	const zone = "us-central1-a"
	parent := "projects/p/locations/" + zone
	mk := func(name, version string, ac *containerpb.AddonsConfig) *containerpb.Cluster {
		t.Helper()
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, InitialClusterVersion: version, AddonsConfig: ac,
			NodePools: []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}}}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := wait(t, s, "p", zone, op); got.Error != nil {
			t.Fatalf("%s: %v", name, got.Error)
		}
		c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: parent + "/clusters/" + name})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	off := func() *containerpb.AddonsConfig {
		return &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: false}}
	}
	on := func() *containerpb.AddonsConfig {
		return &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: true}}
	}
	for _, tc := range []struct {
		name, version string
		ac            *containerpb.AddonsConfig
		// want is nil for no dnsCacheConfig.
		want *bool
	}{
		{"default-above", above, nil, ptr(true)},
		{"default-latest", "", nil, ptr(true)},
		{"default-below", below, nil, nil},
		{"other-addon-above", above, &containerpb.AddonsConfig{HttpLoadBalancing: &containerpb.HttpLoadBalancing{Disabled: true}}, ptr(true)},
		{"off-above", above, off(), ptr(false)},
		{"on-above", above, on(), ptr(true)},
		{"off-below", below, off(), ptr(false)},
		{"on-below", below, on(), ptr(true)},
	} {
		c := mk(tc.name, tc.version, tc.ac)
		dcc := c.GetAddonsConfig().GetDnsCacheConfig()
		switch {
		case tc.want == nil && dcc != nil:
			t.Errorf("%s: dnsCacheConfig %v, want none", tc.name, dcc)
		case tc.want != nil && (dcc == nil || dcc.GetEnabled() != *tc.want):
			t.Errorf("%s: dnsCacheConfig %v, want enabled %v", tc.name, dcc, *tc.want)
		}
		want := "dns nodeLocal=false existing=true"
		if tc.want != nil && *tc.want {
			want = "dns nodeLocal=true existing=true"
		}
		if got := f.got(); got != want {
			t.Errorf("%s: the nodes were given %q, want %q", tc.name, got, want)
		}
		// An instance runs at most MaxClusters: keep only default-below,
		// upgraded below.
		if tc.name != "default-below" {
			op, err := s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: parent + "/clusters/" + tc.name})
			if err != nil {
				t.Fatal(err)
			}
			wait(t, s, "p", zone, op)
		}
	}

	// An upgrade of default-below's control plane and nodes past the
	// cutoff leaves the add-on as it was made, and re-creates nothing
	// for it.
	name := parent + "/clusters/default-below"
	op, err := s.UpdateMaster(ctx, &containerpb.UpdateMasterRequest{Name: name, MasterVersion: above})
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, s, "p", zone, op); got.Error != nil {
		t.Fatal(got.Error)
	}
	op, err = s.UpdateNodePool(ctx, &containerpb.UpdateNodePoolRequest{Name: name + "/nodePools/default-pool", NodeVersion: "-", ImageType: "COS_CONTAINERD"})
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, s, "p", zone, op); got.Error != nil {
		t.Fatal(got.Error)
	}
	c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if c.CurrentMasterVersion != above || c.NodePools[0].Version != above {
		t.Fatalf("upgraded to %s / %s, want %s", c.CurrentMasterVersion, c.NodePools[0].Version, above)
	}
	if dcc := c.GetAddonsConfig().GetDnsCacheConfig(); dcc != nil {
		t.Errorf("after the upgrade past the cutoff: dnsCacheConfig %v, want none", dcc)
	}
	s.mu.Lock()
	pending := s.clusters[resourceName("p", zone, "default-below")].extra.NodeLocalPending
	s.mu.Unlock()
	if len(pending) != 0 {
		t.Errorf("after the upgrade: pools due a NodeLocal DNSCache re-creation %v", pending)
	}
	if got := f.got(); got != "" {
		t.Errorf("the upgrade gave the nodes DNS %q", got)
	}
}

func ptr[T any](v T) *T { return &v }
