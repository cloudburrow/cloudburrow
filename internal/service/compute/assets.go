package compute

import (
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// AssetResource is one of a project's resources as Cloud Asset Inventory
// reports it (#2361): its relative name, its collection (instances,
// networks, ...), its location (a zone, a region or global), its
// representation as the API returns it, links under Google's own
// https://www.googleapis.com/compute/v1/ as Google's assets have them, and
// its allow policy where it keeps one. Members are an unmanaged instance
// group's instances, by relative name, which its representation does not
// carry (instanceGroups.listInstances lists them): Cloud Asset
// Inventory's COMPUTE_INSTANCE_GROUP_TO_INSTANCE relationships (#2361).
type AssetResource struct {
	Rel, Collection, Location string
	Data                      map[string]any
	Policy                    *iampolicy.Stored
	Members                   []string
}

// AssetResources are project's resources, sorted by name: every
// global, regional and zonal collection's.
func (s *Server) AssetResources(project string) []AssetResource {
	prefix := "projects/" + project + "/"
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []AssetResource
	for k, o := range s.res {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		p := strings.Split(rest, "/")
		var coll, loc string
		switch {
		case len(p) == 3 && p[0] == "global":
			coll, loc = p[1], "global"
		case len(p) == 4 && (p[0] == "regions" || p[0] == "zones"):
			coll, loc = p[2], p[1]
		default:
			continue
		}
		ar := AssetResource{Rel: k, Collection: coll, Location: loc, Data: render(o, googleBase), Policy: storedPolicy(o)}
		if coll == "instanceGroups" {
			ar.Members = append([]string(nil), groupMembersLocked(o)...)
		}
		out = append(out, ar)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// HierarchicalFirewallPolicies are the firewall policies parent (a
// folder or the organization, "folders/N") parents, as Cloud Asset
// Inventory reports them under it (#2366), sorted by name.
func (s *Server) HierarchicalFirewallPolicies(parent string) []AssetResource {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []AssetResource
	for k, o := range s.res {
		if !strings.HasPrefix(k, orgPolicyPrefix) || str(o, "parent") != parent {
			continue
		}
		s.fpRefreshLocked(o)
		out = append(out, AssetResource{Rel: k, Collection: "firewallPolicies", Location: "global", Data: render(o, googleBase),
			Policy: storedPolicy(o)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}
