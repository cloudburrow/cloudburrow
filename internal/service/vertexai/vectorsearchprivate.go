package vertexai

// Private index endpoints (#2364): an index endpoint on a VPC network
// through VPC Network Peering (`network`), or exposed with Private Service
// Connect (`private_service_connect_config`), as
// https://docs.cloud.google.com/vertex-ai/docs/vector-search/setup/vpc,
// setup/private-service-connect, deploy-index-vpc, query-index-vpc and the
// indexEndpoints REST reference (re-read 2026-12-01) describe them:
//
//   - `network` is "projects/{project}/global/networks/{network}. Where
//     {project} is a project number". The network must exist; "Private
//     services access must already be configured for the network", so a
//     deployment takes its address from a range allocated on it for
//     private services access (a global address of purpose VPC_PEERING):
//     from reserved_ip_ranges when the deployment names them ("If set, we
//     will deploy the index within the provided ip ranges"), else any. A
//     network with no such range has no private services access, and the
//     deployment is refused. The deployed index answers its address as
//     private_endpoints.match_grpc_address.
//   - deployment_group "can be no longer than 64 characters"; "one
//     deploymentGroup (except 'default') can only be used with the same
//     reservedIpRanges", and "we only support up to 5 deployment groups (not
//     including 'default')" on an endpoint.
//   - With Private Service Connect (enable_private_service_connect, and
//     project_allowlist, "A list of Projects from which the forwarding rule
//     will target the service attachment"), each deployed index answers a
//     service attachment, private_endpoints.service_attachment, which a
//     consumer's forwarding rule (Compute Engine's endpoint for a published
//     service) targets: ACCEPTED for a project on the allow list, PENDING
//     for another. psc_automation_configs (project_id, network) ask service
//     connectivity automation for such endpoints: the Network Connectivity
//     API makes each, when the consumer network has a service connection
//     policy of service class gcp-vertexai in the region ("Automation allows
//     only one IP address per project per network"), and the deployed index
//     answers private_endpoints.psc_automated_endpoints (match_address, the
//     endpoint's IP) and each config's ip_address, forwarding_rule, state
//     and error_message.
//   - A VM on the network queries the deployed index at that address, "at
//     port 10000 and call the Match or BatchMatch method" of
//     google.cloud.aiplatform.container.v1.MatchService (plaintext gRPC, as
//     the Python SDK's insecure channel dials it); the Python SDK's
//     read_index_datapoints calls its BatchGetEmbeddings. Compute Engine's
//     VPC model carries a VM's connections to the address, or to its
//     endpoint's, to the endpoint's listener on this machine (vsPlane),
//     which serves that MatchService for the endpoint's deployed indexes.
//   - The private endpoints are not served at the regional API: "You must
//     make calls to these APIs from a client running in the same VPC", so
//     FindNeighbors and ReadIndexDatapoints on one are FAILED_PRECONDITION.
//
// UNVERIFIED (re-read 2026-12-01, the same pages, which quote no error):
// every refusal's code and text below; the service attachment's name, in
// the form projects/TENANT_PROJECT/regions/REGION/serviceAttachments/NAME
// with a tenant project and name of CloudBurrow's; that the endpoint's own
// project is not implicitly on its allow list; and the order addresses are
// taken from a range (from its top, so they do not meet Cloud SQL's, which
// start at its bottom).

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai/matchcontainerpb"
)

// VectorMatchPort is the port a private deployed index is queried at.
const VectorMatchPort = 10000

// VectorSearchServiceClass is the service class of Vector Search's
// service connectivity automation.
const VectorSearchServiceClass = "gcp-vertexai"

const (
	vsMaxDeploymentGroup  = 64
	vsMaxDeploymentGroups = 5
)

// VectorNetworks is Compute Engine's VPC networks, as private endpoints
// check them.
type VectorNetworks interface {
	// ResolveNetwork is the network ref (projects/{project number or
	// ID}/global/networks/N) as Compute Engine names it
	// (projects/PROJECT_ID/global/networks/N), false when it has none;
	// project is the asking resource's, whose number ref may give.
	ResolveNetwork(ref, project string) (string, bool)
	// AllocatedRange is the VPC_PEERING range name on network.
	AllocatedRange(network, name string) (*net.IPNet, bool)
	// AllocatedRanges are every VPC_PEERING range on network, by name.
	AllocatedRanges(network string) map[string]*net.IPNet
}

