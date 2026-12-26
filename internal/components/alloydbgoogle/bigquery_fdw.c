/*
 * bigquery_fdw: CloudBurrow's emulation of AlloyDB's BigQuery foreign data
 * wrapper (#2317), reading the instance's own BigQuery, never Google's.
 *
 * Google publishes no source of bigquery_fdw. This gives its documented
 * SQL surface (configure-access-real-time-data, access-real-time-data-
 * overview, read 2026-12-01): CREATE SERVER ... FOREIGN DATA WRAPPER
 * bigquery_fdw OPTIONS (runtime_project), a user mapping with no options,
 * and foreign tables with OPTIONS (project, dataset, table,
 * runtime_project), whose columns are a subset of the BigQuery table's,
 * named with its exact casing, read-only. A scan sends its GoogleSQL
 * (the needed columns, and the filters BigQuery can evaluate: comparisons
 * of a column with a constant, LIKE, IS [NOT] NULL, AND, OR and NOT) to
 * CloudBurrow's gateway (cloudburrow.ml_gateway, the model gateway's
 * address), which runs it on the instance's BigQuery and answers the rows
 * in COPY's text format, each in the foreign column's type
 * (internal/service/alloydb/bigqueryfdw.go). Every filter is also
 * checked here. Aggregates, LIMIT and OFFSET are not pushed down
 * (docs/gaps.md). libcurl is under the curl licence, permissive.
 */
#include "postgres.h"

#include <curl/curl.h>

#include "access/reloptions.h"
#include "access/table.h"
#include "catalog/pg_foreign_server.h"
#include "catalog/pg_foreign_table.h"
#include "catalog/pg_type.h"
#include "commands/defrem.h"
#include "commands/explain.h"
#if PG_VERSION_NUM >= 180000
#include "commands/explain_format.h"
#include "commands/explain_state.h"
#endif
#include "foreign/fdwapi.h"
#include "foreign/foreign.h"
#include "funcapi.h"
#include "lib/stringinfo.h"
#include "miscadmin.h"
#include "nodes/makefuncs.h"
#include "nodes/nodeFuncs.h"
#include "optimizer/optimizer.h"
#include "optimizer/pathnode.h"
#include "optimizer/planmain.h"
#include "optimizer/restrictinfo.h"
#include "utils/builtins.h"
#include "utils/guc.h"
#include "utils/json.h"
#include "utils/lsyscache.h"
#include "utils/rel.h"
#include "utils/syscache.h"

PG_MODULE_MAGIC;

void		_PG_init(void);

static bool fdw_enabled = true;
static bool vector_downcasting = false;
static bool curl_ready = false;

#define MAX_RESPONSE (1024 * 1024 * 1024)

/* The options each object takes. */
typedef struct FdwOption
{
	const char *name;
	Oid			context;
} FdwOption;

static const FdwOption valid_options[] = {
	{"runtime_project", ForeignServerRelationId},
	{"project", ForeignTableRelationId},
	{"dataset", ForeignTableRelationId},
	{"table", ForeignTableRelationId},
	{"runtime_project", ForeignTableRelationId},
	{NULL, InvalidOid}
};

PG_FUNCTION_INFO_V1(bigquery_fdw_validator);
Datum
bigquery_fdw_validator(PG_FUNCTION_ARGS)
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
	}
	PG_RETURN_VOID();
}

