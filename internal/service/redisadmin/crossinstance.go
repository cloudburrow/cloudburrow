package redisadmin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Cross-instance replication, migration and engine upgrades of a
// Memorystore for Valkey instance (#1557), as Google documents them.
//
// Cross-instance replication is served for CLUSTER_DISABLED instances: a
// secondary is created with cross_instance_replication_config.instance_role
// SECONDARY and primary_instance, and its primary node is then a replica
// (REPLICAOF) of the primary instance's primary node, its own replicas
// chained to it, so the secondary serves reads of the primary's data and
// refuses writes (READONLY). UpdateInstance of the config switches over
// (a secondary updated to PRIMARY, with every other member as its
// secondary_instances: it stops replicating, and the others replicate
// from it) and detaches (a secondary updated to NONE stops replicating; a
// primary updated to NONE, or to fewer secondary_instances, detaches
// them). A primary with secondaries is not deleted until they are
// detached. With in-transit encryption (SERVER_AUTHENTICATION, #1563),
// which a secondary takes from its primary, each member keeps its own CA
// and its nodes trust every member's (cirConfig.PeerCAs, given to a node
// at its start and to the running ones by CONFIG SET tls-ca-cert-file
// before a switchover), so they replicate over TLS (tls-replication)
// whichever member is the primary. In CLUSTER mode, where a node refuses
// REPLICAOF ("REPLICAOF not allowed in cluster mode", measured by
// TestMemorystoreValkeyClusterUpgradeKeepsWrites) and follows only a
// primary of its own cluster, each shard of a secondary is fed by a
// replication link CloudBurrow runs (crossclusterlink.go, #1577); the
// switchover and detach are the same updates.
//
// Migration (StartMigration, FinishMigration) from a self-managed Valkey or
// Redis server into a CLUSTER_DISABLED instance is the same replication:
// the instance's primary replicates the source at self_managed_source's
// ip_address and port (MIGRATING; migration_config.state
// REPLICATION_ESTABLISHED once linked), and FinishMigration, once the
// instance's offset has caught up with the source's (unless force), stops
// replicating (MIGRATED, ACTIVE). A source that is another server of this
// CloudBurrow instance (a Memorystore for Redis instance, a node of a
// Valkey instance or Redis cluster) is named by the host address its
// clients use, which is reached inside the cluster at its own address;
// any other address is replicated from as it is. A source with AUTH
// fails the migration FAILED_PRECONDITION at once (#1524, sourceOpen):
// self_managed_source has no credentials (rechecked against googleapis'
// memorystore/v1 and the Go client through v1.9.0, 2026-12-01), as
// Google's guide asks for AUTH and TLS to be turned off on the source. A
// CLUSTER_DISABLED instance with in-transit encryption migrates since
// #1524, its primary replicating the plain-TCP source with
// tls-replication off for that link (migrationTLS); a CLUSTER mode one
// too (#1524, 2026-12-02): its shards are fed by CloudBurrow's replication
// links, which read the plain-TCP source and write to the instance's
// primaries over TLS with the instance's CA, as cross-region secondaries'
// links do. Migration into CLUSTER mode is crossclustermigration.go's.
//
// An engine_version update to a later version (VALKEY_7_2, VALKEY_8_0,
// VALKEY_9_0, VALKEY_9_1) is a rolling upgrade (#1563): new nodes of the new version's
// image join as replicas of the old ones, the first of each shard is
// promoted once synced (CLUSTER FAILOVER in CLUSTER mode; in CLUSTER_
// DISABLED mode the old primary's writes are paused until the new node has
// its offset, and it then replicates the new one), and the old nodes are
// removed: every write the old nodes acknowledged is kept.

// remoteInstance is a member of cross-instance replication.
type remoteInstance struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// cirConfig is an instance's cross_instance_replication_config.
type cirConfig struct {
	Role    string          `json:"role"`
	Primary *remoteInstance `json:"primary,omitempty"`
	// Secondaries are every secondary of the primary: a primary's
	// secondary_instances, and the membership of each.
	Secondaries []remoteInstance `json:"secondaries,omitempty"`
	Updated     time.Time        `json:"updated"`
	// PeerCAs, PEM, are the members' CAs with in-transit encryption,
	// which each member's nodes trust besides their own.
	PeerCAs string `json:"peerCas,omitempty"`
	// Rejoin marks a former primary that a switchover found unavailable
	// (#3167): its nodes were not written to, and it replicates its new
	// primary once it serves again (switchoverdown.go). Not rendered: the
	// API reports it a secondary from the switchover on.
	Rejoin bool `json:"rejoin,omitempty"`
}

// migration is an instance's migration_config.
type migration struct {
	IP                string `json:"ip"`
	Port              int32  `json:"port"`
	NetworkAttachment string `json:"networkAttachment"`
	// State is "" while replication is being established, then
	// REPLICATION_ESTABLISHED, MIGRATED.
	State string `json:"state,omitempty"`
	Force bool   `json:"force,omitempty"`
	// host and port are where the nodes reach the source.
	host string
	port int
}

// migrating is whether a migration is under way: neither MIGRATED nor
// ROLLED_BACK, after which the instance is its own again (#1577).
func (m *migration) migrating() bool {
	return m != nil && m.State != memorystorepb.MigrationConfig_MIGRATED.String() && m.State != memorystorepb.MigrationConfig_ROLLED_BACK.String()
}

func (v *valkeyFields) role() string {
	if v.CIR == nil || v.CIR.Role == "" {
		return memorystorepb.CrossInstanceReplicationConfig_NONE.String()
	}
	return v.CIR.Role
}

func renderRemote(x remoteInstance) *memorystorepb.CrossInstanceReplicationConfig_RemoteInstance {
	return &memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{Instance: x.Name, Uid: x.UID}
}

// renderCIR sets out's cross_instance_replication_config and
// migration_config.
func renderCIR(r *clusterRecord, out *memorystorepb.Instance) {
	v := r.Valkey
	if cfg := v.CIR; cfg != nil && cfg.Role != "" {
		c := &memorystorepb.CrossInstanceReplicationConfig{
			InstanceRole: memorystorepb.CrossInstanceReplicationConfig_InstanceRole(memorystorepb.CrossInstanceReplicationConfig_InstanceRole_value[cfg.Role]),
			UpdateTime:   timestamppb.New(cfg.Updated),
			Membership:   &memorystorepb.CrossInstanceReplicationConfig_Membership{},
		}
		var secs []*memorystorepb.CrossInstanceReplicationConfig_RemoteInstance
		for _, s := range cfg.Secondaries {
			secs = append(secs, renderRemote(s))
		}
		c.Membership.SecondaryInstances = secs
		if cfg.Role == memorystorepb.CrossInstanceReplicationConfig_PRIMARY.String() {
			c.SecondaryInstances = secs
			c.Membership.PrimaryInstance = renderRemote(remoteInstance{r.Name, r.UID})
		} else if cfg.Primary != nil {
			c.PrimaryInstance = renderRemote(*cfg.Primary)
			c.Membership.PrimaryInstance = renderRemote(*cfg.Primary)
		}
		out.CrossInstanceReplicationConfig = c
	}
	if m := v.Migration; m != nil {
		st := memorystorepb.MigrationConfig_STATE_UNSPECIFIED
		if m.State != "" {
			st = memorystorepb.MigrationConfig_State(memorystorepb.MigrationConfig_State_value[m.State])
		}
		out.MigrationConfig = &memorystorepb.MigrationConfig{State: st, ForceFinishMigration: m.Force,
			Source: &memorystorepb.MigrationConfig_SelfManagedSource{SelfManagedSource: &memorystorepb.SelfManagedSource{
				IpAddress: m.IP, Port: m.Port, NetworkAttachment: m.NetworkAttachment}}}
		if m.migrating() {
			out.State = memorystorepb.Instance_MIGRATING
		}
	}
}

