package sqladmin

// Cloud SQL read pools (#1524): an instance of instanceType
// READ_POOL_INSTANCE, "a group of read replica instances" each called a
// read pool node, reached through one read endpoint that "automatically
// redirects connections to one of the read pool nodes"; each node also has
// its own IP address (docs.cloud.google.com/sql/docs/mysql/about-read-pools
// and postgres/about-read-pools, create-read-pool and read-pool-autoscaling,
// read 2026-11-30).
//
// As AlloyDB's read pools are (#2277), each node here is a server of its
// own: a read replica of the pool's primary, its server the pool's and
// "-node-NN" (Spec.nodeSpec), started one at a time so that one base
// backup runs at once. The pool's own name is the read endpoint: in the
// cluster, a Service selecting every node's server (a VM on the pool's
// network reaches its private IP through it), and on the host, the
// connectors' route and the pool's address, which hand each new
// connection to the next node that serves (poolEngine). nodeCount scales
// the pool, the added nodes started and the removed ones deleted while the
// others serve; readPoolAutoScaleConfig scales it by its nodes' CPU
// utilization and connections (autoscale, below).
//
// #2345: Private Service Connect on a pool publishes a service attachment
// for its read endpoint and one for each node, answered as each node's
// pscServiceAttachmentLink with its own pscAutoConnections (the Admin
// API's PoolNodeConfig; Google's guides, re-read 2026-11-30, say only
// that "read pools support connections using public IP, private services
// access, and Private Service Connect", sqlserver/create-read-pool, so
// the read endpoint's attachment is UNVERIFIED). Managed connection
// pooling on a pool runs a pooler beside each node's server, the read
// endpoint handing each connection to one node's pooler. A SQL Server
// pool (sqlserver/about-read-pools) has 1 to 7 nodes, each seeded from
// and restoring its primary's log chain as a SQL Server read replica does
// (sqlserverlog.go), not by Read Scale Availability Groups as Google's.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// maxPoolNodes is the most nodes a read pool has: "Each read pool
// supports 1 to 20 nodes" (about-read-pools); create-read-pool's
// NODE_COUNT "ranges from 1 to 20".
const maxPoolNodes = 20

// msMaxPoolNodes is the most nodes a SQL Server read pool has: "Each read
// pool supports between 1 and 7 read pool nodes", and "The combined
// number of read replicas and read pool nodes replicating from the same
// primary instance can't exceed seven" (sqlserver/about-read-pools, read
// 2026-11-30).
const msMaxPoolNodes = 7

// poolNodeLimit is the most nodes a read pool of version has.
func poolNodeLimit(version string) int {
	if IsSQLServer(version) {
		return msMaxPoolNodes
	}
	return maxPoolNodes
}

const (
	readPoolType    = "READ_POOL_INSTANCE"
	readReplicaType = "READ_REPLICA_INSTANCE"
)

// ReadPool reports whether the spec is a read pool's.
func (s Spec) ReadPool() bool { return s.NodeCount > 0 }

// poolNodeName is the name of node i (from 1) of read pool pool, as
// create-read-pool's example names them: read-pool-node-01,
// read-pool-node-02.
func poolNodeName(pool string, i int) string { return fmt.Sprintf("%s-node-%02d", pool, i) }

// poolNodeServer is the name of node i's server in the cluster: the
// pool's server's and "-node-NN", or, where that would be longer than an
// instance's server name may be, a checksum of the pool's in its place.
func poolNodeServer(server string, i int) string {
	if n := poolNodeName(server, i); len(n) <= maxInstanceName {
		return n
	}
	return fmt.Sprintf("rp%08x-node-%02d", crc32.ChecksumIEEE([]byte(server)), i)
}

// nodeSpec is the spec node i's server runs: a ZONAL read replica of the
// pool's primary, its server poolNodeServer's, its private IP the node's,
// and its pods labelled for the pool's read endpoint (PoolServer). It is
// never recorded.
func (s Spec) nodeSpec(i int) Spec {
	n := s
	n.NodeCount, n.NodeIPs = 0, nil
	n.Server = poolNodeServer(s.ServerName(), i)
	n.PoolServer = s.ServerName()
	n.PrivateIP = ""
	if i-1 < len(s.NodeIPs) {
		n.PrivateIP = s.NodeIPs[i-1]
	}
	n.AvailabilityType, n.HAEpochs, n.HAPrimary, n.HAPassword = "ZONAL", [2]int{}, "", ""
	return n
}

// nodeServers are the pool's nodes' servers, node 1's first.
func (s Spec) nodeServers() []string {
	out := make([]string, s.NodeCount)
	for i := range out {
		out[i] = poolNodeServer(s.ServerName(), i+1)
	}
	return out
}

// nodeZone is node i's zone: "Google Cloud alternates the placement of
// nodes across the zones" of the pool's region (about-read-pools).
func (s Spec) nodeZone(i int) string {
	zs := zonesOf(s.region())
	if len(zs) == 0 {
		return s.region() + "-a"
	}
	return zs[(i-1)%len(zs)]
}

// poolEngine is a read pool's Engine: its read endpoint. Addr is the next
// of its nodes that serves, in turn; the other methods are the first
// serving node's, every node holding the primary's databases and users.
type poolEngine struct {
	name  string
	nodes []Engine
	turn  *atomic.Uint64
}

func (p *poolEngine) Instance() string { return p.name }

func (p *poolEngine) DatabaseVersion() string {
	if len(p.nodes) == 0 {
		return ""
	}
	return p.nodes[0].DatabaseVersion()
}

