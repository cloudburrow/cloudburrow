package main

import (
	"context"
	"net"
	"reflect"
	"time"

	mdns "github.com/miekg/dns"

	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// Cloud DNS round 4 (#2350): the records other services keep in networks'
// DNS, and the google.internal domain.

// automated are Cloud SQL's automated Private Service Connect records as
// last read (autoLoop).
func (c *cloudDNS) automated() []dns.AutoRecord {
	if p := c.auto.Load(); p != nil {
		return *p
	}
	return nil
}

// refreshAutomated reads the automated records from Compute Engine, and
// has the clusters' CoreDNS forward their names when they change.
func (c *cloudDNS) refreshAutomated() {
	var recs []dns.AutoRecord
	for _, r := range c.compute.AutomatedPSCRecords() {
		if !dnsAPIEnabled(r.Project, "dns.googleapis.com") {
			// "If the Cloud DNS API isn't enabled ... DNS automation can
			// fail to create a per-instance DNS record" (configure-dns,
			// #2348): Cloud SQL's instanceAutoDnsStatus says
			// AUTO_DNS_FAILED meanwhile.
			continue
		}
		recs = append(recs, dns.AutoRecord{Network: r.Network, Project: r.Project, Name: r.Name, IP: r.IP})
	}
	if f := c.extra.Load(); f != nil {
		recs = append(recs, (*f)()...)
	}
	// Service Networking's zones (#2487, #2502), read outside Cloud DNS's
	// snapshot (#2507).
	snz := serviceNetworkingZones(c.compute.ServiceNetworkingDNS())
	changed := false
	if old := c.snZones.Load(); old == nil || !reflect.DeepEqual(*old, snz) {
		c.snZones.Store(&snz)
		changed = true
	}
	if old := c.auto.Load(); old == nil || !reflect.DeepEqual(*old, recs) {
		c.auto.Store(&recs)
		changed = true
	}
	if changed {
		c.wake()
	}
}

// autoLoop refreshes the automated records every 2 seconds: Cloud SQL
// makes and deletes its automatic endpoints without telling Cloud DNS.
func (c *cloudDNS) autoLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		c.refreshAutomated()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// googleInternal answers google.internal., a search domain of every VM
// (compute/docs/internal-dns, read 2026-12-02): metadata.google.internal
// is the metadata server, 169.254.169.254 (compute/docs/metadata/querying-
// metadata), and any other name NXDOMAIN, so a VM's searches end here
// rather than on this machine's resolver.
func googleInternal(name string, qtype uint16) ([]mdns.RR, int, bool) {
	if name != "metadata.google.internal." {
		return nil, mdns.RcodeNameError, true
	}
	if qtype != mdns.TypeA && qtype != mdns.TypeANY {
		return nil, mdns.RcodeSuccess, true
	}
	return []mdns.RR{&mdns.A{Hdr: mdns.RR_Header{Name: name, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: 30},
		A: net.IPv4(169, 254, 169, 254).To4()}}, mdns.RcodeSuccess, true
}

// dnsAPIEnabled reports whether api is enabled in project through the
// instance's Service Usage, true when it does not run (#2348).
func dnsAPIEnabled(project, api string) bool {
	su := scanningServiceUsage.Load()
	return su == nil || su.Enabled(project, api)
}
