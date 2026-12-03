package sqladmin

// SQL Server's transaction log chains (#1916): point-in-time recovery and
// read replicas, on SQL Server's own BACKUP LOG and RESTORE LOG.
//
// A SQL Server instance that keeps its log (point-in-time recovery on, or
// with read replicas) has a log chain: for each user database, a full
// backup (the base), then a transaction log backup each cycle, each
// continuing the last one's log sequence numbers. Its files are kept in
// the backup store (msChainDir), copied out of the server's container as
// the backups' are (ServerFiles).
//
// Point-in-time recovery restores, for each database, the newest base
// taken before the point in time, then each log backup after it, WITH
// STOPAT the point in time, and recovers the database: SQL Server's own
// point-in-time restore ("Restore a SQL Server database to a point in
// time (full recovery model)", learn.microsoft.com). The recovery window
// starts at the oldest base still kept, as the retention window drops
// older ones (transactionLogRetentionDays), and ends at the newest log
// backup, which getLatestRecoveryTime and a clone take first.
//
// A read replica is log shipping: each of the primary's log backups is
// restored on the replica WITH STANDBY, which leaves each database
// read-only and readable between restores, as Cloud SQL's replicas are.
// A replica is seeded with a new copy-only base of each database, so the
// user's own differential base is left as it is. A cascading replica is
// given the same log backups as its primary replica, after it. Promotion
// recovers each database (RESTORE ... WITH RECOVERY), which makes it
// writable. The primary's logins, with their password hashes and SIDs,
// are copied to each replica when it is created, so the replica's
// database users keep their logins; as on Cloud SQL, "Logins aren't
// replicated" after that (replication/create-replica, read 2026-11-28).

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// BAKLog is how BACKUP LOG is run: NoRecovery takes the tail of the log
// and leaves the database restoring.
type BAKLog struct {
	NoRecovery bool
}

// msChainFile is one backup of a database's log chain.
type msChainFile struct {
	Seq int `json:"seq"`
	// Kind is FULL (a base) or LOG.
	Kind string `json:"kind"`
	File string `json:"file"`
	// Start and End are the server's clock, in UTC, just before the
	// backup began and once it was done.
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	FirstLSN string    `json:"firstLsn,omitempty"`
	LastLSN  string    `json:"lastLsn,omitempty"`
	// Rebase marks a base taken because the chain was broken before it:
	// a replica that applied files before it is seeded again.
	Rebase bool `json:"rebase,omitempty"`
}

// msDBChain is one database's chain.
type msDBChain struct {
	Files []msChainFile `json:"files"`
	// Dropped is when the cycle first found the database gone.
	Dropped *time.Time `json:"dropped,omitempty"`
}

func (d *msDBChain) lastFile() *msChainFile {
	if len(d.Files) == 0 {
		return nil
	}
	return &d.Files[len(d.Files)-1]
}

// msReplicaDB is what a replica has applied of one database's chain.
type msReplicaDB struct {
	Applied int `json:"applied"`
}

// msChain is an instance's log chain.
type msChain struct {
	Instance string                `json:"instance"`
	Started  time.Time             `json:"started"`
	Seq      int                   `json:"seq"`
	DBs      map[string]*msDBChain `json:"databases"`
	// Replicas are what each replica under the instance has applied, by
	// replica, then database.
	Replicas map[string]map[string]*msReplicaDB `json:"replicas,omitempty"`
	// ReplicaLogins is when each replica was given the primary's logins,
	// once, as it was created.
	ReplicaLogins map[string]time.Time `json:"replicaLogins,omitempty"`
}

// msLogs are the log chains, one cycle at a time.
type msLogs struct {
	mu sync.Mutex
	// cycles counts the cycles, for tests.
	cycles int
	// errs are the background cycles' last failures, by instance.
	errs map[string]string
	// seeding are the new replicas being seeded, which a cycle restores
	// to before they are RUNNABLE. Guarded by Server.emu.
	seeding map[string]bool

	// failMu guards shipFails: how many cycles in a row failed to
	// restore the log on each replica or read pool node, by its name
	// (msTargetsLocked), which the read pool repairer reads (#2345,
	// msShipBroken) without waiting for a cycle.
	failMu    sync.Mutex
	shipFails map[string]int
}

