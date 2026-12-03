package compute

import (
	"net/http"
	"sort"
	"strings"
)

// Network attachments (#2257), the consumer side of Private Service
// Connect interfaces, as https://docs.cloud.google.com/vpc/docs/about-network-attachments,
// create-manage-network-attachments and the v1 NetworkAttachment
// reference (google.golang.org/api/compute/v1, read 2026-12-02) describe
// them:
//
//   - a regional resource tied to one regular subnet of its region
//     (subnetworks), its network that subnet's;
//   - connectionPreference ACCEPT_AUTOMATIC or ACCEPT_MANUAL; under
//     ACCEPT_MANUAL a producer connects only when producerAcceptLists
//     names its project, and a producer producerRejectLists names never
//     connects (both lists: rejected). The lists hold project IDs or
//     numbers, or service class IDs ("serviceclasses/ID"), never both;
//   - patch changes the description, the subnet and the lists, not the
//     connection preference, and leaves existing connections alone;
//   - connectionEndpoints lists the producers' interfaces connected to it,
//     each with its address in the subnet;
//   - neither the attachment, while it has a connection, nor its subnet,
//     while the attachment exists, can be deleted.
//
// The producers here are this instance's own services (Database
// Migration Service's private connections, ConnectNetworkAttachment):
// what they reach through the attachment they already reach over the
// instance's network, so a connection is its endpoint record and address.

// networkAttachments serves a region's networkAttachments.
func (s *Server) networkAttachments(c call, region string) (obj, error) {
	p, n := c.parts, len(c.parts)
	scope := "regions/" + region
	rel := "projects/" + c.project + "/" + scope + "/networkAttachments"
	switch {
	case n == 3 && c.method == http.MethodGet:
		return s.listOut("compute#networkAttachmentList", rel, s.res, c.query)
	case n == 3 && c.method == http.MethodPost:
		return s.insertNetworkAttachment(c.project, region, c.body)
	case n == 4 && c.method == http.MethodGet:
		return s.getRes(rel + "/" + p[3])
	case n == 4 && c.method == http.MethodPatch:
		return s.patchNetworkAttachment(c.project, region, rel+"/"+p[3], c.body)
	case n == 4 && c.method == http.MethodDelete:
		o, ok := s.res[rel+"/"+p[3]]
		if !ok {
			return nil, notFound(rel + "/" + p[3])
		}
		for _, e := range sliceOf(o["connectionEndpoints"]) {
			if st := str(objOf(e), "status"); st == "ACCEPTED" || st == "PENDING" {
				// "You cannot delete a network attachment if it has any open
				// connections" (about-network-attachments); the wording is
				// CloudBurrow's (UNVERIFIED, re-read 2026-12-02).
				return nil, errf(http.StatusBadRequest, "resourceInUseByAnotherResource",
					"The network attachment resource '%s' is already being used by the producer project '%s'", rel+"/"+p[3], str(objOf(e), "projectIdOrNum"))
			}
		}
		delete(s.res, rel+"/"+p[3])
		return s.done(c.project, scope, "delete", rel+"/"+p[3], o["id"])
	}
	return nil, unimplemented("%s %s/%s is not served", c.method, rel, strings.Join(p[3:], "/"))
}