// InstalledVersion is the first node's that answers.
func (p *poolEngine) InstalledVersion(ctx context.Context) (string, error) {
	err := errors.New("no node of the read pool serves")
	for _, n := range p.nodes {
		v, e := n.InstalledVersion(ctx)
		if e == nil {
			return v, nil
		}
		err = e
	}
	return "", err
}

// next is the address of the next node in turn whose addr is not "".
func (p *poolEngine) next(addr func(Engine) string) string {
	if len(p.nodes) == 0 {
		return ""
	}
	start := int(p.turn.Add(1)-1) % len(p.nodes)
	for k := range p.nodes {
		if a := addr(p.nodes[(start+k)%len(p.nodes)]); a != "" {
			return a
		}
	}
	return ""
}

// Addr is the read endpoint's: the next serving node's address.
func (p *poolEngine) Addr() string { return p.next(func(e Engine) string { return e.Addr() }) }

// pick is the node a new connection to the read endpoint goes to: the
// next in turn whose server's tunnel is up, nil when none is. The
// connectors' route takes the node's server, or its managed connection
// pooler (#2345), from the one node, so a connection's address and its
// pooler's are the same node's.
func (p *poolEngine) pick() Engine {
	if len(p.nodes) == 0 {
		return nil
	}
	start := int(p.turn.Add(1)-1) % len(p.nodes)
	for k := range p.nodes {
		if n := p.nodes[(start+k)%len(p.nodes)]; n.Addr() != "" {
			return n
		}
	}
	return nil
}

// PoolerAddr is the read endpoint's managed connection pooler (#2345):
// the next node's pooler in turn, "" when the nodes pool no connections.
func (p *poolEngine) PoolerAddr() string {
	return p.next(func(e Engine) string {
		if pl, ok := e.(interface{ PoolerAddr() string }); ok {
			return pl.PoolerAddr()
		}
		return ""
	})
}

// serving is the first node whose tunnel is up, or the first node.
func (p *poolEngine) serving() Engine {
	for _, n := range p.nodes {
		if n.Addr() != "" {
			return n
		}
	}
	if len(p.nodes) > 0 {
		return p.nodes[0]
	}
	return namedEngine(p.name)
}

func (p *poolEngine) ListDatabases(ctx context.Context) ([]Database, error) {
	return p.serving().ListDatabases(ctx)
}
func (p *poolEngine) CreateDatabase(ctx context.Context, d Database) error {
	return p.serving().CreateDatabase(ctx, d)
}
func (p *poolEngine) UpdateDatabase(ctx context.Context, d Database) error {
	return p.serving().UpdateDatabase(ctx, d)
}
func (p *poolEngine) DeleteDatabase(ctx context.Context, name string) error {
	return p.serving().DeleteDatabase(ctx, name)
}
func (p *poolEngine) ListUsers(ctx context.Context) ([]User, error) {
	return p.serving().ListUsers(ctx)
}
func (p *poolEngine) CreateUser(ctx context.Context, u User, password string) error {
	return p.serving().CreateUser(ctx, u, password)
}
func (p *poolEngine) UpdateUser(ctx context.Context, u User, password string) error {
	return p.serving().UpdateUser(ctx, u, password)
}
func (p *poolEngine) DeleteUser(ctx context.Context, u User) error {
	return p.serving().DeleteUser(ctx, u)
}

// node is node i's engine (from 1), nil when there is none.
func (p *poolEngine) node(i int) Engine {
	if i < 1 || i > len(p.nodes) {
		return nil
	}
	return p.nodes[i-1]
}

// engineFor is the engine of spec's instance: a read pool's read
// endpoint over its nodes' servers, any other instance's own server.
// Called with emu held.
func (s *Server) engineFor(spec Spec) Engine {
	if !spec.ReadPool() {
		return s.writes.prov.Engine(spec)
	}
	v, _ := s.poolTurns.LoadOrStore(spec.Name, &atomic.Uint64{})
	pe := &poolEngine{name: spec.Name, turn: v.(*atomic.Uint64)}
	for i := 1; i <= spec.NodeCount; i++ {
		pe.nodes = append(pe.nodes, s.writes.prov.Engine(spec.nodeSpec(i)))
	}
	return pe
}

// nodeEngine is the engine of read pool node name (poolNodeName) and
// its pool's project, for the metrics read by a node's name; nil when it
// is none.
func (s *Server) nodeEngine(name string) (Engine, string) {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return nil, ""
	}
	for _, c := range s.writes.byName {
		if !c.spec.ReadPool() || !strings.HasPrefix(name, c.spec.Name+"-node-") {
			continue
		}
		pe, ok := c.engine.(*poolEngine)
		if !ok {
			continue
		}
		for i := 1; i <= c.spec.NodeCount; i++ {
			if poolNodeName(c.spec.Name, i) == name {
				return pe.node(i), c.spec.Project
			}
		}
	}
	return nil, ""
}

// startPoolNodes starts nodes from to to of spec's pool, one at a time:
// each takes its own base backup or dump of the primary.
func (s *Server) startPoolNodes(ctx context.Context, spec Spec, from, to int) error {
	for i := from; i <= to; i++ {
		if err := s.writes.prov.Start(ctx, spec.nodeSpec(i)); err != nil {
			return fmt.Errorf("read pool node %s: %w", poolNodeName(spec.Name, i), err)
		}
	}
	return nil
}

