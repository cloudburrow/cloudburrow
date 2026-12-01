/*
 * parameterized_views: CloudBurrow's emulation of AlloyDB's parameterized
 * secure views (#2317), the extension Google's extensions page lists as
 * parameterized_secure_views 1.0 and its how-to pages create as
 * parameterized_views.
 *
 * Google publishes no source, and changed PostgreSQL's parser for the
 * views' $@NAME parameters and for PREPARE ... AS RESTRICTED and EXECUTE
 * ... WITH VIEW PARAMETERS (parameterized-secure-views-overview,
 * manage-application-data-security-parameterized-secure-views,
 * secure-app-data-parameterized-secure-views, reference/alloydb-flags;
 * read 2026-12-01). PostgreSQL's parser has no hook, so the instance's
 * proxy and ExecuteSql rewrite that syntax (internal/service/alloydb/
 * psv.go) into SQL this library gives Google's behaviour to:
 *
 * - $@NAME arrives as parameterized_views.view_parameter('NAME'). CREATE
 *   VIEW infers each one's type as PREPARE infers a parameter's
 *   (parse_analyze_varparams) and stores the call cast to it, so
 *   "customer_id = $@app_end_userid" keeps an integer comparison.
 * - execute_parameterized_query (JSON and CURSOR forms) and a RESTRICTED
 *   prepared statement's EXECUTE run their query with the values given:
 *   every view_parameter call planned meanwhile becomes the value's
 *   constant, so a type mismatch is the type's input error, and a view
 *   queried any other way fails at its first row.
 * - Meanwhile the transaction is read-only and only SELECT, SHOW, CALL,
 *   DO (and EXPLAIN with parameterized_views.enable_explain) are allowed;
 *   functions of dblink, pg_cron and pg_background are refused; nested
 *   calls of either API are refused; the resource flags apply where they
 *   are stricter than the session's.
 *
 * The wording of every error below is CloudBurrow's: Google's pages give
 * none (UNVERIFIED, re-read 2026-12-01).
 */
#include "postgres.h"

#include "access/htup_details.h"
#include "access/xact.h"
#include "catalog/dependency.h"
#include "catalog/namespace.h"
#include "catalog/pg_authid.h"
#include "catalog/pg_proc.h"
#include "catalog/pg_type.h"
#include "commands/extension.h"
#include "commands/prepare.h"
#include "executor/executor.h"
#include "executor/spi.h"
#include "fmgr.h"
#include "funcapi.h"
#include "miscadmin.h"
#include "nodes/makefuncs.h"
#include "nodes/nodeFuncs.h"
#include "optimizer/cost.h"
#include "optimizer/planner.h"
#include "parser/analyze.h"
#include "parser/parse_coerce.h"
#include "parser/parse_collate.h"
#include "parser/parse_expr.h"
#include "parser/parse_func.h"
#include "parser/parse_node.h"
#include "storage/latch.h"
#include "storage/proc.h"
#include "tcop/cmdtag.h"
#include "tcop/utility.h"
#include "utils/acl.h"
#include "utils/array.h"
#include "utils/builtins.h"
#include "utils/fmgrprotos.h"
#include "utils/guc.h"
#include "utils/lsyscache.h"
#include "utils/memutils.h"
#include "utils/plancache.h"
#include "utils/timeout.h"
#include "utils/tuplestore.h"

PG_MODULE_MAGIC;

void		_PG_init(void);

#define PV_SCHEMA "parameterized_views"
#define PV_RESTRICTED_MARKER "/*parameterized_views:restricted*/"

/* The flags (reference/alloydb-flags). */
static bool pv_enabled = false;
static int	pv_json_max_rows = 1000000;
static int	pv_json_max_size = 1048576;	/* kB */
static int	pv_max_parallel = -1;
static int	pv_statement_timeout = 0;	/* ms */
static int	pv_temp_file_limit = -1;	/* kB */
static int	pv_work_mem = 0;	/* kB */
static bool pv_enable_explain = false;

static ProcessUtility_hook_type prev_utility = NULL;
static post_parse_analyze_hook_type prev_post_parse = NULL;
static planner_hook_type prev_planner = NULL;

/*
 * The running API call: its parameters' names and values (NULL for SQL
 * NULL). Calls do not nest.
 */
static bool pv_active = false;
static int	pv_nparams = 0;
static char **pv_names = NULL;
static char **pv_values = NULL;

/* The statements PREPARE ... AS RESTRICTED made, in TopMemoryContext. */
static List *pv_restricted = NIL;

static TimeoutId pv_timeout = MAX_TIMEOUTS;
static volatile sig_atomic_t pv_timed_out = false;

static bool
is_alloydb_superuser(void)
{
	Oid			role;

	if (superuser())
		return true;
	role = get_role_oid("alloydbsuperuser", true);
	return OidIsValid(role) && is_member_of_role(GetUserId(), role);
}