// msShipBrokenAfter is how many cycles in a row must fail to restore the
// log on a replica before its log shipping is taken as broken: a single
// failure is retried (seeded again) by the next cycle.
const msShipBrokenAfter = 2

// msShipped records the outcome of a cycle's restore on target.
func (s *Server) msShipped(target string, err error) {
	s.mslog.failMu.Lock()
	defer s.mslog.failMu.Unlock()
	if err == nil {
		delete(s.mslog.shipFails, target)
		return
	}
	if s.mslog.shipFails == nil {
		s.mslog.shipFails = map[string]int{}
	}
	s.mslog.shipFails[target]++
}

// msShipBroken reports whether target's log shipping is broken: the last
// msShipBrokenAfter cycles all failed to restore the log on it (#2345:
// a SQL Server read pool node "when the replication is broken",
// sqlserver/about-read-pools, read 2026-12-02).
func (s *Server) msShipBroken(target string) bool {
	s.mslog.failMu.Lock()
	defer s.mslog.failMu.Unlock()
	return s.mslog.shipFails[target] >= msShipBrokenAfter
}

// msForgetShipFailures drops what is recorded of target's failures.
func (s *Server) msForgetShipFailures(target string) {
	s.mslog.failMu.Lock()
	defer s.mslog.failMu.Unlock()
	delete(s.mslog.shipFails, target)
}

// msChainDir is where instance's chain is kept, in the backup store.
func (s *Server) msChainDir(instance string) string {
	return filepath.Join(s.backups.dir, "sqlserver-log", instance)
}

func (s *Server) loadMSChain(instance string) (*msChain, error) {
	raw, err := os.ReadFile(filepath.Join(s.msChainDir(instance), "chain.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c msChain
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("the log chain of %s: %w", instance, err)
	}
	if c.DBs == nil {
		c.DBs = map[string]*msDBChain{}
	}
	return &c, nil
}

func (s *Server) saveMSChain(c *msChain) error {
	dir := s.msChainDir(c.Instance)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "chain.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "chain.json"))
}

// dropMSChain removes instance's chain: it was deleted, or keeps its log
// no longer.
func (s *Server) dropMSChain(instance string) {
	if s.backups == nil || instance == "" {
		return
	}
	_ = os.RemoveAll(s.msChainDir(instance))
}

// msKeepsLog is whether spec, a SQL Server instance, keeps a log chain:
// point-in-time recovery is on, or it has read replicas. Called with emu
// held.
func (s *Server) msKeepsLogLocked(spec Spec) bool {
	if !IsSQLServer(spec.DatabaseVersion) || spec.MasterInstanceName != "" {
		return false
	}
	return spec.PITREnabled() || len(s.replicaNamesLocked(spec.Project, spec.Name)) > 0
}

// msRootLocked is the primary at the top of name's replication chain:
// name itself for a primary. Called with emu held.
func (s *Server) msRootLocked(name string) string {
	for i := 0; i < 16; i++ {
		c := s.writes.byName[name]
		if c == nil || c.spec.MasterInstanceName == "" {
			return name
		}
		name = c.spec.MasterInstanceName
	}
	return name
}

func lsnLess(a, b string) bool {
	x, ok1 := new(big.Int).SetString(a, 10)
	y, ok2 := new(big.Int).SetString(b, 10)
	if !ok1 || !ok2 {
		return a < b
	}
	return x.Cmp(y) < 0
}

// msBackupFile runs backup, writing a file in the server's scratch
// directory, and copies it into the chain's directory as rel; it returns
// the file's backup set.
func (s *Server) msBackupFile(ctx context.Context, m msServer, files ServerFiles, server, dir, rel string,
	backup func(path string) error) (BAKSet, error) {
	p := msScratchFile("log", 0)
	if err := files.WriteServerFile(ctx, server, p, strings.NewReader("")); err != nil {
		return BAKSet{}, fmt.Errorf("make %s: %w", msScratch, err)
	}
	if err := files.RemoveServerFile(ctx, server, p); err != nil {
		return BAKSet{}, err
	}
	defer files.RemoveServerFile(context.Background(), server, p)
	if err := backup(p); err != nil {
		return BAKSet{}, err
	}
	sets, err := m.BAKHeader(ctx, p)
	if err != nil {
		return BAKSet{}, err
	}
	if len(sets) != 1 {
		return BAKSet{}, fmt.Errorf("the backup holds %d backup sets, not one", len(sets))
	}
	to := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return BAKSet{}, err
	}
	if err := copyOut(ctx, files, server, p, to); err != nil {
		return BAKSet{}, err
	}
	return sets[0], nil
}

