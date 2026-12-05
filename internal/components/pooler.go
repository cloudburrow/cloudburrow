package components

import (
	"sort"
	"strconv"
	"strings"
)

// PgBouncerImage is Cloud SQL's managed connection pooler (#2141):
// PgBouncer 1.26.1 (ISC licence, https://www.pgbouncer.org), in the
// edoburu/pgbouncer image (MIT licence, github.com/edoburu/docker-pgbouncer),
// on Alpine. Google offers no image of a pooler, so a third party's is
// pulled (PROVENANCE.md).
const PgBouncerImage = "edoburu/pgbouncer:v1.26.1-p0@sha256:488422e38cff912895d0d65d8963fcd306e6ac589a724398b6eb8e294e94d624"

// PoolerStatsUser is the pooler's console user that Cloud Monitoring's
// pooling metrics are read as (#2163).
const PoolerStatsUser = "cloudburrow_stats"

// PoolerContainer is the pooler's container and Service port name.
const PoolerContainer = "pooler"

// poolerScript writes PgBouncer's configuration and runs it. Every
// database is the server's on the pod's loopback; a client's password is
// checked against the server's own pg_shadow, read as CloudBurrow's
// management role (CLOUDSQL_ADMIN_USER, with its password, which the
// server asks for as it asks every TCP sign-in, #2208), so a user signs in
// through the pooler with the password it has on the server, SCRAM or MD5. The settings
// come in CLOUDSQL_POOLER_SETTINGS, one name = value per line.
//
// PoolerStatsUser reads SHOW POOLS and SHOW STATS on the pooler's own
// pgbouncer database, for Cloud Monitoring's per_database/conn_pool
// metrics (#2163): it signs in only from the pod's loopback (the API
// server's port-forward, as the server trusts postgres there), and only to
// that database; it is no user of the server's. Every other sign-in is
// md5 against the server's password, SCRAM where the server keeps SCRAM.
const poolerScript = `set -e
d=/tmp/pgbouncer
mkdir -p "$d"
printf '"%s" "-"\n' "${CLOUDSQL_POOLER_STATS_USER}" > "$d/userlist.txt"
if [ -n "${CLOUDSQL_ADMIN_USER:-}" ]; then printf '"%s" "%s"\n' "${CLOUDSQL_ADMIN_USER}" "${CLOUDSQL_ADMIN_PASSWORD}" >> "$d/userlist.txt"; fi
cat > "$d/hba.conf" <<EOF
host pgbouncer ${CLOUDSQL_POOLER_STATS_USER} 127.0.0.1/32 trust
host pgbouncer ${CLOUDSQL_POOLER_STATS_USER} ::1/128 trust
host all ${CLOUDSQL_POOLER_STATS_USER} 0.0.0.0/0 reject
host all ${CLOUDSQL_POOLER_STATS_USER} ::/0 reject
host all all 0.0.0.0/0 md5
host all all ::/0 md5
EOF
cat > "$d/pgbouncer.ini" <<EOF
[databases]
* = host=127.0.0.1 port=5432

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = ${CLOUDSQL_POOLER_PORT}
unix_socket_dir =
auth_type = hba
auth_hba_file = $d/hba.conf
auth_file = $d/userlist.txt
stats_users = ${CLOUDSQL_POOLER_STATS_USER}
auth_user = ${CLOUDSQL_ADMIN_USER:-postgres}
auth_dbname = postgres
auth_query = SELECT usename, passwd FROM pg_catalog.pg_shadow WHERE usename = \$1
${CLOUDSQL_POOLER_SETTINGS}
EOF
exec pgbouncer "$d/pgbouncer.ini"
`

