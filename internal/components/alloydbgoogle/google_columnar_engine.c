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
 */
#include "postgres.h"

#include "access/relation.h"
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
#include "utils/builtins.h"
#include "utils/timestamp.h"
#include "utils/typcache.h"
#include "utils/syscache.h"
#include "access/htup_details.h"

PG_MODULE_MAGIC;

void		_PG_init(void);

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

/* The store's columns, loaded for one planning: relid -> attnums. */
typedef struct StoreEntry
{
	Oid			relid;
	Bitmapset  *attnums;
} StoreEntry;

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
} ColumnarScanState;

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
		e->attnums = NULL;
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

/* Whether every column rel's scan needs is in the store. */
static bool
columns_in_store(RelOptInfo *rel, StoreEntry *e)
{
	Bitmapset  *need = NULL;
	ListCell   *lc;
	int			x;

	pull_varattnos((Node *) rel->reltarget->exprs, rel->relid, &need);
	foreach(lc, rel->baserestrictinfo)
		pull_varattnos((Node *) lfirst_node(RestrictInfo, lc)->clause, rel->relid, &need);
	x = -1;
	while ((x = bms_next_member(need, x)) >= 0)
	{
		AttrNumber a = x + FirstLowInvalidHeapAttributeNumber;

		/* A whole-row reference or a system column is not in the store. */
		if (a <= 0)
			return false;
		if (!bms_is_member(x, e->attnums))
			return false;
	}
	return true;
}

static void
columnar_rel_pathlist(PlannerInfo *root, RelOptInfo *rel, Index rti, RangeTblEntry *rte)
{
	StoreEntry *e;
	CustomPath *cp;
	Path	   *seq;
	AppendPath *ap;

	if (prev_rel_pathlist)
		prev_rel_pathlist(root, rel, rti, rte);
	if (store == NULL || rel->reloptkind != RELOPT_BASEREL || rte->rtekind != RTE_RELATION || rte->inh ||
		(rte->relkind != RELKIND_RELATION && rte->relkind != RELKIND_MATVIEW) ||
		root->parse->commandType != CMD_SELECT || root->parse->rowMarks != NIL || root->rowMarks != NIL ||
		rel->tuples < CE_MIN_ROWS || IS_DUMMY_REL(rel))
		return;
	e = hash_search(store, &rte->relid, HASH_FIND, NULL);
	if (e == NULL || !columns_in_store(rel, e))
		return;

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
	cs->custom_private = NIL;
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

	/* The scan evaluates its filter itself, to count what it removes. */
	s->qual = node->ss.ps.qual;
	node->ss.ps.qual = NULL;
	s->scan = NULL;
	s->removed = 0;
	s->heap = NULL;
#if PG_VERSION_NUM < 160000
	s->heap = table_slot_create(node->ss.ss_currentRelation, &estate->es_tupleTable);
#endif
}

static TupleTableSlot *
columnar_exec(CustomScanState *node)
{
	ColumnarScanState *s = (ColumnarScanState *) node;
	EState	   *estate = node->ss.ps.state;
	ExprContext *econtext = node->ss.ps.ps_ExprContext;
	TupleTableSlot *slot = node->ss.ss_ScanTupleSlot;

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
		}
		else if (!table_scan_getnextslot(s->scan, ForwardScanDirection, slot))
			return NULL;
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

static void
columnar_executor_start(QueryDesc *queryDesc, int eflags)
{
	if (prev_executor_start)
		prev_executor_start(queryDesc, eflags);
	else
		standard_ExecutorStart(queryDesc, eflags);
	fix_appends(queryDesc->planstate);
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
}
