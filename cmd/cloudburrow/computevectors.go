package main

// Agent Platform Vector Search's private endpoints (#2364) on the VPC
// networks: a deployed index of an index endpoint on a network answers at
// its match_grpc_address, and one with Private Service Connect through a
// forwarding rule targeting its service attachment, each on port 10000.
// Compute Engine's VPC model puts the address and port in the network's
// VMs' rulesets, sending a connection on to the endpoint's listener on
// this machine, which a VM's pod reaches through guestReach. The index
// endpoints check their networks and private services access ranges
// against Compute Engine's, and their automated endpoints are the Network
// Connectivity API's, for service class gcp-vertexai.

import (
	"net"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
)

// vectorServer is the Agent Platform endpoint, nil without it.
func (s *computeService) vectorServer() *vertexai.Server {
	if s == nil || s.vectors == nil {
		return nil
	}
	return s.vectors()
}

// vectorTarget is where a VM's pod reaches the listener at loopback, as
// an address and a port; false when it cannot.
func (s *computeService) vectorTarget(loopback string) (string, int, bool) {
	if s.guestReach == nil {
		return "", 0, false
	}
	host, port, err := net.SplitHostPort(s.guestReach(loopback))
	if err != nil || net.ParseIP(host).To4() == nil {
		return "", 0, false
	}
	p, err := strconv.Atoi(port)
	return host, p, err == nil
}

// vectorPrivateServices are network's VPC deployed indexes.
func (s *computeService) vectorPrivateServices(network string) []compute.PrivateService {
	v := s.vectorServer()
	if v == nil {
		return nil
	}
	var out []compute.PrivateService
	for _, ep := range v.VectorPrivateEndpoints(network) {
		ip, port, ok := s.vectorTarget(ep.Listener)
		if !ok {
			continue
		}
		out = append(out, compute.PrivateService{Name: ep.Name, IP: ep.IP, Port: vertexai.VectorMatchPort, TargetIP: ip, TargetPort: port})
	}
	return out
}

// vectorAttachment resolves a Private Service Connect endpoint's target, a
// deployed index's service attachment, to its endpoint's listener.
func (s *computeService) vectorAttachment(link, consumer string) (compute.PrivateService, bool, bool) {
	v := s.vectorServer()
	if v == nil {
		return compute.PrivateService{}, false, false
	}
	ep, accepted, ok := v.VectorServiceAttachment(link, consumer)
	if !ok {
		return compute.PrivateService{}, false, false
	}
	ps := compute.PrivateService{Name: ep.Name, Port: vertexai.VectorMatchPort}
	if ip, port, ok := s.vectorTarget(ep.Listener); ok {
		ps.TargetIP, ps.TargetPort = ip, port
	}
	return ps, accepted, true
}

// vectorNetworks is Compute Engine's networks for Vector Search, read
// when asked: Compute Engine starts after the Agent Platform endpoint is
// made.
type vectorNetworks struct{ svc *computeService }

func (n vectorNetworks) ResolveNetwork(ref, project string) (string, bool) {
	api := n.svc.API()
	if api == nil {
		return "", false
	}
	return api.ResolveNetwork(ref, project)
}

func (n vectorNetworks) AllocatedRange(network, name string) (*net.IPNet, bool) {
	api := n.svc.API()
	if api == nil {
		return nil, false
	}
	// The connection's ranges only (#2482): Vector Search's private
	// endpoints, like Cloud SQL's, need the Service Networking connection.
	return api.ConnectedRange(network, name)
}

func (n vectorNetworks) AllocatedRanges(network string) map[string]*net.IPNet {
	api := n.svc.API()
	if api == nil {
		return nil
	}
	return api.ConnectedRanges(network)
}

// vectorAutomation is the Network Connectivity API's service connectivity
// automation for Vector Search's psc_automation_configs.
type vectorAutomation struct{ svc *computeService }

func (a vectorAutomation) SetPSCAutomation(attachment, project, instance string, consumers []vertexai.VectorConsumer) error {
	nc := a.svc.NetworkConnectivity()
	if nc == nil {
		return nil
	}
	cs := make([]networkconnectivity.Consumer, 0, len(consumers))
	for _, c := range consumers {
		cs = append(cs, networkconnectivity.Consumer{Network: c.Network, Project: c.Project})
	}
	return nc.SetProducer(vertexai.VectorSearchServiceClass, attachment, project, instance, cs)
}

func (a vectorAutomation) PSCAutomation(attachment string) []vertexai.VectorAutoEndpoint {
	nc := a.svc.NetworkConnectivity()
	if nc == nil {
		return nil
	}
	var out []vertexai.VectorAutoEndpoint
	for _, c := range nc.Producer(attachment) {
		out = append(out, vertexai.VectorAutoEndpoint{Network: c.Network, Project: c.Project, IP: c.IP, ForwardingRule: strings.TrimSpace(c.ForwardingRule),
			Status: c.Status, NetworkStatus: c.NetworkStatus})
	}
	return out
}
