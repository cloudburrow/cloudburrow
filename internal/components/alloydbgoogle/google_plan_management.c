/*
 * google_plan_management: CloudBurrow's emulation of AlloyDB's query plan
 * management (#2317), whose source Google does not publish.
 *
 * Google's page (docs.cloud.google.com/alloydb/docs/query-plan-management,
 * read 2026-12-01) gives the surface: the google_plan_management.enabled
 * flag (restart), google_plan_management.enable_track_plans and
 * enable_steer_plans (both on by default), the google_plan_management
 * extension with google_plan_management_role, the views
 * tracked_plans_view and managed_plans_view, and approve_plan, deny_plan
 * and update_plan_status(..., 'delete'). Plans are tracked in a
 * repository of up to 100K unique plans with no retention policy; an
 * approved plan is the one the optimizer uses for its query, the
 * cheapest when several are approved; partitioned tables and grouping
 * sets are not supported; only the primary.
 *
 * Here:
 *
 * - The repository is shared memory: a hash of (database, user,
 *   logical_query_id, plan_id) with each plan's executions, total
 *   execution time (seconds), first and last use, the planner settings it
 *   was planned under, and its query and plan texts in a text arena. It is
 *   written to pg_stat/google_plan_management.stat at shutdown and read
 *   at start, as pg_stat_statements keeps its statistics.
 * - logical_query_id is PostgreSQL's query identifier (EnableQueryId),
 *   which ignores constants; plan_id hashes the plan's shape (node types,
 *   relations, indexes, join types, aggregate strategies, custom scans),
 *   so a plan's constants do not make it another plan. Both are shown
 *   unsigned, as Google's example shows 15480571796188147798.
 * - The plan text is EXPLAIN (VERBOSE, COSTS OFF) with constants written
 *   as ?, as Google's example shows "Filter: (t1.c1 = ?)".
 * - Steering: a query with approved plans in the database is planned as
 *   usual; when that plan is not approved it is planned again under the
 *   settings each approved plan was tracked under, then under a bounded
 *   set of enable_* combinations, and the cheapest approved plan found
 *   runs (its cost without the penalty of disabled nodes); when none is
 *   reachable the usual plan runs.
 *
 * Only top-level statements are tracked (an EXECUTE's or a cursor's plan
 * is its statement's). Nothing is tracked or steered on a standby, for a
 * partitioned table or with grouping sets.
 */
#include "postgres.h"

#include <math.h>
#include <sys/stat.h>
#include <unistd.h>

#include "access/genam.h"
#include "access/htup_details.h"
#include "access/table.h"
#include "access/xact.h"
#include "access/xlog.h"
#include "catalog/namespace.h"
#include "catalog/pg_class.h"
#include "commands/explain.h"
#if PG_VERSION_NUM >= 180000
#include "commands/explain_format.h"
#include "commands/explain_state.h"
#endif
#include "common/hashfn.h"
#include "executor/executor.h"
#include "executor/instrument.h"
#include "fmgr.h"
#include "funcapi.h"
#include "lib/stringinfo.h"
#include "mb/pg_wchar.h"
#include "nodes/extensible.h"
#include "parser/scansup.h"
#include "miscadmin.h"
#include "nodes/plannodes.h"
#include "optimizer/planner.h"
#include "parser/parsetree.h"
#include "pgstat.h"
#include "storage/fd.h"
#include "storage/ipc.h"
#include "storage/lwlock.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "tcop/utility.h"
#include "utils/builtins.h"
#include "utils/guc.h"
#include "utils/inval.h"
#include "utils/lsyscache.h"
#include "utils/memutils.h"
#include "utils/rel.h"
#include "utils/snapmgr.h"
#include "utils/syscache.h"
#include "utils/timestamp.h"
#include "utils/tuplestore.h"
#if PG_VERSION_NUM >= 160000
#include "nodes/queryjumble.h"
#else
#include "utils/queryjumble.h"
#endif

PG_MODULE_MAGIC;

void		_PG_init(void);

/* Google: "Query plan repository can store up to 100 K unique plans". */
#define QPM_MAX_PLANS 100000
#define QPM_ARENA_SIZE (32 * 1024 * 1024)
#define QPM_MAX_QUERY_TEXT 8192
#define QPM_MAX_PLAN_TEXT 65536
#define QPM_DUMP_FILE "pg_stat/google_plan_management.stat"
#define QPM_FILE_HEADER 0x51504d31	/* "QPM1" */
#define QPM_SCHEMA "google_plan_management"
#define QPM_MANAGED "managed_plans"

/* The planner settings a plan's config mask records, one bit each (on). */
static const char *const qpm_gucs[] = {
	"enable_seqscan", "enable_indexscan", "enable_indexonlyscan", "enable_bitmapscan",
	"enable_tidscan", "enable_hashjoin", "enable_mergejoin", "enable_nestloop",
	"enable_hashagg", "enable_sort", "enable_material", "enable_memoize",
	"enable_incremental_sort",
};
#define QPM_NGUCS lengthof(qpm_gucs)
#define B_SEQ		(1u << 0)
#define B_IDX		(1u << 1)
#define B_IOS		(1u << 2)
#define B_BMP		(1u << 3)
#define B_HASHJ		(1u << 5)
#define B_MERGEJ	(1u << 6)
#define B_NESTL		(1u << 7)
#define B_HASHAGG	(1u << 8)
#define B_SORT		(1u << 9)
#define B_MAT		(1u << 10)
#define B_MEMO		(1u << 11)
#define B_ISORT		(1u << 12)

typedef struct QpmKey
{
	Oid			dbid;
	Oid			userid;
	uint64		queryid;
	uint64		planid;
} QpmKey;

