# GoBGP, patched

Source: `github.com/osrg/gobgp/v3` v3.37.0 (the Go module proxy's `v3.37.0.zip`, checked against
sum.golang.org at build time), Copyright (C) 2014-2021 Nippon Telegraph and Telephone Corporation,
Apache License 2.0 (`LICENSE`, the module's own).

Cloud Router's BGP speakers (#2140) and the on-premises sites' routers (#2383) run GoBGP's
`gobgpd`. GoBGP itself is not in this repository: `cmd/cloudburrow/computebgp.go`'s
`gobgpDockerfile` downloads the module at that version inside the pinned golang build image,
applies the patches below in name order with `apply/main.go` (CloudBurrow's own strict
unified-diff applier, standard library only, MIT; the image has no patch(1)), and builds `gobgpd`
from the result. `gobgp`, the CLI, is built unpatched. The on-premises site image copies `gobgpd`
from that image, so both ends of every session run the patched daemon. The files are embedded in
the CLI (`gobgp.go`, `Files`) as that build's context, and its image tag hashes them.

Changes (each patch starts with what it changes and why, as the Apache License asks):

- `patches/0001-accept-a-connection-in-idle-hold.patch`, `pkg/server/fsm.go`, `fsmHandler.idle`:
  when a peer connects during the routine idle hold (the 5 s, `holdtimeIdle`, that gobgpd waits
  in Idle after every failed connection), the connection is handed to Active instead of being
  closed with "Closed an accepted connection". Upstream, two gobgpd speakers with the same
  timers can lock in antiphase, each dialling while the other holds, for minutes (main run
  47643502032: gke 2/26's TestGKEPodsAndAnOnPremSiteOverHAVPN2417 and vpcvms 13/17's
  TestNCCHybridSpokeOverHAVPN2400, both sessions Idle over an ESTABLISHED tunnel). Left as
  upstream: the longer hold after an administrative reset (`idle-hold-time-after-reset`), an
  administratively down peer and a graceful restart.

A bump of GoBGP changes the three `@v3.37.0` in `gobgpDockerfile` and must re-check that every
patch still applies (the build fails if one does not).
