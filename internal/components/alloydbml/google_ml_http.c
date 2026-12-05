/*
 * CloudBurrow's google_ml_integration transport (#2285): one function,
 * google_ml.cloudburrow_post(url, headers, body, timeout_ms), that POSTs a
 * body with libcurl and returns the response's status and body. The
 * extension's PL/pgSQL functions send every model call through it to
 * CloudBurrow's AlloyDB model gateway, which answers them from the
 * instance's local Agent Platform models and never calls Google.
 *
 * CloudBurrow's own code, under the repository's licence (Apache-2.0).
 * libcurl is under the curl licence, a permissive MIT/X derivative.
 */
#include "postgres.h"

#include <curl/curl.h>

#include "access/htup_details.h"
#include "catalog/pg_type.h"
#include "fmgr.h"
#include "funcapi.h"
#include "miscadmin.h"
#include "utils/array.h"
#include "utils/builtins.h"
#include "lib/stringinfo.h"

/* PostgreSQL 12, Cloud SQL's oldest version with the extension (#2420),
 * names alignments by their letters only. */
#ifndef TYPALIGN_INT
#define TYPALIGN_INT 'i'
#endif

PG_MODULE_MAGIC;

PG_FUNCTION_INFO_V1(google_ml_cloudburrow_post);

static bool curl_ready = false;

/* The response body, bounded: a model's answer is never this large. */
#define MAX_RESPONSE (64 * 1024 * 1024)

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

/* A query cancel or termination aborts the transfer. */
static int
progress(void *clientp, curl_off_t dltotal, curl_off_t dlnow, curl_off_t ultotal, curl_off_t ulnow)
{
	return (QueryCancelPending || ProcDiePending) ? 1 : 0;
}

Datum
google_ml_cloudburrow_post(PG_FUNCTION_ARGS)
{
	char	   *url;
	char	   *body;
	int32		timeout_ms;
	CURL	   *h;
	CURLcode	rc;
	struct curl_slist *hdrs = NULL;
	StringInfoData resp;
	long		status = 0;
	char		errbuf[CURL_ERROR_SIZE];
	TupleDesc	tupdesc;
	Datum		values[2];
	bool		nulls[2] = {false, false};

	if (PG_ARGISNULL(0))
		ereport(ERROR, (errcode(ERRCODE_NULL_VALUE_NOT_ALLOWED), errmsg("the request URL is null")));
	url = text_to_cstring(PG_GETARG_TEXT_PP(0));
	body = PG_ARGISNULL(2) ? pstrdup("") : text_to_cstring(PG_GETARG_TEXT_PP(2));
	timeout_ms = PG_ARGISNULL(3) ? 0 : PG_GETARG_INT32(3);

	if (get_call_result_type(fcinfo, NULL, &tupdesc) != TYPEFUNC_COMPOSITE)
		ereport(ERROR, (errmsg("google_ml.cloudburrow_post must return a record")));
	tupdesc = BlessTupleDesc(tupdesc);

	if (!curl_ready)
	{
		if (curl_global_init(CURL_GLOBAL_ALL) != 0)
			ereport(ERROR, (errmsg("libcurl could not be initialized")));
		curl_ready = true;
	}
	h = curl_easy_init();
	if (h == NULL)
		ereport(ERROR, (errmsg("libcurl could not make a handle")));

	if (!PG_ARGISNULL(1))
	{
		ArrayType  *arr = PG_GETARG_ARRAYTYPE_P(1);
		Datum	   *elems;
		bool	   *enulls;
		int			n,
					i;

		deconstruct_array(arr, TEXTOID, -1, false, TYPALIGN_INT, &elems, &enulls, &n);
		for (i = 0; i < n; i++)
			if (!enulls[i])
				hdrs = curl_slist_append(hdrs, TextDatumGetCString(elems[i]));
	}
	hdrs = curl_slist_append(hdrs, "Expect:");

	initStringInfo(&resp);
	errbuf[0] = '\0';
	curl_easy_setopt(h, CURLOPT_URL, url);
	curl_easy_setopt(h, CURLOPT_POST, 1L);
	curl_easy_setopt(h, CURLOPT_POSTFIELDS, body);
	curl_easy_setopt(h, CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t) strlen(body));
	curl_easy_setopt(h, CURLOPT_HTTPHEADER, hdrs);
	curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, collect);
	curl_easy_setopt(h, CURLOPT_WRITEDATA, &resp);
	curl_easy_setopt(h, CURLOPT_NOPROGRESS, 0L);
	curl_easy_setopt(h, CURLOPT_XFERINFOFUNCTION, progress);
	curl_easy_setopt(h, CURLOPT_ERRORBUFFER, errbuf);
	curl_easy_setopt(h, CURLOPT_NOSIGNAL, 1L);
	curl_easy_setopt(h, CURLOPT_FOLLOWLOCATION, 0L);
	curl_easy_setopt(h, CURLOPT_PROTOCOLS_STR, "http,https");
	curl_easy_setopt(h, CURLOPT_CONNECTTIMEOUT_MS, 10000L);
	if (timeout_ms > 0)
		curl_easy_setopt(h, CURLOPT_TIMEOUT_MS, (long) timeout_ms);

	rc = curl_easy_perform(h);
	if (rc == CURLE_OK)
		curl_easy_getinfo(h, CURLINFO_RESPONSE_CODE, &status);
	curl_slist_free_all(hdrs);
	curl_easy_cleanup(h);
	CHECK_FOR_INTERRUPTS();
	if (rc != CURLE_OK)
		ereport(ERROR,
				(errcode(ERRCODE_CONNECTION_FAILURE),
				 errmsg("the model gateway could not be reached: %s",
						errbuf[0] ? errbuf : curl_easy_strerror(rc))));

	values[0] = Int32GetDatum((int32) status);
	values[1] = PointerGetDatum(cstring_to_text_with_len(resp.data, resp.len));
	PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(tupdesc, values, nulls)));
}