static void
require_enabled(void)
{
	if (!pv_enabled)
		ereport(ERROR,
				(errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
				 errmsg("parameterized views are not enabled on this instance"),
				 errhint("Set the database flag parameterized_views.enabled to on.")));
}

/* "any database user with AlloyDB superuser privileges can set ... on" */
static bool
check_enable_explain(bool *newval, void **extra, GucSource source)
{
	if (*newval && source >= PGC_S_CLIENT && IsTransactionState() && !is_alloydb_superuser())
	{
		GUC_check_errcode(ERRCODE_INSUFFICIENT_PRIVILEGE);
		GUC_check_errmsg("permission denied to set parameter \"parameterized_views.enable_explain\"");
		GUC_check_errhint("Only members of the alloydbsuperuser role can set it.");
		return false;
	}
	return true;
}

static Oid
view_parameter_oid(void)
{
	Oid			argtypes[1] = {TEXTOID};

	return LookupFuncName(list_make2(makeString(PV_SCHEMA), makeString("view_parameter")), 1, argtypes, true);
}

/* --- CREATE VIEW: $@NAME's type --- */

/* The name a raw view_parameter('NAME') call gives, NULL if f is none. */
static char *
raw_parameter_name(FuncCall *f, const char *fname)
{
	Node	   *arg;
	A_Const    *c;

	if (list_length(f->funcname) != 2 ||
		strcmp(strVal(linitial(f->funcname)), PV_SCHEMA) != 0 ||
		strcmp(strVal(lsecond(f->funcname)), fname) != 0)
		return NULL;
	if (strcmp(fname, "view_parameter") != 0)
		return "";
	if (list_length(f->args) != 1 || f->agg_order || f->agg_filter || f->over || f->agg_star || f->agg_distinct || f->func_variadic)
		return NULL;
	arg = linitial(f->args);
	if (!IsA(arg, A_Const))
		return NULL;
	c = (A_Const *) arg;
#if PG_VERSION_NUM >= 150000
	if (c->isnull || !IsA(&c->val, String))
		return NULL;
	return strVal(&c->val);
#else
	if (c->val.type != T_String)
		return NULL;
	return strVal(&c->val);
#endif
}

static bool
collect_parameters(Node *node, List **found)
{
	if (node == NULL)
		return false;
	if (IsA(node, FuncCall) && raw_parameter_name((FuncCall *) node, "view_parameter") != NULL)
		*found = lappend(*found, node);
	return raw_expression_tree_walker(node, collect_parameters, (void *) found);
}

/*
 * typed_parameters casts each view_parameter call in stmt's query to the
 * type PostgreSQL infers for a parameter in its place; a call whose type
 * is text, or cannot be inferred, stays as it is (and CREATE VIEW then
 * says what is wrong in its own words).
 */
static void
typed_parameters(ViewStmt *stmt, const char *queryString)
{
	List	   *calls = NIL;
	List	   *copies = NIL;
	Node	   *copy;
	Oid		   *types = NULL;
	int			ntypes = 0;
	int			n;
	int			i;
	bool		ok = true;
	MemoryContext oldcxt = CurrentMemoryContext;
	ResourceOwner oldowner = CurrentResourceOwner;

	collect_parameters(stmt->query, &calls);
	if (calls == NIL || !OidIsValid(get_namespace_oid(PV_SCHEMA, true)))
		return;
	n = list_length(calls);
	copy = copyObject(stmt->query);
	collect_parameters(copy, &copies);
	Assert(list_length(copies) == n);
	/* Each call of the copy becomes the parameter $i. */
	StaticAssertStmt(sizeof(ParamRef) <= sizeof(FuncCall), "ParamRef fits in FuncCall");
	StaticAssertStmt(sizeof(TypeCast) <= sizeof(FuncCall), "TypeCast fits in FuncCall");
	for (i = 0; i < n; i++)
	{
		FuncCall   *f = (FuncCall *) list_nth(copies, i);
		int			loc = f->location;
		ParamRef   *p = (ParamRef *) f;

		memset(f, 0, sizeof(FuncCall));
		p->type = T_ParamRef;
		p->number = i + 1;
		p->location = loc;
	}

	BeginInternalSubTransaction(NULL);
	MemoryContextSwitchTo(oldcxt);
	PG_TRY();
	{
		RawStmt    *raw = makeNode(RawStmt);
		Oid		   *ptypes = NULL;
		int			nptypes = 0;

		raw->stmt = copy;
		raw->stmt_location = -1;
		raw->stmt_len = 0;
#if PG_VERSION_NUM >= 150000
		(void) parse_analyze_varparams(raw, queryString, &ptypes, &nptypes, NULL);
#else
		(void) parse_analyze_varparams(raw, queryString, &ptypes, &nptypes);
#endif
		types = palloc0(sizeof(Oid) * n);
		for (i = 0; i < n && i < nptypes; i++)
			types[i] = ptypes[i];
		ntypes = n;
	}
	PG_CATCH();
	{
		MemoryContextSwitchTo(oldcxt);
		FlushErrorState();
		ok = false;
	}
	PG_END_TRY();
	RollbackAndReleaseCurrentSubTransaction();
	MemoryContextSwitchTo(oldcxt);
	CurrentResourceOwner = oldowner;
	if (!ok)
		return;

	for (i = 0; i < ntypes; i++)
	{
		FuncCall   *f = (FuncCall *) list_nth(calls, i);
		FuncCall   *inner;
		TypeCast   *tc;

		if (!OidIsValid(types[i]) || types[i] == UNKNOWNOID || types[i] == TEXTOID)
			continue;
		inner = copyObject(f);
		tc = (TypeCast *) f;
		memset(f, 0, sizeof(FuncCall));
		tc->type = T_TypeCast;
		tc->arg = (Node *) inner;
		tc->typeName = makeTypeNameFromOid(types[i], -1);
		tc->location = inner->location;
	}
}