// VectorConsumer is one psc_automation_configs entry: the consumer
// network (as ResolveNetwork names it) and the project the endpoint is
// made in.
type VectorConsumer struct{ Network, Project string }

// VectorAutoEndpoint is the state of one automated endpoint: its address,
// forwarding rule and connection status (ACTIVE, FAILED, ...), and the
// consumer network's policy state (VALID, CONNECTION_POLICY_MISSING, ...).
type VectorAutoEndpoint struct {
	Network, Project, IP, ForwardingRule, Status, NetworkStatus string
}

// VectorAutomation is the Network Connectivity API's service connectivity
// automation, which makes the automated endpoints.
type VectorAutomation interface {
	SetPSCAutomation(attachment, project, instance string, consumers []VectorConsumer) error
	PSCAutomation(attachment string) []VectorAutoEndpoint
}

// SetVectorNetworks gives Vector Search's private endpoints Compute
// Engine's networks and the Network Connectivity API's automation (either
// nil when not served).
func (s *Server) SetVectorNetworks(nets VectorNetworks, auto VectorAutomation) {
	st := s.vectors()
	st.mu.Lock()
	st.nets, st.auto = nets, auto
	pending := st.automationLocked()
	st.mu.Unlock()
	s.applyAutomation(pending)
}

// VectorPrivateEndpoint is a private deployed index's address and where
// a connection to it goes: Listener, 127.0.0.1:PORT on this machine.
type VectorPrivateEndpoint struct {
	// Network is a VPC endpoint's network (projects/PROJECT_ID/global/
	// networks/N) and IP its deployed index's match_grpc_address; both are
	// empty for a Private Service Connect attachment.
	Network, IP string
	// Name names it in the guest's ruleset, Endpoint is its index
	// endpoint.
	Name, Endpoint string
	Listener       string
}

type vsAttachment struct {
	ep VectorPrivateEndpoint
	// allowed are the projects (IDs or numbers) accepted.
	allowed []string
}

// vsSnapshot is what Compute Engine asks for under its own lock: kept
// apart from st.mu, which is held while Compute Engine is asked for
// networks.
type vsSnapshot struct {
	vpc []VectorPrivateEndpoint
	psc map[string]vsAttachment
}

// VectorPrivateEndpoints are the deployed indexes on network (as
// ResolveNetwork names it), for Compute Engine's VPC model.
func (s *Server) VectorPrivateEndpoints(network string) []VectorPrivateEndpoint {
	snap := s.vsSnap.Load()
	if snap == nil {
		return nil
	}
	var out []VectorPrivateEndpoint
	for _, e := range snap.vpc {
		if e.Network == network {
			out = append(out, e)
		}
	}
	return out
}

// VectorNetworkUsers are the index endpoints on network, which keep it
// from being deleted.
func (s *Server) VectorNetworkUsers(network string) []string {
	snap := s.vsSnap.Load()
	if snap == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range snap.vpc {
		if e.Network == network && !seen[e.Endpoint] {
			seen[e.Endpoint] = true
			out = append(out, "Agent Platform Vector Search index endpoint "+e.Endpoint)
		}
	}
	return out
}

// VectorServiceAttachment resolves a Private Service Connect endpoint's
// target to a deployed index: where its connections go, and whether
// consumer (a project ID) is accepted.
func (s *Server) VectorServiceAttachment(link, consumer string) (VectorPrivateEndpoint, bool, bool) {
	snap := s.vsSnap.Load()
	if snap == nil {
		return VectorPrivateEndpoint{}, false, false
	}
	a, ok := snap.psc[link]
	if !ok {
		return VectorPrivateEndpoint{}, false, false
	}
	number := strconv.FormatInt(resource.ProjectNumber(consumer), 10)
	for _, p := range a.allowed {
		if p == consumer || p == number {
			return a.ep, true, true
		}
	}
	return a.ep, false, true
}

