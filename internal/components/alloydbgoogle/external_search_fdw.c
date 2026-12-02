/*
 * external_search_fdw: CloudBurrow's emulation of AlloyDB's read-only
 * foreign data wrapper over Elasticsearch, OpenSearch and Solr (#2317).
 *
 * Google publishes no source of external_search_fdw. This gives its
 * documented SQL surface (elastic-search, opensearch, solr-search,
 * reference/extensions: 1.0, PostgreSQL 17 and later; read 2026-12-01):
 * CREATE SERVER ... FOREIGN DATA WRAPPER external_search_fdw OPTIONS
 * (server, search_provider, auth_mode, auth_method, secret_path,
 * max_deadline_ms, pagination_num_results, pagination_context_timeout_ms),
 * a user mapping with no options, and foreign tables with OPTIONS
 * (remote_table_name, unique_key_sort_suffix) whose columns are a
 * metadata column of type external_search_fdw_schema.OpaqueMetadata and
 * the index's fields (OPTIONS (remote_field_name) for another name).
 *
 * The search is metadata <@> 'QUERY' (Lucene syntax, or Query DSL as
 * JSON) wherever the query uses it: the scan asks the backend for the
 * documents that match it, and the operator answers each row's relevance
 * score. As Google's pushdown tables list, the scan sends the needed
 * fields, the WHERE filters comparing one field with a constant (constant
 * expressions included; not functions, multi-field expressions or LIKE),
 * ORDER BY metadata <@> 'QUERY' DESC, and LIMIT when nothing else is
 * evaluated here; with a raw Query DSL no filter is sent. Every filter is
 * also checked here. A scan is sent to CloudBurrow's gateway
 * (cloudburrow.ml_gateway), which reads the secret from the instance's
 * Secret Manager, calls the backend's REST API (only on this machine or a
 * private network) and answers the rows in COPY's text format
 * (internal/service/alloydb/externalsearch.go). libcurl is under the curl
 * licence, permissive.
 */
#include "postgres.h"

#include <curl/curl.h>

#include "access/reloptions.h"
#include "access/table.h"
#include "catalog/namespace.h"
#include "catalog/pg_foreign_server.h"
#include "catalog/pg_foreign_table.h"
#include "catalog/pg_attribute.h"
#include "catalog/pg_type.h"
#include "commands/defrem.h"
#include "commands/explain.h"
#if PG_VERSION_NUM >= 180000
#include "commands/explain_format.h"
#include "commands/explain_state.h"
#endif
#include "executor/executor.h"
#include "foreign/fdwapi.h"
#include "foreign/foreign.h"
#include "funcapi.h"
#include "lib/stringinfo.h"
#include "miscadmin.h"
#include "nodes/makefuncs.h"
#include "nodes/nodeFuncs.h"
#include "optimizer/optimizer.h"
#include "optimizer/pathnode.h"
#include "optimizer/paths.h"
#include "optimizer/planmain.h"
#include "optimizer/restrictinfo.h"
#include "utils/builtins.h"
#include "utils/guc.h"
#include "utils/json.h"
#include "utils/jsonb.h"
#include "utils/lsyscache.h"
#include "utils/rel.h"
#include "utils/syscache.h"

PG_MODULE_MAGIC;

void		_PG_init(void);

static bool curl_ready = false;

#define MAX_RESPONSE (1024 * 1024 * 1024)

/* The options each object takes. */
typedef struct FdwOption
{
	const char *name;
	Oid			context;
} FdwOption;

static const FdwOption valid_options[] = {
	{"server", ForeignServerRelationId},
	{"search_provider", ForeignServerRelationId},
	{"auth_mode", ForeignServerRelationId},
	{"auth_method", ForeignServerRelationId},
	{"secret_path", ForeignServerRelationId},
	{"max_deadline_ms", ForeignServerRelationId},
	{"pagination_num_results", ForeignServerRelationId},
	{"pagination_context_timeout_ms", ForeignServerRelationId},
	{"remote_table_name", ForeignTableRelationId},
	{"unique_key_sort_suffix", ForeignTableRelationId},
	{"remote_field_name", AttributeRelationId},
	{NULL, InvalidOid}
};

static void
check_positive(DefElem *def)
{
	char	   *s = defGetString(def);
	char	   *end;
	long		v;

	errno = 0;
	v = strtol(s, &end, 10);
	if (errno != 0 || *s == '\0' || *end != '\0' || v <= 0 || v > PG_INT32_MAX)
		ereport(ERROR,
				(errcode(ERRCODE_FDW_INVALID_OPTION_NAME),
				 errmsg("invalid value for option \"%s\": \"%s\"", def->defname, s),
				 errhint("The value must be a positive integer.")));
}

static void
check_one_of(DefElem *def, const char *const *values)
{
	char	   *s = defGetString(def);
	StringInfoData buf;
	int			i;

	initStringInfo(&buf);
	for (i = 0; values[i]; i++)
	{
		if (pg_strcasecmp(s, values[i]) == 0)
			return;
		appendStringInfo(&buf, "%s'%s'", i > 0 ? ", " : "", values[i]);
	}
	ereport(ERROR,
			(errcode(ERRCODE_FDW_INVALID_OPTION_NAME),
			 errmsg("invalid value for option \"%s\": \"%s\"", def->defname, s),
			 errhint("Valid values are: %s", buf.data)));
}

