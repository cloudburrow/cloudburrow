package compute

// A Kubernetes Engine cluster's GKE-managed pod range is a secondary
// range of its subnet (#2444, internal/service/gke/podsecondary.go):
// GKE adds it when the cluster is made and removes it with the cluster,
// so subnetworks.get lists it, the subnet's fingerprint changes, and the
// range is taken for every later subnet, secondary range and cluster of
// the network.

// AddGKEPodRange adds the secondary range name (cidr) to the subnetwork
// subnet (projects/P/regions/R/subnetworks/S), unless it has one of that
// name. The range must not overlap the subnet's primary range or another
// of its secondary ranges.
func (s *Server) AddGKEPodRange(subnet, name, cidr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[subnet]
	if !ok {
		return notFound(subnet)
	}
	sec := secondaries(o)
	for _, m := range sec {
		if m["rangeName"] == name {
			return nil
		}
	}
	if len(sec) >= maxSecondaryRanges {
		return invalid("Invalid value for field 'resource.secondaryIpRanges': a subnetwork has at most %d secondary ranges.", maxSecondaryRanges)
	}
	n, ok := ParseCIDR(cidr)
	if !ok {
		return invalid("Invalid IPCidrRange: %s.", cidr)
	}
	if p, ok := ParseCIDR(str(o, "ipCidrRange")); ok && Overlaps(n, p) {
		return invalid("Invalid IPCidrRange: %s conflicts with the primary IP range %s of the subnetwork.", n, p)
	}
	l := make([]any, 0, len(sec)+1)
	for _, m := range sec {
		if r, ok := ParseCIDR(str(m, "ipCidrRange")); ok && Overlaps(n, r) {
			return invalid("Invalid IPCidrRange: %s conflicts with the secondary IP range %s of the subnetwork.", n, r)
		}
		l = append(l, m)
	}
	next := norm(o)
	next["secondaryIpRanges"] = append(l, map[string]any{"rangeName": name, "ipCidrRange": n.String()})
	next["fingerprint"] = newFingerprint()
	s.res[subnet] = next
	return s.saveLocked()
}

// RemoveGKEPodRange removes the secondary range name from subnet; a
// subnet or range already gone is no error.
func (s *Server) RemoveGKEPodRange(subnet, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[subnet]
	if !ok {
		return nil
	}
	var l []any
	found := false
	for _, m := range secondaries(o) {
		if m["rangeName"] == name {
			found = true
			continue
		}
		l = append(l, m)
	}
	if !found {
		return nil
	}
	next := norm(o)
	if len(l) == 0 {
		delete(next, "secondaryIpRanges")
	} else {
		next["secondaryIpRanges"] = l
	}
	next["fingerprint"] = newFingerprint()
	s.res[subnet] = next
	return s.saveLocked()
}
