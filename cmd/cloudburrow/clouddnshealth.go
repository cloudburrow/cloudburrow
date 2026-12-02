package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// dnsHealth is the health of Cloud DNS's routing policy targets (#2350,
// round 3): an internal load balancer's from its backends' health as its
// own health checks find it, an external endpoint's from probes this loop
// runs with the policy's health check, at its interval, turning healthy
// or unhealthy at its thresholds. A target not probed yet is healthy.
// Google probes external endpoints from three regions and takes an
// endpoint as healthy when most do (dns/docs/zones/manage-routing-policies,
// read 2026-12-01); here one prober on this machine probes (docs/gaps.md).
type dnsHealth struct {
	compute *compute.Server
	api     *dns.Server
	logw    io.Writer

	mu  sync.Mutex
	ilb map[string]bool
	ext map[string]*extHealth
}

type extHealth struct {
	healthy  bool
	ok, fail int
	next     time.Time
	running  bool
}

func newDNSHealth(c *compute.Server, api *dns.Server, logw io.Writer) *dnsHealth {
	return &dnsHealth{compute: c, api: api, logw: logw, ilb: map[string]bool{}, ext: map[string]*extHealth{}}
}

// healthy is whether t is healthy, for the resolver.
func (h *dnsHealth) healthy(t dns.HealthTarget) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t.ILB != nil {
		v, ok := h.ilb[t.Key()]
		return !ok || v
	}
	e, ok := h.ext[t.Key()]
	return !ok || e.healthy
}

func (h *dnsHealth) loop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		h.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *dnsHealth) tick(ctx context.Context) {
	targets := h.api.HealthTargets()
	ilb := map[string]bool{}
	keep := map[string]bool{}
	var due []dns.HealthTarget
	for _, t := range targets {
		if t.ILB != nil {
			ilb[t.Key()] = h.compute.ILBHealthy(t.ILB.Network, t.ILB.IP, t.ILB.Port, t.ILB.Protocol, t.ILB.Region)
			continue
		}
		keep[t.Key()] = true
		due = append(due, t)
	}
	now := time.Now()
	h.mu.Lock()
	h.ilb = ilb
	for k := range h.ext {
		if !keep[k] {
			delete(h.ext, k)
		}
	}
	var start []dns.HealthTarget
	for _, t := range due {
		e, ok := h.ext[t.Key()]
		if !ok {
			e = &extHealth{healthy: true}
			h.ext[t.Key()] = e
		}
		if e.running || now.Before(e.next) {
			continue
		}
		e.running = true
		start = append(start, t)
	}
	h.mu.Unlock()
	for _, t := range start {
		go h.probe(ctx, t)
	}
}

// probe probes one external endpoint once and applies the thresholds.
func (h *dnsHealth) probe(ctx context.Context, t dns.HealthTarget) {
	interval, up, down := h.compute.HealthThresholds(t.HealthCheck)
	err := h.compute.ProbeExternal(ctx, t.HealthCheck, t.External)
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ext[t.Key()]
	if !ok {
		return
	}
	e.running = false
	e.next = time.Now().Add(time.Duration(interval) * time.Second)
	was := e.healthy
	if err == nil {
		e.ok, e.fail = e.ok+1, 0
		if e.ok >= up {
			e.healthy = true
		}
	} else {
		e.fail, e.ok = e.fail+1, 0
		if e.fail >= down {
			e.healthy = false
		}
	}
	if was != e.healthy && h.logw != nil {
		state := "healthy"
		if !e.healthy {
			state = fmt.Sprintf("unhealthy (%v)", err)
		}
		fmt.Fprintf(h.logw, "cloud dns: routing policy endpoint %s is %s\n", t.External, state)
	}
}
