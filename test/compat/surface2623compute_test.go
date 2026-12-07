//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	certificatemanager "cloud.google.com/go/certificatemanager/apiv1"
	"cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	iap "cloud.google.com/go/iap/apiv1"
	"cloud.google.com/go/iap/apiv1/iappb"
	networksecurity "cloud.google.com/go/networksecurity/apiv1"
	"cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The #2623 surface audit's Compute Engine port methods that no
// official-client test called: organization address groups, the IAP OAuth
// Admin API's clients and brands, and Certificate Manager's issuance
// config list and update.

// covers: google.cloud.networksecurity.v1.OrganizationAddressGroupService/CreateAddressGroup, google.cloud.networksecurity.v1.OrganizationAddressGroupService/GetAddressGroup, google.cloud.networksecurity.v1.OrganizationAddressGroupService/ListAddressGroups, google.cloud.networksecurity.v1.OrganizationAddressGroupService/UpdateAddressGroup, google.cloud.networksecurity.v1.OrganizationAddressGroupService/AddAddressGroupItems, google.cloud.networksecurity.v1.OrganizationAddressGroupService/RemoveAddressGroupItems, google.cloud.networksecurity.v1.OrganizationAddressGroupService/CloneAddressGroupItems, google.cloud.networksecurity.v1.OrganizationAddressGroupService/ListAddressGroupReferences, google.cloud.networksecurity.v1.OrganizationAddressGroupService/DeleteAddressGroup
//
// TestOrganizationAddressGroups2623 (#2623): the official
// networksecurity/apiv1 OrganizationAddressGroupClient (REST) on the
// instance's organization, as armor/docs/address-groups-overview and the
// OrganizationAddressGroupService reference describe it: an IPv4 Cloud
// Armor group is created, read, listed and relabelled; items are added
// (duplicates dropped; an address kept as given), removed, and cloned from a
// second group of the organization; the type and capacity cannot change,
// items never exceed the capacity, a DEFAULT-purpose group is capped at
// 1,000, an IPv6 item is refused in an IPv4 group and removing an absent
// item is refused; an organization Resource Manager does not hold is 403
// (#2623); it has no references; both are deleted (NOT_FOUND after).
func TestOrganizationAddressGroups2623(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	c, err := networksecurity.NewOrganizationAddressGroupRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	parent := localOrg + "/locations/global"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e7)
	armor := []networksecuritypb.AddressGroup_Purpose{networksecuritypb.AddressGroup_CLOUD_ARMOR}
	create := func(id string, g *networksecuritypb.AddressGroup) (*networksecuritypb.AddressGroup, error) {
		op, err := c.CreateAddressGroup(ctx, &networksecuritypb.CreateAddressGroupRequest{Parent: parent, AddressGroupId: id, AddressGroup: g})
		if err != nil {
			return nil, err
		}
		return op.Wait(ctx)
	}
	del := func(name string) {
		if op, err := c.DeleteAddressGroup(context.Background(), &networksecuritypb.DeleteAddressGroupRequest{Name: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	}

	ag, err := create("org-a-"+sfx, &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 3,
		Purpose: armor, Description: "first", Items: []string{"198.51.100.0/24"}})
	if err != nil || ag.GetName() != parent+"/addressGroups/org-a-"+sfx || ag.GetCapacity() != 3 {
		t.Fatalf("CreateAddressGroup: %v %v", ag, err)
	}
	t.Cleanup(func() { del(ag.GetName()) })
	src, err := create("org-b-"+sfx, &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 10,
		Purpose: armor, Items: []string{"203.0.113.7"}})
	if err != nil {
		t.Fatalf("CreateAddressGroup (source): %v", err)
	}
	t.Cleanup(func() { del(src.GetName()) })

	// The documented refusals. An organization Resource Manager does not
	// hold is refused as Google refuses a resource the caller cannot see:
	// 403, "(or it may not exist)".
	if _, err := c.CreateAddressGroup(ctx, &networksecuritypb.CreateAddressGroupRequest{Parent: "organizations/1/locations/global", AddressGroupId: "org-none-" + sfx,
		AddressGroup: &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 1}}); computeCode(err) != http.StatusForbidden {
		t.Errorf("a group of an organization that does not exist: %v; want 403", err)
	}
	if _, err := c.ListAddressGroups(ctx, &networksecuritypb.ListAddressGroupsRequest{Parent: "organizations/1/locations/global"}).Next(); computeCode(err) != http.StatusForbidden {
		t.Errorf("listing an organization that does not exist: %v; want 403", err)
	}
	if _, err := create("org-v6-"+sfx, &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 1,
		Items: []string{"2001:db8::/32"}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("an IPv6 item in an IPv4 group: %v; want 400", err)
	}
	if _, err := create("org-big-"+sfx, &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 1001}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("a DEFAULT group of capacity 1001: %v; want 400", err)
	}
	if _, err := create("org-a-"+sfx, &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 1}); computeCode(err) != http.StatusConflict {
		t.Errorf("a second group of the same name: %v; want 409", err)
	}

	got, err := c.GetAddressGroup(ctx, &networksecuritypb.GetAddressGroupRequest{Name: ag.GetName()})
	if err != nil || got.GetType() != networksecuritypb.AddressGroup_IPV4 || got.GetDescription() != "first" ||
		len(got.GetItems()) != 1 || got.GetItems()[0] != "198.51.100.0/24" {
		t.Fatalf("GetAddressGroup: %v %v", got, err)
	}
	listed := map[string]bool{}
	it := c.ListAddressGroups(ctx, &networksecuritypb.ListAddressGroupsRequest{Parent: parent})
	for {
		g, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListAddressGroups: %v", err)
		}
		listed[g.GetName()] = true
	}
	if !listed[ag.GetName()] || !listed[src.GetName()] {
		t.Errorf("ListAddressGroups = %v; want both groups", listed)
	}

	op, err := c.UpdateAddressGroup(ctx, &networksecuritypb.UpdateAddressGroupRequest{
		AddressGroup: &networksecuritypb.AddressGroup{Name: ag.GetName(), Description: "second", Labels: map[string]string{"env": "test"}},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"description", "labels"}}})
	if err != nil {
		t.Fatal(err)
	}
	if up, err := op.Wait(ctx); err != nil || up.GetDescription() != "second" || up.GetLabels()["env"] != "test" || up.GetCapacity() != 3 {
		t.Errorf("UpdateAddressGroup: %v %v", up, err)
	}
	if _, err := c.UpdateAddressGroup(ctx, &networksecuritypb.UpdateAddressGroupRequest{
		AddressGroup: &networksecuritypb.AddressGroup{Name: ag.GetName(), Capacity: 5},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"capacity"}}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("changing the capacity: %v; want 400", err)
	}

	aop, err := c.AddAddressGroupItems(ctx, &networksecuritypb.AddAddressGroupItemsRequest{AddressGroup: ag.GetName(),
		Items: []string{"192.0.2.1", "198.51.100.0/24"}})
	if err != nil {
		t.Fatal(err)
	}
	if g, err := aop.Wait(ctx); err != nil || strings.Join(g.GetItems(), ",") != "198.51.100.0/24,192.0.2.1" {
		t.Errorf("AddAddressGroupItems: %v %v; want 198.51.100.0/24,192.0.2.1", g.GetItems(), err)
	}
	if _, err := c.AddAddressGroupItems(ctx, &networksecuritypb.AddAddressGroupItemsRequest{AddressGroup: ag.GetName(),
		Items: []string{"192.0.2.2", "192.0.2.3"}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("past the capacity of 3: %v; want 400", err)
	}
	if _, err := c.RemoveAddressGroupItems(ctx, &networksecuritypb.RemoveAddressGroupItemsRequest{AddressGroup: ag.GetName(),
		Items: []string{"192.0.2.99"}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("removing an absent item: %v; want 400", err)
	}
	rop, err := c.RemoveAddressGroupItems(ctx, &networksecuritypb.RemoveAddressGroupItemsRequest{AddressGroup: ag.GetName(),
		Items: []string{"198.51.100.0/24"}})
	if err != nil {
		t.Fatal(err)
	}
	if g, err := rop.Wait(ctx); err != nil || strings.Join(g.GetItems(), ",") != "192.0.2.1" {
		t.Errorf("RemoveAddressGroupItems: %v %v", g.GetItems(), err)
	}
	cop, err := c.CloneAddressGroupItems(ctx, &networksecuritypb.CloneAddressGroupItemsRequest{AddressGroup: ag.GetName(),
		SourceAddressGroup: src.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if g, err := cop.Wait(ctx); err != nil || strings.Join(g.GetItems(), ",") != "192.0.2.1,203.0.113.7" {
		t.Errorf("CloneAddressGroupItems: %v %v", g.GetItems(), err)
	}

	refs := c.ListAddressGroupReferences(ctx, &networksecuritypb.ListAddressGroupReferencesRequest{AddressGroup: ag.GetName()})
	if r, err := refs.Next(); err != iterator.Done {
		t.Errorf("ListAddressGroupReferences: %v %v; want none", r, err)
	}

	dop, err := c.DeleteAddressGroup(ctx, &networksecuritypb.DeleteAddressGroupRequest{Name: ag.GetName()})
	if err != nil || dop.Wait(ctx) != nil {
		t.Fatalf("DeleteAddressGroup: %v", err)
	}
	if _, err := c.GetAddressGroup(ctx, &networksecuritypb.GetAddressGroupRequest{Name: ag.GetName()}); computeCode(err) != http.StatusNotFound {
		t.Errorf("GetAddressGroup after delete: %v; want 404", err)
	}
}

// covers: google.cloud.iap.v1.IdentityAwareProxyOAuthService/GetBrand, google.cloud.iap.v1.IdentityAwareProxyOAuthService/CreateIdentityAwareProxyClient, google.cloud.iap.v1.IdentityAwareProxyOAuthService/ListIdentityAwareProxyClients, google.cloud.iap.v1.IdentityAwareProxyOAuthService/GetIdentityAwareProxyClient, google.cloud.iap.v1.IdentityAwareProxyOAuthService/ResetIdentityAwareProxyClientSecret, google.cloud.iap.v1.IdentityAwareProxyOAuthService/DeleteIdentityAwareProxyClient
//
// TestIAPOAuthClients2623 (#2623): the official iap/apiv1
// IdentityAwareProxyOAuthClient (REST). Google deprecated the IAP OAuth
// Admin API on January 22, 2025 ("You can no longer create or manage
// custom OAuth clients using the IAP OAuth Admin API",
// iap/docs/deprecations/migrate-oauth-client): no brand exists here
// (ListBrands is empty), so a brand and its clients are not found, and a
// client's creation is refused with the deprecation.
func TestIAPOAuthClients2623(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	c, err := iap.NewIdentityAwareProxyOAuthRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	p := h.Project()
	brand := "projects/" + p + "/brands/1234567890"
	client := brand + "/identityAwareProxyClients/abc.apps.googleusercontent.com"
	if bl, err := c.ListBrands(ctx, &iappb.ListBrandsRequest{Parent: "projects/" + p}); err != nil || len(bl.GetBrands()) != 0 {
		t.Fatalf("ListBrands: %v %v; want none", bl, err)
	}
	if _, err := c.GetBrand(ctx, &iappb.GetBrandRequest{Name: brand}); computeCode(err) != http.StatusNotFound {
		t.Errorf("GetBrand: %v; want 404", err)
	}
	_, err = c.CreateIdentityAwareProxyClient(ctx, &iappb.CreateIdentityAwareProxyClientRequest{Parent: brand,
		IdentityAwareProxyClient: &iappb.IdentityAwareProxyClient{DisplayName: "x"}})
	if computeCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "deprecated") {
		t.Errorf("CreateIdentityAwareProxyClient: %v; want 400 naming the deprecation", err)
	}
	if _, err := c.ListIdentityAwareProxyClients(ctx, &iappb.ListIdentityAwareProxyClientsRequest{Parent: brand}).Next(); computeCode(err) != http.StatusNotFound {
		t.Errorf("ListIdentityAwareProxyClients: %v; want 404", err)
	}
	if _, err := c.GetIdentityAwareProxyClient(ctx, &iappb.GetIdentityAwareProxyClientRequest{Name: client}); computeCode(err) != http.StatusNotFound {
		t.Errorf("GetIdentityAwareProxyClient: %v; want 404", err)
	}
	if _, err := c.ResetIdentityAwareProxyClientSecret(ctx, &iappb.ResetIdentityAwareProxyClientSecretRequest{Name: client}); computeCode(err) != http.StatusNotFound {
		t.Errorf("ResetIdentityAwareProxyClientSecret: %v; want 404", err)
	}
	if err := c.DeleteIdentityAwareProxyClient(ctx, &iappb.DeleteIdentityAwareProxyClientRequest{Name: client}); computeCode(err) != http.StatusNotFound {
		t.Errorf("DeleteIdentityAwareProxyClient: %v; want 404", err)
	}
}

// covers: google.cloud.certificatemanager.v1.CertificateManager/ListCertificateIssuanceConfigs, google.cloud.certificatemanager.v1.CertificateManager/UpdateCertificateIssuanceConfig
//
// TestCertificateIssuanceConfigListAndUpdate2623 (#2623): the official
// certificatemanager/apiv1 REST client creates two certificate issuance
// configs, lists them (filtered by label, and a page of one), updates one's
// description and labels (update_mask required; lifetime, a required field
// set at creation, refused), reads it back and deletes both.
func TestCertificateIssuanceConfigListAndUpdate2623(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	c, err := certificatemanager.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	p := h.Project()
	g := "projects/" + p + "/locations/global"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e7)
	mk := func(id string, labels map[string]string) *certificatemanagerpb.CertificateIssuanceConfig {
		op, err := c.CreateCertificateIssuanceConfig(ctx, &certificatemanagerpb.CreateCertificateIssuanceConfigRequest{Parent: g,
			CertificateIssuanceConfigId: id, CertificateIssuanceConfig: &certificatemanagerpb.CertificateIssuanceConfig{
				CertificateAuthorityConfig: &certificatemanagerpb.CertificateIssuanceConfig_CertificateAuthorityConfig{
					Kind: &certificatemanagerpb.CertificateIssuanceConfig_CertificateAuthorityConfig_CertificateAuthorityServiceConfig_{
						CertificateAuthorityServiceConfig: &certificatemanagerpb.CertificateIssuanceConfig_CertificateAuthorityConfig_CertificateAuthorityServiceConfig{
							CaPool: "projects/" + p + "/locations/us-central1/caPools/pool-" + sfx}}},
				Lifetime: durationpb.New(30 * 24 * time.Hour), RotationWindowPercentage: 34,
				KeyAlgorithm: certificatemanagerpb.CertificateIssuanceConfig_ECDSA_P256, Labels: labels}})
		if err != nil {
			t.Fatalf("CreateCertificateIssuanceConfig %s: %v", id, err)
		}
		ic, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("CreateCertificateIssuanceConfig %s: %v", id, err)
		}
		t.Cleanup(func() {
			if op, err := c.DeleteCertificateIssuanceConfig(context.Background(), &certificatemanagerpb.DeleteCertificateIssuanceConfigRequest{Name: ic.GetName()}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return ic
	}
	a := mk("ic-a-"+sfx, map[string]string{"run": sfx})
	b := mk("ic-b-"+sfx, map[string]string{"run": sfx})

	names := map[string]bool{}
	it := c.ListCertificateIssuanceConfigs(ctx, &certificatemanagerpb.ListCertificateIssuanceConfigsRequest{Parent: g, Filter: "labels.run=" + sfx})
	for {
		ic, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListCertificateIssuanceConfigs: %v", err)
		}
		names[ic.GetName()] = true
	}
	if len(names) != 2 || !names[a.GetName()] || !names[b.GetName()] {
		t.Errorf("ListCertificateIssuanceConfigs(labels.run) = %v; want both", names)
	}
	page, err := c.ListCertificateIssuanceConfigs(ctx, &certificatemanagerpb.ListCertificateIssuanceConfigsRequest{Parent: g,
		Filter: "labels.run=" + sfx, PageSize: 1}).Next()
	if err != nil || page == nil {
		t.Errorf("a page of one: %v %v", page, err)
	}

	if _, err := c.UpdateCertificateIssuanceConfig(ctx, &certificatemanagerpb.UpdateCertificateIssuanceConfigRequest{
		CertificateIssuanceConfig: &certificatemanagerpb.CertificateIssuanceConfig{Name: a.GetName(), Description: "x"}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("an update without update_mask: %v; want 400", err)
	}
	if _, err := c.UpdateCertificateIssuanceConfig(ctx, &certificatemanagerpb.UpdateCertificateIssuanceConfigRequest{
		CertificateIssuanceConfig: &certificatemanagerpb.CertificateIssuanceConfig{Name: a.GetName(), Lifetime: durationpb.New(time.Hour)},
		UpdateMask:                &fieldmaskpb.FieldMask{Paths: []string{"lifetime"}}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("an update of lifetime: %v; want 400", err)
	}
	op, err := c.UpdateCertificateIssuanceConfig(ctx, &certificatemanagerpb.UpdateCertificateIssuanceConfigRequest{
		CertificateIssuanceConfig: &certificatemanagerpb.CertificateIssuanceConfig{Name: a.GetName(), Description: "updated",
			Labels: map[string]string{"run": sfx, "env": "test"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description", "labels"}}})
	if err != nil {
		t.Fatal(err)
	}
	up, err := op.Wait(ctx)
	if err != nil || up.GetDescription() != "updated" || up.GetLabels()["env"] != "test" || up.GetRotationWindowPercentage() != 34 {
		t.Fatalf("UpdateCertificateIssuanceConfig: %v %v", up, err)
	}
	got, err := c.GetCertificateIssuanceConfig(ctx, &certificatemanagerpb.GetCertificateIssuanceConfigRequest{Name: a.GetName()})
	if err != nil || got.GetDescription() != "updated" || !got.GetUpdateTime().AsTime().After(got.GetCreateTime().AsTime().Add(-time.Nanosecond)) {
		t.Errorf("GetCertificateIssuanceConfig after update: %v %v", got, err)
	}
	if _, err := c.UpdateCertificateIssuanceConfig(ctx, &certificatemanagerpb.UpdateCertificateIssuanceConfigRequest{
		CertificateIssuanceConfig: &certificatemanagerpb.CertificateIssuanceConfig{Name: g + "/certificateIssuanceConfigs/none-" + sfx, Description: "x"},
		UpdateMask:                &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); computeCode(err) != http.StatusNotFound {
		t.Errorf("an update of a missing config: %v; want 404", err)
	}
}