typedef struct QpmEntry
{
	QpmKey		key;
	slock_t		mutex;
	int64		calls;
	double		total_time;		/* seconds */
	TimestampTz created;
	TimestampTz last_used;
	uint32		mask;
	Size		qoff;
	int			qlen;
	Size		poff;
	int			plen;
} QpmEntry;

typedef struct QpmShared
{
	LWLock	   *lock;
	Size		arena_used;
} QpmShared;

/* GUCs */
static bool qpm_enabled = false;
static bool qpm_track = true;
static bool qpm_steer = true;

/* Shared state */
static QpmShared *qpm = NULL;
static HTAB *qpm_hash = NULL;
static char *qpm_arena = NULL;

/* Previous hooks */
#if PG_VERSION_NUM >= 150000
static shmem_request_hook_type prev_shmem_request = NULL;
#endif
static shmem_startup_hook_type prev_shmem_startup = NULL;
static planner_hook_type prev_planner = NULL;
static ExecutorStart_hook_type prev_start = NULL;
static ExecutorRun_hook_type prev_run = NULL;
static ExecutorFinish_hook_type prev_finish = NULL;
static ExecutorEnd_hook_type prev_end = NULL;
static ProcessUtility_hook_type prev_utility = NULL;

static int	nesting = 0;
/* The QueryDescs of top-level statements being tracked. */
static List *tracked_qds = NIL;

/* This backend's approved plans for its database (steering). */
typedef struct Approved
{
	uint64		queryid;
	uint64		planid;
	uint32		mask;
} Approved;
static bool cache_valid = false;
static Oid	cache_db = InvalidOid;
static Oid	cache_rel = InvalidOid;
static Approved *cache = NULL;
static int	cache_n = 0;

/* ---------------------------------------------------------------- */
/* Shared memory                                                     */
/* ---------------------------------------------------------------- */

static Size
qpm_memsize(void)
{
	return MAXALIGN(sizeof(QpmShared)) + hash_estimate_size(QPM_MAX_PLANS, sizeof(QpmEntry)) + QPM_ARENA_SIZE;
}

static void
qpm_request(void)
{
#if PG_VERSION_NUM >= 150000
	if (prev_shmem_request)
		prev_shmem_request();
#endif
	RequestAddinShmemSpace(qpm_memsize());
	RequestNamedLWLockTranche("google_plan_management", 1);
}

static void qpm_shmem_shutdown(int code, Datum arg);
static void qpm_load(void);

static void
qpm_startup(void)
{
	bool		found,
				afound;
	HASHCTL		info;

	if (prev_shmem_startup)
		prev_shmem_startup();
	qpm = NULL;
	qpm_hash = NULL;
	LWLockAcquire(AddinShmemInitLock, LW_EXCLUSIVE);
	qpm = ShmemInitStruct("google_plan_management", sizeof(QpmShared), &found);
	if (!found)
	{
		qpm->lock = &(GetNamedLWLockTranche("google_plan_management"))->lock;
		qpm->arena_used = 0;
	}
	memset(&info, 0, sizeof(info));
	info.keysize = sizeof(QpmKey);
	info.entrysize = sizeof(QpmEntry);
	qpm_hash = ShmemInitHash("google_plan_management hash", QPM_MAX_PLANS, QPM_MAX_PLANS, &info,
							 HASH_ELEM | HASH_BLOBS);
	qpm_arena = ShmemInitStruct("google_plan_management arena", QPM_ARENA_SIZE, &afound);
	LWLockRelease(AddinShmemInitLock);

	if (!IsUnderPostmaster)
		on_shmem_exit(qpm_shmem_shutdown, (Datum) 0);
	if (found)
		return;
	qpm_load();
}

/*
 * qpm_compact rewrites the arena with the live texts alone. The caller
 * holds the lock exclusively.
 */
static void
qpm_compact(void)
{
	HASH_SEQ_STATUS seq;
	QpmEntry   *e;
	char	   *copy;
	Size		used = 0;

	copy = MemoryContextAllocHuge(CurrentMemoryContext, Max(qpm->arena_used, 1));
	memcpy(copy, qpm_arena, qpm->arena_used);
	hash_seq_init(&seq, qpm_hash);
	while ((e = hash_seq_search(&seq)) != NULL)
	{
		memmove(qpm_arena + used, copy + e->qoff, e->qlen);
		e->qoff = used;
		used += e->qlen;
		memmove(qpm_arena + used, copy + e->poff, e->plen);
		e->poff = used;
		used += e->plen;
	}
	qpm->arena_used = used;
	pfree(copy);
}

/* qpm_store appends a text to the arena; false when it cannot fit. */
static bool
qpm_store(const char *s, int len, Size *off)
{
	if (qpm->arena_used + len > QPM_ARENA_SIZE)
		qpm_compact();
	if (qpm->arena_used + len > QPM_ARENA_SIZE)
		return false;
	memcpy(qpm_arena + qpm->arena_used, s, len);
	*off = qpm->arena_used;
	qpm->arena_used += len;
	return true;
}

/*
 * qpm_insert adds an entry with its texts. The caller holds the lock
 * exclusively. NULL when the repository is full.
 */
