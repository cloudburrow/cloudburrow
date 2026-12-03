package compute

import (
	"context"
	"fmt"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// TestPSCEndpointLimit (#2348): an attachment with an endpoint limit (a
// Cloud SQL instance's 20) accepts that many endpoints; the next is
// PENDING, and not on the network's VMs, until one goes.
func TestPSCEndpointLimit(t *testing.T) {
	ctx := context.Background()
	const attach = "projects/123456789012/regions/us-central1/serviceAttachments/a-lim"
	s, opts := newTestServer(t, Options{ServiceAttachment: func(link, consumer string) (PrivateService, bool, bool) {
		if link != attach {
			return PrivateService{}, false, false
		}
		return PrivateService{Port: 5432, TargetIP: "10.96.7.7", TargetPort: 5432, EndpointLimit: 2}, true, true
	}})
	rules, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const p, r = "proj", "us-central1"
	status := func(name string) string {
		t.Helper()
		fr, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: r, ForwardingRule: name})
		if err != nil {
			t.Fatal(err)
		}
		return fr.GetPscConnectionStatus()
	}
	for i := 1; i <= 3; i++ {
		op, err := rules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: r, ForwardingRuleResource: &computepb.ForwardingRule{
			Name: proto.String(fmt.Sprintf("ep-%d", i)), Network: proto.String("default"), IPAddress: proto.String(fmt.Sprintf("10.128.0.%d", 60+i)),
			Target: proto.String(attach)}})
		if err != nil {
			t.Fatal(err)
		}
		_ = op.Wait(ctx)
	}
	if a, b, c := status("ep-1"), status("ep-2"), status("ep-3"); a != "ACCEPTED" || b != "ACCEPTED" || c != "PENDING" {
		t.Fatalf("statuses %s %s %s; want ACCEPTED ACCEPTED PENDING", a, b, c)
	}
	s.mu.Lock()
	eps := s.pscEndpointsLocked("projects/proj/global/networks/default", r)
	s.mu.Unlock()
	if len(eps) != 2 {
		t.Fatalf("the VMs reach %d endpoints; want 2: %+v", len(eps), eps)
	}
	op, err := rules.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: r, ForwardingRule: "ep-1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = op.Wait(ctx)
	if c := status("ep-3"); c != "ACCEPTED" {
		t.Fatalf("after one went: %s; want ACCEPTED", c)
	}
}