// ---- endpoint and deployment checks

var vsNetworkRE = regexp.MustCompile(`^projects/([^/]+)/global/networks/([^/]+)$`)

// vsEndpointKind is an endpoint's access: public, on a VPC network or
// with Private Service Connect.
func vsIsPSC(e *aiplatformpb.IndexEndpoint) bool {
	return e.GetEnablePrivateServiceConnect() || e.GetPrivateServiceConnectConfig().GetEnablePrivateServiceConnect()
}

func vsIsPrivate(e *aiplatformpb.IndexEndpoint) bool { return e.GetNetwork() != "" || vsIsPSC(e) }

// resolveNetwork is ref as Compute Engine names it. Without Compute
// Engine, a network of the endpoint's own project (by number or ID) is
// named by the project's ID, and any other is kept.
func (st *vsStore) resolveNetwork(field, ref, project string) (string, error) {
	m := vsNetworkRE.FindStringSubmatch(ref)
	if m == nil {
		return "", apierror.InvalidArgument("%s %q is invalid: it must be projects/{project}/global/networks/{network}, where {project} is a project number",
			field, ref)
	}
	if st.nets == nil {
		if m[1] == strconv.FormatInt(resource.ProjectNumber(project), 10) {
			return "projects/" + project + "/global/networks/" + m[2], nil
		}
		return ref, nil
	}
	rel, ok := st.nets.ResolveNetwork(ref, project)
	if !ok {
		return "", apierror.InvalidArgument("%s %s: the network is not found", field, ref)
	}
	return rel, nil
}

// checkNetworking checks a new endpoint's access fields.
func (st *vsStore) checkNetworking(project string, in *aiplatformpb.IndexEndpoint) error {
	psc := vsIsPSC(in)
	if in.GetPublicEndpointEnabled() && (in.GetNetwork() != "" || psc) {
		return apierror.InvalidArgument("index_endpoint.public_endpoint_enabled cannot be set with network or private_service_connect_config: " +
			"an index endpoint is public, on a VPC network, or Private Service Connect")
	}
	if in.GetNetwork() != "" && psc {
		return apierror.InvalidArgument("index_endpoint.network and private_service_connect_config cannot both be set")
	}
	if c := in.GetPrivateServiceConnectConfig(); c != nil {
		if !c.GetEnablePrivateServiceConnect() && (len(c.GetProjectAllowlist()) > 0 || len(c.GetPscAutomationConfigs()) > 0) {
			return apierror.InvalidArgument("index_endpoint.private_service_connect_config.enable_private_service_connect is required " +
				"with project_allowlist")
		}
		if len(c.GetPscAutomationConfigs()) > 0 {
			return apierror.InvalidArgument("index_endpoint.private_service_connect_config.psc_automation_configs is used by online " +
				"inference endpoints only: a Vector Search deployment asks for its endpoints with deployed_index.psc_automation_configs")
		}
		if c.GetServiceAttachment() != "" {
			return apierror.InvalidArgument("index_endpoint.private_service_connect_config.service_attachment is output only")
		}
		for i, p := range c.GetProjectAllowlist() {
			if strings.TrimSpace(p) == "" {
				return apierror.InvalidArgument("index_endpoint.private_service_connect_config.project_allowlist[%d] is empty", i)
			}
		}
	}
	if in.GetNetwork() != "" {
		if _, err := st.resolveNetwork("index_endpoint.network", in.GetNetwork(), project); err != nil {
			return err
		}
	}
	if !in.GetPublicEndpointEnabled() && in.GetNetwork() == "" && !psc {
		return apierror.InvalidArgument("index_endpoint must be public (public_endpoint_enabled), on a VPC network (network) " +
			"or use Private Service Connect (private_service_connect_config)")
	}
	return nil
}