static QpmEntry *
qpm_insert(const QpmKey *key, const char *query, int qlen, const char *plan, int plen)
{
	QpmEntry   *e;
	bool		found;
	Size		qoff,
				poff;

	e = hash_search(qpm_hash, key, HASH_FIND, NULL);
	if (e)
		return e;
	if (hash_get_num_entries(qpm_hash) >= QPM_MAX_PLANS)
		return NULL;
	if (!qpm_store(query, qlen, &qoff))
		return NULL;
	if (!qpm_store(plan, plen, &poff))
	{
		qpm->arena_used -= qlen;
		return NULL;
	}
	e = hash_search(qpm_hash, key, HASH_ENTER_NULL, &found);
	if (e == NULL)
		return NULL;
	SpinLockInit(&e->mutex);
	e->calls = 0;
	e->total_time = 0;
	e->created = e->last_used = GetCurrentTimestamp();
	e->mask = 0;
	e->qoff = qoff;
	e->qlen = qlen;
	e->poff = poff;
	e->plen = plen;
	return e;
}

static void
qpm_load(void)
{
	FILE	   *f;
	uint32		header;
	int32		n,
				i;
	char	   *qbuf = NULL,
			   *pbuf = NULL;

	f = AllocateFile(QPM_DUMP_FILE, PG_BINARY_R);
	if (f == NULL)
	{
		if (errno != ENOENT)
			ereport(LOG, (errcode_for_file_access(),
						  errmsg("could not read file \"%s\": %m", QPM_DUMP_FILE)));
		return;
	}
	if (fread(&header, sizeof(header), 1, f) != 1 || header != QPM_FILE_HEADER ||
		fread(&n, sizeof(n), 1, f) != 1)
		goto fail;
	qbuf = palloc(QPM_MAX_QUERY_TEXT);
	pbuf = palloc(QPM_MAX_PLAN_TEXT);
	for (i = 0; i < n; i++)
	{
		QpmEntry	in;
		QpmEntry   *e;

		if (fread(&in, sizeof(in), 1, f) != 1 || in.qlen < 0 || in.qlen > QPM_MAX_QUERY_TEXT ||
			in.plen < 0 || in.plen > QPM_MAX_PLAN_TEXT ||
			fread(qbuf, 1, in.qlen, f) != (size_t) in.qlen || fread(pbuf, 1, in.plen, f) != (size_t) in.plen)
			goto fail;
		e = qpm_insert(&in.key, qbuf, in.qlen, pbuf, in.plen);
		if (e == NULL)
			break;
		e->calls = in.calls;
		e->total_time = in.total_time;
		e->created = in.created;
		e->last_used = in.last_used;
		e->mask = in.mask;
	}
	FreeFile(f);
	pfree(qbuf);
	pfree(pbuf);
	unlink(QPM_DUMP_FILE);
	return;
fail:
	ereport(LOG, (errmsg("ignoring invalid query plan repository file \"%s\"", QPM_DUMP_FILE)));
	FreeFile(f);
	unlink(QPM_DUMP_FILE);
}

static void
qpm_shmem_shutdown(int code, Datum arg)
{
	FILE	   *f;
	HASH_SEQ_STATUS seq;
	QpmEntry   *e;
	uint32		header = QPM_FILE_HEADER;
	int32		n;

	/* Not after a crash, as pg_stat_statements. */
	if (code || !qpm || !qpm_hash)
		return;
	f = AllocateFile(QPM_DUMP_FILE ".tmp", PG_BINARY_W);
	if (f == NULL)
		goto error;
	n = hash_get_num_entries(qpm_hash);
	if (fwrite(&header, sizeof(header), 1, f) != 1 || fwrite(&n, sizeof(n), 1, f) != 1)
		goto error;
	hash_seq_init(&seq, qpm_hash);
	while ((e = hash_seq_search(&seq)) != NULL)
	{
		if (fwrite(e, sizeof(*e), 1, f) != 1 ||
			fwrite(qpm_arena + e->qoff, 1, e->qlen, f) != (size_t) e->qlen ||
			fwrite(qpm_arena + e->poff, 1, e->plen, f) != (size_t) e->plen)
		{
			hash_seq_term(&seq);
			goto error;
		}
	}
	if (FreeFile(f))
	{
		f = NULL;
		goto error;
	}
	(void) durable_rename(QPM_DUMP_FILE ".tmp", QPM_DUMP_FILE, LOG);
	return;
error:
	ereport(LOG, (errcode_for_file_access(),
				  errmsg("could not write file \"%s\": %m", QPM_DUMP_FILE ".tmp")));
	if (f)
		FreeFile(f);
	unlink(QPM_DUMP_FILE ".tmp");
}

/* ---------------------------------------------------------------- */
/* Plans: identity, settings, text                                    */
/* ---------------------------------------------------------------- */

static inline uint64
mix(uint64 h, uint64 v)
{
	return hash_combine64(h, hash_bytes_uint32_extended((uint32) v, (uint32) (v >> 32)));
}

static uint64
mix_str(uint64 h, const char *s)
{
	return hash_combine64(h, hash_bytes_extended((const unsigned char *) s, strlen(s), 0));
}

typedef struct PlanWalk
{
	List	   *rtable;
	bool		unsupported;	/* a partitioned table or grouping sets */
} PlanWalk;

static uint64 hash_plan(Plan *p, PlanWalk *w, uint64 h);

static uint64
hash_plans(List *plans, PlanWalk *w, uint64 h)
{
	ListCell   *lc;

	h = mix(h, list_length(plans));
	foreach(lc, plans)
		h = hash_plan((Plan *) lfirst(lc), w, h);
	return h;
}

