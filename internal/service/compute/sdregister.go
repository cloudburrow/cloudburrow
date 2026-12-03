package compute

import (
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Forwarding rules' serviceDirectoryRegistrations (#2357), as these pages
// describe them (read 2026-12-01):
// https://docs.cloud.google.com/service-directory/docs/configuring-ilb-in-sd,
// configuring-netlb-in-sd, load-balancing/docs/internal/ilb-sd-overview,
// vpc/docs/configure-private-service-connect-apis,
// vpc/docs/about-accessing-google-apis-endpoints,
// vpc/docs/configure-private-service-connect-services and the
// forwardingRules REST reference.
//
// A load balancer's rule (a regional internal passthrough or internal
// Application Load Balancer's, or an external passthrough Network Load
// Balancer's) names an existing namespace and service "in the same
// project and region as the forwarding rule"; it registers "an endpoint
// with the same name as the name of the forwarding rule with the specified
// port number (<forwarding rule name>-<port>)", one per port, port 0 for
// all ports, at the rule's address. Registration happens "only at the time
// of forwarding rule creation"; deleting the rule deletes the endpoints.
// "Cross-region internal Application Load Balancers don't support Service
// Directory registrations", and global load balancers are registered
// through the API.
//
// An endpoint for Google APIs registers in a namespace of its network
// ("goog-psc-NETWORK_NAME-NETWORK_ID" unless one is given) in its
// serviceDirectoryRegion (us-central1 unless given); "All endpoints in a
// network must use the same Service Directory region" (and namespace).
// The network's first endpoint makes a private Service Directory zone of
// p.googleapis.com on the network (not with noAutomateDnsZone), and it
// fails when the network already has a p.googleapis.com zone; its records
// are "SERVICE-ENDPOINT.p.googleapis.com" for "some commonly used Google
// APIs". The network's last endpoint takes "the associated Service
// Directory configuration including the DNS zone" with it.
//
// An endpoint for a published service registers in its namespace
// (goog-psc-default unless given; "If you specify a namespace that doesn't
// exist, the namespace is created") a service of the endpoint's name with
// an endpoint "default" at its address and port 443, as the page's manual
// registration describes it. When the producer's attachment has domain
// names, a zone NAMESPACE--REGION of the first is made on the network.
// Neither the namespace nor that zone is deleted with the endpoint.
//
// UNVERIFIED (re-read 2026-12-02; the pages give none): which Google APIs get
// a p.googleapis.com record (pscGoogleAPIs), the endpoint IDs and port of
// a Private Service Connect registration (default, 443), the automatic
// p.googleapis.com zone's name (the namespace's ID), and every refusal's
// wording.

// ServiceDirectory is Service Directory and Cloud DNS as forwarding rules'
// registrations use them. Every method but CreateZone and DeleteZone is
// called with the server's lock held and must not call back into it.
type ServiceDirectory interface {
	// RegisterOwned makes regs for the forwarding rule owner, all or none.
	RegisterOwned(owner string, regs []SDRegistration) error
	// UnregisterOwned removes what owner registered.
	UnregisterOwned(owner string) error
	// DropNamespace deletes the namespace made for owner (a network), with
	// what is in it.
	DropNamespace(owner string) error
	// NamespaceExists is whether the namespace
	// (projects/P/locations/L/namespaces/N) exists.
	NamespaceExists(name string) bool
	// NamespaceServices are a namespace's services' owners by ID ("" for
	// one made through the API).
	NamespaceServices(namespace string) map[string]string
	// PrivateZones are the DNS names of the private zones bound to
	// network.
	PrivateZones(network string) []string
	// ZoneExists is whether project has a zone of that name.
	ZoneExists(project, name string) bool
	// CreateZone makes a private Service Directory zone of dnsName on
	// network, answering from namespace; DeleteZone deletes one. They are
	// called after the lock is released.
	CreateZone(project, name, dnsName, network, namespace string) error
	DeleteZone(project, name string) error
}

// SDRegistration is one service's part of a forwarding rule's
// registration.
type SDRegistration struct {
	Namespace       string // projects/P/locations/L/namespaces/N
	CreateNamespace bool
	NamespaceOwner  string
	Service         string // its ID
	OwnService      bool   // made by the registration, which must not find it
	Endpoints       []SDEndpoint
}

// SDEndpoint is an endpoint a forwarding rule registers.
type SDEndpoint struct {
	ID      string
	Address string
	Port    int
	Network string // projects/NUMBER/locations/global/networks/N
}

// UseServiceDirectory connects Service Directory.
func (s *Server) UseServiceDirectory(sd ServiceDirectory) {
	s.mu.Lock()
	s.sd = sd
	s.mu.Unlock()
}

// pscGoogleAPIs are the APIs an endpoint for Google APIs registers
// (SERVICE-ENDPOINT.p.googleapis.com). Google's pages name storage and
// compute and say "some commonly used Google APIs and services";
// the rest of this list is UNVERIFIED (re-read 2026-12-02).
var pscGoogleAPIs = []string{"bigquery", "cloudkms", "compute", "container", "iam", "logging", "monitoring",
	"pubsub", "run", "secretmanager", "sqladmin", "storage"}

// pscDefaultRegion is an endpoint for Google APIs' Service Directory
// region when neither it nor its network sets one.
const pscDefaultRegion = "us-central1"

// pscDefaultNamespace is an endpoint for a published service's namespace
// when none is given.
const pscDefaultNamespace = "goog-psc-default"

// sdErr is a Service Directory refusal as Compute Engine answers it.
func sdErr(err error) error {
	if err == nil {
		return nil
	}
	st, _ := status.FromError(err)
	msg := "Invalid value for field 'resource.serviceDirectoryRegistrations': " + st.Message()
	switch st.Code() {
	case codes.NotFound:
		return errf(http.StatusNotFound, "notFound", "%s", msg)
	case codes.AlreadyExists:
		return errf(http.StatusConflict, "alreadyExists", "%s", msg)
	}
	return errf(http.StatusBadRequest, "invalid", "%s", msg)
}

// sdRegs are a body's serviceDirectoryRegistrations: at most one ("only
// supports a single Service Directory resource").
func sdRegs(b obj) (obj, bool, error) {
	l := sliceOf(b["serviceDirectoryRegistrations"])
	if len(l) == 0 {
		return nil, false, nil
	}
	if len(l) > 1 {
		return nil, false, invalid("Invalid value for field 'resource.serviceDirectoryRegistrations': only a single Service Directory resource is supported.")
	}
	m, _ := l[0].(map[string]any)
	if m == nil {
		m = obj{}
	}
	return m, true, nil
}

// sdNetwork is network (projects/P/global/networks/N) as Service
// Directory names it.
func sdNetwork(network string) string {
	p := strings.Split(network, "/")
	if len(p) != 5 {
		return ""
	}
	return "projects/" + strconv.FormatInt(resource.ProjectNumber(p[1]), 10) + "/locations/global/networks/" + p[4]
}

// sdNamespaceID is a registration's namespace: its ID, or a name of it
// in project and region (either may be "" to take any).
func sdNamespaceID(ref, project, region string) (id, loc string, err error) {
	if !strings.Contains(ref, "/") {
		return ref, region, nil
	}
	p := strings.Split(ref, "/")
	if len(p) != 6 || p[0] != "projects" || p[2] != "locations" || p[4] != "namespaces" ||
		(p[1] != project && p[1] != strconv.FormatInt(resource.ProjectNumber(project), 10)) || (region != "" && p[3] != region) {
		return "", "", invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].namespace': '%s'. The namespace must be in the forwarding rule's project and region.", ref)
	}
	return p[5], p[3], nil
}

