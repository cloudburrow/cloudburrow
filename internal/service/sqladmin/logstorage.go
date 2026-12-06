package sqladmin

// Transaction log storage (#2422). An instance with point-in-time recovery
// keeps its log on the server's volume beside its data, Cloud SQL's DISK
// state (pitr.go). instances.patch with switchTransactionLogsToCloudStorageEnabled
// true, alone in the request, switches it to the backup store, Cloud
// SQL's Cloud Storage: "As soon as you start the switch, transaction logs
// start accruing in Cloud Storage", the switch "takes approximately the
// duration of the transaction log retention period (days) to complete",
// and once switched "Cloud SQL uses transaction logs from Cloud Storage for
// PITR" (configure-pitr, "Switch transaction log storage to Cloud
// Storage", MySQL and PostgreSQL, read 2026-12-03).
//
// Here a switched instance's closed log files are shipped into
// <backup store>/transaction-logs/<instance> each sweep (each minute),
// after each base, and before each recovery: PostgreSQL's archived WAL
// segments are moved there (the volume's archive becomes a spool), MySQL's
// closed binary logs are copied there ("For replication purposes, Cloud
// SQL still retains copies of binary logs on disk"). A recovery then reads
// the log from the store: PostgreSQL's restore_command and MySQL's replay
// both take the files shipped there. The state is SWITCHING_TO_CLOUD_STORAGE
// until the retention window, transactionLogRetentionDays on the retention
// clock (pitr.go's Advance), has passed the switch, then
// SWITCHED_TO_CLOUD_STORAGE.
//
// Enterprise Plus (#2550): "All Cloud SQL Enterprise Plus edition instances
// store their binary logs [write-ahead logs] used for PITR in Cloud
// Storage" (backup-recovery/restore, MySQL and PostgreSQL, read
// 2026-12-05). So an Enterprise Plus instance, made by instances.insert,
// clone or a restore to a new instance, is CLOUD_STORAGE from the start,
// with no DISK phase: its log is shipped to the store as a switched
// instance's is. And "If you upgrade a Cloud SQL Enterprise edition
// instance to Cloud SQL Enterprise Plus edition, then the upgrade process
// switches the log storage location to Cloud Storage automatically"
// (configure-pitr, read 2026-12-05): an Enterprise instance whose log is
// on disk goes through SWITCHING_TO_CLOUD_STORAGE to
// SWITCHED_TO_CLOUD_STORAGE, as with the switch, when instances.patch
// moves it to ENTERPRISE_PLUS; one without the log, or whose log is
// turned on in the same patch, has nothing on disk and is CLOUD_STORAGE.
// UNVERIFIED (re-read 2026-12-05, https://docs.cloud.google.com/sql/docs/mysql/backup-recovery/configure-pitr):
// which states an upgraded instance shows (Google documents only that the
// upgrade switches the location); the switch's are taken. Downgrading to
// Enterprise leaves the log in Cloud Storage: logs are never moved back
// to disk.
//
// Enterprise instances stay DISK here. Google's Enterprise instances
// created with PITR since 2023-08-11 (MySQL) or 2023-01-09 (PostgreSQL)
// store their log in Cloud Storage too, and only older ones are DISK
// (restore, read 2026-12-05); a local instance has no creation date
// before those, so the Enterprise edition stands for the older instances,
// which keeps the switch and the upgrade's automatic switch reachable.

import (
	"context"
	"net/http"
	"path/filepath"
	"time"
)

// Cloud SQL's transactionalLogStorageState values.
const (
	logStorageDisk      = "DISK"
	logStorageSwitching = "SWITCHING_TO_CLOUD_STORAGE"
	logStorageSwitched  = "SWITCHED_TO_CLOUD_STORAGE"
	logStorageCloud     = "CLOUD_STORAGE"
)

// switchLogsField is the instance's input-only switch.
const switchLogsField = "switchTransactionLogsToCloudStorageEnabled"

// LogShipper is a PITRDumper that can ship a server's closed transaction
// log files into a directory of the backup store and recover from there.
type LogShipper interface {
	// ShipLogs copies t's closed log files that dir lacks into dir;
	// PostgreSQL's are then removed from the server's volume.
	ShipLogs(ctx context.Context, t DumpTarget, dir string) error
}

// logStoreDir is where instance's shipped log is kept.
func (s *Server) logStoreDir(instance string) string {
	return filepath.Join(s.backups.dir, "transaction-logs", instance)
}

// logStorageState is spec's transactionalLogStorageState: unset without
// point-in-time recovery, DISK until switched.
func (s *Server) logStorageState(spec Spec) string {
	if !spec.PITREnabled() || IsSQLServer(spec.DatabaseVersion) {
		return ""
	}
	switch spec.LogStorage {
	case "":
		return logStorageDisk
	case logStorageSwitching:
		at, err := time.Parse(time.RFC3339Nano, spec.LogSwitchTime)
		if err == nil && s.retentionStart(spec).After(at) {
			return logStorageSwitched
		}
		return logStorageSwitching
	}
	return spec.LogStorage
}

// settleLogStorage sets an Enterprise Plus instance's log storage to
// Cloud Storage when nothing else has set it (#2550); SQL Server has no
// such state.
func (sp *Spec) settleLogStorage() {
	if sp.LogStorage == "" && !IsSQLServer(sp.DatabaseVersion) && editionOf(*sp) == "ENTERPRISE_PLUS" {
		sp.LogStorage = logStorageCloud
	}
}