static uint64
hash_plan(Plan *p, PlanWalk *w, uint64 h)
{
	if (p == NULL)
		return mix(h, 0);
	h = mix(h, (uint64) nodeTag(p) + 1);
	switch (nodeTag(p))
	{
		case T_SeqScan:
		case T_SampleScan:
		case T_IndexScan:
		case T_IndexOnlyScan:
		case T_BitmapIndexScan:
		case T_BitmapHeapScan:
		case T_TidScan:
		case T_TidRangeScan:
		case T_SubqueryScan:
		case T_FunctionScan:
		case T_ValuesScan:
		case T_TableFuncScan:
		case T_CteScan:
		case T_NamedTuplestoreScan:
		case T_WorkTableScan:
		case T_ForeignScan:
		case T_CustomScan:
			{
				Index		rti = ((Scan *) p)->scanrelid;

				if (rti > 0 && rti <= list_length(w->rtable))
				{
					RangeTblEntry *rte = rt_fetch(rti, w->rtable);

					if (rte->rtekind == RTE_RELATION)
					{
						h = mix(h, rte->relid);
						if (rte->relkind == RELKIND_PARTITIONED_TABLE)
							w->unsupported = true;
					}
				}
				break;
			}
		default:
			break;
	}
	switch (nodeTag(p))
	{
		case T_IndexScan:
			h = mix(h, ((IndexScan *) p)->indexid);
			break;
		case T_IndexOnlyScan:
			h = mix(h, ((IndexOnlyScan *) p)->indexid);
			break;
		case T_BitmapIndexScan:
			h = mix(h, ((BitmapIndexScan *) p)->indexid);
			break;
		case T_NestLoop:
		case T_MergeJoin:
		case T_HashJoin:
			h = mix(h, ((Join *) p)->jointype);
			break;
		case T_Agg:
			h = mix(h, ((Agg *) p)->aggstrategy);
			if (((Agg *) p)->groupingSets != NIL)
				w->unsupported = true;
			break;
		case T_Append:
			h = hash_plans(((Append *) p)->appendplans, w, h);
			break;
		case T_MergeAppend:
			h = hash_plans(((MergeAppend *) p)->mergeplans, w, h);
			break;
		case T_BitmapAnd:
			h = hash_plans(((BitmapAnd *) p)->bitmapplans, w, h);
			break;
		case T_BitmapOr:
			h = hash_plans(((BitmapOr *) p)->bitmapplans, w, h);
			break;
		case T_SubqueryScan:
			h = hash_plan(((SubqueryScan *) p)->subplan, w, h);
			break;
		case T_CustomScan:
			h = mix_str(h, ((CustomScan *) p)->methods->CustomName);
			h = hash_plans(((CustomScan *) p)->custom_plans, w, h);
			break;
		case T_ModifyTable:
			h = mix(h, ((ModifyTable *) p)->operation);
			break;
		default:
			break;
	}
	h = hash_plan(p->lefttree, w, h);
	return hash_plan(p->righttree, w, h);
}

/* plan_id: the plan's shape; *unsupported when Google's QPM skips it. */
static uint64
plan_id(PlannedStmt *ps, bool *unsupported)
{
	PlanWalk	w;
	uint64		h;

	w.rtable = ps->rtable;
	w.unsupported = false;
	h = hash_plan(ps->planTree, &w, 0x51504d);
	h = hash_plans(ps->subplans, &w, h);
	if (unsupported)
		*unsupported = w.unsupported;
	return h;
}

static uint32
current_mask(void)
{
	uint32		m = 0;
	int			i;

	for (i = 0; i < QPM_NGUCS; i++)
	{
		const char *v = GetConfigOption(qpm_gucs[i], true, false);

		if (v == NULL || strcmp(v, "on") == 0)
			m |= (1u << i);
	}
	return m;
}

/*
 * The cost to compare plans by: without disable_cost's penalty, which
 * PostgreSQL before 18 adds to the cost of each disabled node.
 */
static double
plan_cost(PlannedStmt *ps)
{
	double		c = ps->planTree->total_cost;
#if PG_VERSION_NUM < 180000
	int			i;

	for (i = 0; i < 64 && c >= 1.0e10; i++)
		c -= 1.0e10;
#endif
	return c;
}

static bool
ident_char(char c)
{
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '_' || c == '$' || (unsigned char) c >= 0x80;
}

/* skip_cast skips a cast (::type) at s, answering its end. */
static const char *
skip_cast(const char *s)
{
	static const char *const words[] = {" without time zone", " with time zone", " varying", " precision", NULL};

	if (s[0] != ':' || s[1] != ':')
		return s;
	s += 2;
	for (;;)
	{
		if (*s == '"')
		{
			for (s++; *s && *s != '"'; s++)
				;
			if (*s)
				s++;
		}
		else
			while (ident_char(*s))
				s++;
		if (*s == '.')
		{
			s++;
			continue;
		}
		break;
	}
	for (;;)
	{
		int			i;
		bool		more = false;

		for (i = 0; words[i]; i++)
			if (strncmp(s, words[i], strlen(words[i])) == 0)
			{
				s += strlen(words[i]);
				more = true;
			}
		if (!more)
			break;
	}
	if (*s == '(')
	{
		const char *t = s + 1;

		while ((*t >= '0' && *t <= '9') || *t == ',' || *t == ' ')
			t++;
		if (*t == ')')
			s = t + 1;
	}
	while (s[0] == '[' && s[1] == ']')
		s += 2;
	return s;
}

/*
 * normalize_plan writes the plan text with its constants as ?: string
 * literals with their casts, numbers and parameters ($1). A number right
 * after ": " (Workers Planned: 2) is a property, not a constant.
 */
