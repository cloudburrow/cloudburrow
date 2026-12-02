/*
 * google_columnar_engine: CloudBurrow's emulation of AlloyDB's columnar
 * engine (#2317), preloaded on every PostgreSQL-engine server.
 *
 * Google publishes no source of the columnar engine. This library gives
 * its database flags (google_columnar_engine.*, reference/columnar-engine-
 * flags, read 2026-12-01) as settings, and its planner side: a query on a
 * table every one of whose needed columns is in the column store (the
 * extension's google_columnar_engine_add and relations flag columns,
 * google_columnar_engine--*.sql) scans it with a "columnar scan", which
 * EXPLAIN shows as Google's monitor-tune page does:
 *
 *	Append
 *	  ->  Custom Scan (columnar scan) on t
 *	        Filter: ...
 *	        Rows Removed by Columnar Filter: N
 *	        Columnar cache search mode: columnar filter only
 *	  ->  Seq Scan on t (never executed)
 *
 * The scan reads the table's row store: there is no in-memory column
 * store, so no columnar acceleration (docs/gaps.md). It is chosen as
 * Google's is: with google_columnar_engine.enabled and enable_columnar_scan
 * on, the extension created, the table not too small (5,000 rows), and
 * every column the scan needs in the store.
 *
 * Since #2317's third round it also gives: EXPLAIN's COLUMNAR_ENGINE
 * option, with its "Columnar Check" causes; g_columnar_stat_statements'
 * per-statement counters, in shared memory; virtual columns for
 * expressions (PostgreSQL 16 and later, add-frequent-expressions), whose
 * -> and ->> expressions stand in for their base column when
 * google_columnar_engine.enable_virtual_columns_scan is on; and the job
 * scheduler, a background worker that runs auto-columnarization
 * (google_columnar_engine.auto_columnarization_schedule, every hour by
 * default) and the index advisor's analysis (google_db_advisor.
 * auto_advisor_schedule, every 24 hours) in each database that has their
 * extension, shown by g_columnar_schedules.
 */
#include "postgres.h"

#include "access/relation.h"
#include "access/heapam.h"
#include "access/xact.h"
#include "catalog/pg_database.h"
#include "catalog/pg_authid.h"
#include "commands/defrem.h"
#include "executor/spi.h"
#include "funcapi.h"
#include "nodes/nodeFuncs.h"
#include "nodes/makefuncs.h"
#include "parser/analyze.h"
#include "parser/parser.h"
#include "pgstat.h"
#include "portability/instr_time.h"
#include "postmaster/bgworker.h"
#include "rewrite/rewriteManip.h"
#include "storage/ipc.h"
#include "storage/latch.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "tcop/utility.h"
#include "utils/acl.h"
#include "utils/tuplestore.h"
#include "utils/ruleutils.h"
#include "utils/builtins.h"
#include "access/table.h"
#include "access/tableam.h"
#include "catalog/namespace.h"
#include "catalog/pg_class.h"
#include "executor/executor.h"
#include "catalog/pg_type.h"
#include "commands/dbcommands.h"
#include "fmgr.h"
#include "lib/stringinfo.h"
#include "miscadmin.h"
#include "nodes/extensible.h"
#include "nodes/execnodes.h"
#include "nodes/pathnodes.h"
#include "optimizer/cost.h"
#include "optimizer/optimizer.h"
#include "optimizer/pathnode.h"
#include "optimizer/paths.h"
#include "optimizer/planner.h"
#include "optimizer/restrictinfo.h"
#include "commands/explain.h"
#if PG_VERSION_NUM >= 180000
#include "commands/explain_format.h"
#include "commands/explain_state.h"
#endif
#include "utils/guc.h"
#include "utils/lsyscache.h"
#include "utils/memutils.h"
#include "utils/rel.h"
#include "utils/snapmgr.h"
#include "utils/timestamp.h"
#include "utils/typcache.h"
#include "utils/syscache.h"
#include "access/htup_details.h"

PG_MODULE_MAGIC;

void		_PG_init(void);
PGDLLEXPORT void ce_scheduler_launcher(Datum arg);
PGDLLEXPORT void ce_scheduler_worker(Datum arg);

/* The flags. */
static bool ce_enabled = false;
static int	ce_memory_mb = 1024;
static bool ce_auto_columnarization = true;
static char *ce_relations = NULL;
static char *ce_schedule = NULL;
static bool ce_columnar_scan = true;
static bool ce_vectorized_join = false;
static int	ce_refresh_pct = 25;
static int	ce_refresh_scans = 5;
static bool ce_iceberg = false;
static bool ce_virtual_columns = false;
static bool ce_index_caching = false;
static int	ce_heap_mb = 250;

/* The smallest table the columnar scan is chosen for ("fewer than 5,000"). */
#define CE_MIN_ROWS 5000

static planner_hook_type prev_planner = NULL;
static set_rel_pathlist_hook_type prev_rel_pathlist = NULL;
static ExecutorStart_hook_type prev_executor_start = NULL;
static ExecutorEnd_hook_type prev_executor_end = NULL;
static ProcessUtility_hook_type prev_utility = NULL;

/* The store's columns, loaded for one planning: relid -> attnums. */
typedef struct StoreEntry
{
	Oid			relid;
	Bitmapset  *attnums;
	List	   *vcs;			/* its virtual columns (VirtualColumn) */
} StoreEntry;

/* A virtual column for an expression: its row's ID and expression (varno 1). */
typedef struct VirtualColumn
{
	int32		id;
	Node	   *expr;
} VirtualColumn;

static HTAB *store = NULL;
static int	planning = 0;
static bool loading = false;

static CustomPathMethods columnar_path_methods;
static CustomScanMethods columnar_scan_methods;
static CustomExecMethods columnar_exec_methods;

typedef struct ColumnarScanState
{
	CustomScanState css;
	TableScanDesc scan;
	TupleTableSlot *heap;		/* before 16: the heap's tuples, copied to the scan slot */
	ExprState  *qual;
	uint64		removed;
	bool		ran;
	BlockNumber block;			/* the last block read */
	int64		pages;
	int64		bytes;			/* the needed columns' bytes read */
	Bitmapset  *needed;
	instr_time	time;
} ColumnarScanState;


/* ---- Shared state: statement statistics, virtual columns' accesses, schedules ---- */

/*
 * g_columnar_stat_statements' row: a statement's columnar scans, by user,
 * database and query ID (monitor-tune). A columnar unit is 4,096 blocks,
 * as Google's example's units and pages give it (32 units of 128,003
 * pages, 30 of 119,811).
 */
#define CE_UNIT_BLOCKS 4096
#define CE_MAX_STATEMENTS 5000
#define CE_MAX_VC 1024
#define CE_MAX_SCHEDULES 256

typedef struct CeStatKey
{
	Oid			userid;
	Oid			dbid;
	uint64		queryid;
} CeStatKey;

typedef struct CeStat
{
	CeStatKey	key;
	int64		units;
	int64		pages;
	int64		filtered;
	double		scan_ms;
} CeStat;

/* A virtual column's accesses: its database and row ID. */
typedef struct CeVcKey
{
	Oid			dbid;
	int32		id;
} CeVcKey;

typedef struct CeVc
{
	CeVcKey		key;
	int64		count;
	TimestampTz last;
} CeVc;

/* The scheduler's jobs, a database's each. */
#define JOB_COLUMNARIZATION 0
#define JOB_INDEX_ADVISOR 1

typedef struct CeSchedule
{
	Oid			dbid;
	int			job;
	TimestampTz last_start;
	TimestampTz last_end;
	TimestampTz next;
	int64		runs;
	bool		failed;
	bool		now;			/* run at the next wakeup */
	int64		day;			/* the day of used_s */
	double		used_s;			/* the index advisor's seconds that day */
} CeSchedule;

typedef struct CeShared
{
	LWLock	   *lock;
	TimestampTz started;
	int			nschedules;
	CeSchedule	schedules[CE_MAX_SCHEDULES];
	Latch	   *scheduler;
} CeShared;

static CeShared *ce_shared = NULL;
static HTAB *ce_stats = NULL;
static HTAB *ce_vcs = NULL;
#if PG_VERSION_NUM >= 150000
static shmem_request_hook_type prev_shmem_request = NULL;
#endif
static shmem_startup_hook_type prev_shmem_startup = NULL;

static Size
ce_memsize(void)
{
	return MAXALIGN(sizeof(CeShared)) + hash_estimate_size(CE_MAX_STATEMENTS, sizeof(CeStat)) +
		hash_estimate_size(CE_MAX_VC, sizeof(CeVc));
}

static void
ce_request(void)
{
#if PG_VERSION_NUM >= 150000
	if (prev_shmem_request)
		prev_shmem_request();
#endif
	RequestAddinShmemSpace(ce_memsize());
	RequestNamedLWLockTranche("google_columnar_engine", 1);
}