// cirPrimary is the primary instance a create asks to be a secondary of,
// "" for none.
func cirPrimary(in *memorystorepb.Instance, mode memorystorepb.Instance_Mode) (string, error) {
	cfg := in.GetCrossInstanceReplicationConfig()
	switch cfg.GetInstanceRole() {
	case memorystorepb.CrossInstanceReplicationConfig_INSTANCE_ROLE_UNSPECIFIED, memorystorepb.CrossInstanceReplicationConfig_NONE:
		return "", nil
	case memorystorepb.CrossInstanceReplicationConfig_PRIMARY:
		return "", apierror.InvalidArgument("cross_instance_replication_config.instance_role PRIMARY is not set at create: an instance becomes a primary when a secondary is created with it as primary_instance")
	case memorystorepb.CrossInstanceReplicationConfig_SECONDARY:
	default:
		return "", apierror.InvalidArgument("cross_instance_replication_config.instance_role %s is not an instance role", cfg.GetInstanceRole())
	}
	p := cfg.GetPrimaryInstance().GetInstance()
	if instanceRE.FindStringSubmatch(p) == nil {
		return "", apierror.InvalidArgument("cross_instance_replication_config.primary_instance.instance must be projects/{project}/locations/{location}/instances/{instance}, not %q", p)
	}
	return p, nil
}

// checkPrimary checks that p can be r's primary. Call with mu held.
func (c *clusters) checkPrimary(r *clusterRecord, name string) error {
	p := c.byName[name]
	if p == nil {
		return apierror.NotFound("primary instance %s was not found", name)
	}
	switch {
	case p.standalone() != r.standalone():
		return apierror.InvalidArgument("a secondary's mode must be its primary's: primary instance %s is %s", name, p.Valkey.Mode)
	case p.state != clusterpb.Cluster_ACTIVE:
		return apierror.FailedPrecondition("primary instance %s is %s, not ACTIVE", name, p.state)
	case c.busy[name] != "":
		// A switchover or detach of its replication, or its automatic
		// failover, is re-pointing its nodes (checkIdle).
		return apierror.FailedPrecondition("primary instance %s has an operation in progress", name)
	case p.cirRole() == memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String():
		return apierror.FailedPrecondition("instance %s is itself a secondary: a secondary's primary_instance must be a primary", name)
	case (p.TransitCA != "") != (r.TransitCA != ""):
		return apierror.InvalidArgument("a secondary's transit_encryption_mode must be its primary's: primary instance %s has %s", name, transitMode(p))
	case p.Valkey.AuthMode != r.Valkey.AuthMode:
		return apierror.InvalidArgument("a secondary's authorization_mode must be its primary's, %s", p.Valkey.AuthMode)
	case p.Valkey.Migration.migrating():
		return apierror.FailedPrecondition("primary instance %s is migrating", name)
	}
	if !r.standalone() {
		// In CLUSTER mode the shard count and engine version are the
		// primary's, as Google's guide says a secondary's are copied from
		// it, and the shards are fed by replication links
		// (crossclusterlink.go).
		r.ShardCount, r.Valkey.EngineVersion = p.ShardCount, p.Valkey.EngineVersion
		r.Nodes, r.NextNode = nil, 0
		for sh := 0; sh < int(r.ShardCount); sh++ {
			for k := 0; k <= int(r.ReplicaCount); k++ {
				r.Nodes = append(r.Nodes, &clusterNode{Server: clusterServerName(r.Name, r.NextNode), Shard: sh, Primary: k == 0})
				r.NextNode++
			}
		}
		r.setLinkPassword(newUID() + newUID())
	} else if r.TransitCA != "" {
		if _, ok := c.rt.(Shell); !ok {
			return apierror.Unimplemented("cross-instance replication with in-transit encryption is not supported by this instance's servers")
		}
	}
	r.setCIR(&cirConfig{Role: memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String(),
		Primary: &remoteInstance{p.Name, p.UID}, Updated: c.now(), PeerCAs: trustOf(append(c.membersOf(p), r))})
	return nil
}

func transitMode(r *clusterRecord) memorystorepb.Instance_TransitEncryptionMode {
	if r.TransitCA != "" {
		return memorystorepb.Instance_SERVER_AUTHENTICATION
	}
	return memorystorepb.Instance_TRANSIT_ENCRYPTION_DISABLED
}

// membersOf is p, a primary, and its secondaries. Call with mu held.
func (c *clusters) membersOf(p *clusterRecord) []*clusterRecord {
	return append([]*clusterRecord{p}, c.secondariesOf(p.Name)...)
}

// trustOf is the CAs of every member of rs with in-transit encryption, one
// PEM bundle: what each member's nodes trust, so a node replicates over TLS
// from whichever member is the primary, before and after a switchover.
func trustOf(rs []*clusterRecord) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, x := range rs {
		if x.TransitCA != "" && !seen[x.TransitCA] {
			seen[x.TransitCA] = true
			b.WriteString(x.TransitCA)
		}
	}
	return b.String()
}

// peerCAs is what r's nodes trust besides r's own CA: the CAs of its
// cross-instance replication's members.
func (r *clusterRecord) peerCAs() string {
	if r.cir() == nil {
		return ""
	}
	return r.cir().PeerCAs
}

// trustFile is where a node's CA bundle with its peers' CAs is written.
const trustFile = "/tmp/tls/trust.crt"

// shareTrust makes every node of rs trust bundle, every member's CA, on
// its running server (CONFIG SET tls-ca-cert-file); a node started later
// is given it by spec. A no-op without in-transit encryption.
func (c *clusters) shareTrust(ctx context.Context, rs []*clusterRecord, bundle string) error {
	if bundle == "" {
		return nil
	}
	sh, ok := c.rt.(Shell)
	if !ok {
		return fmt.Errorf("the servers cannot be given their peers' CAs")
	}
	for _, r := range rs {
		if r.TransitCA == "" {
			continue
		}
		for _, n := range r.Nodes {
			// A node whose pod is starting again (the failed primary
			// of an automatic failover, #3165) is written to once it
			// serves: its tunnel closes connections until then.
			if err := c.serving(ctx, r, n); err != nil {
				return err
			}
			if out, err := sh.Exec(ctx, n.Server, nil, "sh", "-c", `printf '%s' "$1" > `+trustFile, "sh", bundle); err != nil {
				return fmt.Errorf("write node %s's CAs: %v: %s", n.Server, err, out)
			}
			if err := c.do(ctx, r, n, "CONFIG", "SET", "tls-ca-cert-file", trustFile); err != nil {
				return err
			}
		}
	}
	return nil
}