static const char *const providers[] = {"elastic", "opensearch", "solr", NULL};
static const char *const auth_modes[] = {"secret_manager", NULL};
static const char *const auth_methods[] = {"ApiKey", "Basic", NULL};

PG_FUNCTION_INFO_V1(external_search_fdw_validator);
Datum
external_search_fdw_validator(PG_FUNCTION_ARGS)
{
	List	   *options = untransformRelOptions(PG_GETARG_DATUM(0));
	Oid			catalog = PG_GETARG_OID(1);
	ListCell   *lc;

	foreach(lc, options)
	{
		DefElem    *def = (DefElem *) lfirst(lc);
		const FdwOption *o;
		bool		ok = false;

		for (o = valid_options; o->name; o++)
			if (o->context == catalog && strcmp(o->name, def->defname) == 0)
				ok = true;
		if (!ok)
		{
			StringInfoData buf;

			initStringInfo(&buf);
			for (o = valid_options; o->name; o++)
				if (o->context == catalog)
					appendStringInfo(&buf, "%s%s", buf.len > 0 ? ", " : "", o->name);
			ereport(ERROR,
					(errcode(ERRCODE_FDW_INVALID_OPTION_NAME),
					 errmsg("invalid option \"%s\"", def->defname),
					 buf.len > 0 ? errhint("Valid options in this context are: %s", buf.data)
					 : errhint("There are no valid options in this context.")));
		}
		if (strcmp(def->defname, "search_provider") == 0)
			check_one_of(def, providers);
		else if (strcmp(def->defname, "auth_mode") == 0)
			check_one_of(def, auth_modes);
		else if (strcmp(def->defname, "auth_method") == 0)
			check_one_of(def, auth_methods);
		else if (strcmp(def->defname, "max_deadline_ms") == 0 ||
				 strcmp(def->defname, "pagination_num_results") == 0 ||
				 strcmp(def->defname, "pagination_context_timeout_ms") == 0)
			check_positive(def);
		else if (strcmp(def->defname, "server") == 0)
		{
			char	   *s = defGetString(def);

			if (pg_strncasecmp(s, "http://", 7) != 0 && pg_strncasecmp(s, "https://", 8) != 0)
				ereport(ERROR,
						(errcode(ERRCODE_FDW_INVALID_OPTION_NAME),
						 errmsg("invalid value for option \"server\": \"%s\"", s),
						 errhint("The server is the backend's URL, such as https://node1.elastic.test.com:9200.")));
		}
	}
	PG_RETURN_VOID();
}

/* metadata <@> 'QUERY': the row's score for that search, NULL for another. */
PG_FUNCTION_INFO_V1(external_search_score);
Datum
external_search_score(PG_FUNCTION_ARGS)
{
	Jsonb	   *meta = PG_GETARG_JSONB_P(0);
	text	   *query = PG_GETARG_TEXT_PP(1);
	JsonbValue	qv,
				sv;

	if (!JB_ROOT_IS_OBJECT(meta) ||
		getKeyJsonValueFromContainer(&meta->root, "query", 5, &qv) == NULL || qv.type != jbvString ||
		qv.val.string.len != VARSIZE_ANY_EXHDR(query) ||
		memcmp(qv.val.string.val, VARDATA_ANY(query), qv.val.string.len) != 0)
		PG_RETURN_NULL();
	if (getKeyJsonValueFromContainer(&meta->root, "score", 5, &sv) == NULL || sv.type != jbvNumeric)
		PG_RETURN_NULL();
	PG_RETURN_DATUM(DirectFunctionCall1(numeric_float8, NumericGetDatum(sv.val.numeric)));
}

/* What a scan reads. */
typedef struct TableInfo
{
	char	   *provider;
	char	   *server;
	char	   *auth_mode;
	char	   *auth_method;
	char	   *secret_path;
	int			deadline;
	int			page;
	int			context;
	char	   *index;
	char	   *unique_key;
} TableInfo;

static char *
option(List *opts, const char *name)
{
	ListCell   *lc;

	foreach(lc, opts)
	{
		DefElem    *d = (DefElem *) lfirst(lc);

		if (strcmp(d->defname, name) == 0)
			return defGetString(d);
	}
	return NULL;
}

static int
int_option(List *opts, const char *name, int def)
{
	char	   *s = option(opts, name);

	return s ? atoi(s) : def;
}

