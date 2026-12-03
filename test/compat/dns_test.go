//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// EnvCloudDNS is the host address of Cloud DNS's own DNS server (#2350),
// UDP and TCP: its public zones answered authoritatively. The API itself is
// on the Compute Engine port (EnvCompute) under /dns/v1/.
const EnvCloudDNS = "CLOUDBURROW_TEST_CLOUDDNS"

// dnsClient is the official google.golang.org/api/dns/v1 client, at the
// Compute Engine port, without credentials.
func dnsClient(t *testing.T, h *Harness) *dnsv1.Service {
	t.Helper()
	return dnsServiceAt(t, h.Endpoint(EnvCompute)) // skips without it
}

// dnsServiceAt is the dns/v1 client of the Compute Engine port addr
// (Cloud DNS is served there), never Google's.
func dnsServiceAt(t *testing.T, addr string) *dnsv1.Service {
	t.Helper()
	if addr == "" {
		t.Fatal("no Compute Engine endpoint for Cloud DNS")
	}
	svc, err := dnsv1.NewService(context.Background(), option.WithEndpoint("http://"+addr+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func dnsErr(err error) (int, string) {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		if len(ge.Errors) > 0 {
			return ge.Code, ge.Errors[0].Reason
		}
		return ge.Code, ""
	}
	return 0, ""
}

// dnsSuffix is a per-run suffix for zone names and DNS names.
func dnsSuffix() string { return fmt.Sprintf("%d", time.Now().UnixNano()%1e7) }

// dnsDeleteZone empties a zone of every record set but its apex NS and
// SOA, then deletes it: the cleanup of every test here.
func dnsDeleteZone(svc *dnsv1.Service, project, zone string) {
	list, err := svc.ResourceRecordSets.List(project, zone).Do()
	if err != nil {
		return
	}
	mz, err := svc.ManagedZones.Get(project, zone).Do()
	if err != nil {
		return
	}
	for _, r := range list.Rrsets {
		if strings.EqualFold(r.Name, mz.DnsName) && (r.Type == "NS" || r.Type == "SOA") {
			continue
		}
		_, _ = svc.ResourceRecordSets.Delete(project, zone, r.Name, r.Type).Do()
	}
	_ = svc.ManagedZones.Delete(project, zone).Do()
}

// TestCloudDNSThroughTheGoClient (#2350), the official dns/v1 client: a
// public zone made with its NS and SOA and change 0; record sets of every
// standard type through changes and the resourceRecordSets API; a change
// that fails as a whole when one deletion does not match exactly (412
// conditionNotMet) or names nothing (404); the documented refusals
// (alreadyExists, containerNotEmpty, cnameResourceRecordSetConflict,
// invalidZoneApex, invalidRecordCount, recordTypeDisallowedAtZoneApex,
// wildcardNotAllowed, managedZoneDnsNameNotAvailable); a private zone bound
// to a network whose URL comes back as Compute Engine's; patch as an
// operation; paging; and the later rounds' 501.
// covers: dns.managedZones.create, dns.managedZones.get, dns.managedZones.list, dns.managedZones.patch, dns.managedZones.update, dns.managedZones.delete, dns.changes.create, dns.changes.get, dns.changes.list, dns.resourceRecordSets.create, dns.resourceRecordSets.get, dns.resourceRecordSets.list, dns.resourceRecordSets.patch, dns.resourceRecordSets.delete, dns.managedZoneOperations.get, dns.managedZoneOperations.list, dns.projects.get
func TestCloudDNSThroughTheGoClient(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	p := h.Project()
	sfx := dnsSuffix()
	pub, priv := "ct-pub-"+sfx, "ct-priv-"+sfx
	domain := "ct" + sfx + ".example.com."
	netName := "ct-dnsnet-" + sfx
	nets, err := computeapi.NewNetworksRESTClient(context.Background(), computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dnsDeleteZone(svc, p, pub)
		dnsDeleteZone(svc, p, priv)
		if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: p, Network: netName}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	op, err := nets.Insert(context.Background(), &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(netName), AutoCreateSubnetworks: proto.Bool(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}

	if pr, err := svc.Projects.Get(p).Do(); err != nil || pr.Id != p || pr.Quota == nil || pr.Quota.ManagedZones <= 0 {
		t.Fatalf("projects.get: %+v %v", pr, err)
	}
	z, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pub, DnsName: domain, Description: "compat", Labels: map[string]string{"env": "ct"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if z.Visibility != "public" || len(z.NameServers) != 4 || z.Id == 0 || z.Kind != "dns#managedZone" {
		t.Fatalf("zone: %+v", z)
	}
	rr, err := svc.ResourceRecordSets.List(p, pub).Do()
	if err != nil || len(rr.Rrsets) != 2 || rr.Rrsets[0].Type != "NS" || rr.Rrsets[1].Type != "SOA" {
		t.Fatalf("apex: %+v %v", rr, err)
	}
	if ch, err := svc.Changes.Get(p, pub, "0").Do(); err != nil || len(ch.Additions) != 2 || ch.Status != "done" {
		t.Fatalf("change 0: %+v %v", ch, err)
	}
	www := &dnsv1.ResourceRecordSet{Name: "www." + domain, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1", "192.0.2.2"}}
	if ch, err := svc.Changes.Create(p, pub, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{www}}).Do(); err != nil || ch.Status != "done" || ch.Id != "1" {
		t.Fatalf("change 1: %+v %v", ch, err)
	}
	for _, c := range []struct {
		name       string
		adds, dels []*dnsv1.ResourceRecordSet
		code       int
		reason     string
	}{
		{"an existing record set again", []*dnsv1.ResourceRecordSet{www}, nil, 409, "alreadyExists"},
		{"a deletion whose TTL differs", nil, []*dnsv1.ResourceRecordSet{{Name: www.Name, Type: "A", Ttl: 60, Rrdatas: www.Rrdatas}}, 412, "conditionNotMet"},
		{"a deletion with one record of two, beside a valid addition",
			[]*dnsv1.ResourceRecordSet{{Name: "new." + domain, Type: "A", Ttl: 60, Rrdatas: []string{"192.0.2.9"}}},
			[]*dnsv1.ResourceRecordSet{{Name: www.Name, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}}, 412, "conditionNotMet"},
		{"a deletion of nothing", nil, []*dnsv1.ResourceRecordSet{{Name: "none." + domain, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}}, 404, "notFound"},
		{"a CNAME beside an A", []*dnsv1.ResourceRecordSet{{Name: www.Name, Type: "CNAME", Ttl: 300, Rrdatas: []string{"x.example.net."}}}, nil, 400, "cnameResourceRecordSetConflict"},
		{"a CNAME at the apex", []*dnsv1.ResourceRecordSet{{Name: domain, Type: "CNAME", Ttl: 300, Rrdatas: []string{"x.example.net."}}}, nil, 400, "recordTypeDisallowedAtZoneApex"},
		{"two CNAME records", []*dnsv1.ResourceRecordSet{{Name: "c." + domain, Type: "CNAME", Ttl: 300, Rrdatas: []string{"a.example.net.", "b.example.net."}}}, nil, 400, "invalidRecordCount"},
		{"an SOA below the apex", []*dnsv1.ResourceRecordSet{{Name: "s." + domain, Type: "SOA", Ttl: 300, Rrdatas: []string{"ns. host. 1 2 3 4 5"}}}, nil, 400, "invalidZoneApex"},
		{"a wildcard NS", []*dnsv1.ResourceRecordSet{{Name: "*." + domain, Type: "NS", Ttl: 300, Rrdatas: []string{"ns.example.net."}}}, nil, 400, "wildcardNotAllowed"},
		{"a malformed A", []*dnsv1.ResourceRecordSet{{Name: "b." + domain, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2"}}}, nil, 400, "invalid"},
		{"a name outside the zone", []*dnsv1.ResourceRecordSet{{Name: "www.example.org.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}}}, nil, 400, "invalid"},
	} {
		_, err := svc.Changes.Create(p, pub, &dnsv1.Change{Additions: c.adds, Deletions: c.dels}).Do()
		if code, reason := dnsErr(err); code != c.code || reason != c.reason {
			t.Errorf("%s: %d %s (%v); want %d %s", c.name, code, reason, err, c.code, c.reason)
		}
	}
	if _, err := svc.ResourceRecordSets.Get(p, pub, "new."+domain, "A").Do(); func() int { c, _ := dnsErr(err); return c }() != 404 {
		t.Errorf("the failed change's addition was applied: %v", err)
	}
	// Every standard type, through resourceRecordSets.create.
	for _, r := range []*dnsv1.ResourceRecordSet{
		{Name: "v6." + domain, Type: "AAAA", Rrdatas: []string{"2001:db8::1"}},
		{Name: domain, Type: "CAA", Rrdatas: []string{`0 issue "letsencrypt.org"`}},
		{Name: "alias." + domain, Type: "CNAME", Rrdatas: []string{"www." + domain}},
		{Name: "child." + domain, Type: "DS", Rrdatas: []string{"60485 5 1 2BB183AF5F22588179A53B0A98631FAD1A292118"}},
		{Name: "h." + domain, Type: "HTTPS", Rrdatas: []string{`1 . alpn="h2"`}},
		{Name: "ipsec." + domain, Type: "IPSECKEY", Rrdatas: []string{"10 1 2 192.0.2.38 AQNRU3mG7TVTO2BkR47usntb102uFJtugbo6BSGvgqt4AQ=="}},
		{Name: domain, Type: "MX", Rrdatas: []string{"10 mail." + domain}},
		{Name: "naptr." + domain, Type: "NAPTR", Rrdatas: []string{`100 10 "U" "E2U+sip" "!^.*$!sip:info@example.com!" .`}},
		{Name: "child." + domain, Type: "NS", Rrdatas: []string{"ns1.example.net."}},
		{Name: "ptr." + domain, Type: "PTR", Rrdatas: []string{"www." + domain}},
		{Name: domain, Type: "SPF", Rrdatas: []string{`"v=spf1 -all"`}},
		{Name: "_sip._tcp." + domain, Type: "SRV", Rrdatas: []string{"0 5 5060 sip." + domain}},
		{Name: "ssh." + domain, Type: "SSHFP", Rrdatas: []string{"2 1 123456789abcdef67890123456789abcdef67890"}},
		{Name: "svc." + domain, Type: "SVCB", Rrdatas: []string{"1 svc.example.net."}},
		{Name: "_443._tcp." + domain, Type: "TLSA", Rrdatas: []string{"3 1 1 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},
		{Name: domain, Type: "TXT", Rrdatas: []string{`"hello world"`}},
		{Name: "*.wild." + domain, Type: "A", Rrdatas: []string{"192.0.2.77"}},
	} {
		r.Ttl = 300
		if _, err := svc.ResourceRecordSets.Create(p, pub, r).Do(); err != nil {
			t.Errorf("%s %s: %v", r.Type, r.Name, err)
		}
	}
	if r, err := svc.ResourceRecordSets.Patch(p, pub, www.Name, "A", &dnsv1.ResourceRecordSet{Ttl: 60}).Do(); err != nil || r.Ttl != 60 || len(r.Rrdatas) != 2 {
		t.Fatalf("patch: %+v %v", r, err)
	}
	if got, err := svc.ResourceRecordSets.List(p, pub).Name(domain).Type("MX").Do(); err != nil || len(got.Rrsets) != 1 {
		t.Errorf("list by name and type: %+v %v", got, err)
	}
	paged := 0
	for tok := ""; ; {
		page, err := svc.ResourceRecordSets.List(p, pub).MaxResults(4).PageToken(tok).Do()
		if err != nil {
			t.Fatal(err)
		}
		paged += len(page.Rrsets)
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	if paged != 3+17 {
		t.Errorf("%d record sets paged; want 20", paged)
	}
	if desc, err := svc.Changes.List(p, pub).SortOrder("descending").MaxResults(1).Do(); err != nil || len(desc.Changes) != 1 || desc.NextPageToken == "" ||
		desc.Changes[0].Additions[0].Ttl != 60 {
		t.Errorf("changes, newest first: %+v %v", desc, err)
	}
	if err := svc.ManagedZones.Delete(p, pub).Do(); func() string { _, r := dnsErr(err); return r }() != "containerNotEmpty" {
		t.Errorf("deleting a zone with record sets: %v", err)
	}
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pub, DnsName: "other." + domain, Description: ""}).Do(); func() int { c, _ := dnsErr(err); return c }() != 409 {
		t.Errorf("a zone name again: %v", err)
	}

	// A private zone on the network; the same DNS name on the same network
	// is refused.
	pz, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: priv, DnsName: "corp" + sfx + ".internal.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{
			{NetworkUrl: "projects/" + p + "/global/networks/" + netName}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got := pz.PrivateVisibilityConfig.Networks[0].NetworkUrl; got != "https://www.googleapis.com/compute/v1/projects/"+p+"/global/networks/"+netName {
		t.Errorf("network URL: %q", got)
	}
	_, err = svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: priv + "-2", DnsName: "corp" + sfx + ".internal.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: netName}}}}).Do()
	if _, r := dnsErr(err); r != "managedZoneDnsNameNotAvailable" {
		t.Errorf("an overlapping private zone: %v", err)
	}
	_, err = svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: priv + "-3", DnsName: "x" + sfx + ".internal.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "no-such-net-" + sfx}}}}).Do()
	if c, _ := dnsErr(err); c != 400 {
		t.Errorf("a network that does not exist: %v", err)
	}
	upd, err := svc.ManagedZones.Patch(p, priv, &dnsv1.ManagedZone{Description: "patched"}).Do()
	if err != nil || upd.Type != "update" || upd.Status != "done" || upd.ZoneContext.NewValue.Description != "patched" {
		t.Fatalf("patch: %+v %v", upd, err)
	}
	if got, err := svc.ManagedZoneOperations.Get(p, priv, upd.Id).Do(); err != nil || got.Id != upd.Id {
		t.Errorf("operation: %+v %v", got, err)
	}
	if ops, err := svc.ManagedZoneOperations.List(p, priv).Do(); err != nil || len(ops.Operations) != 1 {
		t.Errorf("operations: %+v %v", ops, err)
	}
	full, _ := svc.ManagedZones.Get(p, priv).Do()
	full.Description = "updated"
	if _, err := svc.ManagedZones.Update(p, priv, full).Do(); err != nil {
		t.Errorf("update: %v", err)
	}
	if list, err := svc.ManagedZones.List(p).DnsName("corp" + sfx + ".internal.").Do(); err != nil || len(list.ManagedZones) != 1 ||
		list.ManagedZones[0].Description != "updated" {
		t.Errorf("list by DNS name: %+v %v", list, err)
	}
	// Round 2 serves policies and response policies
	// (TestCloudDNSPoliciesThroughTheGoClient2350); round 3 DNSSEC, and an
	// unsigned zone has no keys.
	if _, err := svc.Policies.List(p).Do(); err != nil {
		t.Errorf("policies: %v", err)
	}
	if _, err := svc.ResponsePolicies.List(p).Do(); err != nil {
		t.Errorf("response policies: %v", err)
	}
	if keys, err := svc.DnsKeys.List(p, pub).Do(); err != nil || len(keys.DnsKeys) != 0 {
		t.Errorf("an unsigned zone's DNS keys: %+v %v", keys, err)
	}
}

// TestCloudDNSAuthoritativeServer (#2350): a public zone's records are
// answered authoritatively on the instance's Cloud DNS port, by dig over
// UDP and TCP: an A, a CNAME followed in the zone, a wildcard, NXDOMAIN
// with the SOA, a delegation's referral, and a change seen at once.
func TestCloudDNSAuthoritativeServer(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	server := h.Endpoint(EnvCloudDNS)
	dig, err := exec.LookPath("dig")
	if err != nil {
		t.Skip("dig is required")
	}
	host, port, _ := strings.Cut(server, ":")
	p := h.Project()
	sfx := dnsSuffix()
	zone, domain := "ct-auth-"+sfx, "auth"+sfx+".example.com."
	t.Cleanup(func() { dnsDeleteZone(svc, p, zone) })
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zone, DnsName: domain, Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Changes.Create(p, zone, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
		{Name: "www." + domain, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.10"}},
		{Name: "alias." + domain, Type: "CNAME", Ttl: 300, Rrdatas: []string{"www." + domain}},
		{Name: "*.wild." + domain, Type: "TXT", Ttl: 300, Rrdatas: []string{`"wild"`}},
		{Name: "sub." + domain, Type: "NS", Ttl: 300, Rrdatas: []string{"ns1.sub." + domain}},
		{Name: "ns1.sub." + domain, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.53"}},
	}}).Do(); err != nil {
		t.Fatal(err)
	}
	q := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(dig, append([]string{"@" + host, "-p", port, "+time=3", "+tries=1"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("dig %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	for _, proto := range []string{"+notcp", "+tcp"} {
		out := q(proto, "www."+domain, "A")
		if !strings.Contains(out, "status: NOERROR") || !strings.Contains(out, " aa") || !strings.Contains(out, "192.0.2.10") {
			t.Errorf("dig %s www: %s", proto, out)
		}
	}
	if out := q("+short", "alias."+domain, "A"); !strings.Contains(out, "www."+domain) || !strings.Contains(out, "192.0.2.10") {
		t.Errorf("CNAME: %s", out)
	}
	if out := q("+short", "x.wild."+domain, "TXT"); !strings.Contains(out, `"wild"`) {
		t.Errorf("wildcard: %s", out)
	}
	if out := q("nope."+domain, "A"); !strings.Contains(out, "status: NXDOMAIN") || !strings.Contains(out, "SOA") {
		t.Errorf("NXDOMAIN: %s", out)
	}
	if out := q("host.sub."+domain, "A"); !strings.Contains(out, "AUTHORITY SECTION") || !strings.Contains(out, "ns1.sub."+domain) || strings.Contains(out, " aa ") {
		t.Errorf("referral: %s", out)
	}
	if out := q("www.not-ours-" + sfx + ".example.org"); !strings.Contains(out, "status: REFUSED") {
		t.Errorf("a name outside every zone: %s", out)
	}
	if _, err := svc.ResourceRecordSets.Patch(p, zone, "www."+domain, "A", &dnsv1.ResourceRecordSet{Rrdatas: []string{"192.0.2.11"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if out := q("+short", "www."+domain, "A"); strings.TrimSpace(out) != "192.0.2.11" {
		t.Errorf("after the change: %q", out)
	}
	// The Go client's view: the answer is authoritative and the SOA's
	// serial is the API's.
	m := new(mdns.Msg)
	m.SetQuestion(domain, mdns.TypeSOA)
	resp, _, err := (&mdns.Client{Net: "tcp", Timeout: 3 * time.Second}).Exchange(m, server)
	if err != nil || !resp.Authoritative || len(resp.Answer) != 1 || resp.Answer[0].(*mdns.SOA).Serial != 1 {
		t.Errorf("SOA: %v %v", resp, err)
	}
}

// TestGcloudDNS (#2350): gcloud dns, through gcloud-setup's dns override
// alone: managed-zones create (public, and private on a network),
// describe, list, update and delete; record-sets create, list, describe,
// update and delete; record-sets transaction start, add, remove and
// execute, whose SOA serial bump the API applies; the official client reads
// back what gcloud made.
func TestGcloudDNS(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	if conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name)); !strings.Contains(string(conf), "dns = http://") {
		t.Fatalf("the configuration has no dns override:\n%s", conf)
	}
	work := t.TempDir()
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Dir = work
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	sfx := dnsSuffix()
	zone, priv, net := "gc-zone-"+sfx, "gc-priv-"+sfx, "gc-dnsnet-"+sfx
	domain := "gc" + sfx + ".example.com."
	t.Cleanup(func() {
		dnsDeleteZone(svc, p, zone)
		dnsDeleteZone(svc, p, priv)
		_, _ = run("compute", "networks", "delete", net)
	})
	gc("dns", "managed-zones", "create", zone, "--dns-name", domain, "--description", "made by gcloud", "--labels", "team=a")
	if out := gc("dns", "managed-zones", "describe", zone, "--format=value(dnsName,visibility,description)"); !strings.Contains(out, domain) ||
		!strings.Contains(out, "public") {
		t.Errorf("describe: %q", out)
	}
	if out := gc("dns", "managed-zones", "list", "--format=value(name)"); !strings.Contains(out, zone) {
		t.Errorf("list: %q", out)
	}
	gc("dns", "managed-zones", "update", zone, "--description", "changed")
	if mz, err := svc.ManagedZones.Get(p, zone).Do(); err != nil || mz.Description != "changed" || mz.Labels["team"] != "a" {
		t.Errorf("after update: %+v %v", mz, err)
	}

	gc("dns", "record-sets", "create", "www."+domain, "--zone", zone, "--type", "A", "--ttl", "300", "--rrdatas", "192.0.2.1,192.0.2.2")
	if out := gc("dns", "record-sets", "describe", "www."+domain, "--zone", zone, "--type", "A", "--format=value(ttl,rrdatas)"); !strings.Contains(out, "300") ||
		!strings.Contains(out, "192.0.2.2") {
		t.Errorf("record-sets describe: %q", out)
	}
	gc("dns", "record-sets", "update", "www."+domain, "--zone", zone, "--type", "A", "--ttl", "60", "--rrdatas", "192.0.2.3")
	if r, err := svc.ResourceRecordSets.Get(p, zone, "www."+domain, "A").Do(); err != nil || r.Ttl != 60 || len(r.Rrdatas) != 1 || r.Rrdatas[0] != "192.0.2.3" {
		t.Errorf("after record-sets update: %+v %v", r, err)
	}
	if out := gc("dns", "record-sets", "list", "--zone", zone, "--format=value(name,type)"); !strings.Contains(out, "www."+domain) || !strings.Contains(out, "SOA") {
		t.Errorf("record-sets list: %q", out)
	}

	// A transaction: the SOA serial goes from 1 to 2 in the same change.
	tx := filepath.Join(work, "transaction.yaml")
	gc("dns", "record-sets", "transaction", "start", "--zone", zone, "--transaction-file", tx)
	gc("dns", "record-sets", "transaction", "add", "--zone", zone, "--transaction-file", tx, "--name", "mail."+domain, "--type", "MX", "--ttl", "300", "10 mx1."+domain)
	gc("dns", "record-sets", "transaction", "remove", "--zone", zone, "--transaction-file", tx, "--name", "www."+domain, "--type", "A", "--ttl", "60", "192.0.2.3")
	gc("dns", "record-sets", "transaction", "execute", "--zone", zone, "--transaction-file", tx)
	if _, err := svc.ResourceRecordSets.Get(p, zone, "mail."+domain, "MX").Do(); err != nil {
		t.Errorf("the transaction's MX: %v", err)
	}
	if _, err := svc.ResourceRecordSets.Get(p, zone, "www."+domain, "A").Do(); func() int { c, _ := dnsErr(err); return c }() != 404 {
		t.Errorf("the transaction's removal: %v", err)
	}
	if soa, err := svc.ResourceRecordSets.Get(p, zone, domain, "SOA").Do(); err != nil || !strings.Contains(soa.Rrdatas[0], " 2 21600 ") {
		t.Errorf("the SOA after the transaction: %+v %v", soa, err)
	}
	// A transaction whose removal does not match fails whole. gcloud's
	// transaction remove looks the record set up first and refuses one
	// that does not match; the file, edited after, carries the mismatch
	// to the API, which refuses the whole change (412 conditionNotMet).
	gc("dns", "record-sets", "transaction", "start", "--zone", zone, "--transaction-file", tx+".2")
	gc("dns", "record-sets", "transaction", "add", "--zone", zone, "--transaction-file", tx+".2", "--name", "x."+domain, "--type", "A", "--ttl", "300", "192.0.2.9")
	if out, err := run("dns", "record-sets", "transaction", "remove", "--zone", zone, "--transaction-file", tx+".2", "--name", "mail."+domain, "--type", "MX", "--ttl", "999", "10 mx1."+domain); err == nil ||
		!strings.Contains(out, "Record to be removed does not exist") {
		t.Errorf("transaction remove of a record set that does not match = %v:\n%s", err, out)
	}
	gc("dns", "record-sets", "transaction", "remove", "--zone", zone, "--transaction-file", tx+".2", "--name", "mail."+domain, "--type", "MX", "--ttl", "300", "10 mx1."+domain)
	b, err := os.ReadFile(tx + ".2")
	if err != nil {
		t.Fatal(err)
	}
	head, deletions, ok := strings.Cut(string(b), "deletions:")
	if !ok || !strings.Contains(deletions, "ttl: 300") {
		t.Fatalf("the transaction file has no deletion of TTL 300:\n%s", b)
	}
	if err := os.WriteFile(tx+".2", []byte(head+"deletions:"+strings.Replace(deletions, "ttl: 300", "ttl: 999", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run("dns", "record-sets", "transaction", "execute", "--zone", zone, "--transaction-file", tx+".2"); err == nil {
		t.Errorf("a transaction with a mismatched removal succeeded:\n%s", out)
	} else if !strings.Contains(out, "412") && !strings.Contains(out, "conditionNotMet") {
		t.Errorf("a transaction with a mismatched removal failed otherwise than conditionNotMet:\n%s", out)
	}
	if _, err := svc.ResourceRecordSets.Get(p, zone, "x."+domain, "A").Do(); func() int { c, _ := dnsErr(err); return c }() != 404 {
		t.Errorf("the failed transaction's addition was applied: %v", err)
	}
	gc("dns", "record-sets", "delete", "mail."+domain, "--zone", zone, "--type", "MX")
	if out, err := run("dns", "managed-zones", "delete", zone); err != nil {
		t.Errorf("managed-zones delete: %v\n%s", err, out)
	}

	// A private zone on a network.
	gc("compute", "networks", "create", net, "--subnet-mode", "custom")
	gc("dns", "managed-zones", "create", priv, "--dns-name", "corp"+sfx+".internal.", "--description", "", "--visibility", "private", "--networks", net)
	if mz, err := svc.ManagedZones.Get(p, priv).Do(); err != nil || mz.Visibility != "private" || mz.PrivateVisibilityConfig == nil ||
		len(mz.PrivateVisibilityConfig.Networks) != 1 || !strings.HasSuffix(mz.PrivateVisibilityConfig.Networks[0].NetworkUrl, "/global/networks/"+net) {
		t.Errorf("the private zone: %+v %v", mz, err)
	}
	gc("dns", "managed-zones", "delete", priv)
}

// TestTerraformDNS (#2350): google_dns_managed_zone (public, and private on
// a google_compute_network) and google_dns_record_set apply, read back
// through the official client, plan clean, update in place and destroy.
func TestTerraformDNS(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	m := newTFModule(t)
	sfx := dnsSuffix()
	domain := "tf" + sfx + ".example.com."
	conf := func(ip string, ttl int, desc string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = "tf-dnsnet-%[2]s"
  auto_create_subnetworks = false
}

resource "google_dns_managed_zone" "pub" {
  project     = %[1]q
  name        = "tf-pub-%[2]s"
  dns_name    = %[3]q
  description = %[6]q
  labels      = { team = "a" }
}

resource "google_dns_managed_zone" "priv" {
  project    = %[1]q
  name       = "tf-priv-%[2]s"
  dns_name   = "corp%[2]s.internal."
  visibility = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.n.id
    }
  }
}

resource "google_dns_record_set" "www" {
  project      = %[1]q
  managed_zone = google_dns_managed_zone.pub.name
  name         = "www.%[3]s"
  type         = "A"
  ttl          = %[5]d
  rrdatas      = [%[4]q]
}

resource "google_dns_record_set" "txt" {
  project      = %[1]q
  managed_zone = google_dns_managed_zone.pub.name
  name         = google_dns_managed_zone.pub.dns_name
  type         = "TXT"
  ttl          = 300
  rrdatas      = ["\"v=spf1 -all\""]
}

resource "google_dns_record_set" "db" {
  project      = %[1]q
  managed_zone = google_dns_managed_zone.priv.name
  name         = "db.corp%[2]s.internal."
  type         = "A"
  ttl          = 30
  rrdatas      = ["10.0.0.7"]
}
`, m.project, sfx, domain, ip, ttl, desc)
	}
	m.write(conf("192.0.2.1", 300, "one"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	pub, priv := "tf-pub-"+sfx, "tf-priv-"+sfx
	if mz, err := svc.ManagedZones.Get(m.project, pub).Do(); err != nil || mz.Description != "one" || mz.Labels["team"] != "a" {
		t.Fatalf("the public zone Terraform made: %+v %v", mz, err)
	}
	if mz, err := svc.ManagedZones.Get(m.project, priv).Do(); err != nil || mz.Visibility != "private" || len(mz.PrivateVisibilityConfig.Networks) != 1 {
		t.Fatalf("the private zone Terraform made: %+v %v", mz, err)
	}
	if r, err := svc.ResourceRecordSets.Get(m.project, pub, "www."+domain, "A").Do(); err != nil || r.Rrdatas[0] != "192.0.2.1" || r.Ttl != 300 {
		t.Fatalf("the record set Terraform made: %+v %v", r, err)
	}
	m.planClean()
	m.write(conf("192.0.2.2", 60, "two"))
	m.apply()
	if r, err := svc.ResourceRecordSets.Get(m.project, pub, "www."+domain, "A").Do(); err != nil || r.Rrdatas[0] != "192.0.2.2" || r.Ttl != 60 {
		t.Fatalf("after the update: %+v %v", r, err)
	}
	if mz, err := svc.ManagedZones.Get(m.project, pub).Do(); err != nil || mz.Description != "two" {
		t.Fatalf("the zone after the update: %+v %v", mz, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	for _, z := range []string{pub, priv} {
		if _, err := svc.ManagedZones.Get(m.project, z).Do(); func() int { c, _ := dnsErr(err); return c }() != 404 {
			t.Errorf("%s after destroy: %v", z, err)
		}
	}
}