// nodeBackWait bounds how long a switchover or detach waits for a node of
// its members that does not answer to serve again: Google's Memorystore
// for Valkey HA page says "Node repair can take time on the order of
// minutes for the service to replace the failed node"
// (https://docs.cloud.google.com/memorystore/docs/valkey/ha-and-replicas,
// re-read 2026-12-18), and a node's pod started again by its Deployment
// is given memorystoreReadyTimeout's three minutes to roll out.
var nodeBackWait = 3 * time.Minute

// serving waits, up to nodeBackWait, until node n of r answers a PING: a
// reply of the server, even an error one (LOADING, NOAUTH), is an answer;
// a connection that fails (EOF, refused, a TLS handshake cut short) is
// not. A node's tunnel closes each connection while its pod starts
// again (netfwd's ResetWhileDown, which the health checks need), so a
// command sent to the failed primary of an automatic failover before its
// new pod serves ends EOF (#3165: a switchover's CONFIG SET
// tls-ca-cert-file a second after the failover). On GCP an update made
// after a failover succeeds once the instance is back. The wait is
// logged when it begins and when it ends.
func (c *clusters) serving(ctx context.Context, r *clusterRecord, n *clusterNode) error {
	ping := func() error { return c.ping(ctx, r, n) }
	err := ping()
	if err == nil {
		return nil
	}
	start := time.Now()
	log.Printf("memorystore: %s: node %s does not answer (%v); waiting up to %v for it to serve again", r.Name, n.Server, err, nodeBackWait)
	wctx, cancel := context.WithTimeout(ctx, nodeBackWait)
	defer cancel()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-wctx.Done():
			log.Printf("memorystore: %s: node %s still does not answer after %v: %v", r.Name, n.Server, time.Since(start).Round(time.Millisecond), err)
			if ctx.Err() != nil {
				return fmt.Errorf("waiting for node %s to serve again: %w (last: %v)", n.Server, ctx.Err(), err)
			}
			return fmt.Errorf("node %s did not serve again within %v: %w", n.Server, nodeBackWait, err)
		case <-t.C:
		}
		if err = ping(); err == nil {
			log.Printf("memorystore: %s: node %s answers again after %v", r.Name, n.Server, time.Since(start).Round(time.Millisecond))
			return nil
		}
	}
}

// ping is whether node n of r answers a PING: nil for any reply of the
// server, an error one (LOADING, NOAUTH) too, else the failed
// connection's error.
func (c *clusters) ping(ctx context.Context, r *clusterRecord, n *clusterNode) error {
	if n.addr == "" {
		return fmt.Errorf("node %s is not running", n.Server)
	}
	cl := c.dial(n.addr, r.password(), r.TransitCA)
	defer cl.Close()
	_, err := cl.Do(ctx, "PING")
	var reply redis.Error
	if errors.As(err, &reply) {
		return nil
	}
	return err
}

// primaryServing is serving for r's primary node, when it has one running.
func (c *clusters) primaryServing(ctx context.Context, r *clusterRecord) error {
	n := r.firstPrimary()
	if n == nil || n.addr == "" {
		return nil
	}
	return c.serving(ctx, r, n)
}

// setMembership makes p the primary of secs, and saves them all. Call with
// mu held.
func (c *clusters) setMembership(p *clusterRecord, secs []*clusterRecord) {
	now := c.now()
	var rs []remoteInstance
	for _, s := range secs {
		rs = append(rs, remoteInstance{s.Name, s.UID})
	}
	trust := trustOf(append([]*clusterRecord{p}, secs...))
	if len(secs) == 0 {
		p.setCIR(nil)
	} else {
		p.setCIR(&cirConfig{Role: memorystorepb.CrossInstanceReplicationConfig_PRIMARY.String(), Secondaries: rs, Updated: now, PeerCAs: trust})
	}
	_ = c.save(p)
	for _, s := range secs {
		// A former primary still to rejoin p (#3167) stays marked.
		rejoin := s.rejoinPending() && s.cir().Primary.Name == p.Name
		s.setCIR(&cirConfig{Role: memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String(),
			Primary: &remoteInstance{p.Name, p.UID}, Secondaries: rs, Updated: now, PeerCAs: trust, Rejoin: rejoin})
		_ = c.save(s)
	}
}

// secondariesOf are p's secondaries. Call with mu held.
func (c *clusters) secondariesOf(p string) []*clusterRecord {
	var out []*clusterRecord
	for _, r := range c.byName {
		if r.cir() != nil && r.cir().Primary != nil && r.cir().Primary.Name == p &&
			r.cirRole() == memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String() {
			out = append(out, r)
		}
	}
	sortRecords(out)
	return out
}

func sortRecords(rs []*clusterRecord) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rs[j].Name < rs[j-1].Name; j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
}

// linkTo makes r's primary node a replica of host:port, which takes
// password, and waits until it is linked.
func (c *clusters) linkTo(ctx context.Context, r *clusterRecord, host string, port int, password string) error {
	n := r.firstPrimary()
	if n == nil || n.addr == "" {
		return fmt.Errorf("instance %s has no running primary", r.Name)
	}
	if err := c.do(ctx, r, n, "CONFIG", "SET", "masterauth", password); err != nil {
		return err
	}
	if err := c.do(ctx, r, n, "REPLICAOF", host, port); err != nil {
		return err
	}
	return c.until(ctx, "the replication link to "+net.JoinHostPort(host, strconv.Itoa(port)), func() bool {
		cl := c.dial(n.addr, r.password(), r.TransitCA)
		defer cl.Close()
		info, err := cl.Do(ctx, "INFO", "replication")
		return err == nil && clusterInfoField(fmt.Sprint(info), "master_link_status") == "up"
	})
}

// sourceOpen checks a migration's source takes the instance's
// connections without credentials: self_managed_source carries none
// (googleapis' memorystore/v1 and the Go client through v1.9.0, re-read
// 2026-12-01), and Google's guide says "If you enabled authentication and
// Transport Layer Security (TLS) on the source nodes, then deactivate
// them" (https://docs.cloud.google.com/memorystore/docs/valkey/migrate-workloads).
// A source that asks for AUTH fails the migration, which is rolled back.
// The refusal's wording is UNVERIFIED (re-read 2026-12-01): Google quotes
// none.
func (c *clusters) sourceOpen(ctx context.Context, addr string) error {
	cl := c.dial(addr, "", "")
	defer cl.Close()
	_, err := cl.Do(ctx, "PING")
	if err != nil && (strings.Contains(err.Error(), "NOAUTH") || strings.Contains(strings.ToLower(err.Error()), "authentication required")) {
		return apierror.FailedPrecondition("the source at %s requires AUTH: turn authentication off on the source nodes before migrating, "+
			"as Memorystore's migration guide asks (self_managed_source has no credentials)", addr)
	}
	return nil
}