// removePoolNodes deletes nodes from to to of spec's pool, the last
// first, and with every node (from 1) the read endpoint's Service.
func (s *Server) removePoolNodes(ctx context.Context, spec Spec, from, to int) error {
	for i := to; i >= from; i-- {
		if err := s.writes.prov.Remove(ctx, poolNodeServer(spec.ServerName(), i)); err != nil {
			return fmt.Errorf("remove read pool node %s: %w", poolNodeName(spec.Name, i), err)
		}
	}
	if from <= 1 {
		return s.writes.prov.Remove(ctx, spec.ServerName())
	}
	return nil
}

// removeServers deletes spec's servers: a read pool's nodes and its read
// endpoint, any other instance's server.
func (s *Server) removeServers(ctx context.Context, spec Spec) error {
	if spec.ReadPool() {
		return s.removePoolNodes(ctx, spec, 1, spec.NodeCount)
	}
	return s.writes.prov.Remove(ctx, spec.ServerName())
}

// restartServers restarts spec's servers: every node of a read pool.
func (s *Server) restartServers(ctx context.Context, spec Spec) error {
	if !spec.ReadPool() {
		return s.writes.prov.Restart(ctx, spec)
	}
	for i := 1; i <= spec.NodeCount; i++ {
		if err := s.writes.prov.Restart(ctx, spec.nodeSpec(i)); err != nil {
			return err
		}
	}
	return nil
}

// startServers starts spec's servers, every node of a read pool, on
// spec's image: a maintenance event's update to a newer release (#2432),
// as self-service maintenance's bringUp does.
func (s *Server) startServers(ctx context.Context, spec Spec) error {
	if spec.ReadPool() {
		return s.startPoolNodes(ctx, spec, 1, spec.NodeCount)
	}
	return s.writes.prov.Start(ctx, spec)
}

// keptServers are the servers of spec's instance Prune keeps.
func keptServers(spec Spec) []string {
	if spec.ReadPool() {
		return spec.nodeServers()
	}
	return []string{spec.ServerName()}
}

// poolErr is an error about a read pool. Google's wording of these is
// UNVERIFIED (re-read 2026-11-30: docs.cloud.google.com/sql/docs/mysql/
// about-read-pools, create-read-pool, read-pool-autoscaling): the pages
// give the limits, not the messages, except the concurrent operations'
// (busyErr).
func poolErr(format string, args ...any) error {
	return Errorf(http.StatusBadRequest, "Invalid request: "+format, args...)
}

// busyErr is the documented failure of a create or scale while another
// runs on a read pool of the same primary: "Operation failed because
// another operation was already in progress."
func busyErr() error {
	return Errorf(http.StatusConflict, "Operation failed because another operation was already in progress.")
}

// poolBusyLocked reports whether a read pool of primary in project other
// than except is being created or scaled: "you must wait for a pending
// create, scale in, or scale out operation to finish ... This also applies
// to other read pools on the same primary" (about-read-pools). Called with
// emu held.
func (s *Server) poolBusyLocked(project, primary, except string) bool {
	for name, c := range s.writes.byName {
		if name == except || c.spec.Project != project || c.spec.MasterInstanceName != primary || !c.spec.ReadPool() {
			continue
		}
		if c.state == "PENDING_CREATE" || c.scaling {
			return true
		}
	}
	return false
}

// checkReadPoolLocked checks next, a read pool as created or patched,
// against what Google requires of one: its primary a CloudBurrow
// instance of the Enterprise Plus edition that is not itself a replica,
// in its region; the pool Enterprise Plus, ZONAL, running, with 1 to 20
// nodes (1 to 7 on SQL Server). existing is set for a patch of a pool
// whose primary is unchanged: after a switchover its primary is the new
// primary's DR replica (switchover.go), which it goes on replicating from.
// Called with emu held.
func (s *Server) checkReadPoolLocked(next Spec, existing bool) error {
	limit := poolNodeLimit(next.DatabaseVersion)
	if next.NodeCount < 1 || next.NodeCount > limit {
		return poolErr("nodeCount must be between 1 and %d for a read pool; it is %d.", limit, next.NodeCount)
	}
	if next.MasterInstanceName == "" {
		return poolErr("a read pool (instanceType %s) needs masterInstanceName, the primary instance it replicates from.", readPoolType)
	}
	if next.MasterUp {
		return poolErr("the primary %s must be a Cloud SQL Enterprise Plus edition instance; a read pool's primary is an instance created with instances.insert.",
			next.MasterInstanceName)
	}
	pc := s.writes.byName[next.MasterInstanceName]
	if pc == nil || pc.spec.Project != next.Project {
		return Errorf(http.StatusNotFound, "The Cloud SQL instance does not exist.")
	}
	switch {
	case pc.spec.ReadPool():
		return poolErr("%s is a read pool; a read pool replicates directly from a primary instance, not from another read pool.", next.MasterInstanceName)
	case pc.spec.External != nil:
		return poolErr("%s is a read replica; a read pool replicates directly from the primary instance and can't be a cascading replica.", next.MasterInstanceName)
	case pc.spec.MasterInstanceName != "" && !(existing && s.isDRReplicaLocked(pc.spec)):
		return poolErr("%s is a read replica; a read pool replicates directly from the primary instance and can't be a cascading replica.", next.MasterInstanceName)
	case editionOf(pc.spec) != "ENTERPRISE_PLUS":
		return poolErr("read pools require a Cloud SQL Enterprise Plus edition primary; %s is %s.", next.MasterInstanceName, editionOf(pc.spec))
	case editionOf(next) != "ENTERPRISE_PLUS":
		return poolErr("a read pool must be Cloud SQL Enterprise Plus edition (settings.edition ENTERPRISE_PLUS); it is %s.", editionOf(next))
	case next.region() != pc.spec.region():
		return poolErr("a read pool must be in its primary's region, %s; it is %s.", pc.spec.region(), next.region())
	case next.Regional():
		return poolErr("a read pool has no availabilityType: its nodes are spread across the region's zones. Leave settings.availabilityType unset.")
	case next.Stopped():
		return poolErr("read pool nodes can't be started or stopped: settings.activationPolicy NEVER is not supported on a read pool.")
	case isCASMode(specCAMode(&next)):
		return poolErr("read pools don't support SSL/TLS certificates using a shared CA or a customer-managed CA (serverCaMode %s).", specCAMode(&next))
	case next.FailoverDR != "":
		return poolErr("a read pool can't be a DR replica.")
	}
	if IsSQLServer(next.DatabaseVersion) {
		return s.checkMSReadPoolLocked(next, pc.spec)
	}
	return nil
}

