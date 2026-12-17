package compute

import "net/http"

// What a call reads of other services (#3117). Kubernetes Engine holds its
// own lock while it asks this API (its node networks list the subnetworks,
// a new cluster's ranges are chosen from them, ListSubnetworks takes s.mu),
// so this API must never ask it back with s.mu held: on main run
// 50117738506 a zonal instanceGroupManagers.list held s.mu and waited in
// Options.ExtraGroups for Kubernetes Engine's lock while Kubernetes
// Engine's node sync held that lock and waited for s.mu, and both APIs
// stopped answering. Do reads these hooks before it takes s.mu, and the
// call carries their answers; Options.SecondaryRangeUsers reads a copy
// that takes no lock (gke's rangeUses).
type outside struct {
	// groups are Options.ExtraGroups' for a zonal instanceGroupManagers
	// GET's zone; nil when it is not one or there is no hook.
	groups map[string]map[string]any
	// netUsers are Options.NetworkUsers' for a network's or
	// subnetwork's DELETE.
	netUsers []string
}

// readOutside asks the other services what call c needs of them. It runs
// without s.mu.
func (s *Server) readOutside(c call) outside {
	var o outside
	p := c.parts
	switch {
	case c.method == http.MethodGet && s.opts.ExtraGroups != nil && len(p) >= 3 && p[0] == "zones" && p[2] == "instanceGroupManagers":
		o.groups = s.opts.ExtraGroups(c.project, p[1])
	case c.method == http.MethodDelete && s.opts.NetworkUsers != nil && len(p) == 3 && p[0] == "global" && p[1] == "networks":
		o.netUsers = s.opts.NetworkUsers(networkRel(c.project, p[2]))
	case c.method == http.MethodDelete && s.opts.NetworkUsers != nil && len(p) == 4 && p[0] == "regions" && p[2] == "subnetworks":
		o.netUsers = s.opts.NetworkUsers(subnetRel(c.project, p[1], p[3]))
	}
	return o
}
