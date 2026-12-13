package redisadmin

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// What a node type allows and sets by default, for Memorystore for Redis
// Cluster and Memorystore for Valkey alike (#2751). Both node
// specifications (re-read 2026-12-13:
// https://docs.cloud.google.com/memorystore/docs/cluster/cluster-node-specification,
// https://docs.cloud.google.com/memorystore/docs/valkey/instance-node-specification)
// give each node type a "default writable keyspace" ("how much storage is
// available for your keys by default"; the total node capacity is "the
// storage limit when you set the maxmemory config to 100%"), a default and
// a maximum number of client connections, and its "Maximum memory for
// clients (maxmemory-clients)". The supported configurations pages
// (https://docs.cloud.google.com/memorystore/docs/cluster/supported-instance-configurations,
// https://docs.cloud.google.com/memorystore/docs/valkey/supported-instance-configurations)
// say the defaults of maxclients and maxmemory-clients "depend on the node
// type", maxmemory-clients takes "integer percent values between 0% and
// 100%", and maxmemory a size in b, k, kb, m, mb, g or gb. "The
// shared-core-nano node type has a hard limit of 1.12 GB, and can't be
// changed with the maxmemory configuration."
//
// A setting the user has not overwritten follows the node type: "if you
// haven't overwritten the default settings for the original node type,
// then Memorystore ... modifies the default settings to those of the
// scaled node type" (About scaling instance capacity, re-read 2026-12-13).
// So a node runs its node type's defaults under the user's configs
// (nodeSettings), and a node type change moves those it has not set.
//
// A Redis cluster's node types are a Valkey instance's with a REDIS_
// prefix, and have the same limits (limitType).

// nodeLimits are one node type's.
type nodeLimits struct {
	writableGB float64 // default writable keyspace: the default maxmemory
	clients    int     // default number of client connections
	maxClients int     // maximum number of client connections
	clientsMem string  // maxmemory-clients
}

var nodeTypeLimits = map[memorystorepb.Instance_NodeType]nodeLimits{
	memorystorepb.Instance_SHARED_CORE_NANO: {1.12, 5000, 5000, "12%"},
	memorystorepb.Instance_CUSTOM_PICO:      {1.08, 16000, 32000, "12%"},
	memorystorepb.Instance_CUSTOM_MICRO:     {2, 16000, 32000, "12%"},
	memorystorepb.Instance_CUSTOM_MINI:      {3, 16000, 32000, "12%"},
	memorystorepb.Instance_STANDARD_SMALL:   {5.2, 16000, 32000, "7%"},
	memorystorepb.Instance_HIGHMEM_MEDIUM:   {10.4, 32000, 64000, "7%"},
	memorystorepb.Instance_HIGHCPU_MEDIUM:   {10.4, 32000, 64000, "7%"},
	memorystorepb.Instance_STANDARD_LARGE:   {20.8, 32000, 64000, "7%"},
	memorystorepb.Instance_HIGHMEM_XLARGE:   {46.4, 64000, 64000, "4%"},
	memorystorepb.Instance_HIGHMEM_2XLARGE:  {88, 64000, 64000, "4%"},
}

const gib = 1 << 30

// largeKeyBytes is the key size that stops a scale-down: "reduce the size
// of the key so that it's less than 128 MB" (About scaling instance
// capacity).
const largeKeyBytes = 128 << 20

// clusterLimitType is the node type whose limits a Redis cluster's node
// type nt (REDIS_STANDARD_SMALL, ...) has.
func clusterLimitType(nt string) memorystorepb.Instance_NodeType {
	return memorystorepb.Instance_NodeType(memorystorepb.Instance_NodeType_value[strings.TrimPrefix(nt, "REDIS_")])
}

// limitType is the node type whose limits r's nodes have.
func (r *clusterRecord) limitType() memorystorepb.Instance_NodeType {
	if r.Valkey != nil {
		return r.Valkey.nodeType()
	}
	return clusterLimitType(r.NodeType)
}

// typeName is node type nt as r's API names it.
func (r *clusterRecord) typeName(nt memorystorepb.Instance_NodeType) string {
	if r.Valkey != nil {
		return nt.String()
	}
	return "REDIS_" + nt.String()
}

// configField and kind are how r's API names its configs and itself.
func (r *clusterRecord) configField() string {
	if r.Valkey != nil {
		return "engine_configs"
	}
	return "redis_configs"
}

func (r *clusterRecord) kind() string {
	if r.Valkey != nil {
		return "instance"
	}
	return "cluster"
}

// nodeDefaults are the settings node type nt gives a node the user has
// not set.
func nodeDefaults(nt memorystorepb.Instance_NodeType) map[string]string {
	l, ok := nodeTypeLimits[nt]
	if !ok {
		return map[string]string{}
	}
	return map[string]string{"maxclients": strconv.Itoa(l.clients), "maxmemory-clients": l.clientsMem}
}

