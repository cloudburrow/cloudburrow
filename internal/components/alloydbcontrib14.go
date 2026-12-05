package components

import (
	_ "embed"
	"encoding/base64"
)

// PostgreSQL 14's contrib at the page's versions (#2311). Google's
// extensions page (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-12-01, "Last updated 2026-12-01") gives one
// "Latest supported version" for every database version, which is
// PostgreSQL 15's contrib: btree_gist 1.7, pageinspect 1.11 and
// pg_stat_statements 1.10, where 14's contrib makes 1.6, 1.9 and 1.9.
// So the extensions image of 14 builds those three modules from
// PostgreSQL 15.19's contrib (the release of the PostgreSQL 15 image,
// CloudSQLPostgres15Image) and installs them over 14's: their control
// files, every script (the older versions' and the updates to the page's
// version) and libraries that still serve the older versions' SQL, so a
// database that has the older version keeps working and ALTER EXTENSION
// ... UPDATE takes it to the page's.
//
// btree_gist builds on 14 unchanged. pageinspect and pg_stat_statements
// call a few interfaces 15 added, which alloydbcontrib14.h supplies from
// 15's own definitions (it is given to the compiler first); and 15's
// pg_stat_statements requests its shared memory from shmem_request_hook,
// which 14 lacks, so its _PG_init calls the request function itself, as
// 14's does, and adds 0 for temporary blocks' read and write times, which
// 14's executor does not measure (as 15 does with track_io_timing off).
// UNVERIFIED (re-read 2026-12-01): what AlloyDB 14's temp_blk_read_time
// and temp_blk_write_time report; Google publishes AlloyDB's engine
// changes nowhere.
//
// PostgreSQL's source is under the PostgreSQL licence; it is downloaded
// and built into the local image, never vendored.

//go:embed alloydbcontrib14.h
var alloyDBContrib14Header string

// alloyDBContrib15Release is PostgreSQL 15.19's source, whose contrib 14's
// image builds the three modules from.
var alloyDBContrib15Release = ExtRelease{"postgres/postgres", "REL_15_19", "f33933546ed137632db5cb631e1061ee40b19a48b8bac0d266d04e293714c79b"}

// alloyDBContrib14Modules are the contrib modules 14's image builds from
// 15's source.
var alloyDBContrib14Modules = []string{"btree_gist", "pageinspect", "pg_stat_statements"}

// alloyDBContrib14Args are the build arguments that give version's image
// 15's contrib modules: for PostgreSQL 14 the source archive and its hash
// and the header; none for the other versions, whose contrib is at or
// past the page's.
func alloyDBContrib14Args(version string) []string {
	if version != "POSTGRES_14" {
		return nil
	}
	return []string{"ALLOYDB_CONTRIB15=" + alloyDBContrib15Release.URL() + "@" + alloyDBContrib15Release.SHA256,
		"ALLOYDB_CONTRIB14_H=" + base64.StdEncoding.EncodeToString([]byte(alloyDBContrib14Header))}
}

// alloyDBContrib14Run builds ALLOYDB_CONTRIB15's btree_gist, pageinspect
// and pg_stat_statements and installs them over the server's (14's), with
// the header from ALLOYDB_CONTRIB14_H; with ALLOYDB_CONTRIB15 empty (every
// version but 14) it does nothing. It runs inside alloyDBMoreExtRun's
// RUN, where the build tools are installed, before the contrib caps and
// the trusted marks. Each edit to pg_stat_statements is checked.
const alloyDBContrib14Run = `    if [ -n "$ALLOYDB_CONTRIB15" ]; then \
      u="${ALLOYDB_CONTRIB15%@*}"; h="${ALLOYDB_CONTRIB15##*@}"; \
      for i in 1 2 3; do wget -q -T 60 -O /tmp/pg15.tar.gz "$u" && break; rm -f /tmp/pg15.tar.gz; sleep $((i * 10)); done; echo "$h  /tmp/pg15.tar.gz" | sha256sum -c -; \
      top="$(tar -tzf /tmp/pg15.tar.gz | head -1)"; top="${top%/}"; mkdir /tmp/pg15; \
      tar -xzf /tmp/pg15.tar.gz -C /tmp/pg15 --strip-components=2 "$top/contrib/btree_gist" "$top/contrib/pageinspect" "$top/contrib/pg_stat_statements"; \
      rm /tmp/pg15.tar.gz; \
      echo "$ALLOYDB_CONTRIB14_H" | base64 -d > /tmp/pg15/alloydbcontrib14.h; \
      f=/tmp/pg15/pg_stat_statements/pg_stat_statements.c; \
      perl -0pi -e 's/\tprev_shmem_request_hook = shmem_request_hook;\n\tshmem_request_hook = pgss_shmem_request;\n/\tpgss_shmem_request();\n/; s/INSTR_TIME_GET_MILLISEC\(bufusage->temp_blk_(read|write)_time\)/0.0/g' "$f"; \
      grep -q '^	pgss_shmem_request();$' "$f"; test "$(grep -c 'bufusage->temp_blk_.*_time' "$f")" = 0; \
      for m in btree_gist pageinspect pg_stat_statements; do \
        make -C "/tmp/pg15/$m" -j"$(nproc)" USE_PGXS=1 with_llvm=no PG_CPPFLAGS="-include /tmp/pg15/alloydbcontrib14.h"; \
        make -C "/tmp/pg15/$m" USE_PGXS=1 with_llvm=no PG_CPPFLAGS="-include /tmp/pg15/alloydbcontrib14.h" install; \
      done; \
      rm -rf /tmp/pg15; \
    fi; \
`