// CloudSQLPooler is the managed connection pooler beside a PostgreSQL
// server, on port, with PgBouncer's settings by name.
func CloudSQLPooler(port int, settings map[string]string) Sidecar {
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		v := settings[k]
		if (k == "ignore_startup_parameters" || k == "stats_users") && v == "" {
			continue
		}
		if k == "stats_users" {
			// The instance's stats users (AlloyDB's stats_users flag,
			// #2386) read the console beside PoolerStatsUser, which the
			// metrics are read as: the line replaces the script's own.
			v = PoolerStatsUser + "," + v
		}
		lines = append(lines, k+" = "+v)
	}
	return Sidecar{Name: PoolerContainer, Image: PgBouncerImage, Port: port,
		Command: []string{"sh", "-c", poolerScript},
		Env: map[string]string{"CLOUDSQL_POOLER_PORT": strconv.Itoa(port), "CLOUDSQL_POOLER_STATS_USER": PoolerStatsUser,
			"CLOUDSQL_POOLER_SETTINGS": strings.Join(lines, "\n")},
		// The image's postgres user (PgBouncer refuses to run as root).
		RunAsUser: 70}
}

// MySQLThreadPoolPort is the pod port of Cloud SQL for MySQL's thread
// pool (#2141), which the instance's Service's 3306 targets.
const MySQLThreadPoolPort = 13306

// MySQLThreadPoolStatusPort is the pod port of the thread pool's figures
// (mysqlpool's StatusHandler), which Cloud Monitoring's
// mysql/conn_pool metrics are read from through the API server's pod
// proxy (#2163); no Service publishes it.
const MySQLThreadPoolStatusPort = 13307

// MySQLThreadPoolContainer is the thread pool's container.
const MySQLThreadPoolContainer = "thread-pool"

// CloudSQLMySQLThreadPool puts Cloud SQL for MySQL's Managed Connection
// Pooling, a thread pool of maxPoolSize threads (internal/mysqlpool, run
// from image, the locally built cloudburrow-storage image), in front of
// b's mysqld on every path to it: the Service's 3306 targets the pool,
// which signs each client in to mysqld on the pod's 3306.
func CloudSQLMySQLThreadPool(b Backend, image string, maxPoolSize int) Backend {
	b.Sidecars = append(append([]Sidecar{}, b.Sidecars...), Sidecar{Name: MySQLThreadPoolContainer, Image: image, PullPolicy: "Never",
		Port: MySQLThreadPoolPort, Unpublished: true,
		Args: []string{"mysql-thread-pool", "--listen", "0.0.0.0:" + strconv.Itoa(MySQLThreadPoolPort),
			"--upstream", "127.0.0.1:" + strconv.Itoa(CloudSQLMySQLPort), "--max-pool-size", strconv.Itoa(maxPoolSize),
			"--status", "0.0.0.0:" + strconv.Itoa(MySQLThreadPoolStatusPort)}})
	b.ServiceTargetPort = MySQLThreadPoolPort
	return b
}

// AlloyDBPoolerPort is AlloyDB's managed connection pooler's port (#2191):
// Google's 6432, which clients connect to directly.
const AlloyDBPoolerPort = 6432

// AlloyDBConnectorPoolerPort is the pool the AlloyDB connectors and the
// Auth Proxy are pooled in: Google keeps them a pool of their own
// (authproxy_pooler_count). Its clients have been authenticated by the
// connectors' server-side proxy (the client certificate, and the token of
// an IAM connection), as Google's is; a built-in user's password is
// checked here as everywhere (#2208), and an IAM connection is signed in
// by the proxy with its role's own password (connectorPoolerHBA).
const AlloyDBConnectorPoolerPort = 6435

// AlloyDBPoolers are the managed connection poolers beside an AlloyDB
// instance's server: PgBouncer on AlloyDBPoolerPort, which checks each
// client's password against the server's (as Cloud SQL's does), and on
// AlloyDBConnectorPoolerPort for the connectors, with the same settings.
func AlloyDBPoolers(settings map[string]string) []Sidecar {
	direct := CloudSQLPooler(AlloyDBPoolerPort, settings)
	direct.Command = []string{"sh", "-c", alloyDBPoolerScript(poolerScript)}
	proxied := CloudSQLPooler(AlloyDBConnectorPoolerPort, settings)
	proxied.Name = PoolerContainer + "-connectors"
	proxied.Command = []string{"sh", "-c", alloyDBPoolerScript(strings.Replace(poolerScript, poolerHBA, connectorPoolerHBA, 1))}
	return []Sidecar{direct, proxied}
}