// lbRegisterLocked registers a load balancer's rule o (its address set,
// not yet stored) as b asks.
func (s *Server) lbRegisterLocked(x lbCtx, b, o obj) error {
	reg, ok, err := sdRegs(b)
	if err != nil || !ok {
		return err
	}
	scheme := str(o, "loadBalancingScheme")
	switch {
	case x.region == "":
		return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations': a global forwarding rule's load balancer cannot be registered automatically; register it through the Service Directory API.")
	case scheme != "INTERNAL" && scheme != "INTERNAL_MANAGED" && scheme != "EXTERNAL":
		return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations': only internal load balancers and external passthrough Network Load Balancers register automatically, not load balancing scheme '%s'.", scheme)
	case str(reg, "serviceDirectoryRegion") != "":
		return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].serviceDirectoryRegion': '%s'. It is only used for Private Service Connect endpoints for Google APIs.", str(reg, "serviceDirectoryRegion"))
	case str(reg, "namespace") == "":
		return required("resource.serviceDirectoryRegistrations[0].namespace")
	case str(reg, "service") == "":
		return required("resource.serviceDirectoryRegistrations[0].service")
	}
	if s.sd == nil {
		return unimplemented("Service Directory is not served with this instance's Compute Engine")
	}
	ns, _, err := sdNamespaceID(str(reg, "namespace"), x.project, x.region)
	if err != nil {
		return err
	}
	ports := rulePorts(o)
	if ports == nil {
		ports = []int{0}
	}
	r := SDRegistration{Namespace: "projects/" + x.project + "/locations/" + x.region + "/namespaces/" + ns, Service: str(reg, "service")}
	network := ""
	if strings.HasPrefix(scheme, "INTERNAL") {
		network = sdNetwork(str(o, "network"))
	}
	name := str(o, "name")
	for _, p := range ports {
		r.Endpoints = append(r.Endpoints, SDEndpoint{ID: name + "-" + strconv.Itoa(p), Address: str(o, "IPAddress"), Port: p, Network: network})
	}
	if err := sdErr(s.sd.RegisterOwned(x.rel, []SDRegistration{r})); err != nil {
		return err
	}
	o["serviceDirectoryRegistrations"] = []any{obj{"namespace": ns, "service": r.Service}}
	return nil
}

