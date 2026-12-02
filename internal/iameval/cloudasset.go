package iameval

import "fmt"

// CloudAsset is Cloud Asset Inventory (#2366), served over JSON alone on
// the Resource Manager port: each method needs the permissions
// https://docs.cloud.google.com/asset-inventory/docs/access-control lists
// for it (read 2026-12-01), on the request's parent or scope, which is a
// project, a folder or the organization, so only the hierarchy's policies
// apply. Which permissions each method needs is decided where the method
// is served (cmd/cloudburrow/assetiam.go), as several depend on the
// request's content type. Google's wording of a denial is UNVERIFIED,
// re-read 2026-12-01: the access-control page gives none. Its newer APIs'
// "Permission 'P' denied on resource 'R' (or it may not exist).", with
// ErrorInfo IAM_PERMISSION_DENIED.
var CloudAsset = &Service{
	Name: "cloudasset.googleapis.com",
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}
