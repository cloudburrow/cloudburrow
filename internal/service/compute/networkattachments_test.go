package compute

import (
	"context"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// TestNetworkAttachments (#2257), through the official
// NetworkAttachmentsRESTClient: an attachment on a regular subnet takes
// its network; a second subnet, a subnet of another region or of purpose
// PRIVATE_SERVICE_CONNECT, a missing preference and mixed project and
// service class lists are refused; patch under the fingerprint changes
// the lists; a producer connecting (ConnectNetworkAttachment) is listed in
// connectionEndpoints with a free address of the subnet, added to the
// accept list under ACCEPT_MANUAL when asked, refused when rejected or
// short of addresses; the subnet and the attachment cannot be deleted while
// used, and disconnecting frees both.
func TestNetworkAttachments(t *testing.T) {
	ctx := context.Background()
	s, opts := newTestServer(t, Options{})
	nas, err := computeapi.NewNetworkAttachmentsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	const p, region = "na-p", "us-central1"
	wait := func(op *computeapi.Operation, err error) error {
		if err != nil {
			return err
		}
		return op.Wait(ctx)
	}
	subnet := func(name, cidr, purpose, reg string) {
		t.Helper()
		sn := &computepb.Subnetwork{Name: proto.String(name), Network: proto.String("global/networks/default"), IpCidrRange: proto.String(cidr)}
		if purpose != "" {
			sn.Purpose = proto.String(purpose)
		}
		if err := wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: reg, SubnetworkResource: sn})); err != nil {
			t.Fatal(err)
		}
	}
	subnet("att", "10.70.0.0/29", "", region)
	subnet("att2", "10.70.1.0/24", "", region)
	subnet("pscnat", "10.70.2.0/24", "PRIVATE_SERVICE_CONNECT", region)
	subnet("east", "10.70.3.0/24", "", "us-east1")
	insert := func(name, pref string, subnets []string, accept, reject []string) error {
		a := &computepb.NetworkAttachment{Name: proto.String(name), Subnetworks: subnets, ProducerAcceptLists: accept, ProducerRejectLists: reject}
		if pref != "" {
			a.ConnectionPreference = proto.String(pref)
		}
		return wait(nas.Insert(ctx, &computepb.InsertNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachmentResource: a}))
	}
	reg := func(n string) string { return "projects/" + p + "/regions/" + region + "/subnetworks/" + n }
	for _, c := range []struct {
		why    string
		pref   string
		subs   []string
		accept []string
	}{
		{"no preference", "", []string{reg("att")}, nil},
		{"an unknown preference", "ACCEPT_SOME", []string{reg("att")}, nil},
		{"no subnet", "ACCEPT_AUTOMATIC", nil, nil},
		{"two subnets", "ACCEPT_AUTOMATIC", []string{reg("att"), reg("att2")}, nil},
		{"a PSC subnet", "ACCEPT_AUTOMATIC", []string{reg("pscnat")}, nil},
		{"another region's subnet", "ACCEPT_AUTOMATIC", []string{"projects/" + p + "/regions/us-east1/subnetworks/east"}, nil},
		{"mixed lists", "ACCEPT_MANUAL", []string{reg("att")}, []string{"proj-a", "serviceclasses/sc"}},
	} {
		if err := insert("bad", c.pref, c.subs, c.accept, nil); code(err) != 400 {
			t.Errorf("%s: %v, want 400", c.why, err)
		}
	}
	if err := insert("bad", "ACCEPT_AUTOMATIC", []string{reg("missing")}, nil, nil); code(err) != 404 {
		t.Errorf("a missing subnet: %v, want 404", err)
	}
	if err := insert("manual", "ACCEPT_MANUAL", []string{reg("att")}, []string{"proj-a"}, []string{"proj-bad"}); err != nil {
		t.Fatal(err)
	}
	if err := insert("auto", "ACCEPT_AUTOMATIC", []string{"regions/" + region + "/subnetworks/att2"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := insert("auto", "ACCEPT_AUTOMATIC", []string{reg("att2")}, nil, nil); code(err) != 409 {
		t.Errorf("a duplicate: %v", err)
	}
	get := func(n string) *computepb.NetworkAttachment {
		t.Helper()
		a, err := nas.Get(ctx, &computepb.GetNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: n})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := get("manual")
	if a.GetKind() != "compute#networkAttachment" || a.GetNetwork() == "" || len(a.GetSubnetworks()) != 1 || a.GetFingerprint() == "" ||
		a.GetConnectionPreference() != "ACCEPT_MANUAL" || a.GetRegion() == "" || a.GetSelfLink() == "" || a.GetId() == 0 {
		t.Fatalf("attachment = %v", a)
	}
	if err := wait(nas.Patch(ctx, &computepb.PatchNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: "manual",
		NetworkAttachmentResource: &computepb.NetworkAttachment{Fingerprint: proto.String("c3RhbGU="), ProducerAcceptLists: []string{"x"}}})); code(err) != 412 {
		t.Errorf("a stale fingerprint: %v", err)
	}
	if err := wait(nas.Patch(ctx, &computepb.PatchNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: "manual",
		NetworkAttachmentResource: &computepb.NetworkAttachment{Fingerprint: a.Fingerprint, ProducerAcceptLists: []string{"proj-a", "proj-b"}}})); err != nil {
		t.Fatal(err)
	}
	if got := get("manual").GetProducerAcceptLists(); len(got) != 2 {
		t.Errorf("accept list after patch = %v", got)
	}
	n := 0
	it := nas.AggregatedList(ctx, &computepb.AggregatedListNetworkAttachmentsRequest{Project: p})
	for {
		pair, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n += len(pair.Value.GetNetworkAttachments())
	}
	if n != 2 {
		t.Errorf("aggregatedList: %d attachments", n)
	}

	link := "projects/" + p + "/regions/" + region + "/networkAttachments/manual"
	if _, err := s.ConnectNetworkAttachment(link, "proj-bad", "k0", true, 1); err == nil {
		t.Error("a rejected producer connected")
	}
	if _, err := s.ConnectNetworkAttachment(link, "proj-c", "k0", false, 1); err == nil {
		t.Error("an unlisted producer connected under ACCEPT_MANUAL")
	}
	// A /29 has 8 addresses, of which 4 are usable here (Google keeps the
	// first two and the last two).
	if _, err := s.ConnectNetworkAttachment(link, "proj-c", "k1", true, 6); err == nil {
		t.Error("a producer needing 6 addresses connected to a /29")
	}
	c, err := s.ConnectNetworkAttachment(link, "proj-c", "k1", true, 2)
	if err != nil || c.IP != "10.70.0.2" || c.Status != "ACCEPTED" {
		t.Fatalf("connect = %+v, %v", c, err)
	}
	if again, _ := s.ConnectNetworkAttachment(link, "proj-c", "k1", true, 2); again.IP != c.IP {
		t.Errorf("connecting again gave %s, not %s", again.IP, c.IP)
	}
	a = get("manual")
	if eps := a.GetConnectionEndpoints(); len(eps) != 1 || eps[0].GetIpAddress() != "10.70.0.2" || eps[0].GetProjectIdOrNum() != "proj-c" ||
		eps[0].GetStatus() != "ACCEPTED" || eps[0].GetSubnetworkCidrRange() != "10.70.0.0/29" {
		t.Errorf("connectionEndpoints = %v", eps)
	}
	if acc := a.GetProducerAcceptLists(); len(acc) != 3 || acc[2] != "proj-c" {
		t.Errorf("the producer was not added to the accept list: %v", acc)
	}
	if err := wait(nas.Delete(ctx, &computepb.DeleteNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: "manual"})); code(err) != 400 {
		t.Errorf("deleting a connected attachment: %v", err)
	}
	if err := wait(subs.Delete(ctx, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: "att"})); code(err) != 400 {
		t.Errorf("deleting the attachment's subnet: %v", err)
	}
	if err := s.DisconnectNetworkAttachment(link, "k1"); err != nil {
		t.Fatal(err)
	}
	if eps := get("manual").GetConnectionEndpoints(); len(eps) != 0 {
		t.Errorf("after disconnecting: %v", eps)
	}
	for _, n := range []string{"manual", "auto"} {
		if err := wait(nas.Delete(ctx, &computepb.DeleteNetworkAttachmentRequest{Project: p, Region: region, NetworkAttachment: n})); err != nil {
			t.Fatal(err)
		}
	}
	if err := wait(subs.Delete(ctx, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: "att"})); err != nil {
		t.Errorf("deleting the freed subnet: %v", err)
	}
}