static char *
normalize_plan(const char *in)
{
	StringInfoData out;
	const char *s = in;

	initStringInfo(&out);
	while (*s)
	{
		char		prev = out.len > 0 ? out.data[out.len - 1] : '\0';

		if (*s == '"')
		{
			const char *t = s + 1;

			while (*t && *t != '"')
				t++;
			if (*t)
				t++;
			appendBinaryStringInfo(&out, s, t - s);
			s = t;
		}
		else if (*s == '\'' || (*s == 'E' && s[1] == '\'' && !ident_char(prev)))
		{
			if (*s == 'E')
				s++;
			for (s++; *s; s++)
			{
				if (*s == '\\' && s[1])
					s++;
				else if (*s == '\'')
				{
					if (s[1] == '\'')
						s++;
					else
					{
						s++;
						break;
					}
				}
			}
			appendStringInfoChar(&out, '?');
			s = skip_cast(s);
		}
		else if ((*s >= '0' && *s <= '9') && !ident_char(prev) && prev != '.' &&
				 !(out.len >= 2 && out.data[out.len - 2] == ':' && prev == ' '))
		{
			while ((*s >= '0' && *s <= '9') || *s == '.')
				s++;
			if ((*s == 'e' || *s == 'E') && (s[1] == '+' || s[1] == '-' || (s[1] >= '0' && s[1] <= '9')))
			{
				s += 2;
				while (*s >= '0' && *s <= '9')
					s++;
			}
			appendStringInfoChar(&out, '?');
			s = skip_cast(s);
		}
		else if (*s == '$' && s[1] >= '0' && s[1] <= '9' && !ident_char(prev))
		{
			for (s++; *s >= '0' && *s <= '9'; s++)
				;
			appendStringInfoChar(&out, '?');
		}
		else
			appendStringInfoChar(&out, *s++);
	}
	return out.data;
}

static char *
plan_text(QueryDesc *qd)
{
	ExplainState *es = NewExplainState();
	char	   *s;
	int			len;

	es->verbose = true;
	es->costs = false;
	es->format = EXPLAIN_FORMAT_TEXT;
	ExplainBeginOutput(es);
	ExplainPrintPlan(es, qd);
	ExplainEndOutput(es);
	/* VERBOSE adds the query identifier, which the view shows apart. */
	{
		char	   *qi = strstr(es->str->data, "\nQuery Identifier:");

		if (qi)
			*qi = '\0';
	}
	len = strlen(es->str->data);
	while (len > 0 && es->str->data[len - 1] == '\n')
		len--;
	es->str->data[len] = '\0';
	s = normalize_plan(es->str->data);
	if (strlen(s) >= QPM_MAX_PLAN_TEXT)
		s[pg_mbcliplen(s, strlen(s), QPM_MAX_PLAN_TEXT - 1)] = '\0';
	return s;
}

/* query_text: the statement's text, with its ';' when it has one. */
static char *
query_text(QueryDesc *qd)
{
	const char *src = qd->sourceText ? qd->sourceText : "";
	int			loc = qd->plannedstmt->stmt_location;
	int			len = qd->plannedstmt->stmt_len;
	int			n = strlen(src);
	char	   *s;

	if (loc < 0 || loc > n)
	{
		loc = 0;
		len = n;
	}
	if (len <= 0 || loc + len > n)
		len = n - loc;
	src += loc;
	while (len > 0 && scanner_isspace(*src))
	{
		src++;
		len--;
	}
	while (len > 0 && scanner_isspace(src[len - 1]))
		len--;
	if (len > 0 && src[len - 1] != ';')
	{
		const char *t = src + len;

		while (*t && scanner_isspace(*t))
			t++;
		if (*t == ';')
			len = t - src + 1;
	}
	if (len >= QPM_MAX_QUERY_TEXT)
		len = pg_mbcliplen(src, len, QPM_MAX_QUERY_TEXT - 1);
	s = palloc(len + 1);
	memcpy(s, src, len);
	s[len] = '\0';
	return s;
}

/* ---------------------------------------------------------------- */
/* Tracking                                                          */
/* ---------------------------------------------------------------- */

static bool
tracking(void)
{
	return qpm_enabled && qpm && qpm_track && !RecoveryInProgress();
}

static void
qpm_track_plan(QueryDesc *qd, double seconds)
{
	QpmKey		key;
	QpmEntry   *e;
	bool		unsupported;
	char	   *q,
			   *p;
	TimestampTz now = GetCurrentTimestamp();

	memset(&key, 0, sizeof(key));
	key.dbid = MyDatabaseId;
	key.userid = GetUserId();
	key.queryid = (uint64) qd->plannedstmt->queryId;
	key.planid = plan_id(qd->plannedstmt, &unsupported);
	if (unsupported)
		return;

	LWLockAcquire(qpm->lock, LW_SHARED);
	e = hash_search(qpm_hash, &key, HASH_FIND, NULL);
	if (e)
	{
		SpinLockAcquire(&e->mutex);
		e->calls++;
		e->total_time += seconds;
		e->last_used = now;
		SpinLockRelease(&e->mutex);
		LWLockRelease(qpm->lock);
		return;
	}
	if (hash_get_num_entries(qpm_hash) >= QPM_MAX_PLANS)
	{
		LWLockRelease(qpm->lock);
		return;
	}
	LWLockRelease(qpm->lock);

	q = query_text(qd);
	p = plan_text(qd);
	LWLockAcquire(qpm->lock, LW_EXCLUSIVE);
	e = qpm_insert(&key, q, strlen(q), p, strlen(p));
	if (e)
	{
		if (e->calls == 0)
		{
			e->mask = current_mask();
			e->created = now;
		}
		e->calls++;
		e->total_time += seconds;
		e->last_used = now;
	}
	LWLockRelease(qpm->lock);
	pfree(q);
	pfree(p);
}

