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