static void
ce_startup(void)
{
	bool		found;
	HASHCTL		info;

	if (prev_shmem_startup)
		prev_shmem_startup();
	LWLockAcquire(AddinShmemInitLock, LW_EXCLUSIVE);
	ce_shared = ShmemInitStruct("google_columnar_engine", sizeof(CeShared), &found);
	if (!found)
	{
		memset(ce_shared, 0, sizeof(CeShared));
		ce_shared->lock = &(GetNamedLWLockTranche("google_columnar_engine"))->lock;
		ce_shared->started = GetCurrentTimestamp();
	}
	memset(&info, 0, sizeof(info));
	info.keysize = sizeof(CeStatKey);
	info.entrysize = sizeof(CeStat);
	ce_stats = ShmemInitHash("google_columnar_engine statements", CE_MAX_STATEMENTS, CE_MAX_STATEMENTS, &info, HASH_ELEM | HASH_BLOBS);
	memset(&info, 0, sizeof(info));
	info.keysize = sizeof(CeVcKey);
	info.entrysize = sizeof(CeVc);
	ce_vcs = ShmemInitHash("google_columnar_engine virtual columns", CE_MAX_VC, CE_MAX_VC, &info, HASH_ELEM | HASH_BLOBS);
	LWLockRelease(AddinShmemInitLock);
}


/* Starts a materialized set-returning function's result (14's way too). */
static void
ce_srf(FunctionCallInfo fcinfo)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	TupleDesc	tupdesc;
	MemoryContext old;

	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo) || !(rsinfo->allowedModes & SFRM_Materialize))
		ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED), errmsg("set-valued function called in context that cannot accept a set")));
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	old = MemoryContextSwitchTo(rsinfo->econtext->ecxt_per_query_memory);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setDesc = CreateTupleDescCopy(tupdesc);
	rsinfo->setResult = tuplestore_begin_heap(true, false, work_mem);
	MemoryContextSwitchTo(old);
}

/* Adds a scan's counters to its statement's row. */
static void
ce_stat_add(uint64 queryid, int64 pages, int64 filtered, double ms)
{
	CeStatKey	key;
	CeStat	   *e;
	bool		found;

	if (ce_shared == NULL || queryid == 0)
		return;
	memset(&key, 0, sizeof(key));
	key.userid = GetUserId();
	key.dbid = MyDatabaseId;
	key.queryid = queryid;
	LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
	e = hash_search(ce_stats, &key, HASH_ENTER_NULL, &found);
	if (e != NULL)
	{
		if (!found)
		{
			e->units = 0;
			e->pages = 0;
			e->filtered = 0;
			e->scan_ms = 0;
		}
		e->units += (pages + CE_UNIT_BLOCKS - 1) / CE_UNIT_BLOCKS;
		e->pages += pages;
		e->filtered += filtered;
		e->scan_ms += ms;
	}
	LWLockRelease(ce_shared->lock);
}

/* Counts an access of the virtual column id of this database. */
static void
ce_vc_access(int32 id)
{
	CeVcKey		key;
	CeVc	   *e;
	bool		found;

	if (ce_shared == NULL)
		return;
	memset(&key, 0, sizeof(key));
	key.dbid = MyDatabaseId;
	key.id = id;
	LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
	e = hash_search(ce_vcs, &key, HASH_ENTER_NULL, &found);
	if (e != NULL)
	{
		if (!found)
			e->count = 0;
		e->count++;
		e->last = GetCurrentTimestamp();
	}
	LWLockRelease(ce_shared->lock);
}

/*
 * google_columnar_engine_internal.stat_statements(): this database's
 * rows of g_columnar_stat_statements.
 */
PG_FUNCTION_INFO_V1(ce_stat_statements);
Datum
ce_stat_statements(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	HASH_SEQ_STATUS seq;
	CeStat	   *e;

	ce_srf(fcinfo);
	if (ce_shared == NULL)
		return (Datum) 0;
	LWLockAcquire(ce_shared->lock, LW_SHARED);
	hash_seq_init(&seq, ce_stats);
	while ((e = hash_seq_search(&seq)) != NULL)
	{
		Datum		v[10];
		bool		n[10] = {0};

		if (e->key.dbid != MyDatabaseId)
			continue;
		v[0] = ObjectIdGetDatum(e->key.userid);
		v[1] = ObjectIdGetDatum(e->key.dbid);
		v[2] = Int64GetDatum((int64) e->key.queryid);
		v[3] = Int64GetDatum(e->units);
		v[4] = Int64GetDatum(e->pages);
		v[5] = Int64GetDatum(e->filtered);
		v[6] = Int64GetDatum((int64) e->scan_ms);
		v[7] = Int64GetDatum(0);
		v[8] = Int64GetDatum(0);
		v[9] = Int64GetDatum(0);
		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, v, n);
	}
	LWLockRelease(ce_shared->lock);
	return (Datum) 0;
}

/* google_columnar_engine_internal.reset_stat_statements(). */
PG_FUNCTION_INFO_V1(ce_reset_stat_statements);
Datum
ce_reset_stat_statements(PG_FUNCTION_ARGS)
{
	HASH_SEQ_STATUS seq;
	CeStat	   *e;

	if (ce_shared == NULL)
		PG_RETURN_VOID();
	LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
	hash_seq_init(&seq, ce_stats);
	while ((e = hash_seq_search(&seq)) != NULL)
		if (e->key.dbid == MyDatabaseId)
			(void) hash_search(ce_stats, &e->key, HASH_REMOVE, NULL);
	LWLockRelease(ce_shared->lock);
	PG_RETURN_VOID();
}

/*
 * google_columnar_engine_internal.virtual_column_accesses(): this
 * database's virtual columns' (id, num_times_accessed,
 * last_accessed_time).
 */
PG_FUNCTION_INFO_V1(ce_virtual_column_accesses);
Datum
ce_virtual_column_accesses(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	HASH_SEQ_STATUS seq;
	CeVc	   *e;

	ce_srf(fcinfo);
	if (ce_shared == NULL)
		return (Datum) 0;
	LWLockAcquire(ce_shared->lock, LW_SHARED);
	hash_seq_init(&seq, ce_vcs);
	while ((e = hash_seq_search(&seq)) != NULL)
	{
		Datum		v[3];
		bool		n[3] = {0};

		if (e->key.dbid != MyDatabaseId)
			continue;
		v[0] = Int32GetDatum(e->key.id);
		v[1] = Int64GetDatum(e->count);
		v[2] = TimestampTzGetDatum(e->last);
		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, v, n);
	}
	LWLockRelease(ce_shared->lock);
	return (Datum) 0;
}

/* ---- EXPLAIN (COLUMNAR_ENGINE) ---- */

/*
 * The COLUMNAR_ENGINE option (monitor-tune): the ProcessUtility hook takes
 * it off the statement, sets ce_explain while PostgreSQL explains it, and
 * adds to the text plan a "Columnar Check" line to each scan the columnar
 * scan was not chosen for, with the first cause the planner recorded
 * (ce_checks), and the columnar scan's "Bytes fetched from storage cache".
 */
typedef struct CeCheck
{
	char	   *name;			/* the relation's name in the plan: its alias */
	char	   *reason;
} CeCheck;

static bool ce_explain = false;
static List *ce_checks = NIL;

static void
record_check(RangeTblEntry *rte, const char *reason)
{
	CeCheck    *c;
	MemoryContext old;

	if (!ce_explain)
		return;
	old = MemoryContextSwitchTo(TopTransactionContext);
	c = palloc(sizeof(CeCheck));
	c->name = pstrdup(rte->eref->aliasname);
	c->reason = pstrdup(reason);
	ce_checks = lappend(ce_checks, c);
	MemoryContextSwitchTo(old);
}

/* A DestReceiver keeping each row's first column as text. */
typedef struct LinesReceiver
{
	DestReceiver pub;
	List	   *lines;
	MemoryContext cxt;
} LinesReceiver;

static bool
lines_receive(TupleTableSlot *slot, DestReceiver *self)
{
	LinesReceiver *r = (LinesReceiver *) self;
	MemoryContext old;

	slot_getallattrs(slot);
	if (slot->tts_isnull[0])
		return true;
	old = MemoryContextSwitchTo(r->cxt);
	r->lines = lappend(r->lines, TextDatumGetCString(slot->tts_values[0]));
	MemoryContextSwitchTo(old);
	return true;
}

static void
lines_startup(DestReceiver *self, int operation, TupleDesc typeinfo)
{
}

static void
lines_shutdown(DestReceiver *self)
{
}

static void
lines_destroy(DestReceiver *self)
{
}

/* The relation name a text plan's scan line names, or NULL. */
static char *
scan_line_name(const char *line, int *indent)
{
	static const char *const scans[] = {"Seq Scan on ", "Index Scan using ", "Index Only Scan using ", "Bitmap Heap Scan on ",
	"Parallel Seq Scan on ", "Parallel Index Scan using ", "Parallel Index Only Scan using ", "Parallel Bitmap Heap Scan on ", NULL};
	const char *p = line;
	const char *on;
	const char *end;
	char	   *name;
	char	   *sp;

	while (*p == ' ')
		p++;
	if (strncmp(p, "->  ", 4) == 0)
		p += 4;
	*indent = (int) (p - line);
	for (int i = 0; scans[i]; i++)
		if (strncmp(p, scans[i], strlen(scans[i])) == 0)
		{
			if (strstr(line, "(never executed)") != NULL)
				return NULL;
			on = strstr(p, " on ");
			if (on == NULL)
				return NULL;
			on += 4;
			end = strstr(on, "  (");
			if (end == NULL)
				end = strstr(on, " (");
			if (end == NULL)
				end = on + strlen(on);
			name = pnstrdup(on, end - on);
			/* "rel alias" names its alias; "schema.rel" its relation. */
			sp = strrchr(name, ' ');
			if (sp)
				return pstrdup(sp + 1);
			sp = strrchr(name, '.');
			return sp ? pstrdup(sp + 1) : name;
		}
	return NULL;
}

