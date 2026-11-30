/*
 * CloudBurrow's google_ml_integration: optimized AI functions (#2286).
 *
 * Google's optimized ai.if(prompt, embedding, llm_model_id) identifies its
 * proxy model by "the function type, table OID, content expression, and
 * embedding column" (ai/accelerate-queries-optimized-functions), which a
 * SQL function cannot see. So, as Google's extension does from
 * shared_preload_libraries, this module
 *
 *   - rewrites each top-level call of ai.if(text, real[], varchar) or
 *     google_ml.if(text, real[], varchar) at parse analysis into
 *     google_ml._if_optimized(prompt, embedding, llm_model_id, table_oid,
 *     content_expr, embedding_column), when every argument's columns are
 *     one table's (Google's "all arguments to the AI function must
 *     originate from the same table alias"); a call in a subquery or a
 *     CTE is left alone, as Google documents those unsupported;
 *   - trains proxy models in a background worker named "Cost Optimized AI
 *     Function Worker" (google_ml.proxy_training_jobs's application name),
 *     google_ml._schedule_training, which a dynamic shared memory segment
 *     hands the training request;
 *   - totals the rows its proxy models evaluated and the tokens they saved
 *     in each transaction and tells the model gateway at its end, for
 *     node/mlintegration/proxy_model_rows_evaluated_count and
 *     proxy_model_estimated_token_savings_count.
 *
 * CloudBurrow's own code, under the repository's licence (Apache-2.0).
 */
#include "postgres.h"

#include <curl/curl.h>

#include "access/xact.h"
#include "catalog/namespace.h"
#include "catalog/pg_class.h"
#include "catalog/pg_collation.h"
#include "catalog/pg_type.h"
#include "executor/spi.h"
#include "fmgr.h"
#include "miscadmin.h"
#include "nodes/makefuncs.h"
#include "nodes/nodeFuncs.h"
#include "optimizer/optimizer.h"
#include "parser/analyze.h"
#include "parser/parse_func.h"
#include "parser/parsetree.h"
#include "pgstat.h"
#include "postmaster/bgworker.h"
#include "rewrite/rewriteManip.h"
#include "storage/dsm.h"
#include "storage/ipc.h"
#include "tcop/tcopprot.h"
#include "utils/builtins.h"
#include "utils/guc.h"
#include "utils/lsyscache.h"
#include "utils/ruleutils.h"
#include "utils/snapmgr.h"
#include "utils/wait_event.h"

void		_PG_init(void);
PGDLLEXPORT void google_ml_proxy_worker(Datum arg);

PG_FUNCTION_INFO_V1(google_ml_schedule_training);
PG_FUNCTION_INFO_V1(google_ml_proxy_tally);

#define WORKER_NAME "Cost Optimized AI Function Worker"

static post_parse_analyze_hook_type prev_post_parse_analyze = NULL;

typedef struct RewriteCtx
{
	Query	   *query;
	Oid			sources[2];
	Oid			target;
} RewriteCtx;

static Oid
lookup_function(const char *schema, const char *name, int nargs, Oid *types)
{
	if (!OidIsValid(get_namespace_oid(schema, true)))
		return InvalidOid;
	return LookupFuncName(list_make2(makeString(pstrdup(schema)), makeString(pstrdup(name))), nargs, types, true);
}

/* The single relation column of expr, or NULL. */
static Var *
single_var(List *vars)
{
	Var		   *only = NULL;
	ListCell   *lc;

	foreach(lc, vars)
	{
		Var		   *v = (Var *) lfirst(lc);

		if (!IsA(v, Var) || v->varlevelsup != 0 || v->varattno <= 0)
			return NULL;
		if (only != NULL && (only->varno != v->varno || only->varattno != v->varattno))
			return NULL;
		only = v;
	}
	return only;
}

