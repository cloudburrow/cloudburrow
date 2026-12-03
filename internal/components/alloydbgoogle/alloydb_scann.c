/*
 * alloydb_scann: CloudBurrow's emulation of AlloyDB's ScaNN index (#2317).
 *
 * Google publishes no source of alloydb_scann. This library gives its
 * documented SQL surface (docs.cloud.google.com/alloydb/docs/reference/ai/
 * scann-index-reference, ai/create-scann-index, ai/tune-indexes,
 * troubleshoot/troubleshoot-scann-indexes, read 2026-12-01): the scann
 * index access method with its options (mode, num_leaves, quantizer,
 * optimization, max_num_levels, auto_maintenance), its l2, dot_product and
 * cosine operator classes, its scann.* settings and its documented
 * build-time errors, over pgvector's IVFFlat (installed with vector): an
 * index of num_leaves partitions (IVFFlat's lists, at most 32768) whose
 * centroids k-means finds, searched num_leaves_to_search partitions at a
 * time (IVFFlat's probes). ScaNN's quantization (SQ8, AH), its PCA and
 * its multi-level trees are not emulated: vectors are kept and compared at
 * full precision (docs/gaps.md).
 *
 * Automatic maintenance (ai/maintain-vector-indexes, ai/create-scann-index,
 * reference/alloydb-flags, read 2026-12-01) runs in background workers:
 * a launcher, started when scann.enable_index_maintenance is on, wakes
 * every scann.maintenance_background_naptime_s and runs a worker in each
 * database, at most scann.max_background_workers at a time. A worker
 * rebuilds, with REINDEX INDEX CONCURRENTLY, each index whose
 * auto_maintenance is on (AUTO mode's default) that is due
 * (scann_internal.maintenance_due() in alloydb_scann--0.1.3.sql): a
 * deferred index once its table has the rows a build needs, and a built
 * one once a tenth of its rows have changed, with its centroids found
 * again and, as the table grew, more partitions ("splits large outlier
 * partitions").
 */
#include "postgres.h"

#include <math.h>

#include "access/amapi.h"
#include "access/heapam.h"
#include "access/htup_details.h"
#include "access/table.h"
#include "access/xact.h"
#include "catalog/pg_database.h"
#include "pgstat.h"
#include "postmaster/bgworker.h"
#include "storage/ipc.h"
#include "storage/latch.h"
#include "storage/proc.h"
#include "tcop/pquery.h"
#include "tcop/tcopprot.h"
#include "utils/memutils.h"
#include "utils/portal.h"
#include "utils/timestamp.h"
#include "access/genam.h"
#include "access/generic_xlog.h"
#include "access/reloptions.h"
#include "access/tableam.h"
#include "executor/tuptable.h"
#include "utils/snapmgr.h"
#include "catalog/pg_authid.h"
#include "nodes/pathnodes.h"
#include "catalog/namespace.h"
#include "catalog/pg_class.h"
#include "catalog/pg_type.h"
#include "commands/defrem.h"
#include "executor/spi.h"
#include "fmgr.h"
#include "funcapi.h"
#include "miscadmin.h"
#include "nodes/parsenodes.h"
#include "storage/bufmgr.h"
#include "tcop/utility.h"
#include "utils/acl.h"
#include "utils/array.h"
#include "utils/builtins.h"
#include "utils/guc.h"
#include "utils/lsyscache.h"
#include "utils/rel.h"
#include "catalog/pg_am.h"
#include "commands/explain.h"
#if PG_VERSION_NUM >= 180000
#include "commands/explain_format.h"
#include "commands/explain_state.h"
#endif
#include "executor/executor.h"
#include "nodes/extensible.h"
#include "nodes/nodeFuncs.h"
#include "nodes/tidbitmap.h"
#include "optimizer/cost.h"
#include "optimizer/optimizer.h"
#include "optimizer/pathnode.h"
#include "optimizer/paths.h"
#include "optimizer/plancat.h"
#include "optimizer/restrictinfo.h"
#include "utils/hsearch.h"
#include "utils/ruleutils.h"

PG_MODULE_MAGIC;

void		_PG_init(void);
PGDLLEXPORT void scann_maintenance_launcher(Datum arg);
PGDLLEXPORT void scann_maintenance_worker(Datum arg);

/* IVFFlat's on-disk metapage and list entries (pgvector 0.8.5's ivfflat.h). */
#define IVF_MAGIC 0x14FF1A7
#define IVF_HEAD_BLKNO 1
#define IVF_MAX_LISTS 32768

typedef struct IvfMeta
{
	uint32		magicNumber;
	uint32		version;
	uint16		dimensions;
	uint16		lists;
} IvfMeta;

typedef struct IvfOpaque
{
	BlockNumber nextblkno;
	uint16		unused;
	uint16		page_id;
} IvfOpaque;

typedef struct IvfList
{
	BlockNumber startPage;
	BlockNumber insertPage;
	/* the centroid follows */
} IvfList;

/*
 * The index's options. lists is IVFFlat's (IvfflatOptions' second field,
 * which IVFFlat's build reads): num_leaves, at most IVFFlat's 32768.
 */
typedef struct ScannOptions
{
	int32		vl_len_;
	int			lists;
	int			num_leaves;
	int			max_num_levels;
	int			auto_maintenance;	/* offsets of the string options */
	int			mode;
	int			quantizer;
	int			optimization;
} ScannOptions;

static relopt_kind scann_relopt_kind;

/* The scann.* settings. */
static int	num_leaves_to_search = 0;
static int	pct_leaves_to_search = 0;
static int	pre_reordering_num_neighbors = 0;
static int	num_search_threads = 2;
static int	max_num_leaves_to_search_pct = 15;
static int	satisfy_limit = 0;
static bool allow_blocked_operations = false;
static bool enable_preview_features = false;
static bool enable_index_with_insufficient_data = false;
static bool enable_index_maintenance = true;
static int	maintenance_naptime = 60;
static int	max_background_workers = 1;
static int	max_allowed_num_levels = 2;
static bool enable_pca = true;

/*
 * The partitions the next build makes, when maintenance sets them
 * (scann_internal.set_build_leaves): 0, the index's own.
 */
static int	build_leaves = 0;

static const struct config_enum_entry satisfy_limit_options[] = {
	{"off", 0, false},
	{"relaxed_order", 1, false},
	{NULL, 0, false}
};

/* IVFFlat's handler and the callbacks this wraps. */
static PGFunction ivf_handler = NULL;
static ambuild_function ivf_build = NULL;
static ambeginscan_function ivf_beginscan = NULL;
static amcostestimate_function ivf_costestimate = NULL;

static ProcessUtility_hook_type prev_utility = NULL;

static const char *
opt_string(ScannOptions *o, int offset, const char *def)
{
	if (o == NULL || offset == 0)
		return def;
	return (const char *) o + offset;
}

static void
validate_mode(const char *v)
{
	if (v && pg_strcasecmp(v, "AUTO") != 0 && pg_strcasecmp(v, "MANUAL") != 0)
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
						errmsg("invalid value for parameter \"mode\": \"%s\"", v),
						errdetail("Valid values are \"AUTO\" and \"MANUAL\".")));
}

static void
validate_quantizer(const char *v)
{
	if (v && pg_strcasecmp(v, "SQ8") != 0 && pg_strcasecmp(v, "AH") != 0 && pg_strcasecmp(v, "FLAT") != 0)
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
						errmsg("invalid value for parameter \"quantizer\": \"%s\"", v),
						errdetail("Valid values are \"SQ8\", \"AH\" and \"FLAT\".")));
}

static void
validate_auto_maintenance(const char *v)
{
	bool		b;

	if (v && !parse_bool(v, &b))
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
						errmsg("invalid value for parameter \"auto_maintenance\": \"%s\"", v),
						errdetail("Valid values are \"on\" and \"off\".")));
}

static void
validate_optimization(const char *v)
{
	if (v && pg_strcasecmp(v, "SEARCH_OPTIMIZED") != 0 && pg_strcasecmp(v, "BALANCED") != 0)
		ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
						errmsg("invalid value for parameter \"optimization\": \"%s\"", v),
						errdetail("Valid values are \"SEARCH_OPTIMIZED\" and \"BALANCED\".")));
}