// msTakeFile takes one backup of db into the chain: a base (FULL, a
// copy-only one unless it starts the database's log chain) or a log
// backup.
func (s *Server) msTakeFile(ctx context.Context, c *msChain, m msServer, files ServerFiles, server, db, kind string, first bool) (msChainFile, error) {
	c.Seq++
	f := msChainFile{Seq: c.Seq, Kind: kind, File: fmt.Sprintf("%s/%06d-%s.bak", dbDirName(db), c.Seq, strings.ToLower(kind))}
	start, err := m.ServerTime(ctx)
	if err != nil {
		return f, err
	}
	set, err := s.msBackupFile(ctx, m, files, server, s.msChainDir(c.Instance), f.File, func(p string) error {
		if kind == "FULL" {
			return m.BackupDatabase(ctx, db, p, BAKBackup{CopyOnly: !first})
		}
		return m.BackupLog(ctx, db, p, BAKLog{})
	})
	if err != nil {
		return f, err
	}
	end, err := m.ServerTime(ctx)
	if err != nil {
		return f, err
	}
	f.Start, f.End, f.FirstLSN, f.LastLSN = start.UTC(), end.UTC(), set.FirstLSN, set.LastLSN
	return f, nil
}

// dbDirName is a database's directory in a chain: its name, hex-encoded,
// so any database name is a safe path.
func dbDirName(db string) string { return hex.EncodeToString([]byte(db)) }

// msLogCycle takes one cycle of name's log chain, name being a SQL
// Server primary that keeps its log: a base of each database that has
// none (or whose chain broke), a log backup of each other one, and then
// the new files restored on its read replicas. base takes a new base of
// every database instead of a log backup (a backup's, or the first).
func (s *Server) msLogCycle(ctx context.Context, name string, base bool) error {
	if s.backups == nil {
		return unimplemented("a SQL Server instance's transaction log", "this server was started without a backup store (docs/cloudsql.md)")
	}
	s.mslog.mu.Lock()
	defer s.mslog.mu.Unlock()
	s.mslog.cycles++
	m, server, files, spec, err := s.msOf(name)
	if err != nil {
		return err
	}
	c, err := s.loadMSChain(name)
	if err != nil {
		return err
	}
	if c == nil {
		now, err := m.ServerTime(ctx)
		if err != nil {
			return err
		}
		c = &msChain{Instance: name, Started: now.UTC(), DBs: map[string]*msDBChain{}}
	}
	dbs, err := m.ListDatabases(ctx)
	if err != nil {
		return fmt.Errorf("list the databases of %s: %w", name, err)
	}
	have := map[string]bool{}
	for _, d := range dbs {
		have[d.Name] = true
		dc := c.DBs[d.Name]
		if dc == nil || dc.Dropped != nil {
			// A database created since the last cycle, or created again
			// after it was dropped: a chain of its own from a new base.
			dc = &msDBChain{}
			c.DBs[d.Name] = dc
		}
		if err := m.PrepareLogChain(ctx, d.Name); err != nil {
			return fmt.Errorf("set the full recovery model on %s: %w", d.Name, err)
		}
		last := dc.lastFile()
		kind := "LOG"
		if last == nil || base {
			kind = "FULL"
		}
		f, err := s.msTakeFile(ctx, c, m, files, server, d.Name, kind, last == nil)
		if err == nil && kind == "LOG" && last != nil && last.LastLSN != "" && f.FirstLSN != "" && lsnLess(last.LastLSN, f.FirstLSN) {
			// Someone else's BACKUP LOG took the log in between: the chain
			// is broken, and goes on from a new base.
			_ = os.Remove(filepath.Join(s.msChainDir(name), filepath.FromSlash(f.File)))
			f, err = s.msTakeFile(ctx, c, m, files, server, d.Name, "FULL", false)
			f.Rebase = true
		}
		if err != nil {
			return fmt.Errorf("back up the log of %s: %w", d.Name, err)
		}
		dc.Files = append(dc.Files, f)
	}
	for n, dc := range c.DBs {
		if !have[n] && dc.Dropped == nil {
			now := time.Now().UTC()
			if t, err := m.ServerTime(ctx); err == nil {
				now = t.UTC()
			}
			dc.Dropped = &now
		}
	}
	if err := s.saveMSChain(c); err != nil {
		return err
	}
	shipErr := s.msShip(ctx, c, m)
	s.msPrune(c, spec)
	if err := s.saveMSChain(c); err != nil {
		return err
	}
	return shipErr
}