// checkMSReadPoolLocked checks what Google requires of a SQL Server read
// pool beyond any other's (sqlserver/about-read-pools, create-read-pool,
// read 2026-11-30): its nodes, with the primary's other read replicas
// and other pools' nodes, at most seven ("The combined number of read
// replicas and read pool nodes replicating from the same primary instance
// can't exceed seven"); no cascadable replica of the same primary
// ("Primary instances can't use both read pools and cascadable
// replicas"); and no DR replica of it ("Advanced disaster recovery isn't
// compatible with read pools"). Its version is checked as a read
// replica's (prepareMSReplica). Called with emu held.
func (s *Server) checkMSReadPoolLocked(next, primary Spec) error {
	others := 0
	for _, rn := range s.replicaNamesLocked(next.Project, primary.Name) {
		rc := s.writes.byName[rn]
		if rn == next.Name || rc == nil {
			continue
		}
		if rc.spec.MSCascadable {
			return poolErr("%s has the cascadable replica %s; a primary instance can't use both read pools and cascadable replicas.", primary.Name, rn)
		}
		if rc.spec.ReadPool() {
			others += rc.spec.NodeCount
		} else {
			others++
		}
	}
	// An autoscaled pool may grow to its maximum: "When autoscaling is
	// enabled on a read pool, you must indicate a valid maximum node count
	// for the read pool" (sqlserver/about-read-pools).
	most := next.NodeCount
	if cfg, _ := autoScaleOf(next); cfg != nil && cfg.Enabled {
		most = max(most, cfg.MaxNodeCount)
	}
	if others+most > msMaxPoolNodes {
		return poolErr("the read replicas and read pool nodes replicating from %s can't exceed %d; it has %d besides this pool's %d nodes.",
			primary.Name, msMaxPoolNodes, others, most)
	}
	if primary.FailoverDR != "" {
		return poolErr("advanced disaster recovery isn't compatible with read pools: %s has the DR replica %s.", primary.Name, primary.FailoverDR)
	}
	return nil
}

// msPoolReplicaLocked refuses a SQL Server read replica of primary, which
// has a read pool, that Google's limits leave no room for: a cascadable
// one, or one more than the seven replicas and pool nodes in all. Called
// with emu held.
func (s *Server) msPoolReplicaLocked(project, primary string, cascadable bool) error {
	n, pooled := 0, false
	for _, rn := range s.replicaNamesLocked(project, primary) {
		rc := s.writes.byName[rn]
		if rc == nil {
			continue
		}
		if rc.spec.ReadPool() {
			n += rc.spec.NodeCount
			pooled = true
		} else {
			n++
		}
	}
	switch {
	case !pooled:
		return nil
	case cascadable:
		return poolErr("%s has a read pool; a primary instance can't use both read pools and cascadable replicas.", primary)
	case n+1 > msMaxPoolNodes:
		return poolErr("the read replicas and read pool nodes replicating from %s can't exceed %d; it has %d.", primary, msMaxPoolNodes, n)
	}
	return nil
}

// assignNodeIPsLocked gives each node of next, a read pool on a VPC
// network, a private IP of its own from its pool's range ("Each read pool
// node has its own IP address", about-read-pools), keeping those it has.
// Called with emu held, after assignNetworkingLocked.
func (s *Server) assignNodeIPsLocked(next *Spec) error {
	if !next.ReadPool() || next.PrivateNetwork == "" {
		next.NodeIPs = nil
		return nil
	}
	keep := next.NodeIPs
	if len(keep) > next.NodeCount {
		keep = keep[:next.NodeCount]
	}
	next.NodeIPs = append([]string(nil), keep...)
	for len(next.NodeIPs) < next.NodeCount {
		ip, err := s.freePrivateIPLocked(*next)
		if err != nil {
			return err
		}
		next.NodeIPs = append(next.NodeIPs, ip)
	}
	return nil
}

// autoScaleConfig is settings.readPoolAutoScaleConfig.
type autoScaleConfig struct {
	Enabled                 bool `json:"enabled"`
	MinNodeCount            int  `json:"minNodeCount"`
	MaxNodeCount            int  `json:"maxNodeCount"`
	DisableScaleIn          bool `json:"disableScaleIn"`
	ScaleInCooldownSeconds  int  `json:"scaleInCooldownSeconds"`
	ScaleOutCooldownSeconds int  `json:"scaleOutCooldownSeconds"`
	TargetMetrics           []struct {
		Metric      string  `json:"metric"`
		TargetValue float64 `json:"targetValue"`
	} `json:"targetMetrics"`
}

