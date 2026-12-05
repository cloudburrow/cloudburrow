package compute

// The Service Networking API (servicenetworking.googleapis.com v1, #2476),
// as Google publishes it: JSON only, since Google publishes no gRPC proto
// for it (its client libraries are the discovery-generated ones, such as
// google.golang.org/api/servicenetworking/v1). It is served on the Compute
// Engine port, beside the API whose networks it peers; its paths (/v1/
// services/..., /v1/operations...) never meet Compute Engine's
// (/compute/v1/...) nor the location-scoped APIs' (/v1/projects/...).
//
// Served, from the API reference
// (https://cloud.google.com/service-infrastructure/docs/service-networking/reference/rest,
// read 2026-12-03):
//   - services.connections.create, list, patch and deleteConnection: the
//     private connection is the consumer network's VPC peering
//     servicenetworking-googleapis-com (ConnectServiceNetworking) with the
//     reserved ranges, each a VPC_PEERING global address of the network;
//   - services.searchRange: a free sub-range of the requested prefix
//     length inside the connection's reserved ranges, away from every
//     address a producer (Cloud SQL, AlloyDB) holds there;
//   - services.projects.global.networks.peeredDnsDomains create, list and
//     delete: records on the consumer network (no resolver forwards them
//     here: Cloud DNS's peering zones are separate);
//   - operations.get, list, delete and cancel. Every mutation finishes
//     before it answers, so its operation is done when returned.
//
//   - services.projects.global.networks.get and updateConsumerConfig, and
//     the VPC Service Controls methods (#2482, servicenetworkingconsumer.go).
//
// Every other method (addSubnetwork, validate, the dnsRecordSets,
// dnsZones and roles methods) is a service producer's, or needs Google's
// own producer project, and answers 501.
//
// The connection's network is projects/{project}/global/networks/{network}
// with {project} the consumer project's number, as Google names it; a
// project ID is accepted too, and the answer names the network by number.
// Errors Google documents are used word for word where it gives them
// ("Cannot modify allocated ranges in CreateConnection. Please use
// UpdateConnection.", which Terraform's provider matches, and "Producer
// services (e.g. CloudSQL, Cloud Memstore, etc.) are still using this
// connection." from configure-private-services-access's troubleshooting,
// both read 2026-12-03); the others' wording is UNVERIFIED (re-read 2026-12-03).

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// ServiceNetworkingService is the one service producer whose consumer
// connections this API makes.
const ServiceNetworkingService = "servicenetworking.googleapis.com"

// serviceNetworkingPeeredDNS marks a network's peered DNS domains, by name
// (never returned: render drops "_" fields).
const serviceNetworkingPeeredDNS = "_serviceNetworkingPeeredDnsDomains"

// ServiceNetworkingHandles is whether path is the Service Networking
// API's.
func ServiceNetworkingHandles(path string) bool {
	return strings.HasPrefix(path, "/v1/services/") || path == "/v1/operations" || strings.HasPrefix(path, "/v1/operations/")
}

// snOps are the API's operations, by name (operations/...), kept while
// the server runs.
type snOps struct {
	mu    sync.Mutex
	ops   map[string]map[string]any
	order []string
}

// SetServiceNetworkingUsers makes deleteConnection, patch and searchRange
// see the private IPs producers hold on a network (projects/P/global/
// networks/N): Cloud SQL's and AlloyDB's instances. nil sees none.
func (s *Server) SetServiceNetworkingUsers(f func(network string) []string) {
	s.mu.Lock()
	s.snUsers = f
	s.mu.Unlock()
}

func (s *Server) snUsersOf(network string) []net.IP {
	s.mu.Lock()
	f := s.snUsers
	s.mu.Unlock()
	if f == nil {
		return nil
	}
	var out []net.IP
	for _, ip := range f(network) {
		if a := net.ParseIP(ip).To4(); a != nil {
			out = append(out, a)
		}
	}
	return out
}

// ServiceNetworkingHandler is the API's JSON handler.
func (s *Server) ServiceNetworkingHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, err := s.serveServiceNetworking(r)
		if err != nil {
			apierror.WriteJSON(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		_ = json.NewEncoder(w).Encode(v)
	})
}

