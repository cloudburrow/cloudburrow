package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A pod's containers as its node's container runtime sees them. The API
// server's view lags while the kubelet is stopping a pod: Kubernetes v1.36.4's
// kubelet reported a Cloud Run revision pod's queue-proxy as running in the
// pod's status for minutes after crictl showed it exited, and it stops a
// container with the grace it began the stop with, whatever a later delete
// says (#2955). So a Cloud Run instance's shutdown is read and ended here,
// on the node, by crictl.

// NodeContainer is one container of a pod on its node.
type NodeContainer struct {
	// ID is the runtime's container ID.
	ID string
	// Name is the container's name in the pod spec (queue-proxy,
	// user-container, ...).
	Name string
	// Running is true while the container runs.
	Running bool
	// FinishedAt is when an exited container exited; zero otherwise.
	FinishedAt time.Time
}

var (
	// podUIDPattern is a Kubernetes UID: lower-case hex and dashes.
	podUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// containerIDPattern is a container runtime ID: hex.
	containerIDPattern = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// PodContainers lists every container, running or exited, of the pod with
// uid on node, which must be one of the cluster's nodes.
func (c *Cluster) PodContainers(ctx context.Context, node, uid string) ([]NodeContainer, error) {
	if !podUIDPattern.MatchString(uid) {
		return nil, fmt.Errorf("pod containers: %q is not a pod UID", uid)
	}
	if err := c.ownNode(ctx, node); err != nil {
		return nil, err
	}
	out, err := c.runner.Run(ctx, "docker", "exec", node, "sh", "-c", podContainersScript, "sh", uid)
	if err != nil {
		return nil, fmt.Errorf("pod %s's containers on %s: %w: %s", uid, node, err, strings.TrimSpace(out))
	}
	return parseInspect(out)
}

// podContainersScript prints crictl's inspection of each container of the
// pod with UID $1, one JSON document after another.
const podContainersScript = `ids=$(crictl ps -a -q --label "io.kubernetes.pod.uid=$1") || exit 1
[ -z "$ids" ] || crictl inspect -o json $ids`

// inspectDoc is the part of `crictl inspect -o json` read here.
type inspectDoc struct {
	Status struct {
		ID       string `json:"id"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		State      string `json:"state"`
		FinishedAt string `json:"finishedAt"`
	} `json:"status"`
}

// parseInspect reads `crictl inspect -o json`'s output: one document for
// one container, an array of them for several (crictl 1.36).
func parseInspect(out string) ([]NodeContainer, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	var cs []NodeContainer
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return cs, nil
			}
			return nil, fmt.Errorf("crictl inspect: %w", err)
		}
		var docs []inspectDoc
		if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
			if err := json.Unmarshal(raw, &docs); err != nil {
				return nil, fmt.Errorf("crictl inspect: %w", err)
			}
		} else {
			var d inspectDoc
			if err := json.Unmarshal(raw, &d); err != nil {
				return nil, fmt.Errorf("crictl inspect: %w", err)
			}
			docs = []inspectDoc{d}
		}
		for _, d := range docs {
			st := d.Status
			if st.ID == "" {
				return nil, errors.New("crictl inspect: a container with no id")
			}
			nc := NodeContainer{ID: st.ID, Name: st.Metadata.Name, Running: st.State == "CONTAINER_RUNNING"}
			if !nc.Running && st.FinishedAt != "" {
				// crictl prints an unset time as Go's zero time.
				if t, err := time.Parse(time.RFC3339Nano, st.FinishedAt); err == nil && t.Unix() > 0 {
					nc.FinishedAt = t
				}
			}
			cs = append(cs, nc)
		}
	}
}

// KillContainers stops the containers ids on node at once: SIGKILL, with
// no grace (crictl stop --timeout 0). A container already gone is not an
// error.
func (c *Cluster) KillContainers(ctx context.Context, node string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		if !containerIDPattern.MatchString(id) {
			return fmt.Errorf("kill containers: %q is not a container ID", id)
		}
	}
	if err := c.ownNode(ctx, node); err != nil {
		return err
	}
	args := append([]string{"exec", node, "sh", "-c", killContainersScript, "sh"}, ids...)
	if out, err := c.runner.Run(ctx, "docker", args...); err != nil {
		return fmt.Errorf("kill containers on %s: %w: %s", node, err, strings.TrimSpace(out))
	}
	return nil
}

// killContainersScript stops each container named in its arguments at once,
// passing over those no longer there.
const killContainersScript = `rc=0
for id in "$@"; do
  crictl stop --timeout 0 "$id" >/dev/null 2>&1 || ! crictl inspect "$id" >/dev/null 2>&1 || rc=1
done
exit $rc`

// ownNode refuses node unless it is one of this cluster's nodes. The
// cluster's nodes are read once and again only for a name not among them.
func (c *Cluster) ownNode(ctx context.Context, node string) error {
	if node == "" {
		return fmt.Errorf("no node of cluster %s named", c.opts.Name)
	}
	c.nodesMu.Lock()
	known := slices.Contains(c.nodeNames, node)
	c.nodesMu.Unlock()
	if known {
		return nil
	}
	nodes, err := c.nodes(ctx)
	if err != nil {
		return err
	}
	c.nodesMu.Lock()
	c.nodeNames = nodes
	c.nodesMu.Unlock()
	if !slices.Contains(nodes, node) {
		return fmt.Errorf("%q is not a node of cluster %s", node, c.opts.Name)
	}
	return nil
}