/* Whether o's mode is AUTO: set so, or not set without num_leaves. */
static bool
is_auto(ScannOptions *o)
{
	const char *mode = opt_string(o, o ? o->mode : 0, NULL);

	if (mode)
		return pg_strcasecmp(mode, "AUTO") == 0;
	return o == NULL || o->num_leaves == 0;
}

/*
 * Whether o's index is maintained automatically: its auto_maintenance, by
 * default on in AUTO mode and off in MANUAL mode.
 */
static bool
is_maintained(ScannOptions *o)
{
	const char *v = opt_string(o, o ? o->auto_maintenance : 0, NULL);
	bool		b;

	if (v && parse_bool(v, &b))
		return b;
	return is_auto(o);
}

static bytea *
scann_options(Datum reloptions, bool validate)
{
	static const relopt_parse_elt tab[] = {
		{"num_leaves", RELOPT_TYPE_INT, offsetof(ScannOptions, num_leaves)},
		{"max_num_levels", RELOPT_TYPE_INT, offsetof(ScannOptions, max_num_levels)},
		{"auto_maintenance", RELOPT_TYPE_STRING, offsetof(ScannOptions, auto_maintenance)},
		{"mode", RELOPT_TYPE_STRING, offsetof(ScannOptions, mode)},
		{"quantizer", RELOPT_TYPE_STRING, offsetof(ScannOptions, quantizer)},
		{"optimization", RELOPT_TYPE_STRING, offsetof(ScannOptions, optimization)},
	};
	ScannOptions *o;

	o = (ScannOptions *) build_reloptions(reloptions, validate, scann_relopt_kind,
										  sizeof(ScannOptions), tab, lengthof(tab));
	if (o == NULL)
		return NULL;
	o->lists = o->num_leaves > 0 ? Min(o->num_leaves, IVF_MAX_LISTS) : 1;
	if (validate)
	{
		if (opt_string(o, o->optimization, NULL) && !is_auto(o))
			ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
							errmsg("parameter \"optimization\" requires mode AUTO")));
		if (!is_auto(o) && o->num_leaves == 0)
			ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
							errmsg("parameter \"num_leaves\" is required with mode MANUAL")));
		if (is_auto(o) && o->num_leaves != 0 && opt_string(o, o->mode, NULL))
			ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
							errmsg("parameter \"num_leaves\" cannot be set with mode AUTO")));
		if (o->max_num_levels > max_allowed_num_levels && o->max_num_levels == 3)
			ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
							errmsg("max_num_levels 3 requires scann.max_allowed_num_levels to be 3")));
	}
	return (bytea *) o;
}

/* The index's metapage's partition count, 0 when it has none. */
static int
index_lists(Relation index)
{
	Buffer		buf;
	Page		page;
	IvfMeta    *meta;
	int			lists = 0;

	if (RelationGetNumberOfBlocks(index) == 0)
		return 0;
	buf = ReadBuffer(index, 0);
	LockBuffer(buf, BUFFER_LOCK_SHARE);
	page = BufferGetPage(buf);
	meta = (IvfMeta *) PageGetContents(page);
	if (meta->magicNumber == IVF_MAGIC)
		lists = meta->lists;
	UnlockReleaseBuffer(buf);
	return lists;
}

/* The partitions a search reads of an index of lists. */
static int
leaves_to_search(int lists)
{
	int			n;

	if (pct_leaves_to_search > 0)
		n = (int) ceil(lists * pct_leaves_to_search / 100.0);
	else if (num_leaves_to_search > 0)
		n = num_leaves_to_search;
	else
		n = (int) ceil(lists / 100.0);
	return Max(1, Min(n, Max(lists, 1)));
}

/* Sets IVFFlat's search settings for the scan of index, at a new nest level. */
static int
push_search(Relation index)
{
	int			nest = NewGUCNestLevel();
	int			lists = index_lists(index);
	int			probes = leaves_to_search(lists);
	char		buf[32];

	snprintf(buf, sizeof(buf), "%d", probes);
	(void) set_config_option("ivfflat.probes", buf, PGC_USERSET, PGC_S_SESSION, GUC_ACTION_SAVE, true, 0, false);
	if (satisfy_limit == 1)
	{
		int			max = (int) ceil(Max(lists, 1) * max_num_leaves_to_search_pct / 100.0);

		snprintf(buf, sizeof(buf), "%d", Max(max, probes));
		(void) set_config_option("ivfflat.iterative_scan", "relaxed_order", PGC_USERSET, PGC_S_SESSION, GUC_ACTION_SAVE, true, 0, false);
		(void) set_config_option("ivfflat.max_probes", buf, PGC_USERSET, PGC_S_SESSION, GUC_ACTION_SAVE, true, 0, false);
	}
	return nest;
}

static IndexScanDesc
scann_beginscan(Relation index, int nkeys, int norderbys)
{
	int			nest = push_search(index);
	IndexScanDesc scan = ivf_beginscan(index, nkeys, norderbys);

	AtEOXact_GUC(true, nest);
	return scan;
}

static void
scann_costestimate(PlannerInfo *root, IndexPath *path, double loop_count, Cost *startup, Cost *total,
				   Selectivity *sel, double *corr, double *pages)
{
	Relation	index = index_open(path->indexinfo->indexoid, NoLock);
	int			nest = push_search(index);

	index_close(index, NoLock);
	ivf_costestimate(root, path, loop_count, startup, total, sel, corr, pages);
	AtEOXact_GUC(true, nest);
}

static void
build_error(Relation heap, Relation index, const char *code, const char *fmt,...) pg_attribute_printf(4, 5);

static void
build_error(Relation heap, Relation index, const char *code, const char *fmt,...)
{
	char		detail[512];
	va_list		ap;

	va_start(ap, fmt);
	vsnprintf(detail, sizeof(detail), fmt, ap);
	va_end(ap);
	ereport(ERROR,
			(errcode(strcmp(code, "FAILED_PRECONDITION") == 0 ? ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE : ERRCODE_INVALID_PARAMETER_VALUE),
			 errmsg("Cannot create ScaNN index \"%s\" for table \"%s\", error: %s: %s",
					RelationGetRelationName(index), RelationGetRelationName(heap), code, detail)));
}

/*
 * The rows of heap, counted by a scan of it (not by SPI, whose planning
 * would open the index a REINDEX is building).
 */
static int64
heap_rows(Relation heap)
{
	Snapshot	snap = RegisterSnapshot(GetLatestSnapshot());
	TableScanDesc scan = table_beginscan(heap, snap, 0, NULL);
	TupleTableSlot *slot = table_slot_create(heap, NULL);
	int64		rows = 0;

	while (table_scan_getnextslot(scan, ForwardScanDirection, slot))
	{
		rows++;
		CHECK_FOR_INTERRUPTS();
	}
	ExecDropSingleTupleTableSlot(slot);
	table_endscan(scan);
	UnregisterSnapshot(snap);
	return rows;
}

/*
 * Records the index's row count at creation, its table's counters then,
 * and whether its build is deferred, as the bootstrap superuser.
 *
 * The counters are pg_stat_all_tables' plus this backend's own not yet
 * reported (pg_stat_get_xact_*: its pending counts, the current
 * transaction's among them). A backend reports its counts only once idle,
 * and at most once a second, so the shared counters alone missed the rows
 * a session had just written: an INSERT of 20,000 rows and then CREATE
 * INDEX recorded ins 0, and once the INSERT's counts were reported the new
 * index had "changed" by all its rows, was due (maintenance_due), and was
 * rebuilt by the maintenance worker with REINDEX INDEX CONCURRENTLY while
 * the session went on with the table (PR #2456's run 47181621262,
 * TestAlloyDBExtensionsPostgres17/2317/vector_recall: "ANALYZE t1: ERROR:
 * deadlock detected").
 */
