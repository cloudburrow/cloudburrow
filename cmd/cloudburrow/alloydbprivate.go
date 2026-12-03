package main

// AlloyDB's private IPs (#2448) are reachable from the Compute Engine VMs
// and the Dataflow workers on their clusters' networks, as Cloud SQL's
// are (computeprivate.go, dataflowprivate.go): an instance's 5432, 6432
// and 5433 at its private IP are sent on to the host listeners that serve
// them (alloydb.PrivateEndpoints). A VM's pod reaches a host listener
// through guestReach; a job's relay reaches it on the host.

import (
	"net"
	"strconv"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// alloyDBPorts are an instance's ports at its private IP, in
// PrivateEndpoint's order: PostgreSQL's, the pooler's, the connectors'.
var alloyDBPorts = [3]int{alloydb.DirectPort, alloydb.PoolerPort, 5433}

func alloyDBTargets(ep alloydb.PrivateEndpoint) [3]string {
	return [3]string{ep.Direct, ep.Pooler, ep.Connector}
}

// alloyDBPrivateServices are network's AlloyDB private IPs, for its VMs.
func (s *computeService) alloyDBPrivateServices(network string) []compute.PrivateService {
	if s.alloydb == nil || s.guestReach == nil {
		return nil
	}
	api := s.alloydb()
	if api == nil {
		return nil
	}
	var out []compute.PrivateService
	for _, ep := range api.PrivateEndpoints() {
		if ep.Network != network {
			continue
		}
		var fw []compute.PortForward
		for i, t := range alloyDBTargets(ep) {
			host, port, err := net.SplitHostPort(s.guestReach(t))
			p, perr := strconv.Atoi(port)
			if err != nil || perr != nil || net.ParseIP(host).To4() == nil {
				continue
			}
			fw = append(fw, compute.PortForward{Port: alloyDBPorts[i], TargetIP: host, TargetPort: p})
		}
		if len(fw) == 0 || fw[0].Port != alloydb.DirectPort {
			continue
		}
		out = append(out, compute.PrivateService{Name: "alloydb " + ep.Instance, IP: ep.IP, Port: fw[0].Port,
			TargetIP: fw[0].TargetIP, TargetPort: fw[0].TargetPort, Forwards: fw[1:]})
	}
	return out
}

// alloyDBDataflowServices are network rel's AlloyDB private IPs, for a
// Dataflow job's workers on it.
func alloyDBDataflowServices(alloy func() *alloydb.Server, rel string) []beamrun.PrivateService {
	if alloy == nil {
		return nil
	}
	api := alloy()
	if api == nil {
		return nil
	}
	var out []beamrun.PrivateService
	for _, ep := range api.PrivateEndpoints() {
		if ep.Network != rel {
			continue
		}
		names := [3]string{"", " pooler", " connectors"}
		for i, t := range alloyDBTargets(ep) {
			out = append(out, beamrun.PrivateService{Name: "alloydb " + ep.Instance + names[i], IP: ep.IP, Port: alloyDBPorts[i], Target: t})
		}
	}
	return out
}
