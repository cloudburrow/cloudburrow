package main

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// #2990: since #2986 every name a pod of the instance's cluster looks up
// reaches Cloud DNS first, a Knative system pod's search walk under the
// node's search domains among them. Cloud DNS synced Cloud Run's pods (a
// kubectl list of every pod) for each query from an address it did not
// know, at most once a second, and the query waited for it: Knative's
// activator, whose connection to the autoscaler has 3 seconds including
// the lookup, never became Ready after a warm restart on a loaded runner
// (main run 49527542965). A pod the last sync saw without VPC egress is
// answered at once, without a sync; a pod not seen yet, a Cloud Run job's
// execution that asks before the 3-second sync (#2350), still syncs, and
// a pod that has VPC egress is found by its network.
func TestCloudDNSAsksNoSyncForAPodWithoutVPCEgress2990(t *testing.T) {
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := &cloudDNS{compute: api}
	syncs := 0
	c.setRunRefresh(func(context.Context) {
		syncs++
		c.setRunPods(map[string]string{"10.244.0.40": "projects/p/global/networks/n"})
		c.seedPlainPods(map[string]string{"10.244.0.9": "activator", "10.244.0.41": "other"})
	})
	c.seedPlainPods(map[string]string{"10.244.0.9": "activator"})

	// The activator, seen without VPC egress: never a sync, however often
	// it asks.
	for i := 0; i < 5; i++ {
		c.lastRefresh = time.Time{}
		if _, ok := c.pod(net.ParseIP("10.244.0.9")); ok {
			t.Fatal("a pod without VPC egress has a network")
		}
	}
	if syncs != 0 {
		t.Fatalf("a pod the last sync saw without VPC egress synced Cloud Run's pods %d times", syncs)
	}
	// A pod not seen yet syncs, and is then found: with VPC egress by its
	// network, without as plain.
	if p, ok := c.pod(net.ParseIP("10.244.0.40")); !ok || p.Network != "projects/p/global/networks/n" || syncs != 1 {
		t.Fatalf("a new Cloud Run pod with VPC egress: %+v %v after %d syncs", p, ok, syncs)
	}
	c.lastRefresh = time.Time{}
	if _, ok := c.pod(net.ParseIP("10.244.0.41")); ok || syncs != 1 {
		t.Fatalf("a pod the sync just saw without VPC egress: %v after %d syncs", ok, syncs)
	}
}