static void
qpm_start(QueryDesc *qd, int eflags)
{
	if (prev_start)
		prev_start(qd, eflags);
	else
		standard_ExecutorStart(qd, eflags);
	if (nesting == 0 && tracking() && qd->plannedstmt->queryId != UINT64CONST(0) &&
		qd->plannedstmt->commandType != CMD_UTILITY && !(eflags & EXEC_FLAG_EXPLAIN_ONLY))
	{
		if (qd->totaltime == NULL)
		{
			MemoryContext old = MemoryContextSwitchTo(qd->estate->es_query_cxt);

			qd->totaltime = InstrAlloc(1, INSTRUMENT_TIMER, false);
			MemoryContextSwitchTo(old);
		}
		{
			MemoryContext old = MemoryContextSwitchTo(TopMemoryContext);

			tracked_qds = lappend(tracked_qds, qd);
			MemoryContextSwitchTo(old);
		}
	}
}

#if PG_VERSION_NUM >= 180000
static void
qpm_run(QueryDesc *qd, ScanDirection dir, uint64 count)
#else
static void
qpm_run(QueryDesc *qd, ScanDirection dir, uint64 count, bool once)
#endif
{
	nesting++;
	PG_TRY();
	{
#if PG_VERSION_NUM >= 180000
		if (prev_run)
			prev_run(qd, dir, count);
		else
			standard_ExecutorRun(qd, dir, count);
#else
		if (prev_run)
			prev_run(qd, dir, count, once);
		else
			standard_ExecutorRun(qd, dir, count, once);
#endif
	}
	PG_FINALLY();
	{
		nesting--;
	}
	PG_END_TRY();
}

static void
qpm_finish(QueryDesc *qd)
{
	nesting++;
	PG_TRY();
	{
		if (prev_finish)
			prev_finish(qd);
		else
			standard_ExecutorFinish(qd);
	}
	PG_FINALLY();
	{
		nesting--;
	}
	PG_END_TRY();
}

static void
qpm_end(QueryDesc *qd)
{
	if (tracked_qds != NIL && list_member_ptr(tracked_qds, qd))
	{
		tracked_qds = list_delete_ptr(tracked_qds, qd);
		if (qd->totaltime && tracking())
		{
			InstrEndLoop(qd->totaltime);
			qpm_track_plan(qd, qd->totaltime->total);
		}
	}
	if (prev_end)
		prev_end(qd);
	else
		standard_ExecutorEnd(qd);
}

static void
qpm_utility(PlannedStmt *pstmt, const char *queryString, bool readOnlyTree,
			ProcessUtilityContext context, ParamListInfo params,
			QueryEnvironment *queryEnv, DestReceiver *dest, QueryCompletion *qc)
{
	Node	   *n = pstmt->utilityStmt;
	/* An EXECUTE's or a cursor's plan is its statement's, as pg_stat_statements counts it. */
	bool		nest = !(IsA(n, ExecuteStmt) || IsA(n, DeclareCursorStmt) || IsA(n, FetchStmt) || IsA(n, ClosePortalStmt));

	if (nest)
		nesting++;
	PG_TRY();
	{
		if (prev_utility)
			prev_utility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
		else
			standard_ProcessUtility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
	}
	PG_FINALLY();
	{
		if (nest)
			nesting--;
	}
	PG_END_TRY();
}

static void
qpm_xact(XactEvent event, void *arg)
{
	if (event == XACT_EVENT_ABORT || event == XACT_EVENT_PARALLEL_ABORT)
	{
		list_free(tracked_qds);
		tracked_qds = NIL;
		nesting = 0;
	}
}

/* ---------------------------------------------------------------- */
/* Steering                                                          */
/* ---------------------------------------------------------------- */

static void
qpm_inval_rel(Datum arg, Oid relid)
{
	if (relid == InvalidOid || relid == cache_rel)
		cache_valid = false;
}

static void
qpm_inval_sys(Datum arg, int cacheid, uint32 hashvalue)
{
	cache_valid = false;
}

static uint64
numeric_u64(Datum d)
{
	char	   *s = DatumGetCString(DirectFunctionCall1(numeric_out, d));

	return strtoull(s, NULL, 10);
}

static Datum
u64_numeric(uint64 v)
{
	char		buf[32];

	snprintf(buf, sizeof(buf), UINT64_FORMAT, v);
	return DirectFunctionCall3(numeric_in, CStringGetDatum(buf), ObjectIdGetDatum(InvalidOid), Int32GetDatum(-1));
}

/* load_cache reads the database's approved plans from managed_plans. */
static void
load_cache(void)
{
	Oid			nsp;
	Relation	rel;
	SysScanDesc scan;
	HeapTuple	tup;
	int			cap = 16;

	if (cache_valid && cache_db == MyDatabaseId)
		return;
	if (cache)
		pfree(cache);
	cache = NULL;
	cache_n = 0;
	cache_rel = InvalidOid;
	cache_db = MyDatabaseId;
	cache_valid = true;
	nsp = get_namespace_oid(QPM_SCHEMA, true);
	if (!OidIsValid(nsp))
		return;
	cache_rel = get_relname_relid(QPM_MANAGED, nsp);
	if (!OidIsValid(cache_rel))
		return;
	cache = MemoryContextAlloc(TopMemoryContext, cap * sizeof(Approved));
	rel = table_open(cache_rel, AccessShareLock);
	scan = systable_beginscan(rel, InvalidOid, false, NULL, 0, NULL);
	while ((tup = systable_getnext(scan)) != NULL)
	{
		TupleDesc	td = RelationGetDescr(rel);
		bool		qn,
					pn,
					sn,
					mn;
		Datum		qd = heap_getattr(tup, 1, td, &qn);
		Datum		pd = heap_getattr(tup, 2, td, &pn);
		Datum		sd = heap_getattr(tup, 4, td, &sn);
		Datum		md = heap_getattr(tup, 5, td, &mn);
		char	   *status;

		if (qn || pn || sn)
			continue;
		status = TextDatumGetCString(sd);
		if (strcmp(status, "approved") != 0)
			continue;
		if (cache_n == cap)
		{
			cap *= 2;
			cache = repalloc(cache, cap * sizeof(Approved));
		}
		cache[cache_n].queryid = numeric_u64(qd);
		cache[cache_n].planid = numeric_u64(pd);
		cache[cache_n].mask = mn ? 0xffffffffu : (uint32) DatumGetInt32(md);
		cache_n++;
	}
	systable_endscan(scan);
	table_close(rel, AccessShareLock);
}