/* --- The API calls --- */

static void
pv_timeout_handler(void)
{
	pv_timed_out = true;
	QueryCancelPending = true;
	InterruptPending = true;
	SetLatch(MyLatch);
}

typedef struct PVCall
{
	bool		save_read_only;
	int			nestlevel;
	bool		timer;
} PVCall;

static void
set_limit(const char *name, int value)
{
	char		buf[32];

	snprintf(buf, sizeof(buf), "%d", value);
	(void) set_config_option(name, buf, PGC_SUSET, PGC_S_SESSION, GUC_ACTION_SAVE, true, 0, false);
}

/*
 * pv_enter starts an API call with names and values: read-only, the
 * resource flags applied where stricter, the statement timer armed, and
 * the backend's cached plans dropped so none planned before is used.
 */
static void
pv_enter(PVCall *call, int n, char **names, char **values)
{
	require_enabled();
	if (pv_active)
		ereport(ERROR,
				(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
				 errmsg("parameterized views queries cannot be nested"),
				 errdetail("execute_parameterized_query and EXECUTE ... WITH VIEW PARAMETERS cannot be called while one of them runs.")));
	call->save_read_only = XactReadOnly;
	call->nestlevel = NewGUCNestLevel();
	call->timer = false;
	if (pv_work_mem > 0 && pv_work_mem < work_mem)
		set_limit("work_mem", pv_work_mem);
	if (pv_temp_file_limit >= 0 && (temp_file_limit < 0 || pv_temp_file_limit < temp_file_limit))
		set_limit("temp_file_limit", pv_temp_file_limit);
	if (pv_max_parallel >= 0 && pv_max_parallel < max_parallel_workers_per_gather)
		set_limit("max_parallel_workers_per_gather", pv_max_parallel);
	if (pv_statement_timeout > 0 && (StatementTimeout == 0 || pv_statement_timeout < StatementTimeout))
	{
		if (pv_timeout == MAX_TIMEOUTS)
			pv_timeout = RegisterTimeout(USER_TIMEOUT, pv_timeout_handler);
		pv_timed_out = false;
		enable_timeout_after(pv_timeout, pv_statement_timeout);
		call->timer = true;
	}
	ResetPlanCache();
	XactReadOnly = true;
	pv_nparams = n;
	pv_names = names;
	pv_values = values;
	pv_active = true;
}

/* pv_leave ends a call; ok when it succeeded. */
static void
pv_leave(PVCall *call, bool ok)
{
	pv_active = false;
	pv_nparams = 0;
	pv_names = pv_values = NULL;
	XactReadOnly = call->save_read_only;
	if (call->timer)
		disable_timeout(pv_timeout, false);
	if (ok)
		AtEOXact_GUC(true, call->nestlevel);
	ResetPlanCache();
}

/* pv_rethrow rethrows the current error, as a statement timeout's when it was the flag's. */
static void
pv_rethrow(void)
{
	if (pv_timed_out)
	{
		pv_timed_out = false;
		FlushErrorState();
		ereport(ERROR,
				(errcode(ERRCODE_QUERY_CANCELED),
				 errmsg("canceling statement due to statement timeout"),
				 errdetail("parameterized_views.statement_timeout is %d ms.", pv_statement_timeout)));
	}
	PG_RE_THROW();
}

/*
 * read_parameters reads param_names (text[]) and param_values (any
 * array) into names and values; their lengths must match.
 */
