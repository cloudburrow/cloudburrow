package redisadmin

import (
	"context"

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
// for a line: each redis_version (and the Redis Cluster nodes) has one
// pinned image today, so each has one release, and none has a newer one
// to move to; a move is refused as Google refuses one that is not newer.
// More releases of a line (an image each, as Cloud SQL's #2416 pins) are
// the follow-up. The release IDs are Google's shape (date based, such as
// "20210712_00_00"); Google's own IDs for its builds are not published.

// clusterLine is the release line of Redis Cluster nodes.
const clusterLine = "cluster"

// currentDefault is the value --maintenance-version=current_default sends.
const currentDefault = "current_default"

// maintenanceReleases are each line's releases, oldest first: the last is
// the newest, which a new instance or cluster runs.
var maintenanceReleases = map[string][]string{
	"REDIS_3_2":         {"20261201_00_00"},
	"REDIS_4_0":         {"20261201_00_00"},
	"REDIS_5_0":         {"20261201_00_00"},
	"REDIS_6_X":         {"20261201_00_00"},
	"REDIS_7_0":         {"20261201_00_00"},
	DefaultRedisVersion: {"20261201_00_00"},
	clusterLine:         {"20261201_00_00"},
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