/* Rewrites one optimized ai.if call, when it can be. */
static void
rewrite_call(FuncExpr *f, RewriteCtx *c)
{
	Node	   *prompt,
			   *embedding;
	List	   *pvars,
			   *evars;
	Var		   *ev;
	ListCell   *lc;
	int			varno;
	RangeTblEntry *rte;
	char		relkind;
	Node	   *content;
	char	   *content_expr;
	char	   *column;
	List	   *args;

	if (list_length(f->args) < 2 || list_length(f->args) > 3)
		return;
	prompt = (Node *) linitial(f->args);
	embedding = (Node *) lsecond(f->args);
	pvars = pull_var_clause(prompt, PVC_RECURSE_AGGREGATES | PVC_RECURSE_WINDOWFUNCS | PVC_RECURSE_PLACEHOLDERS);
	evars = pull_var_clause(embedding, PVC_RECURSE_AGGREGATES | PVC_RECURSE_WINDOWFUNCS | PVC_RECURSE_PLACEHOLDERS);
	ev = single_var(evars);
	if (ev == NULL || pvars == NIL)
		return;
	varno = ev->varno;
	foreach(lc, pvars)
	{
		Var		   *v = (Var *) lfirst(lc);

		if (!IsA(v, Var) || v->varlevelsup != 0 || v->varno != varno)
			return;
	}
	if (list_length(f->args) == 3)
	{
		List	   *mvars = pull_var_clause((Node *) lthird(f->args), PVC_RECURSE_AGGREGATES | PVC_RECURSE_WINDOWFUNCS | PVC_RECURSE_PLACEHOLDERS);

		foreach(lc, mvars)
		{
			Var		   *v = (Var *) lfirst(lc);

			if (!IsA(v, Var) || v->varlevelsup != 0 || v->varno != varno)
				return;
		}
	}
	if (varno < 1 || varno > list_length(c->query->rtable))
		return;
	rte = rt_fetch(varno, c->query->rtable);
	if (rte->rtekind != RTE_RELATION)
		return;
	relkind = get_rel_relkind(rte->relid);
	if (relkind != RELKIND_RELATION && relkind != RELKIND_PARTITIONED_TABLE)
		return;

	/* The content expression as pg_get_expr shows it, over the table alone. */
	content = copyObject(prompt);
	if (varno != 1)
		ChangeVarNodes(content, varno, 1, 0);
	content_expr = deparse_expression(content, deparse_context_for(get_rel_name(rte->relid), rte->relid), false, false);
	column = get_attname(rte->relid, ev->varattno, false);

	args = list_copy(f->args);
	if (list_length(args) == 2)
		args = lappend(args, makeNullConst(VARCHAROID, -1, InvalidOid));
	args = lappend(args, makeConst(OIDOID, -1, InvalidOid, sizeof(Oid), ObjectIdGetDatum(rte->relid), false, true));
	args = lappend(args, makeConst(TEXTOID, -1, DEFAULT_COLLATION_OID, -1, PointerGetDatum(cstring_to_text(content_expr)), false, false));
	args = lappend(args, makeConst(TEXTOID, -1, DEFAULT_COLLATION_OID, -1, PointerGetDatum(cstring_to_text(column)), false, false));
	f->funcid = c->target;
	f->args = args;
}

static bool
rewrite_walker(Node *node, void *context)
{
	RewriteCtx *c = (RewriteCtx *) context;

	if (node == NULL)
		return false;
	if (IsA(node, Query))
		return false;			/* not in a subquery or a CTE */
	if (IsA(node, FuncExpr))
	{
		FuncExpr   *f = (FuncExpr *) node;

		if (f->funcid == c->sources[0] || f->funcid == c->sources[1])
			rewrite_call(f, c);
	}
	return expression_tree_walker(node, rewrite_walker, context);
}