static int
read_parameters(FunctionCallInfo fcinfo, int names_arg, char ***names, char ***values)
{
	ArrayType  *na;
	ArrayType  *va;
	Datum	   *nd;
	bool	   *nn;
	Datum	   *vd;
	bool	   *vn;
	int			n;
	int			nv;
	int16		typlen;
	bool		typbyval;
	char		typalign;
	Oid			out;
	bool		isvarlena;
	int			i;
	int			j;

	if (PG_ARGISNULL(names_arg) || PG_ARGISNULL(names_arg + 1))
	{
		*names = *values = NULL;
		if (PG_ARGISNULL(names_arg) && PG_ARGISNULL(names_arg + 1))
			return 0;
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("param_names and param_values must both be given")));
	}
	na = PG_GETARG_ARRAYTYPE_P(names_arg);
	va = PG_GETARG_ARRAYTYPE_P(names_arg + 1);
	deconstruct_array(na, TEXTOID, -1, false, TYPALIGN_INT, &nd, &nn, &n);
	get_typlenbyvalalign(ARR_ELEMTYPE(va), &typlen, &typbyval, &typalign);
	deconstruct_array(va, ARR_ELEMTYPE(va), typlen, typbyval, typalign, &vd, &vn, &nv);
	if (n != nv)
		ereport(ERROR,
				(errcode(ERRCODE_INVALID_PARAMETER_VALUE),
				 errmsg("param_names has %d elements and param_values %d: they must be the same size", n, nv)));
	getTypeOutputInfo(ARR_ELEMTYPE(va), &out, &isvarlena);
	*names = palloc(sizeof(char *) * (n + 1));
	*values = palloc(sizeof(char *) * (n + 1));
	for (i = 0; i < n; i++)
	{
		if (nn[i])
			ereport(ERROR,
					(errcode(ERRCODE_NULL_VALUE_NOT_ALLOWED),
					 errmsg("param_names cannot contain NULL")));
		(*names)[i] = TextDatumGetCString(nd[i]);
		for (j = 0; j < i; j++)
			if (strcmp((*names)[i], (*names)[j]) == 0)
				ereport(ERROR,
						(errcode(ERRCODE_DUPLICATE_OBJECT),
						 errmsg("view parameter \"%s\" is given more than once", (*names)[i])));
		(*values)[i] = vn[i] ? NULL : OidOutputFunctionCall(out, vd[i]);
	}
	return n;
}

static Tuplestorestate *
materialize(FunctionCallInfo fcinfo)
{
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	MemoryContext old;
	TupleDesc	desc;
	Tuplestorestate *ts;

	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo) || !(rsinfo->allowedModes & SFRM_Materialize))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("set-valued function called in context that cannot accept a set")));
	old = MemoryContextSwitchTo(rsinfo->econtext->ecxt_per_query_memory);
	desc = CreateTemplateTupleDesc(1);
	TupleDescInitEntry(desc, (AttrNumber) 1, "execute_parameterized_query", JSONOID, -1, 0);
	ts = tuplestore_begin_heap(true, false, work_mem);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setResult = ts;
	rsinfo->setDesc = BlessTupleDesc(desc);
	MemoryContextSwitchTo(old);
	return ts;
}

/*
 * execute_parameterized_query(query, param_names, param_values): the
 * query's rows as JSON, as ROW_TO_JSON() gives them, within
 * json_results_max_rows and json_results_max_size.
 */
PG_FUNCTION_INFO_V1(pv_execute_json);
Datum
pv_execute_json(PG_FUNCTION_ARGS)
{
	char	   *query;
	char	  **names;
	char	  **values;
	int			n;
	Tuplestorestate *ts;
	ReturnSetInfo *rsinfo;
	PVCall		call;

	require_enabled();
	if (PG_ARGISNULL(0))
		ereport(ERROR, (errcode(ERRCODE_NULL_VALUE_NOT_ALLOWED), errmsg("query cannot be NULL")));
	query = text_to_cstring(PG_GETARG_TEXT_PP(0));
	n = read_parameters(fcinfo, 1, &names, &values);
	ts = materialize(fcinfo);
	rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;

	pv_enter(&call, n, names, values);
	PG_TRY();
	{
		uint64		i;
		int64		size = 0;
		long		limit = pv_json_max_rows >= INT_MAX ? 0 : (long) pv_json_max_rows + 1;

		if (SPI_connect() != SPI_OK_CONNECT)
			elog(ERROR, "SPI_connect failed");
		if (SPI_execute(query, false, limit) < 0)
			elog(ERROR, "SPI_execute failed");
		if (SPI_tuptable != NULL)
		{
			TupleDesc	desc = BlessTupleDesc(CreateTupleDescCopy(SPI_tuptable->tupdesc));

			if (limit > 0 && SPI_processed > (uint64) pv_json_max_rows)
				ereport(ERROR,
						(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
						 errmsg("the query's result has more than %d rows", pv_json_max_rows),
						 errhint("parameterized_views.json_results_max_rows limits execute_parameterized_query's JSON results; its CURSOR form has no limit.")));
			for (i = 0; i < SPI_processed; i++)
			{
				Datum		row = heap_copy_tuple_as_datum(SPI_tuptable->vals[i], desc);
				Datum		json = DirectFunctionCall1(row_to_json, row);
				bool		isnull = false;

				size += VARSIZE_ANY_EXHDR(DatumGetPointer(json));
				if (size > (int64) pv_json_max_size * 1024)
					ereport(ERROR,
							(errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
							 errmsg("the query's result is larger than %d kB", pv_json_max_size),
							 errhint("parameterized_views.json_results_max_size limits execute_parameterized_query's JSON results; its CURSOR form has no limit.")));
				tuplestore_putvalues(ts, rsinfo->setDesc, &json, &isnull);
			}
		}
		SPI_finish();
	}
	PG_CATCH();
	{
		pv_leave(&call, false);
		pv_rethrow();
	}
	PG_END_TRY();
	pv_leave(&call, true);
	return (Datum) 0;
}