// editionLogStorage is the upgrade's automatic switch (#2550): next, prev
// patched, moves to Cloud Storage when the patch takes prev from
// Enterprise to Enterprise Plus. A log on disk starts switching at, and
// the sweep (and each recovery) ships it from then on, as after the
// switch.
func (next *Spec) editionLogStorage(prev Spec, at time.Time) {
	if next.LogStorage != "" || IsSQLServer(next.DatabaseVersion) || editionOf(prev) == "ENTERPRISE_PLUS" ||
		editionOf(*next) != "ENTERPRISE_PLUS" {
		return
	}
	if prev.PITREnabled() && next.PITREnabled() && prev.MasterInstanceName == "" {
		next.LogStorage, next.LogSwitchTime = logStorageSwitching, at.UTC().Format(time.RFC3339Nano)
		return
	}
	next.LogStorage = logStorageCloud
}

// switchRequested is whether body asks for the switch: the field set to
// true. false, Cloud SQL's default, asks for nothing.
func switchRequested(body map[string]any) (asked, on bool) {
	v, ok := body[switchLogsField]
	if !ok || v == nil {
		return false, false
	}
	b, _ := v.(bool)
	return true, b
}

// switchOnInsert refuses the switch in instances.insert: a new instance
// has no log on disk to switch, and configure-pitr documents it only for
// instances.patch.
func switchOnInsert(body map[string]any) error {
	if _, on := switchRequested(body); on {
		return Errorf(http.StatusBadRequest, "Invalid request: %s applies to instances.patch on an instance whose "+
			"transaction logs used for PITR are stored on disk, not to instances.insert.", switchLogsField)
	}
	return nil
}

// switchLogs is instances.patch (or update) with the switch, refused as
// configure-pitr's troubleshooting table says.
func (s *Server) switchLogs(base, project, name string, c *created, body map[string]any) (any, error) {
	for k := range body {
		// gcloud sends an empty settings object with the switch.
		if v := body[k]; k != switchLogsField && k != "name" && k != "project" && k != "kind" && !notSet(v) {
			// "You can't make additional updates to the instance in the
			// same request."
			return nil, Errorf(http.StatusBadRequest, "Invalid request: %s can't be combined with other updates to the "+
				"instance (%s) in the same request.", switchLogsField, k)
		}
	}
	s.emu.Lock()
	spec := c.spec
	switch {
	case IsSQLServer(spec.DatabaseVersion):
		s.emu.Unlock()
		return nil, Errorf(http.StatusBadRequest, "Switching the storage location of the transaction logs used for PITR is "+
			"not supported for instances with database type %s.", spec.DatabaseVersion)
	case spec.MasterInstanceName != "":
		s.emu.Unlock()
		return nil, Errorf(http.StatusBadRequest, "This command is not supported on replica instances. Run the command on "+
			"the primary instance instead.")
	case !spec.PITREnabled():
		s.emu.Unlock()
		eng := "PostgreSQL"
		if spec.MySQL() {
			eng = "MySQL"
		}
		return nil, Errorf(http.StatusBadRequest, "%s transactional logging is not enabled on this instance.", eng)
	}
	switch s.logStorageState(spec) {
	case logStorageSwitching:
		s.emu.Unlock()
		return nil, Errorf(http.StatusBadRequest, "The instance is already switching transaction logs used for PITR from disk to Cloud Storage.")
	case logStorageSwitched, logStorageCloud:
		s.emu.Unlock()
		return nil, Errorf(http.StatusBadRequest, "This instance is already storing transaction logs used for PITR in Cloud Storage")
	}
	if c.state != "RUNNABLE" {
		st := c.state
		s.emu.Unlock()
		return nil, Errorf(http.StatusConflict, "Operation failed because another operation was already in progress (the instance is %s).", st)
	}
	if _, ok := s.pitr().(LogShipper); !ok {
		s.emu.Unlock()
		return nil, unimplemented("switching transaction logs to the backup store", "this server's backup store cannot ship a transaction log")
	}
	// On the servers' clock, as retentionStart is: the log written after
	// it ages from now, whatever the retention clock was advanced by before.
	spec.LogStorage, spec.LogSwitchTime = logStorageSwitching, time.Now().UTC().Format(time.RFC3339Nano)
	c.spec = spec
	err := s.saveLocked()
	s.emu.Unlock()
	if err != nil {
		return nil, err
	}
	op := s.pending(base, project, name, "UPDATE")
	// No downtime: the log starts accruing in the store at once.
	s.goOperation(op["name"].(string), func() { s.finish(op["name"].(string), s.shipLogs(name)) })
	return op, nil
}

// shipLogs ships a switched instance's closed log into the store; it is a
// no-op for any other.
func (s *Server) shipLogs(name string) error {
	spec, ok := s.pitrSpec(name)
	if !ok || spec.LogStorage == "" {
		return nil
	}
	sh, ok := s.pitr().(LogShipper)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.lifetime(), startTimeout)
	defer cancel()
	return sh.ShipLogs(ctx, s.pitrTarget(name, spec), s.logStoreDir(name))
}

// pitrTarget is a created instance's DumpTarget, with its log store once
// switched.
func (s *Server) pitrTarget(name string, spec Spec) DumpTarget {
	t := DumpTarget{Instance: name, MySQL: spec.MySQL(), Created: true, Version: spec.DatabaseVersion}
	if spec.LogStorage != "" && s.backups != nil {
		t.LogStore = s.logStoreDir(name)
	}
	return t
}