/* What a scan reads. */
typedef struct TableInfo
{
	char	   *project;
	char	   *dataset;
	char	   *table;
	char	   *runtime;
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

static TableInfo
table_info(Oid relid)
{
	ForeignTable *ft = GetForeignTable(relid);
	ForeignServer *srv = GetForeignServer(ft->serverid);
	TableInfo	t;

	t.project = option(ft->options, "project");
	t.dataset = option(ft->options, "dataset");
	t.table = option(ft->options, "table");
	t.runtime = option(ft->options, "runtime_project");
	if (t.runtime == NULL)
		t.runtime = option(srv->options, "runtime_project");
	if (t.project == NULL || t.dataset == NULL || t.table == NULL)
		ereport(ERROR,
				(errcode(ERRCODE_FDW_OPTION_NAME_NOT_FOUND),
				 errmsg("foreign table \"%s\" needs the options project, dataset and table", get_rel_name(relid))));
	/* "If you omit this ID, the queries are billed to the project that stores the data." */
	if (t.runtime == NULL)
		t.runtime = t.project;
	return t;
}

static void
append_ident(StringInfo buf, const char *name)
{
	const char *p;

	appendStringInfoChar(buf, '`');
	for (p = name; *p; p++)
	{
		if (*p == '`' || *p == '\\')
			appendStringInfoChar(buf, '\\');
		appendStringInfoChar(buf, *p);
	}
	appendStringInfoChar(buf, '`');
}

static void
append_string(StringInfo buf, const char *s)
{
	const char *p;

	appendStringInfoChar(buf, '\'');
	for (p = s; *p; p++)
	{
		if (*p == '\'' || *p == '\\')
			appendStringInfoChar(buf, '\\');
		if (*p == '\n')
		{
			appendStringInfoString(buf, "\\n");
			continue;
		}
		appendStringInfoChar(buf, *p);
	}
	appendStringInfoChar(buf, '\'');
}

/* Whether a column of type typ compares in BigQuery as here. */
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
		case DATEOID:
			return true;
	}
	return false;
}

static bool deparse_expr(StringInfo buf, Expr *e, Index relid, Relation rel);

static bool
deparse_const(StringInfo buf, Const *c)
{
	char	   *s;
	Oid			out;
	bool		isvarlena;

	if (c->constisnull || !pushable_type(c->consttype))
		return false;
	getTypeOutputInfo(c->consttype, &out, &isvarlena);
	s = OidOutputFunctionCall(out, c->constvalue);
	switch (c->consttype)
	{
		case TEXTOID:
		case VARCHAROID:
			append_string(buf, s);
			break;
		case DATEOID:
			appendStringInfoString(buf, "DATE ");
			append_string(buf, s);
			break;
		case BOOLOID:
			appendStringInfoString(buf, strcmp(s, "t") == 0 ? "TRUE" : "FALSE");
			break;
		case FLOAT4OID:
		case FLOAT8OID:
			if (strspn(s, "0123456789.-+eE") != strlen(s))
				return false;
			appendStringInfoString(buf, s);
			break;
		case NUMERICOID:
			if (strspn(s, "0123456789.-") != strlen(s))
				return false;
			appendStringInfo(buf, "NUMERIC '%s'", s);
			break;
		default:
			appendStringInfoString(buf, s);
	}
	return true;
}

static bool
deparse_var(StringInfo buf, Expr *e, Index relid, Relation rel)
{
	Var		   *v;

	if (IsA(e, RelabelType))
		e = ((RelabelType *) e)->arg;
	if (!IsA(e, Var))
		return false;
	v = (Var *) e;
	if (v->varno != relid || v->varlevelsup != 0 || v->varattno <= 0 || !pushable_type(v->vartype))
		return false;
	append_ident(buf, NameStr(TupleDescAttr(RelationGetDescr(rel), v->varattno - 1)->attname));
	return true;
}