/*
 * execute_parameterized_query(query, cursor_name, param_names,
 * param_values): declares cursor_name, NO SCROLL and WITHOUT HOLD, over
 * the query, for FETCH in the same transaction.
 */
PG_FUNCTION_INFO_V1(pv_execute_cursor);
Datum
pv_execute_cursor(PG_FUNCTION_ARGS)
{
	char	   *query;
	char	   *name;
	char	  **names;
	char	  **values;
	int			n;
	PVCall		call;

	require_enabled();
	if (PG_ARGISNULL(0) || PG_ARGISNULL(1))
		ereport(ERROR, (errcode(ERRCODE_NULL_VALUE_NOT_ALLOWED), errmsg("query and cursor_name cannot be NULL")));
	if (!IsTransactionBlock())
		ereport(ERROR,
				(errcode(ERRCODE_NO_ACTIVE_SQL_TRANSACTION),
				 errmsg("execute_parameterized_query with a cursor_name can only be used in transaction blocks")));
	query = text_to_cstring(PG_GETARG_TEXT_PP(0));
	name = text_to_cstring(PG_GETARG_TEXT_PP(1));
	n = read_parameters(fcinfo, 2, &names, &values);

	pv_enter(&call, n, names, values);
	PG_TRY();
	{
		SPIParseOpenOptions opts;

		memset(&opts, 0, sizeof(opts));
		opts.cursorOptions = CURSOR_OPT_NO_SCROLL;
		opts.read_only = false;
		if (SPI_connect() != SPI_OK_CONNECT)
			elog(ERROR, "SPI_connect failed");
		(void) SPI_cursor_parse_open(name, query, &opts);
		SPI_finish();
	}
	PG_CATCH();
	{
		pv_leave(&call, false);
		pv_rethrow();
	}
	PG_END_TRY();
	pv_leave(&call, true);
	PG_RETURN_TEXT_P(cstring_to_text(name));
}

/*
 * view_parameter(name): a named view parameter's value, which only the
 * APIs supply; reached at run time, a view was queried without them.
 */
PG_FUNCTION_INFO_V1(pv_view_parameter);
Datum
pv_view_parameter(PG_FUNCTION_ARGS)
{
	char	   *name = PG_ARGISNULL(0) ? "" : text_to_cstring(PG_GETARG_TEXT_PP(0));

	ereport(ERROR,
			(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
			 errmsg("view parameter $@%s has no value", name),
			 errhint("Query parameterized views with parameterized_views.execute_parameterized_query or EXECUTE ... WITH VIEW PARAMETERS.")));
	PG_RETURN_NULL();
}

/* --- Planning: the parameters' values --- */

typedef struct SubstContext
{
	Oid			func;
} SubstContext;

static Node *
substitute(Node *node, SubstContext *cxt)
{
	if (node == NULL)
		return NULL;
	if (IsA(node, Query))
		return (Node *) query_tree_mutator((Query *) node, substitute, (void *) cxt, 0);
	if (IsA(node, FuncExpr) && ((FuncExpr *) node)->funcid == cxt->func)
	{
		FuncExpr   *f = (FuncExpr *) node;
		Node	   *arg = list_length(f->args) == 1 ? linitial(f->args) : NULL;
		char	   *name;
		int			i;

		if (arg == NULL || !IsA(arg, Const) || ((Const *) arg)->constisnull)
			return expression_tree_mutator(node, substitute, (void *) cxt);
		name = TextDatumGetCString(((Const *) arg)->constvalue);
		for (i = 0; i < pv_nparams; i++)
			if (strcmp(pv_names[i], name) == 0)
			{
				if (pv_values[i] == NULL)
					return (Node *) makeNullConst(TEXTOID, -1, f->inputcollid);
				return (Node *) makeConst(TEXTOID, -1, f->funccollid, -1,
										  CStringGetTextDatum(pv_values[i]), false, false);
			}
		ereport(ERROR,
				(errcode(ERRCODE_UNDEFINED_PARAMETER),
				 errmsg("no value was given for view parameter $@%s", name),
				 errhint("Pass it in param_names and param_values, or in WITH VIEW PARAMETERS.")));
	}
	return expression_tree_mutator(node, substitute, (void *) cxt);
}