static void
record_creation(Relation heap, Relation index, int64 rows, bool deferred)
{
	Oid			save_user;
	int			save_sec;
	StringInfoData q;
	Oid			nsp = get_namespace_oid("scann_internal", true);

	if (!OidIsValid(nsp))
		return;
	initStringInfo(&q);
	appendStringInfo(&q,
					 "INSERT INTO scann_internal.index_creation (indexrelid, rows, ins, upd, del, deferred) "
					 "SELECT %u, " INT64_FORMAT ", coalesce(n_tup_ins, 0) + pg_stat_get_xact_tuples_inserted(%u), "
					 "coalesce(n_tup_upd - n_tup_hot_upd, 0) + pg_stat_get_xact_tuples_updated(%u) - pg_stat_get_xact_tuples_hot_updated(%u), "
					 "coalesce(n_tup_del, 0) + pg_stat_get_xact_tuples_deleted(%u), %s "
					 "FROM (SELECT 1) one LEFT JOIN pg_stat_all_tables ON relid = %u "
					 "ON CONFLICT (indexrelid) DO UPDATE SET rows = excluded.rows, ins = excluded.ins, upd = excluded.upd, del = excluded.del, "
					 "deferred = excluded.deferred; "
					 "DELETE FROM scann_internal.index_creation WHERE NOT EXISTS (SELECT 1 FROM pg_class WHERE oid = indexrelid)",
					 RelationGetRelid(index), rows, RelationGetRelid(heap), RelationGetRelid(heap), RelationGetRelid(heap),
					 RelationGetRelid(heap), deferred ? "true" : "false", RelationGetRelid(heap));
	GetUserIdAndSecContext(&save_user, &save_sec);
	SetUserIdAndSecContext(BOOTSTRAP_SUPERUSERID, save_sec | SECURITY_LOCAL_USERID_CHANGE | SECURITY_RESTRICTED_OPERATION);
	SPI_connect();
	SPI_execute(q.data, false, 0);
	SPI_finish();
	SetUserIdAndSecContext(save_user, save_sec);
}

static IndexBuildResult *
scann_build(Relation heap, Relation index, IndexInfo *info)
{
	ScannOptions *o = (ScannOptions *) index->rd_options;
	bool		bypass = allow_blocked_operations;
	int64		rows = heap_rows(heap);
	int			leaves;
	bool		insufficient;
	bool		deferred = false;
	ScannOptions *built;

	if (is_auto(o))
	{
		insufficient = rows < 10000;
		/* tune-indexes: num_leaves = power(rows, 1/2) for a two-level tree. */
		leaves = (int) Max(1, Min((int64) round(sqrt((double) rows)), IVF_MAX_LISTS));
	}
	else
	{
		leaves = o->num_leaves;
		insufficient = rows <= leaves;
	}
	if (build_leaves > 0)
		leaves = build_leaves;

	/*
	 * Deferred index creation (create-scann-index): with maintenance and
	 * scann.enable_preview_features or enable_index_with_insufficient_data
	 * on, and allow_blocked_operations off, an index whose table has too
	 * few rows is made now, every row in one partition, and built by
	 * maintenance once the table reaches the rows its build needs. A
	 * manually-tuned index needs auto_maintenance on.
	 */
	if (insufficient && !bypass && enable_index_maintenance &&
		(enable_preview_features || enable_index_with_insufficient_data) && is_maintained(o))
	{
		deferred = true;
		leaves = 1;
	}
	else if (!bypass)
	{
		if (rows == 0)
			build_error(heap, index, "FAILED_PRECONDITION",
						"Cannot create ScaNN index \"%s\" with empty table \"%s\". Once the table is populated with data, create the index. See documentation to bypass this validation.",
						RelationGetRelationName(index), RelationGetRelationName(heap));
		if (is_auto(o) && rows < 10000)
			build_error(heap, index, "FAILED_PRECONDITION", "Number of rows: " INT64_FORMAT " must be 10000 or more.", rows);
		if (!is_auto(o))
		{
			if (rows == 1)
				build_error(heap, index, "INVALID_ARGUMENT", "Number of samples \"" INT64_FORMAT "\" must be larger than 1 and the number of leaves \"%d\"", rows, leaves);
			if (rows <= leaves)
				build_error(heap, index, "INVALID_ARGUMENT", "Number of rows (" INT64_FORMAT ") must be larger than (%d).", rows, leaves);
		}
	}
	leaves = Max(1, Min(leaves, IVF_MAX_LISTS));
	/* IVFFlat's build reads its lists from the index's options. */
	built = (ScannOptions *) MemoryContextAllocZero(index->rd_indexcxt, o ? VARSIZE(o) : sizeof(ScannOptions));
	if (o)
		memcpy(built, o, VARSIZE(o));
	else
		SET_VARSIZE(built, sizeof(ScannOptions));
	built->lists = leaves;
	index->rd_options = (bytea *) built;
	record_creation(heap, index, rows, deferred);
	if (rows < leaves)
	{
		/* A bypassed build: IVFFlat's "little data" notice is not AlloyDB's. */
		int			nest = NewGUCNestLevel();
		IndexBuildResult *res;

		(void) set_config_option("client_min_messages", "warning", PGC_USERSET, PGC_S_SESSION, GUC_ACTION_SAVE, true, 0, false);
		res = ivf_build(heap, index, info);
		AtEOXact_GUC(true, nest);
		return res;
	}
	return ivf_build(heap, index, info);
}

static void
load_ivfflat(void)
{
	if (ivf_handler == NULL)
		ivf_handler = load_external_function("$libdir/vector", "ivfflathandler", true, NULL);
}

PG_FUNCTION_INFO_V1(scann_handler);
Datum
scann_handler(PG_FUNCTION_ARGS)
{
	IndexAmRoutine *ivf;
	IndexAmRoutine *r = makeNode(IndexAmRoutine);

	load_ivfflat();
	ivf = (IndexAmRoutine *) DatumGetPointer(DirectFunctionCall1(ivf_handler, (Datum) 0));
	memcpy(r, ivf, sizeof(IndexAmRoutine));
	ivf_build = ivf->ambuild;
	ivf_beginscan = ivf->ambeginscan;
	ivf_costestimate = ivf->amcostestimate;
	r->amoptions = scann_options;
	r->ambuild = scann_build;
	r->ambeginscan = scann_beginscan;
	r->amcostestimate = scann_costestimate;
	PG_RETURN_POINTER(r);
}

/*
 * scann_partition_sizes(index) is each partition's row count: the
 * entries on each IVFFlat list's pages.
 */
PG_FUNCTION_INFO_V1(scann_partition_sizes);
Datum
scann_partition_sizes(PG_FUNCTION_ARGS)
{
	Oid			relid = PG_GETARG_OID(0);
	Relation	index = index_open(relid, AccessShareLock);
	BlockNumber blk = IVF_HEAD_BLKNO;
	List	   *starts = NIL;
	ListCell   *lc;
	Datum	   *counts;
	int			n = 0;

	if (index_lists(index) == 0)
	{
		index_close(index, AccessShareLock);
		PG_RETURN_ARRAYTYPE_P(construct_empty_array(INT8OID));
	}
	while (BlockNumberIsValid(blk))
	{
		Buffer		buf = ReadBuffer(index, blk);
		Page		page;
		OffsetNumber off,
					max;

		LockBuffer(buf, BUFFER_LOCK_SHARE);
		page = BufferGetPage(buf);
		max = PageGetMaxOffsetNumber(page);
		for (off = FirstOffsetNumber; off <= max; off = OffsetNumberNext(off))
		{
			IvfList    *l = (IvfList *) PageGetItem(page, PageGetItemId(page, off));

			starts = lappend_int(starts, (int) l->startPage);
		}
		blk = ((IvfOpaque *) PageGetSpecialPointer(page))->nextblkno;
		UnlockReleaseBuffer(buf);
	}
	counts = palloc(sizeof(Datum) * Max(list_length(starts), 1));
	foreach(lc, starts)
	{
		BlockNumber b = (BlockNumber) lfirst_int(lc);
		int64		c = 0;

		while (BlockNumberIsValid(b))
		{
			Buffer		buf = ReadBuffer(index, b);
			Page		page;
			OffsetNumber off,
						max;

			LockBuffer(buf, BUFFER_LOCK_SHARE);
			page = BufferGetPage(buf);
			max = PageGetMaxOffsetNumber(page);
			for (off = FirstOffsetNumber; off <= max; off = OffsetNumberNext(off))
			{
				ItemId		id = PageGetItemId(page, off);

				if (ItemIdIsNormal(id) && !ItemIdIsDead(id))
					c++;
			}
			b = ((IvfOpaque *) PageGetSpecialPointer(page))->nextblkno;
			UnlockReleaseBuffer(buf);
		}
		counts[n++] = Int64GetDatum(c);
	}
	index_close(index, AccessShareLock);
	PG_RETURN_ARRAYTYPE_P(construct_array(counts, n, INT8OID, 8, FLOAT8PASSBYVAL, TYPALIGN_DOUBLE));
}