static bool
deparse_expr(StringInfo buf, Expr *e, Index relid, Relation rel)
{
	if (IsA(e, OpExpr))
	{
		OpExpr	   *op = (OpExpr *) e;
		char	   *name = get_opname(op->opno);
		const char *bq = NULL;
		Expr	   *l,
				   *r;
		int			save = buf->len;

		if (name == NULL || list_length(op->args) != 2)
			return false;
		if (strcmp(name, "=") == 0 || strcmp(name, "<") == 0 || strcmp(name, ">") == 0 ||
			strcmp(name, "<=") == 0 || strcmp(name, ">=") == 0 || strcmp(name, "<>") == 0)
			bq = name;
		else if (strcmp(name, "~~") == 0)
			bq = "LIKE";
		else if (strcmp(name, "!~~") == 0)
			bq = "NOT LIKE";
		if (bq == NULL)
			return false;
		l = linitial(op->args);
		r = lsecond(op->args);
		appendStringInfoChar(buf, '(');
		if (deparse_var(buf, l, relid, rel))
		{
			appendStringInfo(buf, " %s ", bq);
			if (!IsA(r, Const) || !deparse_const(buf, (Const *) r))
				goto fail;
		}
		else if (IsA(l, Const) && strcmp(bq, "LIKE") != 0 && strcmp(bq, "NOT LIKE") != 0 && deparse_const(buf, (Const *) l))
		{
			appendStringInfo(buf, " %s ", bq);
			if (!deparse_var(buf, r, relid, rel))
				goto fail;
		}
		else
			goto fail;
		appendStringInfoChar(buf, ')');
		return true;
fail:
		buf->len = save;
		buf->data[save] = '\0';
		return false;
	}
	if (IsA(e, NullTest))
	{
		NullTest   *n = (NullTest *) e;
		int			save = buf->len;

		appendStringInfoChar(buf, '(');
		if (!deparse_var(buf, n->arg, relid, rel))
		{
			buf->len = save;
			buf->data[save] = '\0';
			return false;
		}
		appendStringInfoString(buf, n->nulltesttype == IS_NULL ? " IS NULL)" : " IS NOT NULL)");
		return true;
	}
	if (IsA(e, BoolExpr))
	{
		BoolExpr   *b = (BoolExpr *) e;
		ListCell   *lc;
		int			save = buf->len;
		bool		first = true;

		appendStringInfoChar(buf, '(');
		if (b->boolop == NOT_EXPR)
		{
			appendStringInfoString(buf, "NOT ");
			if (!deparse_expr(buf, linitial(b->args), relid, rel))
				goto bfail;
		}
		else
			foreach(lc, b->args)
			{
				if (!first)
					appendStringInfoString(buf, b->boolop == AND_EXPR ? " AND " : " OR ");
				first = false;
				if (!deparse_expr(buf, lfirst(lc), relid, rel))
					goto bfail;
			}
		appendStringInfoChar(buf, ')');
		return true;
bfail:
		buf->len = save;
		buf->data[save] = '\0';
		return false;
	}
	return false;
}

static void
bq_rel_size(PlannerInfo *root, RelOptInfo *baserel, Oid foreigntableid)
{
	baserel->rows = 1000;
}

static void
bq_paths(PlannerInfo *root, RelOptInfo *baserel, Oid foreigntableid)
{
	Cost		startup = 100;
	Cost		total = startup + baserel->rows * 0.01;

#if PG_VERSION_NUM >= 180000
	add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, 0, startup, total,
													   NIL, NULL, NULL, NIL, NIL));
#elif PG_VERSION_NUM >= 170000
	add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, startup, total,
													   NIL, NULL, NULL, NIL, NIL));
#else
	add_path(baserel, (Path *) create_foreignscan_path(root, baserel, NULL, baserel->rows, startup, total,
													   NIL, NULL, NULL, NIL));
#endif
}