// checkNetworkAttachment validates b's settable fields into o.
func (s *Server) checkNetworkAttachment(project, region string, b, o obj, create bool) error {
	if v, ok := b["connectionPreference"]; ok || create {
		cp, _ := v.(string)
		switch cp {
		case "ACCEPT_AUTOMATIC", "ACCEPT_MANUAL":
		case "":
			return required("resource.connectionPreference")
		default:
			return invalid("Invalid value for field 'resource.connectionPreference': '%s'. Must be one of [ACCEPT_AUTOMATIC, ACCEPT_MANUAL]", cp)
		}
		if !create && cp != str(o, "connectionPreference") {
			// create-manage-network-attachments updates the description,
			// the subnet and the lists only (wording UNVERIFIED, re-read 2026-12-02).
			return invalid("Invalid value for field 'resource.connectionPreference': '%s'. The connection preference of a network attachment cannot be changed.", cp)
		}
		o["connectionPreference"] = cp
	}
	if v, ok := b["subnetworks"]; ok || create {
		l := strsAny(v)
		if len(l) == 0 {
			return required("resource.subnetworks")
		}
		if len(l) > 1 {
			// "A network attachment is tied to a single subnet"
			// (about-network-attachments).
			return invalid("Invalid value for field 'resource.subnetworks': '%s'. A network attachment takes exactly one subnetwork.", strings.Join(l, ", "))
		}
		sub := Rel(l[0], project)
		if !strings.Contains(sub, "/") {
			sub = subnetRel(project, region, sub)
		} else if !strings.HasPrefix(sub, "projects/") {
			sub = "projects/" + project + "/" + sub
		}
		so, ok := s.res[sub]
		if !ok || !strings.Contains(sub, "/subnetworks/") {
			return notFound(sub)
		}
		if lastSeg(str(so, "region")) != region {
			return invalid("Invalid value for field 'resource.subnetworks[0]': '%s'. The subnetwork must be in region '%s'.", l[0], region)
		}
		if pur := str(so, "purpose"); pur != "" && pur != "PRIVATE" && pur != "PRIVATE_RFC_1918" {
			// "The subnet must be a regular subnet" (about-network-attachments).
			return invalid("Invalid value for field 'resource.subnetworks[0]': '%s'. The subnetwork of a network attachment must be a regular subnetwork, not one of purpose %s.", l[0], pur)
		}
		if !create && str(o, "network") != "" && str(so, "network") != str(o, "network") {
			return invalid("Invalid value for field 'resource.subnetworks[0]': '%s'. The subnetwork must be in the network attachment's network.", l[0])
		}
		o["subnetworks"] = []any{sub}
		o["network"] = str(so, "network")
	}
	for _, k := range []string{"producerAcceptLists", "producerRejectLists"} {
		v, ok := b[k]
		if !ok {
			continue
		}
		l := strsAny(v)
		out := make([]any, 0, len(l))
		for _, e := range l {
			out = append(out, e)
		}
		o[k] = out
	}
	classes, projects := 0, 0
	for _, k := range []string{"producerAcceptLists", "producerRejectLists"} {
		for _, e := range strs(o, k) {
			if strings.HasPrefix(e, "serviceclasses/") {
				classes++
			} else {
				projects++
			}
		}
	}
	if classes > 0 && projects > 0 {
		// "You can't mix project IDs and service class IDs in the same
		// authorization policy" (about-network-attachments).
		return invalid("Invalid value for field 'resource.producerAcceptLists': a network attachment's accept and reject lists cannot mix project IDs and service class IDs.")
	}
	if v, ok := b["description"]; ok {
		o["description"] = v
	}
	return nil
}

func (s *Server) insertNetworkAttachment(project, region string, b obj) (obj, error) {
	name := str(b, "name")
	if err := checkName("resource.name", name); err != nil {
		return nil, err
	}
	scope := "regions/" + region
	rel := "projects/" + project + "/" + scope + "/networkAttachments/" + name
	if _, ok := s.res[rel]; ok {
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", rel)
	}
	id := newID()
	o := obj{"kind": "compute#networkAttachment", "name": name, "selfLink": rel, "region": "projects/" + project + "/" + scope,
		"fingerprint": newFingerprint()}
	if err := s.checkNetworkAttachment(project, region, b, o, true); err != nil {
		return nil, err
	}
	o["id"], o["creationTimestamp"] = id, s.stamp()
	s.res[rel] = norm(o)
	return s.done(project, scope, "insert", rel, id)
}

func (s *Server) patchNetworkAttachment(project, region, rel string, b obj) (obj, error) {
	o, ok := s.res[rel]
	if !ok {
		return nil, notFound(rel)
	}
	if err := s.checkFingerprint(o, b); err != nil {
		return nil, err
	}
	next := copyObj(o)
	if err := s.checkNetworkAttachment(project, region, b, next, false); err != nil {
		return nil, err
	}
	next["fingerprint"] = newFingerprint()
	s.res[rel] = norm(next)
	return s.done(project, "regions/"+region, "patch", rel, o["id"])
}