// The autoscaler's target metrics and their ranges (read-pool-autoscaling:
// AVERAGE_CPU_UTILIZATION 0.1 to 0.9, AVERAGE_DB_CONNECTIONS 10 to
// 100,000).
const (
	metricCPU   = "AVERAGE_CPU_UTILIZATION"
	metricConns = "AVERAGE_DB_CONNECTIONS"
)

// defaultCooldown is the time between autoscaling operations unless a
// cooldown is set, and minCooldown the least either may be: "The default
// cooldown period between autoscaling operations is 600 seconds ... The
// minimum value is 60 seconds" (read-pool-autoscaling).
const (
	defaultCooldown = 600 * time.Second
	minCooldown     = 60
)

// autoScaleOf is spec's readPoolAutoScaleConfig, nil when it has none.
func autoScaleOf(spec Spec) (*autoScaleConfig, error) {
	raw, ok := spec.Settings["readPoolAutoScaleConfig"]
	if !ok || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var c autoScaleConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, poolErr("settings.readPoolAutoScaleConfig: %v.", err)
	}
	return &c, nil
}

func (c *autoScaleConfig) cooldown(seconds int) time.Duration {
	if seconds == 0 {
		return defaultCooldown
	}
	return time.Duration(seconds) * time.Second
}

// checkAutoScale checks next's readPoolAutoScaleConfig: only a read pool
// has one; enabled, it has a minimum and a maximum node count within the
// pool's 1 to 20, the pool's nodeCount between them ("If you enable
// autoscaling on an existing read pool, the current node count must be
// within the minimum and maximum range"), and at least one target metric
// within its range; a cooldown is at least 60 seconds.
func checkAutoScale(next Spec) error {
	c, err := autoScaleOf(next)
	if err != nil || c == nil {
		return err
	}
	if !next.ReadPool() {
		return poolErr("settings.readPoolAutoScaleConfig is only available for read pools (instanceType %s).", readPoolType)
	}
	for _, cd := range []struct {
		name string
		v    int
	}{{"scaleInCooldownSeconds", c.ScaleInCooldownSeconds}, {"scaleOutCooldownSeconds", c.ScaleOutCooldownSeconds}} {
		if cd.v != 0 && cd.v < minCooldown {
			return poolErr("readPoolAutoScaleConfig.%s must be at least %d seconds; it is %d.", cd.name, minCooldown, cd.v)
		}
	}
	if !c.Enabled {
		return nil
	}
	if c.MinNodeCount == 0 || c.MaxNodeCount == 0 {
		return poolErr("readPoolAutoScaleConfig needs minNodeCount and maxNodeCount when autoscaling is enabled.")
	}
	limit := poolNodeLimit(next.DatabaseVersion)
	if c.MinNodeCount < 1 || c.MaxNodeCount > limit || c.MinNodeCount > c.MaxNodeCount {
		return poolErr("readPoolAutoScaleConfig's minNodeCount (%d) and maxNodeCount (%d) must be between 1 and %d, the minimum not above the maximum.",
			c.MinNodeCount, c.MaxNodeCount, limit)
	}
	// SQL Server's connections target is "Between 10 and 32,767"
	// (sqlserver/read-pool-autoscaling, read 2026-11-30); the others'
	// 10 to 100,000.
	maxConns := 100000.0
	if IsSQLServer(next.DatabaseVersion) {
		maxConns = 32767
	}
	if next.NodeCount < c.MinNodeCount || next.NodeCount > c.MaxNodeCount {
		return poolErr("the read pool's nodeCount, %d, must be within readPoolAutoScaleConfig's minNodeCount (%d) and maxNodeCount (%d).",
			next.NodeCount, c.MinNodeCount, c.MaxNodeCount)
	}
	if len(c.TargetMetrics) == 0 {
		return poolErr("readPoolAutoScaleConfig needs a target metric, %s or %s, when autoscaling is enabled.", metricCPU, metricConns)
	}
	seen := map[string]bool{}
	for _, m := range c.TargetMetrics {
		if seen[m.Metric] {
			return poolErr("readPoolAutoScaleConfig names the target metric %s twice.", m.Metric)
		}
		seen[m.Metric] = true
		switch m.Metric {
		case metricCPU:
			if m.TargetValue < 0.1 || m.TargetValue > 0.9 {
				return poolErr("the target value of %s must be between 0.1 and 0.9; it is %v.", metricCPU, m.TargetValue)
			}
		case metricConns:
			if m.TargetValue < 10 || m.TargetValue > maxConns {
				return poolErr("the target value of %s must be between 10 and %v; it is %v.", metricConns, maxConns, m.TargetValue)
			}
		default:
			return poolErr("invalid target metric %q: it must be %s or %s.", m.Metric, metricCPU, metricConns)
		}
	}
	return nil
}