// migrationTLS turns tls-replication on r's primary node off while it
// replicates a migration's source, which serves plain TCP, and on again
// after; an instance without in-transit encryption is left as it is. Only
// the node's own link to its primary changes: its replicas still reach it
// over TLS.
func (c *clusters) migrationTLS(ctx context.Context, r *clusterRecord, on bool) error {
	n := r.firstPrimary()
	if r.TransitCA == "" || n == nil || n.addr == "" {
		return nil
	}
	v := "no"
	if on {
		v = "yes"
	}
	return c.do(ctx, r, n, "CONFIG", "SET", "tls-replication", v)
}

// unlink makes r's primary node a primary again.
func (c *clusters) unlink(ctx context.Context, r *clusterRecord) error {
	n := r.firstPrimary()
	if n == nil || n.addr == "" {
		return nil
	}
	if err := c.do(ctx, r, n, "REPLICAOF", "NO", "ONE"); err != nil {
		return err
	}
	return c.do(ctx, r, n, "CONFIG", "SET", "masterauth", r.password())
}

// linkSecondary links instance name, when it is a secondary, to its
// primary, and records the membership.
func (c *clusters) linkSecondary(ctx context.Context, name string) error {
	c.mu.Lock()
	r := c.byName[name]
	if r == nil || r.cirRole() != memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String() || r.cir().Primary == nil {
		c.mu.Unlock()
		return nil
	}
	p := c.byName[r.cir().Primary.Name]
	if p == nil {
		c.mu.Unlock()
		return fmt.Errorf("primary instance %s was not found", r.cir().Primary.Name)
	}
	src := c.sourceOf(p)
	snap := *r
	snap.Nodes = append([]*clusterNode(nil), r.Nodes...)
	pname := p.Name
	pnodes, ppass, pca := append([]*clusterNode(nil), p.Nodes...), p.password(), p.TransitCA
	c.mu.Unlock()
	if !snap.standalone() {
		// CLUSTER mode: replication links feed the shards
		// (crossclusterlink.go), of the same slots as the primary's.
		if err := c.alignSecondary(ctx, &snap, pnodes, ppass, pca); err != nil {
			return fmt.Errorf("place the secondary's slots as its primary's: %w", err)
		}
		if err := c.setWrites(ctx, &snap, snap.Nodes, true); err != nil {
			return fmt.Errorf("refuse the secondary's writes: %w", err)
		}
		if err := c.crossClusterLink(ctx, name, pname); err != nil {
			return fmt.Errorf("replicate primary instance %s: %w", pname, err)
		}
		c.mu.Lock()
		if live := c.byName[pname]; live != nil {
			c.setMembership(live, c.secondariesOf(pname))
		}
		c.mu.Unlock()
		return nil
	}
	if src.host == "" {
		return fmt.Errorf("primary instance %s has no running primary", p.Name)
	}
	if err := c.publish(ctx, src); err != nil {
		return fmt.Errorf("publish primary instance %s's roles: %w", p.Name, err)
	}
	if err := c.linkTo(ctx, &snap, src.host, src.port, src.password); err != nil {
		return fmt.Errorf("replicate primary instance %s: %w", p.Name, err)
	}
	c.mu.Lock()
	if live := c.byName[p.Name]; live != nil {
		c.setMembership(live, c.secondariesOf(p.Name))
	}
	c.mu.Unlock()
	return nil
}

// cirSource is where a secondary of cross-instance replication reaches
// its primary instance's primary in the cluster.
type cirSource struct {
	host     string
	port     int
	password string
	// base and roles, with a RoleRouter, are the primary instance's role
	// Services and its nodes' roles, published before a secondary links.
	base  string
	roles map[string]string
}

// sourceOf is where a secondary replicates p (#1614): with a RoleRouter
// and a replica, p's primary Service (base+"-primary"), which selects
// whichever node is p's primary (a failover of p then re-points the
// secondary at the promoted node's own Service, followersOf); with a RoleRouter
// alone, the primary node's own Service, which follows its pod; else its
// pod's IP. The nodes' certificates cover each of these Services' names.
// Call with mu held.
func (c *clusters) sourceOf(p *clusterRecord) cirSource {
	pp := p.firstPrimary()
	if pp == nil || pp.podIP == "" {
		return cirSource{}
	}
	src := cirSource{host: pp.podIP, port: pp.port, password: p.password()}
	rr, ok := c.rt.(RoleRouter)
	switch {
	case !ok:
	case len(p.Nodes) > 1:
		src.base, src.roles = ValkeyServerBase(p.Name), rolesOf(p)
		src.host, src.port = rr.NodeHost(src.base+"-primary"), rolePort(p)
	default:
		src.host = rr.NodeHost(pp.Server)
	}
	return src
}

// publish labels the source's roles and applies its role Services, so the
// primary Service selects the primary before a secondary links to it; the
// health check keeps them (tendRoles).
func (c *clusters) publish(ctx context.Context, src cirSource) error {
	rr, ok := c.rt.(RoleRouter)
	if !ok || src.roles == nil {
		return nil
	}
	return rr.Roles(ctx, src.base, src.roles, src.port)
}

// checkIdle refuses an operation on the members of a cross-instance
// replication, rs, while any of them is not ACTIVE or has an operation in
// progress (an automatic failover among them, autofailover.go): as
// Google's memorystore.v1 API does for an instance with an operation
// running ("Backup call will be rejected if there is an ongoing backup or
// update operation", BackupInstance), FAILED_PRECONDITION, to be tried
// again once it is done. A switchover does not wait for a failover: its
// nodes, and so its links, change under it (#1642). Call with mu held.
func (c *clusters) checkIdle(rs []*clusterRecord) error {
	for _, x := range rs {
		if _, pending := c.busy[x.Name]; pending {
			return apierror.FailedPrecondition("instance %s has an operation in progress", x.Name)
		}
		if x.state != clusterpb.Cluster_ACTIVE {
			return apierror.FailedPrecondition("instance %s is %s, not ACTIVE", x.Name, x.state)
		}
	}
	return nil
}

// markBusy marks each of rs busy with op, for the whole of a switchover
// or detach that touches them all (#1642): the health check
// (valkeyfailover.go) watches none of them while their nodes are
// re-pointed, so it does not fail over a former primary whose primary
// node is being made a replica of the new one, nor re-point a secondary
// at it. It returns the names it marked, for clearBusy. Call with mu held.
func (c *clusters) markBusy(rs []*clusterRecord, op string) []string {
	var names []string
	for _, x := range rs {
		if _, ok := c.busy[x.Name]; !ok {
			c.busy[x.Name] = op
			names = append(names, x.Name)
		}
	}
	return names
}