static ForeignScan *
bq_plan(PlannerInfo *root, RelOptInfo *baserel, Oid foreigntableid, ForeignPath *best_path,
		List *tlist, List *scan_clauses, Plan *outer_plan)
{
	Relation	rel = table_open(foreigntableid, NoLock);
	TableInfo	t = table_info(foreigntableid);
	Bitmapset  *attrs = NULL;
	StringInfoData sql;
	List	   *retrieved = NIL;
	ListCell   *lc;
	bool		where = false;
	int			i;

	pull_varattnos((Node *) baserel->reltarget->exprs, baserel->relid, &attrs);
	foreach(lc, baserel->baserestrictinfo)
		pull_varattnos((Node *) lfirst_node(RestrictInfo, lc)->clause, baserel->relid, &attrs);

	initStringInfo(&sql);
	appendStringInfoString(&sql, "SELECT ");
	for (i = 1; i <= RelationGetDescr(rel)->natts; i++)
	{
		Form_pg_attribute a = TupleDescAttr(RelationGetDescr(rel), i - 1);

		if (a->attisdropped)
			continue;
		if (!bms_is_member(i - FirstLowInvalidHeapAttributeNumber, attrs) &&
			!bms_is_member(0 - FirstLowInvalidHeapAttributeNumber, attrs))
			continue;
		if (retrieved != NIL)
			appendStringInfoString(&sql, ", ");
		append_ident(&sql, NameStr(a->attname));
		retrieved = lappend_int(retrieved, i);
	}
	if (retrieved == NIL)
		appendStringInfoString(&sql, "1");
	appendStringInfoString(&sql, " FROM ");
	{
		StringInfoData name;

		initStringInfo(&name);
		appendStringInfo(&name, "%s.%s.%s", t.project, t.dataset, t.table);
		append_ident(&sql, name.data);
	}
	foreach(lc, baserel->baserestrictinfo)
	{
		RestrictInfo *ri = lfirst_node(RestrictInfo, lc);
		StringInfoData c;

		initStringInfo(&c);
		if (!deparse_expr(&c, ri->clause, baserel->relid, rel))
			continue;
		appendStringInfoString(&sql, where ? " AND " : " WHERE ");
		appendStringInfoString(&sql, c.data);
		where = true;
	}
	table_close(rel, NoLock);

	return make_foreignscan(tlist, extract_actual_clauses(scan_clauses, false), baserel->relid, NIL,
							list_make3(makeString(sql.data), makeString(t.runtime), retrieved), NIL, NIL, outer_plan);
}

typedef struct BqScanState
{
	char	   *sql;
	char	   *project;
	List	   *retrieved;
	StringInfoData rows;
	int			pos;
	bool		fetched;
	FmgrInfo   *in;
	Oid		   *ioparam;
	int32	   *typmod;
} BqScanState;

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

/* fetch runs the scan's query through the gateway into s->rows. */
static void
fetch(BqScanState *s, Relation rel)
{
	const char *gateway = GetConfigOption("cloudburrow.ml_gateway", true, false);
	/* the server, as whose cluster's service account BigQuery is called */
	const char *server = GetConfigOption("cloudburrow.ml_server", true, false);
	StringInfoData body,
				url;
	CURL	   *h;
	CURLcode	rc;
	struct curl_slist *hdrs = NULL;
	long		status = 0;
	char		errbuf[CURL_ERROR_SIZE];
	ListCell   *lc;
	bool		first = true;

	if (gateway == NULL || gateway[0] == '\0')
		ereport(ERROR, (errcode(ERRCODE_FDW_UNABLE_TO_ESTABLISH_CONNECTION),
						errmsg("BigQuery is not reachable from this instance")));
	initStringInfo(&body);
	appendStringInfoString(&body, "{\"server\": ");
	escape_json(&body, server ? server : "");
	appendStringInfoString(&body, ", \"project\": ");
	escape_json(&body, s->project);
	appendStringInfoString(&body, ", \"query\": ");
	escape_json(&body, s->sql);
	appendStringInfoString(&body, ", \"types\": [");
	foreach(lc, s->retrieved)
	{
		Form_pg_attribute a = TupleDescAttr(RelationGetDescr(rel), lfirst_int(lc) - 1);
		char	   *typ = format_type_be(a->atttypid);

		if ((strcmp(typ, "vector") == 0 || strcmp(typ, "halfvec") == 0) && !vector_downcasting)
			ereport(ERROR,
					(errcode(ERRCODE_FDW_INVALID_DATA_TYPE),
					 errmsg("column \"%s\" of foreign table \"%s\" is a %s: set bigquery_fdw.enable_vector_downcasting to on to read a BigQuery ARRAY into it",
							NameStr(a->attname), RelationGetRelationName(rel), typ)));
		if (!first)
			appendStringInfoString(&body, ", ");
		first = false;
		escape_json(&body, typ);
	}
	appendStringInfoString(&body, "]}");
	initStringInfo(&url);
	appendStringInfo(&url, "%s/bigquery", gateway);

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
				 errmsg("BigQuery could not be reached: %s", errbuf[0] ? errbuf : curl_easy_strerror(rc))));
	if (status != 200)
	{
		while (s->rows.len > 0 && (s->rows.data[s->rows.len - 1] == '\n' || s->rows.data[s->rows.len - 1] == '\r'))
			s->rows.data[--s->rows.len] = '\0';
		ereport(ERROR,
				(errcode(ERRCODE_FDW_ERROR),
				 errmsg("%s", s->rows.data),
				 errcontext("BigQuery query: %s", s->sql)));
	}
	s->pos = 0;
	s->fetched = true;
}