/* scann_num_leaves(index) is the index's partition count. */
PG_FUNCTION_INFO_V1(scann_num_leaves);
Datum
scann_num_leaves(PG_FUNCTION_ARGS)
{
	Relation	index = index_open(PG_GETARG_OID(0), AccessShareLock);
	int			lists = index_lists(index);

	index_close(index, AccessShareLock);
	PG_RETURN_INT32(lists);
}


/*
 * scann_internal.set_build_leaves(n) sets the partitions the next builds in
 * this session make, 0 for each index's own (maintenance's split).
 */
PG_FUNCTION_INFO_V1(scann_set_build_leaves);
Datum
scann_set_build_leaves(PG_FUNCTION_ARGS)
{
	build_leaves = PG_ARGISNULL(0) ? 0 : Max(0, PG_GETARG_INT32(0));
	PG_RETURN_VOID();
}

/* ---- Automatic maintenance's background workers ---- */

#define MAINT_LAUNCHER "ScaNN index maintenance launcher"
#define MAINT_WORKER "ScaNN index maintenance worker"

static volatile sig_atomic_t maint_reload = false;

static void
maint_sighup(SIGNAL_ARGS)
{
	int			save = errno;

	maint_reload = true;
	SetLatch(MyLatch);
	errno = save;
}

/* The databases a worker may connect to. */
static Oid *
maint_databases(int *n)
{
	Relation	rel;
	TableScanDesc scan;
	HeapTuple	tup;
	int			cap = 16;
	Oid		   *dbs = MemoryContextAlloc(TopMemoryContext, cap * sizeof(Oid));

	*n = 0;
	StartTransactionCommand();
	(void) GetTransactionSnapshot();
	rel = table_open(DatabaseRelationId, AccessShareLock);
	scan = table_beginscan_catalog(rel, 0, NULL);
	while (HeapTupleIsValid(tup = heap_getnext(scan, ForwardScanDirection)))
	{
		Form_pg_database db = (Form_pg_database) GETSTRUCT(tup);

		if (!db->datallowconn || db->datistemplate)
			continue;
		if (*n == cap)
		{
			cap *= 2;
			dbs = repalloc(dbs, cap * sizeof(Oid));
		}
		dbs[(*n)++] = db->oid;
	}
	table_endscan(scan);
	table_close(rel, AccessShareLock);
	CommitTransactionCommand();
	return dbs;
}

/* One run: a worker a database, at most max_background_workers at once. */
static void
maint_run(void)
{
	int			n;
	Oid		   *dbs = maint_databases(&n);
	int			workers = Max(1, max_background_workers);
	BackgroundWorkerHandle **running = palloc0(sizeof(BackgroundWorkerHandle *) * workers);

	for (int i = 0; i < n; i++)
	{
		BackgroundWorker w;
		BackgroundWorkerHandle *h;
		int			slot = -1;
		pid_t		pid;

		/* A free slot, waiting for a running worker's end when none is. */
		for (;;)
		{
			for (int k = 0; k < workers && slot < 0; k++)
			{
				if (running[k] == NULL)
					slot = k;
				else if (GetBackgroundWorkerPid(running[k], &pid) == BGWH_STOPPED)
				{
					pfree(running[k]);
					running[k] = NULL;
					slot = k;
				}
			}
			if (slot >= 0)
				break;
			(void) WaitLatch(MyLatch, WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH, 1000L, PG_WAIT_EXTENSION);
			ResetLatch(MyLatch);
			CHECK_FOR_INTERRUPTS();
		}
		memset(&w, 0, sizeof(w));
		w.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
		w.bgw_start_time = BgWorkerStart_RecoveryFinished;
		w.bgw_restart_time = BGW_NEVER_RESTART;
		snprintf(w.bgw_library_name, sizeof(w.bgw_library_name), "alloydb_scann");
		snprintf(w.bgw_function_name, sizeof(w.bgw_function_name), "scann_maintenance_worker");
		snprintf(w.bgw_name, sizeof(w.bgw_name), MAINT_WORKER);
		snprintf(w.bgw_type, sizeof(w.bgw_type), MAINT_WORKER);
		w.bgw_main_arg = ObjectIdGetDatum(dbs[i]);
		w.bgw_notify_pid = MyProcPid;
		if (!RegisterDynamicBackgroundWorker(&w, &h))
		{
			ereport(LOG, (errmsg("alloydb_scann: no background worker slot for ScaNN index maintenance")));
			break;
		}
		running[slot] = h;
	}
	for (int k = 0; k < workers; k++)
		if (running[k] != NULL)
		{
			(void) WaitForBackgroundWorkerShutdown(running[k]);
			pfree(running[k]);
		}
	pfree(running);
	pfree(dbs);
}

void
scann_maintenance_launcher(Datum arg)
{
	pqsignal(SIGHUP, maint_sighup);
	pqsignal(SIGTERM, die);
	BackgroundWorkerUnblockSignals();
	/* No database: the launcher reads only pg_database. */
	BackgroundWorkerInitializeConnection(NULL, NULL, 0);
	pgstat_report_appname(MAINT_LAUNCHER);
	for (;;)
	{
		TimestampTz next;

		CHECK_FOR_INTERRUPTS();
		if (maint_reload)
		{
			maint_reload = false;
			ProcessConfigFile(PGC_SIGHUP);
		}
		next = TimestampTzPlusMilliseconds(GetCurrentTimestamp(), (int64) maintenance_naptime * 1000);
		maint_run();
		for (;;)
		{
			long		ms = TimestampDifferenceMilliseconds(GetCurrentTimestamp(), next);

			if (ms <= 0)
				break;
			(void) WaitLatch(MyLatch, WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH, ms, PG_WAIT_EXTENSION);
			ResetLatch(MyLatch);
			CHECK_FOR_INTERRUPTS();
			if (maint_reload)
			{
				maint_reload = false;
				ProcessConfigFile(PGC_SIGHUP);
			}
		}
	}
}

/*
 * Runs sql in a transaction of its own; the first two columns of its rows,
 * copied into TopMemoryContext, when out is not NULL.
 */
static int
maint_sql(const char *sql, char ***col1, char ***col2)
{
	int			n = 0;

	SetCurrentStatementStartTimestamp();
	StartTransactionCommand();
	SPI_connect();
	PushActiveSnapshot(GetTransactionSnapshot());
	pgstat_report_activity(STATE_RUNNING, sql);
	if (SPI_execute(sql, false, 0) == SPI_OK_SELECT && col1 != NULL)
	{
		n = (int) SPI_processed;
		*col1 = MemoryContextAlloc(TopMemoryContext, (n + 1) * sizeof(char *));
		if (col2)
			*col2 = MemoryContextAlloc(TopMemoryContext, (n + 1) * sizeof(char *));
		for (int i = 0; i < n; i++)
		{
			char	   *v = SPI_getvalue(SPI_tuptable->vals[i], SPI_tuptable->tupdesc, 1);

			(*col1)[i] = v == NULL ? NULL : MemoryContextStrdup(TopMemoryContext, v);
			if (col2)
			{
				v = SPI_getvalue(SPI_tuptable->vals[i], SPI_tuptable->tupdesc, 2);
				(*col2)[i] = v == NULL ? NULL : MemoryContextStrdup(TopMemoryContext, v);
			}
		}
	}
	SPI_finish();
	PopActiveSnapshot();
	CommitTransactionCommand();
	pgstat_report_activity(STATE_IDLE, NULL);
	return n;
}

/*
 * Runs sql, one statement, as a client's top-level statement in a
 * transaction of its own: REINDEX INDEX CONCURRENTLY, which cannot run
 * inside a function. That statement commits and starts transactions of its
 * own as it goes, so its text, parse tree and plan live, as a client's do
 * in MessageContext, in a context that outlasts them: kept in the first
 * transaction's memory, they were freed under it at its first commit, and
 * the worker crashed reading them.
 */
