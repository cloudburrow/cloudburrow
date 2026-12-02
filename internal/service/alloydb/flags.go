package alloydb

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

var kmsKeyRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/keyRings/[^/]+/cryptoKeys/[^/]+$`)

// flag is one supported database flag: its type, bounds or values, and
// whether a change restarts the server.
type flag struct {
	name     string
	typ      alloydbpb.SupportedDatabaseFlag_ValueType
	min, max int64
	values   []string
	restart  bool
	multi    bool
	// since is the first major version that has the flag, unset for
	// every version (#2291).
	since alloydbpb.DatabaseVersion
}

// from is f available from version on.
func (f flag) from(version alloydbpb.DatabaseVersion) flag {
	f.since = version
	return f
}

// listFlag is a flag whose value is a comma-separated list of values.
func listFlag(name string, restart bool, values ...string) flag {
	return flag{name: name, typ: alloydbpb.SupportedDatabaseFlag_STRING, values: values, restart: restart, multi: true}
}

// allVersions are the major versions of AlloyDB's flags.
var allVersions = []alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_POSTGRES_14, alloydbpb.DatabaseVersion_POSTGRES_15,
	alloydbpb.DatabaseVersion_POSTGRES_16, alloydbpb.DatabaseVersion_POSTGRES_17, alloydbpb.DatabaseVersion_POSTGRES_18}

// versions are the major versions that have f.
func (f flag) versions() []alloydbpb.DatabaseVersion {
	var out []alloydbpb.DatabaseVersion
	for _, v := range allVersions {
		if v >= f.since {
			out = append(out, v)
		}
	}
	return out
}

// sinceLabel is "PostgreSQL 16 or later", as the flags page notes it.
func sinceLabel(v alloydbpb.DatabaseVersion) string {
	return "PostgreSQL " + strings.TrimPrefix(v.String(), "POSTGRES_") + " or later"
}

func intFlag(name string, min, max int64, restart bool) flag {
	return flag{name: name, typ: alloydbpb.SupportedDatabaseFlag_INTEGER, min: min, max: max, restart: restart}
}

func enumFlag(name string, restart bool, values ...string) flag {
	return flag{name: name, typ: alloydbpb.SupportedDatabaseFlag_STRING, values: values, restart: restart}
}

func strFlag(name string, restart, multi bool) flag {
	return flag{name: name, typ: alloydbpb.SupportedDatabaseFlag_STRING, restart: restart, multi: multi}
}

var onOff = []string{"on", "off"}

// scheduleFlags are the flags whose value is a schedule: 'EVERY N HOURS'
// or 'EVERY N DAYS' (reference/columnar-engine-flags,
// reference/index-advisor-flags), empty for the default.
var scheduleFlags = map[string]bool{
	"google_columnar_engine.auto_columnarization_schedule": true,
	"google_db_advisor.auto_advisor_schedule":              true,
}

var scheduleRE = regexp.MustCompile(`(?i)^'?\s*EVERY\s+([0-9]+)\s+(HOURS?|DAYS?)\s*'?$`)

// validSchedule is whether v is a schedule flag's value; the server reads
// the same forms (google_columnar_engine's parse_schedule).
func validSchedule(v string) bool {
	if strings.TrimSpace(v) == "" {
		return true
	}
	m := scheduleRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return err == nil && n > 0 && n <= 2147483647
}

// mlFloatFlags are the decimal flags and their bounds:
// google_ml_integration's (reference/model-endpoint) and others'.
var mlFloatFlags = map[string][2]float64{
	"google_ml_integration.proxy_models_f1_score_threshold":  {0, 1},
	"google_ml_integration.proxy_models_sampling_percentage": {0.1, 100},
	// auto_explain's (#2311 round 5), PostgreSQL's bounds.
	"auto_explain.sample_rate": {0, 1},
	// PostgreSQL 18's, its bounds (#2291).
	"vacuum_max_eager_freeze_failure_rate": {0, 1},
}

// The flags page's versioned PostgreSQL settings (#2291): those it notes
// "(PostgreSQL 16 or later)", "17 or later" and "18 or later"
// (docs.cloud.google.com/alloydb/docs/reference/database-flags, re-read
// 2026-11-29), with its Instance restarts column, and io_method's "Only
// sync and worker are supported". The page gives no types or bounds:
// they are PostgreSQL's own (guc_tables.c of each release), which the
// server would refuse to start beyond. A flag is refused on a cluster of an
// older version, whose server has no such setting.
var (
	pg16 = alloydbpb.DatabaseVersion_POSTGRES_16
	pg17 = alloydbpb.DatabaseVersion_POSTGRES_17
	pg18 = alloydbpb.DatabaseVersion_POSTGRES_18
)

var versionedFlags = []flag{
	listFlag("createrole_self_grant", false, "set", "inherit").from(pg16),
	listFlag("debug_io_direct", false, "data", "wal", "wal_init").from(pg16),
	enumFlag("debug_logical_replication_streaming", false, "buffered", "immediate").from(pg16),
	enumFlag("enable_presorted_aggregate", false, onOff...).from(pg16),
	enumFlag("gss_accept_delegation", false, onOff...).from(pg16),
	enumFlag("icu_validation_level", false, "disabled", "debug5", "debug4", "debug3", "debug2", "debug1", "log", "notice", "warning", "error").from(pg16),
	intFlag("max_parallel_apply_workers_per_subscription", 0, 1024, false).from(pg16),
	intFlag("reserved_connections", 0, 262143, true).from(pg16),
	intFlag("scram_iterations", 1, 2147483647, false).from(pg16),
	enumFlag("send_abort_for_crash", false, onOff...).from(pg16),
	enumFlag("send_abort_for_kill", false, onOff...).from(pg16),
	intFlag("vacuum_buffer_usage_limit", 0, 16777216, false).from(pg16),
	enumFlag("allow_alter_system", false, onOff...).from(pg17),
	// vector_assist's (#2317 round 4; reference/alloydb-flags, read
	// 2026-12-02: on by default, no restart). vector_assist is PostgreSQL
	// 17 and later's (ai/vector-assist-overview).
	enumFlag("vector_assist.enabled", false, onOff...).from(pg17),
	intFlag("commit_timestamp_buffers", 0, 131072, true).from(pg17),
	enumFlag("enable_group_by_reordering", false, onOff...).from(pg17),
	enumFlag("event_triggers", false, onOff...).from(pg17),
	intFlag("max_notify_queue_pages", 64, 2147483647, true).from(pg17),
	intFlag("multixact_member_buffers", 16, 131072, true).from(pg17),
	intFlag("notify_buffers", 16, 131072, true).from(pg17),
	intFlag("serializable_buffers", 16, 131072, true).from(pg17),
	intFlag("subtransaction_buffers", 0, 131072, true).from(pg17),
	enumFlag("trace_connection_negotiation", true, onOff...).from(pg17),
	intFlag("transaction_buffers", 0, 131072, true).from(pg17),
	intFlag("transaction_timeout", 0, 2147483647, false).from(pg17),
	intFlag("autovacuum_vacuum_max_threshold", -1, 2147483647, false).from(pg18),
	intFlag("autovacuum_worker_slots", 1, 262143, true).from(pg18),
	enumFlag("enable_distinct_reordering", false, onOff...).from(pg18),
	enumFlag("enable_self_join_elimination", false, onOff...).from(pg18),
	enumFlag("file_copy_method", false, "copy", "clone").from(pg18),
	intFlag("io_max_combine_limit", 1, 128, true).from(pg18),
	intFlag("io_max_concurrency", -1, 1024, true).from(pg18),
	enumFlag("io_method", true, "sync", "worker").from(pg18),
	intFlag("max_active_replication_origins", 0, 262143, true).from(pg18),
	enumFlag("md5_password_warnings", false, onOff...).from(pg18),
	strFlag("ssl_groups", false, false).from(pg18),
	strFlag("ssl_tls13_ciphers", false, false).from(pg18),
	strFlag("vacuum_max_eager_freeze_failure_rate", false, false).from(pg18),
	enumFlag("vacuum_truncate", false, onOff...).from(pg18),
}

func init() { supportedFlags = append(supportedFlags, versionedFlags...) }

// supportedFlags are the database flags of AlloyDB's supported-flags page
// (docs.cloud.google.com/alloydb/docs/reference/database-flags, read
// 2026-11-23) that this instance knows: the PostgreSQL settings the
// server applies, and AlloyDB's own (alloydb.*, google_columnar_engine.*,
// ...), which PostgreSQL keeps as placeholder settings with no effect.
// UNVERIFIED: the bounds the page gives in other units are PostgreSQL's.
// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/reference/rest.)
var supportedFlags = []flag{
	enumFlag("alloydb.enable_pgaudit", true, onOff...),
	enumFlag("alloydb.enable_pg_cron", true, onOff...),
	enumFlag("alloydb.enable_pg_hint_plan", true, onOff...),
	enumFlag("alloydb.enable_auto_explain", true, onOff...),
	// The extensions page's flags (#2311): anon, pg_bigm and
	// pg_wait_sampling restart the instance, pg_squeeze does not
	// (reference/database-flags, read 2026-11-30).
	enumFlag("alloydb.enable_anon", true, onOff...),
	enumFlag("alloydb.enable_pg_bigm", true, onOff...),
	enumFlag("alloydb.enable_pg_wait_sampling", true, onOff...),
	enumFlag("alloydb.enable_pg_squeeze", false, onOff...),
	enumFlag("alloydb.iam_authentication", false, onOff...),
	enumFlag("alloydb.logical_decoding", true, onOff...),
	enumFlag("alloydb.enable_pglogical", true, onOff...),
	enumFlag("alloydb.promote_cache_to_main_memory", true, onOff...),
	enumFlag("google_columnar_engine.enabled", true, onOff...),
	intFlag("google_columnar_engine.memory_size_in_mb", 128, 262144, true),
	enumFlag("google_columnar_engine.enable_auto_columnarization", false, onOff...),
	enumFlag("google_db_advisor.enabled", true, onOff...),
	// The columnar engine's, the index advisor's and ScaNN's (#2317 round
	// 3; reference/database-flags, reference/columnar-engine-flags,
	// reference/index-advisor-flags and reference/alloydb-flags, read
	// 2026-12-01). The schedules are 'EVERY N HOURS' or 'EVERY N DAYS'
	// (scheduleFlags).
	strFlag("google_columnar_engine.relations", false, false),
	strFlag("google_columnar_engine.auto_columnarization_schedule", false, false),
	enumFlag("google_columnar_engine.enable_columnar_scan", false, onOff...),
	enumFlag("google_columnar_engine.enable_iceberg_reads", true, onOff...),
	enumFlag("google_columnar_engine.enable_index_caching", false, onOff...),
	enumFlag("google_columnar_engine.enable_virtual_columns_scan", false, onOff...),
	enumFlag("google_columnar_engine.enable_vectorized_join", false, onOff...),
	intFlag("google_columnar_engine.refresh_threshold_percentage", 1, 100, false),
	intFlag("google_columnar_engine.refresh_threshold_scan_count", 0, 2147483647, false),
	intFlag("google_job_scheduler.maintenance_cpu_percentage", 0, 100, false),
	intFlag("google_job_scheduler.max_parallel_workers_per_job", 0, 262143, false),
	intFlag("google_db_advisor.auto_advisor_max_time_in_seconds_per_day", 0, 2147483647, false),
	strFlag("google_db_advisor.auto_advisor_schedule", false, false),
	enumFlag("google_db_advisor.enable_auto_advisor", false, onOff...),
	enumFlag("google_db_advisor.enable_vector_index_advisor", false, onOff...),
	intFlag("google_db_advisor.max_index_width", 1, 2147483647, false),
	intFlag("google_db_advisor.max_num_indexable_columns", 0, 2147483647, false),
	intFlag("google_db_advisor.max_statement_length", 0, 2147483647, false),
	intFlag("google_db_advisor.max_storage_size_in_mb", 0, 2147483647, false),
	enumFlag("google_db_advisor.recommend_indexes_on_partitions", false, onOff...),
	intFlag("google_db_advisor.recommendation_max_time_in_seconds", 0, 2147483647, false),
	intFlag("google_db_advisor.top_k_slowest_statements", 1, 2147483647, false),
	enumFlag("google_db_advisor.enable_ai_tune_sql", false, onOff...),
	strFlag("google_db_advisor.llm_model_id", false, false),
	enumFlag("scann.enable_preview_features", true, onOff...),
	enumFlag("scann.enable_index_with_insufficient_data", false, onOff...),
	enumFlag("scann.enable_index_maintenance", true, onOff...),
	intFlag("scann.max_background_workers", 0, 262143, true),
	// UNVERIFIED: the unit; the page gives "Default 1" and "1 minute", the
	// name seconds, which the server takes (60 by default;
	// re-read 2026-12-01: reference/alloydb-flags).
	intFlag("scann.maintenance_background_naptime_s", 1, 2147483, true),
	intFlag("scann.max_allowed_num_levels", 1, 3, false),
	// Query plan management's (#2317; reference/database-flags, read
	// 2026-12-01): enabled restarts the instance, the others do not.
	enumFlag("google_plan_management.enabled", true, onOff...),
	enumFlag("google_plan_management.enable_track_plans", false, onOff...),
	enumFlag("google_plan_management.enable_steer_plans", false, onOff...),
	// Parameterized secure views' (#2317; reference/alloydb-flags, read
	// 2026-12-01): enabled restarts the instance, the limits do not.
	enumFlag("parameterized_views.enabled", true, onOff...),
	intFlag("parameterized_views.json_results_max_rows", 0, 2147483647, false),
	intFlag("parameterized_views.json_results_max_size", 0, 2147483647, false),
	intFlag("parameterized_views.max_parallel_workers_per_gather", -1, 1024, false),
	intFlag("parameterized_views.statement_timeout", 0, 2147483647, false),
	intFlag("parameterized_views.temp_file_limit", -1, 2147483647, false),
	intFlag("parameterized_views.work_mem", 0, 2147483647, false),
	// google_ml_integration's (#2285; reference/alloydb-flags and
	// reference/model-endpoint, read 2026-11-29), none restarting the
	// server: enable_model_support, enable_ai_query_engine and
	// enable_preview_ai_functions gate the extension's functions; the
	// others are accepted and stored (docs/alloydb.md).
	enumFlag("google_ml_integration.enable_model_support", false, onOff...),
	enumFlag("google_ml_integration.enable_ai_query_engine", false, onOff...),
	enumFlag("google_ml_integration.enable_faster_embedding_generation", false, onOff...),
	enumFlag("google_ml_integration.enable_ai_function_acceleration", false, onOff...),
	enumFlag("google_ml_integration.enable_cost_optimized_ai_functions", false, onOff...),
	enumFlag("google_ml_integration.runtime_accuracy_check", false, onOff...),
	enumFlag("google_ml_integration.enable_forecasting", false, onOff...),
	enumFlag("google_ml_integration.enable_preview_ai_functions", false, onOff...),
	intFlag("google_ml_integration.max_memory_usage_mb", 0, 2147483647, false),
	enumFlag("google_ml_integration.optimized_ml_agent", false, onOff...),
	enumFlag("google_ml_integration.proxy_models_enable_accuracy_check", false, onOff...),
	enumFlag("google_ml_integration.proxy_models_enable_llm_fallback", false, onOff...),
	enumFlag("google_ml_integration.proxy_models_enable_online_training", false, onOff...),
	intFlag("google_ml_integration.proxy_models_training_wait_timeout", 0, 3600, false),
	intFlag("google_ml_integration.proxy_models_retraining_interval_minutes", 0, 2147483647, false),
	intFlag("google_ml_integration.proxy_models_retraining_batch_size", 1, 10000, false),
	strFlag("google_ml_integration.proxy_models_f1_score_threshold", false, false),
	strFlag("google_ml_integration.proxy_models_sampling_percentage", false, false),
	intFlag("google_ml_integration.proxy_models_max_sampling_count", 10, 10000, false),
	enumFlag("password.enforce_complexity", false, onOff...),
	intFlag("password.min_pass_length", 0, 2147483647, false),
	enumFlag("autovacuum", false, onOff...),
	intFlag("autovacuum_max_workers", 1, 262143, true),
	intFlag("autovacuum_naptime", 1, 2147483, false),
	intFlag("checkpoint_timeout", 30, 86400, false),
	strFlag("cron.database_name", true, false),
	intFlag("deadlock_timeout", 1, 2147483647, false),
	intFlag("default_statistics_target", 1, 10000, false),
	intFlag("effective_cache_size", 1, 2147483647, false),
	intFlag("idle_in_transaction_session_timeout", 0, 2147483647, false),
	intFlag("lock_timeout", 0, 2147483647, false),
	enumFlag("log_connections", false, onOff...),
	enumFlag("log_disconnections", false, onOff...),
	enumFlag("log_lock_waits", false, onOff...),
	intFlag("log_min_duration_statement", -1, 2147483647, false),
	enumFlag("log_min_messages", false, "debug5", "debug4", "debug3", "debug2", "debug1", "info", "notice", "warning", "error", "log", "fatal", "panic"),
	enumFlag("log_statement", false, "none", "ddl", "mod", "all"),
	intFlag("log_temp_files", -1, 2147483647, false),
	intFlag("maintenance_work_mem", 1024, 2147483647, false),
	intFlag("max_connections", 14, 262143, true),
	intFlag("max_locks_per_transaction", 10, 2147483647, true),
	intFlag("max_parallel_workers", 0, 1024, false),
	intFlag("max_parallel_workers_per_gather", 0, 1024, false),
	intFlag("max_prepared_transactions", 0, 262143, true),
	intFlag("max_replication_slots", 0, 262143, true),
	intFlag("max_wal_senders", 0, 262143, true),
	intFlag("max_worker_processes", 0, 262143, true),
	// pgAudit's settings (#2278): the eight the flags page lists, none
	// restarting the server (re-read 2026-11-29).
	strFlag("pgaudit.log", false, true),
	enumFlag("pgaudit.log_catalog", false, onOff...),
	enumFlag("pgaudit.log_client", false, onOff...),
	enumFlag("pgaudit.log_level", false, "debug5", "debug4", "debug3", "debug2", "debug1", "info", "notice", "warning", "log"),
	enumFlag("pgaudit.log_parameter", false, onOff...),
	enumFlag("pgaudit.log_relation", false, onOff...),
	enumFlag("pgaudit.log_statement_once", false, onOff...),
	strFlag("pgaudit.role", false, false),
	// auto_explain's settings (#2311 round 5): the twelve the flags page
	// lists, none restarting the instance ("Standard default", re-read
	// 2026-12-02); types and bounds are PostgreSQL's auto_explain's. They
	// take effect where auto_explain is loaded: alloydb.enable_auto_explain
	// on, or a member's LOAD 'auto_explain'.
	enumFlag("auto_explain.log_analyze", false, onOff...),
	enumFlag("auto_explain.log_buffers", false, onOff...),
	enumFlag("auto_explain.log_format", false, "text", "xml", "json", "yaml"),
	enumFlag("auto_explain.log_level", false, "debug5", "debug4", "debug3", "debug2", "debug1", "debug", "info", "notice", "warning", "log"),
	intFlag("auto_explain.log_min_duration", -1, 2147483647, false),
	enumFlag("auto_explain.log_nested_statements", false, onOff...),
	enumFlag("auto_explain.log_settings", false, onOff...),
	enumFlag("auto_explain.log_timing", false, onOff...),
	enumFlag("auto_explain.log_triggers", false, onOff...),
	enumFlag("auto_explain.log_verbose", false, onOff...),
	enumFlag("auto_explain.log_wal", false, onOff...),
	strFlag("auto_explain.sample_rate", false, false),
	intFlag("random_page_cost", 0, 2147483647, false),
	strFlag("search_path", false, false),
	intFlag("statement_timeout", 0, 2147483647, false),
	enumFlag("synchronous_commit", false, "on", "off", "local", "remote_write", "remote_apply"),
	strFlag("timezone", false, false),
	intFlag("temp_file_limit", -1, 2147483647, false),
	enumFlag("track_activity_query_size", true, "1024", "2048", "4096", "8192", "16384", "32768", "65536", "1048576"),
	enumFlag("track_io_timing", false, onOff...),
	intFlag("work_mem", 64, 2147483647, false),
}

// systemManagedFlags are the PostgreSQL settings AlloyDB manages itself.
// "Standard PostgreSQL flags that AlloyDB manages automatically, such as
// shared_preload_libraries, are system-managed and can't be modified
// directly. Requests to set system-managed flags are rejected"
// (reference/database-flags, re-read 2026-12-02); the extensions page
// says the same: "setting shared_preload_libraries directly isn't
// supported because it's a system-managed flag" (#2311). An extension
// that needs preloading has its alloydb.enable_* flag.
var systemManagedFlags = map[string]bool{"shared_preload_libraries": true}

func flagByName(name string) (flag, bool) {
	for _, f := range supportedFlags {
		if f.name == name {
			return f, true
		}
	}
	return flag{}, false
}

// checkFlags refuses a flag this instance does not know, and a value its
// type or bounds do not allow.
func checkFlags(flags map[string]string, version alloydbpb.DatabaseVersion) error {
	for name, v := range flags {
		if systemManagedFlags[name] {
			// UNVERIFIED (re-read 2026-12-02): Google's wording and code;
			// the flags page says only that such requests are rejected.
			return apierror.InvalidArgument("database flag %q is system-managed and can't be modified directly", name)
		}
		f, ok := flagByName(name)
		if !ok {
			return apierror.InvalidArgument("database flag %q is not supported", name)
		}
		if f.since != 0 && version < f.since {
			// UNVERIFIED: Google's wording; the flags page notes the
			// version the flag needs (#2291; re-read 2026-11-29:
			// docs.cloud.google.com/alloydb/docs/reference/database-flags).
			return apierror.InvalidArgument("database flag %s is supported on %s, not %s", name, sinceLabel(f.since), version)
		}
		switch {
		case f.multi && len(f.values) > 0:
			for _, item := range strings.Split(v, ",") {
				item = strings.TrimSpace(item)
				okv := item == "" && !strings.Contains(v, ",")
				for _, a := range f.values {
					okv = okv || strings.EqualFold(a, item)
				}
				if !okv {
					return apierror.InvalidArgument("database flag %s must be a list of %s, not %q", name, strings.Join(f.values, ", "), v)
				}
			}
		case f.typ == alloydbpb.SupportedDatabaseFlag_INTEGER:
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < f.min || n > f.max {
				return apierror.InvalidArgument("database flag %s must be an integer from %d to %d, not %q", name, f.min, f.max, v)
			}
		case len(f.values) > 0:
			okv := false
			for _, a := range f.values {
				if strings.EqualFold(a, v) {
					okv = true
				}
			}
			if !okv {
				return apierror.InvalidArgument("database flag %s must be one of %s, not %q", name, strings.Join(f.values, ", "), v)
			}
		}
		if name == "vacuum_buffer_usage_limit" {
			// PostgreSQL's: 0 turns the ring off, else 128 kB to 16 GB.
			if n, _ := strconv.ParseInt(v, 10, 64); n != 0 && n < 128 {
				return apierror.InvalidArgument("database flag vacuum_buffer_usage_limit must be 0 or from 128 to 16777216, not %q", v)
			}
		}
		if b, ok := mlFloatFlags[name]; ok {
			lo, hi := b[0], b[1]
			// google_ml_integration's two decimal flags (#2285).
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < lo || f > hi {
				return apierror.InvalidArgument("database flag %s must be a number from %g to %g, not %q", name, lo, hi, v)
			}
		}
		if scheduleFlags[name] && !validSchedule(v) {
			// UNVERIFIED: Google's wording (re-read 2026-12-01:
			// reference/index-advisor-flags gives the form, not the error).
			return apierror.InvalidArgument("database flag %s must be 'EVERY N HOURS' or 'EVERY N DAYS', N a positive integer, not %q", name, v)
		}
		if name == "pgaudit.log" {
			// pgAudit's classes, each optionally excluded with "-" (its
			// README); a server would not start with another.
			for _, c := range strings.Split(v, ",") {
				c = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c), "-"))
				switch c {
				case "read", "write", "function", "role", "ddl", "misc", "misc_set", "all", "none":
				default:
					return apierror.InvalidArgument("database flag pgaudit.log must be a list of read, write, function, role, ddl, misc, misc_set, all and none, each optionally prefixed with -, not %q", v)
				}
			}
		}
	}
	return nil
}

func (s *Server) ListSupportedDatabaseFlags(_ context.Context, req *alloydbpb.ListSupportedDatabaseFlagsRequest) (*alloydbpb.ListSupportedDatabaseFlagsResponse, error) {
	if _, _, err := checkParent("parent", req.GetParent(), false); err != nil {
		return nil, err
	}
	var all []*alloydbpb.SupportedDatabaseFlag
	versions := allVersions
	if req.GetScope() == alloydbpb.SupportedDatabaseFlag_CONNECTION_POOL {
		// Managed connection pooling's flags (pooling.go), with Google's
		// ranges. UNVERIFIED: whether Google marks them as needing a
		// restart; here a change restarts the instance's pooler with it.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling.)
		names := make([]string, 0, len(poolFlags))
		for n := range poolFlags {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			f := poolFlags[n]
			out := &alloydbpb.SupportedDatabaseFlag{Name: req.GetParent() + "/flags/" + n, FlagName: n,
				ValueType: alloydbpb.SupportedDatabaseFlag_STRING, AcceptsMultipleValues: f.list, SupportedDbVersions: versions,
				Scope: alloydbpb.SupportedDatabaseFlag_CONNECTION_POOL}
			switch {
			case len(f.values) > 0:
				out.Restrictions = &alloydbpb.SupportedDatabaseFlag_StringRestrictions_{StringRestrictions: &alloydbpb.SupportedDatabaseFlag_StringRestrictions{
					AllowedValues: f.values}}
			case !f.list:
				out.ValueType = alloydbpb.SupportedDatabaseFlag_INTEGER
				out.Restrictions = &alloydbpb.SupportedDatabaseFlag_IntegerRestrictions_{IntegerRestrictions: &alloydbpb.SupportedDatabaseFlag_IntegerRestrictions{
					MinValue: wrapperspb.Int64(f.min), MaxValue: wrapperspb.Int64(f.max)}}
			}
			all = append(all, out)
		}
		out, next, err := listPage("alloydb-pool-flags:"+req.GetParent(), "", "", all, req.GetPageToken(), req.GetPageSize())
		if err != nil {
			return nil, err
		}
		return &alloydbpb.ListSupportedDatabaseFlagsResponse{SupportedDatabaseFlags: out, NextPageToken: next}, nil
	}
	for _, f := range supportedFlags {
		out := &alloydbpb.SupportedDatabaseFlag{Name: req.GetParent() + "/flags/" + f.name, FlagName: f.name, ValueType: f.typ,
			AcceptsMultipleValues: f.multi, SupportedDbVersions: f.versions(), RequiresDbRestart: f.restart,
			Scope: alloydbpb.SupportedDatabaseFlag_DATABASE}
		switch {
		case f.typ == alloydbpb.SupportedDatabaseFlag_INTEGER:
			out.Restrictions = &alloydbpb.SupportedDatabaseFlag_IntegerRestrictions_{IntegerRestrictions: &alloydbpb.SupportedDatabaseFlag_IntegerRestrictions{
				MinValue: wrapperspb.Int64(f.min), MaxValue: wrapperspb.Int64(f.max)}}
		case len(f.values) > 0:
			out.Restrictions = &alloydbpb.SupportedDatabaseFlag_StringRestrictions_{StringRestrictions: &alloydbpb.SupportedDatabaseFlag_StringRestrictions{
				AllowedValues: f.values}}
		}
		all = append(all, out)
	}
	out, next, err := listPage("alloydb-flags:"+req.GetParent(), "", "", all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &alloydbpb.ListSupportedDatabaseFlagsResponse{SupportedDatabaseFlags: out, NextPageToken: next}, nil
}