static TableInfo
table_info(Oid relid)
{
	ForeignTable *ft = GetForeignTable(relid);
	ForeignServer *srv = GetForeignServer(ft->serverid);
	TableInfo	t;

	t.provider = option(srv->options, "search_provider");
	t.server = option(srv->options, "server");
	t.auth_mode = option(srv->options, "auth_mode");
	t.auth_method = option(srv->options, "auth_method");
	t.secret_path = option(srv->options, "secret_path");
	/* Google's defaults: 10000 ms, 32 results a batch, 30000 ms. */
	t.deadline = int_option(srv->options, "max_deadline_ms", 10000);
	t.page = int_option(srv->options, "pagination_num_results", 32);
	t.context = int_option(srv->options, "pagination_context_timeout_ms", 30000);
	t.index = option(ft->options, "remote_table_name");
	t.unique_key = option(ft->options, "unique_key_sort_suffix");
	if (t.server == NULL || t.provider == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_FDW_OPTION_NAME_NOT_FOUND),
				 errmsg("server \"%s\" needs the options server and search_provider", srv->servername)));
	if (t.index == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_FDW_OPTION_NAME_NOT_FOUND),
				 errmsg("foreign table \"%s\" needs the option remote_table_name", get_rel_name(relid))));
	if (t.auth_method != NULL && (t.secret_path == NULL))
		ereport(ERROR,
				(errcode(ERRCODE_FDW_OPTION_NAME_NOT_FOUND),
				 errmsg("server \"%s\" sets auth_method but not secret_path", srv->servername)));
	if (t.auth_method != NULL && pg_strcasecmp(t.auth_method, "ApiKey") == 0 && pg_strcasecmp(t.provider, "elastic") != 0)
		ereport(ERROR,
				(errcode(ERRCODE_FDW_INVALID_OPTION_NAME),
				 errmsg("auth_method ApiKey is for search_provider elastic; %s takes Basic", t.provider)));
	if (t.unique_key == NULL)
		t.unique_key = "id";
	return t;
}

/* Whether typ is the metadata column's type. */
static bool
is_metadata_type(Oid typ)
{
	HeapTuple	tp = SearchSysCache1(TYPEOID, ObjectIdGetDatum(typ));
	bool		ok = false;

	if (HeapTupleIsValid(tp))
	{
		Form_pg_type t = (Form_pg_type) GETSTRUCT(tp);
		char	   *ns = get_namespace_name(t->typnamespace);

		ok = strcmp(NameStr(t->typname), "opaquemetadata") == 0 && ns != NULL &&
			strcmp(ns, "external_search_fdw_schema") == 0;
		ReleaseSysCache(tp);
	}
	return ok;
}

/* Whether e is metadata <@> QUERY on relid's metadata column. */
static bool
is_search_op(Node *e, Index relid)
{
	OpExpr	   *op;
	Node	   *l;
	char	   *fn;

	if (e == NULL || !IsA(e, OpExpr))
		return false;
	op = (OpExpr *) e;
	if (list_length(op->args) != 2)
		return false;
	fn = get_func_name(op->opfuncid);
	if (fn == NULL || strcmp(fn, "search_score") != 0)
		return false;
	l = linitial(op->args);
	while (IsA(l, RelabelType) || IsA(l, CoerceToDomain))
		l = IsA(l, RelabelType) ? (Node *) ((RelabelType *) l)->arg : (Node *) ((CoerceToDomain *) l)->arg;
	return IsA(l, Var) && ((Var *) l)->varno == relid && ((Var *) l)->varlevelsup == 0;
}

typedef struct FindSearch
{
	Index		relid;
	Expr	   *query;
} FindSearch;

static bool
find_search_walker(Node *node, FindSearch *f)
{
	if (node == NULL)
		return false;
	if (is_search_op(node, f->relid))
	{
		f->query = (Expr *) lsecond(((OpExpr *) node)->args);
		return true;
	}
	return expression_tree_walker(node, find_search_walker, (void *) f);
}

/* The search's query expression: the right side of the first <@>. */
static Expr *
find_search(PlannerInfo *root, RelOptInfo *baserel)
{
	FindSearch	f = {baserel->relid, NULL};
	ListCell   *lc;

	if (find_search_walker((Node *) root->parse->targetList, &f))
		return f.query;
	foreach(lc, baserel->baserestrictinfo)
		if (find_search_walker((Node *) lfirst_node(RestrictInfo, lc)->clause, &f))
			return f.query;
	if (root->parse->jointree && find_search_walker(root->parse->jointree->quals, &f))
		return f.query;
	return NULL;
}

/* Whether q, a constant search, is Query DSL (a JSON object). */
static bool
is_dsl(const char *q)
{
	while (*q == ' ' || *q == '\t' || *q == '\n' || *q == '\r')
		q++;
	return *q == '{';
}

static const char *
const_search(Expr *q)
{
	Const	   *c;

	if (q == NULL || !IsA(q, Const))
		return NULL;
	c = (Const *) q;
	if (c->constisnull || (c->consttype != TEXTOID && c->consttype != UNKNOWNOID && c->consttype != VARCHAROID))
		return NULL;
	return TextDatumGetCString(c->constvalue);
}

/* Whether a column of type typ compares in the backend as here. */
static bool
pushable_type(Oid typ)
{
	switch (typ)
	{
		case INT2OID:
		case INT4OID:
		case INT8OID:
		case FLOAT4OID:
		case FLOAT8OID:
		case NUMERICOID:
		case TEXTOID:
		case VARCHAROID:
		case BOOLOID:
		case TIMESTAMPTZOID:
		case TIMESTAMPOID:
		case DATEOID:
			return true;
	}
	return false;
}