static void
maint_toplevel(const char *sql)
{
	MemoryContext stmt = AllocSetContextCreate(TopMemoryContext, "ScaNN maintenance statement",
											   ALLOCSET_DEFAULT_SIZES);
	MemoryContext old;
	List	   *parsed;
	RawStmt    *raw;
	List	   *queries;
	List	   *plans;
	Portal		portal;
	QueryCompletion qc;

	SetCurrentStatementStartTimestamp();
	StartTransactionCommand();
	old = MemoryContextSwitchTo(stmt);
	sql = pstrdup(sql);
	debug_query_string = sql;
	pgstat_report_activity(STATE_RUNNING, sql);
	parsed = pg_parse_query(sql);
	raw = linitial_node(RawStmt, parsed);
#if PG_VERSION_NUM >= 150000
	queries = pg_analyze_and_rewrite_fixedparams(raw, sql, NULL, 0, NULL);
#else
	queries = pg_analyze_and_rewrite(raw, sql, NULL, 0, NULL);
#endif
	plans = pg_plan_queries(queries, sql, CURSOR_OPT_PARALLEL_OK, NULL);
	MemoryContextSwitchTo(old);
	portal = CreatePortal("", true, true);
	portal->visible = false;
	PortalDefineQuery(portal, NULL, sql, CreateCommandTag(raw->stmt), plans, NULL);
	PortalStart(portal, NULL, 0, InvalidSnapshot);
	InitializeQueryCompletion(&qc);
#if PG_VERSION_NUM >= 180000
	(void) PortalRun(portal, FETCH_ALL, true, None_Receiver, None_Receiver, &qc);
#else
	(void) PortalRun(portal, FETCH_ALL, true, true, None_Receiver, None_Receiver, &qc);
#endif
	PortalDrop(portal, false);
	CommitTransactionCommand();
	pgstat_report_activity(STATE_IDLE, NULL);
	debug_query_string = NULL;
	MemoryContextDelete(stmt);
}

/*
 * A database's maintenance: each due index rebuilt concurrently, with the
 * partitions scann_internal.maintenance_due() gives it. The worker runs as
 * the bootstrap superuser, with the database's settings ("The automatic
 * index creation background process uses database-level flag values").
 */
void
scann_maintenance_worker(Datum arg)
{
	char	  **has = NULL;
	char	  **names = NULL;
	char	  **leaves = NULL;
	int			n;

	pqsignal(SIGTERM, die);
	BackgroundWorkerUnblockSignals();
	BackgroundWorkerInitializeConnectionByOid(DatumGetObjectId(arg), InvalidOid, 0);
	pgstat_report_appname(MAINT_WORKER);
	if (maint_sql("SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'alloydb_scann') "
				  "AND to_regproc('scann_internal.maintenance_due') IS NOT NULL", &has, NULL) != 1 ||
		has[0] == NULL || strcmp(has[0], "t") != 0)
		proc_exit(0);
	n = maint_sql("SELECT format('%s', index), leaves FROM scann_internal.maintenance_due()", &names, &leaves);
	for (int i = 0; i < n; i++)
	{
		StringInfoData q;

		if (names[i] == NULL)
			continue;
		build_leaves = leaves[i] ? atoi(leaves[i]) : 0;
		initStringInfo(&q);
		appendStringInfo(&q, "REINDEX INDEX CONCURRENTLY %s", names[i]);
		ereport(LOG, (errmsg("alloydb_scann: automatic maintenance of ScaNN index %s", names[i])));
		maint_toplevel(q.data);
		build_leaves = 0;
	}
	proc_exit(0);
}

/*
 * A ScaNN index on a partitioned table's parent is refused, as AlloyDB
 * refuses it, unless scann.allow_blocked_operations is on.
 */
static void
scann_utility(PlannedStmt *pstmt, const char *queryString, bool readOnlyTree,
			  ProcessUtilityContext context, ParamListInfo params,
			  QueryEnvironment *queryEnv, DestReceiver *dest, QueryCompletion *qc)
{
	Node	   *parsetree = pstmt->utilityStmt;

	if (IsA(parsetree, IndexStmt) && !allow_blocked_operations)
	{
		IndexStmt  *stmt = (IndexStmt *) parsetree;

		if (stmt->accessMethod && pg_strcasecmp(stmt->accessMethod, "scann") == 0)
		{
			Oid			relid = RangeVarGetRelid(stmt->relation, NoLock, true);

			if (OidIsValid(relid) && get_rel_relkind(relid) == RELKIND_PARTITIONED_TABLE)
			{
				const char *name = stmt->idxname;

				if (name == NULL)
				{
					IndexElem  *e = linitial_node(IndexElem, stmt->indexParams);

					name = ChooseRelationName(stmt->relation->relname, e->name ? e->name : "expr", "idx",
											  get_rel_namespace(relid), false);
				}
				ereport(ERROR,
						(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
						 errmsg("Cannot create ScaNN index \"%s\" for parent partition table \"%s\". Create ScaNN indexes on the child tables instead. See documentation to bypass this validation.",
								name, stmt->relation->relname)));
			}
		}
	}
	if (prev_utility)
		prev_utility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
	else
		standard_ProcessUtility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
}

/* ---- Filtered vector search: inline and adaptive filtering ---- */

/*
 * Inline filtering (ai/filtered-vector-search-overview, read 2026-12-02):
 * a nearest-neighbour search of a ScaNN index whose table's filter a
 * B-tree (or other bitmap-capable) index answers is planned, besides
 * PostgreSQL's pre-filtering (a Bitmap Heap Scan sorted) and
 * post-filtering (the ScaNN Index Scan with a Filter), as a "Custom Scan
 * (vector scan)" whose child is the filter's Bitmap Index Scan: its
 * Execution Strategy is "Bitmap assisted vector Scan on <index>". It runs
 * the bitmap index scan once, then the ScaNN search, keeping each
 * candidate whose row is in the bitmap, so only those rows' remaining
 * filters are evaluated. The planner chooses among the three by cost, as
 * the page says: a filter keeping a moderate share of the rows makes the
 * inline scan cheapest.
 *
 * Adaptive filtering (ai/activate-adaptive-filtering, Preview, behind
 * scann.enable_preview_features): at execution the scan counts the
 * bitmap's rows and, when there are no more of them than the ScaNN search
 * would read, pre-filters instead: it reads the bitmap's rows and returns
 * them by exact distance.
 */

/* The bitmap's rows: a block's offsets, or the whole block when lossy. */
typedef struct VsBlock
{
	BlockNumber blk;
	bool		lossy;
	bool		recheck;
	uint8		bits[MaxHeapTuplesPerPage / 8 + 1];
} VsBlock;

typedef struct VsRow
{
	double		dist;
	HeapTuple	tup;
} VsRow;

typedef struct VectorScanState
{
	CustomScanState css;
	PlanState  *index;			/* the ScaNN Index Scan */
	PlanState  *bitmap;			/* the filter's Bitmap Index Scan */
	ExprState  *orderby;		/* the distance */
	ExprState  *recheck;		/* the bitmap's conditions, for lossy pages */
	HTAB	   *blocks;
	bool		started;
	bool		prefilter;
	bool		adaptive_ran;
	int64		bitmap_rows;
	int64		threshold;
	VsRow	   *rows;
	int64		nrows;
	int64		next;
	TupleTableSlot *heap;		/* pre-filtering's fetched rows */
} VectorScanState;

static set_rel_pathlist_hook_type prev_rel_pathlist = NULL;
static CustomPathMethods vs_path_methods;
static CustomScanMethods vs_scan_methods;
static CustomExecMethods vs_exec_methods;

/* The clauses of rel's filter index's first column answers, as IndexClauses. */
static List *
vs_index_clauses(RelOptInfo *rel, IndexOptInfo *idx)
{
	List	   *out = NIL;
	ListCell   *lc;

	if (idx->ncolumns < 1 || idx->indexkeys[0] <= 0 || idx->indpred != NIL)
		return NIL;
	foreach(lc, rel->baserestrictinfo)
	{
		RestrictInfo *ri = lfirst_node(RestrictInfo, lc);
		OpExpr	   *op;
		Node	   *l,
				   *r;
		IndexClause *ic;

		if (ri->pseudoconstant || !IsA(ri->clause, OpExpr))
			continue;
		op = (OpExpr *) ri->clause;
		if (list_length(op->args) != 2)
			continue;
		l = strip_implicit_coercions(linitial(op->args));
		r = (Node *) lsecond(op->args);
		if (!IsA(l, Var) || ((Var *) l)->varno != rel->relid || ((Var *) l)->varattno != idx->indexkeys[0] ||
			contain_var_clause(r) || contain_volatile_functions(r) ||
			!op_in_opfamily(op->opno, idx->opfamily[0]))
			continue;
		ic = makeNode(IndexClause);
		ic->rinfo = ri;
		ic->indexquals = list_make1(ri);
		ic->lossy = false;
		ic->indexcol = 0;
		ic->indexcols = NIL;
		out = lappend(out, ic);
	}
	return out;
}

