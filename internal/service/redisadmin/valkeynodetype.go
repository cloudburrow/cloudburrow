package redisadmin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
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
// What Google refuses, each checked by checkNodeTypeMove
// (nodetypelimits.go, #2751, for a Redis cluster too):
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
//     https://docs.cloud.google.com/memorystore/docs/valkey/instance-node-specification),
//     and a maxmemory above its capacity (#2751);
//   - a key of 128 MB or more on a scale-down: "You can't update your
//     instance" (#2751).
//
// The wording of every refusal is UNVERIFIED (the pages give the limits,
// not Google's errors).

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
