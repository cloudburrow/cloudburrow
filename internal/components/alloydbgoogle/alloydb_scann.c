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
 * Records the index's row count at creation, and whether its build is
 * deferred, as the bootstrap superuser.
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
					 "SELECT %u, " INT64_FORMAT ", coalesce(n_tup_ins, 0), coalesce(n_tup_upd - n_tup_hot_upd, 0), coalesce(n_tup_del, 0), %s "
					 "FROM (SELECT 1) one LEFT JOIN pg_stat_all_tables ON relid = %u "
					 "ON CONFLICT (indexrelid) DO UPDATE SET rows = excluded.rows, ins = excluded.ins, upd = excluded.upd, del = excluded.del, "
					 "deferred = excluded.deferred; "
					 "DELETE FROM scann_internal.index_creation WHERE NOT EXISTS (SELECT 1 FROM pg_class WHERE oid = indexrelid)",
					 RelationGetRelid(index), rows, deferred ? "true" : "false", RelationGetRelid(heap));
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
