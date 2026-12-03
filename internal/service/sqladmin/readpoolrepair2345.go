package sqladmin

// Automatic repair of read pool nodes (#2345). Google repairs a read pool
// node "when the instance is down" or "the replication is broken"
// (sqlserver/about-read-pools, read 2026-12-02), in an operation the Admin
// API types REPAIR_READ_POOL ("Repairs entire read pool or specified read
// pool nodes in the read pool"); the node answers state REPAIRING ("The
// read pool node needs to be repaired") meanwhile.
//
// Here every repairInterval the repairer reads each node of every RUNNABLE
// read pool whose primary is RUNNABLE: a node whose server does not answer
// is down; a PostgreSQL node in recovery with no streaming WAL receiver,
// or a MySQL node whose replication I/O or SQL thread is not running, has
// its replication broken (replicationHealth). A node found so repairAfter
// times in a row is repaired in one REPAIR_READ_POOL operation with the
// pool's others: a node that is down is started again with its data (its
// Deployment applied once more); one whose replication is broken is
// rebuilt from the primary, its server and volume removed and started
// afresh, a SQL Server node seeded again from its primary's log chain.
// The pool stays RUNNABLE, its other nodes serving, as while it scales.
//
// A SQL Server node's log shipping has no running thread to read: its
// replication is broken when the primary's log cycles failed to restore
// the log on it msShipBrokenAfter times in a row (msShipBroken), a
// single failure being retried, the node seeded again, by the next cycle
// (sqlserverlog.go).
//
// UNVERIFIED (re-read 2026-12-02: sqlserver/about-read-pools, postgres/
// about-read-pools; neither says): how soon Google repairs, whether it
// restarts or rebuilds a node, and how it sees a SQL Server node's
// replication broken (Google's nodes are Read Scale availability group
// replicas, not log shipping).

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// repairInterval is how often the repairer reads the pools' nodes, and
// repairAfter how many readings in a row find a node unhealthy before it
// is repaired: about a minute, so that a primary's restart or a node's
// brief reconnection is not taken for a fault.
var (
	repairInterval = 20 * time.Second
	repairAfter    = 3
)

// replicationHealth is an engine that can tell whether its replication
// from its primary is broken.
type replicationHealth interface {
	ReplicationBroken(ctx context.Context) (bool, error)
}

// ReplicationBroken reports whether the server, a replica, is in recovery
// with no WAL receiver streaming from its primary.
func (p *Postgres) ReplicationBroken(ctx context.Context) (bool, error) {
	v, err := p.queryText(ctx, "SELECT (pg_is_in_recovery() AND NOT EXISTS "+
		"(SELECT 1 FROM pg_stat_wal_receiver WHERE status = 'streaming'))::text")
	if err != nil {
		return false, err
	}
	return v == "true", nil
}

// ReplicationBroken reports whether the server, a replica, has its
// replication I/O or SQL thread stopped.
func (m *MySQL) ReplicationBroken(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return false, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, MySQLDialect(m.Version, "SHOW REPLICA STATUS"))
	if err != nil {
		return false, myError(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return false, err
	}
	if !rows.Next() {
		// Not a replica at all: nothing replicates.
		return true, rows.Err()
	}
	vals := make([]any, len(cols))
	raw := make([][]byte, len(cols))
	for i := range vals {
		vals[i] = &raw[i]
	}
	if err := rows.Scan(vals...); err != nil {
		return false, err
	}
	for i, c := range cols {
		switch c {
		case "Replica_IO_Running", "Slave_IO_Running", "Replica_SQL_Running", "Slave_SQL_Running":
			// Connecting is a reconnection under way, not a fault yet.
			if strings.EqualFold(string(raw[i]), "No") {
				return true, nil
			}
		}
	}
	return false, nil
}

// nodeFault is what is wrong with a read pool node.
type nodeFault int

const (
	nodeHealthy nodeFault = iota
	nodeDown
	nodeReplicationBroken
)

// nodeHealth reads node ne.
func nodeHealth(ctx context.Context, ne Engine) nodeFault {
	if ne == nil {
		return nodeDown
	}
	nctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := ne.InstalledVersion(nctx); err != nil {
		return nodeDown
	}
	if rh, ok := ne.(replicationHealth); ok {
		if broken, err := rh.ReplicationBroken(nctx); err == nil && broken {
			return nodeReplicationBroken
		}
	}
	return nodeHealthy
}

func (s *Server) repairLoop(stop <-chan struct{}) {
	t := time.NewTicker(repairInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.repairTick(context.Background())
		}
	}
}