static void
vs_rel_pathlist(PlannerInfo *root, RelOptInfo *rel, Index rti, RangeTblEntry *rte)
{
	Oid			scann_am;
	IndexPath  *ann = NULL;
	IndexPath  *filter = NULL;
	ListCell   *lc;
	CustomPath *cp;
	BitmapHeapPath *bhp;
	double		s;
	Cost		run;

	if (prev_rel_pathlist)
		prev_rel_pathlist(root, rel, rti, rte);
	if (rel->reloptkind != RELOPT_BASEREL || rte->rtekind != RTE_RELATION || rel->baserestrictinfo == NIL ||
		!enable_bitmapscan || !enable_indexscan)
		return;
	scann_am = get_index_am_oid("scann", true);
	if (!OidIsValid(scann_am))
		return;
	foreach(lc, rel->pathlist)
	{
		Path	   *p = (Path *) lfirst(lc);

		if (IsA(p, IndexPath) && p->param_info == NULL && ((IndexPath *) p)->indexinfo->relam == scann_am &&
			((IndexPath *) p)->indexorderbys != NIL && p->pathkeys != NIL)
		{
			ann = (IndexPath *) p;
			break;
		}
	}
	if (ann == NULL)
		return;
	foreach(lc, rel->indexlist)
	{
		IndexOptInfo *idx = (IndexOptInfo *) lfirst(lc);
		List	   *clauses;
		IndexPath  *ip;

		if (idx->relam == scann_am || !idx->amhasgetbitmap)
			continue;
		clauses = vs_index_clauses(rel, idx);
		if (clauses == NIL)
			continue;
		ip = create_index_path(root, idx, clauses, NIL, NIL, NIL, ForwardScanDirection, false, NULL, 1.0, false);
		if (filter == NULL || ip->indexselectivity < filter->indexselectivity)
			filter = ip;
	}
	if (filter == NULL)
		return;
	bhp = create_bitmap_heap_path(root, rel, (Path *) filter, NULL, 1.0, 0);

	/*
	 * The cost: the bitmap index scan's, then the ScaNN search's, whose
	 * heap fetches and filter are paid only for the bitmap's share of the
	 * candidates.
	 */
	s = Max(Min(filter->indexselectivity, 1.0), 0.0);
	run = ann->path.total_cost - ann->path.startup_cost;
	cp = makeNode(CustomPath);
	cp->path.pathtype = T_CustomScan;
	cp->path.parent = rel;
	cp->path.pathtarget = rel->reltarget;
	cp->path.param_info = NULL;
	cp->path.parallel_aware = false;
	cp->path.parallel_safe = rel->consider_parallel;
	cp->path.parallel_workers = 0;
	cp->path.rows = ann->path.rows;
	cp->path.startup_cost = ann->path.startup_cost * (0.5 + 0.5 * s) + filter->indextotalcost;
	cp->path.total_cost = cp->path.startup_cost + run * (0.1 + 0.9 * s);
	cp->path.pathkeys = ann->path.pathkeys;
#ifdef CUSTOMPATH_SUPPORT_PROJECTION
	cp->flags = CUSTOMPATH_SUPPORT_PROJECTION;
#else
	cp->flags = 0;
#endif
	cp->custom_paths = list_make2(ann, bhp);
	cp->custom_private = list_make1(makeFloat(psprintf("%g", root->limit_tuples)));
	cp->methods = &vs_path_methods;
	add_path(rel, &cp->path);
}

static Plan *
vs_plan_path(PlannerInfo *root, RelOptInfo *rel, CustomPath *best_path, List *tlist, List *clauses, List *custom_plans)
{
	CustomScan *cs = makeNode(CustomScan);
	IndexPath  *ann = (IndexPath *) linitial(best_path->custom_paths);
	BitmapHeapPath *bhp = (BitmapHeapPath *) lsecond(best_path->custom_paths);
	IndexPath  *filter = (IndexPath *) bhp->bitmapqual;
	Plan	   *index = (Plan *) linitial(custom_plans);
	Plan	   *heapscan = (Plan *) lsecond(custom_plans);
	List	   *covered = NIL;
	List	   *rest;
	ListCell   *lc;

	foreach(lc, filter->indexclauses)
		covered = lappend(covered, ((IndexClause *) lfirst(lc))->rinfo);
	rest = list_difference_ptr(clauses, covered);
	/* The ScaNN scan returns its candidates unfiltered; this scan filters. */
	index->qual = NIL;
	cs->scan.plan.targetlist = tlist;
	cs->scan.plan.qual = extract_actual_clauses(rest, false);
	cs->scan.scanrelid = rel->relid;
	cs->flags = best_path->flags;
	/* The bitmap heap scan's child is the Bitmap Index Scan. */
	cs->custom_plans = list_make2(index, heapscan->lefttree);
	cs->custom_exprs = lcons(linitial(ann->indexorderbys), extract_actual_clauses(covered, false));
	cs->custom_private = lappend(list_copy(best_path->custom_private), makeInteger((int) ann->indexinfo->indexoid));
	cs->custom_scan_tlist = NIL;
	cs->methods = &vs_scan_methods;
	return &cs->scan.plan;
}

static Node *
vs_create_state(CustomScan *cscan)
{
	VectorScanState *s = (VectorScanState *) newNode(sizeof(VectorScanState), T_CustomScanState);

	s->css.methods = &vs_exec_methods;
#if PG_VERSION_NUM >= 160000
	s->css.slotOps = &TTSOpsBufferHeapTuple;
#endif
	return (Node *) s;
}

static void
vs_begin(CustomScanState *node, EState *estate, int eflags)
{
	VectorScanState *s = (VectorScanState *) node;
	CustomScan *cs = (CustomScan *) node->ss.ps.plan;

	s->index = ExecInitNode((Plan *) linitial(cs->custom_plans), estate, eflags);
	s->bitmap = ExecInitNode((Plan *) lsecond(cs->custom_plans), estate, eflags);
	/* EXPLAIN shows the Bitmap Index Scan alone under the vector scan. */
	node->custom_ps = list_make1(s->bitmap);
	s->orderby = ExecInitExpr((Expr *) linitial(cs->custom_exprs), &node->ss.ps);
	s->recheck = ExecInitQual(list_delete_first(list_copy(cs->custom_exprs)), &node->ss.ps);
	s->heap = table_slot_create(node->ss.ss_currentRelation, &estate->es_tupleTable);
	s->blocks = NULL;
	s->started = false;
	s->prefilter = false;
	s->adaptive_ran = false;
	s->rows = NULL;
	s->nrows = s->next = 0;
	s->bitmap_rows = 0;
}

/* Reads the filter's bitmap into s->blocks, counting its rows. */
static void
vs_read_bitmap(VectorScanState *s)
{
	TIDBitmap  *tbm = (TIDBitmap *) MultiExecProcNode(s->bitmap);
	HASHCTL		ctl;
	Relation	rel = s->css.ss.ss_currentRelation;
	double		per_page = Max(1.0, rel->rd_rel->relpages > 0 && rel->rd_rel->reltuples > 0 ?
							   rel->rd_rel->reltuples / rel->rd_rel->relpages : MaxHeapTuplesPerPage);
#if PG_VERSION_NUM >= 180000
	TBMPrivateIterator *it;
	TBMIterateResult res;
	OffsetNumber offs[MaxHeapTuplesPerPage];
#else
	TBMIterator *it;
	TBMIterateResult *res;
#endif

	memset(&ctl, 0, sizeof(ctl));
	ctl.keysize = sizeof(BlockNumber);
	ctl.entrysize = sizeof(VsBlock);
	ctl.hcxt = CurrentMemoryContext;
	s->blocks = hash_create("vector scan bitmap", 1024, &ctl, HASH_ELEM | HASH_BLOBS | HASH_CONTEXT);
	if (tbm == NULL || !IsA(tbm, TIDBitmap))
		return;
#if PG_VERSION_NUM >= 180000
	it = tbm_begin_private_iterate(tbm);
	while (tbm_private_iterate(it, &res))
	{
		VsBlock    *b = hash_search(s->blocks, &res.blockno, HASH_ENTER, NULL);

		memset(b->bits, 0, sizeof(b->bits));
		b->lossy = res.lossy;
		b->recheck = res.recheck;
		if (res.lossy)
			s->bitmap_rows += (int64) per_page;
		else
		{
			int			n = tbm_extract_page_tuple(&res, offs, MaxHeapTuplesPerPage);

			for (int i = 0; i < n; i++)
				b->bits[offs[i] / 8] |= 1 << (offs[i] % 8);
			s->bitmap_rows += n;
		}
	}
	tbm_end_private_iterate(it);
#else
	it = tbm_begin_iterate(tbm);
	while ((res = tbm_iterate(it)) != NULL)
	{
		VsBlock    *b = hash_search(s->blocks, &res->blockno, HASH_ENTER, NULL);

		memset(b->bits, 0, sizeof(b->bits));
		b->lossy = res->ntuples < 0;
		b->recheck = res->recheck;
		if (b->lossy)
			s->bitmap_rows += (int64) per_page;
		else
		{
			for (int i = 0; i < res->ntuples; i++)
				b->bits[res->offsets[i] / 8] |= 1 << (res->offsets[i] % 8);
			s->bitmap_rows += res->ntuples;
		}
	}
	tbm_end_iterate(it);
#endif
	tbm_free(tbm);
}

