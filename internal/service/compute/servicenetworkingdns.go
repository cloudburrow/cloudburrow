package compute

import (
	"sort"
	"strconv"
	"strings"
)

// Service Networking's DNS as Cloud DNS answers it (#2487, #2502): each
// consumer network's peered DNS domains and producer DNS zones, with the
// connection's producer network and shared producer host project
// (snTenant). Cloud DNS turns them into zones (internal/service/dns/
// servicenetworking.go).

// SNDNS is one consumer network's Service Networking DNS.
type SNDNS struct {
	// Consumer is the consumer network (projects/P/global/networks/N);
	// ConsumerProject its project ID.
	Consumer, ConsumerProject string
	// Producer is the producer network (projects/NUMBER/global/networks/
	// servicenetworking); ProducerProject the shared producer host
	// project's ID.
	Producer, ProducerProject string
	// Peered are the peered DNS domains (name: suffix), sorted by name.
	Peered [][2]string
	// Zones are the producer DNS zones, sorted by name.
	Zones []SNZone
}

// SNZone is one producer DNS zone and its record sets.
type SNZone struct {
	Name, Suffix string
	Records      []SNRecord
}

// SNRecord is one record set of a producer DNS zone.
type SNRecord struct {
	Domain, Type string
	TTL          int64
	Data         []string
}

// ServiceNetworkingDNS is every network's Service Networking DNS, sorted by
// network; a network with neither peered DNS domains nor producer DNS
// zones is left out.
func (s *Server) ServiceNetworkingDNS() []SNDNS {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SNDNS
	for rel, o := range s.res {
		p := strings.Split(rel, "/")
		if len(p) != 5 || p[0] != "projects" || p[2] != "global" || p[3] != "networks" {
			continue
		}
		doms, _ := o[serviceNetworkingPeeredDNS].(map[string]any)
		zones := snZonesLocked(o)
		if len(doms) == 0 && len(zones) == 0 {
			continue
		}
		tp, _, producer := snTenant(rel)
		d := SNDNS{Consumer: rel, ConsumerProject: p[1], Producer: producer, ProducerProject: tp}
		for _, k := range sortedKeys(doms) {
			if v, ok := doms[k].(string); ok {
				d.Peered = append(d.Peered, [2]string{k, strings.ToLower(v)})
			}
		}
		for _, k := range sortedKeys(zones) {
			suffix, ok := zones[k].(string)
			if !ok {
				continue
			}
			z := SNZone{Name: k, Suffix: suffix}
			for _, e := range snRecords(o, k) {
				m, _ := e.(map[string]any)
				ttl, _ := strconv.ParseInt(strings.TrimSuffix(str(m, "ttl"), "s"), 10, 64)
				z.Records = append(z.Records, SNRecord{Domain: str(m, "domain"), Type: str(m, "type"), TTL: ttl, Data: snData(m["data"])})
			}
			d.Zones = append(d.Zones, z)
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Consumer < out[j].Consumer })
	return out
}

// ServiceNetworkingProducerNetwork is the producer network of consumer
// network's connection; false without the connection.
func (s *Server) ServiceNetworkingProducerNetwork(network string) (string, bool) {
	if _, ok := s.ServiceNetworkingRanges(network); !ok {
		return "", false
	}
	_, _, producer := snTenant(network)
	return producer, true
}

// snData is a record set's data, as kept ([]string) or read back ([]any).
func snData(v any) []string {
	if l, ok := v.([]string); ok {
		return append([]string(nil), l...)
	}
	return snStrings(v)
}