// repairTick reads every serving read pool's nodes and repairs those found
// unhealthy repairAfter times in a row.
func (s *Server) repairTick(ctx context.Context) {
	type poolRef struct {
		name string
		spec Spec
		pe   *poolEngine
	}
	var pools []poolRef
	s.emu.RLock()
	for name, c := range s.writes.byName {
		if !c.spec.ReadPool() || c.state != "RUNNABLE" || c.scaling || c.repairing {
			continue
		}
		pc := s.writes.byName[c.spec.MasterInstanceName]
		if pc == nil || pc.state != "RUNNABLE" || pc.spec.Stopped() {
			// Its nodes cannot replicate while the primary is away.
			continue
		}
		if pe, ok := c.engine.(*poolEngine); ok {
			pools = append(pools, poolRef{name, c.spec, pe})
		}
	}
	s.emu.RUnlock()
	seen := map[string]bool{}
	for _, p := range pools {
		faults := map[int]nodeFault{}
		for i := 1; i <= p.spec.NodeCount; i++ {
			key := poolNodeServer(p.spec.ServerName(), i)
			seen[key] = true
			f := nodeHealth(ctx, p.pe.node(i))
			if f == nodeHealthy && IsSQLServer(p.spec.DatabaseVersion) && s.msShipBroken(poolNodeName(p.name, i)) {
				f = nodeReplicationBroken
			}
			s.asMu.Lock()
			if s.unhealthy == nil {
				s.unhealthy = map[string]int{}
			}
			if f == nodeHealthy {
				delete(s.unhealthy, key)
			} else {
				s.unhealthy[key]++
				if s.unhealthy[key] >= repairAfter {
					faults[i] = f
				}
			}
			s.asMu.Unlock()
		}
		if len(faults) > 0 {
			s.repairPool(p.name, p.spec, faults)
		}
	}
	s.asMu.Lock()
	for k := range s.unhealthy {
		if !seen[k] {
			delete(s.unhealthy, k)
		}
	}
	s.asMu.Unlock()
}

// repairPool repairs the nodes of read pool name in faults, in one
// REPAIR_READ_POOL operation: started again, or rebuilt when their
// replication is broken.
func (s *Server) repairPool(name string, spec Spec, faults map[int]nodeFault) {
	s.emu.Lock()
	c := s.writes.byName[name]
	if c == nil || c.state != "RUNNABLE" || c.scaling || c.repairing || c.spec.NodeCount != spec.NodeCount {
		s.emu.Unlock()
		return
	}
	c.repairing = true
	spec = c.spec
	s.emu.Unlock()
	op := s.pending("http://"+s.Addr()+"/v1/", spec.Project, name, "REPAIR_READ_POOL")
	ctx, cancel := context.WithTimeout(s.lifetime(), startTimeout*time.Duration(len(faults)))
	defer cancel()
	err := s.repairNodes(ctx, name, spec, faults)
	s.emu.Lock()
	if c := s.writes.byName[name]; c != nil {
		c.repairing = false
		c.engine = s.engineFor(c.spec)
	}
	s.emu.Unlock()
	s.asMu.Lock()
	for i := range faults {
		delete(s.unhealthy, poolNodeServer(spec.ServerName(), i))
	}
	s.asMu.Unlock()
	s.finish(op["name"].(string), err)
}

func (s *Server) repairNodes(ctx context.Context, name string, spec Spec, faults map[int]nodeFault) error {
	rebuilt := false
	for i := 1; i <= spec.NodeCount; i++ {
		f, ok := faults[i]
		if !ok {
			continue
		}
		if f == nodeReplicationBroken {
			if err := s.writes.prov.Remove(ctx, poolNodeServer(spec.ServerName(), i)); err != nil {
				return fmt.Errorf("rebuild read pool node %s: %w", poolNodeName(name, i), err)
			}
			if IsSQLServer(spec.DatabaseVersion) {
				s.emu.RLock()
				root := s.msRootLocked(name)
				s.emu.RUnlock()
				if err := s.msForgetReplica(root, poolNodeName(name, i)); err != nil {
					return err
				}
			}
			rebuilt = true
		}
		if err := s.writes.prov.Start(ctx, spec.nodeSpec(i)); err != nil {
			return fmt.Errorf("repair read pool node %s: %w", poolNodeName(name, i), err)
		}
	}
	if rebuilt && IsSQLServer(spec.DatabaseVersion) {
		return s.msSeedReplica(ctx, name)
	}
	return nil
}