var (
	snConnections = regexp.MustCompile(`^services/([^/:]+)/connections$`)
	snConnection  = regexp.MustCompile(`^services/([^/:]+)/connections/([^/:]+)(:deleteConnection)?$`)
	snSearchRange = regexp.MustCompile(`^services/([^/:]+):searchRange$`)
	snPeeredDNS   = regexp.MustCompile(`^services/([^/:]+)/projects/([^/]+)/global/networks/([^/:]+)/peeredDnsDomains(?:/([^/:]+))?$`)
	snOperation   = regexp.MustCompile(`^operations/([^/:]+)(:cancel)?$`)
	snDNSName     = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

func (s *Server) serveServiceNetworking(r *http.Request) (any, error) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	q := r.URL.Query()
	body := map[string]any{}
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPatch) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err.Error() != "EOF" {
			return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
		}
	}
	switch {
	case path == "operations" && r.Method == http.MethodGet:
		return s.snListOperations(q.Get("filter")), nil
	case snOperation.MatchString(path):
		m := snOperation.FindStringSubmatch(path)
		return s.snOperation(r.Method, "operations/"+m[1], m[2] != "")
	case snConnections.MatchString(path):
		m := snConnections.FindStringSubmatch(path)
		if err := snService(m[1]); err != nil {
			return nil, err
		}
		switch r.Method {
		case http.MethodPost:
			return s.snCreateConnection(body)
		case http.MethodGet:
			return s.snListConnections(q.Get("network"))
		}
	case snConnection.MatchString(path):
		m := snConnection.FindStringSubmatch(path)
		if err := snService(m[1]); err != nil {
			return nil, err
		}
		switch r.Method {
		case http.MethodPost:
			return s.snDeleteConnection(body)
		case http.MethodPatch:
			return s.snPatchConnection(body, q.Get("updateMask"), q.Get("force") == "true")
		}
	case snSearchRange.MatchString(path) && r.Method == http.MethodPost:
		m := snSearchRange.FindStringSubmatch(path)
		if err := snService(m[1]); err != nil {
			return nil, err
		}
		return s.snSearchRange(body)
	case snPeeredDNS.MatchString(path):
		m := snPeeredDNS.FindStringSubmatch(path)
		if err := snService(m[1]); err != nil {
			return nil, err
		}
		return s.snPeeredDNSDomains(r.Method, "projects/"+m[2]+"/global/networks/"+m[3], m[4], body)
	}
	if v, ok, err := s.serveServiceNetworkingConsumer(r, path, body); ok {
		return v, err
	}
	return nil, apierror.Unimplemented("Not available locally: Service Networking's %s %s is not served (only services.connections, "+
		"services.searchRange, peeredDnsDomains, networks.get, updateConsumerConfig, the VPC Service Controls methods and operations are).", r.Method, r.URL.Path)
}

func snService(name string) error {
	if name != ServiceNetworkingService {
		return apierror.InvalidArgument("Service 'services/%s' is not a service producer that private services access connects to here; "+
			"the service is services/%s.", name, ServiceNetworkingService)
	}
	return nil
}

// snNetwork resolves a consumer network as Service Networking names it,
// and the name it answers with (by project number).
func (s *Server) snNetwork(ref string) (rel, numbered string, err error) {
	if ref == "" {
		return "", "", apierror.InvalidArgument("network is required: projects/{project}/global/networks/{network}, {project} the project's number.")
	}
	rel, ok := s.ResolveNetwork(ref, "")
	if !ok {
		return "", "", apierror.NotFound("Network '%s' not found.", ref)
	}
	p := strings.Split(rel, "/")
	return rel, "projects/" + strconv.FormatInt(resource.ProjectNumber(p[1]), 10) + "/global/networks/" + p[4], nil
}

func snConnectionJSON(numbered string, ranges []string) map[string]any {
	if ranges == nil {
		ranges = []string{}
	}
	return map[string]any{"network": numbered, "reservedPeeringRanges": ranges, "peering": ServiceNetworkingPeering,
		"service": "services/" + ServiceNetworkingService}
}

