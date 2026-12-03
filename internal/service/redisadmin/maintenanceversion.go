package redisadmin

import (
	"context"
	"fmt"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Maintenance versions and self-service maintenance (#2435), as
// Memorystore documents them (re-read 2026-12-03):
//
//   - docs.cloud.google.com/memorystore/docs/redis/self-service-maintenance:
//     an instance's maintenanceVersion is the version it runs, and
//     availableMaintenanceVersions the newer ones it can move to ("If no
//     versions are listed using this attribute, then your instance has the
//     latest version"); `gcloud redis instances update
//     --maintenance-version=V` moves it, "only ... to a newer version", and
//     --maintenance-version=current_default reverts to the current
//     default;
//   - docs.cloud.google.com/memorystore/docs/cluster/self-service-maintenance:
//     a cluster's effectiveMaintenanceVersion is the version it runs,
//     availableMaintenanceVersions the newer ones, and `gcloud redis
//     clusters update --maintenance-version=V` (the cluster's
//     maintenanceVersion field) moves it, "to a newer version only".
//
// A maintenance version is a release of CloudBurrow's pinned server image
// for a line. Each redis_version, and the Redis Cluster nodes, has two
// releases since #2446: PreviousRelease, the line's previous patch build
// (Redis 3.2.11, 4.0.13, 5.0.13, 6.2.23, 7.0.14, Valkey 8.1.9), and
// CurrentRelease, the image the line ran before (3.2.12, 4.0.14, 5.0.14,
// 6.2.24, 7.0.15, Valkey 8.1.10), each pinned by digest
// (components.MemorystoreRelease...). A resource on PreviousRelease lists
// CurrentRelease in availableMaintenanceVersions, and a self-service
// update to it runs the resource's servers again on the newer image, its
// data kept: an instance's is snapshotted and loaded as an upgrade's is,
// and a cluster's nodes are replaced one by one, create-before-destroy,
// as a maintenance event does. A new resource runs CurrentRelease, as
// Google's create takes none but the newest; CloudBurrow's control
// endpoint (MaintenanceControlPath, :setMaintenanceVersion) puts one on
// an older release. The release IDs are Google's shape (date based, such
// as "20210712_00_00"); Google's own IDs for its builds are not published.

// clusterLine is the release line of Redis Cluster nodes.
const clusterLine = "cluster"

// currentDefault is the value --maintenance-version=current_default sends.
const currentDefault = "current_default"

// maintenanceReleases are each line's releases, oldest first: the last is
// the newest, which a new instance or cluster runs.
var maintenanceReleases = map[string][]string{
	"REDIS_3_2":         {PreviousRelease, CurrentRelease},
	"REDIS_4_0":         {PreviousRelease, CurrentRelease},
	"REDIS_5_0":         {PreviousRelease, CurrentRelease},
	"REDIS_6_X":         {PreviousRelease, CurrentRelease},
	"REDIS_7_0":         {PreviousRelease, CurrentRelease},
	DefaultRedisVersion: {PreviousRelease, CurrentRelease},
	clusterLine:         {PreviousRelease, CurrentRelease},
	// Memorystore for Valkey's engine lines (#2458): Valkey 7.2.13, 8.1.9,
	// 9.0.5 and 9.1.3, then 7.2.14, 8.1.10, 9.0.6 and 9.1.4.
	"VALKEY_7_2": {PreviousRelease, CurrentRelease},
	"VALKEY_8_0": {PreviousRelease, CurrentRelease},
	"VALKEY_9_0": {PreviousRelease, CurrentRelease},
	"VALKEY_9_1": {PreviousRelease, CurrentRelease},
}

// The releases of every line (#2446): PreviousRelease is the previous
// patch build of the line's server, CurrentRelease the newest, which a
// new resource runs.
const (
	PreviousRelease = "20261101_00_00"
	CurrentRelease  = "20261201_00_00"
)

// IsRelease is whether release is one of line's: a redis_version, or
// "cluster" for the Redis Cluster nodes.
func IsRelease(line, release string) bool {
	for _, r := range maintenanceReleases[line] {
		if r == release {
			return true
		}
	}
	return false
}

// versionOr is v, or the default redis_version for "".
func versionOr(v string) string {
	if v == "" {
		return DefaultRedisVersion
	}
	return v
}

// newestRelease is line's newest release.
func newestRelease(line string) string {
	rs := maintenanceReleases[line]
	if len(rs) == 0 {
		return ""
	}
	return rs[len(rs)-1]
}

// releaseOf is the release a resource of line runs: kept, or the newest
// when it kept none (made before #2435).
func releaseOf(line, kept string) string {
	if kept != "" {
		return kept
	}
	return newestRelease(line)
}

// availableReleases are line's releases newer than current.
func availableReleases(line, current string) []string {
	rs := maintenanceReleases[line]
	for i, r := range rs {
		if r == current {
			return append([]string(nil), rs[i+1:]...)
		}
	}
	return nil
}

// createRelease is the release a new resource of line asked for want
// runs: Google's create takes none but the newest (as Cloud SQL's,
// #2416), so another is refused.
func createRelease(line, want string) (string, error) {
	newest := newestRelease(line)
	if want == "" || want == currentDefault || want == newest {
		return newest, nil
	}
	return "", apierror.InvalidArgument("maintenance_version %q is not available for a new resource: it runs the newest, %s", want, newest)
}

// moveRelease checks a self-service update of a resource of line from
// current to want, and returns the release it then runs:
// current_default is the newest, and otherwise want must be one of the
// newer releases.
func moveRelease(line, current, want string) (string, error) {
	if want == currentDefault {
		return newestRelease(line), nil
	}
	for _, r := range availableReleases(line, current) {
		if r == want {
			return r, nil
		}
	}
	if want == current {
		return "", apierror.InvalidArgument("maintenance_version %s is the version already running: a maintenance version can be updated only to a newer version", want)
	}
	return "", apierror.InvalidArgument("maintenance_version %q is not one of the available maintenance versions %v: a maintenance version can be updated only to a newer version", want, availableReleases(line, current))
}

// ClusterMaintenanceVersions is cluster name's effective maintenance
// version and the newer ones it can move to, as the JSON API answers them
// (effectiveMaintenanceVersion, availableMaintenanceVersions): the
// console's Maintenance card reads them in process (#2447), as the
// published Cluster proto has neither. ok is false for no such cluster.
func (s *Server) ClusterMaintenanceVersions(name string) (effective string, available []string, ok bool) {
	c := s.clusters
	if c == nil {
		return "", nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, found := c.byName[name]
	if !found {
		return "", nil, false
	}
	effective = releaseOf(clusterLine, r.Release)
	return effective, availableReleases(clusterLine, effective), true
}

// WithClusterMaintenance is ctx carrying a cluster update's JSON-only
// maintenance inputs, as DiscoveryFields hands them on: a self-service
// maintenance version (when version is not empty) and
// simulateMaintenanceEvent. The console's View and apply and Simulate
// maintenance event (#2447) call UpdateCluster in process with it and an
// update_mask of maintenance_version or simulate_maintenance_event, so
// they take the JSON API's path and its checks.
func WithClusterMaintenance(ctx context.Context, version string, simulate bool) context.Context {
	e := &discoveryExtras{simulate: simulate}
	if version != "" {
		e.maintenanceVersion = &version
	}
	return context.WithValue(ctx, discoveryKey{}, e)
}

// runRelease runs created instance r's servers again on release's image,
// its data kept (an upgrade within its line), under operation op: the
// instance is UPDATING until it is done. The caller holds c.mu and has
// checked the move.
func (s *Server) runRelease(r *record, op, release string) (*longrunningpb.Operation, error) {
	c := s.created
	sh, ok := c.prov.(Shell)
	if !ok {
		return nil, apierror.Unimplemented("self-service maintenance is not supported by this instance's servers")
	}
	r.state = redispb.Instance_UPDATING
	c.busy[r.Name] = op
	from := *r
	return s.launch(op, func() {
		ctx, cancel := c.cancellable(op)
		defer cancel()
		err := c.upgrade(ctx, sh, &from, from.version(), release)
		if err != nil {
			err = fmt.Errorf("self-service maintenance to %s: %w", release, err)
		}
		c.done(from.Name, op, redispb.Instance_READY, err)
	})
}

// SetMaintenanceRelease puts instance or cluster name on release, any of
// its line's, older ones included (#2446): CloudBurrow's own call
// (MaintenanceControlPath, :setMaintenanceVersion), not a Memorystore
// API, which Google's create (the newest only) leaves no other way to.
// An instance's servers run again on the release's image under the
// returned operation; a cluster's nodes are replaced, as a maintenance
// event does, and op is done once they are (#2458).
func (s *Server) SetMaintenanceRelease(name, release string) (string, error) {
	if clusterRE.MatchString(name) {
		return s.clusters.setRelease(name, release, "cluster")
	}
	isDefault, err := s.find(name)
	if err != nil {
		return "", err
	}
	if isDefault {
		return "", apierror.FailedPrecondition("instance %s is the server `cloudburrow up` runs, which has no maintenance version to set", name)
	}
	c := s.created
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.byID[name]
	if !IsRelease(r.version(), release) {
		return "", apierror.InvalidArgument("maintenance version %q is not a release of %s: %v", release, r.version(), maintenanceReleases[r.version()])
	}
	op, err := c.claim(r, "update")
	if err != nil {
		return "", err
	}
	if releaseOf(r.version(), r.MaintenanceVersion) == release {
		delete(c.busy, r.Name)
		c.finish(op, c.render(r))
		return op, nil
	}
	if _, err := s.runRelease(r, op, release); err != nil {
		delete(c.busy, r.Name)
		r.state = redispb.Instance_READY
		return "", err
	}
	return op, nil
}

// SetValkeyMaintenanceRelease puts Memorystore for Valkey instance name on
// release, any of its engine_version line's (#2458), as
// SetMaintenanceRelease puts a cluster: its nodes are replaced under the
// returned operation, done once they run the release's image.
func (s *Server) SetValkeyMaintenanceRelease(name, release string) (string, error) {
	return s.valkey.setRelease(name, release, "instance")
}

// setRelease puts c's resource name (what, for messages) on release of its
// line, replacing its nodes under the returned operation when that is
// another release than the one they run.
func (c *clusters) setRelease(name, release, what string) (string, error) {
	if c == nil {
		return "", apierror.NotFound("Resource '%s' was not found", name)
	}
	c.mu.Lock()
	r, ok := c.byName[name]
	if !ok {
		c.mu.Unlock()
		return "", apierror.NotFound("Resource '%s' was not found", name)
	}
	if _, busy := c.busy[name]; busy {
		c.mu.Unlock()
		return "", apierror.FailedPrecondition("%s %s has an operation in progress", what, name)
	}
	line := r.releaseLine()
	if !IsRelease(line, release) {
		c.mu.Unlock()
		return "", apierror.InvalidArgument("maintenance version %q is not a release of %s: %v", release, line, maintenanceReleases[line])
	}
	if r.state != clusterpb.Cluster_ACTIVE {
		c.mu.Unlock()
		return "", apierror.FailedPrecondition("%s %s is %s: its maintenance version is set only when ACTIVE", what, name, r.state)
	}
	moved := releaseOf(line, r.Release) != release
	r.Release, r.MaintenanceVersion = release, ""
	if err := c.save(r); err != nil {
		c.mu.Unlock()
		return "", apierror.Internal(err, "keep %s %s", what, name)
	}
	op := c.newOperation(name, "update")
	if !moved {
		out := c.output(r)
		c.mu.Unlock()
		c.finish(op, out, nil)
		return op, nil
	}
	// The nodes are replaced under op (#2458).
	_, err := c.moveRelease(r, op)
	c.mu.Unlock()
	return op, err
}

// updateRelease is a Memorystore for Valkey instance's self-service
// update of maintenance_version (#2458), as
// docs.cloud.google.com/memorystore/docs/valkey/self-service-maintenance
// gives it (read 2026-12-03): availableMaintenanceVersions are the
// versions it can move to, and `gcloud memorystore instances update
// --maintenance-version` moves it, "only to a newer maintenance version".
// The nodes are replaced by ones of the release's image, create before
// destroy, the data kept, and the operation is done once they are. The
// version is updated alone (chosen here, as for a Redis cluster: the page
// does not say). The caller holds c.mu.
func (s *MemorystoreServer) updateRelease(c *clusters, r *clusterRecord, want string, set map[string]bool) (*longrunningpb.Operation, error) {
	for f := range set {
		if f != "maintenance_version" {
			return nil, apierror.InvalidArgument("maintenance_version is updated alone, not with %s", f)
		}
	}
	line := r.releaseLine()
	current := releaseOf(line, r.Release)
	mv, err := moveRelease(line, current, want)
	if err != nil {
		return nil, err
	}
	v := *r.Valkey
	v.Updated = c.now()
	r.Release, r.MaintenanceVersion, r.Valkey = mv, want, &v
	if err := c.save(r); err != nil {
		return nil, apierror.Internal(err, "keep instance %s", r.Name)
	}
	op := c.newOperation(r.Name, "update")
	if mv == current {
		// current_default on the newest release: nothing to replace.
		c.finish(op, c.renderValkey(r), nil)
		return s.api.operation(op)
	}
	return c.moveRelease(r, op)
}
