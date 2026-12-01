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
 */
#include "postgres.h"

#include <math.h>

#include "access/amapi.h"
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
	bool		auto_maintenance;
	bool		auto_maintenance_set;
	int			mode;			/* offsets of the string options */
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
static bool enable_index_maintenance = false;
static int	maintenance_naptime = 60;
static int	max_background_workers = 2;
static int	max_allowed_num_levels = 2;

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

static bytea *
scann_options(Datum reloptions, bool validate)
{
	static const relopt_parse_elt tab[] = {
		{"num_leaves", RELOPT_TYPE_INT, offsetof(ScannOptions, num_leaves)},
		{"max_num_levels", RELOPT_TYPE_INT, offsetof(ScannOptions, max_num_levels)},
		{"auto_maintenance", RELOPT_TYPE_BOOL, offsetof(ScannOptions, auto_maintenance)},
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
		if (o->max_num_levels == 3 && o->auto_maintenance)
			ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
							errmsg("auto_maintenance is not supported with max_num_levels 3")));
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

/* Records the index's row count at creation, as the bootstrap superuser. */
static void
record_creation(Relation heap, Relation index, int64 rows)
{
	Oid			save_user;
	int			save_sec;
	StringInfoData q;
	Oid			nsp = get_namespace_oid("scann_internal", true);

	if (!OidIsValid(nsp))
		return;
	initStringInfo(&q);
	appendStringInfo(&q,
					 "INSERT INTO scann_internal.index_creation (indexrelid, rows, ins, upd, del) "
					 "SELECT %u, " INT64_FORMAT ", coalesce(n_tup_ins, 0), coalesce(n_tup_upd - n_tup_hot_upd, 0), coalesce(n_tup_del, 0) "
					 "FROM (SELECT 1) one LEFT JOIN pg_stat_all_tables ON relid = %u "
					 "ON CONFLICT (indexrelid) DO UPDATE SET rows = excluded.rows, ins = excluded.ins, upd = excluded.upd, del = excluded.del",
					 RelationGetRelid(index), rows, RelationGetRelid(heap));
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
	bool		bypass = allow_blocked_operations || enable_index_with_insufficient_data;
	int64		rows = heap_rows(heap);
	int			leaves;
	ScannOptions *built;

	if (rows == 0 && !bypass)
		build_error(heap, index, "FAILED_PRECONDITION",
					"Cannot create ScaNN index \"%s\" with empty table \"%s\". Once the table is populated with data, create the index. See documentation to bypass this validation.",
					RelationGetRelationName(index), RelationGetRelationName(heap));
	if (is_auto(o))
	{
		if (rows < 10000 && !bypass)
			build_error(heap, index, "FAILED_PRECONDITION", "Number of rows: " INT64_FORMAT " must be 10000 or more.", rows);
		/* tune-indexes: num_leaves = power(rows, 1/2) for a two-level tree. */
		leaves = (int) Max(1, Min((int64) round(sqrt((double) rows)), IVF_MAX_LISTS));
	}
	else
	{
		leaves = o->num_leaves;
		if (!bypass)
		{
			if (rows == 1)
				build_error(heap, index, "INVALID_ARGUMENT", "Number of samples \"" INT64_FORMAT "\" must be larger than 1 and the number of leaves \"%d\"", rows, leaves);
			if (rows <= leaves)
				build_error(heap, index, "INVALID_ARGUMENT", "Number of rows (" INT64_FORMAT ") must be larger than (%d).", rows, leaves);
		}
		leaves = Min(leaves, IVF_MAX_LISTS);
	}
	/* IVFFlat's build reads its lists from the index's options. */
	built = (ScannOptions *) MemoryContextAllocZero(index->rd_indexcxt, o ? VARSIZE(o) : sizeof(ScannOptions));
	if (o)
		memcpy(built, o, VARSIZE(o));
	else
		SET_VARSIZE(built, sizeof(ScannOptions));
	built->lists = leaves;
	index->rd_options = (bytea *) built;
	record_creation(heap, index, rows);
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
	add_bool_reloption(scann_relopt_kind, "auto_maintenance", "Whether the index is maintained automatically", false, AccessExclusiveLock);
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
							 &enable_preview_features, false, PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("scann.enable_index_with_insufficient_data", "Allows ScaNN indexes on tables with too few rows", NULL,
							 &enable_index_with_insufficient_data, false, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("scann.enable_index_maintenance", "Enables ScaNN index maintenance", NULL,
							 &enable_index_maintenance, false, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.maintenance_background_naptime_s", "Seconds between ScaNN maintenance runs", NULL,
							&maintenance_naptime, 60, 1, INT_MAX, PGC_SIGHUP, GUC_UNIT_S, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.max_background_workers", "Most ScaNN maintenance workers", NULL,
							&max_background_workers, 2, 0, 262143, PGC_SIGHUP, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("scann.max_allowed_num_levels", "Most levels a ScaNN index may have", NULL,
							&max_allowed_num_levels, 2, 1, 3, PGC_SUSET, 0, NULL, NULL, NULL);
#if PG_VERSION_NUM >= 150000
	MarkGUCPrefixReserved("scann");
#else
	EmitWarningsOnPlaceholders("scann");
#endif

	prev_utility = ProcessUtility_hook;
	ProcessUtility_hook = scann_utility;
}