// nodeSettings are a node's server settings: node type nt's defaults
// under the configs cfg (but maxmemory, which maxMemoryOf reads).
func nodeSettings(nt memorystorepb.Instance_NodeType, cfg map[string]string) map[string]string {
	out := nodeDefaults(nt)
	for k, v := range serverConfigs(cfg) {
		out[k] = v
	}
	return out
}

// maxMemoryOf is the maxmemory, in bytes, of a node of type nt with the
// configs cfg: their maxmemory, else the node type's default writable
// keyspace.
func maxMemoryOf(nt memorystorepb.Instance_NodeType, cfg map[string]string) int64 {
	if v, ok := cfg["maxmemory"]; ok {
		if n, err := parseMemory(v); err == nil && n > 0 {
			return n
		}
	}
	return int64(nodeTypeLimits[nt].writableGB * gib)
}

var memoryRE = regexp.MustCompile(`^(?i)([0-9]+)(b|k|kb|m|mb|g|gb)?$`)

// parseMemory reads a maxmemory as the server does: a number of bytes,
// with the unit b, k (1000), kb (1024), m, mb, g or gb.
func parseMemory(v string) (int64, error) {
	m := memoryRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 0, fmt.Errorf("%q is not a size", v)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	mult := map[string]int64{"": 1, "b": 1, "k": 1000, "kb": 1 << 10, "m": 1000 * 1000, "mb": 1 << 20, "g": 1000 * 1000 * 1000, "gb": 1 << 30}[strings.ToLower(m[2])]
	if n > (1<<62)/mult {
		return 0, fmt.Errorf("%q is too large", v)
	}
	return n * mult, nil
}

var percentRE = regexp.MustCompile(`^([0-9]{1,3})%$`)

// checkNodeConfigs refuses configs cfg (named field) that node type nt,
// named name, does not support: a maxclients above its maximum number of
// client connections, a maxmemory above its capacity, a maxmemory-clients
// that is not a percentage.
func checkNodeConfigs(field, name string, nt memorystorepb.Instance_NodeType, cfg map[string]string) error {
	l, ok := nodeTypeLimits[nt]
	if !ok {
		return nil
	}
	if v, ok := cfg["maxclients"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return apierror.InvalidArgument("%s maxclients=%q is not a positive number of client connections", field, v)
		}
		if n > l.maxClients {
			return apierror.InvalidArgument("%s maxclients=%d is more than node type %s supports (%d client connections): modify the setting so that it is valid for the node type", field, n, name, l.maxClients)
		}
	}
	if v, ok := cfg["maxmemory-clients"]; ok {
		m := percentRE.FindStringSubmatch(strings.TrimSpace(v))
		if m == nil {
			return apierror.InvalidArgument("%s maxmemory-clients=%q must be an integer percent value between 0%% and 100%%", field, v)
		}
		if p, _ := strconv.Atoi(m[1]); p > 100 {
			return apierror.InvalidArgument("%s maxmemory-clients=%q must be an integer percent value between 0%% and 100%%", field, v)
		}
	}
	if v, ok := cfg["maxmemory"]; ok {
		n, err := parseMemory(v)
		if err != nil || n < 1 {
			return apierror.InvalidArgument("%s maxmemory=%q is not a size: give a number of bytes with the unit b, k, kb, m, mb, g or gb", field, v)
		}
		capGB, why := valkeyNodeSizes[nt], "its total node capacity"
		if nt == memorystorepb.Instance_SHARED_CORE_NANO {
			// "A hard limit of 1.12 GB".
			capGB, why = l.writableGB, "its hard limit"
		}
		if limit := int64(capGB * gib); n > limit {
			return apierror.InvalidArgument("%s maxmemory=%q is more than node type %s holds (%d bytes, %s): modify the setting so that it is valid for the node type", field, v, name, limit, why)
		}
	}
	return nil
}

// checkConfigsOn checks the configs cfg of r's nodes, of type nt.
func (r *clusterRecord) checkConfigsOn(nt memorystorepb.Instance_NodeType, cfg map[string]string) error {
	return checkNodeConfigs(r.configField(), r.typeName(nt), nt, cfg)
}