// msReplicaTree is every replica under root that is RUNNABLE, each after
// its primary, with its primary.
func (s *Server) msReplicaTree(project, root string) (names []string, stopped map[string]bool) {
	s.emu.RLock()
	defer s.emu.RUnlock()
	stopped = map[string]bool{}
	for _, n := range s.replicaTreeLocked(project, root) {
		c := s.writes.byName[n]
		if c == nil {
			continue
		}
		// A stopped replica, and every replica under it, waits; one being
		// seeded is restored to before it is RUNNABLE.
		if c.spec.ReplicationStopped || (c.state != "RUNNABLE" && !s.mslog.seeding[n]) || stopped[c.spec.MasterInstanceName] {
			stopped[n] = true
			continue
		}
		names = append(names, n)
	}
	return names, stopped
}

// msShip restores the chain's new files on each replica under it.
func (s *Server) msShip(ctx context.Context, c *msChain, primary msServer) error {
	s.emu.RLock()
	project := ""
	if pc := s.writes.byName[c.Instance]; pc != nil {
		project = pc.spec.Project
	}
	s.emu.RUnlock()
	tree, _ := s.msReplicaTree(project, c.Instance)
	all := map[string]bool{}
	var names []string
	s.emu.RLock()
	for _, n := range s.replicaTreeLocked(project, c.Instance) {
		for _, t := range s.msTargetsLocked(n) {
			all[t] = true
		}
	}
	for _, n := range tree {
		names = append(names, s.msTargetsLocked(n)...)
	}
	s.emu.RUnlock()
	for r := range c.Replicas {
		if !all[r] {
			// Promoted, or deleted.
			delete(c.Replicas, r)
			delete(c.ReplicaLogins, r)
			s.msForgetShipFailures(r)
		}
	}
	var errs []string
	for _, r := range names {
		err := s.msShipTo(ctx, c, r, primary)
		s.msShipped(r, err)
		if err != nil {
			errs = append(errs, r+": "+err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("restore the log on the read replicas: %s", strings.Join(errs, "; "))
	}
	return nil
}

// msTargetsLocked are the servers replica name's log is restored on: a
// read pool's nodes (#2345), each by its node's name (poolNodeName), any
// other replica's own. Called with emu held.
func (s *Server) msTargetsLocked(name string) []string {
	c := s.writes.byName[name]
	if c == nil || !c.spec.ReadPool() {
		return []string{name}
	}
	out := make([]string, 0, c.spec.NodeCount)
	for i := 1; i <= c.spec.NodeCount; i++ {
		out = append(out, poolNodeName(name, i))
	}
	return out
}

// msUndoFile is where a replica's database keeps its STANDBY undo file.
func msUndoFile(db string) string {
	return msDataDir + "/" + msFileChars.ReplaceAllString(db, "_") + "_" + dbDirName(db) + ".tuf"
}

func (s *Server) msShipTo(ctx context.Context, c *msChain, replica string, primary msServer) error {
	m, server, files, _, err := s.msOf(replica)
	if err != nil {
		return err
	}
	if c.Replicas == nil {
		c.Replicas = map[string]map[string]*msReplicaDB{}
	}
	if c.ReplicaLogins == nil {
		c.ReplicaLogins = map[string]time.Time{}
	}
	applied := c.Replicas[replica]
	if applied == nil {
		applied = map[string]*msReplicaDB{}
		c.Replicas[replica] = applied
	}
	dir := s.msChainDir(c.Instance)
	restore := func(f msChainFile, db string, o BAKRestore) error {
		p := msScratchFile("ship", f.Seq)
		in, err := os.Open(filepath.Join(dir, filepath.FromSlash(f.File)))
		if err != nil {
			return err
		}
		err = files.WriteServerFile(ctx, server, p, in)
		_ = in.Close()
		if err == nil {
			err = m.RestoreDatabase(ctx, db, p, o)
		}
		_ = files.RemoveServerFile(context.Background(), server, p)
		return err
	}
	names := make([]string, 0, len(c.DBs))
	for n := range c.DBs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, db := range names {
		dc := c.DBs[db]
		a := applied[db]
		if dc.Dropped != nil {
			if a != nil {
				if err := m.DeleteDatabase(ctx, db); err != nil {
					return fmt.Errorf("drop %s: %w", db, err)
				}
				delete(applied, db)
			}
			continue
		}
		// The files after the replica's, unless a base taken after a broken
		// chain comes after it: then it is seeded again.
		from := -1
		if a != nil {
			from = len(dc.Files)
			for i, f := range dc.Files {
				if f.Seq > a.Applied {
					from = i
					break
				}
			}
			for _, f := range dc.Files[from:] {
				if f.Rebase {
					from = -1
					break
				}
			}
		}
		if from < 0 {
			// Seeded from the newest base, and the log backups after it.
			bi := -1
			for i, f := range dc.Files {
				if f.Kind == "FULL" {
					bi = i
				}
			}
			if bi < 0 {
				continue
			}
			o := BAKRestore{Kind: "FULL", Replace: true, Standby: msUndoFile(db), KillSessions: true}
			if err := restore(dc.Files[bi], db, o); err != nil {
				return fmt.Errorf("seed %s: %w", db, err)
			}
			a = &msReplicaDB{Applied: dc.Files[bi].Seq}
			applied[db] = a
			from = bi + 1
		}
		for _, f := range dc.Files[from:] {
			if f.Kind != "LOG" {
				// A later base: the log backups after the replica's go on
				// from where it is.
				a.Applied = f.Seq
				continue
			}
			o := BAKRestore{Kind: "TLOG", Standby: msUndoFile(db), KillSessions: true}
			if err := restore(f, db, o); err != nil {
				// Seeded again next cycle.
				delete(applied, db)
				return fmt.Errorf("restore the log of %s: %w", db, err)
			}
			a.Applied = f.Seq
		}
	}
	if _, done := c.ReplicaLogins[replica]; !done {
		logins, err := primary.Logins(ctx)
		if err != nil {
			return fmt.Errorf("read the primary's logins: %w", err)
		}
		if err := m.ReplaceLogins(ctx, logins); err != nil {
			return fmt.Errorf("copy the logins: %w", err)
		}
		c.ReplicaLogins[replica] = time.Now().UTC()
	}
	return nil
}

// msPrune drops the files no longer needed: with point-in-time recovery,
// those before the newest base complete by the retention window's start;
// without, those before the newest base. A file a replica has yet to
// apply is kept.
func (s *Server) msPrune(c *msChain, spec Spec) {
	floor := time.Time{}
	if spec.PITREnabled() {
		floor = s.retentionStart(spec)
	}
	dir := s.msChainDir(c.Instance)
	for db, dc := range c.DBs {
		keep := 0
		for i, f := range dc.Files {
			if f.Kind != "FULL" {
				continue
			}
			if !spec.PITREnabled() || !f.End.After(floor) {
				keep = i
			}
		}
		for _, ra := range c.Replicas {
			if a := ra[db]; a != nil {
				for i, f := range dc.Files[:keep] {
					if f.Seq > a.Applied {
						keep = i
						break
					}
				}
			}
		}
		for _, f := range dc.Files[:keep] {
			_ = os.Remove(filepath.Join(dir, filepath.FromSlash(f.File)))
		}
		dc.Files = append([]msChainFile(nil), dc.Files[keep:]...)
		if dc.Dropped != nil && (len(dc.Files) == 0 || !spec.PITREnabled() || dc.Dropped.Before(floor)) {
			busy := false
			for _, ra := range c.Replicas {
				if ra[db] != nil {
					busy = true
				}
			}
			if !busy {
				for _, f := range dc.Files {
					_ = os.Remove(filepath.Join(dir, filepath.FromSlash(f.File)))
				}
				delete(c.DBs, db)
			}
		}
	}
}

// msRecoveryWindow is a SQL Server instance's recovery window: from its
// oldest base still kept to its newest backup. ok is false when it has
// none yet.
func (s *Server) msRecoveryWindow(name string, spec Spec) (earliest, latest time.Time, ok bool, err error) {
	s.mslog.mu.Lock()
	c, err := s.loadMSChain(name)
	s.mslog.mu.Unlock()
	if err != nil || c == nil {
		return time.Time{}, time.Time{}, false, err
	}
	for _, dc := range c.DBs {
		for _, f := range dc.Files {
			if f.Kind == "FULL" && (earliest.IsZero() || f.End.Before(earliest)) {
				earliest = f.End
			}
			if f.End.After(latest) {
				latest = f.End
			}
		}
	}
	if earliest.IsZero() {
		// No database: an instance with none is recoverable, empty, from
		// when it began to keep its log.
		earliest, latest = c.Started, c.Started
		if t := time.Now().UTC(); t.After(latest) {
			latest = t
		}
	}
	if start := s.retentionStart(spec); start.After(earliest) {
		earliest = start
		if earliest.After(latest) {
			earliest = latest
		}
	}
	return earliest, latest, true, nil
}

// msCopyAt loads src's databases (those of only, when given) as they were
// at `at` into dst, a new SQL Server instance: each from its newest base
// taken by then and its log backups after, restored WITH STOPAT. A
// database that had no base yet at `at`, or had been dropped, is not
// copied. The logins are src's now: SQL Server keeps them in master,
// outside each database's log.
func (s *Server) msCopyAt(ctx context.Context, src, dst string, at time.Time, only []string) error {
	s.mslog.mu.Lock()
	c, err := s.loadMSChain(src)
	s.mslog.mu.Unlock()
	if err != nil {
		return err
	}
	if c == nil {
		return Errorf(http.StatusBadRequest, "Invalid request: instance %s has no transaction log to recover from yet.", src)
	}
	sm, _, _, _, err := s.msOf(src)
	if err != nil {
		return err
	}
	m, server, files, spec, err := s.msOf(dst)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, n := range only {
		want[n] = true
	}
	names := make([]string, 0, len(c.DBs))
	for n := range c.DBs {
		names = append(names, n)
	}
	sort.Strings(names)
	for n := range want {
		if c.DBs[n] == nil {
			return Errorf(http.StatusNotFound, "Database %s does not exist on instance %s.", n, src)
		}
	}
	dir := s.msChainDir(src)
	stopAt := at.UTC().Format("2006-01-02T15:04:05.000")
	for _, db := range names {
		if len(want) > 0 && !want[db] {
			continue
		}
		dc := c.DBs[db]
		if dc.Dropped != nil && !at.Before(*dc.Dropped) {
			continue
		}
		bi := -1
		for i, f := range dc.Files {
			if f.Kind == "FULL" && !f.End.After(at) {
				bi = i
			}
		}
		if bi < 0 {
			continue
		}
		steps := []msChainFile{dc.Files[bi]}
		for _, f := range dc.Files[bi+1:] {
			if f.Kind != "LOG" {
				continue
			}
			steps = append(steps, f)
			if !f.End.Before(at) {
				break
			}
		}
		for i, f := range steps {
			o := BAKRestore{Kind: "TLOG", NoRecovery: true, StopAt: stopAt}
			if i == 0 {
				o = BAKRestore{Kind: "FULL", Replace: true, NoRecovery: true}
			}
			p := msScratchFile("pitr", i)
			in, err := os.Open(filepath.Join(dir, filepath.FromSlash(f.File)))
			if err != nil {
				return err
			}
			err = files.WriteServerFile(ctx, server, p, in)
			_ = in.Close()
			if err == nil {
				err = m.RestoreDatabase(ctx, db, p, o)
			}
			_ = files.RemoveServerFile(context.Background(), server, p)
			if err != nil {
				return fmt.Errorf("restore %s to %s: %w", db, stopAt, err)
			}
		}
		if err := m.RestoreDatabase(ctx, db, "", BAKRestore{RecoveryOnly: true}); err != nil {
			return fmt.Errorf("recover %s: %w", db, err)
		}
	}
	logins, err := sm.Logins(ctx)
	if err != nil {
		return err
	}
	if err := m.ReplaceLogins(ctx, logins); err != nil {
		return err
	}
	return m.Setup(ctx, spec.RootPassword, spec.Flags)
}

// msLogTick runs a cycle of each SQL Server primary that keeps its log:
// one with read replicas each tick, one with point-in-time recovery only
// each minute (every is how many ticks make a minute; the tick n).
func (s *Server) msLogTick(n, every int) {
	if s.writes == nil || s.backups == nil {
		return
	}
	var due []string
	s.emu.RLock()
	for name, c := range s.writes.byName {
		if !s.msKeepsLogLocked(c.spec) || c.state != "RUNNABLE" {
			continue
		}
		if len(s.replicaNamesLocked(c.spec.Project, name)) > 0 || n%every == 0 {
			due = append(due, name)
		}
	}
	s.emu.RUnlock()
	sort.Strings(due)
	for _, name := range due {
		ctx, cancel := context.WithTimeout(s.lifetime(), engineTimeout*4)
		err := s.msLogCycle(ctx, name, false)
		cancel()
		s.mslog.mu.Lock()
		if s.mslog.errs == nil {
			s.mslog.errs = map[string]string{}
		}
		if err != nil {
			s.mslog.errs[name] = err.Error()
		} else {
			delete(s.mslog.errs, name)
		}
		s.mslog.mu.Unlock()
	}
}

// msShipInterval is how often a SQL Server primary with read replicas
// backs up its log and ships it.
var msShipInterval = 10 * time.Second

func (s *Server) msLogLoop(stop <-chan struct{}) {
	t := time.NewTicker(msShipInterval)
	defer t.Stop()
	every := int(time.Minute / msShipInterval)
	if every < 1 {
		every = 1
	}
	for n := 1; ; n++ {
		select {
		case <-stop:
			return
		case <-t.C:
			s.msLogTick(n, every)
		}
	}
}

// --- The statements, on a real server.

// PrepareLogChain puts db in the full recovery model, which a log backup
// needs; it is Cloud SQL's for every database
// (docs.cloud.google.com/sql/docs/sqlserver/backup-recovery/pitr).
func (m *SQLServer) PrepareLogChain(ctx context.Context, db string) error {
	return m.exec(ctx, "IF (SELECT recovery_model_desc FROM sys.databases WHERE name = "+msString(db)+") <> N'FULL' ALTER DATABASE "+
		msIdent(db)+" SET RECOVERY FULL")
}

// BackupLogStatement is the BACKUP LOG statement that writes db's log to
// path.
func BackupLogStatement(db, path string, o BAKLog) string {
	with := []string{"FORMAT", "INIT", "CHECKSUM"}
	if o.NoRecovery {
		with = append(with, "NORECOVERY")
	}
	return "BACKUP LOG " + msIdent(db) + " TO DISK = " + msString(path) + " WITH " + strings.Join(with, ", ")
}

func (m *SQLServer) BackupLog(ctx context.Context, db, path string, o BAKLog) error {
	return m.longExec(ctx, BackupLogStatement(db, path, o))
}

// ServerTime is the server's clock, in UTC.
func (m *SQLServer) ServerTime(ctx context.Context) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return time.Time{}, err
	}
	defer db.Close()
	var t time.Time
	if err := db.QueryRowContext(ctx, "SELECT SYSUTCDATETIME()").Scan(&t); err != nil {
		return time.Time{}, msError(err)
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC), nil
}