// checkDeployNetworking checks the deployment d's access fields on e, and
// fills its private endpoints; the caller holds st.mu.
func (st *vsStore) checkDeployNetworking(e *aiplatformpb.IndexEndpoint, d *aiplatformpb.DeployedIndex) error {
	project := strings.Split(e.GetName(), "/")[1]
	if len(d.GetDeploymentGroup()) > vsMaxDeploymentGroup {
		return apierror.InvalidArgument("deployed_index.deployment_group %q is longer than %d characters", d.GetDeploymentGroup(), vsMaxDeploymentGroup)
	}
	if len(d.GetReservedIpRanges()) > 0 && e.GetNetwork() == "" {
		return apierror.InvalidArgument("deployed_index.reserved_ip_ranges apply to an IndexEndpoint on a VPC network (network); %s is not on one", e.GetName())
	}
	if len(d.GetPscAutomationConfigs()) > 0 && !vsIsPSC(e) {
		return apierror.InvalidArgument("deployed_index.psc_automation_configs apply to an IndexEndpoint with Private Service Connect; %s does not use it", e.GetName())
	}
	if g := d.GetDeploymentGroup(); g != "default" {
		groups := map[string]bool{g: true}
		want := strings.Join(sortedCopy(d.GetReservedIpRanges()), ",")
		for _, x := range e.GetDeployedIndexes() {
			if x.GetDeploymentGroup() == "default" || x.GetDeploymentGroup() == "" {
				continue
			}
			groups[x.GetDeploymentGroup()] = true
			if x.GetDeploymentGroup() == g && strings.Join(sortedCopy(x.GetReservedIpRanges()), ",") != want {
				return apierror.InvalidArgument("deployed_index.deployment_group %q is used by DeployedIndex `%s` with reserved_ip_ranges %v: "+
					"a deployment group other than default can only be used with the same reserved_ip_ranges", g, x.GetId(), x.GetReservedIpRanges())
			}
		}
		if len(groups) > vsMaxDeploymentGroups {
			return apierror.InvalidArgument("IndexEndpoint `%s` would have %d deployment groups besides default: at most %d are supported",
				e.GetName(), len(groups), vsMaxDeploymentGroups)
		}
	}
	d.PrivateEndpoints = nil
	switch {
	case e.GetNetwork() != "":
		ip, err := st.vpcAddress(e, d)
		if err != nil {
			return err
		}
		d.PrivateEndpoints = &aiplatformpb.IndexPrivateEndpoints{MatchGrpcAddress: ip}
	case vsIsPSC(e):
		seen := map[string]bool{}
		for i, c := range d.GetPscAutomationConfigs() {
			f := fmt.Sprintf("deployed_index.psc_automation_configs[%d]", i)
			if c.GetProjectId() == "" || c.GetNetwork() == "" {
				return apierror.InvalidArgument("%s needs project_id and network", f)
			}
			if c.GetIpAddress() != "" || c.GetForwardingRule() != "" || c.GetState() != aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_UNSPECIFIED ||
				c.GetErrorMessage() != "" {
				return apierror.InvalidArgument("%s sets an output only field (ip_address, forwarding_rule, state, error_message)", f)
			}
			rel, err := st.resolveNetwork(f+".network", c.GetNetwork(), project)
			if err != nil {
				return err
			}
			k := c.GetProjectId() + "|" + rel
			if seen[k] {
				return apierror.InvalidArgument("%s repeats project %s and network %s: automation allows only one IP address per project per network",
					f, c.GetProjectId(), c.GetNetwork())
			}
			seen[k] = true
		}
		d.PrivateEndpoints = &aiplatformpb.IndexPrivateEndpoints{ServiceAttachment: vsServiceAttachment(e.GetName(), d.GetId())}
	}
	return nil
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// vsFallbackRange is where a VPC deployment's address is taken from when
// Compute Engine is not served, so no allocated range can be read.
var vsFallbackRange = &net.IPNet{IP: net.IPv4(10, 114, 0, 0).To4(), Mask: net.CIDRMask(16, 32)}

// vpcAddress is a VPC deployment's match_grpc_address: the highest free
// address of its reserved ranges, else of every range allocated on the
// endpoint's network.
func (st *vsStore) vpcAddress(e *aiplatformpb.IndexEndpoint, d *aiplatformpb.DeployedIndex) (string, error) {
	project := strings.Split(e.GetName(), "/")[1]
	network, err := st.resolveNetwork("index_endpoint.network", e.GetNetwork(), project)
	if err != nil {
		return "", err
	}
	ranges := map[string]*net.IPNet{}
	switch {
	case st.nets == nil:
		ranges[""] = vsFallbackRange
	case len(d.GetReservedIpRanges()) > 0:
		for _, n := range d.GetReservedIpRanges() {
			r, ok := st.nets.AllocatedRange(network, n)
			if !ok {
				return "", apierror.InvalidArgument("deployed_index.reserved_ip_ranges: %q is not a range allocated for private services access "+
					"(a global address of purpose VPC_PEERING) and connected to servicenetworking.googleapis.com on %s", n, e.GetNetwork())
			}
			ranges[n] = r
		}
	default:
		ranges = st.nets.AllocatedRanges(network)
	}
	if len(ranges) == 0 {
		return "", apierror.FailedPrecondition("The network %s has no private services access: allocate an IP range on it (a global address of "+
			"purpose VPC_PEERING) and connect it to servicenetworking.googleapis.com before deploying to IndexEndpoint `%s`", e.GetNetwork(), e.GetName())
	}
	used := map[string]bool{}
	for _, x := range st.endpoints {
		for _, y := range x.GetDeployedIndexes() {
			if a := y.GetPrivateEndpoints().GetMatchGrpcAddress(); a != "" {
				used[a] = true
			}
		}
	}
	names := make([]string, 0, len(ranges))
	for n := range ranges {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := ranges[n]
		base := binary.BigEndian.Uint32(r.IP.To4())
		ones, bits := r.Mask.Size()
		size := uint32(1) << uint(bits-ones)
		for off := size - 2; off >= 2 && off < size; off-- {
			b := make(net.IP, 4)
			binary.BigEndian.PutUint32(b, base+off)
			if !used[b.String()] {
				return b.String(), nil
			}
		}
	}
	return "", apierror.FailedPrecondition("The IP ranges %v on %s have no free address for DeployedIndex `%s`", names, e.GetNetwork(), d.GetId())
}

// vsServiceAttachment is a Private Service Connect deployment's service
// attachment, stable for its endpoint and ID.
func vsServiceAttachment(endpoint, id string) string {
	h := crc32.ChecksumIEEE([]byte(endpoint + "|" + id))
	region := strings.Split(endpoint, "/")[3]
	return fmt.Sprintf("projects/%d/regions/%s/serviceAttachments/sa-gkedpm-%08x%04x", 200000000000+uint64(h)%700000000000, region, h, h>>16)
}

// ---- views

// endpointView is e as the API answers it: its automated endpoints' state
// now. The caller holds st.mu.
func (st *vsStore) endpointView(e *aiplatformpb.IndexEndpoint) *aiplatformpb.IndexEndpoint {
	out := proto.Clone(e).(*aiplatformpb.IndexEndpoint)
	if !vsIsPSC(out) {
		return out
	}
	for _, d := range out.GetDeployedIndexes() {
		st.fillAutomation(d)
	}
	return out
}

// fillAutomation sets d's psc_automation_configs' outputs and its
// psc_automated_endpoints from the automation's state.
func (st *vsStore) fillAutomation(d *aiplatformpb.DeployedIndex) {
	if len(d.GetPscAutomationConfigs()) == 0 || d.GetPrivateEndpoints() == nil {
		return
	}
	var got []VectorAutoEndpoint
	if st.auto != nil {
		got = st.auto.PSCAutomation(d.GetPrivateEndpoints().GetServiceAttachment())
	}
	project := strings.Split(d.GetIndex(), "/")[1]
	d.PrivateEndpoints.PscAutomatedEndpoints = nil
	for _, c := range d.GetPscAutomationConfigs() {
		rel, err := st.resolveNetwork("network", c.GetNetwork(), project)
		var a *VectorAutoEndpoint
		for i := range got {
			if err == nil && got[i].Network == rel && got[i].Project == c.GetProjectId() {
				a = &got[i]
			}
		}
		c.IpAddress, c.ForwardingRule, c.ErrorMessage = "", "", ""
		switch {
		case st.auto == nil:
			c.State = aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_FAILED
			c.ErrorMessage = "Service connectivity automation needs Compute Engine, which this CloudBurrow instance does not serve"
		case a != nil && a.Status == "ACTIVE" && a.IP != "":
			c.State = aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_SUCCESSFUL
			c.IpAddress, c.ForwardingRule = a.IP, a.ForwardingRule
			d.PrivateEndpoints.PscAutomatedEndpoints = append(d.PrivateEndpoints.PscAutomatedEndpoints,
				&aiplatformpb.PscAutomatedEndpoints{ProjectId: c.GetProjectId(), Network: c.GetNetwork(), MatchAddress: a.IP})
		case a != nil && a.NetworkStatus == "CONNECTION_POLICY_MISSING":
			c.State = aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_FAILED
			c.ErrorMessage = fmt.Sprintf("No service connection policy for service class %s on network %s in the deployment's region: "+
				"create one to have the endpoint made", VectorSearchServiceClass, c.GetNetwork())
		case a != nil && a.NetworkStatus != "" && a.NetworkStatus != "VALID":
			c.State = aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_FAILED
			c.ErrorMessage = "The service connection policy refused the endpoint: " + a.NetworkStatus
		default:
			c.State = aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_FAILED
			c.ErrorMessage = "The endpoint could not be made"
			if a != nil && a.Status != "" {
				c.ErrorMessage += ": " + a.Status
			}
		}
	}
}

// ---- the listeners and the snapshot

// vsPlane is one private endpoint's listener: the container MatchService
// for its deployed indexes.
type vsPlane struct {
	addr string
	srv  *grpc.Server
}

// syncPlanesLocked starts a listener for each private endpoint with a
// deployed index, stops the others', and publishes the snapshot. The
// caller holds st.mu.
func (st *vsStore) syncPlanesLocked() {
	want := map[string]bool{}
	for n, e := range st.endpoints {
		if vsIsPrivate(e) && len(e.GetDeployedIndexes()) > 0 {
			want[n] = true
		}
	}
	for n, p := range st.planes {
		if !want[n] {
			p.srv.Stop()
			delete(st.planes, n)
		}
	}
	for n := range want {
		if _, ok := st.planes[n]; ok {
			continue
		}
		ln, err := portrange.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			continue
		}
		g := grpc.NewServer()
		matchcontainerpb.RegisterMatchServiceServer(g, &containerMatch{s: st.srv, endpoint: n})
		go func() { _ = g.Serve(ln) }()
		st.planes[n] = &vsPlane{addr: ln.Addr().String(), srv: g}
	}
	st.publishLocked()
}

