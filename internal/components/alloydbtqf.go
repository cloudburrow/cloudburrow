package components

import (
	_ "embed"
	"encoding/base64"
)

// AlloyDB's transparent query forwarding (#2354): "Transparent query
// forwarding is now available in Preview for clusters compatible with
// PostgreSQL 17 and 18" (docs.cloud.google.com/alloydb/docs/release-notes,
// July 23, 2026; docs.cloud.google.com/alloydb/docs/
// transparent-query-forwarding, read 2026-12-01). CloudBurrow's
// alloydb_tqf library (alloydbtqf.c.in), built into the 17 and 18
// extensions images and preloaded on their servers, defines
// alloydb.enable_query_forwarding and forwards a primary's eligible
// read-only SELECTs to its cluster's read pool nodes over libpq. On 14 to
// 16 there is no library: the name stays a placeholder SET accepts, as
// any alloydb.* name is, and nothing is forwarded.

//go:embed alloydbtqf.c.in
var alloyDBTQFSource string

// AlloyDBTQFLibrary is the library's name.
const AlloyDBTQFLibrary = "alloydb_tqf"

// AlloyDBTQFVersion is whether version's servers forward queries.
func AlloyDBTQFVersion(version string) bool {
	return version == "POSTGRES_17" || version == "POSTGRES_18"
}

// alloyDBTQFArgs is the build argument of the image's last RUN: the
// library's C source on 17 and 18, none (no library) on the others.
func alloyDBTQFArgs(version string) []string {
	if !AlloyDBTQFVersion(version) {
		return nil
	}
	return []string{"ALLOYDB_TQF=" + base64.StdEncoding.EncodeToString([]byte(alloyDBTQFSource))}
}

// alloyDBTQFRun builds alloydb_tqf, linked to the image's libpq, in a
// layer of its own after #2311's, so a change to it rebuilds it alone.
const alloyDBTQFRun = `ARG ALLOYDB_TQF=
RUN set -eux; \
    if [ -n "$ALLOYDB_TQF" ]; then \
      apk add --no-cache --virtual .alloydb-tqf-build build-base; \
      mkdir /tmp/alloydb_tqf; echo "$ALLOYDB_TQF" | base64 -d > /tmp/alloydb_tqf/alloydb_tqf.c; \
      printf 'MODULE_big = alloydb_tqf\nOBJS = alloydb_tqf.o\nPG_CONFIG = pg_config\nPG_CPPFLAGS = -I$(shell $(PG_CONFIG) --includedir)\nSHLIB_LINK = -L$(shell $(PG_CONFIG) --libdir) -lpq\nPGXS := $(shell $(PG_CONFIG) --pgxs)\ninclude $(PGXS)\n' > /tmp/alloydb_tqf/Makefile; \
      make -C /tmp/alloydb_tqf with_llvm=no install; \
      rm -rf /tmp/alloydb_tqf; \
      apk del --no-network .alloydb-tqf-build; \
    fi
`

// alloyDBTQFPreloads are the libraries version's servers preload for
// query forwarding.
func alloyDBTQFPreloads(version string) []string {
	if !AlloyDBTQFVersion(version) {
		return nil
	}
	return []string{AlloyDBTQFLibrary}
}
