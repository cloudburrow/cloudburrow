# CloudBurrow's emulations of AlloyDB's own extensions (#2317), built with
# PGXS into the google_ml_integration image (components.AlloyDBMLBuild).
MODULES = alloydb_scann google_columnar_engine bigquery_fdw
EXTENSION = alloydb_scann google_columnar_engine google_db_advisor bigquery_fdw
DATA = $(wildcard *--*.sql)
PG_CONFIG = pg_config
PGXS := $(shell $(PG_CONFIG) --pgxs)
include $(PGXS)

# bigquery_fdw calls the gateway with libcurl, after its object (--as-needed).
bigquery_fdw.so: bigquery_fdw.o
	$(CC) $(CFLAGS) $< $(LDFLAGS) $(LDFLAGS_SL) -shared -o $@ -lcurl