/* The text plan's lines with each recorded check under its scan. */
static List *
add_checks(List *lines)
{
	List	   *out = NIL;
	ListCell   *lc;
	char	   *pending = NULL;
	int			pending_indent = 0;

	foreach(lc, lines)
	{
		char	   *line = (char *) lfirst(lc);
		int			indent = 0;
		const char *p = line;
		char	   *name;

		while (*p == ' ')
			p++;
		/* A node's properties are indented past its arrow; its end is the next line that is not. */
		if (pending && ((p - line) < pending_indent + 2 || strncmp(p, "->  ", 4) == 0))
		{
			out = lappend(out, psprintf("%*sColumnar Check: %s", pending_indent + 2, "", pending));
			pending = NULL;
		}
		out = lappend(out, line);
		name = scan_line_name(line, &indent);
		if (name)
		{
			ListCell   *c;

			foreach(c, ce_checks)
			{
				CeCheck    *ck = (CeCheck *) lfirst(c);

				if (strcmp(ck->name, name) == 0)
				{
					pending = ck->reason;
					pending_indent = indent;
					break;
				}
			}
		}
	}
	if (pending)
		out = lappend(out, psprintf("%*sColumnar Check: %s", pending_indent + 2, "", pending));
	return out;
}

/* Whether stmt's options name the text format (the default). */
static bool
explain_text(ExplainStmt *stmt)
{
	ListCell   *lc;

	foreach(lc, stmt->options)
	{
		DefElem    *d = (DefElem *) lfirst(lc);

		if (strcmp(d->defname, "format") == 0)
			return pg_strcasecmp(defGetString(d), "text") == 0;
	}
	return true;
}

static void
columnar_utility(PlannedStmt *pstmt, const char *queryString, bool readOnlyTree,
				 ProcessUtilityContext context, ParamListInfo params,
				 QueryEnvironment *queryEnv, DestReceiver *dest, QueryCompletion *qc)
{
	Node	   *parsetree = pstmt->utilityStmt;
	DefElem    *opt = NULL;
	ExplainStmt *stmt;
	ListCell   *lc;
	bool		on;
	bool		save_explain = ce_explain;
	List	   *save_checks = ce_checks;

	if (IsA(parsetree, ExplainStmt))
		foreach(lc, ((ExplainStmt *) parsetree)->options)
			if (strcmp(((DefElem *) lfirst(lc))->defname, "columnar_engine") == 0)
				opt = (DefElem *) lfirst(lc);
	if (opt == NULL)
	{
		if (prev_utility)
			prev_utility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
		else
			standard_ProcessUtility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
		return;
	}
	on = defGetBoolean(opt);
	/* The statement without the option, which PostgreSQL does not know. */
	pstmt = copyObject(pstmt);
	stmt = (ExplainStmt *) pstmt->utilityStmt;
	stmt->options = NIL;
	foreach(lc, ((ExplainStmt *) parsetree)->options)
		if (strcmp(((DefElem *) lfirst(lc))->defname, "columnar_engine") != 0)
			stmt->options = lappend(stmt->options, lfirst(lc));
	if (!on)
	{
		if (prev_utility)
			prev_utility(pstmt, queryString, false, context, params, queryEnv, dest, qc);
		else
			standard_ProcessUtility(pstmt, queryString, false, context, params, queryEnv, dest, qc);
		return;
	}
	ce_explain = true;
	ce_checks = NIL;
	PG_TRY();
	{
		LinesReceiver r;
		List	   *lines;
		TupOutputState *out;

		memset(&r, 0, sizeof(r));
		r.pub.receiveSlot = lines_receive;
		r.pub.rStartup = lines_startup;
		r.pub.rShutdown = lines_shutdown;
		r.pub.rDestroy = lines_destroy;
		r.pub.mydest = DestNone;
		r.cxt = CurrentMemoryContext;
		if (prev_utility)
			prev_utility(pstmt, queryString, false, context, params, queryEnv, (DestReceiver *) &r, qc);
		else
			standard_ProcessUtility(pstmt, queryString, false, context, params, queryEnv, (DestReceiver *) &r, qc);
		lines = explain_text(stmt) ? add_checks(r.lines) : r.lines;
		out = begin_tup_output_tupdesc(dest, ExplainResultDesc(stmt), &TTSOpsVirtual);
		foreach(lc, lines)
			do_text_output_oneline(out, (char *) lfirst(lc));
		end_tup_output(out);
	}
	PG_FINALLY();
	{
		ce_explain = save_explain;
		ce_checks = save_checks;
	}
	PG_END_TRY();
}

/*
 * The store's columns are read here without the executor (no SPI): an
 * executor run during planning would end other extensions' per-statement
 * state, such as HypoPG's "this is an EXPLAIN" that the index advisor's
 * hypothetical indexes need. It is google_columnar_engine_internal.
 * store_columns() (the SQL the views use) in C.
 */

static char *
get_typ_typname(Oid typ)
{
	HeapTuple	tup = SearchSysCache1(TYPEOID, ObjectIdGetDatum(typ));
	char	   *name;

	if (!HeapTupleIsValid(tup))
		return NULL;
	name = pstrdup(NameStr(((Form_pg_type) GETSTRUCT(tup))->typname));
	ReleaseSysCache(tup);
	return name;
}

/* supported: columnar-engine/about's types. */
static bool
store_supported(Oid typ)
{
	char		cat;
	bool		pref;

	if (!OidIsValid(typ))
		return false;
	switch (typ)
	{
		case INT8OID:
		case BOOLOID:
		case BYTEAOID:
		case BPCHAROID:
		case CHAROID:
		case DATEOID:
		case NUMERICOID:
		case FLOAT8OID:
		case FLOAT4OID:
		case INT4OID:
		case JSONOID:
		case JSONBOID:
		case INT2OID:
		case TEXTOID:
		case TIMESTAMPOID:
		case TIMESTAMPTZOID:
		case UUIDOID:
		case VARCHAROID:
			return true;
	}
	if (get_typtype(typ) == TYPTYPE_ENUM)
		return true;
	get_type_category_preferred(typ, &cat, &pref);
	if (cat == TYPCATEGORY_ARRAY)
		return true;
	{
		char	   *name = get_typ_typname(typ);

		return name != NULL && strcmp(name, "vector") == 0;
	}
}

static void
store_add(Oid relid, int attnum)
{
	StoreEntry *e;
	bool		found;

	if (attnum <= 0 || !store_supported(get_atttype(relid, attnum)))
		return;
	e = hash_search(store, &relid, HASH_ENTER, &found);
	if (!found)
	{
		e->attnums = NULL;
		e->vcs = NIL;
	}
	e->attnums = bms_add_member(e->attnums, attnum - FirstLowInvalidHeapAttributeNumber);
}

static void
store_remove(Oid relid, int attnum)
{
	StoreEntry *e = hash_search(store, &relid, HASH_FIND, NULL);

	if (e)
		e->attnums = bms_del_member(e->attnums, attnum - FirstLowInvalidHeapAttributeNumber);
}

/* The google_columnar_engine.relations flag's columns of this database. */
static void
store_flag_columns(void)
{
	char	   *db = get_database_name(MyDatabaseId);
	char	   *flag;
	char	   *p;

	if (ce_relations == NULL || ce_relations[0] == '\0' || db == NULL)
		return;
	flag = pstrdup(ce_relations);
	p = flag;
	while (*p)
	{
		char	   *name = p;
		char	   *cols = NULL;
		char	   *parts[3];
		int			nparts = 0;
		char	   *q;
		Oid			rel;

		/* An entry: NAME or NAME(COLS), up to a comma outside parentheses. */
		while (*p && *p != ',' && *p != '(')
			p++;
		if (*p == '(')
		{
			*p++ = '\0';
			cols = p;
			while (*p && *p != ')')
				p++;
			if (*p)
				*p++ = '\0';
			while (*p && *p != ',')
				p++;
		}
		if (*p == ',')
			*p++ = '\0';
		name = pstrdup(name);
		for (q = name; nparts < 3;)
		{
			char	   *dot = strchr(q, '.');

			parts[nparts++] = q;
			if (dot == NULL)
				break;
			*dot = '\0';
			q = dot + 1;
		}
		if (nparts != 3 || strchr(parts[2], '.') != NULL)
			continue;
		for (int i = 0; i < 3; i++)
		{
			char	   *s = parts[i];
			char	   *e;

			while (*s == ' ' || *s == '\t')
				s++;
			e = s + strlen(s);
			while (e > s && (e[-1] == ' ' || e[-1] == '\t'))
				*--e = '\0';
			parts[i] = s;
		}
		if (strcmp(parts[0], db) != 0)
			continue;
		rel = get_relname_relid(parts[2], get_namespace_oid(parts[1], true));
		if (!OidIsValid(rel))
			continue;
		if (cols == NULL || strspn(cols, " \t") == strlen(cols))
		{
			HeapTuple	tup = SearchSysCache1(RELOID, ObjectIdGetDatum(rel));
			int			n = 0;

			if (HeapTupleIsValid(tup))
			{
				n = ((Form_pg_class) GETSTRUCT(tup))->relnatts;
				ReleaseSysCache(tup);
			}
			for (int a = 1; a <= n; a++)
				store_add(rel, a);
			continue;
		}
		for (char *c = strtok(cols, ","); c; c = strtok(NULL, ","))
		{
			char	   *e;

			while (*c == ' ' || *c == '\t')
				c++;
			e = c + strlen(c);
			while (e > c && (e[-1] == ' ' || e[-1] == '\t'))
				*--e = '\0';
			store_add(rel, get_attnum(rel, c));
		}
	}
}

