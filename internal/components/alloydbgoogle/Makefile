# CloudBurrow's emulations of AlloyDB's own extensions (#2317), built with
# PGXS into the google_ml_integration image (components.AlloyDBMLBuild).
MODULES = alloydb_scann google_columnar_engine bigquery_fdw google_plan_management parameterized_views
EXTENSION = alloydb_scann google_columnar_engine google_db_advisor bigquery_fdw google_plan_management \
	parameterized_views parameterized_secure_views
PG_CONFIG = pg_config
# external_search_fdw is PostgreSQL 17 and later's, as Google's extensions
# page lists it, and vector_assist too (ai/vector-assist-overview): built
# and installed only there.
PG_MAJOR := $(shell $(PG_CONFIG) --version | sed 's/^PostgreSQL \([0-9]*\).*/\1/')
ifeq ($(shell test $(PG_MAJOR) -ge 17 && echo yes),yes)
MODULES += external_search_fdw
EXTENSION += external_search_fdw vector_assist
DATA = $(wildcard *--*.sql)
else
DATA = $(filter-out external_search_fdw--% vector_assist--%,$(wildcard *--*.sql))
endif
PGXS := $(shell $(PG_CONFIG) --pgxs)
include $(PGXS)

# bigquery_fdw calls the gateway with libcurl, after its object (--as-needed).
bigquery_fdw.so: bigquery_fdw.o
	$(CC) $(CFLAGS) $< $(LDFLAGS) $(LDFLAGS_SL) -shared -o $@ -lcurl

# external_search_fdw too.
external_search_fdw.so: external_search_fdw.o
	$(CC) $(CFLAGS) $< $(LDFLAGS) $(LDFLAGS_SL) -shared -o $@ -lcurl
