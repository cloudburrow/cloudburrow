//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	sn "google.golang.org/api/servicenetworking/v1"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestServiceNetworkingProducers2489 drives Service Networking's
// service-producer methods through Google's discovery client
// (google.golang.org/api/servicenetworking/v1) on a network of its own:
// validate (NETWORK_NOT_PEERED before the connection, then valid, and
// RANGES_EXHAUSTED for a range larger than the allocation);
// addSubnetwork (FAILED_PRECONDITION before the connection, then a /28 of
// the allocated range in the producer network, reused for the same name,
// region and length, and at a requested address); dnsZones add, get, list
// and remove; dnsRecordSets add, get, list, update and remove (a domain
// outside the zone refused); roles.add (a role off the allowlist refused,
// an allowlisted one added to the project's IAM policy, which Resource
// Manager's GetIamPolicy reads back).
func TestServiceNetworkingProducers2489(t *testing.T) {
	h := New(t)
	addr := sqlComputeEndpoint(h)
	if addr == "" {
		t.Skip("Compute Engine is not served")
	}
	h.requireLocal(addr)
	// A project of the test's own, in the project registry, whose IAM
	// policy roles.add changes.
	// Resource Manager as the sql shard's SQL_RESOURCEMANAGER: RESOURCEMANAGER
	// alone is exported only where Compute Engine is not, so this ran in no
	// shard (main CI 47605371460).
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	project := iamProject(t, h, "snp")
	c := snClient(t, addr)
	suffix := time.Now().UnixNano() % 1e6
	network, rng := fmt.Sprintf("snp-%d", suffix), fmt.Sprintf("snp-r-%d", suffix)
	unconnectedRange(t, addr, project, network, rng, "10.235.0.0")
	num := strconv.FormatInt(resource.ProjectNumber(project), 10)
	nw := "projects/" + num + "/global/networks/" + network
	const svc = snParent
	opErr := func(op *sn.Operation, err error) *sn.Status {
		t.Helper()
		if err != nil {
			return &sn.Status{Code: 3, Message: err.Error()}
		}
		for !op.Done {
			if op, err = c.Operations.Get(op.Name).Do(); err != nil {
				t.Fatal(err)
			}
		}
		return op.Error
	}
	done := func(what string, op *sn.Operation, err error, v any) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for !op.Done {
			if op, err = c.Operations.Get(op.Name).Do(); err != nil {
				t.Fatal(err)
			}
		}
		if op.Error != nil {
			t.Fatalf("%s: %+v", what, op.Error)
		}
		if v != nil {
			if err := json.Unmarshal(op.Response, v); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	addSub := func(name, at string) (*sn.Operation, error) {
		return c.Services.AddSubnetwork(svc+"/projects/123456", &sn.AddSubnetworkRequest{Consumer: "projects/" + num, ConsumerNetwork: nw,
			Region: "us-central1", Subnetwork: name, IpPrefixLength: 28, RequestedAddress: at}).Do()
	}

	v, err := c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, ValidateNetwork: true}).Do()
	if err != nil || v.IsValid || v.ValidationError != "NETWORK_NOT_PEERED" {
		t.Errorf("validate before the connection = %+v %v, want NETWORK_NOT_PEERED", v, err)
	}
	if st := opErr(addSub("sub-a", "")); st == nil || st.Code != 9 {
		t.Errorf("addSubnetwork before the connection: %+v, want FAILED_PRECONDITION", st)
	}
	psaConnect(t, addr, project, network, rng)

	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, ValidateNetwork: true,
		RangeReservation: &sn.RangeReservation{IpPrefixLength: 28}}).Do()
	if err != nil || !v.IsValid {
		t.Errorf("validate a /28 = %+v %v", v, err)
	}
	v, err = c.Services.Validate(svc, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: nw, RangeReservation: &sn.RangeReservation{IpPrefixLength: 20}}).Do()
	if err != nil || v.IsValid || v.ValidationError != "RANGES_EXHAUSTED" {
		t.Errorf("validate a /20 in a /24 = %+v %v, want RANGES_EXHAUSTED", v, err)
	}

	var a, again, b sn.Subnetwork
	op, err := addSub("sub-a", "")
	done("addSubnetwork", op, err, &a)
	if a.IpCidrRange != "10.235.0.0/28" || a.Region != "us-central1" || !strings.HasSuffix(a.Network, "/global/networks/servicenetworking") {
		t.Errorf("addSubnetwork = %+v", a)
	}
	op, err = addSub("sub-a", "")
	done("addSubnetwork again", op, err, &again)
	if again.IpCidrRange != a.IpCidrRange {
		t.Errorf("addSubnetwork with the same name, region and length = %+v, want %s", again, a.IpCidrRange)
	}
	op, err = addSub("sub-b", "10.235.0.128")
	done("addSubnetwork at a requested address", op, err, &b)
	if b.IpCidrRange != "10.235.0.128/28" {
		t.Errorf("addSubnetwork at 10.235.0.128 = %+v", b)
	}
	if st := opErr(addSub("sub-c", "10.235.0.0")); st == nil || st.Code != 9 {
		t.Errorf("addSubnetwork on a taken block: %+v, want FAILED_PRECONDITION", st)
	}

	zone := fmt.Sprintf("snp-z-%d", suffix)
	dnsSuffix := fmt.Sprintf("snp%d.example.com.", suffix)
	var pair sn.AddDnsZoneResponse
	op, err = c.Services.DnsZones.Add(svc, &sn.AddDnsZoneRequest{ConsumerNetwork: nw, Name: zone, DnsSuffix: dnsSuffix}).Do()
	done("dnsZones.add", op, err, &pair)
	if pair.ProducerPrivateZone == nil || pair.ConsumerPeeringZone == nil || pair.ConsumerPeeringZone.DnsSuffix != dnsSuffix {
		t.Errorf("dnsZones.add = %+v", pair)
	}
	parent := svc + "/" + nw
	if g, err := c.Services.Projects.Global.Networks.DnsZones.Get(parent + "/dnsZones/" + zone).Do(); err != nil || g.ProducerPrivateZone.Name != zone {
		t.Errorf("dnsZones.get = %+v %v", g, err)
	}
	if l, err := c.Services.Projects.Global.Networks.DnsZones.List(parent).Do(); err != nil || len(l.DnsZonePairs) != 1 {
		t.Errorf("dnsZones.list = %+v %v", l, err)
	}

	rs := &sn.DnsRecordSet{Domain: "db." + dnsSuffix, Type: "A", Ttl: "300s", Data: []string{"10.235.0.5"}}
	out := &sn.DnsRecordSet{Domain: "db.elsewhere.com.", Type: "A", Ttl: "300s", Data: []string{"10.235.0.5"}}
	if st := opErr(c.Services.DnsRecordSets.Add(svc, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone, DnsRecordSet: out}).Do()); st == nil {
		t.Errorf("dnsRecordSets.add outside the zone's suffix accepted")
	}
	op, err = c.Services.DnsRecordSets.Add(svc, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone, DnsRecordSet: rs}).Do()
	done("dnsRecordSets.add", op, err, nil)
	if g, err := c.Services.DnsRecordSets.Get(svc).ConsumerNetwork(nw).Zone(zone).Domain(rs.Domain).Type("A").Do(); err != nil || len(g.Data) != 1 ||
		g.Data[0] != "10.235.0.5" {
		t.Errorf("dnsRecordSets.get = %+v %v", g, err)
	}
	nrs := &sn.DnsRecordSet{Domain: rs.Domain, Type: "A", Ttl: "60s", Data: []string{"10.235.0.6"}}
	op, err = c.Services.DnsRecordSets.Update(svc, &sn.UpdateDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone, ExistingDnsRecordSet: rs,
		NewDnsRecordSet: nrs}).Do()
	done("dnsRecordSets.update", op, err, nil)
	if l, err := c.Services.DnsRecordSets.List(svc).ConsumerNetwork(nw).Zone(zone).Do(); err != nil || len(l.DnsRecordSets) != 1 ||
		l.DnsRecordSets[0].Data[0] != "10.235.0.6" {
		t.Errorf("dnsRecordSets.list after update = %+v %v", l, err)
	}
	op, err = c.Services.DnsRecordSets.Remove(svc, &sn.RemoveDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone, DnsRecordSet: nrs}).Do()
	done("dnsRecordSets.remove", op, err, nil)
	op, err = c.Services.DnsZones.Remove(svc, &sn.RemoveDnsZoneRequest{ConsumerNetwork: nw, Name: zone}).Do()
	done("dnsZones.remove", op, err, nil)
	if l, err := c.Services.Projects.Global.Networks.DnsZones.List(parent).Do(); err != nil || len(l.DnsZonePairs) != 0 {
		t.Errorf("dnsZones.list after remove = %+v %v", l, err)
	}

	if _, err := c.Services.Roles.Add(svc, &sn.AddRolesRequest{ConsumerNetwork: nw, PolicyBinding: []*sn.PolicyBinding{
		{Role: "roles/owner", Member: "user:a@example.com"}}}).Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("roles.add of roles/owner = %v, want 400", err)
	}
	var roles sn.AddRolesResponse
	op, err = c.Services.Roles.Add(svc, &sn.AddRolesRequest{ConsumerNetwork: nw, PolicyBinding: []*sn.PolicyBinding{
		{Role: "roles/monitoring.viewer", Member: "serviceAccount:snp@" + project + ".iam.gserviceaccount.com"}}}).Do()
	done("roles.add", op, err, &roles)
	if len(roles.PolicyBinding) != 1 || roles.PolicyBinding[0].Role != "roles/monitoring.viewer" {
		t.Errorf("roles.add = %+v", roles)
	}
	pol, err := rmProjects(t, h).GetIamPolicy(h.Context(), &iampb.GetIamPolicyRequest{Resource: "projects/" + project})
	if err != nil || !strings.Contains(rolesOf(pol)["roles/monitoring.viewer"], "serviceAccount:snp@"+project+".iam.gserviceaccount.com") {
		t.Errorf("the project's policy after roles.add = %v %v", rolesOf(pol), err)
	}
}