// clearBusy clears the marks markBusy made for op, on every way out of the
// operation. Call with mu held.
func (c *clusters) clearBusy(names []string, op string) {
	for _, n := range names {
		if c.busy[n] == op {
			delete(c.busy, n)
		}
	}
}

// unfence lets r's primary endpoint carry connections again when r is no
// longer watched (it became a secondary of a switchover, or the health
// check finds it unwatched and idle, checkStandalone): no health check of
// it would lift a fence a check put up while it was watched, and its
// primary endpoint would close every connection for good (#1652). Call
// with mu held.
func (c *clusters) unfence(r *clusterRecord) {
	if e := c.eps[r.Name]; e != nil && e.fenced && !c.watched(r) {
		log.Printf("memorystore: %s: no longer watched (a secondary, a migration's target or a single node); its primary endpoint carries connections", r.Name)
		e.fenced = false
		c.openEndpoints(r)
	}
}

// updateCIR is an UpdateInstance of cross_instance_replication_config:
// a switchover or a detach (updateReplication).
func (s *MemorystoreServer) updateCIR(c *clusters, r *clusterRecord, want *memorystorepb.CrossInstanceReplicationConfig) (*longrunningpb.Operation, error) {
	role := want.GetInstanceRole()
	if role == memorystorepb.CrossInstanceReplicationConfig_INSTANCE_ROLE_UNSPECIFIED {
		return nil, apierror.InvalidArgument("cross_instance_replication_config.instance_role is required")
	}
	var asked []string
	for _, x := range want.GetSecondaryInstances() {
		asked = append(asked, x.GetInstance())
	}
	return c.updateReplication(s.api, r, role.String(), asked)
}

// cirWords are the API's words for cross-instance (Memorystore for Valkey)
// or cross-cluster (Redis Cluster, crossclusterapi.go) replication.
type cirWords struct{ kind, role, secondaries, primary, replication string }

func (c *clusters) words() cirWords {
	if c.valkey {
		return cirWords{"instance", "instance_role", "secondary_instances", "primary_instance", "cross-instance replication"}
	}
	return cirWords{"cluster", "cluster_role", "secondary_clusters", "primary_cluster", "cross-cluster replication"}
}

// updateReplication is an update of a member's replication config to
// role (NONE, PRIMARY or SECONDARY) with asked as its secondaries: a
// switchover (a secondary updated to PRIMARY with every other member as
// its secondaries) or a detach (a secondary updated to NONE; a primary
// updated to NONE, or to fewer secondaries). Every member it touches is
// busy until it is done. Call with mu held; r is ACTIVE and idle.
func (c *clusters) updateReplication(api *Server, r *clusterRecord, role string, asked0 []string) (*longrunningpb.Operation, error) {
	w := c.words()
	const (
		none      = "NONE"
		primaryR  = "PRIMARY"
		secondary = "SECONDARY"
	)
	if role != none && role != primaryR && role != secondary {
		return nil, apierror.InvalidArgument("%s %s is not a role", w.role, role)
	}
	cur := r.cirRole()
	type step struct {
		unlink []*clusterRecord
		link   []*clusterRecord // to the new primary
	}
	var st step
	var primary *clusterRecord
	var members []*clusterRecord
	// former is a switchover's former primary instance, which it may find
	// unavailable (#3167).
	var former *clusterRecord
	asked := map[string]bool{}
	for _, x := range asked0 {
		asked[x] = true
	}
	switch {
	case cur == role && role == none:
		op := c.newOperation(r.Name, "update")
		c.finish(op, c.output(r), nil)
		return api.operation(op)
	case cur == none:
		return nil, apierror.InvalidArgument("%s %s is not in %s: a secondary is created with %s SECONDARY and its %s", w.kind, r.Name, w.replication, w.role, w.primary)
	case cur == secondary && role == none:
		// Detach this secondary.
		st.unlink = []*clusterRecord{r}
		primary = c.byName[r.cir().Primary.Name]
		for _, x := range c.secondariesOf(r.cir().Primary.Name) {
			if x != r {
				members = append(members, x)
			}
		}
	case cur == secondary && role == primaryR:
		// Switchover: every other member becomes this one's secondary.
		old := c.byName[r.cir().Primary.Name]
		if old == nil {
			return nil, apierror.FailedPrecondition("primary %s %s was not found", w.kind, r.cir().Primary.Name)
		}
		others := []*clusterRecord{old}
		for _, x := range c.secondariesOf(old.Name) {
			if x != r {
				others = append(others, x)
			}
		}
		if len(asked) != len(others) {
			return nil, apierror.InvalidArgument("a switchover's %s must be every other member of the replication: the former primary %s and the other secondaries", w.secondaries, old.Name)
		}
		for _, x := range others {
			if !asked[x.Name] {
				return nil, apierror.InvalidArgument("a switchover's %s must include %s", w.secondaries, x.Name)
			}
		}
		st.unlink, st.link, primary, members, former = []*clusterRecord{r}, others, r, others, old
	case cur == primaryR && role == none:
		st.unlink, primary = c.secondariesOf(r.Name), r
	case cur == primaryR && role == primaryR:
		primary = r
		for _, x := range c.secondariesOf(r.Name) {
			if asked[x.Name] {
				members = append(members, x)
				delete(asked, x.Name)
			} else {
				st.unlink = append(st.unlink, x)
			}
		}
		for n := range asked {
			return nil, apierror.InvalidArgument("%s %s is not a secondary of %s: a secondary is added by creating it with %s SECONDARY", w.kind, n, r.Name, w.role)
		}
	default:
		return nil, apierror.InvalidArgument("%s %s, a %s, cannot become %s: a primary is made by a switchover of one of its secondaries", w.kind, r.Name, cur, role)
	}
	if primary == nil {
		return nil, apierror.FailedPrecondition("the primary of %s %s was not found", w.kind, r.Name)
	}
	all := append(append([]*clusterRecord{primary}, st.unlink...), members...)
	if err := c.checkIdle(all); err != nil {
		return nil, err
	}
	op := c.newOperation(r.Name, "update")
	marked := c.markBusy(all, op)
	r.state = clusterpb.Cluster_UPDATING
	if !r.standalone() {
		// Before the snapshots: a Redis cluster keeps it on its record,
		// not in a Valkey part the snapshots share.
		for _, x := range st.link {
			if x.linkPassword() == "" {
				x.setLinkPassword(newUID() + newUID())
				_ = c.save(x)
			}
		}
	}
	snaps := map[*clusterRecord]*clusterRecord{}
	for _, x := range all {
		sn := *x
		sn.Nodes = append([]*clusterNode(nil), x.Nodes...)
		snaps[x] = &sn
	}
	src := c.sourceOf(primary)
	trust := trustOf(append([]*clusterRecord{primary}, members...))
	return api.launch(op, func() {
		ctx, cancel := context.WithTimeout(c.bg, clusterWait)
		defer cancel()
		if !r.standalone() {
			err := c.relinkClusters(ctx, snaps, st.unlink, st.link, primary)
			c.mu.Lock()
			c.clearBusy(marked, op)
			r.state = clusterpb.Cluster_ACTIVE
			if err == nil {
				for _, x := range st.unlink {
					if x != primary {
						x.setCIR(nil)
						_ = c.save(x)
					}
				}
				c.setMembership(primary, members)
			}
			out := c.output(r)
			c.mu.Unlock()
			c.finish(op, out, err)
			return
		}
		// A switchover goes ahead while the former primary instance is
		// unavailable (#3167): its nodes are skipped, not waited for, and
		// it rejoins as a secondary once it serves (switchoverdown.go).
		// Every other member's nodes are waited for as before (#3165).
		skip := map[*clusterRecord]bool{}
		var held []*clusterRecord
		if h := c.heldFormer(ctx, former, snaps); h != nil {
			skip[h], held = true, append(held, h)
		}
		for _, x := range append(append([]*clusterRecord(nil), st.unlink...), st.link...) {
			// A former primary still to rejoin, while it is unavailable:
			// never linked, it has nothing to undo when it is detached,
			// and a later switchover leaves it to rejoin the new primary.
			if !x.rejoinPending() || skip[x] {
				continue
			}
			if why := c.unavailable(ctx, snaps[x]); why != "" {
				log.Printf("memorystore: %s: %s, a former primary still to rejoin, is unavailable (%s): its nodes are not written to", r.Name, x.Name, why)
				skip[x] = true
				if x != r && !contains(st.unlink, x) {
					held = append(held, x)
				}
			}
		}
		var trusting []*clusterRecord
		for _, x := range append([]*clusterRecord{primary}, st.link...) {
			if !skip[x] {
				trusting = append(trusting, snaps[x])
			}
		}
		// Over TLS, the members that will replicate the new primary trust
		// its CA first.
		err := c.shareTrust(ctx, trusting, trust)
		if err == nil && len(st.link) > 0 {
			// A former secondary, never watched, has no role Services yet.
			err = c.publish(ctx, src)
		}
		for _, x := range st.unlink {
			if skip[x] {
				continue
			}
			if err == nil {
				err = c.primaryServing(ctx, snaps[x])
			}
			if err != nil {
				break
			}
			err = c.unlink(ctx, snaps[x])
		}
		for _, x := range st.link {
			if skip[x] {
				continue
			}
			if err == nil {
				err = c.primaryServing(ctx, snaps[x])
			}
			if err != nil {
				break
			}
			err = c.linkTo(ctx, snaps[x], src.host, src.port, src.password)
		}
		c.mu.Lock()
		c.clearBusy(marked, op)
		r.state = clusterpb.Cluster_ACTIVE
		if err == nil {
			for _, x := range st.unlink {
				if x != primary {
					x.setCIR(nil)
					_ = c.save(x)
				}
			}
			c.setMembership(primary, members)
			for _, h := range held {
				// GCP: "When the outage is resolved, the unavailable
				// primary instance becomes a secondary instance"
				// (about-cross-region-replication).
				h.cir().Rejoin = true
				_ = c.save(h)
				c.openEndpoints(h)
				log.Printf("memorystore: %s: switchover done without the unavailable former primary %s; it becomes a secondary of %s once it serves again", r.Name, h.Name, primary.Name)
			}
			for _, x := range members {
				c.unfence(x)
			}
		}
		out := c.output(r)
		c.mu.Unlock()
		c.finish(op, out, err)
	})
}

