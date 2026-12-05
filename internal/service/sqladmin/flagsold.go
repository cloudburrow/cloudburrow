package sqladmin

// flags.list for PostgreSQL 9.6 to 12 (#1524 round 5).
//
// Google's "Supported flags" table (https://docs.cloud.google.com/sql/docs/postgres/flags,
// re-read 2026-12-03) still carries its notes for these versions ("Supported in
// PostgreSQL 10 and later", "11 and later", "12 and later", "Supported only in
// PostgreSQL 9.6", "supported only until PostgreSQL 9.6"), and the extensions
// page (https://docs.cloud.google.com/sql/docs/postgres/extensions, re-read
// 2026-12-03) says which versions run each extension (pg_cron 10 and later,
// pg_squeeze 11 and later, pgvector 11 and later, pgAudit 1.1.4 to 1.4.2 on
// 9.6 to 12, the others every version). The table gives no note for the server
// parameters PostgreSQL itself added in 10 to 13, as it did not for the ones
// added in 14 to 18 (flagsdata.go, pgFrom): which major version first has a
// parameter is PostgreSQL's own, read from guc.c of REL9_6_STABLE,
// REL_10_STABLE, REL_11_STABLE and REL_12_STABLE (postgres/postgres, fetched
// 2026-12-03). So a flag of the PostgreSQL 13 table applies to an older
// version when that version's server has the parameter (pgCoreSince) or runs
// the extension (pgDottedSince), and Google's note does not exclude it.

import "strings"

// oldPGVersions are the versions below flagsdata.go's pgFirst, ascending,
// with the rank pgRank gives them.
var oldPGVersions = []string{"POSTGRES_9_6", "POSTGRES_10", "POSTGRES_11", "POSTGRES_12"}

func pgRank(version string) int {
	switch version {
	case "POSTGRES_9_6":
		return 9
	case "POSTGRES_10":
		return 10
	case "POSTGRES_11":
		return 11
	case "POSTGRES_12":
		return 12
	}
	return 0
}

// pgCoreSince is the first major version whose server has the parameter, for
// the table's server parameters that 9.6 lacks (13: none before pgFirst).
// Every other server parameter of the table is in 9.6's guc.c.
var pgCoreSince = map[string]int{
	"autovacuum_vacuum_insert_scale_factor": 13,
	"autovacuum_vacuum_insert_threshold":    13,
	"enable_gathermerge":                    10,
	"enable_incremental_sort":               13,
	"enable_parallel_append":                11,
	"enable_parallel_hash":                  11,
	"enable_partition_pruning":              11,
	"enable_partitionwise_aggregate":        11,
	"enable_partitionwise_join":             11,
	"hash_mem_multiplier":                   13,
	"log_parameter_max_length":              13,
	"log_parameter_max_length_on_error":     13,
	"logical_decoding_work_mem":             13,
	"maintenance_io_concurrency":            13,
	"max_logical_replication_workers":       10,
	"max_parallel_maintenance_workers":      11,
	"max_parallel_workers":                  10,
	"max_pred_locks_per_page":               10,
	"max_pred_locks_per_relation":           10,
	"max_slot_wal_keep_size":                13,
	"max_sync_workers_per_subscription":     10,
	"min_parallel_index_scan_size":          10,
	"min_parallel_table_scan_size":          10,
	"plan_cache_mode":                       12,
	"ssl_min_protocol_version":              12,
}

// pgDottedSince is Google's notes for the extension and Cloud SQL flags
// (flags page) and the extensions' versions (extensions page), by flag name
// or by prefix ending in ".".
var pgDottedSince = map[string]int{
	"auto_explain.log_level":            12, // "Supported in PostgreSQL 12 and later."
	"auto_explain.log_settings":         12,
	"auto_explain.log_wal":              13,
	"pg_stat_statements.track_planning": 13,
	"cron.":                             10, // pg_cron: "PostgreSQL versions 10 and later"
	"cloudsql.enable_pg_cron":           10,
	"squeeze.":                          11, // pg_squeeze: "PostgreSQL 11 uses version 1.5"
	"cloudsql.enable_pg_squeeze":        11,
	"ivfflat.":                          11, // pgvector: "PostgreSQL version 11 supports up to version 0.5.1"
	"hnsw.":                             11,
	"pg_textsearch.":                    17,
	"cloudsql.enable_pg_textsearch":     17,
	// Vertex AI integration (#2420): PostgreSQL 12 and later, as
	// flagsdata.go's pgFrom(12) for them says.
	"google_ml_integration.":                12,
	"cloudsql.enable_google_ml_integration": 12,
}

// oldOnlyFlags are the table's flags of 9.6 alone.
var oldOnlyFlags = []flagDef{
	// "Supported only in PostgreSQL 9.6." Unit is 8 KB.
	{Name: "min_parallel_relation_size", Type: "INTEGER", AppliesTo: []string{"POSTGRES_9_6"}, MinValue: i64(0), MaxValue: i64(715827882)},
	// "This flag is supported only until PostgreSQL 9.6 for Cloud SQL."
	{Name: "replacement_sort_tuples", Type: "INTEGER", AppliesTo: []string{"POSTGRES_9_6"}, MinValue: i64(0), MaxValue: i64(maxInt32)},
}

// pgOldApplies is whether a flag of the PostgreSQL 13 table applies to an
// older version.
func pgOldApplies(name, version string) bool {
	r := pgRank(version)
	if r == 0 {
		return false
	}
	if !strings.Contains(name, ".") {
		since, ok := pgCoreSince[name]
		return !ok || since <= r
	}
	if since, ok := pgDottedSince[name]; ok {
		return since <= r
	}
	for p, since := range pgDottedSince {
		if strings.HasSuffix(p, ".") && strings.HasPrefix(name, p) {
			return since <= r
		}
	}
	return true
}

// withOldPG is f's AppliesTo with the older versions it applies to first.
func withOldPG(f flagDef) []string {
	if !containsString(f.AppliesTo, "POSTGRES_13") {
		return f.AppliesTo
	}
	var out []string
	for _, v := range oldPGVersions {
		if pgOldApplies(f.Name, v) {
			out = append(out, v)
		}
	}
	return append(out, f.AppliesTo...)
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
