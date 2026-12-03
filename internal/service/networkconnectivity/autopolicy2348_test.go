package networkconnectivity

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
)

// TestProducerMakesItsPolicy: with CreatePolicy (Cloud SQL's
// pscAutoConnectionPolicyEnabled, #2348) a network without a policy is
// given NETWORK-RANDOM over its subnetworks in the region, which the
// endpoint is then made through; the record survives a restart, a
// network with no subnetwork there fails, and a network that already has
// a policy keeps it and gets no record.
func TestProducerMakesItsPolicy(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "nc.json")
	s, _ := newTest(t, state)
	att := "projects/9999/regions/us-central1/serviceAttachments/a-1"
	net := "projects/p/global/networks/net1"
	if err := s.SetProducer(CloudSQLServiceClass, att, "p", "inst", []Consumer{{Network: net, CreatePolicy: true}}); err != nil {
		t.Fatal(err)
	}
	rec := s.AutoPolicyOf(att, net)
	if rec.Result != "SUCCEEDED" || !regexp.MustCompile(`^projects/p/locations/us-central1/serviceConnectionPolicies/net1-[0-9a-f]{8}$`).MatchString(rec.Policy) {
		t.Fatalf("record %+v", rec)
	}
	pol, err := s.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: rec.Policy})
	if err != nil || pol.GetServiceClass() != CloudSQLServiceClass || pol.GetNetwork() != net ||
		strings.Join(pol.GetPscConfig().GetSubnetworks(), ",") != "projects/p/regions/us-central1/subnetworks/s1" {
		t.Fatalf("policy %v, %v", pol, err)
	}
	if got := s.Producer(att); len(got) != 1 || got[0].NetworkStatus != "VALID" || got[0].Status != "ACTIVE" {
		t.Fatalf("endpoint %+v", got)
	}
	again, _ := newTest(t, state)
	if r := again.AutoPolicyOf(att, net); r != rec {
		t.Fatalf("after a restart %+v, want %+v", r, rec)
	}

	// A second instance's network already has the policy: no record.
	att2 := "projects/9999/regions/us-central1/serviceAttachments/a-2"
	_ = s.SetProducer(CloudSQLServiceClass, att2, "p", "inst2", []Consumer{{Network: net, CreatePolicy: true}})
	if r := s.AutoPolicyOf(att2, net); r != (AutoPolicy{}) {
		t.Fatalf("existing policy: %+v", r)
	}

	// No subnetwork in the region.
	att3 := "projects/9999/regions/europe-west1/serviceAttachments/a-3"
	_ = s.SetProducer(CloudSQLServiceClass, att3, "p", "inst3", []Consumer{{Network: net, CreatePolicy: true}})
	if r := s.AutoPolicyOf(att3, net); r.Policy != "" || !strings.HasPrefix(r.Result, "FAILED: ") {
		t.Fatalf("no subnetwork: %+v", r)
	}
	if got := s.Producer(att3); len(got) != 1 || got[0].NetworkStatus != "CONNECTION_POLICY_MISSING" {
		t.Fatalf("no subnetwork, endpoint %+v", got)
	}

	// Turned off: the record goes, the policy stays.
	_ = s.SetProducer(CloudSQLServiceClass, att, "p", "inst", []Consumer{{Network: net}})
	if r := s.AutoPolicyOf(att, net); r != (AutoPolicy{}) {
		t.Fatalf("off: %+v", r)
	}
	if _, err := s.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: rec.Policy}); err != nil {
		t.Fatalf("the policy went: %v", err)
	}
}