// networkAttachmentUsersLocked are the network attachments using the
// subnet or network rel.
func (s *Server) networkAttachmentUsersLocked(rel string) []string {
	var out []string
	for k, o := range s.res {
		if !strings.Contains(k, "/networkAttachments/") {
			continue
		}
		if str(o, "network") == rel {
			out = append(out, k)
			continue
		}
		for _, n := range strs(o, "subnetworks") {
			if n == rel {
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

// attachmentEndpointsInLocked adds the addresses network attachments
// gave their producers in sub to used.
func (s *Server) attachmentEndpointsInLocked(sub string, used map[string]string) {
	for k, o := range s.res {
		if !strings.Contains(k, "/networkAttachments/") {
			continue
		}
		for _, e := range sliceOf(o["connectionEndpoints"]) {
			if m := objOf(e); str(m, "subnetwork") == sub && str(m, "ipAddress") != "" {
				used[str(m, "ipAddress")] = k
			}
		}
	}
}

// NetworkAttachmentConnection is a producer's connection to a network
// attachment: its interface's address and the attachment's network.
type NetworkAttachmentConnection struct {
	Attachment string // projects/P/regions/R/networkAttachments/N
	Network    string // projects/P/global/networks/N
	Subnetwork string
	IP         string
	Status     string
}

// ConnectNetworkAttachment connects producer (a project ID) to the
// network attachment link, as a Private Service Connect interface does:
// with accept true the producer is first added to the attachment's
// producerAcceptLists unless it is there or rejected (Database Migration
// Service "automatically adds the producer project to the Accepted
// projects list of your network attachment"). The interface needs free
// addresses in the attachment's subnet: at least need of them, one of
// which it takes. key names the connection, so connecting the same key
// again returns its address. A rejected producer, or one ACCEPT_MANUAL
// does not list, is refused, as Google refuses creating the interface.
func (s *Server) ConnectNetworkAttachment(link, producer, key string, accept bool, need int) (NetworkAttachmentConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := Rel(link, "")
	o, ok := s.res[rel]
	if !ok || !strings.Contains(rel, "/networkAttachments/") {
		return NetworkAttachmentConnection{}, notFound(rel)
	}
	subs := strs(o, "subnetworks")
	conn := NetworkAttachmentConnection{Attachment: rel, Network: str(o, "network")}
	if len(subs) > 0 {
		conn.Subnetwork = subs[0]
	}
	for _, e := range sliceOf(o["connectionEndpoints"]) {
		if m := objOf(e); str(m, "_key") == key {
			conn.IP, conn.Status = str(m, "ipAddress"), str(m, "status")
			return conn, nil
		}
	}
	listed := func(k string) bool {
		for _, e := range strs(o, k) {
			if e == producer {
				return true
			}
		}
		return false
	}
	if listed("producerRejectLists") {
		return conn, errf(http.StatusForbidden, "forbidden", "The producer project '%s' is in the reject list of the network attachment '%s'", producer, rel)
	}
	if str(o, "connectionPreference") == "ACCEPT_MANUAL" && !listed("producerAcceptLists") {
		if !accept {
			return conn, errf(http.StatusForbidden, "forbidden", "The producer project '%s' is not in the accept list of the network attachment '%s'", producer, rel)
		}
		o["producerAcceptLists"] = append(sliceOf(o["producerAcceptLists"]), producer)
		o["fingerprint"] = newFingerprint()
	}
	sn, ok := s.res[conn.Subnetwork]
	if !ok {
		return conn, notFound(conn.Subnetwork)
	}
	nw, ok := ParseCIDR(str(sn, "ipCidrRange"))
	if !ok || nw.IP.To4() == nil {
		return conn, invalid("The subnetwork '%s' of the network attachment '%s' has no IPv4 range", conn.Subnetwork, rel)
	}
	used := s.usedInSubnetLocked(conn.Subnetwork)
	for _, g := range s.gateways {
		used[g.IP] = gwRel(g.Key)
	}
	lo := ip4(nw.IP)
	var free []string
	for v := lo + 2; v < lo+rangeSize(nw)-2; v++ {
		if a := fromU32(v).String(); used[a] == "" {
			free = append(free, a)
		}
	}
	if need < 1 {
		need = 1
	}
	if len(free) < need {
		return conn, errf(http.StatusBadRequest, "ipSpaceExhausted",
			"The subnetwork '%s' of the network attachment '%s' has %d free addresses; the producer needs %d.", conn.Subnetwork, rel, len(free), need)
	}
	conn.IP, conn.Status = free[0], "ACCEPTED"
	ep := obj{"ipAddress": conn.IP, "projectIdOrNum": producer, "subnetwork": conn.Subnetwork, "status": conn.Status,
		"subnetworkCidrRange": str(sn, "ipCidrRange"), "_key": key}
	o["connectionEndpoints"] = append(sliceOf(o["connectionEndpoints"]), ep)
	s.res[rel] = norm(o)
	return conn, s.saveLocked()
}

// DisconnectNetworkAttachment closes the connection key made, freeing its
// address; it is a no-op once the attachment or the connection is gone.
func (s *Server) DisconnectNetworkAttachment(link, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := Rel(link, "")
	o, ok := s.res[rel]
	if !ok {
		return nil
	}
	var keep []any
	for _, e := range sliceOf(o["connectionEndpoints"]) {
		if str(objOf(e), "_key") != key {
			keep = append(keep, e)
		}
	}
	if len(keep) == len(sliceOf(o["connectionEndpoints"])) {
		return nil
	}
	if len(keep) == 0 {
		delete(o, "connectionEndpoints")
	} else {
		o["connectionEndpoints"] = keep
	}
	return s.saveLocked()
}

// NetworkAttachmentExists reports whether the attachment link exists, and
// its network.
func (s *Server) NetworkAttachmentExists(link string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[Rel(link, "")]
	if !ok {
		return "", false
	}
	return str(o, "network"), true
}