static PlannedStmt *
pv_planner(Query *parse, const char *query_string, int cursorOptions, ParamListInfo boundParams)
{
	if (pv_active)
	{
		SubstContext cxt;

		cxt.func = view_parameter_oid();
		if (OidIsValid(cxt.func))
			parse = (Query *) substitute((Node *) parse, &cxt);
	}
	if (prev_planner)
		return prev_planner(parse, query_string, cursorOptions, boundParams);
	return standard_planner(parse, query_string, cursorOptions, boundParams);
}

/* --- What a query may do meanwhile --- */

static bool
background_session_function(Oid func, void *context)
{
	Oid			ext = getExtensionOfObject(ProcedureRelationId, func);
	char	   *name;

	if (!OidIsValid(ext))
		return false;
	name = get_extension_name(ext);
	if (name != NULL && (strcmp(name, "dblink") == 0 || strcmp(name, "pg_cron") == 0 || strcmp(name, "pg_background") == 0))
		ereport(ERROR,
				(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
				 errmsg("function %s of extension %s is not allowed in parameterized views queries", get_func_name(func), name),
				 errdetail("Extensions that start a new background session are disallowed.")));
	return false;
}

static bool
check_functions(Node *node, void *context)
{
	if (node == NULL)
		return false;
	if (IsA(node, Query))
		return query_tree_walker((Query *) node, check_functions, context, 0);
	(void) check_functions_in_node(node, background_session_function, context);
	return expression_tree_walker(node, check_functions, context);
}

static void
refuse(Query *query)
{
	ereport(ERROR,
			(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
			 errmsg("%s is not allowed in parameterized views queries", GetCommandTagName(CreateCommandTag((Node *) query))),
			 errdetail("Only read-only SELECT, SHOW, CALL and DO statements are allowed.")));
}

static void
pv_post_parse(ParseState *pstate, Query *query, JumbleState *jstate)
{
	if (prev_post_parse)
		prev_post_parse(pstate, query, jstate);
	if (!pv_active)
		return;
	switch (query->commandType)
	{
		case CMD_SELECT:
			if (query->hasModifyingCTE || query->rowMarks != NIL)
				refuse(query);
			break;
		case CMD_UTILITY:
			if (IsA(query->utilityStmt, ExecuteStmt))
				ereport(ERROR,
						(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
						 errmsg("parameterized views queries cannot be nested"),
						 errdetail("execute_parameterized_query and EXECUTE ... WITH VIEW PARAMETERS cannot be called while one of them runs.")));
			if (IsA(query->utilityStmt, ExplainStmt) && pv_enable_explain)
				break;
			if (!IsA(query->utilityStmt, VariableShowStmt) && !IsA(query->utilityStmt, CallStmt) && !IsA(query->utilityStmt, DoStmt))
				refuse(query);
			break;
		default:
			refuse(query);
	}
	(void) check_functions((Node *) query, NULL);
}

/* --- PREPARE ... AS RESTRICTED and EXECUTE ... WITH VIEW PARAMETERS --- */

static bool
is_restricted(const char *name)
{
	ListCell   *lc;

	foreach(lc, pv_restricted)
		if (strcmp((char *) lfirst(lc), name) == 0)
			return true;
	return false;
}

static void
forget_restricted(const char *name)
{
	ListCell   *lc;

	foreach(lc, pv_restricted)
		if (name == NULL || strcmp((char *) lfirst(lc), name) == 0)
		{
			pv_restricted = foreach_delete_current(pv_restricted, lc);
			if (name != NULL)
				return;
		}
}

/* Whether the statement's text carries the RESTRICTED marker. */
static bool
marked_restricted(PlannedStmt *pstmt, const char *queryString)
{
	int			start = pstmt->stmt_location > 0 ? pstmt->stmt_location : 0;
	int			len = pstmt->stmt_len > 0 ? pstmt->stmt_len : (int) strlen(queryString + start);
	char	   *text = pnstrdup(queryString + start, len);

	return strstr(text, PV_RESTRICTED_MARKER) != NULL;
}

/* A RESTRICTED statement prepares SELECT and VALUES alone. */
static void
check_restricted(PrepareStmt *stmt)
{
	bool		ok = IsA(stmt->query, SelectStmt);

	if (ok && ((SelectStmt *) stmt->query)->withClause)
	{
		ListCell   *lc;

		foreach(lc, ((SelectStmt *) stmt->query)->withClause->ctes)
		{
			CommonTableExpr *cte = lfirst_node(CommonTableExpr, lc);

			ok = ok && IsA(cte->ctequery, SelectStmt);
		}
	}
	if (ok && ((SelectStmt *) stmt->query)->lockingClause != NIL)
		ok = false;
	if (ok && ((SelectStmt *) stmt->query)->intoClause != NULL)
		ok = false;
	if (!ok)
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("PREPARE ... AS RESTRICTED supports only SELECT and VALUES statements")));
}