// poolNodesJSON adds a read pool's nodeCount and nodes to in: each node's
// name, zone, addresses, DNS name and state, RUNNABLE when its server
// answers, PENDING_CREATE while it is being added, and REPAIRING otherwise
// ("The read pool node needs to be repaired").
func (s *Server) poolNodesJSON(ctx context.Context, in map[string]any, c *created) {
	s.emu.RLock()
	spec, state, scaling, e := c.spec, c.state, c.scaling, c.engine
	s.emu.RUnlock()
	in["instanceType"] = readPoolType
	in["nodeCount"] = spec.NodeCount
	pe, _ := e.(*poolEngine)
	nodes := []any{}
	for i := 1; i <= spec.NodeCount; i++ {
		ns := spec.nodeSpec(i)
		name := poolNodeName(spec.Name, i)
		host, st := "127.0.0.1", "PENDING_CREATE"
		var ne Engine
		if pe != nil {
			ne = pe.node(i)
		}
		if ne != nil {
			if h, _, err := net.SplitHostPort(ne.Addr()); err == nil && h != "" {
				host = h
			}
			if state != "PENDING_CREATE" {
				nctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, err := ne.InstalledVersion(nctx)
				cancel()
				switch {
				case err == nil:
					st = "RUNNABLE"
				case scaling || state == "MAINTENANCE":
					st = "PENDING_CREATE"
				default:
					st = "REPAIRING"
				}
			}
		}
		if state == "PENDING_DELETE" {
			st = "PENDING_DELETE"
		}
		node := map[string]any{"name": name, "gceZone": spec.nodeZone(i), "ipAddresses": ipAddressesJSON(ns, host),
			"dnsName": dnsName(spec.Project, name) + ".", "state": st}
		poolNodeDNSJSON(node, spec, i)
		if spec.pscEnabled() {
			// Private Service Connect on the pool (#2345): each node's
			// service attachment, and its automatic endpoints.
			att := poolNodeAttachment(spec, i)
			node["pscServiceAttachmentLink"] = att
			if list := s.autoConnectionsOf(spec, att); list != nil {
				node["pscAutoConnections"] = list
			}
		}
		nodes = append(nodes, node)
	}
	in["nodes"] = nodes
	// A read pool's nodes are in the region's zones, not one.
	if st, ok := in["settings"].(map[string]any); ok {
		delete(st, "availabilityType")
	}
}

// reshapePool runs a read pool's change in the background, under opID:
// nodes added (one at a time) or removed while the others serve, a read
// replica made a pool (its server replaced by the pool's nodes, its
// address the read endpoint's) or a pool made a read replica, or every
// node started again with changed flags (restart).
func (s *Server) reshapePool(name string, cur, next Spec, restart bool, opID string) error {
	timeout := startTimeout * time.Duration(max(1, next.NodeCount, cur.NodeCount))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// A reset cancels the change (ResetProject); see orphan below.
	s.emu.Lock()
	mine := s.writes.byName[name]
	if mine != nil {
		mine.stopScale = cancel
	}
	s.emu.Unlock()
	err := s.reshapePoolServers(ctx, name, cur, next, restart)
	if err == nil && IsSQLServer(next.DatabaseVersion) && (next.NodeCount > cur.NodeCount || next.ReadPool() != cur.ReadPool()) {
		// The new servers, a SQL Server pool's added nodes or the
		// replica a pool was made, are seeded from the primary's log
		// chain before the change is done (#2345), as a new replica is.
		err = s.msSeedReplica(ctx, name)
	}
	s.emu.Lock()
	c := s.writes.byName[name]
	// Deleted or reset while it ran: the servers it started after theirs
	// were removed go too, of either shape (#2405).
	orphan := mine != nil && mine.state == "PENDING_DELETE" && (c == nil || c == mine)
	if mine != nil {
		mine.stopScale = nil
	}
	if orphan {
		c = nil
	}
	if c != nil {
		c.scaling, c.autoScaling = false, false
		if c.state == "MAINTENANCE" {
			c.state = "RUNNABLE"
		}
		if err != nil {
			c.state, c.failure = "FAILED", err.Error()
		}
		c.engine = s.engineFor(c.spec)
	}
	s.emu.Unlock()
	if orphan {
		rctx, rcancel := context.WithTimeout(s.lifetime(), startTimeout)
		_ = s.removeServers(rctx, cur)
		_ = s.removeServers(rctx, next)
		rcancel()
		err = errors.Join(err, errors.New("the instance was deleted while its read pool changed"))
	}
	if err == nil {
		// The automatic Private Service Connect endpoints of the nodes
		// follow (#2345): those of added nodes are made, removed nodes'
		// go, and a pool made a replica has none.
		if cur.ReadPool() && !next.ReadPool() {
			s.clearNodeAutoConnections(cur)
		}
		s.syncAutoConnections(next, false)
	}
	if opID != "" {
		s.finish(opID, err)
	}
	return err
}

func (s *Server) reshapePoolServers(ctx context.Context, name string, cur, next Spec, restart bool) error {
	switch {
	case next.ReadPool() && !cur.ReadPool():
		// "The IP address of the read replica becomes the read endpoint
		// of the read pool" (create-read-pool): the nodes start, each
		// joining the replica's Service, which then selects them; the
		// replica's own server goes.
		if err := s.startPoolNodes(ctx, next, 1, next.NodeCount); err != nil {
			return err
		}
		s.setEngine(name)
		if err := s.writes.prov.Remove(ctx, cur.ServerName()); err != nil {
			return err
		}
		// Its Service went with it: node 1's start makes the read
		// endpoint's again.
		return s.writes.prov.Start(ctx, next.nodeSpec(1))
	case cur.ReadPool() && !next.ReadPool():
		// The replica's server starts, its Service selecting it again,
		// then the nodes go.
		if err := s.writes.prov.Start(ctx, next); err != nil {
			return err
		}
		s.setEngine(name)
		for i := cur.NodeCount; i >= 1; i-- {
			if err := s.writes.prov.Remove(ctx, poolNodeServer(cur.ServerName(), i)); err != nil {
				return err
			}
		}
		return nil
	}
	if restart {
		// Settings apply to every node; a flag starts each again.
		if err := s.startPoolNodes(ctx, next, 1, min(cur.NodeCount, next.NodeCount)); err != nil {
			return err
		}
	}
	if next.NodeCount > cur.NodeCount {
		return s.startPoolNodes(ctx, next, cur.NodeCount+1, next.NodeCount)
	}
	if next.NodeCount < cur.NodeCount {
		return s.removePoolNodes(ctx, cur, next.NodeCount+1, cur.NodeCount)
	}
	return nil
}