// pscAPIsRegisterLocked registers rel, an endpoint for Google APIs on
// network at ip (o, not yet stored), as b asks.
func (s *Server) pscAPIsRegisterLocked(project, rel, network, ip string, b, o obj) error {
	reg, given, err := sdRegs(b)
	if err != nil {
		return err
	}
	if s.sd == nil {
		if given {
			return unimplemented("Service Directory is not served with this instance's Compute Engine")
		}
		return nil
	}
	if reg == nil {
		reg = obj{}
	}
	if v := str(reg, "service"); v != "" {
		return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].service': '%s'. An endpoint for Google APIs registers in a namespace only.", v)
	}
	ns, nsID, region, peer, err := s.pscAPIsNamespaceLocked(project, rel, network, reg)
	if err != nil {
		return err
	}
	nsOwner := "network:" + network
	// "The namespace that you choose must be used only for endpoints that
	// are used to access Google APIs."
	for id, owner := range s.sd.NamespaceServices(ns) {
		if !strings.Contains(owner, "/global/forwardingRules/") {
			return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].namespace': '%s'. The namespace must be used only for endpoints for Google APIs, and it holds service '%s'.", nsID, id)
		}
	}
	zone := ""
	if peer == nil && o["noAutomateDnsZone"] != true {
		for _, z := range s.sd.PrivateZones(network) {
			if strings.TrimSuffix(strings.ToLower(z), ".") == "p.googleapis.com" {
				return errf(http.StatusBadRequest, "invalid", "A DNS zone of p.googleapis.com. is already bound to network '%s': delete it before you create the endpoint.", lastSeg(network))
			}
		}
		zone = nsID
		if s.sd.ZoneExists(project, zone) {
			return errf(http.StatusConflict, "alreadyExists", "A DNS zone named '%s' already exists in project '%s': delete it before you create the endpoint.", zone, project)
		}
	} else if peer != nil {
		zone = str(peer, "_sdZone")
	}
	name := str(o, "name")
	var regs []SDRegistration
	for _, api := range pscGoogleAPIs {
		regs = append(regs, SDRegistration{Namespace: ns, CreateNamespace: true, NamespaceOwner: nsOwner, Service: api + "-" + name, OwnService: true,
			Endpoints: []SDEndpoint{{ID: "default", Address: ip, Port: 443, Network: sdNetwork(network)}}})
	}
	if err := sdErr(s.sd.RegisterOwned(rel, regs)); err != nil {
		return err
	}
	o["serviceDirectoryRegistrations"] = []any{obj{"namespace": nsID, "serviceDirectoryRegion": region}}
	o["_sdNamespace"] = ns
	if zone != "" {
		o["_sdZone"] = zone
	}
	if peer == nil && zone != "" {
		sd := s.sd
		s.afterUnlock = append(s.afterUnlock, func() { _ = sd.CreateZone(project, zone, "p.googleapis.com.", network, ns) })
	}
	return nil
}

