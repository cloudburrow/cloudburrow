#!/bin/sh
# versions.sh: after make install, sets each extension to its version on
# this server's PostgreSQL, as Google's extensions page lists them (#2317):
# google_columnar_engine 10.5 on PostgreSQL 15 and none on 14.
set -eu
ext="$(pg_config --sharedir)/extension"
major="$(pg_config --version | sed 's/^PostgreSQL \([0-9]*\).*/\1/')"
case "$major" in
14)
	rm "$ext"/google_columnar_engine.control "$ext"/google_columnar_engine--*.sql
	;;
15)
	sed -i "s/^default_version = .*/default_version = '10.5'/" "$ext/google_columnar_engine.control"
	mv "$ext/google_columnar_engine--10.6.sql" "$ext/google_columnar_engine--10.5.sql"
	;;
esac
# vector: AlloyDB's pgvector is "0.8.5.google-1" (reference/extensions), and
# ai/measure-vector-query-recall installs "0.8.0.google-3", the first with
# evaluate_query_recall. Both are pgvector 0.8.5 (0.8.0 to 0.8.5's update
# scripts are empty) with vector--0.8.5--0.8.5.google-1.sql's recall
# evaluator; 0.8.5 updates to either's successor.
if [ -f "$ext/vector--0.8.5.sql" ]; then
	sed '/^\\echo/d' "$ext/vector--0.8.5.sql" "$ext/vector--0.8.5--0.8.5.google-1.sql" >"$ext/vector--0.8.5.google-1.sql"
	cp "$ext/vector--0.8.5.google-1.sql" "$ext/vector--0.8.0.google-3.sql"
	printf '%s\n' "-- 0.8.0.google-3 and 0.8.5.google-1 have the same objects (versions.sh)." >"$ext/vector--0.8.0.google-3--0.8.5.google-1.sql"
	sed -i "s/^default_version = .*/default_version = '0.8.5.google-1'/" "$ext/vector.control"
fi