#if PG_VERSION_NUM >= 140000
static void
google_ml_post_parse_analyze(ParseState *pstate, Query *query, JumbleState *jstate)
#else
static void
google_ml_post_parse_analyze(ParseState *pstate, Query *query)
#endif
{
	Oid			types[3] = {TEXTOID, FLOAT4ARRAYOID, VARCHAROID};
	Oid			ttypes[6] = {TEXTOID, FLOAT4ARRAYOID, VARCHAROID, OIDOID, TEXTOID, TEXTOID};
	RewriteCtx	c;

#if PG_VERSION_NUM >= 140000
	if (prev_post_parse_analyze)
		prev_post_parse_analyze(pstate, query, jstate);
#else
	if (prev_post_parse_analyze)
		prev_post_parse_analyze(pstate, query);
#endif
	if (query->commandType == CMD_UTILITY || !IsTransactionState())
		return;
	c.target = lookup_function("google_ml", "_if_optimized", 6, ttypes);
	if (!OidIsValid(c.target))
		return;
	c.query = query;
	c.sources[0] = lookup_function("ai", "if", 3, types);
	c.sources[1] = lookup_function("google_ml", "if", 3, types);
	if (!OidIsValid(c.sources[0]) && !OidIsValid(c.sources[1]))
		return;
	query_tree_walker(query, rewrite_walker, (void *) &c, 0);
}

/*
 * The background training worker: arg is the database, bgw_extra the
 * user it trains as and a dynamic shared memory segment holding the
 * training request (google_ml._train_proxy_request's JSON). Training does
 * not depend on the scheduling query's transaction: the worker registers
 * the model itself (waiting on the query's own registration, if it
 * commits) and trains it, so a query that fails, as one with
 * proxy_models_enable_llm_fallback off does, still schedules its model.
 */
typedef struct WorkerArgs
{
	Oid			user;
	dsm_handle	request;
} WorkerArgs;

Datum
google_ml_schedule_training(PG_FUNCTION_ARGS)
{
	BackgroundWorker w;
	WorkerArgs	a;
	text	   *req = PG_GETARG_TEXT_PP(0);
	Size		len = VARSIZE_ANY_EXHDR(req);
	dsm_segment *seg;
	char	   *addr;
	bool		ok;

	seg = dsm_create(len + 1, 0);
	addr = (char *) dsm_segment_address(seg);
	memcpy(addr, VARDATA_ANY(req), len);
	addr[len] = '\0';
	dsm_pin_segment(seg);

	memset(&w, 0, sizeof(w));
	memset(&a, 0, sizeof(a));
	a.user = GetUserId();
	a.request = dsm_segment_handle(seg);
	w.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
	w.bgw_start_time = BgWorkerStart_RecoveryFinished;
	w.bgw_restart_time = BGW_NEVER_RESTART;
	snprintf(w.bgw_library_name, sizeof(w.bgw_library_name), "google_ml_integration");
	snprintf(w.bgw_function_name, sizeof(w.bgw_function_name), "google_ml_proxy_worker");
	snprintf(w.bgw_name, sizeof(w.bgw_name), WORKER_NAME);
	snprintf(w.bgw_type, sizeof(w.bgw_type), WORKER_NAME);
	w.bgw_main_arg = ObjectIdGetDatum(MyDatabaseId);
	memcpy(w.bgw_extra, &a, sizeof(a));
	w.bgw_notify_pid = 0;
	ok = RegisterDynamicBackgroundWorker(&w, NULL);
	if (!ok)
		dsm_unpin_segment(a.request);
	dsm_detach(seg);
	PG_RETURN_BOOL(ok);
}

void
google_ml_proxy_worker(Datum arg)
{
	WorkerArgs	a;
	dsm_segment *seg;
	char	   *req;
	Oid			argtypes[1] = {TEXTOID};
	Datum		values[1];
	const char *sql = "SELECT google_ml._train_proxy_request($1::json)";

	memcpy(&a, MyBgworkerEntry->bgw_extra, sizeof(a));
	pqsignal(SIGTERM, die);
	BackgroundWorkerUnblockSignals();
	seg = dsm_attach(a.request);
	if (seg == NULL)
		proc_exit(0);
	req = strdup((char *) dsm_segment_address(seg));
	dsm_unpin_segment(a.request);
	dsm_detach(seg);
	if (req == NULL)
		proc_exit(0);
	BackgroundWorkerInitializeConnectionByOid(DatumGetObjectId(arg), a.user, 0);
	pgstat_report_appname(WORKER_NAME);

	SetCurrentStatementStartTimestamp();
	StartTransactionCommand();
	SPI_connect();
	PushActiveSnapshot(GetTransactionSnapshot());
	pgstat_report_activity(STATE_RUNNING, sql);
	values[0] = CStringGetTextDatum(req);
	(void) SPI_execute_with_args(sql, 1, argtypes, values, NULL, false, 1);
	SPI_finish();
	PopActiveSnapshot();
	CommitTransactionCommand();
	pgstat_report_activity(STATE_IDLE, NULL);
	free(req);
	proc_exit(0);
}

