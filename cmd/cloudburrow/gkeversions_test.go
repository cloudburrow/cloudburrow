package main

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// Every version the Kubernetes Engine API serves with the default node
// image, which a node pool can be made at or upgraded to, has the kubeadm
// images its nodes need pinned in components.GKENodeImages (the gke group a
// harness behind an egress block imports; PR #2456's run 47181621262,
// gkeupgrade 4: a new pool node asked for kube-proxy:v1.36.4).
func TestGKEVersionsHaveTheirNodeImages(t *testing.T) {
	vs := gkeVersions(config.DefaultNodeImage)
	if len(vs) < 2 {
		t.Fatalf("gkeVersions serves %d versions, want the default and the previous one", len(vs))
	}
	for _, v := range vs {
		k := "v" + strings.TrimSuffix(v.GKE, "-gke.0")
		if len(components.GKENodeImages[k]) == 0 {
			t.Errorf("GKE version %s (%s) has no components.GKENodeImages[%q]", v.GKE, v.Image, k)
		}
	}
}
