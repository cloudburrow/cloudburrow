package compute

// Service Networking's consumer-facing methods beyond the connections
// (#2482), from the API reference
// (https://cloud.google.com/service-infrastructure/docs/service-networking/reference/rest,
// read 2026-12-03) and the field documentation of Google's discovery
// client (google.golang.org/api/servicenetworking/v1):
//   - services.projects.global.networks.get: the connection's
//     ConsumerConfig. The consumer* flags are the consumer network's
//     servicenetworking-googleapis-com peering's own (exportCustomRoutes,
//     importCustomRoutes, exportSubnetRoutesWithPublicIp,
//     importSubnetRoutesWithPublicIp), the producer* flags the producer
//     side's, consumerPeeringActive whether the peering is ACTIVE,
//     producerNetwork the tenant network named by project number,
//     reservedRanges the connection's ranges (name, address,
//     ipPrefixLength), and, with includeUsedIpRanges, usedIpRanges the
//     addresses producers (Cloud SQL, AlloyDB) hold in them, each a /32
//     (the entries' form is UNVERIFIED, re-read 2026-12-03);
//   - services.projects.global.networks.updateConsumerConfig: sets those
//     flags, the consumer ones on the peering itself, as Compute Engine's
//     networks.updatePeering would; its operation answers the
//     ConsumerConfig;
//   - services.projects.global.networks.getVpcServiceControls and
//     services.enableVpcServiceControls / disableVpcServiceControls: the
//     connection's VPC Service Controls switch, kept and read back. Nothing
//     here is a service perimeter, so it changes no traffic.
// Each needs the network's connection: NOT_FOUND without one (the wording
// is UNVERIFIED, re-read 2026-12-03, as searchRange's).

