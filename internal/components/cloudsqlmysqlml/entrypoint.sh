#!/bin/bash
# Cloud SQL for MySQL's Vertex AI integration (#2428) and vector search
# (#2453): the image's entrypoint. It writes the start's SQL: the ML
# functions, always (#2454: with the integration off, CLOUDSQL_ML_GATEWAY
# unset, they stay and a call fails "Failed to connect to remote host:
# Connection refused.", as Google's troubleshooting table gives it), and the
# vector functions made or dropped as cloudsql_vector (CLOUDSQL_VECTOR) is
# on or off. mysqld refuses loadable functions while it initialises a data
# directory (--initialize runs with the grant tables skipped), so a new
# data directory gets that SQL from docker-entrypoint-initdb.d, after its
# initialisation, and an initialised one from --init-file, at every start.
# CloudBurrow's own code (Apache-2.0).
#
# Every MySQL 8.0.36+ server runs this image (#2732), replicas and
# standbys among them, so the start's SQL is its own: out of the binary
# log (no GTID of the server's own, which a replica would hold as an
# errant transaction and a database migration's GTID check would refuse),
# and with super_read_only lifted while it runs and put back as it was (a
# replica persists it on, and mysqld stops when an --init-file statement
# fails).
set -e
start=/etc/cloudsql-ml/start.sql
cat >"$start" <<'SQL'
SET @cloudsql_ml_sro = @@GLOBAL.super_read_only, @cloudsql_ml_ro = @@GLOBAL.read_only;
SET GLOBAL super_read_only = OFF;
SET SESSION sql_log_bin = 0;
SQL
cat /etc/cloudsql-ml/init.sql >>"$start"
mem=${CLOUDSQL_VECTOR_MAX_MEM_SIZE:-1073741824}
case "$mem" in
'' | *[!0-9]*) mem=1073741824 ;;
esac
if [ "${CLOUDSQL_VECTOR:-}" = on ]; then
	# #2463: TOTAL_MEMORY is cloudsql_vector_max_mem_size.
	sed "s/@@CLOUDSQL_VECTOR_MAX_MEM_SIZE@@/$mem/g" /etc/cloudsql-ml/vector-on.sql >>"$start"
else
	cat /etc/cloudsql-ml/vector-off.sql >>"$start"
fi
echo >>"$start"
cat >>"$start" <<'SQL'
SET SESSION sql_log_bin = 1;
SET GLOBAL read_only = @cloudsql_ml_ro;
SET GLOBAL super_read_only = @cloudsql_ml_sro;
SQL
cp "$start" /docker-entrypoint-initdb.d/cloudsql-ml.sql
datadir=/var/lib/mysql
for a in "$@"; do
	case "$a" in
	--datadir=*) datadir="${a#--datadir=}" ;;
	esac
done
if [ "${1:-}" = mysqld ] && [ -d "$datadir/mysql" ]; then
	# mysqld reads --init-file itself, so the file must be one it may
	# read where an AppArmor profile for /usr/sbin/mysqld confines it (a
	# Linux host with MySQL's packages, as CI's runners have: mysqld got
	# "File '/etc/cloudsql-ml/start.sql' not found (OS errno 13 -
	# Permission denied)" there, main run 47593152474). Every such profile
	# lets mysqld read /var/lib/mysql/**, where the physical sync's
	# --init-file is too; the data directory is in it, or is it, and is
	# initialised here, so a file beside it is harmless.
	init=/var/lib/mysql/cloudsql-ml-start.sql
	# mysqld reads only its last --init-file, so one the server is given
	# already (a physically restored replica's accounts, #1570) runs
	# first in the same file.
	theirs=""
	args=()
	for a in "$@"; do
		case "$a" in
		--init-file=*) theirs="${a#--init-file=}" ;;
		*) args+=("$a") ;;
		esac
	done
	if [ -n "$theirs" ] && [ ! -r "$theirs" ]; then
		echo "cloudsql-ml: cannot read $theirs; the ML functions are not made at this start" >&2
	else
		set -- "${args[@]}"
		: >"$init"
		if [ -n "$theirs" ]; then
			cat "$theirs" >>"$init"
			echo >>"$init"
		fi
		cat "$start" >>"$init"
		chmod 0644 "$init"
		set -- "$@" --init-file="$init"
	fi
fi
# #2463: the library's daemon plugin serves the status variable
# Cloudsql_vector_knn_fallback while the flag is on.
if [ "${1:-}" = mysqld ] && [ "${CLOUDSQL_VECTOR:-}" = on ]; then
	set -- "$@" --plugin-load-add=cloudsql_vector.so
	# #2464: the instance's iterative-filtering flags are the global
	# values of the plugin's session variables. "loose-": the data
	# directory's initialisation runs mysqld without the plugin.
	case "${CLOUDSQL_VECTOR_ITERATIVE_FILTERING:-}" in
	on | ON | On) set -- "$@" --loose-cloudsql-vector-iterative-filtering=ON ;;
	esac
	n=${CLOUDSQL_VECTOR_ITERATIVE_FILTERING_MAX_NEIGHBORS:-}
	case "$n" in
	'' | *[!0-9]*) ;;
	*) set -- "$@" --loose-cloudsql-vector-iterative-filtering-max-neighbors="$n" ;;
	esac
fi
exec docker-entrypoint.sh "$@"