// pscAPIsNamespaceLocked is the namespace an endpoint for Google APIs rel
// on network registers in, as reg asks: its name and ID, its region, and
// the network's other endpoint for Google APIs it shares them with (nil
// for the network's first).
func (s *Server) pscAPIsNamespaceLocked(project, rel, network string, reg obj) (ns, nsID, region string, peer obj, err error) {
	// The network's settings, from its other endpoints for Google APIs.
	for k, e := range s.res {
		if strings.HasPrefix(k, "projects/") && strings.Contains(k, "/global/forwardingRules/") && k != rel &&
			str(e, "network") == network && str(e, "_sdNamespace") != "" {
			peer = e
			break
		}
	}
	region, nsID = str(reg, "serviceDirectoryRegion"), str(reg, "namespace")
	if nsID != "" {
		id, loc, err := sdNamespaceID(nsID, project, region)
		if err != nil {
			return "", "", "", nil, err
		}
		nsID = id
		if region == "" {
			region = loc
		}
	}
	if peer != nil {
		p := strings.Split(str(peer, "_sdNamespace"), "/")
		if region != "" && region != p[3] {
			return "", "", "", nil, invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].serviceDirectoryRegion': '%s'. All endpoints for Google APIs in network '%s' must use the same Service Directory region, '%s'.", region, lastSeg(network), p[3])
		}
		if nsID != "" && nsID != p[5] {
			return "", "", "", nil, invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].namespace': '%s'. All endpoints for Google APIs in network '%s' must use the same Service Directory namespace, '%s'.", nsID, lastSeg(network), p[5])
		}
		region, nsID = p[3], p[5]
	}
	if region == "" {
		region = pscDefaultRegion
	}
	if nsID == "" {
		nsID = "goog-psc-" + lastSeg(network) + "-" + str(s.res[network], "id")
		if len(nsID) > 63 {
			// A namespace ID is at most 63 characters; the network's name
			// is cut to fit (UNVERIFIED, re-read 2026-12-02).
			id := str(s.res[network], "id")
			nsID = strings.TrimRight(("goog-psc-" + lastSeg(network))[:63-len(id)-1], "-") + "-" + id
		}
	}
	return "projects/" + project + "/locations/" + region + "/namespaces/" + nsID, nsID, region, peer, nil
}

// pscServiceRegisterLocked registers rel, an endpoint for a published
// service in region on network at ip (o, not yet stored), as b asks; a
// is the attachment when this server keeps it.
func (s *Server) pscServiceRegisterLocked(project, region, rel, network, ip string, b, o, a obj) error {
	reg, given, err := sdRegs(b)
	if err != nil {
		return err
	}
	if s.sd == nil {
		if given {
			return unimplemented("Service Directory is not served with this instance's Compute Engine")
		}
		return nil
	}
	if reg == nil {
		reg = obj{}
	}
	if v := str(reg, "service"); v != "" {
		return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].service': '%s'. A Private Service Connect endpoint registers in a namespace only.", v)
	}
	if v := str(reg, "serviceDirectoryRegion"); v != "" && v != region {
		return invalid("Invalid value for field 'resource.serviceDirectoryRegistrations[0].serviceDirectoryRegion': '%s'. It is only used for Private Service Connect endpoints for Google APIs.", v)
	}
	nsID := pscDefaultNamespace
	if v := str(reg, "namespace"); v != "" {
		if nsID, _, err = sdNamespaceID(v, project, region); err != nil {
			return err
		}
	}
	ns := "projects/" + project + "/locations/" + region + "/namespaces/" + nsID
	name := str(o, "name")
	r := SDRegistration{Namespace: ns, CreateNamespace: true, Service: name, OwnService: true,
		Endpoints: []SDEndpoint{{ID: "default", Address: ip, Port: 443, Network: sdNetwork(network)}}}
	if err := sdErr(s.sd.RegisterOwned(rel, []SDRegistration{r})); err != nil {
		return err
	}
	o["serviceDirectoryRegistrations"] = []any{obj{"namespace": nsID}}
	// The producer's domain name, when its attachment has one: a zone
	// NAMESPACE--REGION on the network, made once.
	if domains := strs(a, "domainNames"); len(domains) > 0 && o["noAutomateDnsZone"] != true {
		zone := nsID + "--" + region
		if len(zone) <= 63 && !s.sd.ZoneExists(project, zone) {
			sd, dnsName := s.sd, domains[0]
			if !strings.HasSuffix(dnsName, ".") {
				dnsName += "."
			}
			s.afterUnlock = append(s.afterUnlock, func() { _ = sd.CreateZone(project, zone, dnsName, network, ns) })
		}
	}
	return nil
}

// sdUnregisterLocked removes what the rule rel (o) registered; the
// network's last endpoint for Google APIs takes its namespace and zone.
func (s *Server) sdUnregisterLocked(rel string, o obj) {
	if s.sd == nil {
		return
	}
	_ = s.sd.UnregisterOwned(rel)
	if str(o, "_sdNamespace") == "" {
		return
	}
	network := str(o, "network")
	for k, e := range s.res {
		if k != rel && strings.Contains(k, "/global/forwardingRules/") && str(e, "network") == network && str(e, "_sdNamespace") != "" {
			return
		}
	}
	_ = s.sd.DropNamespace("network:" + network)
	if zone := str(o, "_sdZone"); zone != "" {
		sd, project := s.sd, strings.Split(rel, "/")[1]
		s.afterUnlock = append(s.afterUnlock, func() { _ = sd.DeleteZone(project, zone) })
	}
}
