package redisadmin

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// A Memorystore for Valkey node type change (#2750). Google's "About
// scaling instance capacity" (re-read 2026-12-13:
// https://docs.cloud.google.com/memorystore/docs/valkey/about-scaling-instance-capacity):
// "the impact of scaling your instance vertically by changing the node
// type is similar to what happens with a maintenance operation", and
// "during a scaling operation, the availability of your instance isn't
// impacted". As for a Redis cluster (#2713, moveNodeType), every node is
// replaced shard by shard, replicas first, a new node started before the
// old one goes, under the update's operation, the instance UPDATING with
// stateInfo.updateInfo.targetNodeType; the endpoints stay.
//
// What Google refuses, each checked by checkValkeyNodeTypeMove:
//   - "You can't scale your instance down to the shared-core-nano node
//     type" (Scale instance capacity, re-read 2026-12-13:
//     https://docs.cloud.google.com/memorystore/docs/valkey/scale-instance-capacity);
//   - custom node types are for Cluster Mode Disabled instances only
//     (checkValkeyNodeType);
//   - "You scaled to a smaller node type that doesn't have the capacity
//     to hold all of the data": Memorystore "returns an error" and
//     "provides you with a recommended node type";
//   - "the new, scaled node type either doesn't support the values for
//     the default settings": the error asks to "modify the settings
//     manually so that they're valid for the new node type", here
//     maxclients above the node type's max client connections (node
//     specification, re-read 2026-12-13:
//     https://docs.cloud.google.com/memorystore/docs/valkey/instance-node-specification).
//
// The wording of every refusal is UNVERIFIED (the pages give the limits,
// not Google's errors).

// valkeyMaxClients are the max client connections of each node type, as
// the node specification gives them.
var valkeyMaxClients = map[memorystorepb.Instance_NodeType]int{
	memorystorepb.Instance_SHARED_CORE_NANO: 5000,
	memorystorepb.Instance_CUSTOM_PICO:      32000,
	memorystorepb.Instance_CUSTOM_MICRO:     32000,
	memorystorepb.Instance_CUSTOM_MINI:      32000,
	memorystorepb.Instance_STANDARD_SMALL:   32000,
	memorystorepb.Instance_HIGHMEM_MEDIUM:   64000,
	memorystorepb.Instance_HIGHCPU_MEDIUM:   64000,
	memorystorepb.Instance_STANDARD_LARGE:   64000,
	memorystorepb.Instance_HIGHMEM_XLARGE:   64000,
	memorystorepb.Instance_HIGHMEM_2XLARGE:  64000,
}

// checkValkeyMaxClients refuses engine_configs whose maxclients node type
// nt does not support: more than its max client connections.
func checkValkeyMaxClients(nt memorystorepb.Instance_NodeType, cfg map[string]string) error {
	v, ok := cfg["maxclients"]
	if !ok {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return apierror.InvalidArgument("engine_configs maxclients=%q is not a positive number of client connections", v)
	}
	if limit := valkeyMaxClients[nt]; limit > 0 && n > limit {
		return apierror.InvalidArgument("engine_configs maxclients=%d is more than node type %s supports (%d client connections): modify the setting so that it is valid for the node type", n, nt, limit)
	}
	return nil
}

// checkValkeyNodeTypeMove checks a change of r's node type to nt, its
// engine_configs then cfg: the refusals above. It reads each primary's
// used_memory, so the caller holds c.mu, as UpdateInstance does when it
// sets configurations on the nodes.
func (c *clusters) checkValkeyNodeTypeMove(ctx context.Context, r *clusterRecord, nt memorystorepb.Instance_NodeType, cfg map[string]string) error {
	if nt == memorystorepb.Instance_SHARED_CORE_NANO {
		return apierror.InvalidArgument("node_type of instance %s cannot be changed to SHARED_CORE_NANO: an instance cannot be scaled down to the shared-core-nano node type", r.Name)
	}
	if err := checkValkeyMaxClients(nt, cfg); err != nil {
		return err
	}
	if valkeyNodeSizes[nt] >= r.Valkey.nodeGB() {
		return nil
	}
	limit := int64(valkeyNodeSizes[nt] * (1 << 30))
	var most int64
	for _, n := range r.Nodes {
		if !n.Primary {
			continue
		}
		used, err := c.usedMemory(ctx, r, n)
		if err != nil {
			return apierror.FailedPrecondition("instance %s: the data its nodes hold could not be read: %v", r.Name, err)
		}
		most = max(most, used)
	}
	if most <= limit {
		return nil
	}
	return apierror.FailedPrecondition("node_type %s does not have the capacity to hold the data of instance %s (%d bytes on a node, %d on a %s node): the recommended node type is %s",
		nt, r.Name, most, limit, nt, recommendedValkeyNodeType(r.Valkey.Mode, most))
}

// recommendedValkeyNodeType is the smallest node type an instance in mode
// may have whose nodes hold used bytes each.
func recommendedValkeyNodeType(mode string, used int64) memorystorepb.Instance_NodeType {
	var types []memorystorepb.Instance_NodeType
	for nt := range valkeyNodeSizes {
		if nt == memorystorepb.Instance_SHARED_CORE_NANO || (clusterDisabledOnly[nt] && mode != memorystorepb.Instance_CLUSTER_DISABLED.String()) {
			continue
		}
		types = append(types, nt)
	}
	sort.Slice(types, func(i, j int) bool {
		if valkeyNodeSizes[types[i]] != valkeyNodeSizes[types[j]] {
			return valkeyNodeSizes[types[i]] < valkeyNodeSizes[types[j]]
		}
		return types[i] < types[j]
	})
	for _, nt := range types {
		if int64(valkeyNodeSizes[nt]*(1<<30)) >= used {
			return nt
		}
	}
	return memorystorepb.Instance_HIGHMEM_2XLARGE
}

// usedMemory is node n's used_memory, from INFO memory.
func (c *clusters) usedMemory(ctx context.Context, r *clusterRecord, n *clusterNode) (int64, error) {
	cl := c.dial(n.addr, r.password(), r.TransitCA)
	defer cl.Close()
	info, err := cl.Do(ctx, "INFO", "memory")
	if err != nil {
		return 0, fmt.Errorf("INFO memory on node %s: %w", n.Server, err)
	}
	for _, line := range strings.Split(fmt.Sprint(info), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "used_memory:"); ok {
			return strconv.ParseInt(v, 10, 64)
		}
	}
	return 0, nil
}
