package dockergc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// anonymousLabel is the label Docker gives a volume it creates for a
// container's VOLUME without a name.
const anonymousLabel = "com.docker.volume.anonymous"

// NodeVolumes is the volumes the kind nodes of cluster mount (#2641), read
// before the nodes are deleted, for RemoveNodeVolumes after.
//
// A kind node's /var is the node image's VOLUME, which Docker creates
// anonymous, and kind's delete (`docker rm -f -v`) removes it with the node.
// A node a move recreated on another Docker (internal/remotecompute's
// carry) mounts the copy of that volume by name, with its labels copied,
// anonymous label included, and `docker rm -v` keeps a volume mounted by
// name: each instance deleted after a move left its node's /var, gigabytes
// of images, logs and etcd, on the Docker it last ran on.
func NodeVolumes(ctx context.Context, r Runner, cluster string) ([]string, error) {
	ids, err := r.Run(ctx, "docker", "ps", "-a", "-q", "--no-trunc", "--filter", "label=io.x-k8s.kind.cluster="+cluster)
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	var names []string
	for _, id := range lines(ids) {
		out, err := r.Run(ctx, "docker", "container", "inspect", "--format", "{{json .Mounts}}", id)
		if err != nil {
			return nil, fmt.Errorf("docker container inspect %s: %w", id, err)
		}
		var mounts []struct{ Type, Name string }
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &mounts); err != nil {
			return nil, fmt.Errorf("the mounts of %s: %w", id, err)
		}
		for _, m := range mounts {
			if m.Type == "volume" && m.Name != "" {
				names = append(names, m.Name)
			}
		}
	}
	return uniq(names), nil
}

// RemoveNodeVolumes removes, once the nodes are deleted, those of names
// (NodeVolumes) that are a node's own: anonymous (by Docker's label, which
// a carried copy keeps) or labelled for instance. A volume kind's delete
// already removed is skipped, and one still in use is reported. Any other
// volume a node mounted, by name and labelled for no instance, is the
// user's and stays.
func RemoveNodeVolumes(ctx context.Context, r Runner, instance string, names []string) ([]string, []error) {
	var removed []string
	var errs []error
	for _, v := range names {
		out, err := r.Run(ctx, "docker", "volume", "inspect", "--format", "{{json .Labels}}", v)
		if err != nil {
			continue // gone with its node
		}
		var labels map[string]string
		_ = json.Unmarshal([]byte(strings.TrimSpace(out)), &labels)
		_, anonymous := labels[anonymousLabel]
		if !anonymous && labels[InstanceLabel] != instance && labels[legacyVolumeLabel] != instance {
			continue
		}
		if out, err := r.Run(ctx, "docker", "volume", "rm", v); err != nil {
			errs = append(errs, fmt.Errorf("docker volume rm %s: %w: %s", v, err, strings.TrimSpace(out)))
			continue
		}
		removed = append(removed, v)
	}
	return removed, errs
}
