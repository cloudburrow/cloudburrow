# CloudBurrow's google_ml_integration (#2285), built with PGXS.
MODULE_big = google_ml_integration
OBJS = google_ml_http.o google_ml_proxy.o
EXTENSION = google_ml_integration
DATA = $(wildcard google_ml_integration--*.sql)
SHLIB_LINK = -lcurl
PG_CONFIG = pg_config
PGXS := $(shell $(PG_CONFIG) --pgxs)
include $(PGXS)