static void
bq_begin(ForeignScanState *node, int eflags)
{
	ForeignScan *fs = (ForeignScan *) node->ss.ps.plan;
	BqScanState  *s = palloc0(sizeof(BqScanState));
	TupleDesc	desc = RelationGetDescr(node->ss.ss_currentRelation);
	int			i;

	node->fdw_state = s;
	s->sql = strVal(linitial(fs->fdw_private));
	s->project = strVal(lsecond(fs->fdw_private));
	s->retrieved = (List *) lthird(fs->fdw_private);
	s->in = palloc0(sizeof(FmgrInfo) * desc->natts);
	s->ioparam = palloc0(sizeof(Oid) * desc->natts);
	s->typmod = palloc0(sizeof(int32) * desc->natts);
	for (i = 0; i < desc->natts; i++)
	{
		Form_pg_attribute a = TupleDescAttr(desc, i);
		Oid			fn;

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

static TupleTableSlot *
bq_iterate(ForeignScanState *node)
{
	BqScanState  *s = (BqScanState *) node->fdw_state;
	TupleTableSlot *slot = node->ss.ss_ScanTupleSlot;
	TupleDesc	desc = slot->tts_tupleDescriptor;
	char	   *p;
	ListCell   *lc;
	char		end = '\t';

	if (!s->fetched)
		fetch(s, node->ss.ss_currentRelation);
	ExecClearTuple(slot);
	if (s->pos >= s->rows.len)
		return slot;
	memset(slot->tts_isnull, true, sizeof(bool) * desc->natts);
	p = s->rows.data + s->pos;
	foreach(lc, s->retrieved)
	{
		int			att = lfirst_int(lc) - 1;
		char	   *val;

		end = unescape(p, &val, &p);
		if (val != NULL)
		{
			slot->tts_values[att] = InputFunctionCall(&s->in[att], val, s->ioparam[att], s->typmod[att]);
			slot->tts_isnull[att] = false;
		}
		if (end != '\t')
			break;
	}
	/* The rest of the line, if it has more fields than columns. */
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
bq_rescan(ForeignScanState *node)
{
	BqScanState  *s = (BqScanState *) node->fdw_state;

	/* The query runs again (the rows read were decoded in place). */
	s->fetched = false;
	s->pos = 0;
}

static void
bq_end(ForeignScanState *node)
{
}

static void
bq_explain(ForeignScanState *node, ExplainState *es)
{
	ForeignScan *fs = (ForeignScan *) node->ss.ps.plan;

	if (es->verbose)
		ExplainPropertyText("BigQuery Query", strVal(linitial(fs->fdw_private)), es);
}

PG_FUNCTION_INFO_V1(bigquery_fdw_handler);
Datum
bigquery_fdw_handler(PG_FUNCTION_ARGS)
{
	FdwRoutine *r = makeNode(FdwRoutine);

	r->GetForeignRelSize = bq_rel_size;
	r->GetForeignPaths = bq_paths;
	r->GetForeignPlan = bq_plan;
	r->BeginForeignScan = bq_begin;
	r->IterateForeignScan = bq_iterate;
	r->ReScanForeignScan = bq_rescan;
	r->EndForeignScan = bq_end;
	r->ExplainForeignScan = bq_explain;
	PG_RETURN_POINTER(r);
}

void
_PG_init(void)
{
	DefineCustomBoolVariable("bigquery_fdw.enabled", "Enables bigquery_fdw", NULL,
							 &fdw_enabled, true, PGC_SUSET, 0, NULL, NULL, NULL);
	DefineCustomBoolVariable("bigquery_fdw.enable_vector_downcasting", "Reads BigQuery ARRAYs into vector columns", NULL,
							 &vector_downcasting, false, PGC_USERSET, 0, NULL, NULL, NULL);
}