// checkNodeTypeMove checks a change of r's node type to nt, its configs
// then cfg: what the new node type does not support (checkNodeConfigs),
// data a primary holds that the new node type's maxmemory cannot ("You
// scaled to a smaller node type that doesn't have the capacity to hold
// all of the data": Memorystore "provides you with a recommended node
// type to scale down vertically"), and on a scale-down a key of 128 MB or
// more ("You can't update your cluster"). It reads the primaries, so the
// caller holds c.mu, as an update does while it sets configs on the nodes.
// The wording of each refusal is UNVERIFIED (re-read 2026-12-13: the
// pages give the limits, not Google's errors).
func (c *clusters) checkNodeTypeMove(ctx context.Context, r *clusterRecord, nt memorystorepb.Instance_NodeType, cfg map[string]string) error {
	if err := r.checkConfigsOn(nt, cfg); err != nil {
		return err
	}
	newMax := maxMemoryOf(nt, cfg)
	down := valkeyNodeSizes[nt] < valkeyNodeSizes[r.limitType()]
	if newMax >= r.maxMemory() && !down {
		return nil
	}
	var most int64
	for _, n := range r.Nodes {
		if !n.Primary {
			continue
		}
		used, err := c.usedMemory(ctx, r, n)
		if err != nil {
			return apierror.FailedPrecondition("%s %s: the data its nodes hold could not be read: %v", r.kind(), r.Name, err)
		}
		most = max(most, used)
	}
	if most > newMax {
		return apierror.FailedPrecondition("node_type %s does not have the capacity to hold the data of %s %s (%d bytes on a node, %d on a %s node): the recommended node type is %s",
			r.typeName(nt), r.kind(), r.Name, most, newMax, r.typeName(nt), r.typeName(r.recommendedNodeType(most, cfg)))
	}
	if !down {
		return nil
	}
	for _, n := range r.Nodes {
		if !n.Primary {
			continue
		}
		key, size, err := c.largestKey(ctx, r, n)
		if err != nil {
			return apierror.FailedPrecondition("%s %s: the keys its nodes hold could not be read: %v", r.kind(), r.Name, err)
		}
		if size >= largeKeyBytes {
			return apierror.FailedPrecondition("%s %s holds key %q of %d bytes: you can't update your %s to a smaller node type while a key is 128 MB or more; reduce the size of the key so that it's less than 128 MB, then try again",
				r.kind(), r.Name, key, size, r.kind())
		}
	}
	return nil
}

// recommendedNodeType is the smallest node type r may have, and the
// configs cfg allow, whose default writable keyspace holds used bytes.
func (r *clusterRecord) recommendedNodeType(used int64, cfg map[string]string) memorystorepb.Instance_NodeType {
	var types []memorystorepb.Instance_NodeType
	for nt := range valkeyNodeSizes {
		switch {
		case nt == memorystorepb.Instance_SHARED_CORE_NANO:
		case r.Valkey == nil && clusterDisabledOnly[nt]:
		case r.Valkey != nil && clusterDisabledOnly[nt] && r.Valkey.Mode != memorystorepb.Instance_CLUSTER_DISABLED.String():
		default:
			types = append(types, nt)
		}
	}
	sort.Slice(types, func(i, j int) bool {
		if valkeyNodeSizes[types[i]] != valkeyNodeSizes[types[j]] {
			return valkeyNodeSizes[types[i]] < valkeyNodeSizes[types[j]]
		}
		return types[i] < types[j]
	})
	for _, nt := range types {
		if r.checkConfigsOn(nt, withoutMaxMemory(cfg)) == nil && maxMemoryOf(nt, nil) >= used {
			return nt
		}
	}
	return memorystorepb.Instance_HIGHMEM_2XLARGE
}

var keyspaceRE = regexp.MustCompile(`(?m)^db([0-9]+):keys=`)

// largestKey is node n's largest key and its MEMORY USAGE, over each of
// its databases with keys.
func (c *clusters) largestKey(ctx context.Context, r *clusterRecord, n *clusterNode) (string, int64, error) {
	cl := c.dial(n.addr, r.password(), r.TransitCA)
	defer cl.Close()
	info, err := cl.Do(ctx, "INFO", "keyspace")
	if err != nil {
		return "", 0, fmt.Errorf("INFO keyspace on node %s: %w", n.Server, err)
	}
	var key string
	var most int64
	for _, m := range keyspaceRE.FindAllStringSubmatch(fmt.Sprint(info), -1) {
		if m[1] != "0" {
			if _, err := cl.Do(ctx, "SELECT", m[1]); err != nil {
				return "", 0, fmt.Errorf("SELECT %s on node %s: %w", m[1], n.Server, err)
			}
		}
		cursor := "0"
		for {
			reply, err := cl.Do(ctx, "SCAN", cursor, "COUNT", 1000)
			if err != nil {
				return "", 0, fmt.Errorf("SCAN on node %s: %w", n.Server, err)
			}
			parts, ok := reply.([]any)
			if !ok || len(parts) != 2 {
				break
			}
			keys, _ := parts[1].([]any)
			if len(keys) > 0 {
				var cmds [][]any
				for _, k := range keys {
					cmds = append(cmds, []any{"MEMORY", "USAGE", k, "SAMPLES", 0})
				}
				sizes, err := cl.Pipe(ctx, cmds)
				if err != nil {
					return "", 0, fmt.Errorf("MEMORY USAGE on node %s: %w", n.Server, err)
				}
				for i, s := range sizes {
					if v, ok := s.(int64); ok && v > most {
						key, most = fmt.Sprint(keys[i]), v
					}
				}
			}
			cursor = fmt.Sprint(parts[0])
			if cursor == "0" {
				break
			}
		}
	}
	return key, most, nil
}

// withoutMaxMemory is cfg but its maxmemory.
func withoutMaxMemory(cfg map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range cfg {
		if k != "maxmemory" {
			out[k] = v
		}
	}
	return out
}