// sourceAddr is where the nodes reach a migration's source at ip:port: a
// server of this CloudBurrow instance at its own address inside the
// cluster, any other as it is.
func (s *Server) sourceAddr(ip string, port int) (string, int) {
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	for _, c := range []*clusters{s.clusters, s.valkey} {
		if c == nil {
			continue
		}
		c.mu.Lock()
		if p := c.discoveryNode(addr); p != nil && p.podIP != "" {
			// A cluster's discovery endpoint (clusterdiscovery.go): a
			// node that serves.
			h, pt := c.nodeHost(p), p.port
			c.mu.Unlock()
			return h, pt
		}
		for _, r := range c.byName {
			if r.primaryAddr == addr {
				// A CLUSTER_DISABLED instance's primary endpoint
				// (valkeyfailover.go): its primary now.
				if p := r.firstPrimary(); p != nil && p.podIP != "" {
					h, pt := c.nodeHost(p), p.port
					c.mu.Unlock()
					return h, pt
				}
			}
			for _, n := range r.Nodes {
				if n.addr == addr && n.podIP != "" {
					h, p := n.podIP, n.port
					c.mu.Unlock()
					return h, p
				}
			}
		}
		c.mu.Unlock()
	}
	if s.created != nil {
		if rs, ok := s.created.prov.(ReplicaSet); ok {
			s.created.mu.Lock()
			defer s.created.mu.Unlock()
			for _, r := range s.created.byID {
				if r.addr == addr && r.TransitCA == "" {
					return rs.ClusterAddr(r.Server)
				}
			}
		}
	}
	return ip, port
}

var networkAttachmentRE = regexp.MustCompile(`^projects/[^/]+/regions/[^/]+/networkAttachments/[^/]+$`)

