package networksecurity

import (
	"context"
	"strings"
	"testing"

	nspb "cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// TestOrganizationAddressGroupsNeedTheOrganization2623 (#2623): an
// organization's address groups are created and listed only under an
// organization Resource Manager holds; any other is PERMISSION_DENIED,
// "(or it may not exist)", as Google answers a resource the caller cannot
// see.
func TestOrganizationAddressGroupsNeedTheOrganization2623(t *testing.T) {
	s, _ := New(Options{})
	s.UseHooks(Hooks{OrganizationExists: func(name string) bool { return name == "organizations/123" }})
	a := &addressGroups{s: s}
	ctx := context.Background()
	g := func() *nspb.AddressGroup { return &nspb.AddressGroup{Type: nspb.AddressGroup_IPV4, Capacity: 5} }
	if _, err := a.CreateAddressGroup(ctx, &nspb.CreateAddressGroupRequest{Parent: "organizations/123/locations/global", AddressGroupId: "ok", AddressGroup: g()}); err != nil {
		t.Fatalf("create under the organization: %v", err)
	}
	_, err := a.CreateAddressGroup(ctx, &nspb.CreateAddressGroupRequest{Parent: "organizations/999/locations/global", AddressGroupId: "no", AddressGroup: g()})
	if e := apierror.From(err); e.Code != codes.PermissionDenied || !strings.Contains(e.Message, "organizations/999") || !strings.Contains(e.Message, "may not exist") {
		t.Errorf("create under a missing organization: %v, want PERMISSION_DENIED naming it", err)
	}
	if _, err := a.ListAddressGroups(ctx, &nspb.ListAddressGroupsRequest{Parent: "organizations/999/locations/global"}); apierror.From(err).Code != codes.PermissionDenied {
		t.Errorf("list under a missing organization: %v, want PERMISSION_DENIED", err)
	}
	if l, err := a.ListAddressGroups(ctx, &nspb.ListAddressGroupsRequest{Parent: "organizations/123/locations/-"}); err != nil || len(l.GetAddressGroups()) != 1 {
		t.Errorf("list under the organization: %v %v", l, err)
	}
	// Project groups are not affected.
	if _, err := a.CreateAddressGroup(ctx, &nspb.CreateAddressGroupRequest{Parent: "projects/p/locations/global", AddressGroupId: "p", AddressGroup: g()}); err != nil {
		t.Errorf("a project's group: %v", err)
	}
}