static bool
has_unsupported(Query *parse)
{
	ListCell   *lc;

	if (parse->groupingSets != NIL)
		return true;
	foreach(lc, parse->rtable)
	{
		RangeTblEntry *rte = lfirst(lc);

		if (rte->rtekind == RTE_RELATION && rte->relkind == RELKIND_PARTITIONED_TABLE)
			return true;
	}
	return false;
}

static PlannedStmt *
plan_once(Query *parse, const char *query_string, int cursorOptions, ParamListInfo params)
{
	Query	   *copy = copyObject(parse);

	if (prev_planner)
		return prev_planner(copy, query_string, cursorOptions, params);
	return standard_planner(copy, query_string, cursorOptions, params);
}

/*
 * plan_with plans parse with the settings of mask set, or, when off is
 * non-zero, with the session's settings less those bits.
 */
static PlannedStmt *
plan_with(Query *parse, const char *qs, int opts, ParamListInfo params, uint32 mask, uint32 off)
{
	int			nest = NewGUCNestLevel();
	PlannedStmt *ps = NULL;
	int			i;

	PG_TRY();
	{
		for (i = 0; i < QPM_NGUCS; i++)
		{
			bool		on;

			if (off != 0)
			{
				if (!(off & (1u << i)))
					continue;
				on = false;
			}
			else
				on = (mask & (1u << i)) != 0;
			(void) set_config_option(qpm_gucs[i], on ? "on" : "off", PGC_USERSET, PGC_S_SESSION,
									 GUC_ACTION_SAVE, true, 0, false);
		}
		ps = plan_once(parse, qs, opts, params);
	}
	PG_CATCH();
	{
		AtEOXact_GUC(false, nest);
		PG_RE_THROW();
	}
	PG_END_TRY();
	AtEOXact_GUC(true, nest);
	return ps;
}

/*
 * qpm_planner steers a query with approved plans in this database to the
 * cheapest of them it can reach (see the header).
 */
static PlannedStmt *
qpm_planner(Query *parse, const char *query_string, int cursorOptions, ParamListInfo params)
{
	static const uint32 scans[] = {0, B_SEQ, B_IDX | B_IOS, B_BMP, B_IDX | B_IOS | B_BMP, B_SEQ | B_BMP,
	B_SEQ | B_IDX | B_IOS, B_IOS, B_SEQ | B_IOS | B_BMP};
	static const uint32 joins[] = {0, B_HASHJ, B_MERGEJ, B_NESTL, B_HASHJ | B_MERGEJ, B_HASHJ | B_NESTL, B_MERGEJ | B_NESTL};
	static const uint32 others[] = {B_HASHAGG, B_SORT, B_MAT, B_MEMO, B_ISORT, B_HASHAGG | B_SORT};
	uint64		qid = (uint64) parse->queryId;
	PlannedStmt *usual,
			   *best = NULL;
	double		best_cost = 0;
	Approved   *mine;
	bool	   *found;
	int			n = 0,
				found_n = 0,
				i,
				s,
				j;
	uint64		id;

	if (!(qpm_enabled && qpm_steer && qid != UINT64CONST(0) && parse->commandType != CMD_UTILITY &&
		  !RecoveryInProgress() && IsTransactionState()) || has_unsupported(parse))
		return plan_once(parse, query_string, cursorOptions, params);
	load_cache();
	for (i = 0; i < cache_n; i++)
		n += cache[i].queryid == qid;
	if (n == 0)
		return plan_once(parse, query_string, cursorOptions, params);
	/* A copy: planning may invalidate the cache. */
	mine = palloc(n * sizeof(Approved));
	n = 0;
	for (i = 0; i < cache_n; i++)
		if (cache[i].queryid == qid)
			mine[n++] = cache[i];

	usual = plan_once(parse, query_string, cursorOptions, params);
	id = plan_id(usual, NULL);
	for (i = 0; i < n; i++)
		if (mine[i].planid == id)
		{
			pfree(mine);
			return usual;
		}
	found = palloc0(n * sizeof(bool));
#define CONSIDER(stmt) \
	do { \
		PlannedStmt *c_ = (stmt); \
		uint64 id_ = plan_id(c_, NULL); \
		int x_; \
		for (x_ = 0; x_ < n; x_++) \
			if (mine[x_].planid == id_) \
			{ \
				if (!found[x_]) { found[x_] = true; found_n++; } \
				if (best == NULL || plan_cost(c_) < best_cost) { best = c_; best_cost = plan_cost(c_); } \
				break; \
			} \
	} while (0)
	/* The settings each approved plan was tracked under. */
	for (i = 0; i < n && found_n < n; i++)
		if (mine[i].mask != 0xffffffffu)
			CONSIDER(plan_with(parse, query_string, cursorOptions, params, mine[i].mask, 0));
	/* Then scan and join methods turned off in turn. */
	for (s = 0; s < lengthof(scans) && found_n < n; s++)
		for (j = 0; j < lengthof(joins) && found_n < n; j++)
			if (scans[s] | joins[j])
				CONSIDER(plan_with(parse, query_string, cursorOptions, params, 0, scans[s] | joins[j]));
	for (s = 0; s < lengthof(others) && found_n < n; s++)
		for (j = 0; j < lengthof(scans) && found_n < n; j++)
			CONSIDER(plan_with(parse, query_string, cursorOptions, params, 0, others[s] | scans[j]));
#undef CONSIDER
	pfree(found);
	pfree(mine);
	/* None reachable: the usual plan. */
	return best ? best : usual;
}