// setEngine makes name's engine its spec's.
func (s *Server) setEngine(name string) {
	s.emu.Lock()
	defer s.emu.Unlock()
	if c := s.writes.byName[name]; c != nil {
		c.engine = s.engineFor(c.spec)
	}
}

// poolVerbs are the operations a read pool does not support
// (about-read-pools' "Unsupported operations": enable or disable
// replication, promote replica, restart, import, export, failover,
// re-encrypt and clone).
var poolVerbs = map[string]bool{
	"startReplica": true, "stopReplica": true, "promoteReplica": true, "restart": true, "import": true,
	"export": true, "failover": true, "reencrypt": true, "clone": true,
}

// poolRefusal refuses on a read pool what Google's read pools do not
// support.
func (s *Server) poolRefusal(c *created, method string, rest []string, verb string) error {
	if c == nil || method != http.MethodPost {
		return nil
	}
	s.emu.RLock()
	pool := c.spec.ReadPool()
	s.emu.RUnlock()
	if !pool {
		return nil
	}
	v := verb
	if len(rest) == 3 {
		v = rest[2]
	}
	if poolVerbs[v] {
		return poolErr("the operation %s is not supported for read pools.", v)
	}
	return nil
}

// primaryNonOps are the requests on an instance that are not operations
// of it, which a read pool's autoscaling does not block: the connectors'
// certificates and executeSql.
var primaryNonOps = map[string]bool{
	"generateEphemeralCert": true, "createEphemeral": true, "executeSql": true, "verifyExternalSyncSettings": true,
}

// primaryBusyRefusal refuses a change of c, the primary of a read pool
// the autoscaler is scaling (#2345): "All other operations on the read
// pool and the primary instance are blocked until read pool autoscaling
// completes", and "If a read pool autoscaling operation is in progress,
// you must wait for it to finish before running other updates on the
// read pool or on the primary instance" (postgres/, mysql/ and sqlserver/
// read-pool-autoscaling, read 2026-12-02), with the concurrent
// operations' documented 409 (busyErr). Reads, the connectors' requests
// and the pool's own changes (patch, delete: c.scaling) are not this
// check's. That Google's answer to such a request is this 409, rather
// than an operation queued behind the scale, is
// UNVERIFIED (re-read 2026-12-02: the pages say only "blocked").
func (s *Server) primaryBusyRefusal(c *created, method string, rest []string, verb string) error {
	if c == nil || method == http.MethodGet || method == http.MethodHead {
		return nil
	}
	v := verb
	if len(rest) >= 3 {
		v, _, _ = strings.Cut(rest[2], ":")
		if _, sub, ok := strings.Cut(rest[len(rest)-1], ":"); ok {
			v = sub
		}
	}
	if primaryNonOps[v] || primaryNonOps[verb] {
		return nil
	}
	s.emu.RLock()
	defer s.emu.RUnlock()
	if c.spec.ReadPool() || s.writes == nil {
		return nil
	}
	for _, n := range s.replicaNamesLocked(c.spec.Project, c.spec.Name) {
		if rc := s.writes.byName[n]; rc != nil && rc.spec.ReadPool() && rc.autoScaling {
			return busyErr()
		}
	}
	return nil
}

// ---- Autoscaling (read-pool-autoscaling) ----

// autoscaleInterval is how often the autoscaler reads each read pool's
// load. Google does not say how often it evaluates.
const autoscaleInterval = 15 * time.Second

// NodeCPU reads a server's CPU time, in seconds, since its pod started;
// ok is false when it cannot be read. cmd/cloudburrow reads the pods'
// counters from the kubelet, as Cloud Monitoring's cpu/utilization is.
type NodeCPU func(ctx context.Context, server string) (seconds float64, ok bool)

// SetReadPoolCPU sets what the read pool autoscaler reads its nodes'
// CPU time with; without it, AVERAGE_CPU_UTILIZATION is not acted on.
func (s *Server) SetReadPoolCPU(f NodeCPU) {
	s.asMu.Lock()
	defer s.asMu.Unlock()
	s.nodeCPU = f
}

type cpuSample struct {
	seconds float64
	at      time.Time
}

func (s *Server) autoscaleLoop(stop <-chan struct{}) {
	t := time.NewTicker(autoscaleInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.autoscaleTick(context.Background())
		}
	}
}

// autoscaleTick reads every autoscaled read pool's load and scales it.
func (s *Server) autoscaleTick(ctx context.Context) {
	var names []string
	s.emu.RLock()
	for name, c := range s.writes.byName {
		if cfg, _ := autoScaleOf(c.spec); cfg != nil && cfg.Enabled && c.spec.ReadPool() && c.state == "RUNNABLE" && !c.scaling {
			names = append(names, name)
		}
	}
	s.emu.RUnlock()
	for _, name := range names {
		s.autoscale(ctx, name)
	}
}