static char *
remote_name(Relation rel, AttrNumber att)
{
	List	   *opts = GetForeignColumnOptions(RelationGetRelid(rel), att);
	char	   *n = option(opts, "remote_field_name");

	return n ? n : NameStr(TupleDescAttr(RelationGetDescr(rel), att - 1)->attname);
}

static Var *
column(Expr *e, Index relid)
{
	if (IsA(e, RelabelType))
		e = ((RelabelType *) e)->arg;
	if (!IsA(e, Var))
		return NULL;
	if (((Var *) e)->varno != relid || ((Var *) e)->varlevelsup != 0 || ((Var *) e)->varattno <= 0)
		return NULL;
	return (Var *) e;
}

static const char *
commute(const char *op)
{
	if (strcmp(op, "<") == 0)
		return ">";
	if (strcmp(op, ">") == 0)
		return "<";
	if (strcmp(op, "<=") == 0)
		return ">=";
	if (strcmp(op, ">=") == 0)
		return "<=";
	return op;
}

/*
 * deparse_filter appends clause e as the gateway's filter JSON ({"field",
 * "op", "value", "type"} objects, an AND of them) to buf, or answers false
 * when the backend cannot evaluate it.
 */
static bool
deparse_filter(StringInfo buf, Expr *e, Index relid, Relation rel, bool *first)
{
	if (IsA(e, BoolExpr) && ((BoolExpr *) e)->boolop == AND_EXPR)
	{
		int			save = buf->len;
		bool		f = *first;
		ListCell   *lc;

		foreach(lc, ((BoolExpr *) e)->args)
			if (!deparse_filter(buf, lfirst(lc), relid, rel, first))
			{
				buf->len = save;
				buf->data[save] = '\0';
				*first = f;
				return false;
			}
		return true;
	}
	if (IsA(e, OpExpr))
	{
		OpExpr	   *op = (OpExpr *) e;
		char	   *name = get_opname(op->opno);
		Var		   *v;
		Const	   *c;
		const char *o;
		Oid			out;
		bool		isvarlena;

		if (name == NULL || list_length(op->args) != 2)
			return false;
		if (strcmp(name, "=") != 0 && strcmp(name, "<") != 0 && strcmp(name, ">") != 0 &&
			strcmp(name, "<=") != 0 && strcmp(name, ">=") != 0 && strcmp(name, "<>") != 0)
			return false;
		if ((v = column(linitial(op->args), relid)) != NULL && IsA(lsecond(op->args), Const))
		{
			c = (Const *) lsecond(op->args);
			o = name;
		}
		else if ((v = column(lsecond(op->args), relid)) != NULL && IsA(linitial(op->args), Const))
		{
			c = (Const *) linitial(op->args);
			o = commute(name);
		}
		else
			return false;
		if (c->constisnull || !pushable_type(v->vartype) || !pushable_type(c->consttype))
			return false;
		getTypeOutputInfo(c->consttype, &out, &isvarlena);
		appendStringInfoString(buf, *first ? "" : ", ");
		*first = false;
		appendStringInfoString(buf, "{\"field\": ");
		escape_json(buf, remote_name(rel, v->varattno));
		appendStringInfoString(buf, ", \"op\": ");
		escape_json(buf, o);
		appendStringInfoString(buf, ", \"value\": ");
		escape_json(buf, OidOutputFunctionCall(out, c->constvalue));
		appendStringInfoString(buf, ", \"type\": ");
		escape_json(buf, format_type_be(v->vartype));
		appendStringInfoChar(buf, '}');
		return true;
	}
	return false;
}

/* Whether pathkeys are ORDER BY metadata <@> search DESC alone. */
static bool
score_desc(List *pathkeys, RelOptInfo *baserel, Expr *search)
{
	PathKey    *pk;
	ListCell   *lc;

	if (list_length(pathkeys) != 1 || search == NULL)
		return false;
	pk = linitial(pathkeys);
#if PG_VERSION_NUM >= 180000
	if (pk->pk_cmptype != COMPARE_GT)
		return false;
#else
	if (pk->pk_strategy != BTGreaterStrategyNumber)
		return false;
#endif
	if (pk->pk_eclass->ec_has_volatile)
		return false;
	foreach(lc, pk->pk_eclass->ec_members)
	{
		EquivalenceMember *em = lfirst(lc);

		if (is_search_op((Node *) em->em_expr, baserel->relid) &&
			equal(lsecond(((OpExpr *) em->em_expr)->args), search))
			return true;
	}
	return false;
}

/* What planning decided, kept between the planner's callbacks. */
typedef struct PlanInfo
{
	Expr	   *search;
	bool		dsl;
	List	   *pushed;			/* RestrictInfos sent */
	bool		all_pushed;
	char	   *filters;		/* JSON array */
} PlanInfo;

