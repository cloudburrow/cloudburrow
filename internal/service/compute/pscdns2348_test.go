package compute

import (
	"context"
	"strings"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// TestPSCEndpointDNSAndConnectorPort (#2348): a Cloud SQL instance's
// Private Service Connect endpoint sends its port 3307 on to the
// connector listener (Forwards), and the names Cloud SQL's DNS automation
// records resolve, in the network's /etc/hosts block, to its automatic
// endpoint only: an endpoint the customer made has no record until the
// customer makes one.
func TestPSCEndpointDNSAndConnectorPort(t *testing.T) {
	ctx := context.Background()
	const attach = "projects/123456789012/regions/us-central1/serviceAttachments/a-psc"
	const name = "0123456789ab.abcdefghijklm.us-central1.sql-psc.goog"
	s, opts := newTestServer(t, Options{ServiceAttachment: func(link, consumer string) (PrivateService, bool, bool) {
		if link != attach {
			return PrivateService{}, false, false
		}
		return PrivateService{Port: 5432, TargetIP: "10.96.7.7", TargetPort: 5432, DNSNames: []string{name},
			Forwards: []PortForward{{Port: 3307, TargetIP: "10.96.0.20", TargetPort: 3307}}}, true, true
	}})
	rules, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const p, r = "proj", "us-central1"
	op, err := rules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: r, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String("manual-ep"), Network: proto.String("default"), Target: proto.String(attach)}})
	if err != nil {
		t.Fatal(err)
	}
	_ = op.Wait(ctx)
	manual, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: r, ForwardingRule: "manual-ep"})
	if err != nil {
		t.Fatal(err)
	}
	auto, err := s.CreateAutoEndpoint(AutoEndpoint{Project: p, Region: r, Name: "sca-auto", Network: "projects/proj/global/networks/default",
		Subnetworks: []string{"projects/proj/regions/us-central1/subnetworks/default"}, Target: attach})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	eps := s.pscEndpointsLocked("projects/proj/global/networks/default", r)
	s.mu.Unlock()
	if len(eps) != 2 {
		t.Fatalf("endpoints: %+v, want the manual and the automatic one", eps)
	}
	hosts := endpointHosts(eps)
	if want := "host " + auto.IP + " " + name + "\n"; hosts != want {
		t.Errorf("the network's DNS records: %q, want %q (the automatic endpoint's alone)", hosts, want)
	}
	fw := withPrivateServices("table inet cloudburrow {\n}\n", eps, false)
	for _, ip := range []string{manual.GetIPAddress(), auto.IP} {
		for _, want := range []string{
			"ip daddr " + ip + " tcp dport 5432 dnat ip to 10.96.7.7:5432",
			"ip daddr " + ip + " tcp dport 3307 dnat ip to 10.96.0.20:3307",
		} {
			if !strings.Contains(fw, want) {
				t.Errorf("no %q in:\n%s", want, fw)
			}
		}
	}
	// Connections sent on to the connector leave from the pod, as those to
	// the server do.
	if !strings.Contains(fw, "10.96.0.20") || !strings.Contains(fw, "ct status dnat masquerade") {
		t.Errorf("the connector's address is not masqueraded:\n%s", fw)
	}
}