// publishLocked publishes the private endpoints for Compute Engine.
func (st *vsStore) publishLocked() {
	snap := &vsSnapshot{psc: map[string]vsAttachment{}}
	for _, n := range sortedNames(st.endpoints) {
		e, p := st.endpoints[n], st.planes[n]
		if p == nil {
			continue
		}
		project := strings.Split(n, "/")[1]
		for _, d := range e.GetDeployedIndexes() {
			name := "vectorsearch " + strings.Split(n, "/")[5] + "/" + d.GetId()
			switch {
			case e.GetNetwork() != "":
				network, err := st.resolveNetwork("network", e.GetNetwork(), project)
				ip := d.GetPrivateEndpoints().GetMatchGrpcAddress()
				if err != nil || ip == "" {
					continue
				}
				snap.vpc = append(snap.vpc, VectorPrivateEndpoint{Network: network, IP: ip, Name: name, Endpoint: n, Listener: p.addr})
			case vsIsPSC(e):
				att := d.GetPrivateEndpoints().GetServiceAttachment()
				if att == "" {
					continue
				}
				allowed := append([]string(nil), e.GetPrivateServiceConnectConfig().GetProjectAllowlist()...)
				for _, c := range d.GetPscAutomationConfigs() {
					allowed = append(allowed, c.GetProjectId())
				}
				snap.psc[att] = vsAttachment{ep: VectorPrivateEndpoint{Name: name, Endpoint: n, Listener: p.addr}, allowed: allowed}
			}
		}
	}
	st.srv.vsSnap.Store(snap)
}