// poolLoad is a read pool's mean CPU utilization and mean connections
// per node; each ok is whether it was read.
func (s *Server) poolLoad(ctx context.Context, spec Spec, pe *poolEngine) (cpu float64, cpuOK bool, conns float64, connsOK bool) {
	s.asMu.Lock()
	read := s.nodeCPU
	if s.cpuLast == nil {
		s.cpuLast = map[string]cpuSample{}
	}
	s.asMu.Unlock()
	cores, _ := TierShape(spec.Tier)
	var cpuSum, connSum float64
	cpuN, connN := 0, 0
	for i := 1; i <= spec.NodeCount; i++ {
		ne := pe.node(i)
		if ne == nil {
			continue
		}
		if ie, ok := ne.(insightsEngine); ok {
			if st, err := ie.SystemStats(ctx); err == nil {
				// The reading's own connection is CloudBurrow's, not the
				// workload's.
				connSum += float64(max(st.Connections-1, 0))
				connN++
			}
		}
		if read == nil || cores <= 0 {
			continue
		}
		server := poolNodeServer(spec.ServerName(), i)
		sec, ok := read(ctx, server)
		if !ok {
			continue
		}
		now := time.Now()
		s.asMu.Lock()
		prev, had := s.cpuLast[server]
		s.cpuLast[server] = cpuSample{seconds: sec, at: now}
		s.asMu.Unlock()
		if had && sec >= prev.seconds && now.After(prev.at) {
			cpuSum += (sec - prev.seconds) / now.Sub(prev.at).Seconds() / cores
			cpuN++
		}
	}
	if cpuN > 0 {
		cpu, cpuOK = cpuSum/float64(cpuN), true
	}
	if connN > 0 {
		conns, connsOK = connSum/float64(connN), true
	}
	return
}

// autoscaleTarget is the node count cfg's target metrics ask of a pool of
// n nodes at the load read: for each metric, the nodes that bring its
// mean to the target (n times the reading over the target, rounded up),
// the higher of the two when both are set ("If both target metrics are
// active, then Cloud SQL applies the higher maximum node count"), within
// the minimum and maximum. ok is false when no metric was read.
func autoscaleTarget(cfg *autoScaleConfig, n int, cpu float64, cpuOK bool, conns float64, connsOK bool) (int, bool) {
	want, read := 0, false
	for _, m := range cfg.TargetMetrics {
		var v float64
		switch {
		case m.Metric == metricCPU && cpuOK:
			v = cpu
		case m.Metric == metricConns && connsOK:
			v = conns
		default:
			continue
		}
		if m.TargetValue <= 0 {
			continue
		}
		read = true
		want = max(want, int(math.Ceil(float64(n)*v/m.TargetValue-1e-9)))
	}
	if !read {
		return n, false
	}
	return min(max(want, cfg.MinNodeCount), cfg.MaxNodeCount), true
}

// autoscale scales read pool name to what its load asks for: out by as
// many nodes as it needs, in by one ("Scale-in operations remove one node
// at a time. Scale-out operations add as many nodes as needed"), each no
// sooner than its cooldown after the last of its kind, on the server's
// clock (ClockPath advances it), and in not at all with disableScaleIn.
// The change runs as an UPDATE operation, as Google's does.
func (s *Server) autoscale(ctx context.Context, name string) {
	s.emu.RLock()
	c := s.writes.byName[name]
	if c == nil {
		s.emu.RUnlock()
		return
	}
	spec := c.spec
	pe, _ := c.engine.(*poolEngine)
	s.emu.RUnlock()
	cfg, _ := autoScaleOf(spec)
	if cfg == nil || !cfg.Enabled || pe == nil {
		return
	}
	cpu, cpuOK, conns, connsOK := s.poolLoad(ctx, spec, pe)
	want, ok := autoscaleTarget(cfg, spec.NodeCount, cpu, cpuOK, conns, connsOK)
	if !ok || want == spec.NodeCount {
		return
	}
	now := s.Clock()
	last := func(v string) time.Time {
		t, _ := time.Parse(time.RFC3339Nano, v)
		return t
	}
	next := spec
	if want > spec.NodeCount {
		if t := last(spec.ScaledOut); !t.IsZero() && now.Sub(t) < cfg.cooldown(cfg.ScaleOutCooldownSeconds) {
			return
		}
		next.NodeCount, next.ScaledOut = want, now.Format(time.RFC3339Nano)
	} else {
		if cfg.DisableScaleIn {
			return
		}
		if t := last(spec.ScaledIn); !t.IsZero() && now.Sub(t) < cfg.cooldown(cfg.ScaleInCooldownSeconds) {
			return
		}
		next.NodeCount, next.ScaledIn = spec.NodeCount-1, now.Format(time.RFC3339Nano)
	}
	s.emu.Lock()
	c = s.writes.byName[name]
	if c == nil || c.state != "RUNNABLE" || c.scaling || c.spec.NodeCount != spec.NodeCount ||
		s.poolBusyLocked(spec.Project, spec.MasterInstanceName, name) {
		s.emu.Unlock()
		return
	}
	if err := s.assignNodeIPsLocked(&next); err != nil {
		s.emu.Unlock()
		return
	}
	next.SettingsVersion++
	c.spec, c.scaling, c.autoScaling = next, true, true
	c.engine = s.engineFor(next)
	err := s.saveLocked()
	s.emu.Unlock()
	if err != nil {
		return
	}
	op := s.pending("http://"+s.Addr()+"/v1/", spec.Project, name, "UPDATE")
	if err := s.reshapePool(name, spec, next, false, op["name"].(string)); err == nil {
		// "the system event audit log message associated with method
		// cloudsql.instances.readPoolAutoScale, which contains the old
		// and new node count" (read-pool-autoscaling, read 2026-12-02).
		s.audit(AuditEvent{Project: spec.Project, Instance: name, Region: spec.region(), Method: methodReadPoolAutoScale,
			Time: time.Now().UTC(), OldNodeCount: spec.NodeCount, NewNodeCount: next.NodeCount})
	}
}
