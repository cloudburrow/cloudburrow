package dns

import (
	"strings"
	"time"

	dnsv1 "google.golang.org/api/dns/v1"
)

// Service Networking's DNS (#2487, #2502), as Cloud DNS answers it.
//
//   - A peered DNS domain (services.projects.global.networks.
//     peeredDnsDomains): when a producer resolves a name with the suffix,
//     "the service producer forwards those queries to your VPC network to
//     be resolved" (vpc/docs/configure-private-services-access, "Share
//     private DNS zones with service producers", read 2026-12-03). Here it
//     is a peering zone of the suffix on the producer network whose target
//     is the consumer network, so a producer's workload (an AlloyDB,
//     Memorystore for Redis or Filestore instance on the connection,
//     #2507, #2514) resolves names under the suffix as the consumer
//     network does, and nothing else of the consumer network. Not Cloud
//     SQL's: the supported services "support DNS peering, with the
//     exception of Cloud SQL" (the same page, read 2026-12-03).
//   - services.dnsZones.add: "Service producers can use this method to add
//     private DNS zones in the shared producer host project and matching
//     peering zones in the consumer project" (servicenetworking reference,
//     services.dnsZones/add, read 2026-12-03): the private zone, bound to
//     the producer network and holding services.dnsRecordSets' records,
//     and a peering zone of the consumer network whose target is the
//     producer network. The consumer network's VMs and pods resolve the
//     producer's records through it.
//
// Both kinds of zone are kept by Service Networking and answered here; the
// consumer project's managedZones.list does not list them (UNVERIFIED,
// re-read 2026-12-03 for #2508: services.dnsZones/add and the dnsZones
// resource say only that the consumer peering zone is created "in the
// consumer project" under the same name; Cloud DNS's ManagedZone has no
// field marking a zone a producer keeps; dns/docs/zones/zones-overview,
// dns/docs/zones/peering-zones and vpc/docs/configure-private-services-access
// never say whether managedZones.list shows it, nor whether the consumer
// may delete it).

// ServiceNetworkingZone is one zone Service Networking keeps.
type ServiceNetworkingZone struct {
	// Project is the zone's project; Name its name in query logs; DNSName
	// its suffix, with the trailing dot.
	Project, Name, DNSName string
	// Networks are the networks it is bound to (projects/P/global/
	// networks/N).
	Networks []string
	// Peer is a peering zone's target network; "" for a private zone.
	Peer string
	// Records are a private zone's record sets.
	Records []ServiceNetworkingRecord
}

// ServiceNetworkingRecord is one record set of a producer's private zone.
type ServiceNetworkingRecord struct {
	Name, Type string
	TTL        int64
	Data       []string
}

// serviceNetworkingViews are zs as private zone views.
func serviceNetworkingViews(zs []ServiceNetworkingZone, now time.Time) []*zoneView {
	var out []*zoneView
	for _, z := range zs {
		apex := strings.ToLower(z.DNSName)
		if apex == "" || !strings.HasSuffix(apex, ".") || len(z.Networks) == 0 {
			continue
		}
		mz := &dnsv1.ManagedZone{Name: z.Name, DnsName: apex, Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{}}
		for _, n := range z.Networks {
			mz.PrivateVisibilityConfig.Networks = append(mz.PrivateVisibilityConfig.Networks,
				&dnsv1.ManagedZonePrivateVisibilityConfigNetwork{NetworkUrl: computeURL + n})
		}
		if z.Peer != "" {
			mz.PeeringConfig = &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: computeURL + z.Peer}}
		}
		rr := map[string]*dnsv1.ResourceRecordSet{}
		for _, r := range z.Records {
			name := strings.ToLower(r.Name)
			rr[name+" "+r.Type] = &dnsv1.ResourceRecordSet{Name: name, Type: r.Type, Ttl: r.TTL, Rrdatas: r.Data}
		}
		out = append(out, snapshotLocked(&zone{Zone: mz, Project: z.Project, Rrsets: rr}, now))
	}
	return out
}