// stopVectorPlanes stops the private endpoints' listeners, as the
// instance stops.
func (s *Server) stopVectorPlanes() {
	s.mu.RLock()
	st := s.vs
	s.mu.RUnlock()
	if st != nil {
		st.stopPlanes()
	}
}

// stopPlanes stops every listener.
func (st *vsStore) stopPlanes() {
	st.mu.Lock()
	defer st.mu.Unlock()
	for n, p := range st.planes {
		p.srv.Stop()
		delete(st.planes, n)
	}
	st.publishLocked()
}

// vsAutomationCall is one deployment's automated endpoints, as asked of
// the automation after st.mu is released.
type vsAutomationCall struct {
	attachment, project, instance string
	consumers                     []VectorConsumer
}

// automationLocked is every Private Service Connect deployment's
// automation, for the automation to make what it lacks. The caller holds
// st.mu.
func (st *vsStore) automationLocked() []vsAutomationCall {
	if st.auto == nil {
		return nil
	}
	var out []vsAutomationCall
	for _, n := range sortedNames(st.endpoints) {
		for _, d := range st.endpoints[n].GetDeployedIndexes() {
			if c, ok := st.automationOfLocked(n, d); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// automationOfLocked is d's automation call, false when it has none.
func (st *vsStore) automationOfLocked(endpoint string, d *aiplatformpb.DeployedIndex) (vsAutomationCall, bool) {
	att := d.GetPrivateEndpoints().GetServiceAttachment()
	if att == "" || len(d.GetPscAutomationConfigs()) == 0 {
		return vsAutomationCall{}, false
	}
	project := strings.Split(endpoint, "/")[1]
	c := vsAutomationCall{attachment: att, project: project, instance: endpoint + "/deployedIndexes/" + d.GetId()}
	for _, x := range d.GetPscAutomationConfigs() {
		if rel, err := st.resolveNetwork("network", x.GetNetwork(), project); err == nil {
			c.consumers = append(c.consumers, VectorConsumer{Network: rel, Project: x.GetProjectId()})
		}
	}
	return c, true
}

// applyAutomation asks the automation for calls' endpoints; st.mu is not
// held, as it makes them in Compute Engine, which asks for the snapshot.
func (s *Server) applyAutomation(calls []vsAutomationCall) {
	st := s.vectors()
	st.mu.Lock()
	auto := st.auto
	st.mu.Unlock()
	if auto == nil {
		return
	}
	for _, c := range calls {
		_ = auto.SetPSCAutomation(c.attachment, c.project, c.instance, c.consumers)
	}
}

// vsAutomationMu orders automation calls, so a deployment's and its
// undeployment's never cross.
var vsAutomationMu sync.Mutex

// automate applies calls in order.
func (s *Server) automate(calls ...vsAutomationCall) {
	vsAutomationMu.Lock()
	defer vsAutomationMu.Unlock()
	s.applyAutomation(calls)
}

// checkPrivateQuery refuses a query at the regional API of a private
// endpoint, which is queried in its network.
func checkPublicQuery(e *aiplatformpb.IndexEndpoint) error {
	if !vsIsPrivate(e) {
		return nil
	}
	how := "on its network at its deployed index's private_endpoints.match_grpc_address"
	if vsIsPSC(e) {
		how = "through a Private Service Connect endpoint (a forwarding rule) targeting its deployed index's private_endpoints.service_attachment"
	}
	return apierror.FailedPrecondition("IndexEndpoint `%s` is not a public endpoint: query it %s, port %d, with "+
		"google.cloud.aiplatform.container.v1.MatchService", e.GetName(), how, VectorMatchPort)
}

// queryContext bounds the key checks of a query on a private listener.
func queryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return cmekContext()
}