// StartMigration begins a migration from a self-managed server into a
// CLUSTER_DISABLED instance: its primary replicates the source.
func (s *MemorystoreServer) StartMigration(ctx context.Context, req *memorystorepb.StartMigrationRequest) (*longrunningpb.Operation, error) {
	src := req.GetSelfManagedSource()
	if src == nil {
		return nil, apierror.InvalidArgument("self_managed_source is required")
	}
	if net.ParseIP(src.GetIpAddress()) == nil {
		return nil, apierror.InvalidArgument("self_managed_source.ip_address %q is not an IP address", src.GetIpAddress())
	}
	if src.GetPort() < 1 || src.GetPort() > 65535 {
		return nil, apierror.InvalidArgument("self_managed_source.port must be between 1 and 65535, not %d", src.GetPort())
	}
	if !networkAttachmentRE.MatchString(src.GetNetworkAttachment()) {
		return nil, apierror.InvalidArgument("self_managed_source.network_attachment must be projects/{project}/regions/{region}/networkAttachments/{network_attachment}, not %q", src.GetNetworkAttachment())
	}
	// "It must be in the same project as the Memorystore instance" and "in
	// the same region" (SelfManagedSource.network_attachment). The
	// refusal's wording is UNVERIFIED (re-read 2026-12-01).
	if im := instanceRE.FindStringSubmatch(req.GetName()); im != nil {
		parts := strings.Split(src.GetNetworkAttachment(), "/")
		if parts[1] != im[1] || parts[3] != im[2] {
			return nil, apierror.InvalidArgument("self_managed_source.network_attachment %s must be in the instance's project and region, projects/%s/regions/%s",
				src.GetNetworkAttachment(), im[1], im[2])
		}
	}
	if _, err := s.instances(); err != nil {
		return nil, err
	}
	host, port := s.api.sourceAddr(src.GetIpAddress(), int(src.GetPort()))
	c, r, err := s.find(req.GetName())
	if err != nil {
		return nil, err
	}
	defer c.mu.Unlock()
	switch {
	case r.Valkey.Migration.migrating():
		return nil, apierror.FailedPrecondition("instance %s is already migrating", r.Name)
	case r.cirRole() != memorystorepb.CrossInstanceReplicationConfig_NONE.String():
		return nil, apierror.FailedPrecondition("instance %s is in cross-instance replication: detach it first", r.Name)
	}
	if _, pending := c.busy[r.Name]; pending || r.state != clusterpb.Cluster_ACTIVE {
		return nil, apierror.FailedPrecondition("instance %s is %s or has an operation in progress", r.Name, r.state)
	}
	vf := *r.Valkey
	vf.Migration = &migration{IP: src.GetIpAddress(), Port: src.GetPort(), NetworkAttachment: src.GetNetworkAttachment(), host: host, port: port}
	r.Valkey = &vf
	_ = c.save(r)
	op := c.newOperation(r.Name, "startMigration")
	c.busy[r.Name] = op
	snap := *r
	snap.Nodes = append([]*clusterNode(nil), r.Nodes...)
	return s.api.launch(op, func() {
		ctx, cancel := context.WithTimeout(c.bg, clusterWait)
		defer cancel()
		err := c.sourceOpen(ctx, net.JoinHostPort(vf.Migration.IP, strconv.Itoa(int(vf.Migration.Port))))
		switch {
		case err != nil:
		case snap.standalone():
			// The source speaks plain TCP, as Google's guide has in-transit
			// encryption off on it; an instance with in-transit encryption
			// (#1524) replicates it so, its own replicas still over TLS.
			if err = c.migrationTLS(ctx, &snap, false); err == nil {
				err = c.linkTo(ctx, &snap, host, port, "")
			}
		default:
			// CLUSTER mode: each source shard feeds the instance's
			// shard of the same slots (crossclustermigration.go).
			// The source is read at the address its clients use.
			err = c.migrateCluster(ctx, &snap, vf.Migration.IP, int(vf.Migration.Port))
		}
		c.mu.Lock()
		delete(c.busy, snap.Name)
		if err != nil {
			vf.Migration.State = memorystorepb.MigrationConfig_ROLLED_BACK.String()
			if snap.standalone() {
				_ = c.unlink(ctx, &snap)
				_ = c.migrationTLS(ctx, &snap, true)
			} else {
				c.mu.Unlock()
				c.crossClusterUnlink(snap.Name)
				_ = c.setWrites(ctx, &snap, snap.Nodes, false)
				c.mu.Lock()
			}
			err = fmt.Errorf("replicate the source %s: %w", net.JoinHostPort(vf.Migration.IP, strconv.Itoa(int(vf.Migration.Port))), err)
		} else {
			vf.Migration.State = memorystorepb.MigrationConfig_REPLICATION_ESTABLISHED.String()
		}
		_ = c.save(r)
		out := c.renderValkey(r)
		c.mu.Unlock()
		c.finish(op, out, err)
	})
}

// FinishMigration stops replicating the source once the instance has
// caught up with it (unless force), and the instance is its own.
func (s *MemorystoreServer) FinishMigration(ctx context.Context, req *memorystorepb.FinishMigrationRequest) (*longrunningpb.Operation, error) {
	c, r, err := s.find(req.GetName())
	if err != nil {
		return nil, err
	}
	defer c.mu.Unlock()
	m := r.Valkey.Migration
	if m == nil || m.State != memorystorepb.MigrationConfig_REPLICATION_ESTABLISHED.String() {
		return nil, apierror.FailedPrecondition("instance %s has no migration whose replication is established", r.Name)
	}
	if _, pending := c.busy[r.Name]; pending {
		return nil, apierror.FailedPrecondition("instance %s has an operation in progress", r.Name)
	}
	m.Force = req.GetForce()
	op := c.newOperation(r.Name, "finishMigration")
	c.busy[r.Name] = op
	snap := *r
	snap.Nodes = append([]*clusterNode(nil), r.Nodes...)
	force := req.GetForce()
	return s.api.launch(op, func() {
		ctx, cancel := context.WithTimeout(c.bg, clusterWait)
		defer cancel()
		var err error
		switch {
		case !snap.standalone():
			// CLUSTER mode: each shard's link (crossclustermigration.go).
			if !force {
				err = c.linkCaughtUp(ctx, snap.Name)
			}
			if err == nil {
				c.crossClusterUnlink(snap.Name)
				open := snap
				open.dropCIR()
				err = c.setWrites(ctx, &open, open.Nodes, false)
			}
		case !force:
			err = c.caughtUp(ctx, &snap, net.JoinHostPort(m.IP, strconv.Itoa(int(m.Port))))
			fallthrough
		default:
			if err == nil {
				err = c.unlink(ctx, &snap)
			}
			if err == nil {
				err = c.migrationTLS(ctx, &snap, true)
			}
		}
		c.mu.Lock()
		delete(c.busy, snap.Name)
		if err == nil {
			m.State = memorystorepb.MigrationConfig_MIGRATED.String()
			_ = c.save(r)
		}
		out := c.renderValkey(r)
		c.mu.Unlock()
		c.finish(op, out, err)
	})
}

// caughtUp waits until r's primary's replication offset reaches the
// source's at the time of the call.
func (c *clusters) caughtUp(ctx context.Context, r *clusterRecord, source string) error {
	src := c.dial(source, "", "")
	info, err := src.Do(ctx, "INFO", "replication")
	src.Close()
	if err != nil {
		return apierror.FailedPrecondition("read the source's replication offset at %s: %v (FinishMigration with force skips the check)", source, err)
	}
	want, _ := strconv.ParseInt(clusterInfoField(fmt.Sprint(info), "master_repl_offset"), 10, 64)
	n := r.firstPrimary()
	return c.until(ctx, "the instance to catch up with the source", func() bool {
		cl := c.dial(n.addr, r.password(), r.TransitCA)
		defer cl.Close()
		v, err := cl.Do(ctx, "INFO", "replication")
		if err != nil {
			return false
		}
		got, _ := strconv.ParseInt(clusterInfoField(fmt.Sprint(v), "slave_repl_offset"), 10, 64)
		return got >= want
	})
}

// valkeyVersions orders the engine versions.
var valkeyVersions = map[string]int{"VALKEY_7_2": 1, "VALKEY_8_0": 2, "VALKEY_9_0": 3, "VALKEY_9_1": 4}