/* ---------------------------------------------------------------- */
/* SQL functions                                                     */
/* ---------------------------------------------------------------- */

static void
require_enabled(void)
{
	if (!qpm_enabled || !qpm)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("query plan management is not enabled on this instance"),
				 errhint("Set the database flag google_plan_management.enabled to on.")));
}

/*
 * _tracked_plans(): the repository, every database's: db_id, user_id,
 * logical_query_id, plan_id, query, plan, total_execution_time,
 * num_executions, creation_time, last_used_time, config_mask.
 */
PG_FUNCTION_INFO_V1(qpm_tracked_plans);
Datum
qpm_tracked_plans(PG_FUNCTION_ARGS)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	TupleDesc	tupdesc;
	Tuplestorestate *ts;
	MemoryContext old;
	HASH_SEQ_STATUS seq;
	QpmEntry   *e;

	require_enabled();
	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo) || !(rsinfo->allowedModes & SFRM_Materialize))
		ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
						errmsg("set-valued function called in context that cannot accept a set")));
	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		elog(ERROR, "return type must be a row type");
	old = MemoryContextSwitchTo(rsinfo->econtext->ecxt_per_query_memory);
	tupdesc = CreateTupleDescCopy(tupdesc);
	ts = tuplestore_begin_heap(true, false, work_mem);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setResult = ts;
	rsinfo->setDesc = tupdesc;
	MemoryContextSwitchTo(old);

	LWLockAcquire(qpm->lock, LW_SHARED);
	hash_seq_init(&seq, qpm_hash);
	while ((e = hash_seq_search(&seq)) != NULL)
	{
		Datum		v[11];
		bool		nulls[11] = {0};
		QpmEntry	c;

		SpinLockAcquire(&e->mutex);
		c = *e;
		SpinLockRelease(&e->mutex);
		v[0] = ObjectIdGetDatum(c.key.dbid);
		v[1] = ObjectIdGetDatum(c.key.userid);
		v[2] = u64_numeric(c.key.queryid);
		v[3] = u64_numeric(c.key.planid);
		v[4] = PointerGetDatum(cstring_to_text_with_len(qpm_arena + c.qoff, c.qlen));
		v[5] = PointerGetDatum(cstring_to_text_with_len(qpm_arena + c.poff, c.plen));
		v[6] = Float8GetDatum(c.total_time);
		v[7] = Int64GetDatum(c.calls);
		v[8] = TimestampTzGetDatum(c.created);
		v[9] = TimestampTzGetDatum(c.last_used);
		v[10] = Int32GetDatum((int32) c.mask);
		tuplestore_putvalues(ts, tupdesc, v, nulls);
	}
	LWLockRelease(qpm->lock);
	return (Datum) 0;
}

/* _invalidate(): every backend reloads its approved plans. */
PG_FUNCTION_INFO_V1(qpm_invalidate);
Datum
qpm_invalidate(PG_FUNCTION_ARGS)
{
	Oid			nsp = get_namespace_oid(QPM_SCHEMA, false);
	Oid			rel = get_relname_relid(QPM_MANAGED, nsp);

	if (OidIsValid(rel))
		CacheInvalidateRelcacheByRelid(rel);
	cache_valid = false;
	PG_RETURN_VOID();
}

/* ---------------------------------------------------------------- */

void
_PG_init(void)
{
	if (!process_shared_preload_libraries_in_progress)
		return;
	DefineCustomBoolVariable("google_plan_management.enabled",
							 "Enables query plan management.", NULL,
							 &qpm_enabled, false, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_plan_management.enable_track_plans",
							 "Tracks the plans the optimizer makes in the query plan repository.", NULL,
							 &qpm_track, true, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("google_plan_management.enable_steer_plans",
							 "Runs a query with one of its approved plans.", NULL,
							 &qpm_steer, true, PGC_SUSET, 0, NULL, NULL, NULL);
#if PG_VERSION_NUM >= 150000
	MarkGUCPrefixReserved("google_plan_management");
#else
	EmitWarningsOnPlaceholders("google_plan_management");
#endif
	if (!qpm_enabled)
		return;
	EnableQueryId();
#if PG_VERSION_NUM >= 150000
	prev_shmem_request = shmem_request_hook;
	shmem_request_hook = qpm_request;
#else
	qpm_request();
#endif
	prev_shmem_startup = shmem_startup_hook;
	shmem_startup_hook = qpm_startup;
	prev_planner = planner_hook;
	planner_hook = qpm_planner;
	prev_start = ExecutorStart_hook;
	ExecutorStart_hook = qpm_start;
	prev_run = ExecutorRun_hook;
	ExecutorRun_hook = qpm_run;
	prev_finish = ExecutorFinish_hook;
	ExecutorFinish_hook = qpm_finish;
	prev_end = ExecutorEnd_hook;
	ExecutorEnd_hook = qpm_end;
	prev_utility = ProcessUtility_hook;
	ProcessUtility_hook = qpm_utility;
	RegisterXactCallback(qpm_xact, NULL);
	CacheRegisterRelcacheCallback(qpm_inval_rel, (Datum) 0);
	CacheRegisterSyscacheCallback(NAMESPACEOID, qpm_inval_sys, (Datum) 0);
}