/*
 * The virtual columns added since the server started, when scans may use
 * them: virtual_columns (id int, relid oid, expression text, node text,
 * data_type text, started timestamptz).
 */
static void
load_virtual_columns(Oid nsp)
{
#if PG_VERSION_NUM >= 160000
	Oid			relid;
	Relation	rel;
	TableScanDesc scan;
	TupleTableSlot *slot;
	Snapshot	snap;

	if (!ce_virtual_columns)
		return;
	relid = get_relname_relid("virtual_columns", nsp);
	if (!OidIsValid(relid))
		return;
	rel = table_open(relid, AccessShareLock);
	snap = RegisterSnapshot(GetLatestSnapshot());
	scan = table_beginscan(rel, snap, 0, NULL);
	slot = table_slot_create(rel, NULL);
	while (table_scan_getnextslot(scan, ForwardScanDirection, slot))
	{
		StoreEntry *e;
		VirtualColumn *vc;
		bool		found;
		Oid			vrel;

		slot_getallattrs(slot);
		if (slot->tts_isnull[0] || slot->tts_isnull[1] || slot->tts_isnull[3] || slot->tts_isnull[5] ||
			DatumGetTimestampTz(slot->tts_values[5]) != PgStartTime)
			continue;
		vrel = DatumGetObjectId(slot->tts_values[1]);
		e = hash_search(store, &vrel, HASH_ENTER, &found);
		if (!found)
		{
			e->attnums = NULL;
			e->vcs = NIL;
		}
		vc = palloc(sizeof(VirtualColumn));
		vc->id = DatumGetInt32(slot->tts_values[0]);
		vc->expr = (Node *) stringToNode(TextDatumGetCString(slot->tts_values[3]));
		e->vcs = lappend(e->vcs, vc);
	}
	ExecDropSingleTupleTableSlot(slot);
	table_endscan(scan);
	UnregisterSnapshot(snap);
	table_close(rel, AccessShareLock);
#endif
}

/* Loads the store's columns of this database, when its extension is here. */
static void
load_store(void)
{
	HASHCTL		ctl;
	Oid			nsp;
	Oid			relid;
	Relation	rel;
	TableScanDesc scan;
	TupleTableSlot *slot;
	Snapshot	snap;
	List	   *dropped = NIL;
	ListCell   *lc;

	store = NULL;
	if (!ce_enabled || !ce_columnar_scan || loading)
		return;
	nsp = get_namespace_oid("google_columnar_engine_internal", true);
	if (!OidIsValid(nsp))
		return;
	relid = get_relname_relid("columns", nsp);
	if (!OidIsValid(relid))
		return;
	memset(&ctl, 0, sizeof(ctl));
	ctl.keysize = sizeof(Oid);
	ctl.entrysize = sizeof(StoreEntry);
	ctl.hcxt = CurrentMemoryContext;
	store = hash_create("columnar store", 64, &ctl, HASH_ELEM | HASH_BLOBS | HASH_CONTEXT);
	loading = true;
	PG_TRY();
	{
		store_flag_columns();
		rel = table_open(relid, AccessShareLock);
		snap = RegisterSnapshot(GetLatestSnapshot());
		scan = table_beginscan(rel, snap, 0, NULL);
		slot = table_slot_create(rel, NULL);
		/* columns (relid oid, attnum int2, kind text, started timestamptz) */
		while (table_scan_getnextslot(scan, ForwardScanDirection, slot))
		{
			bool		isnull[4];
			Datum		v[4];
			char	   *kind;

			slot_getallattrs(slot);
			for (int i = 0; i < 4; i++)
			{
				v[i] = slot->tts_values[i];
				isnull[i] = slot->tts_isnull[i];
			}
			if (isnull[0] || isnull[1] || isnull[2] || isnull[3] || DatumGetTimestampTz(v[3]) != PgStartTime)
				continue;
			kind = TextDatumGetCString(v[2]);
			if (strcmp(kind, "dropped") == 0)
				dropped = lappend(dropped, list_make2_oid(DatumGetObjectId(v[0]), (Oid) DatumGetInt16(v[1])));
			else
				store_add(DatumGetObjectId(v[0]), DatumGetInt16(v[1]));
		}
		ExecDropSingleTupleTableSlot(slot);
		table_endscan(scan);
		UnregisterSnapshot(snap);
		table_close(rel, AccessShareLock);
		/* Dropped since the start: the flag's, not those added after. */
		foreach(lc, dropped)
		{
			List	   *d = (List *) lfirst(lc);

			store_remove(linitial_oid(d), (int) lsecond_oid(d));
		}
		load_virtual_columns(nsp);
	}
	PG_FINALLY();
	{
		loading = false;
	}
	PG_END_TRY();
}

#define PLANNER_ARGS Query *parse, const char *query_string, int cursorOptions, ParamListInfo boundParams
#define PLANNER_PASS parse, query_string, cursorOptions, boundParams

static PlannedStmt *
columnar_planner(PLANNER_ARGS)
{
	PlannedStmt *result;
	HTAB	   *saved = store;
	bool		top = planning == 0 && !loading;

	if (top && parse->commandType == CMD_SELECT)
		load_store();
	planning++;
	PG_TRY();
	{
		if (prev_planner)
			result = prev_planner(PLANNER_PASS);
		else
			result = standard_planner(PLANNER_PASS);
	}
	PG_FINALLY();
	{
		planning--;
		store = top ? NULL : saved;
	}
	PG_END_TRY();
	return result;
}

/* Replaces the expressions of virtual columns (context) by NULLs, noting their IDs. */
typedef struct VcStrip
{
	List	   *vcs;			/* with varno the relation's */
	List	   *used;			/* IDs */
} VcStrip;

static Node *
vc_strip(Node *node, VcStrip *ctx)
{
	ListCell   *lc;

	if (node == NULL)
		return NULL;
	foreach(lc, ctx->vcs)
	{
		VirtualColumn *vc = (VirtualColumn *) lfirst(lc);

		if (equal(node, vc->expr))
		{
			ctx->used = list_append_unique_int(ctx->used, vc->id);
			return (Node *) makeNullConst(exprType(node), exprTypmod(node), exprCollation(node));
		}
	}
	return expression_tree_mutator(node, vc_strip, (void *) ctx);
}

/*
 * Why rel's scan cannot be columnar for want of a column, NULL when every
 * column it needs is in the store: as monitor-tune gives the causes, a
 * needed column has a type the store does not support, or is not in the
 * store. A virtual column's expression stands in for its base column;
 * used is the IDs of those the scan uses.
 */
static const char *
columns_reason(RelOptInfo *rel, RangeTblEntry *rte, StoreEntry *e, List **used)
{
	Bitmapset  *need = NULL;
	ListCell   *lc;
	int			x;
	VcStrip		ctx = {NIL, NIL};

	if (e != NULL)
		foreach(lc, e->vcs)
		{
			VirtualColumn *vc = palloc(sizeof(VirtualColumn));

			vc->id = ((VirtualColumn *) lfirst(lc))->id;
			vc->expr = copyObject(((VirtualColumn *) lfirst(lc))->expr);
			if (rel->relid != 1)
				ChangeVarNodes(vc->expr, 1, rel->relid, 0);
			ctx.vcs = lappend(ctx.vcs, vc);
		}
	pull_varattnos((Node *) rel->reltarget->exprs, rel->relid, &need);
	foreach(lc, rel->baserestrictinfo)
	{
		Node	   *clause = (Node *) lfirst_node(RestrictInfo, lc)->clause;

		if (ctx.vcs != NIL)
			clause = vc_strip(clause, &ctx);
		pull_varattnos(clause, rel->relid, &need);
	}
	*used = ctx.used;
	x = -1;
	while ((x = bms_next_member(need, x)) >= 0)
	{
		AttrNumber a = x + FirstLowInvalidHeapAttributeNumber;

		/* A whole-row reference or a system column is not in the store. */
		if (a == 0)
			return "the table's whole row is not in the CE store";
		if (a < 0)
			return psprintf("column \"%s\" is not in the CE store", get_attname(rte->relid, a, false));
		if (!store_supported(get_atttype(rte->relid, a)))
			return psprintf("column \"%s\" has a CE unsupported data type", get_attname(rte->relid, a, false));
		if (e == NULL || !bms_is_member(x, e->attnums))
			return psprintf("column \"%s\" is not in the CE store", get_attname(rte->relid, a, false));
	}
	return NULL;
}