// killSessionsStatement ends every other session using db, which a
// RESTORE needs the database to itself for.
func killSessionsStatement(db string) string {
	return "DECLARE @k nvarchar(max) = N''; SELECT @k = @k + N'KILL ' + CAST(session_id AS nvarchar(12)) + N'; ' " +
		"FROM sys.dm_exec_sessions WHERE database_id = DB_ID(" + msString(db) + ") AND session_id <> @@SPID; EXEC (@k)"
}

// msIneligibleQuery names the user databases that keep an instance from
// having a read replica: Cloud SQL's list, "single-user, offline,
// read-only, auto-close, a distribution database, using push
// transactional replication, or a database snapshot"
// (replication/create-replica, read 2026-11-28).
const msIneligibleQuery = `SELECT name + N': ' + CASE
	WHEN source_database_id IS NOT NULL THEN N'a database snapshot'
	WHEN user_access_desc = N'SINGLE_USER' THEN N'single-user'
	WHEN state_desc <> N'ONLINE' THEN LOWER(state_desc)
	WHEN is_read_only = 1 THEN N'read-only'
	WHEN is_auto_close_on = 1 THEN N'auto-close'
	WHEN is_distributor = 1 THEN N'a distribution database'
	ELSE N'published for transactional replication' END
	FROM sys.databases WHERE database_id > 4 AND (source_database_id IS NOT NULL OR user_access_desc = N'SINGLE_USER'
	OR state_desc <> N'ONLINE' OR is_read_only = 1 OR is_auto_close_on = 1 OR is_distributor = 1 OR is_published = 1)
	ORDER BY name`

