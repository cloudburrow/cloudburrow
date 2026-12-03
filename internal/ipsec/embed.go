package ipsec

import "embed"

// Sources are this package's Go files, so that the CLI can write them
// into the Docker build context of the image that runs the daemon (both
// the Cloud VPN gateway pod and the on-premises router container compile
// them with a generated main that calls Main).
//
//go:embed *.go
var Sources embed.FS
