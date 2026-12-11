package main

// The Network Connectivity API's service connectivity automation (#2141)
// is served on the Compute Engine port, over gRPC and JSON: its policies
// and maps make Compute Engine's Private Service Connect endpoints, in
// process, and Cloud SQL's automatic endpoints (pscAutoConnections) are a
// map of its own. Its paths (/v1/...) never meet Compute Engine's
// (/compute/v1/...).

import (
	"errors"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/grpchttp"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// ncCompute is Compute Engine as the Network Connectivity API asks for it.
type ncCompute struct{ api *compute.Server }

func (c ncCompute) HasNetwork(ref, project string) bool { return c.api.HasNetwork(ref, project) }

func (c ncCompute) Subnetwork(ref, project, region string) (string, bool) {
	return c.api.Subnetwork(ref, project, region)
}

func (c ncCompute) CreateAutoEndpoint(e networkconnectivity.Endpoint) (networkconnectivity.EndpointResult, error) {
	r, err := c.api.CreateAutoEndpoint(compute.AutoEndpoint{Project: e.Project, Region: e.Region, Name: e.Name, Network: e.Network,
		Subnetworks: e.Subnetworks, Target: e.Target, GlobalAccess: e.GlobalAccess, Description: e.Description, IPVersion: e.IPVersion})
	switch {
	case errors.Is(err, compute.ErrNoCompatibleSubnet):
		err = errors.Join(networkconnectivity.ErrNoCompatibleSubnet, err)
	case errors.Is(err, compute.ErrNoSubnetAddress) || (err != nil && strings.Contains(err.Error(), "exhausted")):
		err = errors.Join(networkconnectivity.ErrNoAddress, err)
	}
	return networkconnectivity.EndpointResult{ForwardingRule: r.ForwardingRule, IP: r.IP, Subnetwork: r.Subnetwork,
		PSCConnectionID: r.PSCConnectionID, Operation: r.Operation}, err
}

func (c ncCompute) DeleteAutoEndpoint(fr string) error { return c.api.DeleteAutoEndpoint(fr) }

// Subnetworks are network's regular subnetworks in region, by name, for
// a policy Cloud SQL makes (#2348).
func (c ncCompute) Subnetworks(network, region string) []string {
	p := strings.Split(network, "/")
	if len(p) != 5 {
		return nil
	}
	var out []string
	for _, si := range c.api.ListSubnetworks(p[1]) {
		if si.Network == network && strings.Split(si.Name, "/")[3] == region && (si.Purpose == "" || si.Purpose == "PRIVATE") {
			out = append(out, si.Name)
		}
	}
	sort.Strings(out)
	return out
}

// Network Connectivity Center (#2400): the hubs read Compute Engine's
// networks, subnets, hybrid links and learned routes, and program what
// they exchange, the internal ranges and the policy-based routes on it.
// Compute Engine never calls back: the API pushes, under its own lock.

func (c ncCompute) Network(ref string) (networkconnectivity.Network, bool) {
	ni, ok := c.api.NetworkInfo(ref)
	if !ok {
		return networkconnectivity.Network{}, false
	}
	n := networkconnectivity.Network{Rel: ni.Rel, ID: ni.ID, AutoMode: ni.AutoMode, RoutingMode: ni.RoutingMode}
	for _, p := range ni.Peerings {
		n.Peerings = append(n.Peerings, networkconnectivity.Peering{Name: p.Name, Network: p.Network, State: p.State})
	}
	return n, true
}

func (c ncCompute) Subnets(network string) []networkconnectivity.Subnet {
	p := strings.Split(network, "/")
	if len(p) != 5 {
		return nil
	}
	var out []networkconnectivity.Subnet
	for _, si := range c.api.ListSubnetworks(p[1]) {
		if si.Network != network {
			continue
		}
		sn := networkconnectivity.Subnet{Name: si.Name, Region: strings.Split(si.Name, "/")[3], Range: si.IPCIDRRange,
			IPv6: si.IPv6CIDRRange, Purpose: si.Purpose, ReservedInternalRange: si.ReservedInternalRange}
		for _, s := range si.Secondary {
			sn.Secondary = append(sn.Secondary, s[1])
		}
		out = append(out, sn)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (c ncCompute) Link(ref string) (networkconnectivity.Link, bool) {
	l, ok := c.api.HybridLinkInfo(ref)
	return networkconnectivity.Link{Rel: l.Rel, Network: l.Network, Region: l.Region, IP: l.IP, CanIPForward: l.CanIPForward, HA: l.HA}, ok
}

func (c ncCompute) Learned(network string) []networkconnectivity.Learned {
	var out []networkconnectivity.Learned
	for _, r := range c.api.LearnedRoutes(network) {
		out = append(out, networkconnectivity.Learned{Prefix: r.Prefix, Region: r.Region, Link: r.Link, NextHop: r.NextHop, Priority: r.Priority})
	}
	return out
}

func (c ncCompute) SetDataPlane(d networkconnectivity.DataPlane) {
	st := compute.NCCState{Imports: map[string][]compute.NCCImport{}, Hybrid: map[string][]compute.NCCHybrid{},
		Advertise: d.Advertise, Hub: d.Hub}
	for k, l := range d.Imports {
		for _, i := range l {
			st.Imports[k] = append(st.Imports[k], compute.NCCImport{Network: i.Network, Ranges: i.Ranges})
		}
	}
	for k, l := range d.Hybrid {
		for _, h := range l {
			st.Hybrid[k] = append(st.Hybrid[k], compute.NCCHybrid{Network: h.Network, Links: h.Links, Appliances: h.Appliances})
		}
	}
	c.api.SetNCC(st)
}

func (c ncCompute) SetInternalRanges(l []networkconnectivity.RangeInfo) {
	out := make([]compute.InternalRange, 0, len(l))
	for _, r := range l {
		out = append(out, compute.InternalRange{Name: r.Name, Network: r.Network, CIDR: r.CIDR, Usage: r.Usage,
			Peering: r.Peering, OverlapSubnets: r.OverlapSubnets})
	}
	c.api.SetInternalRanges(out)
}

func (c ncCompute) InternalLB(network, ip string) bool { return c.api.InternalLB(network, ip) }

func (c ncCompute) SetPolicyRoutes(l []networkconnectivity.PolicyRoute) {
	out := make([]compute.PolicyRoute, 0, len(l))
	for _, r := range l {
		out = append(out, compute.PolicyRoute(r))
	}
	c.api.SetPolicyRoutes(out)
}

// syncNetworkConnectivity re-programs the hubs' data plane every few
// seconds, as the networks, links and learned routes it follows change,
// until stopNetworkConnectivity.
func (s *computeService) syncNetworkConnectivity() {
	stop := make(chan struct{})
	s.ncStop = stop
	nc := s.nc
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			nc.SyncDataPlane()
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
}

// startNetworkConnectivity makes the API's server over api, and the
// handler serving it beside Compute Engine's (computeAPI) on one port:
// gRPC and the JSON paths go to it. The port serves h2c for the gRPC.
func (s *computeService) startNetworkConnectivity(api *compute.Server, computeAPI http.Handler) (http.Handler, error) {
	state := ""
	if s.cfg.Mode == config.ModePersistent {
		state = filepath.Join(s.cfg.InstanceDir(), "networkconnectivity.json")
	}
	nc, err := networkconnectivity.NewServer(networkconnectivity.Options{State: state,
		Compute: func() networkconnectivity.Compute { return ncCompute{api: api} }})
	if err != nil {
		return nil, err
	}
	s.nc = nc
	s.syncNetworkConnectivity()
	g := grpchttp.NewServer()
	nc.Register(g)
	s.ncGRPC = g
	rest := networkconnectivity.NewRESTHandler(nc)
	both := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		if nc.Handles(r) {
			rest.ServeHTTP(w, r)
			return
		}
		computeAPI.ServeHTTP(w, r)
	})
	return both, nil
}

// NetworkConnectivity is the Network Connectivity API, available after
// Start; nil without compute.
func (s *computeService) NetworkConnectivity() *networkconnectivity.Server {
	if s == nil {
		return nil
	}
	return s.nc
}

// stopNetworkConnectivity stops the gRPC server after the port's.
func (s *computeService) stopNetworkConnectivity() {
	if s.ncStop != nil {
		close(s.ncStop)
		s.ncStop = nil
	}
	if s.ncGRPC != nil {
		s.ncGRPC.Stop()
	}
}

// sqlAutoConnections are Cloud SQL's automatic endpoints, through the
// Network Connectivity API, when Compute Engine is served.
type sqlAutoConnections struct{ svc *computeService }

func (a sqlAutoConnections) SetAutoConnections(attachment, project, instance string, consumers []sqladmin.AutoConsumer) error {
	nc := a.svc.NetworkConnectivity()
	if nc == nil {
		return nil
	}
	cs := make([]networkconnectivity.Consumer, 0, len(consumers))
	for _, c := range consumers {
		cs = append(cs, networkconnectivity.Consumer{Network: c.Network, Project: c.Project, CreatePolicy: c.CreatePolicy})
	}
	return nc.SetProducer(networkconnectivity.CloudSQLServiceClass, attachment, project, instance, cs)
}

func (a sqlAutoConnections) AutoConnections(attachment string) []sqladmin.AutoConnection {
	nc := a.svc.NetworkConnectivity()
	if nc == nil {
		return nil
	}
	var out []sqladmin.AutoConnection
	for _, c := range nc.Producer(attachment) {
		pol := nc.AutoPolicyOf(attachment, c.Network)
		out = append(out, sqladmin.AutoConnection{Network: c.Network, Project: c.Project, IP: c.IP, Status: c.Status,
			NetworkStatus: c.NetworkStatus, ForwardingRule: c.ForwardingRule, Policy: pol.Policy, PolicyResult: pol.Result})
	}
	return out
}

// valkeyAutomation is service connectivity automation for Memorystore for
// Valkey's PSC auto-created endpoints (#2543), service class
// gcp-memorystore, when Compute Engine is served.
type valkeyAutomation struct{ svc *computeService }

// memorystoreAutomation is Valkey's automation; nil until Compute Engine
// and the Network Connectivity API run.
func (s *computeService) memorystoreAutomation() redisadmin.PSCAutomation {
	if s.NetworkConnectivity() == nil || s.API() == nil {
		return nil
	}
	return valkeyAutomation{svc: s}
}

func (a valkeyAutomation) CompatibleSubnetworks(network, region, ipVersion string) ([]string, bool) {
	nc, api := a.svc.NetworkConnectivity(), a.svc.API()
	if nc == nil || api == nil {
		return nil, false
	}
	subs, ok := nc.PolicySubnetworks(network, region, networkconnectivity.MemorystoreServiceClass)
	if !ok {
		return nil, false
	}
	project := ""
	if p := strings.Split(network, "/"); len(p) > 1 {
		project = p[1]
	}
	return api.CompatibleSubnetworks(subs, project, region, ipVersion), true
}

func (a valkeyAutomation) SetAutoEndpoints(attachment, project, instance string, consumers []redisadmin.AutoConsumer) error {
	nc := a.svc.NetworkConnectivity()
	if nc == nil {
		return nil
	}
	cs := make([]networkconnectivity.Consumer, 0, len(consumers))
	for _, c := range consumers {
		cs = append(cs, networkconnectivity.Consumer{Network: c.Network, Project: c.Project, IPVersion: c.IPVersion})
	}
	return nc.SetProducer(networkconnectivity.MemorystoreServiceClass, attachment, project, instance, cs)
}

func (a valkeyAutomation) AutoEndpoints(attachment string) []redisadmin.AutoEndpoint {
	nc := a.svc.NetworkConnectivity()
	if nc == nil {
		return nil
	}
	var out []redisadmin.AutoEndpoint
	for _, c := range nc.Producer(attachment) {
		out = append(out, redisadmin.AutoEndpoint{Network: c.Network, Project: c.Project, IP: c.IP, Status: c.Status,
			NetworkStatus: c.NetworkStatus, ForwardingRule: c.ForwardingRule, PSCConnectionID: c.PSCConnectionID,
			// serviceAttachment's endpoints serve the instance there.
			Port: components.MemorystorePort})
	}
	return out
}