static void
es_rel_size(PlannerInfo *root, RelOptInfo *baserel, Oid foreigntableid)
{
	PlanInfo   *p = palloc0(sizeof(PlanInfo));
	Relation	rel = table_open(foreigntableid, NoLock);
	StringInfoData f;
	const char *q;
	bool		first = true;
	ListCell   *lc;

	p->search = find_search(root, baserel);
	q = const_search(p->search);
	p->dsl = q != NULL && is_dsl(q);
	p->all_pushed = true;
	initStringInfo(&f);
	appendStringInfoChar(&f, '[');
	foreach(lc, baserel->baserestrictinfo)
	{
		RestrictInfo *ri = lfirst_node(RestrictInfo, lc);

		/* A raw Query DSL is sent as it is: no filter joins it. */
		if (!p->dsl && deparse_filter(&f, ri->clause, baserel->relid, rel, &first))
			p->pushed = lappend(p->pushed, ri);
		else
			p->all_pushed = false;
	}
	appendStringInfoChar(&f, ']');
	p->filters = f.data;
	table_close(rel, NoLock);
	baserel->fdw_private = p;
	baserel->rows = p->search ? 100 : 1000;
}

static void
es_paths(PlannerInfo *root, RelOptInfo *baserel, Oid foreigntableid)
{
	PlanInfo   *p = (PlanInfo *) baserel->fdw_private;
	Cost		startup = 100;
	Cost		total = startup + baserel->rows * 0.01;
	List	   *sorted = NIL;

	if (score_desc(root->query_pathkeys, baserel, p->search))
		sorted = root->query_pathkeys;

#if PG_VERSION_NUM >= 180000
	add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, 0, startup, total,
													   NIL, NULL, NULL, NIL, NIL));
	if (sorted)
		add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, 0, startup, total,
														   sorted, NULL, NULL, NIL, NIL));
#elif PG_VERSION_NUM >= 170000
	add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, startup, total,
													   NIL, NULL, NULL, NIL, NIL));
	if (sorted)
		add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, startup, total,
														   sorted, NULL, NULL, NIL, NIL));
#else
	add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, startup, total,
													   NIL, NULL, NULL, NIL));
	if (sorted)
		add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, startup, total,
														   sorted, NULL, NULL, NIL));
#endif
}

/*
 * pushed_limit is the query's LIMIT (plus OFFSET) when the scan's rows,
 * in the order sent, are the query's: one relation, nothing evaluated
 * here, no grouping, and the order sent or none asked for; else -1.
 */
static int64
pushed_limit(PlannerInfo *root, RelOptInfo *baserel, PlanInfo *p, bool sorted)
{
	Query	   *parse = root->parse;
	int64		n,
				off = 0;

	if (!p->all_pushed || parse->limitCount == NULL || !IsA(parse->limitCount, Const))
		return -1;
	if (bms_membership(root->all_baserels) != BMS_SINGLETON || parse->hasAggs || parse->groupClause ||
		parse->groupingSets || parse->distinctClause || parse->hasWindowFuncs || parse->setOperations ||
		parse->hasTargetSRFs || parse->havingQual || parse->rowMarks)
		return -1;
	if (parse->sortClause != NIL && !sorted)
		return -1;
#if PG_VERSION_NUM >= 130000
	if (parse->limitOption != LIMIT_OPTION_COUNT)
		return -1;
#endif
	if (((Const *) parse->limitCount)->constisnull)
		return -1;
	n = DatumGetInt64(((Const *) parse->limitCount)->constvalue);
	if (parse->limitOffset != NULL)
	{
		if (!IsA(parse->limitOffset, Const))
			return -1;
		if (!((Const *) parse->limitOffset)->constisnull)
			off = DatumGetInt64(((Const *) parse->limitOffset)->constvalue);
	}
	if (n < 0 || off < 0)
		return -1;
	return n + off;
}

/* The provider's API a scan of limit rows (-1, all) uses: CloudBurrow's labels. */
static const char *
api_label(const TableInfo *t, int64 limit)
{
	bool		one = limit >= 0 && limit <= t->page;

	if (pg_strcasecmp(t->provider, "solr") == 0)
		return one ? "Solr JSON Request API (one page)" : "Solr JSON Request API (cursorMark pages)";
	return one ? "Search API (_search)" : "Scroll API (_search?scroll)";
}