import (
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

var (
	snNetworkRes = regexp.MustCompile(`^services/([^/:]+)/projects/([^/]+)/global/networks/([^/:]+)(:updateConsumerConfig|/vpcServiceControls)?$`)
	snVPCSC      = regexp.MustCompile(`^services/([^/:]+):(enable|disable)VpcServiceControls$`)
)

// snConsumerFlags are ConsumerConfig's route flags: the consumer ones
// mirror the peering's fields of the same meaning.
var snConsumerFlags = map[string]string{
	"consumerExportCustomRoutes":             "exportCustomRoutes",
	"consumerImportCustomRoutes":             "importCustomRoutes",
	"consumerExportSubnetRoutesWithPublicIp": "exportSubnetRoutesWithPublicIp",
	"consumerImportSubnetRoutesWithPublicIp": "importSubnetRoutesWithPublicIp",
}

var snProducerFlags = []string{"producerExportCustomRoutes", "producerImportCustomRoutes",
	"producerExportSubnetRoutesWithPublicIp", "producerImportSubnetRoutesWithPublicIp"}

// The producer side's flags and the VPC Service Controls switch, kept on
// the peering (never returned by Compute Engine: render drops "_" fields).
const (
	snProducerMark = "_serviceNetworkingProducer"
	snVPCSCMark    = "_serviceNetworkingVpcServiceControls"
)

// serveServiceNetworkingConsumer serves the methods above; ok is false
// for any other path.
func (s *Server) serveServiceNetworkingConsumer(r *http.Request, path string, body map[string]any) (any, bool, error) {
	if m := snNetworkRes.FindStringSubmatch(path); m != nil {
		if err := snService(m[1]); err != nil {
			return nil, true, err
		}
		network := "projects/" + m[2] + "/global/networks/" + m[3]
		switch {
		case m[4] == "" && r.Method == http.MethodGet:
			v, err := s.snConsumerConfig(network, r.URL.Query().Get("includeUsedIpRanges") == "true")
			return v, true, err
		case m[4] == ":updateConsumerConfig" && r.Method == http.MethodPatch:
			v, err := s.snUpdateConsumerConfig(network, body)
			return v, true, err
		case m[4] == "/vpcServiceControls" && r.Method == http.MethodGet:
			v, err := s.snGetVPCSC(network)
			return v, true, err
		}
		return nil, false, nil
	}
	if m := snVPCSC.FindStringSubmatch(path); m != nil && r.Method == http.MethodPatch {
		if err := snService(m[1]); err != nil {
			return nil, true, err
		}
		v, err := s.snSetVPCSC(str(body, "consumerNetwork"), m[2] == "enable")
		return v, true, err
	}
	return nil, false, nil
}

// snPeeringLocked is network's servicenetworking-googleapis-com peering.
func (s *Server) snPeeringLocked(rel string) (obj, bool) {
	o, ok := s.res[rel]
	if !ok {
		return nil, false
	}
	for _, e := range s.peeringsLocked(o) {
		if m, _ := e.(map[string]any); str(m, "name") == ServiceNetworkingPeering && isServiceNetworkingPeering(m) {
			return m, true
		}
	}
	return nil, false
}

func (s *Server) snConsumerConfig(network string, used bool) (any, error) {
	rel, numbered, err := s.snNetwork(network)
	if err != nil {
		return nil, err
	}
	ranges, ok := s.ServiceNetworkingRanges(rel)
	if !ok {
		return nil, apierror.NotFound("No private services connection found for network '%s'.", numbered)
	}
	all := s.AllocatedRanges(rel)
	s.mu.Lock()
	p, _ := s.snPeeringLocked(rel)
	out := map[string]any{"consumerPeeringActive": str(p, "state") == "ACTIVE", "vpcScReferenceArchitectureEnabled": false}
	for k, f := range snConsumerFlags {
		out[k] = p[f] == true
	}
	prod, _ := p[snProducerMark].(map[string]any)
	for _, k := range snProducerFlags {
		out[k] = prod[k] == true
	}
	peer := strings.TrimPrefix(str(p, "network"), "https://www.googleapis.com/compute/v1/")
	s.mu.Unlock()
	if pp := strings.Split(peer, "/"); len(pp) == 5 {
		out["producerNetwork"] = "projects/" + strconv.FormatInt(resource.ProjectNumber(pp[1]), 10) + "/global/networks/" + pp[4]
	}
	rr := []any{}
	var cidrs []*net.IPNet
	for _, name := range ranges {
		n := all[name]
		if n == nil {
			continue
		}
		cidrs = append(cidrs, n)
		ones, _ := n.Mask.Size()
		rr = append(rr, map[string]any{"name": name, "address": n.IP.String(), "ipPrefixLength": ones})
	}
	out["reservedRanges"] = rr
	if used {
		var u []string
		for _, ip := range s.snUsersOf(rel) {
			for _, n := range cidrs {
				if n.Contains(ip) {
					u = append(u, ip.String()+"/32")
					break
				}
			}
		}
		sort.Strings(u)
		if u == nil {
			u = []string{}
		}
		out["usedIpRanges"] = u
	}
	return out, nil
}

func (s *Server) snUpdateConsumerConfig(network string, body map[string]any) (any, error) {
	rel, numbered, err := s.snNetwork(network)
	if err != nil {
		return nil, err
	}
	cfg, ok := body["consumerConfig"].(map[string]any)
	if !ok {
		return nil, apierror.InvalidArgument("consumerConfig is required.")
	}
	s.mu.Lock()
	p, ok := s.snPeeringLocked(rel)
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("No private services connection found for network '%s'.", numbered)
	}
	for k, f := range snConsumerFlags {
		p[f] = cfg[k] == true
	}
	prod := map[string]any{}
	for _, k := range snProducerFlags {
		prod[k] = cfg[k] == true
	}
	p[snProducerMark] = prod
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	v, err := s.snConsumerConfig(rel, false)
	if err != nil {
		return nil, err
	}
	return s.snDone(v.(map[string]any), "google.cloud.servicenetworking.v1.ConsumerConfig"), nil
}

func (s *Server) snGetVPCSC(network string) (any, error) {
	rel, numbered, err := s.snNetwork(network)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.snPeeringLocked(rel)
	if !ok {
		return nil, apierror.NotFound("No private services connection found for network '%s'.", numbered)
	}
	return map[string]any{"enabled": p[snVPCSCMark] == true}, nil
}

func (s *Server) snSetVPCSC(network string, on bool) (any, error) {
	rel, numbered, err := s.snNetwork(network)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	p, ok := s.snPeeringLocked(rel)
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("No private services connection found for network '%s'.", numbered)
	}
	p[snVPCSCMark] = on
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.snDone(map[string]any{}, "google.protobuf.Empty"), nil
}