/* Whether tid is in the bitmap; *recheck, whether its conditions need evaluating. */
static bool
vs_in_bitmap(VectorScanState *s, ItemPointer tid, bool *recheck)
{
	BlockNumber blk = ItemPointerGetBlockNumber(tid);
	OffsetNumber off = ItemPointerGetOffsetNumber(tid);
	VsBlock    *b = hash_search(s->blocks, &blk, HASH_FIND, NULL);

	if (b == NULL)
		return false;
	*recheck = b->lossy || b->recheck;
	return b->lossy || (off < MaxHeapTuplesPerPage + 1 && (b->bits[off / 8] & (1 << (off % 8))) != 0);
}

static int
vs_row_cmp(const void *a, const void *b)
{
	double		x = ((const VsRow *) a)->dist;
	double		y = ((const VsRow *) b)->dist;

	return x < y ? -1 : x > y ? 1 : 0;
}

/* Pre-filtering: the bitmap's visible rows that pass its conditions, by distance. */
static void
vs_prefilter(VectorScanState *s)
{
	CustomScanState *node = &s->css;
	EState	   *estate = node->ss.ps.state;
	ExprContext *econtext = node->ss.ps.ps_ExprContext;
	Relation	rel = node->ss.ss_currentRelation;
	HASH_SEQ_STATUS st;
	VsBlock    *b;
	int64		cap = 64;

	s->rows = palloc(sizeof(VsRow) * cap);
	hash_seq_init(&st, s->blocks);
	while ((b = hash_seq_search(&st)) != NULL)
	{
		for (OffsetNumber off = FirstOffsetNumber; off <= MaxHeapTuplesPerPage; off++)
		{
			ItemPointerData tid;
			bool		isnull;
			Datum		d;

			if (!b->lossy && (b->bits[off / 8] & (1 << (off % 8))) == 0)
				continue;
			ItemPointerSet(&tid, b->blk, off);
			if (!table_tuple_fetch_row_version(rel, &tid, estate->es_snapshot, s->heap))
				continue;
			CHECK_FOR_INTERRUPTS();
			ResetExprContext(econtext);
			/*
			 * The expressions are compiled for the scan slot's kind (a
			 * virtual slot before PostgreSQL 16), so they read the row
			 * from it, not from the heap slot.
			 */
			ExecCopySlot(node->ss.ss_ScanTupleSlot, s->heap);
			econtext->ecxt_scantuple = node->ss.ss_ScanTupleSlot;
			if ((b->lossy || b->recheck) && s->recheck && !ExecQual(s->recheck, econtext))
				continue;
			d = ExecEvalExpr(s->orderby, econtext, &isnull);
			if (isnull)
				continue;
			if (s->nrows == cap)
			{
				cap *= 2;
				s->rows = repalloc_huge(s->rows, sizeof(VsRow) * cap);
			}
			s->rows[s->nrows].dist = DatumGetFloat8(d);
			s->rows[s->nrows].tup = ExecCopySlotHeapTuple(s->heap);
			s->nrows++;
		}
	}
	qsort(s->rows, s->nrows, sizeof(VsRow), vs_row_cmp);
}

static TupleTableSlot *
vs_next(ScanState *ss)
{
	VectorScanState *s = (VectorScanState *) ss;
	ExprContext *econtext = ss->ps.ps_ExprContext;
	TupleTableSlot *slot = ss->ss_ScanTupleSlot;

	if (!s->started)
	{
		CustomScan *cs = (CustomScan *) ss->ps.plan;
		Oid			indexoid = (Oid) intVal(llast(cs->custom_private));
		Relation	index = index_open(indexoid, AccessShareLock);
		int			lists = index_lists(index);
		double		reltuples = ss->ss_currentRelation->rd_rel->reltuples;

		index_close(index, AccessShareLock);
		s->started = true;
		vs_read_bitmap(s);
		/* Adaptive filtering: as many rows as the search reads, or fewer. */
		s->threshold = lists > 0 && reltuples > 0 ? (int64) ceil(reltuples * leaves_to_search(lists) / (double) lists) : 0;
		s->prefilter = enable_preview_features && s->bitmap_rows <= s->threshold;
		s->adaptive_ran = enable_preview_features;
		if (s->prefilter)
			vs_prefilter(s);
	}
	if (s->prefilter)
	{
		if (s->next >= s->nrows)
			return ExecClearTuple(slot);
		ExecForceStoreHeapTuple(s->rows[s->next++].tup, slot, false);
		return slot;
	}
	for (;;)
	{
		TupleTableSlot *r;
		TupleTableSlot *cand;
		bool		recheck = false;

		CHECK_FOR_INTERRUPTS();
		r = ExecProcNode(s->index);
		if (TupIsNull(r))
			return ExecClearTuple(slot);
		cand = ((ScanState *) s->index)->ss_ScanTupleSlot;
		if (!vs_in_bitmap(s, &cand->tts_tid, &recheck))
			continue;
		ExecCopySlot(slot, cand);
		slot->tts_tid = cand->tts_tid;
		if (recheck && s->recheck)
		{
			ResetExprContext(econtext);
			econtext->ecxt_scantuple = slot;
			if (!ExecQual(s->recheck, econtext))
				continue;
		}
		return slot;
	}
}

static bool
vs_recheck(ScanState *ss, TupleTableSlot *slot)
{
	return true;
}

static TupleTableSlot *
vs_exec(CustomScanState *node)
{
	return ExecScan(&node->ss, vs_next, vs_recheck);
}

static void
vs_end(CustomScanState *node)
{
	VectorScanState *s = (VectorScanState *) node;

	ExecEndNode(s->index);
	ExecEndNode(s->bitmap);
}

static void
vs_rescan(CustomScanState *node)
{
	VectorScanState *s = (VectorScanState *) node;

	ExecReScan(s->index);
	ExecReScan(s->bitmap);
	if (s->blocks)
		hash_destroy(s->blocks);
	s->blocks = NULL;
	s->started = false;
	s->prefilter = false;
	s->nrows = s->next = 0;
	s->bitmap_rows = 0;
}

static void
vs_explain(CustomScanState *node, List *ancestors, ExplainState *es)
{
	VectorScanState *s = (VectorScanState *) node;
	CustomScan *cs = (CustomScan *) node->ss.ps.plan;
	Oid			indexoid = (Oid) intVal(llast(cs->custom_private));
	double		limit = floatVal(linitial(cs->custom_private));
	List	   *context = set_deparse_context_plan(es->deparse_cxt, &cs->scan.plan, ancestors);
	char	   *index = get_rel_name(indexoid);

	if (es->analyze && s->started && s->prefilter)
		ExplainPropertyText("Execution Strategy", psprintf("Pre-filtering on %s", RelationGetRelationName(node->ss.ss_currentRelation)), es);
	else
		ExplainPropertyText("Execution Strategy", psprintf("Bitmap assisted vector Scan on %s", index ? index : "?"), es);
	ExplainPropertyText("Order By", deparse_expression(linitial(cs->custom_exprs), context, false, false), es);
	if (limit > 0)
		ExplainPropertyInteger("Limit", NULL, (int64) limit, es);
	if (es->analyze && s->started)
		ExplainPropertyInteger("Bitmap Rows", NULL, s->bitmap_rows, es);
}