// upgrade moves instance name to version as a rolling upgrade does
// (upgradeNodes), then completes op; cross-instance replication follows
// the new nodes.
func (c *clusters) upgrade(name, op, version string) {
	ctx, cancel := context.WithTimeout(c.bg, 2*clusterWait)
	defer cancel()
	err := c.upgradeNodes(ctx, name, version)
	c.mu.Lock()
	delete(c.busy, name)
	r := c.byName[name]
	r.state, r.message = clusterpb.Cluster_ACTIVE, ""
	secs := c.secondariesOf(name)
	out := c.output(r)
	c.mu.Unlock()
	if err == nil {
		// Cross-instance replication follows the new nodes.
		if lerr := c.linkSecondary(ctx, name); lerr != nil {
			err = lerr
		}
		for _, s := range secs {
			if lerr := c.linkSecondary(ctx, s.Name); lerr != nil && err == nil {
				err = lerr
			}
		}
	}
	c.finish(op, out, err)
}

// upgradeNodes moves instance name to version as a rolling upgrade does:
// new nodes of the version's image join as replicas of the old ones, each
// shard's first new node is promoted once it has caught up, and the old
// nodes, which serve and replicate every write until then, are removed.
func (c *clusters) upgradeNodes(ctx context.Context, name, version string) error {
	c.mu.Lock()
	r := c.byName[name]
	snap := *r
	vf := *r.Valkey
	vf.EngineVersion = version
	snap.Valkey = &vf
	// The new line's newest release (#2458).
	snap.Release, snap.MaintenanceVersion = "", ""
	old := append([]*clusterNode(nil), r.Nodes...)
	snap.Nodes = append([]*clusterNode(nil), old...)
	var fresh []*clusterNode
	for sh := 0; sh < int(snap.ShardCount); sh++ {
		for k := 0; k <= int(snap.ReplicaCount); k++ {
			fresh = append(fresh, c.newNode(&snap, sh, false))
		}
	}
	c.mu.Unlock()
	err := c.roll(ctx, &snap, old, fresh)
	c.mu.Lock()
	if err == nil {
		v := *r.Valkey
		v.EngineVersion, v.Updated = version, c.now()
		r.Valkey, r.Nodes, r.NextNode = &v, fresh, snap.NextNode
		r.Release, r.MaintenanceVersion = "", ""
		err = c.save(r)
		// The endpoints follow the new nodes before the old ones go (#1669):
		// left to the next health check, the primary endpoint carried
		// connections to the removed primary's closed tunnel (EOF) for up to
		// a check after the operation was done. The promoted node has caught
		// up with the old primary, so a fence a check put up before the
		// upgrade, which no check lifts while it runs, goes too.
		if e := c.eps[name]; e != nil {
			e.fenced, e.labelled = false, ""
		}
	}
	c.mu.Unlock()
	if err == nil {
		c.removeNodes(old)
		return nil
	}
	c.removeNodes(fresh)
	return fmt.Errorf("the engine upgrade of %s did not complete: %w", name, err)
}

// roll moves r's data from its old nodes onto fresh ones: fresh replicate
// old, the first of each shard is promoted when it has caught up with its
// shard's primary, and the old nodes leave. r.Nodes are old and fresh;
// fresh's Primary is set on the promoted ones.
func (c *clusters) roll(ctx context.Context, r *clusterRecord, old, fresh []*clusterNode) error {
	if err := c.startNodes(ctx, r, fresh); err != nil {
		return err
	}
	if !r.standalone() {
		if err := c.meet(ctx, r, r.firstPrimaryOf(old), fresh); err != nil {
			return err
		}
	}
	if err := c.replicate(ctx, r, fresh, old); err != nil {
		return err
	}
	if err := c.settle(ctx, r, r.Nodes); err != nil {
		return err
	}
	primary := map[int]*clusterNode{}
	for _, n := range old {
		if n.Primary {
			primary[n.Shard] = n
		}
	}
	lead := map[int]*clusterNode{}
	for _, n := range fresh {
		if lead[n.Shard] == nil {
			lead[n.Shard] = n
		}
	}
	for sh, n := range lead {
		if err := c.promote(ctx, r, primary[sh], n); err != nil {
			return fmt.Errorf("promote shard %d's new node: %w", sh, err)
		}
		c.mu.Lock()
		n.Primary = true
		c.mu.Unlock()
	}
	if err := c.replicate(ctx, r, fresh, fresh); err != nil {
		return err
	}
	return c.forget(ctx, r, fresh, old)
}

// firstPrimaryOf is the primary of the lowest shard among nodes.
func (r *clusterRecord) firstPrimaryOf(nodes []*clusterNode) *clusterNode {
	ps := primariesOf(nodes)
	if len(ps) == 0 {
		return nodes[0]
	}
	return ps[0]
}

// promote makes n, a replica of old, its shard's primary without losing a
// write: in CLUSTER mode a CLUSTER FAILOVER, which pauses old's clients
// until n has its offset; in CLUSTER_DISABLED mode old's writes are paused
// (CLIENT PAUSE WRITE) until n has caught up, n stops replicating, and old
// becomes its replica, so a write sent to old after it is refused
// (READONLY) rather than lost.
func (c *clusters) promote(ctx context.Context, r *clusterRecord, old, n *clusterNode) error {
	if old == nil {
		return fmt.Errorf("node %s's shard has no primary", n.Server)
	}
	role := func(x *clusterNode) string {
		cl := c.dial(x.addr, r.password(), r.TransitCA)
		defer cl.Close()
		info, err := cl.Do(ctx, "INFO", "replication")
		if err != nil {
			return ""
		}
		return clusterInfoField(fmt.Sprint(info), "role")
	}
	if !r.standalone() {
		if err := c.do(ctx, r, n, "CLUSTER", "FAILOVER"); err != nil {
			return err
		}
		return c.until(ctx, "node "+n.Server+" to take over its shard", func() bool {
			return role(n) == "master" && role(old) == "slave"
		})
	}
	if err := c.do(ctx, r, old, "CLIENT", "PAUSE", int(clusterWait/time.Millisecond), "WRITE"); err != nil {
		return err
	}
	defer func() { _ = c.do(context.WithoutCancel(ctx), r, old, "CLIENT", "UNPAUSE") }()
	offset := func(x *clusterNode, field string) int64 {
		cl := c.dial(x.addr, r.password(), r.TransitCA)
		defer cl.Close()
		info, err := cl.Do(ctx, "INFO", "replication")
		if err != nil {
			return -1
		}
		v, _ := strconv.ParseInt(clusterInfoField(fmt.Sprint(info), field), 10, 64)
		return v
	}
	want := offset(old, "master_repl_offset")
	if err := c.until(ctx, "node "+n.Server+" to catch up with its shard's primary", func() bool {
		return offset(n, "slave_repl_offset") >= want
	}); err != nil {
		return err
	}
	if err := c.do(ctx, r, n, "REPLICAOF", "NO", "ONE"); err != nil {
		return err
	}
	return c.do(ctx, r, old, "REPLICAOF", n.podIP, n.port)
}
