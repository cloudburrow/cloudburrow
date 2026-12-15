package main

import (
	"context"
	"net"
	"time"
)

// Reach is the address at which a pod reaches the listener at loopback
// (127.0.0.1:PORT) on this machine, "" when it cannot yet: the internal
// load balancers' and Private Service Connect endpoints' listeners, which
// VMs are carried to (#2140, internal/service/compute/vpcservices.go), and
// Cloud DNS's server, which the instance's CoreDNS forwards to (#2350).
// Docker Desktop forwards host.docker.internal to the loopback, so the
// address is that one's with the same port; on Docker Engine a relay is
// started on the kind network's gateway, once per listener (a published
// service's relay is used for its listener), at the same port where that
// port of the gateway is free (gatewayRelay), and closed with the others
// at Stop.
//
// Before Start it finds that address itself (reachAddress), so a relay is
// there before the cluster's pods start: Cloud DNS's, which the
// instance's CoreDNS forwards every name to first (#2986). Start runs
// after Knative is Ready, and on a warm restart on Docker Engine the
// CoreDNS restarted beside Knative forwarded to a gateway port no relay
// listened on yet: each lookup of a name outside the cluster, such as
// the last step of a search walk under the runner's search domain, spent
// CoreDNS's 5 seconds on the refused connection, so the activator's dial
// of the autoscaler, 3 seconds with its lookup, never succeeded and up
// failed after 5 minutes (#2990, main runs 49527542965 and 49563218583).
func (h *clusterHost) Reach(loopback string) string {
	if h == nil {
		return ""
	}
	_, port, err := net.SplitHostPort(loopback)
	if err != nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	address, mode := h.address, h.mode
	if address == "" {
		var relay bool
		if address, relay = h.reachAddress(); address == "" {
			return ""
		}
		if !relay {
			mode = "host.docker.internal"
		}
	}
	if mode == "host.docker.internal" {
		return net.JoinHostPort(address, port)
	}
	if at, ok := h.relayed[loopback]; ok {
		return at
	}
	r, at, err := gatewayRelay(context.Background(), address, loopback)
	if err != nil {
		return ""
	}
	if r != nil {
		h.relays = append(h.relays, r)
	}
	if h.relayed == nil {
		h.relayed = map[string]string{}
	}
	h.relayed[loopback] = at
	return at
}

// reachRetry spaces reachAddress's discoveries that fail: before the kind
// network exists there is no gateway to find.
const reachRetry = 5 * time.Second

// reachAddress is, before Start, the address pods reach this machine at
// and whether a relay listens there (discover), kept once found; "" while
// it cannot be found, asked again at most every reachRetry. h.mu is held.
func (h *clusterHost) reachAddress() (string, bool) {
	if h.early != "" {
		return h.early, h.earlyRelay
	}
	if !h.earlyTried.IsZero() && time.Since(h.earlyTried) < reachRetry {
		return "", false
	}
	h.earlyTried = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	address, relay, err := h.discover(ctx)
	if err != nil {
		return "", false
	}
	h.early, h.earlyRelay = address, relay
	return address, relay
}