static void
columnar_rel_pathlist(PlannerInfo *root, RelOptInfo *rel, Index rti, RangeTblEntry *rte)
{
	StoreEntry *e;
	CustomPath *cp;
	Path	   *seq;
	AppendPath *ap;
	const char *reason;
	List	   *used = NIL;
	ListCell   *lc;

	if (prev_rel_pathlist)
		prev_rel_pathlist(root, rel, rti, rte);
	if (store == NULL || rel->reloptkind != RELOPT_BASEREL || rte->rtekind != RTE_RELATION || rte->inh ||
		(rte->relkind != RELKIND_RELATION && rte->relkind != RELKIND_MATVIEW) ||
		root->parse->commandType != CMD_SELECT || root->parse->rowMarks != NIL || root->rowMarks != NIL ||
		IS_DUMMY_REL(rel))
		return;
	if (rel->tuples < CE_MIN_ROWS)
	{
		record_check(rte, "table is too small");
		return;
	}
	e = hash_search(store, &rte->relid, HASH_FIND, NULL);
	reason = columns_reason(rel, rte, e, &used);
	if (reason != NULL)
	{
		record_check(rte, reason);
		return;
	}

	seq = create_seqscan_path(root, rel, NULL, 0);
	cp = makeNode(CustomPath);
	cp->path.pathtype = T_CustomScan;
	cp->path.parent = rel;
	cp->path.pathtarget = rel->reltarget;
	cp->path.param_info = NULL;
	cp->path.parallel_aware = false;
	cp->path.parallel_safe = rel->consider_parallel;
	cp->path.parallel_workers = 0;
	cp->path.rows = seq->rows;
	/* Scanning columns in memory: a tenth of reading the row store. */
	cp->path.startup_cost = seq->startup_cost;
	cp->path.total_cost = seq->startup_cost + (seq->total_cost - seq->startup_cost) / 10;
	cp->path.pathkeys = NIL;
	cp->flags = 0;
	cp->custom_paths = NIL;
	cp->custom_private = NIL;
	foreach(lc, used)
		cp->custom_private = lappend(cp->custom_private, makeInteger(lfirst_int(lc)));
	cp->methods = &columnar_path_methods;

	ap = create_append_path(root, rel, list_make2(cp, seq), NIL, NIL, NULL, 0, false, seq->rows);
	ap->path.startup_cost = cp->path.startup_cost;
	ap->path.total_cost = cp->path.total_cost;
	ap->path.rows = seq->rows;
	add_path(rel, (Path *) ap);
}

static Plan *
columnar_plan_path(PlannerInfo *root, RelOptInfo *rel, CustomPath *best_path, List *tlist, List *clauses, List *custom_plans)
{
	CustomScan *cs = makeNode(CustomScan);

	cs->scan.plan.targetlist = tlist;
	cs->scan.plan.qual = extract_actual_clauses(clauses, false);
	cs->scan.scanrelid = rel->relid;
	cs->flags = best_path->flags;
	cs->custom_plans = NIL;
	cs->custom_exprs = NIL;
	cs->custom_private = best_path->custom_private;
	cs->custom_scan_tlist = NIL;
	cs->methods = &columnar_scan_methods;
	return &cs->scan.plan;
}

static Node *
columnar_create_state(CustomScan *cscan)
{
	ColumnarScanState *s = (ColumnarScanState *) newNode(sizeof(ColumnarScanState), T_CustomScanState);

	s->css.methods = &columnar_exec_methods;
#if PG_VERSION_NUM >= 160000
	/* The scan's slot holds the heap's tuples. */
	s->css.slotOps = &TTSOpsBufferHeapTuple;
#endif
	return (Node *) s;
}

static void
columnar_begin(CustomScanState *node, EState *estate, int eflags)
{
	ColumnarScanState *s = (ColumnarScanState *) node;
	CustomScan *cs = (CustomScan *) node->ss.ps.plan;
	ListCell   *lc;

	/* The scan evaluates its filter itself, to count what it removes. */
	s->qual = node->ss.ps.qual;
	node->ss.ps.qual = NULL;
	s->scan = NULL;
	s->removed = 0;
	s->heap = NULL;
	s->ran = false;
	s->block = InvalidBlockNumber;
	s->pages = 0;
	s->bytes = 0;
	INSTR_TIME_SET_ZERO(s->time);
	s->needed = NULL;
	pull_varattnos((Node *) cs->scan.plan.targetlist, cs->scan.scanrelid, &s->needed);
	pull_varattnos((Node *) cs->scan.plan.qual, cs->scan.scanrelid, &s->needed);
	/* The virtual columns the scan uses are accessed (g_columnar_virtual_columns). */
	if (!(eflags & EXEC_FLAG_EXPLAIN_ONLY))
		foreach(lc, cs->custom_private)
			ce_vc_access((int32) intVal(lfirst(lc)));
#if PG_VERSION_NUM < 160000
	s->heap = table_slot_create(node->ss.ss_currentRelation, &estate->es_tupleTable);
#endif
}

static TupleTableSlot *columnar_next(ColumnarScanState *s);

static TupleTableSlot *
columnar_exec(CustomScanState *node)
{
	ColumnarScanState *s = (ColumnarScanState *) node;
	instr_time	start,
				end;
	TupleTableSlot *r;

	INSTR_TIME_SET_CURRENT(start);
	r = columnar_next(s);
	INSTR_TIME_SET_CURRENT(end);
	INSTR_TIME_ACCUM_DIFF(s->time, end, start);
	return r;
}

/* Counts a row's block and its needed columns' bytes. */
static void
count_row(ColumnarScanState *s, TupleTableSlot *slot)
{
	BlockNumber b = ItemPointerGetBlockNumber(&slot->tts_tid);
	TupleDesc	desc = slot->tts_tupleDescriptor;
	int			x = -1;

	if (b != s->block)
	{
		s->block = b;
		s->pages++;
	}
	slot_getallattrs(slot);
	while ((x = bms_next_member(s->needed, x)) >= 0)
	{
		int			a = x + FirstLowInvalidHeapAttributeNumber;
		Form_pg_attribute att;

		if (a <= 0 || a > desc->natts || slot->tts_isnull[a - 1])
			continue;
		att = TupleDescAttr(desc, a - 1);
		s->bytes += att->attlen > 0 ? att->attlen : att->attlen == -1 ? VARSIZE_ANY(DatumGetPointer(slot->tts_values[a - 1]))
			: strlen(DatumGetCString(slot->tts_values[a - 1])) + 1;
	}
}

static TupleTableSlot *
columnar_next(ColumnarScanState *s)
{
	CustomScanState *node = &s->css;
	EState	   *estate = node->ss.ps.state;
	ExprContext *econtext = node->ss.ps.ps_ExprContext;
	TupleTableSlot *slot = node->ss.ss_ScanTupleSlot;

	s->ran = true;
	if (s->scan == NULL)
		s->scan = table_beginscan(node->ss.ss_currentRelation, estate->es_snapshot, 0, NULL);
	for (;;)
	{
		CHECK_FOR_INTERRUPTS();
		ResetExprContext(econtext);
		if (s->heap)
		{
			if (!table_scan_getnextslot(s->scan, ForwardScanDirection, s->heap))
				return NULL;
			ExecCopySlot(slot, s->heap);
			slot->tts_tid = s->heap->tts_tid;
		}
		else if (!table_scan_getnextslot(s->scan, ForwardScanDirection, slot))
			return NULL;
		count_row(s, slot);
		econtext->ecxt_scantuple = slot;
		if (s->qual && !ExecQual(s->qual, econtext))
		{
			s->removed++;
			continue;
		}
		if (node->ss.ps.ps_ProjInfo)
			return ExecProject(node->ss.ps.ps_ProjInfo);
		return slot;
	}
}

static void
columnar_end(CustomScanState *node)
{
	ColumnarScanState *s = (ColumnarScanState *) node;

	if (s->scan)
		table_endscan(s->scan);
	s->scan = NULL;
}

static void
columnar_rescan(CustomScanState *node)
{
	ColumnarScanState *s = (ColumnarScanState *) node;

	if (s->scan)
		table_rescan(s->scan, NULL);
}

static void
columnar_explain(CustomScanState *node, List *ancestors, ExplainState *es)
{
	ColumnarScanState *s = (ColumnarScanState *) node;

	if (es->analyze)
		ExplainPropertyInteger("Rows Removed by Columnar Filter", NULL, (int64) s->removed, es);
	if (es->analyze && ce_explain)
		ExplainPropertyInteger("Bytes fetched from storage cache", NULL, s->bytes, es);
	ExplainPropertyText("Columnar cache search mode", s->qual ? "columnar filter only" : "native", es);
}

