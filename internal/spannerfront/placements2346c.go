package spannerfront

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Geo-partitioning, round 3 (#2346): backups and restores of a database with
// placements, and the automatically-managed root placement table. Google's
// Geo-partitioning overview, "Backup and restore"
// (<https://docs.cloud.google.com/spanner/docs/geo-partitioning>, re-read
// 2026-12-02):
//   - "You can't delete the instance partition if you use it in a backup":
//     a backup lists the partitions its database's placements use in
//     Backup.instance_partitions ("the instance partition(s) that the
//     database had footprint in at the backup's version_time"), and
//     DeleteInstancePartition is refused while a backup lists the partition.
//   - "The destination instance must use the same instance partition names
//     as the original backup" and "Each instance partition in the
//     destination instance must use the same instance configuration as the
//     original backup": RestoreDatabase checks both. A partition's
//     configuration can't change, so the original's is the source
//     partition's, which can't be deleted while the backup lists it.
//
// A placement's read_lease_regions, which the front keeps (placements2346.go),
// is in a backup's schema and is restored with it; the automatically-managed
// root placement table (emulator patch 0007) is created again by its
// database option when a restore runs the schema, with its rows, so its rows
// are not copied (the emulator refuses writes to it).
//
// UNVERIFIED (re-read 2026-12-02): Google documents the rules, not the codes or
// messages of their refusals; a partition in use is refused
// FAILED_PRECONDITION as the placement case is, a restore into an instance
// without the partitions FAILED_PRECONDITION.

var rootPlacementOptionRe = regexp.MustCompile(`(?is)\bauto_managed_root_placement_table_name\s*(?:=|\bTO\b)\s*['"]([^'"]+)['"]`)

// rootPlacementTableOf is the automatically-managed root placement table a
// database's DDL sets, "" if none.
func rootPlacementTableOf(ddl []string) string {
	for _, st := range ddl {
		if !alterDatabaseRe.MatchString(st) {
			continue
		}
		if m := rootPlacementOptionRe.FindStringSubmatch(st); m != nil {
			return m[1]
		}
	}
	return ""
}

var alterDatabaseRe = regexp.MustCompile(`(?is)^\s*ALTER\s+DATABASE\b`)

// partitionsOfDDL are the instance partition IDs a database's placements
// use, in order, each once.
func partitionsOfDDL(ddl []string) []string {
	var out []string
	for _, p := range placementsFromDDL(ddl) {
		for _, o := range p.options {
			if o[0] == "instance_partition" && o[1] != "" && !slices.Contains(out, o[1]) {
				out = append(out, o[1])
			}
		}
	}
	return out
}

// backupPartitions is Backup.instance_partitions of a backup of a database
// of instance whose DDL is ddl.
func backupPartitions(instance string, ddl []string) []*databasepb.BackupInstancePartition {
	var out []*databasepb.BackupInstancePartition
	for _, id := range partitionsOfDDL(ddl) {
		out = append(out, &databasepb.BackupInstancePartition{InstancePartition: instance + "/instancePartitions/" + id})
	}
	return out
}

// partitionBackedUp is the first backup, by ID, that lists partition, ""
// if none.
func (s *Instances) partitionBackedUp(partition string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireBackups()
	var names []string
	for name, b := range s.backups {
		for _, p := range b.pb.GetInstancePartitions() {
			if p.GetInstancePartition() == partition {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return names[0][strings.LastIndex(names[0], "/")+1:]
}

// checkRestorePartitions refuses restoring b into instance unless instance
// has each of b's instance partitions, by name, in the same configuration.
func (s *Instances) checkRestorePartitions(ctx context.Context, instance string, b *databasepb.Backup) error {
	for _, bp := range b.GetInstancePartitions() {
		src := bp.GetInstancePartition()
		id := src[strings.LastIndex(src, "/")+1:]
		dst, err := s.GetInstancePartition(ctx, &instancepb.GetInstancePartitionRequest{Name: instance + "/instancePartitions/" + id})
		if status.Code(err) == codes.NotFound {
			return status.Errorf(codes.FailedPrecondition, "RestoreDatabase: backup %s is stored in instance partition %s; the destination instance %s must have an instance partition with the same name, and has none.",
				b.GetName(), id, instance)
		}
		if err != nil {
			return err
		}
		if src == dst.GetName() {
			continue
		}
		orig, err := s.GetInstancePartition(ctx, &instancepb.GetInstancePartitionRequest{Name: src})
		if err != nil {
			continue // the source instance is gone: only the name can be checked
		}
		if orig.GetConfig() != dst.GetConfig() {
			return status.Errorf(codes.FailedPrecondition, "RestoreDatabase: instance partition %s of the destination instance %s uses configuration %s; backup %s's uses %s, and they must be the same.",
				id, instance, dst.GetConfig(), b.GetName(), orig.GetConfig())
		}
	}
	return nil
}