static ForeignScan *
es_plan(PlannerInfo *root, RelOptInfo *baserel, Oid foreigntableid, ForeignPath *best_path,
		List *tlist, List *scan_clauses, Plan *outer_plan)
{
	PlanInfo   *p = (PlanInfo *) baserel->fdw_private;
	Relation	rel = table_open(foreigntableid, NoLock);
	TupleDesc	desc = RelationGetDescr(rel);
	TableInfo	t = table_info(foreigntableid);
	Bitmapset  *attrs = NULL;
	StringInfoData req,
				fields;
	List	   *retrieved = NIL;
	bool		sorted = best_path->path.pathkeys != NIL;
	int64		limit;
	ListCell   *lc;
	int			i,
				meta = 0;
	bool		first = true;

	pull_varattnos((Node *) baserel->reltarget->exprs, baserel->relid, &attrs);
	foreach(lc, baserel->baserestrictinfo)
		pull_varattnos((Node *) lfirst_node(RestrictInfo, lc)->clause, baserel->relid, &attrs);
	limit = pushed_limit(root, baserel, p, sorted);

	initStringInfo(&req);
	appendStringInfoString(&req, "{\"provider\": ");
	escape_json(&req, t.provider);
	appendStringInfoString(&req, ", \"server\": ");
	escape_json(&req, t.server);
	if (t.auth_mode)
	{
		appendStringInfoString(&req, ", \"auth_mode\": ");
		escape_json(&req, t.auth_mode);
	}
	if (t.auth_method)
	{
		appendStringInfoString(&req, ", \"auth_method\": ");
		escape_json(&req, t.auth_method);
		appendStringInfoString(&req, ", \"secret_path\": ");
		escape_json(&req, t.secret_path);
	}
	appendStringInfo(&req, ", \"deadline_ms\": %d, \"page_size\": %d, \"context_ms\": %d, \"index\": ",
					 t.deadline, t.page, t.context);
	escape_json(&req, t.index);
	appendStringInfoString(&req, ", \"unique_key_sort\": ");
	escape_json(&req, t.unique_key);
	initStringInfo(&fields);
	appendStringInfoChar(&fields, '[');
	for (i = 1; i <= desc->natts; i++)
	{
		Form_pg_attribute a = TupleDescAttr(desc, i - 1);
		bool		whole = bms_is_member(0 - FirstLowInvalidHeapAttributeNumber, attrs);

		if (a->attisdropped)
			continue;
		if (is_metadata_type(a->atttypid))
		{
			meta = i;
			continue;
		}
		if (!whole && !bms_is_member(i - FirstLowInvalidHeapAttributeNumber, attrs))
			continue;
		appendStringInfoString(&fields, first ? "" : ", ");
		first = false;
		appendStringInfoString(&fields, "{\"name\": ");
		escape_json(&fields, remote_name(rel, i));
		appendStringInfoString(&fields, ", \"type\": ");
		escape_json(&fields, format_type_be(a->atttypid));
		appendStringInfoChar(&fields, '}');
		retrieved = lappend_int(retrieved, i);
	}
	appendStringInfoChar(&fields, ']');
	appendStringInfo(&req, ", \"fields\": %s, \"filters\": %s, \"sort_score_desc\": %s, \"limit\": " INT64_FORMAT,
					 fields.data, p->filters, sorted ? "true" : "false", limit);
	table_close(rel, NoLock);

	/*
	 * fdw_private: the request without its query, the columns read, the
	 * metadata column, the API's label, and for EXPLAIN the provider, the
	 * index, the fields, the filters and the sort; fdw_exprs: the search.
	 */
	return make_foreignscan(tlist, extract_actual_clauses(scan_clauses, false), baserel->relid,
							p->search ? list_make1(p->search) : NIL,
							list_make5(makeString(req.data), retrieved, makeInteger(meta),
									   makeString(pstrdup(api_label(&t, limit))),
									   list_make5(makeString(t.provider), makeString(t.index), makeString(fields.data),
												  makeString(p->filters), makeInteger(sorted ? 1 : 0))),
							NIL, NIL, outer_plan);
}

typedef struct EsScanState
{
	char	   *request;
	List	   *retrieved;
	int			meta;
	ExprState  *search;
	StringInfoData rows;
	int			pos;
	bool		fetched;
	FmgrInfo   *in;
	Oid		   *ioparam;
	int32	   *typmod;
	FmgrInfo	meta_in;
	Oid			meta_ioparam;
} EsScanState;

static size_t
collect(char *ptr, size_t size, size_t nmemb, void *userdata)
{
	StringInfo	buf = (StringInfo) userdata;
	size_t		n = size * nmemb;

	if ((size_t) buf->len + n > MAX_RESPONSE)
		return 0;
	appendBinaryStringInfo(buf, ptr, (int) n);
	return n;
}

static int
progress(void *clientp, curl_off_t dltotal, curl_off_t dlnow, curl_off_t ultotal, curl_off_t ulnow)
{
	return (QueryCancelPending || ProcDiePending) ? 1 : 0;
}

