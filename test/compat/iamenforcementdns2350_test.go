//go:build compat

package compat

import (
	"net/http"
	"testing"

	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
)

// TestIAMEnforcementDNS2350 (#2350, round 3), with the official dns/v1
// client against an instance started with --iam-enforcement=on: without a
// role managedZones.list is a 403; DNS Reader granted on one zone
// (dns/docs/zones/iam-per-resource-zones) reads that zone and its record
// sets but not the project's zone list, another zone, or a change to the
// zone; DNS Reader on the project lists the zones but cannot create one;
// the instance's own account does.
func TestIAMEnforcementDNS2350(t *testing.T) {
	h := New(t)
	endpoint := h.Endpoint(EnvCompute)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	ctx := h.Context()
	project := iamProject(t, h, "iedns-")
	p := newIAMPrincipal(t, h, project, "iedns")
	owner, err := dnsv1.NewService(ctx, option.WithEndpoint("http://"+stripScheme(endpoint)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	as, err := dnsv1.NewService(ctx, restAs(endpoint, p.token)...)
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range []string{"granted", "other"} {
		if _, err := owner.ManagedZones.Create(project, &dnsv1.ManagedZone{Name: z, DnsName: z + ".example.com.", Description: ""}).Do(); err != nil {
			t.Fatalf("create %s as the instance's account: %v", z, err)
		}
		t.Cleanup(func() { dnsDeleteZone(owner, project, z) })
	}
	forbidden := func(what string, err error) {
		t.Helper()
		if c := dnsCode(err); c != http.StatusForbidden {
			t.Fatalf("%s = %v; want 403", what, err)
		}
	}
	_, err = as.ManagedZones.List(project).Do()
	forbidden("managedZones.list without a role", err)

	res := "projects/" + project + "/managedZones/granted"
	pol, err := owner.ManagedZones.GetIamPolicy(res, &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	pol.Bindings = append(pol.Bindings, &dnsv1.GoogleIamV1Binding{Role: "roles/dns.reader", Members: []string{"serviceAccount:" + p.email}})
	if _, err := owner.ManagedZones.SetIamPolicy(res, &dnsv1.GoogleIamV1SetIamPolicyRequest{Policy: pol}).Do(); err != nil {
		t.Fatal(err)
	}
	waitHTTPGranted(t, "managedZones.get of the zone it is granted on", func() error { _, err := as.ManagedZones.Get(project, "granted").Do(); return err })
	if _, err := as.ResourceRecordSets.List(project, "granted").Do(); err != nil {
		t.Errorf("the granted zone's record sets: %v", err)
	}
	_, err = as.ManagedZones.Get(project, "other").Do()
	forbidden("managedZones.get of another zone", err)
	_, err = as.ManagedZones.List(project).Do()
	forbidden("managedZones.list with a zone's role only", err)
	_, err = as.ResourceRecordSets.Create(project, "granted", &dnsv1.ResourceRecordSet{Name: "www.granted.example.com.", Type: "A", Ttl: 5,
		Rrdatas: []string{"192.0.2.1"}}).Do()
	forbidden("resourceRecordSets.create as a zone's DNS Reader", err)
	if tp, err := as.ManagedZones.TestIamPermissions(res, &dnsv1.GoogleIamV1TestIamPermissionsRequest{
		Permissions: []string{"dns.managedZones.get", "dns.changes.create"}}).Do(); err != nil || len(tp.Permissions) != 1 || tp.Permissions[0] != "dns.managedZones.get" {
		t.Errorf("testIamPermissions as a zone's DNS Reader: %+v %v", tp, err)
	}

	p.grant("roles/dns.reader")
	t.Cleanup(func() { p.revoke("roles/dns.reader") })
	waitHTTPGranted(t, "managedZones.list as the project's DNS Reader", func() error { _, err := as.ManagedZones.List(project).Do(); return err })
	_, err = as.ManagedZones.Create(project, &dnsv1.ManagedZone{Name: "refused", DnsName: "refused.example.com.", Description: ""}).Do()
	forbidden("managedZones.create as a DNS Reader", err)
}
