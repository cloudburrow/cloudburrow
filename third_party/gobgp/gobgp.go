// Package gobgp holds CloudBurrow's patches to GoBGP v3.37.0
// (https://github.com/osrg/gobgp, Apache-2.0; PROVENANCE.md) and the
// strict applier the GoBGP image's build runs them with
// (cmd/cloudburrow/computebgp.go, gobgpDockerfile). Nothing of GoBGP is
// linked into CloudBurrow: the files are the image's build context.
package gobgp

import "embed"

// Files are the patches (patches/*.patch, applied in name order) and the
// applier's source (apply/main.go), by path.
//
//go:embed patches/*.patch apply/main.go
var Files embed.FS
