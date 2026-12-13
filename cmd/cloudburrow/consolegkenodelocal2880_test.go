package main

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKENodeLocalDNSCacheCreateDefault2880: Create cluster's Enable
// NodeLocal DNSCache starts checked when the instance's default version is
// 1.34.1-gke.3720000 or later, and unchecked below it; the form's
// defaults, submitted as drawn, make a cluster whose add-on is what the
// box showed, and every version gkeVersions serves today is past the
// cutoff.
func TestGKENodeLocalDNSCacheCreateDefault2880(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{"1.36.4-gke.0", true},
		{"1.34.1-gke.3720000", true},
		{"1.34.1-gke.3719000", false},
		{"1.33.5-gke.0", false},
	} {
		api, err := gke.NewServer(&consoleGKEBackend{}, gke.Options{Instance: "cloudburrow-t", Versions: []gke.Version{{GKE: tc.version, Image: "kindest/node:v1.36.4"}}})
		if err != nil {
			t.Fatal(err)
		}
		p := gkeClustersProvider{name: "cloudburrow-t", kubeconfig: "/nonexistent", svc: &gkeService{api: api}, gkeDir: t.TempDir()}
		_, fields := p.CreateForm()
		v := map[string]string{}
		for _, f := range fields {
			v[f.Name] = f.Default
		}
		if v["nodeLocal"] != map[bool]string{true: "true", false: "false"}[tc.want] {
			t.Errorf("%s: Enable NodeLocal DNSCache starts %q, want %v", tc.version, v["nodeLocal"], tc.want)
		}
		v["mode"], v["name"], v["locationType"], v["nodes"] = "Standard", "nl-default", "Zonal", "1"
		if _, err := p.Create(ctx, "pc", v); err != nil {
			t.Fatalf("%s: %v", tc.version, err)
		}
		name := "projects/pc/locations/" + v["zone"] + "/clusters/nl-default"
		deadline := time.Now().Add(10 * time.Second)
		for {
			c, err := api.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
			if err == nil && c.GetStatus() == containerpb.Cluster_RUNNING {
				if dcc := c.GetAddonsConfig().GetDnsCacheConfig(); dcc == nil || dcc.GetEnabled() != tc.want {
					t.Errorf("%s: the default form's cluster has dnsCacheConfig %v, want enabled %v", tc.version, dcc, tc.want)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s is not running: %v %v", tc.version, name, c.GetStatus(), err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		api.Close()
	}
	for _, v := range gkeVersions(config.DefaultNodeImage) {
		if !gke.NodeLocalDNSCacheDefault(v.GKE) {
			t.Errorf("served version %s is below NodeLocal DNSCache's default cutoff: the create checkbox's default no longer follows every served version", v.GKE)
		}
	}
}
