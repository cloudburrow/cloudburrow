/*
 * alloydbcontrib14.h: PostgreSQL 15's pageinspect (1.11) and
 * pg_stat_statements (1.10) built for a PostgreSQL 14 server (#2311).
 *
 * AlloyDB's extensions page gives one "Latest supported version" for
 * every database version, PostgreSQL 15's contrib, where 14's is older
 * for btree_gist (1.6), pageinspect (1.9) and pg_stat_statements (1.9).
 * The extensions image of 14 builds those three from PostgreSQL 15.19's
 * contrib, and this header, given to the compiler first (-include),
 * supplies the few interfaces 15 added that the two modules call, from
 * 15's own definitions:
 *
 *  - BTPageGetOpaque and HashPageGetOpaque (15's access/nbtree.h and
 *    access/hash.h);
 *  - MarkGUCPrefixReserved, 14's EmitWarningsOnPlaceholders under 15's
 *    name;
 *  - InitMaterializedSRF (15's src/backend/utils/fmgr/funcapi.c);
 *  - errdetail_relkind_not_supported (15's src/backend/catalog/pg_class.c);
 *  - shmem_request_hook, which 14 lacks: 14 has an extension request
 *    shared memory in _PG_init itself, so the image's build has
 *    pg_stat_statements' _PG_init call its request function there, and
 *    the hook reads as unset.
 *
 * btree_gist builds unchanged. pg_stat_statements' temp_blk_read_time
 * and temp_blk_write_time stay 0 on 14, whose executor does not time
 * temporary blocks' I/O (15 added it to BufferUsage), as on 15 with
 * track_io_timing off.
 */
#ifndef ALLOYDB_CONTRIB14_H
#define ALLOYDB_CONTRIB14_H

#include "postgres.h"

#include "access/hash.h"
#include "access/nbtree.h"
#include "catalog/pg_class.h"
#include "funcapi.h"
#include "miscadmin.h"
#include "utils/guc.h"
#include "utils/tuplestore.h"

#if PG_VERSION_NUM < 150000

#define BTPageGetOpaque(page) ((BTPageOpaque) PageGetSpecialPointer(page))
#define HashPageGetOpaque(page) ((HashPageOpaque) PageGetSpecialPointer(page))

#define MarkGUCPrefixReserved(prefix) EmitWarningsOnPlaceholders(prefix)

typedef void (*shmem_request_hook_type) (void);
#define shmem_request_hook ((shmem_request_hook_type) NULL)

#define MAT_SRF_USE_EXPECTED_DESC	0x01
#define MAT_SRF_BLESS				0x02

static inline void
InitMaterializedSRF(FunctionCallInfo fcinfo, bits32 flags)
{
	bool		random_access;
	ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
	Tuplestorestate *tupstore;
	MemoryContext old_context,
				per_query_ctx;
	TupleDesc	stored_tupdesc;

	if (rsinfo == NULL || !IsA(rsinfo, ReturnSetInfo))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("set-valued function called in context that cannot accept a set")));
	if (!(rsinfo->allowedModes & SFRM_Materialize) ||
		((flags & MAT_SRF_USE_EXPECTED_DESC) != 0 && rsinfo->expectedDesc == NULL))
		ereport(ERROR,
				(errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
				 errmsg("materialize mode required, but it is not allowed in this context")));

	per_query_ctx = rsinfo->econtext->ecxt_per_query_memory;
	old_context = MemoryContextSwitchTo(per_query_ctx);

	if ((flags & MAT_SRF_USE_EXPECTED_DESC) != 0)
		stored_tupdesc = CreateTupleDescCopy(rsinfo->expectedDesc);
	else
	{
		if (get_call_result_type(fcinfo, NULL, &stored_tupdesc) != TYPEFUNC_COMPOSITE)
			elog(ERROR, "return type must be a row type");
	}

	if ((flags & MAT_SRF_BLESS) != 0)
		BlessTupleDesc(stored_tupdesc);

	random_access = (rsinfo->allowedModes & SFRM_Materialize_Random) != 0;

	tupstore = tuplestore_begin_heap(random_access, false, work_mem);
	rsinfo->returnMode = SFRM_Materialize;
	rsinfo->setResult = tupstore;
	rsinfo->setDesc = stored_tupdesc;
	MemoryContextSwitchTo(old_context);
}

static inline int
errdetail_relkind_not_supported(char relkind)
{
	switch (relkind)
	{
		case RELKIND_RELATION:
			return errdetail("This operation is not supported for tables.");
		case RELKIND_INDEX:
			return errdetail("This operation is not supported for indexes.");
		case RELKIND_SEQUENCE:
			return errdetail("This operation is not supported for sequences.");
		case RELKIND_TOASTVALUE:
			return errdetail("This operation is not supported for TOAST tables.");
		case RELKIND_VIEW:
			return errdetail("This operation is not supported for views.");
		case RELKIND_MATVIEW:
			return errdetail("This operation is not supported for materialized views.");
		case RELKIND_COMPOSITE_TYPE:
			return errdetail("This operation is not supported for composite types.");
		case RELKIND_FOREIGN_TABLE:
			return errdetail("This operation is not supported for foreign tables.");
		case RELKIND_PARTITIONED_TABLE:
			return errdetail("This operation is not supported for partitioned tables.");
		case RELKIND_PARTITIONED_INDEX:
			return errdetail("This operation is not supported for partitioned indexes.");
		default:
			elog(ERROR, "unrecognized relkind: '%c'", relkind);
			return 0;
	}
}

#endif							/* PG_VERSION_NUM < 150000 */

#endif							/* ALLOYDB_CONTRIB14_H */