/* fetch runs the scan's search through the gateway into s->rows. */
static void
fetch(EsScanState *s, ForeignScanState *node)
{
	const char *gateway = GetConfigOption("cloudburrow.ml_gateway", true, false);
	StringInfoData body,
				url;
	CURL	   *h;
	CURLcode	rc;
	struct curl_slist *hdrs = NULL;
	long		status = 0;
	char		errbuf[CURL_ERROR_SIZE];

	if (gateway == NULL || gateway[0] == '\0')
		ereport(ERROR, (errcode(ERRCODE_FDW_UNABLE_TO_ESTABLISH_CONNECTION),
						errmsg("the search backend is not reachable from this instance")));
	initStringInfo(&body);
	appendStringInfoString(&body, s->request);
	appendStringInfoString(&body, ", \"query\": ");
	if (s->search)
	{
		ExprContext *econtext = node->ss.ps.ps_ExprContext;
		bool		isnull;
		Datum		v = ExecEvalExprSwitchContext(s->search, econtext, &isnull);

		if (isnull)
			appendStringInfoString(&body, "null");
		else
			escape_json(&body, TextDatumGetCString(v));
	}
	else
		appendStringInfoString(&body, "null");
	appendStringInfoChar(&body, '}');
	initStringInfo(&url);
	appendStringInfo(&url, "%s/external_search", gateway);

	if (!curl_ready)
	{
		if (curl_global_init(CURL_GLOBAL_ALL) != 0)
			ereport(ERROR, (errmsg("libcurl could not be initialized")));
		curl_ready = true;
	}
	h = curl_easy_init();
	if (h == NULL)
		ereport(ERROR, (errmsg("libcurl could not make a handle")));
	hdrs = curl_slist_append(hdrs, "Content-Type: application/json");
	hdrs = curl_slist_append(hdrs, "Expect:");
	initStringInfo(&s->rows);
	errbuf[0] = '\0';
	curl_easy_setopt(h, CURLOPT_URL, url.data);
	curl_easy_setopt(h, CURLOPT_POST, 1L);
	curl_easy_setopt(h, CURLOPT_POSTFIELDS, body.data);
	curl_easy_setopt(h, CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t) body.len);
	curl_easy_setopt(h, CURLOPT_HTTPHEADER, hdrs);
	curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, collect);
	curl_easy_setopt(h, CURLOPT_WRITEDATA, &s->rows);
	curl_easy_setopt(h, CURLOPT_NOPROGRESS, 0L);
	curl_easy_setopt(h, CURLOPT_XFERINFOFUNCTION, progress);
	curl_easy_setopt(h, CURLOPT_ERRORBUFFER, errbuf);
	curl_easy_setopt(h, CURLOPT_NOSIGNAL, 1L);
	curl_easy_setopt(h, CURLOPT_FOLLOWLOCATION, 0L);
	curl_easy_setopt(h, CURLOPT_PROTOCOLS_STR, "http,https");
	curl_easy_setopt(h, CURLOPT_CONNECTTIMEOUT_MS, 10000L);
	rc = curl_easy_perform(h);
	if (rc == CURLE_OK)
		curl_easy_getinfo(h, CURLINFO_RESPONSE_CODE, &status);
	curl_slist_free_all(hdrs);
	curl_easy_cleanup(h);
	CHECK_FOR_INTERRUPTS();
	if (rc != CURLE_OK)
		ereport(ERROR,
				(errcode(ERRCODE_FDW_UNABLE_TO_ESTABLISH_CONNECTION),
				 errmsg("the search backend could not be reached: %s", errbuf[0] ? errbuf : curl_easy_strerror(rc))));
	if (status != 200)
	{
		while (s->rows.len > 0 && (s->rows.data[s->rows.len - 1] == '\n' || s->rows.data[s->rows.len - 1] == '\r'))
			s->rows.data[--s->rows.len] = '\0';
		ereport(ERROR,
				(errcode(status == 504 ? ERRCODE_FDW_UNABLE_TO_ESTABLISH_CONNECTION : ERRCODE_FDW_ERROR),
				 errmsg("%s", s->rows.data)));
	}
	s->pos = 0;
	s->fetched = true;
}

static void
es_begin(ForeignScanState *node, int eflags)
{
	ForeignScan *fs = (ForeignScan *) node->ss.ps.plan;
	EsScanState *s = palloc0(sizeof(EsScanState));
	TupleDesc	desc = RelationGetDescr(node->ss.ss_currentRelation);
	Oid			fn;
	int			i;

	node->fdw_state = s;
	s->request = strVal(linitial(fs->fdw_private));
	s->retrieved = (List *) lsecond(fs->fdw_private);
	s->meta = intVal(lthird(fs->fdw_private));
	if (fs->fdw_exprs != NIL)
		s->search = ExecInitExpr((Expr *) linitial(fs->fdw_exprs), (PlanState *) node);
	if (eflags & EXEC_FLAG_EXPLAIN_ONLY)
		return;
	/* PostgreSQL's foreign data wrappers need the user mapping. */
	GetUserMapping(GetUserId(), GetForeignTable(RelationGetRelid(node->ss.ss_currentRelation))->serverid);
	s->in = palloc0(sizeof(FmgrInfo) * desc->natts);
	s->ioparam = palloc0(sizeof(Oid) * desc->natts);
	s->typmod = palloc0(sizeof(int32) * desc->natts);
	for (i = 0; i < desc->natts; i++)
	{
		Form_pg_attribute a = TupleDescAttr(desc, i);

		if (a->attisdropped)
			continue;
		getTypeInputInfo(a->atttypid, &fn, &s->ioparam[i]);
		fmgr_info(fn, &s->in[i]);
		s->typmod[i] = a->atttypmod;
	}
}

/*
 * unescape decodes one COPY text field at p in place (*out, NULL for \N)
 * and answers the character that ended it ('\t', '\n' or '\0') and, in
 * *next, where the next field starts.
 */