/*
 * The Append over a columnar scan and its row-store fallback runs only the
 * columnar scan: the fallback is "(never executed)", as on AlloyDB.
 */
static void
fix_appends(PlanState *ps)
{
	if (ps == NULL)
		return;
	if (IsA(ps, AppendState))
	{
		AppendState *as = (AppendState *) ps;

		if (as->as_nplans == 2 && IsA(as->appendplans[0], CustomScanState) &&
			((CustomScanState *) as->appendplans[0])->methods == &columnar_exec_methods &&
			as->as_prune_state == NULL)
		{
			as->as_valid_subplans = bms_make_singleton(0);
#if PG_VERSION_NUM >= 170000
			as->as_valid_subplans_identified = true;
#endif
		}
		for (int i = 0; i < as->as_nplans; i++)
			fix_appends(as->appendplans[i]);
	}
	fix_appends(outerPlanState(ps));
	fix_appends(innerPlanState(ps));
	if (IsA(ps, SubqueryScanState))
		fix_appends(((SubqueryScanState *) ps)->subplan);
	if (IsA(ps, MergeAppendState))
	{
		MergeAppendState *ms = (MergeAppendState *) ps;

		for (int i = 0; i < ms->ms_nplans; i++)
			fix_appends(ms->mergeplans[i]);
	}
	{
		ListCell   *lc;

		foreach(lc, ps->initPlan)
			fix_appends(((SubPlanState *) lfirst(lc))->planstate);
		foreach(lc, ps->subPlan)
			fix_appends(((SubPlanState *) lfirst(lc))->planstate);
	}
}

/* Adds each columnar scan's counters to its statement's (g_columnar_stat_statements). */
static bool
stat_walker(PlanState *ps, void *context)
{
	uint64		queryid = *(uint64 *) context;

	if (ps == NULL)
		return false;
	if (IsA(ps, CustomScanState) && ((CustomScanState *) ps)->methods == &columnar_exec_methods)
	{
		ColumnarScanState *s = (ColumnarScanState *) ps;

		if (s->ran)
			ce_stat_add(queryid, s->pages, (int64) s->removed, INSTR_TIME_GET_MILLISEC(s->time));
	}
	return planstate_tree_walker(ps, stat_walker, context);
}

static void
columnar_executor_end(QueryDesc *queryDesc)
{
	uint64		queryid = queryDesc->plannedstmt->queryId;

	if (queryid != 0 && queryDesc->planstate != NULL)
		(void) stat_walker(queryDesc->planstate, &queryid);
	if (prev_executor_end)
		prev_executor_end(queryDesc);
	else
		standard_ExecutorEnd(queryDesc);
}

static void
columnar_executor_start(QueryDesc *queryDesc, int eflags)
{
	if (prev_executor_start)
		prev_executor_start(queryDesc, eflags);
	else
		standard_ExecutorStart(queryDesc, eflags);
	fix_appends(queryDesc->planstate);
}


/* ---- Virtual columns for expressions ---- */

#if PG_VERSION_NUM >= 160000
/* Whether node is a JSON extraction (-> or ->>) of rel's columns and constants. */
static bool
json_extraction(Node *node, void *context)
{
	if (node == NULL)
		return false;
	if (IsA(node, Var))
		return ((Var *) node)->varlevelsup != 0 || ((Var *) node)->varattno <= 0;
	if (IsA(node, Const))
		return false;
	if (IsA(node, OpExpr))
	{
		OpExpr	   *op = (OpExpr *) node;
		char	   *name = get_opname(op->opno);
		Oid			left = list_length(op->args) == 2 ? exprType(linitial(op->args)) : InvalidOid;

		if (name == NULL || (strcmp(name, "->") != 0 && strcmp(name, "->>") != 0) ||
			(left != JSONOID && left != JSONBOID))
			return true;
		return expression_tree_walker(node, json_extraction, context);
	}
	return true;
}
#endif

/*
 * google_columnar_engine_internal.parse_expression(rel, expression):
 * an expression's node (varno 1), type and description (its text without
 * the spaces outside its literals: Google's "profile->>'email'"). Only ->
 * and ->> on json and jsonb columns are supported (add-frequent-expressions).
 */
PG_FUNCTION_INFO_V1(ce_parse_expression);
Datum
ce_parse_expression(PG_FUNCTION_ARGS)
{
#if PG_VERSION_NUM >= 160000
	Oid			relid = PG_GETARG_OID(0);
	char	   *src = text_to_cstring(PG_GETARG_TEXT_PP(1));
	StringInfoData sql;
	StringInfoData desc;
	List	   *raw;
	Query	   *q;
	Node	   *expr;
	TupleDesc	tupdesc;
	Datum		v[3];
	bool		n[3] = {0};
	bool		quoted = false;

	initStringInfo(&sql);
	appendStringInfo(&sql, "SELECT (%s) FROM ONLY %s", src,
					 quote_qualified_identifier(get_namespace_name(get_rel_namespace(relid)), get_rel_name(relid)));
	raw = raw_parser(sql.data, RAW_PARSE_DEFAULT);
	if (list_length(raw) != 1)
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("invalid expression \"%s\"", src)));
	q = parse_analyze_fixedparams(linitial_node(RawStmt, raw), sql.data, NULL, 0, NULL);
	if (q->commandType != CMD_SELECT || list_length(q->targetList) != 1 || list_length(q->rtable) != 1 ||
		q->jointree == NULL || q->jointree->quals != NULL || q->hasAggs || q->hasSubLinks || q->hasWindowFuncs ||
		q->hasTargetSRFs)
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("invalid expression \"%s\"", src)));
	expr = (Node *) linitial_node(TargetEntry, q->targetList)->expr;
	if (!IsA(expr, OpExpr) || json_extraction(expr, NULL))
		ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
						errmsg("unsupported expression \"%s\"", src),
						errdetail("Virtual columns support the -> and ->> operators on json and jsonb columns.")));
	initStringInfo(&desc);
	for (const char *p = src; *p; p++)
	{
		if (*p == '\'')
			quoted = !quoted;
		if (!quoted && isspace((unsigned char) *p))
			continue;
		appendStringInfoChar(&desc, *p);
	}
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	tupdesc = BlessTupleDesc(tupdesc);
	v[0] = CStringGetTextDatum(nodeToString(expr));
	v[1] = CStringGetTextDatum(format_type_be(exprType(expr)));
	v[2] = CStringGetTextDatum(desc.data);
	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, v, n)));
#else
	ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
					errmsg("virtual columns for expressions require PostgreSQL 16 or later")));
	PG_RETURN_NULL();
#endif
}

/* ---- The job scheduler: auto-columnarization and the index advisor ---- */

#define SCHED_LAUNCHER "google_job_scheduler"
#define SCHED_WORKER "google_job_scheduler worker"
#define SCHED_MAX_DBS 64

static volatile sig_atomic_t sched_reload = false;

static void
sched_sighup(SIGNAL_ARGS)
{
	int			save = errno;

	sched_reload = true;
	SetLatch(MyLatch);
	errno = save;
}

/*
 * parse_schedule reads 'EVERY N HOURS' or 'EVERY N DAYS' (HOUR and DAY
 * too), quotes allowed, into microseconds: def when it is empty or not one.
 */
static int64
parse_schedule(const char *v, int64 def)
{
	char		unit[16];
	long		n;
	char		buf[128];
	char	   *p = buf;

	if (v == NULL)
		return def;
	strlcpy(buf, v, sizeof(buf));
	while (*p == ' ' || *p == '\'' || *p == '"')
		p++;
	if (sscanf(p, "%*[Ee]%*[Vv]%*[Ee]%*[Rr]%*[Yy] %ld %15[A-Za-z]", &n, unit) != 2 || n <= 0 || n > INT_MAX)
		return def;
	if (pg_strcasecmp(unit, "HOURS") == 0 || pg_strcasecmp(unit, "HOUR") == 0)
		return (int64) n * USECS_PER_HOUR;
	if (pg_strcasecmp(unit, "DAYS") == 0 || pg_strcasecmp(unit, "DAY") == 0)
		return (int64) n * USECS_PER_DAY;
	return def;
}

/* A flag of a library this one need not load, as a boolean. */
static bool
flag_on(const char *name, bool def)
{
	const char *v = GetConfigOption(name, true, false);
	bool		b;

	if (v == NULL || !parse_bool(v, &b))
		return def;
	return b;
}

static int
flag_int(const char *name, int def)
{
	const char *v = GetConfigOption(name, true, false);

	return v == NULL || *v == '\0' ? def : atoi(v);
}

/* A job's interval: auto-columnarization's every hour, the advisor's every 24. */
static int64
job_interval(int job)
{
	if (job == JOB_COLUMNARIZATION)
		return parse_schedule(ce_schedule, USECS_PER_HOUR);
	return parse_schedule(GetConfigOption("google_db_advisor.auto_advisor_schedule", true, false), 24 * USECS_PER_HOUR);
}

/* Whether a job runs on this instance. */
static bool
job_enabled(int job)
{
	if (job == JOB_COLUMNARIZATION)
		return ce_enabled && ce_auto_columnarization;
	return flag_on("google_db_advisor.enabled", true) && flag_on("google_db_advisor.enable_auto_advisor", true);
}

