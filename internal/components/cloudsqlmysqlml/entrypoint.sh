#!/bin/bash
# Cloud SQL for MySQL's Vertex AI integration (#2428): the image's
# entrypoint. mysqld refuses loadable functions while it initialises a
# data directory (--initialize runs with the grant tables skipped), so a
# new data directory gets the functions from docker-entrypoint-initdb.d,
# after its initialisation, and an initialised one from --init-file, at
# every start. CloudBurrow's own code (Apache-2.0).
set -e
datadir=/var/lib/mysql
for a in "$@"; do
	case "$a" in
	--datadir=*) datadir="${a#--datadir=}" ;;
	esac
done
if [ "${1:-}" = mysqld ] && [ -d "$datadir/mysql" ]; then
	set -- "$@" --init-file=/etc/cloudsql-ml/init.sql
fi
exec docker-entrypoint.sh "$@"