func snStrings(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, e := range l {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// snCheckRanges is the error Google gives a reserved range that is not a
// VPC_PEERING range of network, nil when every one is.
func (s *Server) snCheckRanges(network string, ranges []string) error {
	if len(ranges) == 0 {
		return apierror.InvalidArgument("reservedPeeringRanges: at least one allocated IP range is required.")
	}
	have := s.AllocatedRanges(network)
	for _, r := range ranges {
		if _, ok := have[r]; !ok {
			return apierror.FailedPrecondition("Allocated IP range '%s' not found in network.", r)
		}
	}
	return nil
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, ",") == strings.Join(y, ",")
}

func (s *Server) snCreateConnection(body map[string]any) (any, error) {
	rel, numbered, err := s.snNetwork(str(body, "network"))
	if err != nil {
		return nil, err
	}
	if err := s.CreateServiceNetworkingConnection(rel, snStrings(body["reservedPeeringRanges"])); err != nil {
		if _, ok := err.(*apierror.Error); ok {
			return s.snFailed(err), nil
		}
		return nil, err
	}
	have, _ := s.ServiceNetworkingRanges(rel)
	return s.snDone(snConnectionJSON(numbered, have), "google.cloud.servicenetworking.v1.Connection"), nil
}

// CreateServiceNetworkingConnection is services.connections.create on
// network (projects/P/global/networks/N): every range must be one of its
// VPC_PEERING ranges, and a network already connected with other ranges
// is refused, as Google refuses it. The console's Create connection makes
// the connection through it too (#2476).
func (s *Server) CreateServiceNetworkingConnection(network string, ranges []string) error {
	if err := s.snCheckRanges(network, ranges); err != nil {
		return err
	}
	if have, ok := s.ServiceNetworkingRanges(network); ok && !sameSet(have, ranges) {
		return apierror.FailedPrecondition("Cannot modify allocated ranges in CreateConnection. Please use UpdateConnection.")
	}
	return s.ConnectServiceNetworking(network, ranges)
}

func (s *Server) snListConnections(network string) (any, error) {
	rel, numbered, err := s.snNetwork(network)
	if err != nil {
		return nil, err
	}
	out := []any{}
	if have, ok := s.ServiceNetworkingRanges(rel); ok {
		out = append(out, snConnectionJSON(numbered, have))
	}
	return map[string]any{"connections": out}, nil
}

// snInUse are the producers' addresses on network inside ranges (names
// of its VPC_PEERING ranges).
func (s *Server) snInUse(network string, ranges []string) []string {
	have := s.AllocatedRanges(network)
	var out []string
	for _, ip := range s.snUsersOf(network) {
		for _, r := range ranges {
			if n := have[r]; n != nil && n.Contains(ip) {
				out = append(out, ip.String())
			}
		}
	}
	sort.Strings(out)
	return out
}

func (s *Server) snPatchConnection(body map[string]any, mask string, force bool) (any, error) {
	rel, numbered, err := s.snNetwork(str(body, "network"))
	if err != nil {
		return nil, err
	}
	have, ok := s.ServiceNetworkingRanges(rel)
	if !ok {
		return nil, apierror.NotFound("No private services connection found for network '%s'.", numbered)
	}
	if mask != "" && !strings.Contains(","+mask+",", ",reservedPeeringRanges,") && !strings.Contains(","+mask+",", ",reserved_peering_ranges,") {
		return s.snDone(snConnectionJSON(numbered, have), "google.cloud.servicenetworking.v1.Connection"), nil
	}
	ranges := snStrings(body["reservedPeeringRanges"])
	if err := s.snCheckRanges(rel, ranges); err != nil {
		return s.snFailed(err), nil
	}
	if !force {
		var dropped []string
		for _, r := range have {
			if !slices.Contains(ranges, r) {
				dropped = append(dropped, r)
			}
		}
		if used := s.snInUse(rel, dropped); len(used) > 0 {
			return s.snFailed(apierror.FailedPrecondition("Cannot remove allocated ranges %s from the connection: producer services are "+
				"still using addresses in them (%s). Set force to remove them anyway.", strings.Join(dropped, ", "), strings.Join(used, ", "))), nil
		}
	}
	if err := s.ConnectServiceNetworking(rel, ranges); err != nil {
		return nil, err
	}
	have, _ = s.ServiceNetworkingRanges(rel)
	return s.snDone(snConnectionJSON(numbered, have), "google.cloud.servicenetworking.v1.Connection"), nil
}

func (s *Server) snDeleteConnection(body map[string]any) (any, error) {
	rel, numbered, err := s.snNetwork(str(body, "consumerNetwork"))
	if err != nil {
		return nil, err
	}
	have, ok := s.ServiceNetworkingRanges(rel)
	if !ok {
		return nil, apierror.NotFound("No private services connection found for network '%s'.", numbered)
	}
	if used := s.snInUse(rel, have); len(used) > 0 {
		return s.snFailed(apierror.FailedPrecondition("Failed to delete connection; Producer services (e.g. CloudSQL, Cloud Memstore, etc.) " +
			"are still using this connection.")), nil
	}
	if err := s.DisconnectServiceNetworking(rel); err != nil {
		return nil, err
	}
	return s.snDone(map[string]any{}, "google.protobuf.Empty"), nil
}

// DisconnectServiceNetworking removes network's Service Networking
// connection (its servicenetworking-googleapis-com peering).
func (s *Server) DisconnectServiceNetworking(network string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[network]
	if !ok {
		return notFound(network)
	}
	var keep []any
	for _, e := range s.peeringsLocked(o) {
		if m, _ := e.(map[string]any); str(m, "name") == ServiceNetworkingPeering && isServiceNetworkingPeering(m) {
			continue
		}
		keep = append(keep, e)
	}
	if keep == nil {
		delete(o, "peerings")
	} else {
		o["peerings"] = keep
	}
	return s.saveLocked()
}

// ConnectedRanges are network's VPC_PEERING ranges that its Service
// Networking connection reserves, by name: the ranges a producer (Cloud
// SQL, AlloyDB) takes addresses from. A range with no connection is not
// one (#2476): on Google a network with ranges but no connection is not
// peered.
func (s *Server) ConnectedRanges(network string) map[string]*net.IPNet {
	reserved, ok := s.ServiceNetworkingRanges(network)
	if !ok {
		return map[string]*net.IPNet{}
	}
	all := s.AllocatedRanges(network)
	out := map[string]*net.IPNet{}
	for _, r := range reserved {
		if n, ok := all[r]; ok {
			out[r] = n
		}
	}
	return out
}

// ConnectedRange is the range name of network's connection, false when
// it is not one of the connection's reserved ranges.
func (s *Server) ConnectedRange(network, name string) (*net.IPNet, bool) {
	n, ok := s.ConnectedRanges(network)[name]
	return n, ok
}

func (s *Server) snSearchRange(body map[string]any) (any, error) {
	rel, numbered, err := s.snNetwork(str(body, "network"))
	if err != nil {
		return nil, err
	}
	pl, _ := body["ipPrefixLength"].(float64)
	if pl < 8 || pl > 29 {
		return nil, apierror.InvalidArgument("ipPrefixLength must be between 8 and 29, got %v.", pl)
	}
	conn := s.ConnectedRanges(rel)
	if len(conn) == 0 {
		return s.snFailed(apierror.FailedPrecondition("No private services connection found for network '%s'.", numbered)), nil
	}
	used := s.snUsersOf(rel)
	var names []string
	for n := range conn {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		r := conn[name]
		ones, _ := r.Mask.Size()
		if int(pl) < ones || r.IP.To4() == nil {
			continue
		}
		size := uint32(1) << (32 - int(pl))
		base := binary.BigEndian.Uint32(r.IP.To4())
		end := base + uint32(1)<<(32-ones)
	next:
		for v := base; v < end && v >= base; v += size {
			n := &net.IPNet{IP: fromU32(v), Mask: net.CIDRMask(int(pl), 32)}
			for _, ip := range used {
				if n.Contains(ip) {
					continue next
				}
			}
			return s.snDone(map[string]any{"ipCidrRange": n.String(), "network": numbered}, "google.cloud.servicenetworking.v1.Range"), nil
		}
	}
	return s.snFailed(apierror.FailedPrecondition("Couldn't find free blocks in allocated IP ranges. Allocate new ranges for this service provider.")), nil
}

func (s *Server) snPeeredDNSDomains(method, network, name string, body map[string]any) (any, error) {
	rel, _, err := s.snNetwork(network)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[rel]
	if !ok {
		return nil, apierror.NotFound("Network '%s' not found.", network)
	}
	doms, _ := o[serviceNetworkingPeeredDNS].(map[string]any)
	switch {
	case name == "" && method == http.MethodGet:
		var keys []string
		for k := range doms {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := []any{}
		for _, k := range keys {
			out = append(out, map[string]any{"name": k, "dnsSuffix": doms[k]})
		}
		return map[string]any{"peeredDnsDomains": out}, nil
	case name == "" && method == http.MethodPost:
		n, suffix := str(body, "name"), str(body, "dnsSuffix")
		if !snDNSName.MatchString(n) {
			return nil, apierror.InvalidArgument("name: '%s' must be 1-63 lower-case letters, digits or hyphens, starting with a letter.", n)
		}
		if suffix == "" || !strings.HasSuffix(suffix, ".") {
			return nil, apierror.InvalidArgument("dnsSuffix: '%s' must be a DNS name ending with a dot, such as example.com.", suffix)
		}
		if _, ok := doms[n]; ok {
			return nil, apierror.AlreadyExists("Peered DNS domain '%s' already exists.", n)
		}
		if doms == nil {
			doms = map[string]any{}
			o[serviceNetworkingPeeredDNS] = doms
		}
		doms[n] = suffix
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s.snDone(map[string]any{"name": n, "dnsSuffix": suffix}, "google.cloud.servicenetworking.v1.PeeredDnsDomain"), nil
	case name != "" && method == http.MethodDelete:
		if _, ok := doms[name]; !ok {
			return nil, apierror.NotFound("Peered DNS domain '%s' not found.", name)
		}
		delete(doms, name)
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s.snDone(map[string]any{}, "google.protobuf.Empty"), nil
	}
	return nil, apierror.Unimplemented("Not available locally: Service Networking's %s on peeredDnsDomains is not served.", method)
}

// snDone records a finished operation answering response, of type typ.
func (s *Server) snDone(response map[string]any, typ string) map[string]any {
	r := map[string]any{"@type": "type.googleapis.com/" + typ}
	for k, v := range response {
		r[k] = v
	}
	return s.snRecord(map[string]any{"done": true, "response": r})
}

// snFailed records a finished operation that failed with err: Service
// Networking reports most refusals there, not on the call.
func (s *Server) snFailed(err error) map[string]any {
	e := apierror.From(err)
	return s.snRecord(map[string]any{"done": true, "error": map[string]any{"code": int(e.Code), "message": e.Message}})
}

func (s *Server) snRecord(op map[string]any) map[string]any {
	var b [8]byte
	_, _ = rand.Read(b[:])
	op["name"] = "operations/pssn." + hex.EncodeToString(b[:])
	s.snOps.mu.Lock()
	defer s.snOps.mu.Unlock()
	if s.snOps.ops == nil {
		s.snOps.ops = map[string]map[string]any{}
	}
	s.snOps.ops[op["name"].(string)] = op
	s.snOps.order = append(s.snOps.order, op["name"].(string))
	if len(s.snOps.order) > 1000 {
		delete(s.snOps.ops, s.snOps.order[0])
		s.snOps.order = s.snOps.order[1:]
	}
	return op
}

func (s *Server) snOperation(method, name string, cancel bool) (any, error) {
	s.snOps.mu.Lock()
	defer s.snOps.mu.Unlock()
	op, ok := s.snOps.ops[name]
	if !ok {
		return nil, apierror.NotFound("Operation '%s' not found.", name)
	}
	switch {
	case cancel && method == http.MethodPost:
		// Every operation is done: cancelling one does nothing.
		return map[string]any{}, nil
	case !cancel && method == http.MethodGet:
		return op, nil
	case !cancel && method == http.MethodDelete:
		delete(s.snOps.ops, name)
		for i, n := range s.snOps.order {
			if n == name {
				s.snOps.order = append(s.snOps.order[:i], s.snOps.order[i+1:]...)
				break
			}
		}
		return map[string]any{}, nil
	}
	return nil, apierror.Unimplemented("Not available locally: %s on %s.", method, name)
}

func (s *Server) snListOperations(filter string) any {
	s.snOps.mu.Lock()
	defer s.snOps.mu.Unlock()
	out := []any{}
	for _, n := range s.snOps.order {
		op := s.snOps.ops[n]
		if filter == "done=true" || filter == "done = true" {
			if d, _ := op["done"].(bool); !d {
				continue
			}
		}
		out = append(out, op)
	}
	return map[string]any{"operations": out}
}