/*
 * view_parameters evaluates a with_view_parameters("name" => value, ...)
 * call's values as text.
 */
static int
view_parameters(FuncCall *f, const char *queryString, char ***names, char ***values)
{
	ParseState *pstate = make_parsestate(NULL);
	EState	   *estate = CreateExecutorState();
	int			n = list_length(f->args);
	int			i = 0;
	int			j;
	ListCell   *lc;

	pstate->p_sourcetext = queryString;
	*names = palloc(sizeof(char *) * (n + 1));
	*values = palloc(sizeof(char *) * (n + 1));
	foreach(lc, f->args)
	{
		NamedArgExpr *na = (NamedArgExpr *) lfirst(lc);
		Node	   *e;
		ExprState  *es;
		Datum		d;
		bool		isnull;

		if (!IsA(na, NamedArgExpr))
			ereport(ERROR,
					(errcode(ERRCODE_SYNTAX_ERROR),
					 errmsg("WITH VIEW PARAMETERS takes name = value pairs")));
		for (j = 0; j < i; j++)
			if (strcmp((*names)[j], na->name) == 0)
				ereport(ERROR,
						(errcode(ERRCODE_DUPLICATE_OBJECT),
						 errmsg("view parameter \"%s\" is given more than once", na->name)));
		e = transformExpr(pstate, (Node *) na->arg, EXPR_KIND_EXECUTE_PARAMETER);
		e = coerce_to_target_type(pstate, e, exprType(e), TEXTOID, -1, COERCION_EXPLICIT, COERCE_EXPLICIT_CAST, -1);
		if (e == NULL)
			ereport(ERROR,
					(errcode(ERRCODE_DATATYPE_MISMATCH),
					 errmsg("the value of view parameter \"%s\" cannot be read as text", na->name)));
		assign_expr_collations(pstate, e);
		es = ExecPrepareExpr((Expr *) e, estate);
		d = ExecEvalExprSwitchContext(es, GetPerTupleExprContext(estate), &isnull);
		(*names)[i] = pstrdup(na->name);
		(*values)[i] = isnull ? NULL : TextDatumGetCString(d);
		i++;
	}
	FreeExecutorState(estate);
	free_parsestate(pstate);
	return n;
}

static void
pv_utility(PlannedStmt *pstmt, const char *queryString, bool readOnlyTree,
		   ProcessUtilityContext context, ParamListInfo params,
		   QueryEnvironment *queryEnv, DestReceiver *dest, QueryCompletion *qc)
{
	Node	   *parsetree = pstmt->utilityStmt;
	char	   *prepared = NULL;
	bool		execute_restricted = false;
	char	  **names = NULL;
	char	  **values = NULL;
	int			n = 0;

	if (pv_enabled && (IsA(parsetree, ViewStmt) || IsA(parsetree, ExecuteStmt)))
	{
		if (readOnlyTree)
		{
			pstmt = copyObject(pstmt);
			parsetree = pstmt->utilityStmt;
			readOnlyTree = false;
		}
	}
	if (IsA(parsetree, CreateExtensionStmt) &&
		strcmp(((CreateExtensionStmt *) parsetree)->extname, "parameterized_secure_views") == 0)
	{
		/* Google's extensions page's name for parameterized_views. */
		ListCell   *lc;
		bool		given = false;

		foreach(lc, ((CreateExtensionStmt *) parsetree)->options)
			given = given || strcmp(lfirst_node(DefElem, lc)->defname, "cascade") == 0;
		if (!given)
		{
			if (readOnlyTree)
			{
				pstmt = copyObject(pstmt);
				parsetree = pstmt->utilityStmt;
				readOnlyTree = false;
			}
			((CreateExtensionStmt *) parsetree)->options = lappend(((CreateExtensionStmt *) parsetree)->options,
																	makeDefElem("cascade", (Node *) makeInteger(1), -1));
		}
	}
	if (pv_enabled)
	{
		if (IsA(parsetree, ViewStmt))
			typed_parameters((ViewStmt *) parsetree, queryString);
		else if (IsA(parsetree, PrepareStmt) && marked_restricted(pstmt, queryString))
		{
			check_restricted((PrepareStmt *) parsetree);
			prepared = ((PrepareStmt *) parsetree)->name;
		}
		else if (IsA(parsetree, ExecuteStmt))
		{
			ExecuteStmt *stmt = (ExecuteStmt *) parsetree;
			Node	   *last = stmt->params != NIL ? llast(stmt->params) : NULL;

			if (last != NULL && IsA(last, FuncCall) && raw_parameter_name((FuncCall *) last, "with_view_parameters") != NULL)
			{
				if (pv_active)
					ereport(ERROR,
							(errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
							 errmsg("parameterized views queries cannot be nested")));
				(void) FetchPreparedStatement(stmt->name, true);
				if (!is_restricted(stmt->name))
					ereport(ERROR,
							(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
							 errmsg("prepared statement \"%s\" was not prepared AS RESTRICTED", stmt->name),
							 errhint("Only a statement made by PREPARE ... AS RESTRICTED is executed WITH VIEW PARAMETERS.")));
				n = view_parameters((FuncCall *) last, queryString, &names, &values);
				stmt->params = list_delete_last(stmt->params);
				execute_restricted = true;
			}
			else if (is_restricted(stmt->name))
				execute_restricted = true;
		}
		else if (IsA(parsetree, DeallocateStmt))
			forget_restricted(((DeallocateStmt *) parsetree)->name);
	}

	if (execute_restricted)
	{
		PVCall		call;

		pv_enter(&call, n, names, values);
		PG_TRY();
		{
			if (prev_utility)
				prev_utility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
			else
				standard_ProcessUtility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
		}
		PG_CATCH();
		{
			pv_leave(&call, false);
			pv_rethrow();
		}
		PG_END_TRY();
		pv_leave(&call, true);
		return;
	}

	if (prev_utility)
		prev_utility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);
	else
		standard_ProcessUtility(pstmt, queryString, readOnlyTree, context, params, queryEnv, dest, qc);

	if (prepared != NULL)
	{
		PreparedStatement *ps = FetchPreparedStatement(prepared, false);
		MemoryContext old;

		if (ps != NULL)
		{
			/* Planned at each EXECUTE, with that EXECUTE's values. */
			ps->plansource->cursor_options |= CURSOR_OPT_CUSTOM_PLAN;
			old = MemoryContextSwitchTo(TopMemoryContext);
			pv_restricted = lappend(pv_restricted, pstrdup(prepared));
			MemoryContextSwitchTo(old);
		}
	}
}