/*
 * vector's evaluate_query_recall (vector--0.8.5--0.8.5.google-1.sql) plans
 * each run with one index method's vector indexes alone, or none for the
 * ground truth: scann_internal.recall_index_method, set for the run, names
 * it ("none"); other vector index methods' indexes are not considered.
 */
static get_relation_info_hook_type prev_relation_info = NULL;
static char *recall_index_method = NULL;

static void
recall_relation_info(PlannerInfo *root, Oid relid, bool inhparent, RelOptInfo *rel)
{
	ListCell   *lc;

	if (prev_relation_info)
		prev_relation_info(root, relid, inhparent, rel);
	if (recall_index_method == NULL || recall_index_method[0] == '\0')
		return;
	foreach(lc, rel->indexlist)
	{
		IndexOptInfo *idx = (IndexOptInfo *) lfirst(lc);
		char	   *am = get_am_name(idx->relam);

		if (am && (strcmp(am, "scann") == 0 || strcmp(am, "hnsw") == 0 || strcmp(am, "ivfflat") == 0 ||
				   strcmp(am, "ivf") == 0) && strcmp(am, recall_index_method) != 0)
			rel->indexlist = foreach_delete_current(rel->indexlist, lc);
	}
}

/* scann.allow_blocked_operations: AlloyDB's superusers alone. */
static bool
check_blocked(bool *newval, void **extra, GucSource source)
{
	Oid			role;

	if (!*newval || source < PGC_S_INTERACTIVE || !IsTransactionState())
		return true;
	if (superuser())
		return true;
	role = get_role_oid("alloydbsuperuser", true);
	if (OidIsValid(role) && is_member_of_role(GetUserId(), role))
		return true;
	GUC_check_errcode(ERRCODE_INSUFFICIENT_PRIVILEGE);
	GUC_check_errmsg("permission denied to set parameter \"scann.allow_blocked_operations\"");
	return false;
}

void
_PG_init(void)
{
	int			max_leaves = PG_VERSION_NUM >= 170000 ? 104857600 : 30000000;

	scann_relopt_kind = add_reloption_kind();
	add_int_reloption(scann_relopt_kind, "num_leaves", "Number of partitions (leaves) of the index", 0, 1, max_leaves, AccessExclusiveLock);
	add_int_reloption(scann_relopt_kind, "max_num_levels", "Number of levels of the index's tree, under its root", 1, 1, 3, AccessExclusiveLock);
	add_string_reloption(scann_relopt_kind, "auto_maintenance", "Whether the index is maintained automatically (on in AUTO mode, off in MANUAL mode)",
						 NULL, validate_auto_maintenance, AccessExclusiveLock);
	add_string_reloption(scann_relopt_kind, "mode", "AUTO or MANUAL", NULL, validate_mode, AccessExclusiveLock);
	add_string_reloption(scann_relopt_kind, "quantizer", "SQ8, AH or FLAT", "SQ8", validate_quantizer, AccessExclusiveLock);
	add_string_reloption(scann_relopt_kind, "optimization", "SEARCH_OPTIMIZED or BALANCED", NULL, validate_optimization, AccessExclusiveLock);

	DefineCustomIntVariable("scann.num_leaves_to_search", "Number of leaves a ScaNN search reads (0: 1% of the index's)", NULL,
							&num_leaves_to_search, 0, 0, INT_MAX, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.pct_leaves_to_search", "Percentage of the leaves a ScaNN search reads (0: off)", NULL,
							&pct_leaves_to_search, 0, 0, 100, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.pre_reordering_num_neighbors", "Number of neighbors reordered by exact distance", NULL,
							&pre_reordering_num_neighbors, 0, 0, INT_MAX, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.num_search_threads", "Number of threads of a ScaNN search", NULL,
							&num_search_threads, 2, 1, 100, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.max_num_leaves_to_search_pct", "Most leaves, in percent, a relaxed_order search reads", NULL,
							&max_num_leaves_to_search_pct, 15, 0, 100, PGC_USERSET, 0, NULL, NULL, NULL);
	/*
	 * scann-index-reference: PCA's dimension reduction at index creation,
	 * on by default. Accepted; the index keeps whole vectors (no PCA), so
	 * off changes nothing.
	 */
	DefineCustomBoolVariable("scann.enable_pca", "Reduces the dimensions of the embeddings a ScaNN index is built from (PCA)", NULL,
							 &enable_pca, true, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomEnumVariable("scann.satisfy_limit", "relaxed_order: search past num_leaves_to_search until the LIMIT is met", NULL,
							 &satisfy_limit, 0, satisfy_limit_options, PGC_USERSET, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("scann.allow_blocked_operations", "Allows ScaNN index builds AlloyDB blocks", NULL,
							 &allow_blocked_operations, false, PGC_USERSET, 0, check_blocked, NULL, NULL);
	DefineCustomBoolVariable("scann.enable_preview_features", "Enables ScaNN's preview features", NULL,
							 &enable_preview_features, false, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("scann.enable_index_with_insufficient_data", "Allows ScaNN indexes on tables with too few rows", NULL,
							 &enable_index_with_insufficient_data, false, PGC_SUSET, 0, NULL, NULL, NULL);
	/* reference/alloydb-flags: these three restart the instance. */
	DefineCustomBoolVariable("scann.enable_index_maintenance", "Enables ScaNN index maintenance", NULL,
							 &enable_index_maintenance, true, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.maintenance_background_naptime_s", "Seconds between ScaNN maintenance runs", NULL,
							&maintenance_naptime, 60, 1, INT_MAX / 1000, PGC_POSTMASTER, GUC_UNIT_S, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.max_background_workers", "Most ScaNN maintenance workers", NULL,
							&max_background_workers, 1, 0, 262143, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.max_allowed_num_levels", "Most levels a ScaNN index may have", NULL,
							&max_allowed_num_levels, 2, 1, 3, PGC_SUSET, 0, NULL, NULL, NULL);
#if PG_VERSION_NUM >= 150000
	MarkGUCPrefixReserved("scann");
#else
	EmitWarningsOnPlaceholders("scann");
#endif

	prev_utility = ProcessUtility_hook;
	ProcessUtility_hook = scann_utility;

	DefineCustomStringVariable("scann_internal.recall_index_method", "The vector index method evaluate_query_recall's run plans with", NULL,
							   &recall_index_method, "", PGC_USERSET, GUC_NO_SHOW_ALL | GUC_NOT_IN_SAMPLE, NULL, NULL, NULL);
	prev_relation_info = get_relation_info_hook;
	get_relation_info_hook = recall_relation_info;

	/* Filtered vector search's inline filtering (vs_rel_pathlist). */
	vs_path_methods.CustomName = "vector scan";
	vs_path_methods.PlanCustomPath = vs_plan_path;
	vs_scan_methods.CustomName = "vector scan";
	vs_scan_methods.CreateCustomScanState = vs_create_state;
	vs_exec_methods.CustomName = "vector scan";
	vs_exec_methods.BeginCustomScan = vs_begin;
	vs_exec_methods.ExecCustomScan = vs_exec;
	vs_exec_methods.EndCustomScan = vs_end;
	vs_exec_methods.ReScanCustomScan = vs_rescan;
	vs_exec_methods.ExplainCustomScan = vs_explain;
	RegisterCustomScanMethods(&vs_scan_methods);
	prev_rel_pathlist = set_rel_pathlist_hook;
	set_rel_pathlist_hook = vs_rel_pathlist;

	if (process_shared_preload_libraries_in_progress && enable_index_maintenance && max_background_workers > 0)
	{
		BackgroundWorker w;

		memset(&w, 0, sizeof(w));
		w.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
		w.bgw_start_time = BgWorkerStart_RecoveryFinished;
		w.bgw_restart_time = 60;
		snprintf(w.bgw_library_name, sizeof(w.bgw_library_name), "alloydb_scann");
		snprintf(w.bgw_function_name, sizeof(w.bgw_function_name), "scann_maintenance_launcher");
		snprintf(w.bgw_name, sizeof(w.bgw_name), MAINT_LAUNCHER);
		snprintf(w.bgw_type, sizeof(w.bgw_type), MAINT_LAUNCHER);
		RegisterBackgroundWorker(&w);
	}
}
