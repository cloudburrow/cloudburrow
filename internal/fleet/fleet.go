// Package fleet holds what Kubernetes Engine (internal/service/gke), the
// GKE Hub API (internal/service/gkehub) and Service Directory for GKE
// (internal/service/servicedirectory) share about a cluster registered to
// a fleet (#2357, round 5), so that none of those services imports
// another's (docs/architecture.md section 3, rule 1). Kubernetes Engine
// keeps the memberships; cmd/cloudburrow wires its FleetMembers into the
// others.
package fleet

// Member is a cluster registered to a fleet.
type Member struct {
	// Membership is projects/FLEET/locations/REGION/memberships/CLUSTER.
	Membership string
	// FleetProject is the fleet host project as given (an ID or a number).
	FleetProject string
	// Region is the membership's location, the cluster's region.
	Region string
	// Cluster is projects/P/locations/L/clusters/C.
	Cluster string
	// ClusterID is the cluster's id, the membership's unique ID.
	ClusterID string
	// Kind is the kind cluster's name.
	Kind string
	// Network is the cluster's network, projects/P/global/networks/N.
	Network string
	// Running is whether the cluster is RUNNING (or DEGRADED).
	Running bool
	// Created is when the cluster was registered (RFC 3339).
	Created string
	// Lightweight is fleet.membership_type LIGHTWEIGHT.
	Lightweight bool
}