static char
unescape(char *p, char **out, char **next)
{
	char	   *w = p;
	char		end;

	if (p[0] == '\\' && p[1] == 'N' && (p[2] == '\t' || p[2] == '\n' || p[2] == '\0'))
	{
		*out = NULL;
		end = p[2];
		*next = end ? p + 3 : p + 2;
		return end;
	}
	*out = p;
	while (*p && *p != '\t' && *p != '\n')
	{
		if (*p == '\\' && p[1])
		{
			p++;
			switch (*p)
			{
				case 't':
					*w++ = '\t';
					break;
				case 'n':
					*w++ = '\n';
					break;
				case 'r':
					*w++ = '\r';
					break;
				default:
					*w++ = *p;
			}
			p++;
			continue;
		}
		*w++ = *p++;
	}
	end = *p;
	*w = '\0';
	*next = end ? p + 1 : p;
	return end;
}

/* Each line: the metadata, then the columns read, in order. */
static TupleTableSlot *
es_iterate(ForeignScanState *node)
{
	EsScanState *s = (EsScanState *) node->fdw_state;
	TupleTableSlot *slot = node->ss.ss_ScanTupleSlot;
	TupleDesc	desc = slot->tts_tupleDescriptor;
	char	   *p;
	char	   *val;
	ListCell   *lc;
	char		end;

	if (!s->fetched)
		fetch(s, node);
	ExecClearTuple(slot);
	if (s->pos >= s->rows.len)
		return slot;
	memset(slot->tts_isnull, true, sizeof(bool) * desc->natts);
	p = s->rows.data + s->pos;
	end = unescape(p, &val, &p);
	if (s->meta > 0 && val != NULL)
	{
		int			att = s->meta - 1;

		slot->tts_values[att] = InputFunctionCall(&s->in[att], val, s->ioparam[att], s->typmod[att]);
		slot->tts_isnull[att] = false;
	}
	if (end == '\t')
		foreach(lc, s->retrieved)
		{
			int			att = lfirst_int(lc) - 1;

			end = unescape(p, &val, &p);
			if (val != NULL)
			{
				slot->tts_values[att] = InputFunctionCall(&s->in[att], val, s->ioparam[att], s->typmod[att]);
				slot->tts_isnull[att] = false;
			}
			if (end != '\t')
				break;
		}
	if (end == '\t')
	{
		while (*p && *p != '\n')
			p++;
		if (*p == '\n')
			p++;
	}
	s->pos = p - s->rows.data;
	ExecStoreVirtualTuple(slot);
	return slot;
}

static void
es_rescan(ForeignScanState *node)
{
	EsScanState *s = (EsScanState *) node->fdw_state;

	/* The search runs again (its parameters may have changed). */
	s->fetched = false;
	s->pos = 0;
}

static void
es_end(ForeignScanState *node)
{
}

static void
es_explain(ForeignScanState *node, ExplainState *es)
{
	ForeignScan *fs = (ForeignScan *) node->ss.ps.plan;
	List	   *x = (List *) list_nth(fs->fdw_private, 4);
	const char *req = strVal(linitial(fs->fdw_private));
	const char *limit = strstr(req, "\"limit\": ");

	if (!es->verbose)
		return;
	ExplainPropertyText("Search Provider", strVal(list_nth(x, 0)), es);
	ExplainPropertyText("Remote Index", strVal(list_nth(x, 1)), es);
	ExplainPropertyText("Remote Fields", strVal(list_nth(x, 2)), es);
	if (fs->fdw_exprs != NIL)
	{
		Expr	   *q = linitial(fs->fdw_exprs);

		if (IsA(q, Const) && !((Const *) q)->constisnull)
			ExplainPropertyText("Remote Query", TextDatumGetCString(((Const *) q)->constvalue), es);
		else
			ExplainPropertyText("Remote Query", "(evaluated at execution)", es);
	}
	if (strcmp(strVal(list_nth(x, 3)), "[]") != 0)
		ExplainPropertyText("Remote Filters", strVal(list_nth(x, 3)), es);
	if (intVal(list_nth(x, 4)))
		ExplainPropertyText("Remote Sort", "score DESC", es);
	if (limit != NULL && strcmp(limit + 9, "-1") != 0)
		ExplainPropertyText("Remote Limit", limit + 9, es);
	ExplainPropertyText("Remote API", strVal(list_nth(fs->fdw_private, 3)), es);
}

PG_FUNCTION_INFO_V1(external_search_fdw_handler);
Datum
external_search_fdw_handler(PG_FUNCTION_ARGS)
{
	FdwRoutine *r = makeNode(FdwRoutine);

	r->GetForeignRelSize = es_rel_size;
	r->GetForeignPaths = es_paths;
	r->GetForeignPlan = es_plan;
	r->BeginForeignScan = es_begin;
	r->IterateForeignScan = es_iterate;
	r->ReScanForeignScan = es_rescan;
	r->EndForeignScan = es_end;
	r->ExplainForeignScan = es_explain;
	PG_RETURN_POINTER(r);
}

void
_PG_init(void)
{
}