void
_PG_init(void)
{
	DefineCustomBoolVariable("parameterized_views.enabled",
							 "Controls whether the parameterized view features are enabled.",
							 NULL, &pv_enabled, false, PGC_POSTMASTER, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("parameterized_views.json_results_max_rows",
							"Sets the maximum number of rows for JSON results from the execute_parameterized_query() function.",
							NULL, &pv_json_max_rows, 1000000, 0, INT_MAX, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("parameterized_views.json_results_max_size",
							"Sets the maximum JSON results size in kilobytes (KB) from the execute_parameterized_query() function.",
							NULL, &pv_json_max_size, 1048576, 0, INT_MAX, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("parameterized_views.max_parallel_workers_per_gather",
							"Sets the maximum number of parallel processes per executor node when a query is run using the parameterized views API.",
							"-1 means no limit.", &pv_max_parallel, -1, -1, 1024, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomIntVariable("parameterized_views.statement_timeout",
							"Sets the maximum allowed duration in milliseconds of statements run using the parameterized views API.",
							"0 means no limit.", &pv_statement_timeout, 0, 0, INT_MAX, PGC_SUSET, GUC_UNIT_MS, NULL, NULL, NULL);
	DefineCustomIntVariable("parameterized_views.temp_file_limit",
							"Limits the total size in kB of all temporary files used by each process when run using the parameterized views API.",
							"-1 means no limit.", &pv_temp_file_limit, -1, -1, INT_MAX, PGC_SUSET, GUC_UNIT_KB, NULL, NULL, NULL);
	DefineCustomIntVariable("parameterized_views.work_mem",
							"Sets the maximum memory in kB to be used for query workspaces when it's run using the parameterized views API.",
							"0 means no limit.", &pv_work_mem, 0, 0, MAX_KILOBYTES, PGC_SUSET, GUC_UNIT_KB, NULL, NULL, NULL);
	DefineCustomBoolVariable("parameterized_views.enable_explain",
							 "Allows EXPLAIN in parameterized views queries.",
							 "Members of alloydbsuperuser may set it for their session.",
							 &pv_enable_explain, false, PGC_USERSET, 0, check_enable_explain, NULL, NULL);
#if PG_VERSION_NUM >= 150000
	MarkGUCPrefixReserved("parameterized_views");
#else
	EmitWarningsOnPlaceholders("parameterized_views");
#endif

	prev_utility = ProcessUtility_hook;
	ProcessUtility_hook = pv_utility;
	prev_post_parse = post_parse_analyze_hook;
	post_parse_analyze_hook = pv_post_parse;
	prev_planner = planner_hook;
	planner_hook = pv_planner;
}