/* The schedule of db's job, made when missing. The caller holds the lock exclusively. */
static CeSchedule *
schedule_of(Oid db, int job, bool create)
{
	for (int i = 0; i < ce_shared->nschedules; i++)
		if (ce_shared->schedules[i].dbid == db && ce_shared->schedules[i].job == job)
			return &ce_shared->schedules[i];
	if (!create || ce_shared->nschedules >= CE_MAX_SCHEDULES)
		return NULL;
	{
		CeSchedule *s = &ce_shared->schedules[ce_shared->nschedules++];

		memset(s, 0, sizeof(*s));
		s->dbid = db;
		s->job = job;
		/* The first run is a schedule's interval after the instance starts. */
		s->next = ce_shared->started + job_interval(job);
		return s;
	}
}

static Oid *
sched_databases(int *n)
{
	Relation	rel;
	TableScanDesc scan;
	HeapTuple	tup;
	Oid		   *dbs = MemoryContextAlloc(TopMemoryContext, SCHED_MAX_DBS * sizeof(Oid));

	*n = 0;
	StartTransactionCommand();
	(void) GetTransactionSnapshot();
	rel = table_open(DatabaseRelationId, AccessShareLock);
	scan = table_beginscan_catalog(rel, 0, NULL);
	while (HeapTupleIsValid(tup = heap_getnext(scan, ForwardScanDirection)) && *n < SCHED_MAX_DBS)
	{
		Form_pg_database db = (Form_pg_database) GETSTRUCT(tup);

		if (db->datallowconn && !db->datistemplate)
			dbs[(*n)++] = db->oid;
	}
	table_endscan(scan);
	table_close(rel, AccessShareLock);
	CommitTransactionCommand();
	return dbs;
}

/* Runs job in db in a worker, waiting for its end. */
static void
sched_run(Oid db, int job)
{
	BackgroundWorker w;
	BackgroundWorkerHandle *h;
	pid_t		pid;

	memset(&w, 0, sizeof(w));
	w.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
	w.bgw_start_time = BgWorkerStart_RecoveryFinished;
	w.bgw_restart_time = BGW_NEVER_RESTART;
	snprintf(w.bgw_library_name, sizeof(w.bgw_library_name), "google_columnar_engine");
	snprintf(w.bgw_function_name, sizeof(w.bgw_function_name), "ce_scheduler_worker");
	snprintf(w.bgw_name, sizeof(w.bgw_name), SCHED_WORKER);
	snprintf(w.bgw_type, sizeof(w.bgw_type), SCHED_WORKER);
	w.bgw_main_arg = ObjectIdGetDatum(db);
	memcpy(w.bgw_extra, &job, sizeof(job));
	w.bgw_notify_pid = MyProcPid;
	if (!RegisterDynamicBackgroundWorker(&w, &h))
	{
		ereport(LOG, (errmsg("google_columnar_engine: no background worker slot for a scheduled job")));
		return;
	}
	if (WaitForBackgroundWorkerStartup(h, &pid) == BGWH_STARTED)
		(void) WaitForBackgroundWorkerShutdown(h);
	pfree(h);
}

void
ce_scheduler_launcher(Datum arg)
{
	pqsignal(SIGHUP, sched_sighup);
	pqsignal(SIGTERM, die);
	BackgroundWorkerUnblockSignals();
	BackgroundWorkerInitializeConnection(NULL, NULL, 0);
	pgstat_report_appname(SCHED_LAUNCHER);
	LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
	ce_shared->scheduler = MyLatch;
	LWLockRelease(ce_shared->lock);
	for (;;)
	{
		int			n;
		Oid		   *dbs;
		TimestampTz now;
		TimestampTz wake;

		CHECK_FOR_INTERRUPTS();
		if (sched_reload)
		{
			sched_reload = false;
			ProcessConfigFile(PGC_SIGHUP);
		}
		dbs = sched_databases(&n);
		now = GetCurrentTimestamp();
		wake = now + 60 * USECS_PER_SEC;
		for (int i = 0; i < n; i++)
			for (int job = JOB_COLUMNARIZATION; job <= JOB_INDEX_ADVISOR; job++)
			{
				CeSchedule *s;
				bool		due;

				if (!job_enabled(job))
					continue;
				LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
				s = schedule_of(dbs[i], job, true);
				due = s != NULL && (s->now || s->next <= now);
				if (s != NULL && !due && s->next < wake)
					wake = s->next;
				LWLockRelease(ce_shared->lock);
				if (!due)
					continue;
				sched_run(dbs[i], job);
				now = GetCurrentTimestamp();
				LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
				s->now = false;
				s->next = now + job_interval(job);
				LWLockRelease(ce_shared->lock);
			}
		pfree(dbs);
		/*
		 * A run asked for while a job ran: waiting for the job's worker
		 * resets this latch, so the request is looked for here.
		 */
		LWLockAcquire(ce_shared->lock, LW_SHARED);
		for (int i = 0; i < ce_shared->nschedules; i++)
			if (ce_shared->schedules[i].now)
				wake = 0;
		LWLockRelease(ce_shared->lock);
		now = GetCurrentTimestamp();
		if (wake > now)
		{
			(void) WaitLatch(MyLatch, WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
							 (long) Min((wake - now) / 1000 + 1, 60 * 1000), PG_WAIT_EXTENSION);
			ResetLatch(MyLatch);
		}
	}
}

/* Runs sql in a transaction of its own; whether it ran without error. */
/*
 * SCHED_PATH sets the worker's search_path to an extension's schema and
 * public, so that its functions (in whichever schema it was created) and
 * the tables a workload names unqualified there are found.
 */
#define SCHED_PATH(ext) \
	"SELECT set_config('search_path', (SELECT quote_ident(n.nspname) FROM pg_extension e JOIN pg_namespace n " \
	"ON n.oid = e.extnamespace WHERE e.extname = '" ext "') || ', public', false)"

static bool
sched_sql(const char *sql, bool *result)
{
	MemoryContext ctx = CurrentMemoryContext;
	ResourceOwner owner = CurrentResourceOwner;
	bool		ok = true;

	SetCurrentStatementStartTimestamp();
	StartTransactionCommand();
	PG_TRY();
	{
		SPI_connect();
		PushActiveSnapshot(GetTransactionSnapshot());
		pgstat_report_activity(STATE_RUNNING, sql);
		if (SPI_execute(sql, false, 0) == SPI_OK_SELECT && result != NULL && SPI_processed == 1)
		{
			char	   *v = SPI_getvalue(SPI_tuptable->vals[0], SPI_tuptable->tupdesc, 1);

			*result = v != NULL && strcmp(v, "t") == 0;
		}
		SPI_finish();
		PopActiveSnapshot();
		CommitTransactionCommand();
	}
	PG_CATCH();
	{
		ErrorData  *e;

		MemoryContextSwitchTo(ctx);
		e = CopyErrorData();
		FlushErrorState();
		AbortCurrentTransaction();
		CurrentResourceOwner = owner;
		ereport(LOG, (errmsg("google_columnar_engine: scheduled job failed: %s", e->message)));
		FreeErrorData(e);
		ok = false;
	}
	PG_END_TRY();
	pgstat_report_activity(STATE_IDLE, NULL);
	return ok;
}

/*
 * A database's job: auto-columnarization (google_columnar_engine_recommend(),
 * manage-content-recommendations) or the index advisor's analysis
 * (google_db_advisor_recommend_indexes(), use-index-advisor), within
 * recommendation_max_time_in_seconds a run and
 * auto_advisor_max_time_in_seconds_per_day a day. It runs as the bootstrap
 * superuser, so the advisor analyzes every user's statements.
 */
void
ce_scheduler_worker(Datum arg)
{
	int			job;
	bool		has = false;
	bool		ok;
	CeSchedule *s;
	TimestampTz start;
	int64		today;

	memcpy(&job, MyBgworkerEntry->bgw_extra, sizeof(job));
	pqsignal(SIGTERM, die);
	BackgroundWorkerUnblockSignals();
	BackgroundWorkerInitializeConnectionByOid(DatumGetObjectId(arg), InvalidOid, 0);
	pgstat_report_appname(SCHED_WORKER);
	start = GetCurrentTimestamp();
	today = start / USECS_PER_DAY;
	if (job == JOB_COLUMNARIZATION)
	{
		if (!sched_sql("SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'google_columnar_engine')", &has) || !has)
			proc_exit(0);
		LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
		s = schedule_of(MyDatabaseId, job, true);
		if (s)
			s->last_start = start;
		LWLockRelease(ce_shared->lock);
		ok = sched_sql(SCHED_PATH("google_columnar_engine"), NULL) &&
			sched_sql("SELECT google_columnar_engine_recommend()", NULL);
	}
	else
	{
		int			per_run = flag_int("google_db_advisor.recommendation_max_time_in_seconds", 600);
		int			per_day = flag_int("google_db_advisor.auto_advisor_max_time_in_seconds_per_day", 1800);
		double		left;
		char		sql[256];

		if (!sched_sql("SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'google_db_advisor')", &has) || !has)
			proc_exit(0);
		LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
		s = schedule_of(MyDatabaseId, job, true);
		if (s && s->day != today)
		{
			s->day = today;
			s->used_s = 0;
		}
		left = s ? per_day - s->used_s : per_day;
		if (s && left > 0)
			s->last_start = start;
		LWLockRelease(ce_shared->lock);
		if (left <= 0)
			proc_exit(0);
		snprintf(sql, sizeof(sql), "SELECT set_config('statement_timeout', '%ld', false)",
				 (long) Max(1, Min((double) per_run, left)) * 1000L);
		(void) sched_sql(sql, NULL);
		ok = sched_sql(SCHED_PATH("google_db_advisor"), NULL) &&
			sched_sql("SELECT count(*) FROM google_db_advisor_recommend_indexes()", NULL);
	}
	LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
	s = schedule_of(MyDatabaseId, job, true);
	if (s)
	{
		s->last_end = GetCurrentTimestamp();
		s->runs++;
		s->failed = !ok;
		if (job == JOB_INDEX_ADVISOR)
			s->used_s += (double) (s->last_end - start) / USECS_PER_SEC;
	}
	LWLockRelease(ce_shared->lock);
	proc_exit(0);
}