// AlloyDBPgBouncerAlias is the name an AlloyDB pooler knows the server's
// database pgbouncer by (#2386). PgBouncer keeps the name pgbouncer for
// its console, and no [databases] entry may take it, so the server's
// listeners, which every client of the poolers comes through, send a
// sign-in to pgbouncer here, and the console's rows and the metrics name
// it pgbouncer again (poolstats.ServerDatabase). A server database of
// this name is the one that cannot be reached through a pooler.
const AlloyDBPgBouncerAlias = "cloudburrow_pgbouncer_database"

// alloyDBPoolerScript is script with AlloyDB's differences from Cloud
// SQL's pooler (#2386): the server's pgbouncer database by
// AlloyDBPgBouncerAlias, and no sign-in for a role with the REPLICATION
// attribute, which Google's managed connection pooling does not support
// ("Connections from users with the PostgreSQL REPLICATION role aren't
// supported", docs.cloud.google.com/alloydb/docs/configure-managed-
// connection-pooling, Limitations, re-read 2026-12-02): auth_query finds
// no password for one, so PgBouncer refuses it as it refuses an unknown
// user. A superuser is exempt: CloudBurrow's postgres is a PostgreSQL
// superuser, which has the attribute; Google's postgres is no superuser.
func alloyDBPoolerScript(script string) string {
	script = strings.Replace(script, "* = host=127.0.0.1 port=5432\n",
		"* = host=127.0.0.1 port=5432\n"+AlloyDBPgBouncerAlias+" = host=127.0.0.1 port=5432 dbname=pgbouncer\n", 1)
	return strings.Replace(script, `WHERE usename = \$1`, `WHERE usename = \$1 AND (usesuper OR NOT userepl)`, 1)
}

// poolerHBA is the pooler's hba.conf (poolerScript): trust only for
// PoolerStatsUser on the console from the pod's loopback, md5 for every
// other sign-in.
const poolerHBA = `host pgbouncer ${CLOUDSQL_POOLER_STATS_USER} 127.0.0.1/32 trust
host pgbouncer ${CLOUDSQL_POOLER_STATS_USER} ::1/128 trust
host all ${CLOUDSQL_POOLER_STATS_USER} 0.0.0.0/0 reject
host all ${CLOUDSQL_POOLER_STATS_USER} ::/0 reject
host all all 0.0.0.0/0 md5
host all all ::/0 md5
`

// connectorPoolerHBA is the connectors' pool's: its one client is the
// connectors' server-side proxy, which reaches it through the CLI's
// port-forward, on the pod's loopback, once it has checked the client
// certificate (and an IAM connection's token). Every sign-in there is
// checked by password, as the server checks it (#2208): a built-in user's
// own, an IAM user's its role's, which the proxy sends; every other
// address, another pod's or a VM's, is refused. PoolerStatsUser reads the
// console from the pod's loopback, as on the direct pooler, for AlloyDB's
// database/conn_pool metrics (#2261).
const connectorPoolerHBA = `host pgbouncer ${CLOUDSQL_POOLER_STATS_USER} 127.0.0.1/32 trust
host pgbouncer ${CLOUDSQL_POOLER_STATS_USER} ::1/128 trust
host all ${CLOUDSQL_POOLER_STATS_USER} 0.0.0.0/0 reject
host all ${CLOUDSQL_POOLER_STATS_USER} ::/0 reject
host all all 127.0.0.1/32 md5
host all all ::1/128 md5
host all all 0.0.0.0/0 reject
host all all ::/0 reject
`