/*
 * The transaction's proxy model rows and estimated token savings, told to
 * the gateway when it ends.
 */
static int64 tally_rows = 0;
static double tally_tokens = 0;
static bool tally_registered = false;

static size_t
discard(char *ptr, size_t size, size_t nmemb, void *userdata)
{
	return size * nmemb;
}

static void
flush_tally(void)
{
	const char *gw = GetConfigOption("cloudburrow.ml_gateway", true, false);
	const char *server = GetConfigOption("cloudburrow.ml_server", true, false);
	char		url[1024];
	char		body[1024];
	CURL	   *h;
	struct curl_slist *hdrs = NULL;

	if (tally_rows == 0 && tally_tokens == 0)
		return;
	if (gw == NULL || gw[0] == '\0' || server == NULL || strchr(server, '"') != NULL)
	{
		tally_rows = 0;
		tally_tokens = 0;
		return;
	}
	snprintf(url, sizeof(url), "%s/proxy/usage", gw);
	snprintf(body, sizeof(body), "{\"server\":\"%s\",\"function_type\":\"IF\",\"rows\":" INT64_FORMAT ",\"tokens\":%.3f}",
			 server, tally_rows, tally_tokens);
	tally_rows = 0;
	tally_tokens = 0;
	if (curl_global_init(CURL_GLOBAL_ALL) != 0)
		return;
	h = curl_easy_init();
	if (h == NULL)
		return;
	hdrs = curl_slist_append(hdrs, "Content-Type: application/json");
	curl_easy_setopt(h, CURLOPT_URL, url);
	curl_easy_setopt(h, CURLOPT_POST, 1L);
	curl_easy_setopt(h, CURLOPT_POSTFIELDS, body);
	curl_easy_setopt(h, CURLOPT_HTTPHEADER, hdrs);
	curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, discard);
	curl_easy_setopt(h, CURLOPT_NOSIGNAL, 1L);
	curl_easy_setopt(h, CURLOPT_PROTOCOLS_STR, "http,https");
	curl_easy_setopt(h, CURLOPT_CONNECTTIMEOUT_MS, 10000L);
	curl_easy_setopt(h, CURLOPT_TIMEOUT_MS, 60000L);
	(void) curl_easy_perform(h);
	curl_slist_free_all(hdrs);
	curl_easy_cleanup(h);
}

static void
tally_xact(XactEvent event, void *arg)
{
	if (event == XACT_EVENT_COMMIT || event == XACT_EVENT_ABORT || event == XACT_EVENT_PARALLEL_COMMIT ||
		event == XACT_EVENT_PARALLEL_ABORT)
		flush_tally();
}

Datum
google_ml_proxy_tally(PG_FUNCTION_ARGS)
{
	if (!tally_registered)
	{
		RegisterXactCallback(tally_xact, NULL);
		tally_registered = true;
	}
	tally_rows += PG_ARGISNULL(0) ? 0 : PG_GETARG_INT64(0);
	tally_tokens += PG_ARGISNULL(1) ? 0 : PG_GETARG_FLOAT8(1);
	PG_RETURN_VOID();
}

void
_PG_init(void)
{
	prev_post_parse_analyze = post_parse_analyze_hook;
	post_parse_analyze_hook = google_ml_post_parse_analyze;
}