/*
 * google_columnar_engine_internal.schedules(): this database's scheduled
 * jobs (g_columnar_schedules): their name, schedule, last start and end,
 * next run, runs and last status.
 */
PG_FUNCTION_INFO_V1(ce_schedules);
Datum
ce_schedules(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	static const char *const names[] = {"AUTO_COLUMNARIZATION", "INDEX_ADVISOR"};
	static const char *const flags[] = {"google_columnar_engine.auto_columnarization_schedule", "google_db_advisor.auto_advisor_schedule"};

	ce_srf(fcinfo);
	if (ce_shared == NULL)
		return (Datum) 0;
	for (int job = JOB_COLUMNARIZATION; job <= JOB_INDEX_ADVISOR; job++)
	{
		Datum		v[8];
		bool		n[8] = {0};
		CeSchedule *s;
		CeSchedule	copy;
		const char *sched = GetConfigOption(flags[job], true, false);
		char		def[32];

		if (!job_enabled(job))
			continue;
		LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
		s = schedule_of(MyDatabaseId, job, true);
		if (s)
			copy = *s;
		LWLockRelease(ce_shared->lock);
		if (s == NULL)
			continue;
		if (sched == NULL || *sched == '\0' || parse_schedule(sched, -1) < 0)
		{
			snprintf(def, sizeof(def), "EVERY %d HOURS", job == JOB_COLUMNARIZATION ? 1 : 24);
			sched = def;
		}
		v[0] = CStringGetTextDatum(names[job]);
		v[1] = CStringGetTextDatum(sched);
		n[2] = copy.last_start == 0;
		v[2] = TimestampTzGetDatum(copy.last_start);
		n[3] = copy.last_end == 0;
		v[3] = TimestampTzGetDatum(copy.last_end);
		v[4] = TimestampTzGetDatum(copy.now ? GetCurrentTimestamp() : copy.next);
		v[5] = Int64GetDatum(copy.runs);
		v[6] = CStringGetTextDatum(copy.runs == 0 ? "NONE YET" : copy.failed ? "FAILURE" : "SUCCESS");
		v[7] = BoolGetDatum(copy.now);
		tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, v, n);
	}
	return (Datum) 0;
}

/*
 * google_columnar_engine_internal.run_schedule(name): runs this database's
 * job now, rather than at its next time: alloydbsuperuser's members.
 */
PG_FUNCTION_INFO_V1(ce_run_schedule);
Datum
ce_run_schedule(PG_FUNCTION_ARGS)
{
	char	   *name = text_to_cstring(PG_GETARG_TEXT_PP(0));
	int			job = pg_strcasecmp(name, "AUTO_COLUMNARIZATION") == 0 ? JOB_COLUMNARIZATION :
		pg_strcasecmp(name, "INDEX_ADVISOR") == 0 ? JOB_INDEX_ADVISOR : -1;
	Oid			role = get_role_oid("alloydbsuperuser", true);
	CeSchedule *s;

	if (!superuser() && !(OidIsValid(role) && is_member_of_role(GetUserId(), role)))
		ereport(ERROR, (errcode(ERRCODE_INSUFFICIENT_PRIVILEGE), errmsg("permission denied to run schedule %s", name)));
	if (job < 0 || !job_enabled(job) || ce_shared == NULL)
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("no schedule \"%s\" on this instance", name)));
	LWLockAcquire(ce_shared->lock, LW_EXCLUSIVE);
	s = schedule_of(MyDatabaseId, job, true);
	if (s)
		s->now = true;
	if (ce_shared->scheduler)
		SetLatch(ce_shared->scheduler);
	LWLockRelease(ce_shared->lock);
	PG_RETURN_VOID();
}

void
_PG_init(void)
{
	DefineCustomBoolVariable("google_columnar_engine.enabled", "Enables the columnar engine", NULL,
							 &ce_enabled, false, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("google_columnar_engine.memory_size_in_mb", "Memory of the column store", NULL,
							&ce_memory_mb, 1024, 128, 262144, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_columnar_engine.enable_auto_columnarization", "Enables auto-columnarization", NULL,
							 &ce_auto_columnarization, true, PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomStringVariable("google_columnar_engine.relations", "Relations and columns populated into the column store", NULL,
							   &ce_relations, "", PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomStringVariable("google_columnar_engine.auto_columnarization_schedule", "Auto-columnarization's schedule", NULL,
							   &ce_schedule, "", PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_columnar_engine.enable_columnar_scan", "Enables columnar scans", NULL,
							 &ce_columnar_scan, true, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_columnar_engine.enable_vectorized_join", "Enables vectorized joins", NULL,
							 &ce_vectorized_join, false, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("google_columnar_engine.refresh_threshold_percentage", "Invalid blocks, in percent, that refresh a columnar unit", NULL,
							&ce_refresh_pct, 25, 1, 100, PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("google_columnar_engine.refresh_threshold_scan_count", "Scans that refresh a columnar unit", NULL,
							&ce_refresh_scans, 5, 0, INT_MAX, PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_columnar_engine.enable_iceberg_reads", "Enables Iceberg reads", NULL,
							 &ce_iceberg, false, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_columnar_engine.enable_virtual_columns_scan", "Enables virtual column scans", NULL,
							 &ce_virtual_columns, false, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_columnar_engine.enable_index_caching", "Enables vector index caching", NULL,
							 &ce_index_caching, false, PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("google_columnar_engine.population_heap_size_in_mb", "Heap of the population workers", NULL,
							&ce_heap_mb, 250, 0, INT_MAX, PGC_SIGHUP, 0, NULL, NULL, NULL);

	columnar_path_methods.CustomName = "columnar scan";
	columnar_path_methods.PlanCustomPath = columnar_plan_path;
	columnar_scan_methods.CustomName = "columnar scan";
	columnar_scan_methods.CreateCustomScanState = columnar_create_state;
	columnar_exec_methods.CustomName = "columnar scan";
	columnar_exec_methods.BeginCustomScan = columnar_begin;
	columnar_exec_methods.ExecCustomScan = columnar_exec;
	columnar_exec_methods.EndCustomScan = columnar_end;
	columnar_exec_methods.ReScanCustomScan = columnar_rescan;
	columnar_exec_methods.ExplainCustomScan = columnar_explain;
	RegisterCustomScanMethods(&columnar_scan_methods);

	prev_planner = planner_hook;
	planner_hook = columnar_planner;
	prev_rel_pathlist = set_rel_pathlist_hook;
	set_rel_pathlist_hook = columnar_rel_pathlist;
	prev_executor_start = ExecutorStart_hook;
	ExecutorStart_hook = columnar_executor_start;
	prev_executor_end = ExecutorEnd_hook;
	ExecutorEnd_hook = columnar_executor_end;
	prev_utility = ProcessUtility_hook;
	ProcessUtility_hook = columnar_utility;

	if (!process_shared_preload_libraries_in_progress)
		return;
	/* g_columnar_stat_statements' query IDs. */
	if (ce_enabled)
		EnableQueryId();
#if PG_VERSION_NUM >= 150000
	prev_shmem_request = shmem_request_hook;
	shmem_request_hook = ce_request;
#else
	ce_request();
#endif
	prev_shmem_startup = shmem_startup_hook;
	shmem_startup_hook = ce_startup;
	{
		BackgroundWorker w;

		memset(&w, 0, sizeof(w));
		w.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
		w.bgw_start_time = BgWorkerStart_RecoveryFinished;
		w.bgw_restart_time = 60;
		snprintf(w.bgw_library_name, sizeof(w.bgw_library_name), "google_columnar_engine");
		snprintf(w.bgw_function_name, sizeof(w.bgw_function_name), "ce_scheduler_launcher");
		snprintf(w.bgw_name, sizeof(w.bgw_name), SCHED_LAUNCHER);
		snprintf(w.bgw_type, sizeof(w.bgw_type), SCHED_LAUNCHER);
		RegisterBackgroundWorker(&w);
	}
}
