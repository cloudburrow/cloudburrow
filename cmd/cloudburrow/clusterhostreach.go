package main

import (
	"context"
	"net"
)

// Reach is the address at which a pod reaches the listener at loopback
// (127.0.0.1:PORT) on this machine, "" before Start: the internal load
// balancers' and Private Service Connect endpoints' listeners, which VMs
// are carried to (#2140, internal/service/compute/vpcservices.go). Docker
// Desktop forwards host.docker.internal to the loopback, so the address is
// that one's with the same port; on Docker Engine a relay is started on
// the kind network's gateway, once per listener (a published service's
// relay is used for its listener), at the same port where that port of the
// gateway is free (gatewayRelay), and closed with the others at Stop.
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
	if h.address == "" {
		return ""
	}
	if h.mode == "host.docker.internal" {
		return net.JoinHostPort(h.address, port)
	}
	if at, ok := h.relayed[loopback]; ok {
		return at
	}
	r, at, err := gatewayRelay(context.Background(), h.address, loopback)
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