func (m *SQLServer) ReplicaIneligible(ctx context.Context) ([]string, error) {
	rows, err := m.queryColumns(ctx, msIneligibleQuery, "")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		out = append(out, r[0])
	}
	return out, nil
}

// msNoBackupErr is Cloud SQL's answer when there is nothing to recover
// from yet: "HTTP Error 400: Successful backup required for carrying out
// the operation was not found." (backup-recovery/pitr, read 2026-11-28).
func msNoBackupErr() error {
	return Errorf(http.StatusBadRequest, "Successful backup required for carrying out the operation was not found.")
}

// msPITRUnavailable is why a SQL Server instance cannot be recovered to a
// point in time, or nil.
func (s *Server) msPITRUnavailable(e Engine) error {
	if s.backups == nil {
		return unimplemented("point-in-time recovery", "this server was started without a backup store (docs/cloudsql.md)")
	}
	if _, ok := s.pitrSpec(e.Instance()); !ok {
		return Errorf(http.StatusBadRequest, "Invalid request: point-in-time recovery is not enabled on instance %s "+
			"(settings.backupConfiguration.pointInTimeRecoveryEnabled).", e.Instance())
	}
	return nil
}

// msSweep prunes each SQL Server instance's log chain to its retention
// window, as the clock moves.
func (s *Server) msSweep() {
	if s.writes == nil || s.backups == nil {
		return
	}
	var specs []Spec
	s.emu.RLock()
	for _, c := range s.writes.byName {
		if IsSQLServer(c.spec.DatabaseVersion) && c.spec.PITREnabled() && c.spec.MasterInstanceName == "" {
			specs = append(specs, c.spec)
		}
	}
	s.emu.RUnlock()
	for _, spec := range specs {
		s.mslog.mu.Lock()
		if c, err := s.loadMSChain(spec.Name); err == nil && c != nil {
			s.msPrune(c, spec)
			_ = s.saveMSChain(c)
		}
		s.mslog.mu.Unlock()
	}
}
