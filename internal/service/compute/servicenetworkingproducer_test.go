package compute

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/api/option"
	sn "google.golang.org/api/servicenetworking/v1"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestServiceNetworkingProducers2489 through Google's discovery client:
// validate, addSubnetwork, dnsZones and dnsRecordSets, and roles.add, each
// refused before the connection and with its documented validation.
func TestServiceNetworkingProducers2489(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "sn-prod"
	if _, err := s.Call("POST", project, "global/networks", nil, map[string]any{"name": "app", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", project, "global/addresses", nil, map[string]any{"name": "psa", "addressType": "INTERNAL", "purpose": "VPC_PEERING",
		"network": "global/networks/app", "address": "10.96.0.0", "prefixLength": float64(24)}); err != nil {
		t.Fatal(err)
	}
	rel := "projects/" + project + "/global/networks/app"
	var granted [][2]string
	s.SetServiceNetworkingRoles(func(p string, b [][2]string) error {
		if p != project {
			t.Errorf("roles.add on project %s, want %s", p, project)
		}
		granted = append(granted, b...)
		return nil
	})
	hs := httptest.NewServer(s.ServiceNetworkingHandler())
	defer hs.Close()
	c, err := sn.NewService(context.Background(), option.WithEndpoint(hs.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	num := strconv.FormatInt(resource.ProjectNumber(project), 10)
	nw := "projects/" + num + "/global/networks/app"
	runProducerScenario(t, c, nw, func() {
		if err := s.CreateServiceNetworkingConnection(rel, []string{"psa"}); err != nil {
			t.Fatal(err)
		}
	})
	if len(granted) != 1 || granted[0] != [2]string{"roles/dns.admin", "serviceAccount:p@app.gserviceaccount.com"} {
		t.Errorf("roles.add granted %v", granted)
	}
}

// runProducerScenario is the producers' scenario on nw, whose connection
// connect makes (with one /24 range at 10.96.0.0).
func runProducerScenario(t *testing.T, c *sn.APIService, nw string, connect func()) {
	t.Helper()
	const svc = "services/servicenetworking.googleapis.com"
	opErr := func(what string, op *sn.Operation, err error) *sn.Status {
		t.Helper()
		if err != nil {
			return &sn.Status{Message: err.Error(), Code: 400}
		}
		for !op.Done {
			if op, err = c.Operations.Get(op.Name).Do(); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		return op.Error
	}
	resp := func(what string, op *sn.Operation, err error, v any) {
		t.Helper()
		if st := opErr(what, op, err); st != nil {
			t.Fatalf("%s: %+v", what, st)
		}
		for !op.Done {
			op, _ = c.Operations.Get(op.Name).Do()
		}
		if err := json.Unmarshal(op.Response, v); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	// validate: nothing requested; not peered before the connection.
	v, err := c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw}).Do()
	if err != nil || v.IsValid || v.ValidationError != "VALIDATION_NOT_REQUESTED" {
		t.Errorf("validate with nothing requested = %+v %v", v, err)
	}
	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, ValidateNetwork: true}).Do()
	if err != nil || v.IsValid || v.ValidationError != "NETWORK_NOT_PEERED" {
		t.Errorf("validate before the connection = %+v %v", v, err)
	}
	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: strings.Replace(nw, "/app", "/nope", 1), ValidateNetwork: true}).Do()
	if err != nil || v.ValidationError != "NETWORK_NOT_FOUND" {
		t.Errorf("validate of a missing network = %+v %v", v, err)
	}
	add := func(name string, pl int64, addr string, ranges ...string) (*sn.Operation, error) {
		return c.Services.AddSubnetwork(svc+"/projects/123456", &sn.AddSubnetworkRequest{Consumer: "projects/" + strings.Split(nw, "/")[1],
			ConsumerNetwork: nw, Region: "us-central1", Subnetwork: name, IpPrefixLength: pl, RequestedAddress: addr, RequestedRanges: ranges}).Do()
	}
	op, err := add("sub-a", 28, "")
	if st := opErr("addSubnetwork before the connection", op, err); st == nil || st.Code != 9 {
		t.Errorf("addSubnetwork before the connection: %+v, want FAILED_PRECONDITION", st)
	}
	op, err = c.Services.DnsZones.Add(svc, &sn.AddDnsZoneRequest{ConsumerNetwork: nw, Name: "zone-a", DnsSuffix: "example.com."}).Do()
	if st := opErr("dnsZones.add before the connection", op, err); st == nil || st.Code != 9 {
		t.Errorf("dnsZones.add before the connection: %+v, want FAILED_PRECONDITION", st)
	}
	connect()

	// validate after the connection: the range reservation's checks.
	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, ValidateNetwork: true,
		RangeReservation: &sn.RangeReservation{IpPrefixLength: 28, SecondaryRangeIpPrefixLengths: []int64{29}}}).Do()
	if err != nil || !v.IsValid {
		t.Errorf("validate with a /28 = %+v %v", v, err)
	}
	for _, c2 := range []struct {
		rr   *sn.RangeReservation
		want string
	}{
		{&sn.RangeReservation{IpPrefixLength: 20}, "RANGES_EXHAUSTED"},
		{&sn.RangeReservation{IpPrefixLength: 28, RequestedRanges: []string{"other"}}, "RANGES_NOT_RESERVED"},
	} {
		v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, RangeReservation: c2.rr}).Do()
		if err != nil || v.IsValid || v.ValidationError != c2.want {
			t.Errorf("validate %+v = %+v %v, want %s", c2.rr, v, err, c2.want)
		}
	}
	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw,
		ConsumerProject: &sn.ConsumerProject{ProjectNum: 1}}).Do()
	if err != nil || v.ValidationError != "NETWORK_NOT_IN_CONSUMERS_PROJECT" {
		t.Errorf("validate with another consumer project = %+v %v", v, err)
	}

	// addSubnetwork: validation, then a /28 drawn from the range, reused.
	for _, bad := range []*sn.AddSubnetworkRequest{
		{ConsumerNetwork: nw, Region: "us-central1", Subnetwork: "x", IpPrefixLength: 28},
		{Consumer: "projects/1", ConsumerNetwork: nw, Region: "us-central1", Subnetwork: "x", IpPrefixLength: 30},
		{Consumer: "projects/1", ConsumerNetwork: nw, Region: "Central", Subnetwork: "x", IpPrefixLength: 28},
		{Consumer: "projects/1", ConsumerNetwork: nw, Region: "us-central1", Subnetwork: "Bad_Name", IpPrefixLength: 28},
	} {
		op, err := c.Services.AddSubnetwork(svc+"/projects/123456", bad).Do()
		if st := opErr("a bad addSubnetwork", op, err); st == nil {
			t.Errorf("addSubnetwork %+v accepted", bad)
		}
	}
	if _, err := c.Services.AddSubnetwork(svc+"/folders/1", &sn.AddSubnetworkRequest{}).Do(); err == nil {
		t.Errorf("addSubnetwork on a folders parent accepted")
	}
	var sub sn.Subnetwork
	op, err = c.Services.AddSubnetwork(svc+"/projects/123456", &sn.AddSubnetworkRequest{Consumer: "projects/" + strings.Split(nw, "/")[1],
		ConsumerNetwork: nw, Region: "us-central1", Subnetwork: "sub-a", IpPrefixLength: 28,
		SecondaryIpRangeSpecs: []*sn.SecondaryIpRangeSpec{{RangeName: "pods", IpPrefixLength: 28}}}).Do()
	resp("addSubnetwork", op, err, &sub)
	if sub.IpCidrRange != "10.96.0.0/28" || sub.Region != "us-central1" || !strings.HasSuffix(sub.Network, "/global/networks/servicenetworking") ||
		len(sub.SecondaryIpRanges) != 1 || sub.SecondaryIpRanges[0].IpCidrRange != "10.96.0.16/28" {
		t.Errorf("addSubnetwork = %+v", sub)
	}
	var again sn.Subnetwork
	op, err = add("sub-a", 28, "")
	resp("addSubnetwork again", op, err, &again)
	if again.IpCidrRange != sub.IpCidrRange {
		t.Errorf("addSubnetwork with the same name, region and length = %+v, want the same subnet", again)
	}
	op, err = add("sub-a", 27, "")
	if st := opErr("addSubnetwork same name, other length", op, err); st == nil || st.Code != 6 {
		t.Errorf("addSubnetwork same name, other length: %+v, want ALREADY_EXISTS", st)
	}
	op, err = add("sub-b", 28, "10.96.0.0")
	if st := opErr("addSubnetwork on a taken block", op, err); st == nil || st.Code != 9 {
		t.Errorf("addSubnetwork on a taken block: %+v", st)
	}
	var b sn.Subnetwork
	op, err = add("sub-b", 28, "10.96.0.64", "psa")
	resp("addSubnetwork at a requested address", op, err, &b)
	if b.IpCidrRange != "10.96.0.64/28" {
		t.Errorf("addSubnetwork at 10.96.0.64 = %+v", b)
	}
	op, err = add("sub-c", 28, "", "other")
	if st := opErr("addSubnetwork from an unknown range", op, err); st == nil {
		t.Errorf("addSubnetwork from an unknown range accepted")
	}
	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, RangeReservation: &sn.RangeReservation{IpPrefixLength: 29,
		SubnetworkCandidates: []*sn.Subnetwork{{Name: "sub-a", Region: "us-central1"}, {Name: "nope", Region: "us-central1"}}}}).Do()
	if err != nil || !v.IsValid || len(v.ExistingSubnetworkCandidates) != 1 || v.ExistingSubnetworkCandidates[0].IpCidrRange != "10.96.0.0/28" {
		t.Errorf("validate's existing candidates = %+v %v", v, err)
	}
	if r, err := c.Services.SearchRange(svc, &sn.SearchRangeRequest{Network: nw, IpPrefixLength: 28}).Do(); err != nil || !r.Done ||
		strings.Contains(string(r.Response), "10.96.0.0/28") || strings.Contains(string(r.Response), "10.96.0.16/28") {
		t.Errorf("searchRange after the subnets = %+v %v", r, err)
	}

	// dnsZones: add (validated, unique), get, list, then remove below.
	for _, bad := range []*sn.AddDnsZoneRequest{{ConsumerNetwork: nw, Name: "Zone", DnsSuffix: "example.com."},
		{ConsumerNetwork: nw, Name: "zone-a", DnsSuffix: "example.com"}} {
		op, err := c.Services.DnsZones.Add(svc, bad).Do()
		if st := opErr("a bad dnsZones.add", op, err); st == nil {
			t.Errorf("dnsZones.add %+v accepted", bad)
		}
	}
	var pair sn.AddDnsZoneResponse
	op, err = c.Services.DnsZones.Add(svc, &sn.AddDnsZoneRequest{ConsumerNetwork: nw, Name: "zone-a", DnsSuffix: "example.com."}).Do()
	resp("dnsZones.add", op, err, &pair)
	if pair.ProducerPrivateZone == nil || pair.ProducerPrivateZone.DnsSuffix != "example.com." || pair.ConsumerPeeringZone == nil ||
		pair.ConsumerPeeringZone.Name != "zone-a" {
		t.Errorf("dnsZones.add = %+v", pair)
	}
	op, err = c.Services.DnsZones.Add(svc, &sn.AddDnsZoneRequest{ConsumerNetwork: nw, Name: "zone-a", DnsSuffix: "example.com."}).Do()
	if st := opErr("dnsZones.add again", op, err); st == nil || st.Code != 6 {
		t.Errorf("dnsZones.add again: %+v, want ALREADY_EXISTS", st)
	}
	zname := svc + "/" + nw
	if g, err := c.Services.Projects.Global.Networks.DnsZones.Get(zname + "/dnsZones/zone-a").Do(); err != nil || g.ProducerPrivateZone.Name != "zone-a" {
		t.Errorf("dnsZones.get = %+v %v", g, err)
	}
	if _, err := c.Services.Projects.Global.Networks.DnsZones.Get(zname + "/dnsZones/nope").Do(); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("dnsZones.get of a missing zone = %v", err)
	}
	if l, err := c.Services.Projects.Global.Networks.DnsZones.List(zname).Do(); err != nil || len(l.DnsZonePairs) != 1 {
		t.Errorf("dnsZones.list = %+v %v", l, err)
	}

	// dnsRecordSets: add, get, list, update, remove.
	rs := &sn.DnsRecordSet{Domain: "db.example.com.", Type: "A", Ttl: "300s", Data: []string{"10.96.0.5"}}
	for _, bad := range []*sn.DnsRecordSet{{Domain: "db.other.com.", Type: "A", Ttl: "300s", Data: []string{"10.96.0.5"}},
		{Domain: "db.example.com.", Type: "BOGUS", Ttl: "300s", Data: []string{"x"}},
		{Domain: "db.example.com.", Type: "A", Ttl: "five", Data: []string{"10.96.0.5"}},
		{Domain: "db.example.com.", Type: "A", Ttl: "300s"}} {
		op, err := c.Services.DnsRecordSets.Add(svc, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: "zone-a", DnsRecordSet: bad}).Do()
		if st := opErr("a bad dnsRecordSets.add", op, err); st == nil {
			t.Errorf("dnsRecordSets.add %+v accepted", bad)
		}
	}
	var got sn.DnsRecordSet
	op, err = c.Services.DnsRecordSets.Add(svc, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: "zone-a", DnsRecordSet: rs}).Do()
	resp("dnsRecordSets.add", op, err, &got)
	if got.Domain != rs.Domain || got.Ttl != "300s" {
		t.Errorf("dnsRecordSets.add = %+v", got)
	}
	op, err = c.Services.DnsRecordSets.Add(svc, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: "zone-a", DnsRecordSet: rs}).Do()
	if st := opErr("dnsRecordSets.add again", op, err); st == nil || st.Code != 6 {
		t.Errorf("dnsRecordSets.add again: %+v, want ALREADY_EXISTS", st)
	}
	if g, err := c.Services.DnsRecordSets.Get(svc).ConsumerNetwork(nw).Zone("zone-a").Domain("db.example.com.").Type("A").Do(); err != nil ||
		len(g.Data) != 1 || g.Data[0] != "10.96.0.5" {
		t.Errorf("dnsRecordSets.get = %+v %v", g, err)
	}
	nrs := &sn.DnsRecordSet{Domain: "db.example.com.", Type: "A", Ttl: "60s", Data: []string{"10.96.0.6"}}
	op, err = c.Services.DnsRecordSets.Update(svc, &sn.UpdateDnsRecordSetRequest{ConsumerNetwork: nw, Zone: "zone-a", ExistingDnsRecordSet: rs,
		NewDnsRecordSet: nrs}).Do()
	resp("dnsRecordSets.update", op, err, &got)
	if l, err := c.Services.DnsRecordSets.List(svc).ConsumerNetwork(nw).Zone("zone-a").Do(); err != nil || len(l.DnsRecordSets) != 1 ||
		l.DnsRecordSets[0].Data[0] != "10.96.0.6" || l.DnsRecordSets[0].Ttl != "60s" {
		t.Errorf("dnsRecordSets.list after update = %+v %v", l, err)
	}
	op, err = c.Services.DnsRecordSets.Remove(svc, &sn.RemoveDnsRecordSetRequest{ConsumerNetwork: nw, Zone: "zone-a", DnsRecordSet: nrs}).Do()
	if st := opErr("dnsRecordSets.remove", op, err); st != nil {
		t.Errorf("dnsRecordSets.remove: %+v", st)
	}
	if _, err := c.Services.DnsRecordSets.Get(svc).ConsumerNetwork(nw).Zone("zone-a").Domain("db.example.com.").Type("A").Do(); err == nil {
		t.Errorf("dnsRecordSets.get after remove found it")
	}
	op, err = c.Services.DnsZones.Remove(svc, &sn.RemoveDnsZoneRequest{ConsumerNetwork: nw, Name: "zone-a"}).Do()
	if st := opErr("dnsZones.remove", op, err); st != nil {
		t.Errorf("dnsZones.remove: %+v", st)
	}
	if l, err := c.Services.Projects.Global.Networks.DnsZones.List(zname).Do(); err != nil || len(l.DnsZonePairs) != 0 {
		t.Errorf("dnsZones.list after remove = %+v %v", l, err)
	}

	// roles.add: allowlisted roles only.
	if _, err := c.Services.Roles.Add(svc, &sn.AddRolesRequest{ConsumerNetwork: nw, PolicyBinding: []*sn.PolicyBinding{
		{Role: "roles/owner", Member: "user:a@example.com"}}}).Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("roles.add of roles/owner = %v, want 400", err)
	}
	var roles sn.AddRolesResponse
	op, err = c.Services.Roles.Add(svc, &sn.AddRolesRequest{ConsumerNetwork: nw, PolicyBinding: []*sn.PolicyBinding{
		{Role: "roles/dns.admin", Member: "serviceAccount:p@app.gserviceaccount.com"}}}).Do()
	resp("roles.add", op, err, &roles)
	if len(roles.PolicyBinding) != 1 || roles.PolicyBinding[0].Role != "roles/dns.admin" {
		t.Errorf("roles.add = %+v", roles)
	}
}
