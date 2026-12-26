# Cloud SQL

Issue: [#121](https://github.com/cloudburrow/cloudburrow/issues/121) · Added 2026-09-22

**A real PostgreSQL running in CloudBurrow's cluster, and the parts of the Cloud SQL Admin API
that can be served faithfully over it (#1301).**

That distinction is the whole of this page, and it is repeated on the screen itself, because
everything else here emulates a Google API and this does not.

---

## 1. Why this is different from every other backend

Google publishes no Cloud SQL emulator. Checked against the installed gcloud rather than
assumed:

```
$ gcloud emulators --help                 firestore, spanner
$ gcloud components list | grep -i sql    Cloud SQL Proxy v2 — cloud-sql-proxy
```

The only Cloud SQL tool Google ships is the **Auth Proxy**, whose own README describes it as
connecting to *"the private IP of the Cloud SQL instance"* — a real instance in GCP. That is
precisely what CloudBurrow must never require.

So there is nothing of Google's to reuse, and the reuse-first rule in
[ADR-0005](adr/0005-kubernetes-foundation-and-upstream-reuse.md) has nothing to point at. What
runs instead is **the database Cloud SQL runs underneath**: PostgreSQL, in the cluster, at a
stable local address.

It is the only backend here that is not a Google-published component, and
`dependencies.json` records that.

## 2. What you get

| | |
|---|---|
| Server | PostgreSQL **17.11**, `postgres:17-alpine`, digest-pinned |
| Address | `127.0.0.1:9019` on the host (`--port-cloudsql`, moved by `--port-base`), plus `cloudsql.cloudburrow.svc.cluster.local:5432` in the cluster |
| User / database | `cloudburrow` / `cloudburrow` |
| Authentication | **password**, checked on every TCP sign-in — see [section 4](#4-authentication-every-sign-in-is-checked-by-password-2208) |
| Durability | a PersistentVolumeClaim in `--mode persistent`; the only opt-in backend that keeps its data |

```sh
cloudburrow up --services cloudsql
eval "$(cloudburrow env)"      # PGHOST, PGPORT, PGUSER, PGPASSWORD, PGDATABASE, PGSSLMODE, CLOUDBURROW_CLOUDSQL_URL
psql -c 'SELECT 1'             # every setting from the PG* variables
```

The port is fixed (#584), as MySQL's is, so it is the same after every restart and
`cloudburrow env` can export it without asking the running instance: `PGHOST`, `PGPORT`,
`PGUSER`, `PGPASSWORD` and `PGDATABASE`, read by libpq, `psql`, pgx, lib/pq, psycopg and
node-postgres, plus `PGSSLMODE=disable` (the server has no TLS) and the same settings, without
the password, as one connection string in `CLOUDBURROW_CLOUDSQL_URL` (pgx and libpq read
`PGPASSWORD` beside it). `PGPASSWORD` is the `cloudburrow` user's password, generated for the
instance and kept owner-only in `cloudsql-postgres.json` in the instance directory, as MySQL's
is; the server checks it ([section 4](#4-authentication-every-sign-in-is-checked-by-password-2208)).
With `--port-cloudsql 0` the port is
OS-assigned again: `up` prints it and `env` reads it from the running instance, while
`env --offline` leaves the variables out and says so on stderr.

**State snapshots.** `cloudburrow state save` captures every application database with
`pg_dump`, and `state load` replaces them with `pg_restore`. Both run inside the server's pod,
so the host needs no PostgreSQL client (#311). A load drops each database that exists now,
including ones made since the save, and ends the sessions connected to it. See
[compatibility.md](compatibility.md#state-snapshots).

An ordinary driver connects and works. Verified with a plain `psql` client, nothing of
CloudBurrow's involved:

```
CREATE TABLE
INSERT 0 2
 widgets
---------
       2
 PostgreSQL 17.11 on aarch64-unknown-linux-musl
```

## 3. The Cloud SQL Admin API, and what you do not get

**Most of the Cloud SQL Admin API.** Since #1301 CloudBurrow serves `sqladmin` v1 (under
`/v1/`) and v1beta4 (under `/sql/v1beta4/`) on the `sqladmin` port, `9020`
(`--port-sqladmin`), over the servers it runs. `cloudburrow env` exports it as
`CLOUDBURROW_SQLADMIN_ENDPOINT`, and `CLOUDSDK_API_ENDPOINT_OVERRIDES_SQL` for gcloud. What is
served:

- `instances.list` and `instances.get`: one instance per running server, `postgres`
  (`POSTGRES_17`) and `mysql` (`MYSQL_8_4`), in every project, `RUNNABLE`, with a connection
  name `{project}:us-central1:{instance}` and a `PRIMARY` address of `127.0.0.1`. The port is
  `PGPORT` or `MYSQL_PORT`, not 5432 or 3306.
- `databases.*` and `users.*`: `CREATE`, `ALTER` and `DROP` run in the server, and what is
  listed is the server's own catalogue. A user's password is the one the server checks
  ([section 4](#4-authentication-every-sign-in-is-checked-by-password-2208)); a database's encoding cannot be changed after it is created.
- `operations.get` and `operations.list`: every method finishes before it answers, so its
  operation is `DONE`. Errors are the HTTP answer, not an operation that carries them.

```sh
eval "$(cloudburrow env)"
curl -s -H "Authorization: Bearer $(gcloud auth print-access-token)" http://$CLOUDBURROW_SQLADMIN_ENDPOINT/v1/projects/$GOOGLE_CLOUD_PROJECT/instances
```

```go
svc, _ := sqladmin.NewService(ctx,
    option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_SQLADMIN_ENDPOINT")+"/")) // application default credentials: the fixture after cloudburrow env (#3413)
_, err := svc.Databases.Insert(project, "postgres", &sqladmin.Database{Name: "orders"}).Do()
```

What answers 501, saying why: `pointInTimeRestore` and `restoreBackup` with `backupdrBackup` unless the instance runs `--services backupdr` ([backupdr.md](backupdr.md), #1433), SQL Server
versions and `MYSQL_5_7` and `MYSQL_5_6` on a node that cannot run linux/amd64 images, SQL Server's
customer-managed keys (see [Cloud SQL for SQL Server](#cloud-sql-for-sql-server)), BAK and TDE imports and exports on a PostgreSQL or MySQL instance (SQL Server's files; a SQL Server instance imports and exports BAK files, striped and encrypted ones too, and TDE certificates, #1916),
and promoting or switching over to a PostgreSQL read replica upgraded on its own before its primary is upgraded (#1524); read
replicas, high availability and point-in-time recovery on PostgreSQL 9.6 to 11 are served since #1524, with
`recovery.conf` and `pg_ctl promote`. A legacy failover replica
(`failoverReplica`, `failoverTarget`) is 400, as Cloud SQL refuses one since 2025, and so is changing a PostgreSQL
database's charset or collation, which Cloud SQL documents is not set through the API. See
[coverage/sqladmin.md](coverage/sqladmin.md) for every method, and the next section for the
methods #1462 refuses and why.

### The Data API, upgrade pre-checks and the rest of the instance verbs (#1462)

- **`instances.executeSql`** runs statements in the instance's own server, as the payload's
  `user`, connecting with the password held by `passwordSecretVersion` in this instance's
  Secret Manager (start CloudBurrow with `secretmanager` in `--services`; without it the call is
  412 naming the service). As on Cloud SQL the instance needs `settings.dataApiAccess`
  `ALLOW_DATA_API`; the servers `up` runs cannot have it, so create an instance for it. Each
  statement gives one result: its columns, typed by the server, and its rows, a NULL as
  `nullValue`; a statement that returns no rows gives its command tag as `message`. More rows
  than `rowLimit` is 400 unless `partialResultMode` is `ALLOW_PARTIAL_RESULT`, which returns the
  first `rowLimit` rows marked `partialResult`. A statement the database refuses ends the run,
  and its error is the response's `status` (code 3, or 16 when the server refuses the user's
  password); the results before it are returned. The password is checked by the server, as on
  every sign-in (section 4); `autoIamAuthn` is below (#1944).
  `gcloud sql instances execute-sql --user --password-secret-version` works.
- **`instances.preCheckMajorVersionUpgrade`** checks the upgrade `instances.patch` would make
  (section "Database versions and major version upgrades"): the operation's
  `preCheckMajorVersionUpgradeContext.preCheckResponse` has an `ERROR` naming what would refuse
  it, such as read replicas not yet upgraded, and nothing when the upgrade would go ahead. A
  target that is not a newer version of the engine is 400. It does not run `pg_upgrade --check`.
- **`instances.truncateLog`** truncates MySQL's `mysql.general_log` (`MYSQL_GENERAL_TABLE`) or
  `mysql.slow_log` (`MYSQL_SLOW_TABLE`); on PostgreSQL it is 400, as on Cloud SQL.

- **Storage shrink (#1535)**: `projects.instances.getDiskShrinkConfig` answers
  `minimalTargetSizeGb`, measured from the server's databases' size on disk (rounded up to a GB,
  at least 10 GB); `performDiskShrink` sets a created primary's `settings.dataDiskSizeGb` to a
  smaller `targetSizeGb`, no smaller than that; `resetReplicaSize` sets a read replica's to its
  primary's. `dataDiskSizeGb` is recorded as given: the server's volume has no fixed size.
  Through `gcloud sql instances get-storage-shrink-config` and `perform-storage-shrink`, and the
  console's Storage shrink config, Shrink storage and Reset replica size.

Refused with 501, each naming what is missing:

| Methods | Why |
|---|---|
| Entra ID certificates, `acquireSsrsLease`, `releaseSsrsLease` | SQL Server features its SQL Server instances (#1916) do not have: Microsoft's image, SQL authentication only |

### Maintenance (#1524)

An instance behind its version's newest maintenance version is given an event of its own, which moves it to that release (#2432, see [Database versions](#database-versions-and-major-version-upgrades-1381)). Otherwise Google never updates CloudBurrow's servers (each is its version's pinned image), so a maintenance event is scheduled locally instead, standing in for the update Google would schedule. This is **CloudBurrow's own control endpoint, not a Cloud SQL API**:

```
POST http://<sqladmin>/cloudburrow/v1/projects/PROJECT/instances/INSTANCE:scheduleMaintenance
{"startTime": "2026-12-06T03:00:00Z", "scheduleDeadlineTime": "..."}   # both optional
POST http://<sqladmin>/cloudburrow/v1/projects/PROJECT/instances/INSTANCE:cancelMaintenance
```

or the console's **Schedule maintenance (CloudBurrow)** and **Cancel maintenance (CloudBurrow)** on a created instance's page. From then on the event behaves as Google documents it (docs.cloud.google.com/sql/docs/mysql/maintenance and set-maintenance-window, read 2026-11-18):

- `instances.get` reports `scheduledMaintenance` (`startTime`, `canReschedule`, `canDefer`, `scheduleDeadlineTime`). With no `startTime`, the event starts in the first `settings.maintenanceWindow` (day 1 Monday to 7 Sunday, 0 any day; hour UTC) at least a week away, the notice Google gives. The deadline is 28 days after the start, 7 on the `week5` update track.
- `instances.rescheduleMaintenance` (and `gcloud sql reschedule-maintenance`): `IMMEDIATE` starts it now; `NEXT_AVAILABLE_WINDOW` moves it to the next window after its current start; `SPECIFIC_TIME` to `scheduleTime`, no earlier than the current start (gcloud checks this itself: "Must be after original scheduled time") and no later than the deadline. The answer is a `RESCHEDULE_MAINTENANCE` operation. It is 400 with no scheduled event (the instances `up` runs never have one), within 24 hours of the start (`canReschedule` false), or before the current start or past the deadline; the messages for the first two are gcloud's own client-side ones.
- At its start the instance is `MAINTENANCE`, its server restarted (connections dropped) in a `MAINTENANCE` operation, then `RUNNABLE`, with no `scheduledMaintenance`. It is skipped when a deny maintenance period holds the start (a replica's primary's too) or the instance is stopped, and waits while another operation runs.
- `settings.denyMaintenancePeriods` holds at most one period, of 1 to 90 days, `yyyy-mm-dd` or recurring `mm-dd`; `maintenanceWindow` day and hour are checked.
- A deny maintenance period is refused (400) on an instance whose maintenance version is older than 12 months while a newer one is there for it (#2440): "you can't set a deny maintenance period for an instance if its maintenance version is older than 12 months", and "After you update the instance, you can set a deny maintenance period" (postgres/maintenance and set-maintenance-window, read 2026-12-03). The age is the version's `R` date on Cloud SQL's retention clock (`/cloudburrow/v1/clock:advance` moves it). CloudBurrow's release dates are its pinned images' build dates, so a version past its end of life (`POSTGRES_9_6`, `MYSQL_5_6`, ...) on its only, years-old release has no update to receive and is not refused. A patch or update that keeps the instance's period unchanged is taken. UNVERIFIED (re-read 2026-12-03): the refusal's status and wording.
- Maintenance notifications (#2441). "Notifications for maintenance aren't sent out by default"; a user opts in "for all Cloud SQL instances that have maintenance windows in a given project". Here the opted-in users are kept by CloudBurrow's control endpoint (not a Cloud SQL API): `GET /cloudburrow/v1/projects/{project}/maintenanceNotifications` lists them, and `POST` with `{"email": "...", "enabled": true|false}` opts one in or out; they are kept with the instances' state. When Cloud SQL schedules an event on a primary with a maintenance window, or it is rescheduled (not `IMMEDIATE`), each opted-in user gets the email "Upcoming maintenance for your Cloud SQL instance *name*" (Google's title) in the instance's **local mail sink** (the console's Mail page, from `cloudsql-noreply@cloudburrow.localhost`), never anywhere else. None is sent for a read replica, an instance with no maintenance window, or an event in a deny period, as Google documents. UNVERIFIED (re-read 2026-12-03): the sender and the body.
- The other maintenance notifications (#2480): opted-in users are notified of "Upcoming scheduled maintenance", "Started maintenance", "Completed maintenance" and "Canceled maintenance" (postgres/maintenance, read 2026-12-03). "Maintenance started for your Cloud SQL instance *name*" is sent when a primary's event starts (once, though its read replicas are maintained with it), "Maintenance completed ..." when its restart is done (none when it fails), and "Maintenance canceled ..." when a patch puts the scheduled event in a deny maintenance period ("the Cloud SQL instance skips maintenance and sends a notification about canceling the maintenance", set-maintenance-window, read 2026-12-03) or the event is cancelled (CloudBurrow's `:cancelMaintenance`, standing in for Google cancelling it). Each goes only to a primary with a maintenance window, to the local mail sink. UNVERIFIED (re-read 2026-12-03, Google gives only the upcoming title): their subjects and bodies.
- Opting in from the console (#2480): **Settings and utilities > Preferences > Communication** (`/user-preferences/communication`, Google's address) has the row **Cloud SQL, Maintenance window** with **On** and **Off** under **Email**, as Google's "select the radio button under Email to turn it ON". It applies to the current project, per user, and is saved at once. CloudBurrow signs no one in, so the page asks for the user's email address and remembers it in the browser.

UNVERIFIED (re-read 2026-11-18: https://docs.cloud.google.com/sql/docs/mysql/set-maintenance-window and /maintenance give none of them): the errors' wording; `NEXT_AVAILABLE_WINDOW` with no window set moves the event a week; `canDefer` (deprecated) equals `canReschedule`.

### Imports and exports (#1380)

`instances.export` and `instances.import`, and so `gcloud sql export sql|csv` and
`gcloud sql import sql|csv`, write to and read from a `gs://` file in the instance's own
Cloud Storage, so they need `--services storage` beside `cloudsql` or `cloudsql-mysql`;
without it they answer 501. The bucket must exist, and an export to a file that exists
fails its operation, as on Google.

```sh
gcloud sql export sql postgres gs://my-bucket/dump.sql.gz --database=cloudburrow
gcloud sql import sql postgres gs://my-bucket/dump.sql.gz --database=other
gcloud sql export csv mysql gs://my-bucket/rows.csv --database=cloudburrow --query='SELECT * FROM t'
gcloud sql import csv mysql gs://my-bucket/rows.csv --database=cloudburrow --table=t
```

The server's own tools do the work, in its pod: `pg_dump` and `psql`, or `mysqldump` and
`mysql`, for SQL files (gzip when the name ends in `.gz`); `COPY` for PostgreSQL's CSV;
`SELECT ... INTO OUTFILE` and `LOAD DATA INFILE`, through the server's
`secure_file_priv` directory, for MySQL's, with Cloud SQL's default quoting and the
`csvExportOptions`/`csvImportOptions` characters (hex codes, such as `2C`).
`linesTerminatedBy` is MySQL's only, as gcloud documents it ("This flag is only available for
MySQL", re-read 2026-12-02): on PostgreSQL any value but `0A` is 400 (501 before #1524; the
wording is UNVERIFIED, re-read 2026-12-02). A PostgreSQL SQL
export names exactly one database; a MySQL one without databases exports every application
database. An import or export runs in the background, and `operations.cancel` stops it while
it runs; a cancelled MySQL import can leave the rows it
already loaded, as Google warns. BAK and TDE files answer 501 on a PostgreSQL or MySQL instance:
they are SQL Server's, read and written only by a SQL Server server (#1462); a SQL Server instance
imports and exports BAK files (see [Cloud SQL for SQL Server](#cloud-sql-for-sql-server), #1916). The console's instance page
has Export and Import, with the parallel and `masterData` options below.

**Parallel imports and exports (#1421).** `sqlExportOptions.parallel` (with `threads`, 4 when
none is given) writes the directory Cloud SQL documents under the `uri`, which names a folder
and must be empty: `pg_dump -Fd -j <threads>` of the one database named for PostgreSQL
(`toc.dat` and a file per table), MySQL Shell's `util.dumpSchemas` (or `util.dumpTables` with
`tables`) for MySQL (`@.json`, `@.done.json`, per-table `.tsv.zst` chunks). The dump is made in
the server's container and each of its files written as an object under the folder.
`sqlImportOptions.parallel` reads every object under the folder back and restores it:
`pg_restore -j <threads> --no-owner --no-acl`, with `postgresImportOptions.clean` and
`ifExists` as `--clean` and `--if-exists`; `util.loadDump` for MySQL, with `local_infile` on
while it loads and set back after. `threads` without `parallel`, and `clean`/`ifExists`
outside a PostgreSQL parallel import, are 400. `gcloud sql export sql --parallel --threads`
and `gcloud sql import sql --parallel` work.

**`mysqlExportOptions.masterData` (#1421)** is `mysqldump --source-data` (MySQL 8.4's name for
`--master-data`): 1 writes the binary log coordinates as a `CHANGE REPLICATION SOURCE TO`
statement, with `--set-gtid-purged` on where the server has GTIDs (every Cloud SQL server
does; `AUTO` writes none on one without), and 2 writes it as a comment. Any other value, with
`parallel`, or on PostgreSQL, is 400; on a server without binary logging the export fails with
mysqldump's words.

### Client certificates, tiers and flags (#1380)

`sslCerts.insert` (`gcloud sql ssl client-certs create`) signs a client certificate with the
instance's server CA, the one the connectors trust, and returns its private key once;
`list`, `get`, `delete` and `instances.resetSslConfig` (which deletes them all and reissues
the server certificate) are served, and the console's instance page has a Client
certificates tab. `addServerCa` and `rotateServerCa` rotate the server CA the connector path
signs with (connectors pick it up from `connectSettings` on their next dial), and
`listServerCas` lists the active, upcoming and rotated-out CAs; the console shows them, with
Add server CA and Rotate server CA.

An instance created (or patched) with `settings.ipConfiguration.serverCaMode`
`GOOGLE_MANAGED_CAS_CA` (#1614) is signed instead by its region's shared CA hierarchy, a
subordinate CA under a root, which CloudBurrow generates locally and keeps beside the instances'
own CAs, standing in for Google's CAS-hosted ones. `connectSettings` then answers that chain as
`serverCaCert`, the mode, and the instance's DNS name in `dnsNames` (also on the instance as
`dnsName` and `dnsNames`), which the connectors check the server certificate's SAN against.
Its server certificate is rotated rather than its CA: `listServerCertificates` lists the active,
upcoming and previous versions, `addServerCertificate` adds an upcoming one (replacing one never
rotated in), and `rotateServerCertificate` makes the upcoming one, or with `nextVersion` the
previous one, the one the listener presents, as `gcloud sql ssl server-certs create`, `list`,
`rotate` and `rollback` do. `connect.resolve` answers the connect settings of the instance a DNS
name names, in its region. On a `GOOGLE_MANAGED_INTERNAL_CA` instance the server certificate
methods are 400, and on a CAS instance `addServerCa` and `rotateServerCa` are (CloudBurrow's own
messages). The console has Server CA mode on Create instance and Edit instance, and on a CAS
instance's page its server certificates, Add server certificate, Rotate server certificate and
Resolve DNS name. Client certificates are still signed by the instance's own CA.

**Customer-managed CAs (#1834).** `serverCaMode` `CUSTOMER_MANAGED_CAS_CA` with `serverCaPool`
`projects/PROJECT/locations/REGION/caPools/POOL` (`gcloud sql instances create|patch
--server-ca-mode=CUSTOMER_MANAGED_CAS_CA --server-ca-pool=...`, the console's Server CA pool) has a
CA of a pool of this instance's Certificate Authority Service ([privateca.md](privateca.md)) issue
the server certificate, so it needs `privateca` in `--services` (412 otherwise). As
[Google documents](https://docs.cloud.google.com/sql/docs/postgres/customer-managed-ca), Cloud SQL
requests it as a configuration-based certificate with an EC P-384 key and the instance's DNS name in
the subject alternative names: it is a `certificates.create` on the pool, listed among the pool's
certificates (`cloudsql-INSTANCE-...`, Enterprise tier), signed by the pool's first enabled CA. The
listener presents it with the CAs between it and the root, so it verifies to the pool's root
(a subordinate CA under a root of another pool works). `connect.get` answers the mode and the issuing
CA chains as `serverCaCert`, `listServerCertificates` each version's issuing CA in `caCerts`, and
`listServerCas` those chains; `addServerCertificate` has the pool issue an upcoming certificate and
`rotateServerCertificate` (gcloud's `server-certs rotate` and `rollback`) makes it the presented one.
The pool is checked as Google documents, each with its words: the format ("Invalid format for server
CA pool"), its region ("The instance's server CA pool must be in the same region as the instance."),
that it exists (404, "parent resource ... not found") and has an enabled CA ("There are no enabled
CAs in the CaPool"), and the pool's own issuance policy (configuration-based requests and DNS names in
SANs allowed, the key type) through the issuance itself. MySQL 5.7 is 400 ("supported only on MySQL
8.0.30 and later"). Such an instance cannot be patched back to `GOOGLE_MANAGED_INTERNAL_CA` (400);
it moves to `GOOGLE_MANAGED_CAS_CA` with `serverCaPool` `""`, and a pool left set with another mode is
400. Changing the pool issues a certificate from the new one. Not enforced: the service agent
(`service-PROJECT@gcp-sa-cloud-sql.iam.gserviceaccount.com`) and its
`roles/privateca.certificateRequester` on the pool, as no call here is authorized (ADR-0004) and the
pool's IAM policy is stored, not enforced (ADR-0006). `serverCertificateRotationMode`
`AUTOMATIC_ROTATION_DURING_MAINTENANCE` rotates the server certificate in a maintenance run
(§ maintenance, #1524) when the active one expires within 180 days, as Google's authorize-ssl
page says ("automatic server certificate rotation to run during maintenance updates up to 180 days
before expiry", shared CA and customer-managed CA instances only): to the upcoming version
`addServerCertificate` added, or to one issued then; the old one stays listed as the previous
version. A skipped maintenance (a deny period, a stopped instance) rotates nothing, as "If
maintenance is skipped, rotation doesn't happen automatically in that window". UNVERIFIED
(re-read 2026-11-18): that the rotated-out version stays listed and that an upcoming one is used.
Manual rotation is `addServerCertificate` and `rotateServerCertificate`. Disabling the pool's CA later does not revoke the
certificate the server already presents.

The servers are reached through the connector path, so the certificates
are records the servers do not check on a direct connection. `tiers.list` and `flags.list`
answer the lists Google documents for each version served (`POSTGRES_13` to `POSTGRES_18`,
`MYSQL_8_0`, `MYSQL_8_4`, `MYSQL_9_7`, #1381, #2829): a flag lists every served version it
applies to, from the version notes in Google's flag tables.

**`skip_character_set_client_handshake` on MySQL 8.4 (#3047).** Google's flags page lists the
flag for every MySQL version (boolean, `on | off`, default `off`, no version note; re-read
2026-12-16), but mysqld removed the option in 8.3.0, and mysqld 8.4 refuses to start with it.
On 8.4 CloudBurrow never passes it to mysqld; while it is on, the server runs its front
(`internal/mysqlvector`, with `cloudsql_vector` off rewriting nothing) and the front does what
mysqld 8.0 does with the option (`thd_init_client_charset`): once the server has signed a session
in, and again after each `COM_CHANGE_USER`, it gives the session the global
`character_set_client`, `collation_connection` and `character_set_results`, so the character set
a client asks for in its handshake is ignored, and a later `SET NAMES` still applies
(`TestCloudSQLMySQL84SkipCharsetHandshake3047`, through the Auth Proxy and the Go connector).
That Cloud SQL emulates it this way is UNVERIFIED (re-read 2026-12-16, flags page): Google
documents nothing about it beyond the flags page. On 8.0, mysqld takes the option itself, as
before.

### Creating instances (#1330)

`instances.insert`, `patch`, `update`, `delete` and `restart` are served, so
`gcloud sql instances create` and Terraform's `google_sql_database_instance` work. Each
created instance is **a server of its own**: a Deployment in the cluster named
`sqlinst-<name>`, from the same image and the same component code as the server `up` runs
for `--services cloudsql` or `cloudsql-mysql` on the image of its `databaseVersion`, with its
own host tunnel, its own `connectionName` (`{project}:{region}:{name}`), its own server CA,
and an address the connectors reach through 3307.

| Field | What happens |
|---|---|
| `databaseVersion` | `POSTGRES_9_6` to `POSTGRES_18`, `MYSQL_5_6` and `MYSQL_5_7` (#1524, where the node runs linux/amd64), `MYSQL_8_0`, `MYSQL_8_4` or `MYSQL_9_7` (#1381, #1462, #2829): see [Database versions](#database-versions-and-major-version-upgrades-1381). The engine's service must be enabled (412 otherwise). `MYSQL_5_6`, `MYSQL_5_7`, `MYSQL_8_0_*` minor pins and any other `POSTGRES_*` or `MYSQL_*` are 501 saying why; another value is 400. `SQLSERVER_*` (#1916) is 412 FAILED_PRECONDITION until you accept Microsoft's licence, then served where the node runs linux/amd64: see [Cloud SQL for SQL Server](#cloud-sql-for-sql-server). |
| `region` | Recorded and answered, and in the connection name (`us-central1` when left out). Every server runs in the one cluster. |
| `rootPassword` | MySQL's `'root'@'%'` password (empty leaves `root` with none, as Cloud SQL does). `root` is yours: change its password or delete it, as the hashicorp/google provider does after every insert; CloudBurrow manages the instance through an account of its own (see [CloudBurrow's MySQL account](#cloudburrows-mysql-account-1993)). PostgreSQL's `postgres` signs in with it (#2208); with none it cannot sign in until `users.update` gives it a password, as Google documents ("You must set root passwords before you can connect to PostgreSQL instances"). |
| `settings.tier` | Required, recorded and answered. The server is not sized by it. |
| `settings.databaseFlags` | Passed to the server: `-c name=value` to `postgres`, `--name=value` to `mysqld`. A patch that changes them starts the server again with them; a flag the server rejects fails the operation with its words. `cloudsql.*` flags (IAM authentication, Cloud SQL's extensions) are 501. |
| `settings.userLabels`, `deletionProtectionEnabled` | Recorded and answered. `delete` of a protected instance is 400, as on Cloud SQL. |
| `diskEncryptionConfiguration` | A customer-managed encryption key: see [Customer-managed encryption keys](#customer-managed-encryption-keys-1538). |
| Every other field | Applied, recorded, ignored as output only, or refused by name: see [Request fields](#request-fields-1538). |
| `masterInstanceName` | A read replica: see [Read replicas](#read-replicas-1330). |
| `settings.activationPolicy` | `NEVER` stops the instance and `ALWAYS` starts it (#1875), as `gcloud sql instances patch --activation-policy=never` / `always` and the console's **Stop** / **Start** do ([start-stop-restart-instance](https://docs.cloud.google.com/sql/docs/mysql/start-stop-restart-instance)). Each is an `UPDATE` operation. A stopped instance's server is scaled to no pods (a `REGIONAL` instance's standby too), its tunnel closed and its volume kept: connections fail, and the data is there when it starts again. The API answers it `RUNNABLE` with `activationPolicy` `NEVER` ("The instance is running, or has been stopped by owner"; gcloud shows it `STOPPED`). What its server would have to serve (users, databases, `restart`, exports and imports, `backupRuns.insert`, `executeSql`, a new read replica of it, a major version upgrade, ...) is 400 "Invalid request since instance is not running."; its record (get, patch, delete, certificates, backup records) is served. An instance created with `NEVER` is initialised, then stopped. `NEVER` on a read replica is 400 ("NEVER is not supported for read replica instances"); `ON_DEMAND`, deprecated, is 400. |
| `settings.passwordValidationPolicy` | Applied (#1876): see [Password policy](#password-policy-1876). |
| `settings.availabilityType` | `ZONAL` (the default) or `REGIONAL`, a high-availability instance with a synchronous standby: see [High availability](#high-availability-1408). Another value is 400. |
| `replicaConfiguration.failoverTarget`, `failoverReplica` | 400, as Cloud SQL answers (#1462): the legacy high-availability configuration, deprecated for every instance on 2025-01-13, with which "you can't create instances" ([configure-legacy-ha](https://docs.cloud.google.com/sql/docs/mysql/configure-legacy-ha)). `REGIONAL` is high availability. |

The operation `insert` returns is `RUNNING` until the server serves through its tunnel, then
`DONE` (or `DONE` with the server's error, and the instance `FAILED`). `delete` removes the
server, its Service and its volume. `restart` restarts its pod.

#### CloudBurrow's MySQL account (#1993)

Cloud SQL manages a MySQL instance through system accounts of its own (`root@localhost`,
`root@127.0.0.1` and `root@::1` are "used to provide the managed database service";
[users](https://docs.cloud.google.com/sql/docs/mysql/users)), which "you can't delete,
modify, or assign database roles to", and which gcloud and the console cannot display. Its
`'root'@'%'` is the user's, and may be deleted. A created MySQL instance here is the same:

- CloudBurrow signs in as **`cloudsqladmin`**, at `localhost`, `127.0.0.1` and `::1` only, with
  every privilege and CloudBurrow's management password (#2208): generated for the CloudBurrow
  instance, kept owner-only in `cloudsql-postgres.json` in its directory, and known to no user, so
  no user signs in as it through the tunnel (before #2208 it had `rootPassword`; each server's
  next start gives it the new one, and until then CloudBurrow signs in with the old). The Admin
  API (through the instance's tunnel, a `kubectl port-forward` that arrives from the pod's
  loopback) and every script in the server's container (backups, exports and imports,
  point-in-time recovery, replicas, the standby, major version upgrades) use it. It is a name of
  its own, not `root` at a loopback host: MySQL matches the most specific host first, so a
  `root@127.0.0.1` would take every `root` sign-in through the tunnel, and refuse the password
  `users.update` gave `'root'@'%'`.
- It is made, with the binary log off, each time each server starts: the primary, a read
  replica (its `super_read_only` lifted meanwhile), the standby, and a physically restored copy
  (in its `--init-file`). An instance created before #1993 gets it at its next start (the next
  `up`, or a stop and start); until then CloudBurrow signs in as `root`, which it could not
  delete.
- `users.list` and `users.get` leave out `cloudsqladmin`, `root` at the loopback hosts,
  `cloudsqlreplica` and `cloudsqlstandby`; `users.insert` of one of their names is 400.
- `users.delete` of `'root'@'%'` succeeds, and the instance keeps working: `TestCloudSQLMySQLRootDeleted`
  deletes it and runs an export, an import, a backup and its restore, a clone and a restart,
  and `TestBackupDRRestoreToANewInstance`'s Terraform MySQL subtest applies a
  `google_sql_database_instance`, whose provider deletes it. A major version upgrade and a new
  standby keep it deleted.

`up`'s own MySQL server (`--services cloudsql-mysql`) is still reached as `root`, which
`users.delete` refuses there, with its `cloudburrow` user.

### Password policy (#1876)

`settings.passwordValidationPolicy` is taken on `insert`, `patch` and `update` and answered as
set; a `patch` of some of its fields keeps the others, as `gcloud sql instances patch
--password-policy-*` sends only the flags given. As Google documents
([built-in-authentication](https://docs.cloud.google.com/sql/docs/postgres/built-in-authentication)),
it acts only once `enablePasswordPolicy` is set; then `users.insert` and `users.update` refuse
with 400 a password that is shorter than `minLength`, lacks one of `COMPLEXITY_DEFAULT`'s
lowercase, uppercase, numeric and non-alphanumeric characters, contains the user's name
(`disallowUsernameSubstring`, case-insensitive), is one of the user's last `reuseInterval`
passwords, or (PostgreSQL) changes a password set less than `passwordChangeInterval` ago.
Refused with 400: `reuseInterval` outside 0 to 100, or above 0 on `MYSQL_5_7` (8.0 and later
only); `passwordChangeInterval` on MySQL ("only supported for PostgreSQL") or not a duration;
another `complexity`. The previous passwords are kept only as SHA-256 hashes in the instance's
record. Not as Google: a password set in SQL (`ALTER USER`, `ALTER ROLE ... PASSWORD`) is not
checked, as the policy is the Admin API's here, not a server plugin; the 400's wording is
CloudBurrow's (Google documents none). A user's own `passwordPolicy` is the next section.

### A user's own password policy and dual passwords (#2009)

`users.insert` and `users.update` take `User.passwordPolicy`
([built-in-authentication](https://docs.cloud.google.com/sql/docs/mysql/built-in-authentication);
`gcloud sql users set-password-policy`), and `users.get` and `list` answer it with its `status`.
An update sends only the fields given; the others stay, and any update of the policy unlocks the
user, as the Users page's Unlock does (the console's Unlock sends the policy unchanged). Each part
is the server's own:

- **MySQL 8.0 and later**: `allowedFailedAttempts` with `enableFailedAttemptsCheck` is the account's
  `FAILED_LOGIN_ATTEMPTS n PASSWORD_LOCK_TIME UNBOUNDED`, so MySQL itself refuses the account,
  even with its right password, after n failed sign-ins in a row, until it is unlocked;
  `status.locked` is read from the server's error log (`performance_schema.error_log`, MySQL's
  `MY-013525` refusals since the last unlock and the server's start; the policy turns on
  `log_error_verbosity` 3, which logs them), as MySQL keeps the lock in memory only.
  `passwordExpirationDuration` is `PASSWORD EXPIRE INTERVAL` in whole days, rounded up (MySQL counts
  days, 1 to 65535), with `status.passwordExpirationTime` from `password_last_changed`;
  `enablePasswordVerification` is `PASSWORD REQUIRE CURRENT`. MySQL 5.7 takes only the expiration;
  5.6 none (400).
- **PostgreSQL**: `passwordExpirationDuration` is the role's `VALID UNTIL`, set again from each
  password change, and `status.passwordExpirationTime` is it. A role with a policy is a member of
  `cloudsqlpasswordpolicy`, which `pg_hba.conf` holds to its password (`md5`), so the server checks
  the password and its expiry, as it checks every user's (section 4).
  `enablePasswordVerification` is 400 ("supported only for MySQL").
- **PostgreSQL's lock after failed attempts** (#2014): `allowedFailedAttempts` with
  `enableFailedAttemptsCheck` locks the role once its password has been tried incorrectly that many
  times in a row: it loses its login privilege (`NOLOGIN`), which is what `status.locked` reports
  ("If true, user does not have login privileges"), so even its right password is then refused
  (`role "NAME" is not permitted to log in`). PostgreSQL does not count failed sign-ins itself; its
  log says each one (`password authentication failed for user`), on the server container's stderr,
  which CloudBurrow follows through the cluster (`kubectl logs --follow`) while a role of that
  server has the lock. The count is kept in the role's setting `cloudsql.failed_sign_ins`, and a
  sign-in that passes forgets it (the policy turns `log_connections` on, through `ALTER SYSTEM`, for
  its `connection authorized` lines; a `log_connections` database flag of `off` keeps the count
  running across sign-ins). A `users.update` of the policy (the Users page's Unlock), a new
  password, or `ALTER USER NAME WITH LOGIN`, as Google documents, unlocks it. The count runs on a
  primary only (a replica's users are its primary's), and only while CloudBurrow runs: a failed
  sign-in while it is stopped is not counted.

`users.update` with `dualPasswordType` `DUAL_PASSWORD` and a password is MySQL's Retain current
password (`ALTER USER ... RETAIN CURRENT PASSWORD`, `gcloud sql users set-password
--retain-password`): the old and the new password both sign in, and `users.get` answers
`dualPasswordType` `DUAL_PASSWORD`; `NO_DUAL_PASSWORD` without a password discards the old one
(`DISCARD OLD PASSWORD`, `--discard-dual-password`), and with one sets it and discards the old.
`DUAL_PASSWORD` without a password, on `users.insert`, on PostgreSQL or before MySQL 8.0 is 400.
Tested by `TestCloudSQLUserPasswordPolicy` (compat) and, in the console (Add user account's Set user
password policy; a user's Change password with Retain current password, Set password policy,
Unlock and Discard old password; the Users list's Password status), by
`TestCloudSQLConsoleUserPasswordPolicyAndRetainedPassword` (browser). Not as Google: a policy set
in SQL is read back but a lock set by `ACCOUNT LOCK` is not reported; the 400s' wording is
CloudBurrow's.

### Request fields (#1538)

Every settable field of the request bodies served, `DatabaseInstance` and its `Settings`, `User`,
`Database`, `BackupRun`, `Backup` and `SslCertsInsertRequest`, is one of four things, never accepted
and dropped: **applied** (it changes what the server does or answers), **recorded** (stored and
answered as sent, with nothing behind it), **ignored** (output only, as Cloud SQL ignores it in a
request), or **refused** with 400 or 501 naming it. A field the discovery document does not have is
400. `TestSQLFieldTablesMatchTheDiscoveryDocument` checks the lists in
`internal/service/sqladmin/fields.go` against the pinned discovery document, and
`TestSQLFieldsNeverSilentlyDropped` sends each one.

| Field | What happens |
|---|---|
| `settings.settingsVersion` | On `patch` and `update`, a value that is not the instance's is 412, Cloud SQL's guard against a concurrent change. |
| `settings.retainBackupsOnDelete` | `true` keeps the instance's backups after `delete` (they stay listed by `Backups.ListBackups`); otherwise only a `FINAL` one is kept. |
| `settings.finalBackupConfig` | `enabled` makes a `delete` without `enableFinalBackup` take a `FINAL` backup, kept `retentionDays` (30 when not given). |
| `settings.databaseReplicationEnabled` | A read replica's replication state, set by `stopReplica` and `startReplica`; a different value in a patch is 400 naming those methods, and `true` on a primary is 400. |
| `settings.dataApiAccess`, `edition`, `dataDiskSizeGb`, `backupConfiguration`, `activationPolicy`, `availabilityType`, `passwordValidationPolicy` | Applied: see the sections on the Data API, point-in-time recovery, storage shrink, backups, creating instances (stop and start), high availability and the password policy. |
| `settings.ipConfiguration` | Recorded (authorized networks, `ipv4Enabled`, `sslMode`, private network). `serverCaMode` `GOOGLE_MANAGED_INTERNAL_CA` and `GOOGLE_MANAGED_CAS_CA` are served (#1614), and `CUSTOMER_MANAGED_CAS_CA` with `serverCaPool` (#1834, below); `serverCertificateRotationMode` is checked and recorded. A patch whose `ipConfiguration` names none of the three keeps them. |
| `settings.maintenanceWindow`, `denyMaintenancePeriods`, `autoUpgradeEnabled`, `insightsConfig`, `performanceCaptureConfig`, `dataCacheConfig`, `dataDiskType`, `dataDiskProvisionedIops`, `dataDiskProvisionedThroughput`, `storageAutoResize`, `storageAutoResizeLimit`, `locationPreference`, `pricingPlan`, `replicationType`, `replicationLagMaxSeconds`, `crashSafeReplicationEnabled`, `acceleratedReplicaMode`, `enableDataplexIntegration`, `authorizedGaeApplications` | Recorded and answered. They describe the machine, maintenance and monitoring Cloud SQL would give the instance; nothing here acts on them. |
| `settings.connectorEnforcement` | Applied (#1524), as Google documents it ("With connector enforcement, Cloud SQL rejects direct connections to the database", [language-connectors](https://docs.cloud.google.com/sql/docs/mysql/language-connectors), re-read 2026-12-01). With `REQUIRED` a direct connection is refused on every path a client has: the instance's host tunnel and its pooler's are gated listeners that close each connection while it is required, and the server's pod takes connections only from instance servers' pods (a NetworkPolicy), so a VM's or a pod's connection to its private IP or a Private Service Connect endpoint is refused too. The connectors (Go, Java, Python, the Auth Proxy, `gcloud sql connect`), the Admin API, Cloud SQL Studio, imports and exports, the standby and the read replicas reach the server behind the gate. `NOT_REQUIRED` (the default) takes the gate and the policy away; a connection made before `REQUIRED` is kept (Google does not say it is dropped). Another value is 400, as the API's enum decoding answers. As Google documents (replication page, re-read 2026-12-01), an instance that requires the connectors and has no private services access (`ipConfiguration.privateNetwork`) cannot have read replicas: a replica of it is 400, and so is `REQUIRED` on such an instance with replicas (the wording is UNVERIFIED (re-read 2026-12-01): Google documents the limit, not its error). `TestCloudSQLConnectorEnforcementAndReplica1524`, `TestGcloudSQLConnectorEnforcement1524`, `TestTerraformSQLConnectorEnforcement1524`. |
| `settings.connectionPoolConfig` | Managed connection pooling (#2141): see [Managed connection pooling](#managed-connection-pooling). |
| `settings.enableGoogleMlIntegration` | Applied on PostgreSQL 12 and later (#2420), as [integrate-cloud-sql-with-vertex-ai](https://docs.cloud.google.com/sql/docs/postgres/integrate-cloud-sql-with-vertex-ai) gives it (read 2026-12-03): the server runs an image with `google_ml_integration` 1.4.3 and 1.4.2 (CloudBurrow's: the core of AlloyDB's #2285 cut down to Cloud SQL's documented 1.4.x surface (#2429), under Cloud SQL's names, `cloudsql_service_agent_iam`, `cloudsqlsuperuser`; `CREATE EXTENSION google_ml_integration VERSION '1.4.2'` and `ALTER EXTENSION ... UPDATE TO '1.4.3'` work), and enabling or disabling it restarts the server. Disabled, the server keeps running from that image (as does every PostgreSQL 12+ server, #2556), so the extension stays and its calls fail "Failed to connect to remote host: Connection refused.", Google's troubleshooting answer. The console's Create instance and Edit have Enable Vertex AI integrations (#2429). Its calls (`embedding`, `ml_predict_row`, `google_ml.embedding`, `google_ml.predict_row`, models registered with `google_ml.create_model` (`model_type` `text_embedding` or `generic`; `google_ml.embedding(model_id => ..., contents => ...)`), which needs `google_ml_integration.enable_model_support` on) go to a model gateway this instance serves, which answers Vertex AI's models from the local Agent Platform endpoint, calls custom endpoints only on this machine or a private network, and never calls Google. The Agent Platform is called as the instance's service account, `serviceAccountEmailAddress` in `gcloud sql instances describe` (#3413, MySQL alike): with `--iam-enforcement on` grant it `roles/aiplatform.user`, as Google's setup does. With `cloudsql.enable_google_ml_integration` off every call is refused ("Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration' is off."). Before PostgreSQL 12 it is 400 "Google ML integration API is supported only on Postgres version 12 or above.", on `db-f1-micro` and `db-g1-small` 400 "Google ML Integration API is not supported on shared core instance."; on SQL Server 501. `TestCloudSQLGoogleMLIntegration2420`, `TestCloudSQLGoogleMLIntegrationPostgres12_2429` (PostgreSQL 12). A server never starts without its image (#3342, PostgreSQL and MySQL alike): the image is built on this machine the first time a server of that version starts, and a build that fails fails the server's start, and the operation, with `UNAVAILABLE` and the build's output, and the next start builds again (before, it was only logged and the server ran without the extension, whose `CREATE EXTENSION` then answered "not available"); with `CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES` set a version's image is never built (`go run ./tools/cloudsqlmlimages` builds it ahead, as CI does) and one not in Docker is `FAILED_PRECONDITION` naming the variable. **MySQL** (#2428), as [MySQL's integrate-cloud-sql-with-vertex-ai](https://docs.cloud.google.com/sql/docs/mysql/integrate-cloud-sql-with-vertex-ai) and [invoke-online-predictions](https://docs.cloud.google.com/sql/docs/mysql/invoke-online-predictions) give it (read 2026-12-03): on MySQL 8.0.36 and later (`MYSQL_8_0`, which is 8.0.46 here, `MYSQL_8_0_36` on, `MYSQL_8_4`) the server runs its version's official image with a loadable function of CloudBurrow's own (`cloudsql_ml.so`, written without MySQL's headers, so no GPL code) and the stored functions `mysql.ml_embedding(model_id, content)` (the embedding as float32 values, little-endian, the binary Cloud SQL's vector columns store) and `mysql.ml_predict_row(model, request)` (the response's JSON), made at each start; a user needs `EXECUTE` on them (MySQL's own "execute command denied to user ... for routine 'mysql.ml_embedding'"). A model is a bare model ID, `publishers/...`, `endpoints/...` (the instance's project and region) or `projects/...`; the call goes to the same model gateway, which answers from the local Agent Platform endpoint. With `cloudsql.enable_google_ml_integration` off (the gateway's flag, never given to mysqld) a call is refused, ER 1644 (HY000), "Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration' is off." (`ml_embedding` in the same words). With `settings.enableGoogleMlIntegration` turned off (#2454) the server keeps running from that image, without the gateway, as does every MySQL 8.0.36+ server that never had it (#2732, replicas and standbys too: the start's SQL is kept out of the binary log, so it adds no GTID of the server's own, and lifts `super_read_only` while it runs), so the functions stay and a call fails "Failed to connect to remote host: Connection refused.", Google's troubleshooting answer. A model in another region than the instance's is refused "Cloud SQL attempts to send a request to Vertex AI. However, the instance is in the us-central1 region, but the Vertex AI endpoint is in the europe-west4 region. Make sure the instance and endpoint are in the same region.", and a Google base model's 1,501st call in a minute, per project, region and model, "Quota exceeded for aiplatform.googleapis.com/online_prediction_requests_per_base_model with base model: text-embedding-005." (the troubleshooting table's limit, re-read 2026-12-12). Before 8.0.36 (5.6, 5.7, `MYSQL_8_0_18` to `MYSQL_8_0_35`) it is 400 "Google ML integration API is supported only on MySQL version 8.0.36 or above.", on a shared core 400 "Google ML Integration API is not supported on shared core instance. Please upsize your machine type.". `TestCloudSQLMySQLMLIntegration2428` (8.0), `TestCloudSQLMySQLMLIntegration84_2454` (8.4) and `TestCloudSQLMySQLMLEveryServer2732` (a fresh 8.0 server without the setting and its read replica, restarted), in CI's alloydbai shard, where the local endpoint serves embeddings and `mysql.ml_embedding`'s vector is checked against the official PredictionClient's. |
| `cloudsql_vector` (MySQL vector search) | Applied on MySQL 8.0.36 and later (#2453), as [enable-vector-search](https://docs.cloud.google.com/sql/docs/mysql/enable-vector-search), [work-with-vectors](https://docs.cloud.google.com/sql/docs/mysql/work-with-vectors) and [functions](https://docs.cloud.google.com/sql/docs/mysql/functions) give it (read 2026-12-03); refused before 8.0.36. It is Cloud SQL's flag, never mysqld's: turning it on or off restarts the server on the image #2428 builds, which makes the loadable functions `string_to_vector`, `vector_to_string`, `vector_distance` (l2_squared by default, `'distance_measure=cosine|dot_product|l2_squared'`), `cosine_distance` (1 − cos), `dot_product`, `l2_squared_distance` and `approx_distance` (`distance_measure` required, `num_leaves_to_search` taken) at each start with it on, and drops them with it off (CloudBurrow's C in `internal/components/cloudsqlmysqlml/cloudsql_vector.c`, no MySQL headers). Vectors are float32, little-endian, 4 bytes a dimension, as Cloud SQL 8.0/8.4 stores them in `VARBINARY`. Stock mysqld does not parse `VECTOR(n) USING VARBINARY`, so a front in the server's pod (#2545, `cloudburrow-storage mysql-vector-front`, `internal/mysqlvector`), which the instance's Service targets in front of mysqld (and of the thread pool, #2141), rewrites it to `VARBINARY(4n) CONSTRAINT <table>_cloudsql_vector CHECK (octet_length(col) = 4n) ... COMMENT 'cloudsql_vector VECTOR(n) USING VARBINARY'` (Google: "adds a special `COMMENT` annotation and `CONSTRAINT` rule to the column", [vector-search](https://docs.cloud.google.com/sql/docs/mysql/vector-search), re-read 2026-12-12), so `SHOW CREATE TABLE` shows `varbinary(4n) ... COMMENT '...'` and the `CONSTRAINT` (#2460). The `COMMENT` goes last in the column's definition, so a user's own `COMMENT` there does not replace it (mysqld keeps a column's last), and `ALTER TABLE ... DROP CHECK|DROP CONSTRAINT|ALTER CHECK` of the constraint is refused with 1235 ("You can't modify or delete the comment or constraint"); the comment's text and the refusal's code and wording are CloudBurrow's (UNVERIFIED, re-read 2026-12-12: Google gives none). An `ALTER TABLE ... MODIFY` or `CHANGE` of a table whose name has a vector column (#2716) goes to the server's `mysql.cloudsql_vector_alter`, which runs it first on an empty `CREATE TABLE ... LIKE` copy and refuses it with 1235 when a vector column the copy keeps lost its `COMMENT` or changed its type, so the table is left as it was, with or without a vector index; restating the column as it is, and changing another column, run (`TestCloudSQLMySQLVectorModifyAndSnapshot2716`); dropping the column is mysqld's to decide (Google documents no rule). The front does all this on every path to the server, as Google documents the syntax for the server and names no path it is limited to: the connectors and the Auth Proxy, Cloud SQL Studio and the Data API, direct connections to the public IP's tunnel, a VM's to the private IP and Private Service Connect endpoints. It reads the MySQL protocol: TLS (it ends TLS on each side, with a certificate of its own made at start, as mysqld's own is), the compressed protocol (zlib and zstd: it takes the compression off and puts it back on, so the session keeps the compression its client asked for), `COM_QUERY` with query attributes (with values), `COM_STMT_PREPARE` (what the statement does on success, such as a vector index's triggers, happens when `COM_STMT_EXECUTE` runs it), and SQL's `PREPARE name FROM '...'` and `EXECUTE name`. mysqld sees each session as from the pod's own address, as with the thread pool. Its own management connection (the index triggers below) is the instance's admin account's. `TestCloudSQLMySQLVectorPrivateIPFromAVM2545` (the standard Go driver on a VM, to the private IP: plain, compressed, TLS, TLS and compressed, text and prepared), `TestCloudSQLMySQLVectorMySQLClient2545` (MySQL 8.4's mysql client through the Auth Proxy with zstd, zlib and query attributes) `TestCloudSQLMySQLVectorStudioThroughThePage2545` (Studio, as a user users.insert made) and `TestCloudSQLMySQLVectorRunSQLAndTerminalThroughThePage2545` (the instance page's Run SQL (Data API), and the console terminal's `gcloud sql instances execute-sql`: the terminal's Cloud SDK image has no MySQL client, so its SQL reaches the server through the Data API). It refuses more than 16,000 dimensions (1074) and two vector columns in one statement. Vector indexes (#2460, [create-manage-vector-indexes](https://docs.cloud.google.com/sql/docs/mysql/create-manage-vector-indexes) and [vector-search](https://docs.cloud.google.com/sql/docs/mysql/vector-search), read 2026-12-03): the front checks `CREATE VECTOR INDEX` and `ALTER TABLE ... ADD VECTOR INDEX` (`USING SCANN`, `QUANTIZER = SQ8`, a required `DISTANCE_MEASURE`, `NUM_LEAVES`) and turns them into the server's `mysql.cloudsql_vector_create_index`, which refuses fewer than 1,000 non-NULL embeddings, `NUM_LEAVES` above that count, a second vector index on the table, a missing primary key or one of BIT, BINARY, VARBINARY, JSON, BLOB, TEXT or spatial type, and non-InnoDB or partitioned tables; the table is read-only while the index is added (`LOCK=SHARED`). The index is a real secondary index (a 4-byte prefix), so `SHOW INDEX` lists it and `DROP INDEX` drops it. `approx_distance` searches every leaf, exactly (`NUM_LEAVES_TO_SEARCH` = `NUM_LEAVES`; UNVERIFIED, re-read 2026-12-03, that Cloud SQL's SCANN recall gives the same rows). `information_schema.innodb_vector_indexes` and `innodb_all_vector_indexes` are the server's views with Google's columns (the front names them); as [create-manage-vector-indexes](https://docs.cloud.google.com/sql/docs/mysql/create-manage-vector-indexes) gives it (re-read 2026-12-12), `innodb_vector_indexes` "lists all the vector indexes that are opened in the memory after restart" and `innodb_all_vector_indexes` every one "even if they aren't opened in the memory yet" (#2463): an index opens when it is built, searched (ANN) or changed (a counted mutation), a restart closes them all, a rename keeps an open index open, and when the open indexes' `TREE_MEMORY` is above `cloudsql_vector_max_mem_size` the least recently used other ones close ("inactive indexes are unloaded to make room for other requests"; that a mutation opens an index, and the eviction order, are UNVERIFIED, re-read 2026-12-12; eviction is not reached by a test, as the smallest limit is 1 GiB); `QUERIES` counts the ANN searches since the server's start (#2463) and `MUTATIONS` the rows inserted, updated or deleted that the index sees, per row (#2470: a stored procedure cannot create triggers, so once the server answers a vector index's creation OK, the front gives the table `AFTER INSERT`/`UPDATE`/`DELETE` triggers, named `cloudsql_vector_mutations_<hash>_i|u|d`, as the admin user, before it passes the OK on; an update counts when it changes the embedding, a row with a NULL embedding never; per row rather than per statement, and the triggers SHOW TRIGGERS lists, UNVERIFIED, re-read 2026-12-03). The triggers follow the indexes (#2475): each time the server starts with `cloudsql_vector` on, an index without its triggers (made before they existed, or by a session that bypassed the front before #2545) gets them and a trigger no index has is dropped, and the front does the same before it passes on the OK of a `DROP INDEX` or an `ALTER TABLE`, so the triggers go with their index. A renamed table keeps its index (#2506): [vector-search](https://docs.cloud.google.com/sql/docs/mysql/vector-search)'s "Unsupported DDL operations on tables with vector indexes" (read 2026-12-03) refuses only `ALTER TABLE` needing the copy algorithm or a rebuild, a primary key's drop or change, and a move to a general tablespace (#2464 refuses them), and a rename is none of these. Each index's InnoDB `INDEX_ID`, which a rename keeps, is recorded in `mysql.cloudsql_vector_index_ids`; after `RENAME TABLE` or `ALTER TABLE ... RENAME` (into another schema too, and a swap of two indexed tables), and at each server start, the index's metadata, `INDEX_CONFIG`, `QUERIES` and `MUTATIONS` move to the new name and its triggers are made again for it. mysqld refuses to move a table with triggers into another schema (MySQL 1435), so the front drops the triggers of the tables a rename names before sending it, and the reply, OK or error, has them made again. That Google keeps `QUERIES` and `MUTATIONS` across a rename, and the index across a move into another schema, is UNVERIFIED (re-read 2026-12-03: Google documents neither). `innodb_all_vector_indexes` (#2471) has Google's own columns: `id` (`innodb_indexes.index_id`), `table_id` (`innodb_tables.table_id`), `sub_table_id` (0: CloudBurrow keeps no sub table), `state` (`INDEX_READY_TO_USE`), `corrupted` (0) and `config`, a JSON object of `INDEX_TYPE`, `QUANTIZER`, `DISTANCE_MEASURE`, `NUM_LEAVES`, `NUM_LEAVES_TO_SEARCH` and `DIMENSION`, each `{"value": ..., "source": "C"|"G"|"D"}` with Google's markers (user-specified, generated, static default; the keys and shape are CloudBurrow's, UNVERIFIED, re-read 2026-12-03: Google names none); `TREE_MEMORY` is the documented `num_leaves * dimensions * 4 * 2`, and the default `NUM_LEAVES` is the square root of the row count (UNVERIFIED, re-read 2026-12-03: Google documents none). A vector column's CHECK is named `<table>_cloudsql_vector`, so a second vector column in a later statement is MySQL's 3822; generated and partitioned vector columns are refused. `cloudsql_vector_max_mem_size` (1073741824 to half of `innodb_buffer_pool_size` when that flag is set), `cloudsql_vector_iterative_filtering` and `cloudsql_vector_iterative_filtering_max_neighbors` (10 to 1000) are taken with the flags page's ranges on 8.0.36 and later. `cloudsql_vector_iterative_filtering` and `cloudsql_vector_iterative_filtering_max_neighbors` are also session variables (#2464, [search-filter-vector-embeddings](https://docs.cloud.google.com/sql/docs/mysql/search-filter-vector-embeddings), read 2026-12-05): `cloudsql_vector.so`'s daemon plugin, named `cloudsql_vector`, declares them, so `SET SESSION cloudsql_vector_iterative_filtering=on` and `SET cloudsql_vector_iterative_filtering_max_neighbors=600` work (off and 500 by default, 10 to 1000, MySQL's own truncation and error 1231 outside that) and the instance's flags are their global values (`--cloudsql-vector-iterative-filtering...` at the server's start, so a change restarts it, as every flag change does here). They change no result: no index memory is held and an exact filtered search returns every match up to `LIMIT`, which iterative filtering approaches (UNVERIFIED, re-read 2026-12-05). The DDL a table with a vector index refuses (#2464, [vector-search](https://docs.cloud.google.com/sql/docs/mysql/vector-search), read 2026-12-05: `ALTER TABLE` needing the copy algorithm or a rebuild, dropping or changing the primary key, moving the table to a general tablespace, adding a constraint to the primary key) is refused with MySQL's error 1846, and the table is left as it was: the front sends an `ALTER TABLE`, `CREATE INDEX ... ON` or `DROP INDEX ... ON` of a table whose name a vector index's table has as the server's `mysql.cloudsql_vector_alter`, which runs the statement first on an empty `CREATE TABLE ... LIKE` copy and refuses it when InnoDB gave the copy a new `TABLE_ID` (a copy or a rebuild), its primary key's columns changed (a rename of one too), it moved to a general tablespace, or it gained a CHECK or FOREIGN KEY constraint naming a primary key column; otherwise it runs the statement as the caller (`SQL SECURITY INVOKER`). Instant and in-place changes (adding or dropping a column, a secondary index, `RENAME COLUMN` of another column) run (`TestCloudSQLMySQLVectorIndexDDL2464`). Cloud SQL's error number and wording, and which constraints count, are UNVERIFIED (re-read 2026-12-05: Google documents none); a prepared statement is checked as a text one, and an `ALTER TABLE` that also renames the table (#2545) is checked without its rename, then run with it, the new name qualified by the session's database (`mysql.cloudsql_vector_alter_renaming`), so an instant change that renames runs and a refused one leaves the name as it was; an `ALTER TABLE` that only renames is not checked; and work-with-vectors' "If there's a vector index, then you must first delete it" before deleting an embedding is not enforced, as `MUTATIONS` counts the DML that changes the index (UNVERIFIED, re-read 2026-12-05). KNN fallback (#2463, [search-filter-vector-embeddings](https://docs.cloud.google.com/sql/docs/mysql/search-filter-vector-embeddings) and [information-schema](https://docs.cloud.google.com/sql/docs/mysql/information-schema), read 2026-12-03): the front wraps the first `approx_distance` call on each base table with the server's `mysql.cloudsql_vector_search`, whose decision the loadable function `cloudsql_vector_note` counts once per execution: an ANN search in the index's `QUERIES` and a fallback (no index on the table, another distance measure, no `LIMIT`, a `LIMIT` above 10000, more than one `approx_distance` call on the same base table) in the status variable `Cloudsql_vector_knn_fallback` (served by `cloudsql_vector.so` as a daemon plugin, `--plugin-load-add`; its capitalisation UNVERIFIED, re-read 2026-12-03); the counters are in mysqld's memory, so they restart at 0 with it. The front finds each call's base table and `LIMIT` with a MySQL tokenizer, not text matching (#2509), so comments, strings, quoted names and case do not mislead it: the table of the query block the call is in (its `FROM`, or `UPDATE`'s table), whether the call is in the select list, `WHERE` or `ORDER BY` (Google's main example, `SELECT title FROM books ORDER BY approx_distance(...) LIMIT 4`), in a subquery, a derived table or one `SELECT` of a `UNION`; a column qualified by a table or alias takes that table in a join; an unqualified one takes the one table of its block that has a column of that name, as MySQL resolves it, then an outer block's (#2515: the front passes the column and the tables to the server's `mysql.cloudsql_vector_search_in`, which looks it up in `information_schema.COLUMNS`), so `approx_distance(embedding, ...)` with `FROM authors JOIN books` searches books' index; in a subquery, a column its block's tables lack is an outer block's (a correlated reference, #2520), so `SELECT title, (SELECT user_id FROM likes ORDER BY approx_distance(embedding, ...) LIMIT 1) FROM books` searches books' index, in a scalar subquery, a derived table inside `IN` or a `LATERAL` derived table (MySQL drops an `EXISTS` subquery's ORDER BY, so a call there is never evaluated, measured 2026-12-05), and a derived table that is not `LATERAL` sees only the blocks around its own FROM clause (MySQL 8.0.14 and later), as does a qualifier naming an outer table; a column two tables have is MySQL's own 1052 (`Column 'embedding' in order clause is ambiguous`) and one none has its 1054; that Cloud SQL resolves the base table the same way is UNVERIFIED (re-read 2026-12-05: Google shows no join, subquery or outer reference). A derived table or CTE has no index, so a call on one falls back. Every documented example of search-filter-vector-embeddings and understand-example-embedding-workflow searches the index (`TestCloudSQLMySQLVectorQueryForms2509`), joins are checked by `TestCloudSQLMySQLVectorJoins2515`, and outer references by `TestCloudSQLMySQLVectorOuterRefs2520`. The decision is made once per statement execution, at its first row, not for every row a block reads (#2540: `cloudsql_vector_first()` gates it), so a correlated subquery over 1000 rows inside a query over 1000 rows takes seconds, with the exact distance's rows (`TestCloudSQLMySQLVectorLookupCost2540`). Every fallback pushes a warning to the client, as Google says each case does (#2469), a data change's that searches too (#2474: `INSERT ... SELECT`, `UPDATE ... ORDER BY`, `CREATE TABLE ... AS SELECT`): `cloudsql_vector_note` calls mysqld's own `push_warning` (declared from its ABI, weak, no MySQL header), so `SHOW WARNINGS` shows `Warning 1105 Exact (KNN) search was performed instead of an ANN search: <reason>` (the code and wording are CloudBurrow's, UNVERIFIED, re-read 2026-12-03: Google documents neither); code 1105 is not one that a strict `sql_mode` raises to an error, so a data change that falls back succeeds with the warning, as a query does. `information_schema.innodb_vector_indexes_memory` has Google's columns: `STATE` (`ENABLED`, UNVERIFIED, re-read 2026-12-03), `TOTAL_MEMORY` (`cloudsql_vector_max_mem_size`), `INDEX_MEMORY` (the loaded indexes' `TREE_MEMORY`), `TRAINING_MEMORY` (0: no build is in progress after a statement) and `LOADED_INDEX`. Two more of Google's cases fall back (#2463): "The vector index is ... invisible" (`ALTER TABLE ... ALTER INDEX ... INVISIBLE`, which the index's real secondary index takes), and "The optimizer calculates that it's more efficient to use KNN", which here is when the optimizer's own row estimate for the table (`mysql.innodb_table_stats.n_rows`, which the index's creation sets to the exact count and InnoDB's statistics keep up to date, `ANALYZE TABLE` at once) is no more than the `LIMIT`, so every row would be read either way (the rule is CloudBurrow's, UNVERIFIED, re-read 2026-12-12: Google documents none). "Corrupt" is never the case here. "Invisible to the current transaction" (#2716) is an index built after the transaction's snapshot: the index's metadata row in `mysql.cloudsql_vector_indexes` and its row in `information_schema.STATISTICS` are read in the transaction's snapshot, InnoDB's own dictionary (`information_schema.INNODB_INDEXES`) is not, so an index InnoDB has that the snapshot lacks, whose metadata row a locking read (`FOR SHARE`, the latest committed) finds, falls back with the warning `the vector index is invisible to the current transaction` and counts in `Cloudsql_vector_knn_fallback`; once the transaction ends, the next search uses the index (`TestCloudSQLMySQLVectorModifyAndSnapshot2716`, a read-write and a read-only transaction; the reason's wording is CloudBurrow's, UNVERIFIED, re-read 2026-12-12). `TestCloudSQLMySQLVectorOn84_2460` runs on `MYSQL_8_4` (8.4.11): the column's COMMENT and CONSTRAINT in `SHOW CREATE TABLE` and the refused changes, an index open after it is built, closed by `sql.instances.restart` (listed only by `innodb_all_vector_indexes`, `LOADED_INDEX` 0), opened by a search that returns the exact nearest rows, and the invisible-index and optimizer fallbacks with their warnings and counter. The wording and codes of every refusal are CloudBurrow's (UNVERIFIED, re-read 2026-12-03: Google documents none). The procedure is made by a `DELIMITER` block, which a new data directory runs through the mysql client and an existing one through `--init-file` when the flag is turned on (both run by `TestCloudSQLMySQLVectorIndex2460`, which turns the flag off and on again). **Preview procedures** (#2666, [work-with-vectors-preview](https://docs.cloud.google.com/sql/docs/mysql/work-with-vectors-preview), read 2026-12-13): the server's start with `cloudsql_vector` on makes Google's Preview stored procedures, `CALL mysql.create_vector_index('INDEX_NAME', 'DB_NAME.TABLE_NAME', 'COLUMN_NAME', 'PARAMETERS')`, `CALL mysql.alter_vector_index('DB_NAME.INDEX_NAME', 'PARAMETERS')` and `CALL mysql.drop_vector_index('DB_NAME.INDEX_NAME')` (the page lists no others), with turning the flag off dropping them (MySQL's own 1305 `PROCEDURE mysql.create_vector_index does not exist`). `PARAMETERS` are comma-separated `key=value` pairs, all optional (an empty string or NULL takes the defaults; keys and the values of `distance_measure` and `index_type` in any case): `distance_measure` `L2_SQUARED` (the default), `COSINE` or `DOT_PRODUCT`; `num_neighbors` (10 by default; recorded, as only `NEAREST ... TO` reads it); `index_type` `BRUTE_FORCE` (the default below 10,000 rows), `TREE_SQ` (the default from 10,000) or `TREE_AH`; `num_partitions` (the page's heading spells it `num_parititions`, which is taken too), only with an `index_type`, never for `BRUTE_FORCE`, and needing 100 rows a partition. The rows are those with a non-NULL embedding, as the page counts them; `TREE_SQ` and `TREE_AH` need 1,000 (the page says both "at least 1,000" and "greater than 1,000"; CloudBurrow takes 1,000, as GA's `CREATE VECTOR INDEX` does), `BRUTE_FORCE` none, so Google's walkthrough indexes a one-row table. The index name must be unique within the database, a table takes one vector index (a GA one counts), and the table, column and primary-key rules are `CREATE VECTOR INDEX`'s, from the same server procedure. Each index is the same real secondary index a GA one is, built with the table read-only (`LOCK=SHARED`, "For the duration of all three vector search index operations ... the base table is put into a read-only mode"), so `SHOW INDEX`, `information_schema.innodb_vector_indexes` (GA's columns, with `INDEX_TYPE` the Preview type and `NUM_LEAVES` its partitions, 0 for `BRUTE_FORCE`), `innodb_all_vector_indexes`, `QUERIES`, `MUTATIONS` and their triggers (the front makes them on the `CALL`'s OK, as on `CREATE VECTOR INDEX`'s), renames and `approx_distance` treat it as a GA index; its `TREE_MEMORY` is the page's index memory for its type (`BRUTE_FORCE` the dataset, rows × 4 × dimensions, `TREE_AH` 7/6 of it, `TREE_SQ` a third). `mysql.alter_vector_index` rebuilds the index in one `ALTER TABLE` (drop and add, so searches keep it until the rebuild commits) with the new parameters, or, given an empty string or NULL, with those it was created with, and resets `QUERIES` and `MUTATIONS`; `mysql.drop_vector_index` drops it, with its triggers, and `mysql.alter_vector_index` and `mysql.drop_vector_index` take a GA index too. `mysql.vector_indexes` is the page's data dictionary table, a view with its columns: `index_name` (`db.index`), `table_name` (`db.table`), `column_name`, `index_options` (the parameters given, keys in lower case and the two named values in upper case; a GA index's `distance_measure=...`), `status` (`ACTIVE`), `create_time` and `update_time` (the last rebuild); it keeps its entries with the flag off, as the page says. UNVERIFIED (re-read 2026-12-13; Google documents none of these): every error's code and wording (1061 for a name in use, 1091 for an index that does not exist, 1231 for a bad value, 1105 otherwise); whether Google still serves the procedures on a GA maintenance version (`MYSQL_8_0_36.R20241208.01_00` and later) and on `MYSQL_8_4`, where CloudBurrow serves them alongside the GA syntax; the generated `num_partitions` (the square root of the rows, at most one partition per 100 rows); that a table name must be qualified (an unqualified one is refused, as a stored procedure cannot read the caller's database); `index_options`'s spelling; and the Preview-only rules CloudBurrow does not apply to its shared indexes: the Preview `innodb_vector_indexes` columns (`PARTITIONS`, `INITIAL_SIZE`, `DATASET_MEMORY`, ...), refusing every DDL on an indexed table (GA's narrower #2464 rules apply), `TREE_SQ`-only persistence and the in-memory types' rebuild after a restart. **`NEAREST(...) TO (...)`** (#2666, the same page, read 2026-12-13): `SELECT ... WHERE NEAREST(column) TO (vector[, 'options'])`, alone or with scalar predicates by `AND` or `OR`, which "are evaluated after the vector predicates are applied". The options are the page's two, both optional: `num_neighbors` ("the number of neighbors to return", overriding the index's) and `num_partitions` (the partitions to probe, which is `approx_distance`'s `num_leaves_to_search`; computed when left out). The front rewrites the predicate's table in its `FROM` clause to a derived table of the same name (its alias, else the table's name), `(SELECT * FROM books ORDER BY approx_distance(embedding, <vector>, 'distance_measure=<the index's>[,num_leaves_to_search=<num_partitions>]') LIMIT <num_neighbors>) AS books`, and the predicate to `TRUE`, so the statement's scalar predicates, joins, grouping and ordering apply to the neighbors; the search then takes the ANN/KNN decision above (an ANN search counts in the index's `QUERIES`; no index, more than 10,000 neighbors or the optimizer's rule falls back with the warning and `Cloudsql_vector_knn_fallback`). `num_neighbors` defaults to the index's (the Preview procedures' `num_neighbors`, 10 by default; 10 for a GA index) and the measure is the index's (`L2_SQUARED` without one): the front reads both from `mysql.cloudsql_vector_indexes` on its management connection, for the table its qualifier names or the session's database, which it follows from the handshake, `COM_INIT_DB`, `USE` and `COM_CHANGE_USER` once the server answers them OK. A text, prepared (`COM_STMT_PREPARE`, its vector a placeholder) or `PREPARE ... FROM` statement is rewritten alike. "The NEAREST..TO predicate is supported only in a SELECT statement" and "Subqueries aren't supported with NEAREST..TO": another statement, a subquery, a derived table or a CTE in it is refused with 1235. UNVERIFIED (re-read 2026-12-13; Google documents none of these): every refusal's code and wording (1235 for an unsupported form, 1231 for a bad or unknown option, 1052/1054 for a column two tables or none have), that an unknown option is refused, that a table without an index is searched exactly with the fallback's warning rather than refused, a GA index's default `num_neighbors`, that the predicate must be in `WHERE` once per statement, that `OR` keeps only the neighbors (the scalar predicates being evaluated after the vector one), that a placeholder in the vector after another placeholder is refused, and that a reference to the table by its database elsewhere in the statement (`db.books.title`) is not supported (the derived table has none). `TestCloudSQLMySQLVectorNearestTo2666` (the mysql client through the Auth Proxy, on an internal Docker network, on `MYSQL_8_0`) runs the page's three forms on a 1,000-row table with an exact answer, a prepared statement, a qualified table from another database, `num_partitions` on a `TREE_SQ` `COSINE` index, the search without an index, and the refusals. **MySQL 9.7** (#3027, [vector-search](https://docs.cloud.google.com/sql/docs/mysql/vector-search)'s "Version differences", [generate-manage-vector-embeddings](https://docs.cloud.google.com/sql/docs/mysql/generate-manage-vector-embeddings), [enable-vector-search](https://docs.cloud.google.com/sql/docs/mysql/enable-vector-search) and [upgrade-major-db-version-inplace](https://docs.cloud.google.com/sql/docs/mysql/upgrade-major-db-version-inplace), re-read 2026-12-16): an embedding column is mysqld 9.7's own `VECTOR` type ("community-based storage format"), written `VECTOR([dimensions]) [USING VARBINARY]`: the front takes `USING VARBINARY` off ("optional and supported for backward compatibility"), with or without `cloudsql_vector`, and adds no `COMMENT` or `CONSTRAINT`; the dimensions default to 2,048 and go up to 16,383 (mysqld's own error 6137 above that). `string_to_vector`, `vector_to_string` (scientific notation, `[1.00000e+00,...]`) and `vector_dim` are mysqld's own; `vector_distance`, `cosine_distance`, `dot_product` and `l2_squared_distance` are on every 9.7 server, flag on or off ("you aren't required to enable the cloudsql_vector to create and store vector embeddings"). A table takes several vector columns, unless it has a vector index: `CREATE VECTOR INDEX`, `ALTER TABLE ... ADD VECTOR INDEX`, `approx_distance`, `NEAREST ... TO` and the Preview procedures need `cloudsql_vector` on (without it `CREATE VECTOR INDEX` is mysqld's syntax error 1064 and the procedures and `approx_distance` do not exist), and then work as on 8.0/8.4, with a table of two vector columns refused an index, and a second vector column (or dropping, renaming or retyping the indexed one) refused on a table with one, both with 1235. mysqld 9.7 takes no `VECTOR` column in any key (its error 6134), so a 9.7 vector index's real secondary index is on the table's primary-key columns, named and commented as 8.0/8.4's. `generated` and partitioned vector columns are refused as on 8.0/8.4. `mysql.ml_embedding`'s binary result goes into a `VECTOR` column as it is. An upgrade from 8.4 (Google: "migrates ... to the community-based storage format") fails (the precheck's `ERROR`, and the upgrade operation's error, the instance staying on 8.4) when `cloudsql_vector` is on and a vector column has a secondary index that is not a vector index ("Non-vector secondary indexes are disallowed on vector columns when cloudsql_vector is enabled"), or when it is off and a vector column holds embeddings (Google: remove them, or turn the flag on); otherwise the loaded dump's vector columns become `VECTOR(n)` (nullability kept), their `CONSTRAINT`s and `COMMENT`s go, and their vector indexes and `MUTATIONS` triggers are dropped, to be created again on 9.7 (that the upgrade drops the indexes, and every refusal's wording but Google's quoted one, are UNVERIFIED, re-read 2026-12-16). `TestCloudSQLMySQL97Vector3027` and `TestCloudSQLMySQL97VectorUpgrade3027` run them through the Auth Proxy and the Go connector. `TestCloudSQLMySQLVectorPreviewProcedures2666` (the mysql client through the Auth Proxy, on an internal Docker network, on `MYSQL_8_0`) runs the walkthrough, a rebuild with new and with empty parameters, an ANN search counted in `QUERIES`, the drop, every documented refusal, and the flag turned off. Verified by `TestCloudSQLMySQLVector2453`, `TestCloudSQLMySQLVectorIndex2460` and `TestCloudSQLMySQLVectorCounters2463` (official sqladmin client, gcloud and the official Go connector). |
| `settings.readPoolAutoScaleConfig`, `nodeCount`, `nodes` | Read pools (#1524): see [Read pools](#read-pools). |
| `settings.activeDirectoryConfig`, `advancedMachineFeatures`, `collation`, `entraidConfig`, `sqlServerAuditConfig`, `timeZone` | 400: SQL Server settings. |
| `replicationCluster.failoverDrReplicaName` | Applied on a MySQL or PostgreSQL primary: see DR replicas and switchover. `drReplica` is answered on the DR replica; `psaWriteEndpoint`, a private services access DNS name, is never answered, as no instance has a private IP. |
| `databaseCenterIntegrationEnabled`, `databaseCenterIntegration` | Recorded and answered (#2566): see [Database Center integration](#database-center-integration-2566). |
| `switchTransactionLogsToCloudStorageEnabled` | Taken by `instances.patch`, alone in the request: the point-in-time recovery log moves into the backup store (#2422, [below](#point-in-time-recovery-1330)). |
| `maintenanceVersion`, `availableMaintenanceVersions` | Self-service maintenance (#2416): see [Database versions](#database-versions-and-major-version-upgrades-1381). |
| `geminiConfig` | Ignored, as Cloud SQL ignores it (#1524): every field of `GeminiInstanceConfig` is output only in the reference (read 2026-12-01). `TestCloudSQLFieldsNeverSilentlyDropped` patches it. |
| `tags` | Served (#1524), as `gcloud sql instances create --tags=tagKeys/1234=tagValues/5678` sends it ([manage-tags](https://docs.cloud.google.com/sql/docs/mysql/manage-tags), read 2026-11-30): `instances.insert` binds each value through Resource Manager on the instance's full resource name, `//sqladmin.googleapis.com/projects/PROJECT/instances/INSTANCE`, where `ListTagBindings` and `ListEffectiveTags` (and `gcloud resource-manager tags bindings list --parent=... --location=REGION`) read them, and tags are attached and detached there afterwards. A key is a namespaced name or `tagKeys/N`, a value a short name, a namespaced name or `tagValues/N`; one that does not exist, or a value of another key, refuses the insert with 400 and nothing is made. The field is input only, so `instances.get` returns none, and immutable, so a `patch` or `update` with tags is 400 (wording UNVERIFIED, re-read 2026-11-30: manage-tags gives none). Deleting the instance removes its bindings. Source representation instances take tags too. Without Resource Manager they are 501, never dropped. The console's Create instance has a Tags field in Labels. Tests: `TestCloudSQLInstanceTags1524`, `TestGcloudSQLInstanceTags1524`. |
| `skipPrecheck` | Taken. A major version upgrade here has no separate precheck step to skip: what `preCheckMajorVersionUpgrade` reports is the validation `instances.patch` makes either way (#1700). |
| `connectionName`, `ipAddresses`, `state`, `gceZone`, `serverCaCert`, `selfLink` and the other output fields | Ignored, as Cloud SQL ignores them. |
| `users`: `databaseRoles` | Served on PostgreSQL and MySQL 8.0 and later (#1524): `users.insert`'s `databaseRoles` makes the user a member of those roles instead of `cloudsqlsuperuser`; `users.update`'s `databaseRoles[]` and `revokeExistingRoles` query parameters (what `gcloud sql users assign-roles` sends) add roles, or replace every role the user has. A user created without roles is a member of `cloudsqlsuperuser` (on PostgreSQL with `CREATEDB` and `CREATEROLE`), which the instance makes the first time; `users.list` does not list it. On MySQL it holds every privilege with the grant option, `SUPER` and `FILE` included, which Google's withholds (a built-in user had them before roles too). Backups, standbys, replicas and upgrades copy role accounts before the users that name them. A role that does not exist, a system role, roles beside `passwordPolicy`, and roles on MySQL 5.7 or 5.6 are 400 (texts UNVERIFIED, re-read 2026-11-29: https://docs.cloud.google.com/sql/docs/postgres/create-manage-users, https://docs.cloud.google.com/sql/docs/mysql/create-manage-users, which give none). Roles are not returned by `users.get`, as Google documents none. IAM users take them the same way: `TestCloudSQLIAMDatabaseRoles1524` inserts a `CLOUD_IAM_SERVICE_ACCOUNT` user with a custom role on PostgreSQL 17 and MySQL 8.4, which signs in with `WithIAMAuthN` and reads only what the role may; `users.update` gives a role-less one the role and `revokeExistingRoles` takes it away. IAM groups take them too: a `CLOUD_IAM_GROUP` user's roles, by `users.insert`, `users.update` and `gcloud sql users assign-roles --type=CLOUD_IAM_GROUP`, are what its members sign in with (`TestCloudSQLIAMGroupDatabaseRoles1524`). Google's console assigns no database roles, so neither does this one. `serverRoles` and `sqlserverUserDetails` are 400 (SQL Server). `passwordPolicy` and `dualPasswordType` are served (#2009). |
| `databases`: `sqlserverDatabaseDetails` | 400 (SQL Server). |
| `backupRuns.insert`: `backupKind` | `SNAPSHOT` (the default) and, since #2418, `PHYSICAL`: a physical copy of the server's data directory (see [Physical backups](#physical-backups-2418)); any other value is 400. `PHYSICAL` is served on every engine and version since #2667 (MySQL 5.6 and 5.7 through XtraBackup 2.4; SQL Server's `BACKUP DATABASE`). `location` is taken (see Backup locations); `diskEncryptionConfiguration` is 400 (a backup inherits its instance's), `timeZone` 400 (SQL Server). |

### Database Center integration (#2566)

`DatabaseInstance.databaseCenterIntegrationEnabled` ("Optional. If true, instance metadata is sent to
the Database Center. If false, instance metadata is not sent to the Database Center") and its enum
form `databaseCenterIntegration` (`DATABASE_CENTER_INTEGRATION_UNSPECIFIED`, `ENABLED`, `DISABLED`;
"When unspecified, Database Center integration is enabled by default") are taken by
`instances.insert`, `patch` and `update` on every engine and edition, as the
[Admin API reference](https://docs.cloud.google.com/sql/docs/mysql/admin-api/rest/v1/instances) and
[Database Center's overview](https://docs.cloud.google.com/database-center/docs/overview) name no
limit (read 2026-12-13). CloudBurrow serves no Database Center, so nothing is sent anywhere: both are
recorded with the instance (a source representation instance too) and answered by `instances.get` and
`list` as set, `false` and `DATABASE_CENTER_INTEGRATION_UNSPECIFIED` included (the first is a
`google.protobuf.BoolValue` and the second an optional enum, so Cloud SQL keeps their presence). A
patch that does not name one keeps it, `null` clears it, and a change is done at once with no
restart. A value of the wrong type, or outside the enum, is 400 naming the field, as the API's
decoding answers. gcloud's `sql instances create` and `patch` take them as the hidden
`--[no-]database-center-integration-enabled` and `--database-center-integration=enabled|disabled`,
and `patch` also `--clear-database-center-integration` (hidden in gcloud 594.0.1, "until ready to be
public").

The console's Create instance page has **Enable Database Center integration** in Flags, checked (a
cleared box sends `false`; checked leaves the field unset, Cloud SQL's default); Edit has the same
box, and the Overview's Configuration card shows **Database Center integration** Enabled or Disabled
(the enum, when `ENABLED` or `DISABLED`, then the boolean, then the default).

UNVERIFIED (re-read 2026-12-13; Google does not document these): the console's label and placement; whether
Cloud SQL answers either field on an instance never given it (here neither is); whether setting one
changes the other, or a contradicting pair is refused (here each is kept as sent); what
`instances.update` does with one it leaves out (here it is kept); and whether a change restarts the
instance (here it does not). `TestSQLDatabaseCenterIntegration2566` (unit),
`TestCloudSQLDatabaseCenterIntegration2566` (official Go client and gcloud) and the browser test of
the same name check it.

### Customer-managed encryption keys (#1538)

`diskEncryptionConfiguration.confidentialMode` is 501, and can't be built locally. Google's
description, re-read 2026-12-01: it "Enables Confidential Mode for the instance's Hyperdisk
Balanced volumes. Only supported for zonal C4A instances currently". In Confidential Mode the
volume's key is held by the confidential VM's hardware. The server here runs on no C4A machine and
no confidential VM, so nothing could protect its volume that way. Google also documents no gcloud
flag, tier list or error for it.

`diskEncryptionConfiguration.kmsKeyName` on `instances.insert` (Terraform's `encryption_key_name`,
the console's **Customer-managed encryption key**) is a CryptoKey of this instance's Cloud KMS, so it
needs `kms` in `--services` (412 otherwise). As Cloud SQL requires, the key is in the instance's
region (another location is 400), and it cannot be added to an instance, changed or removed after
it is created (400). The instance gets a data key of its own, wrapped by the CryptoKey's primary
version and kept only wrapped; it answers `diskEncryptionConfiguration` and
`diskEncryptionStatus.kmsKeyVersionName`, the version that wrapped it.

The key is checked, by unwrapping the data key, whenever the instance is read and before its server
is started (created, restarted, patched in a way that restarts it, or brought back by `up`). Cloud
SQL documents that "if Cloud SQL is unable to access the key (such as if you disable the key
version), Cloud SQL suspends the instance", so while the version is disabled or destroyed the
instance answers `SUSPENDED` with `suspensionReason` `KMS_KEY_ISSUE`, a create or a start is refused
naming the key, and `connectSettings` and `generateEphemeralCert` are 412, so the connectors cannot
reach it. It is `RUNNABLE` again once the version is enabled. A read replica in its primary's region
inherits the primary's key (another key is 400); one in another region needs a key of that region;
a clone keeps its source's key.

**The data volume itself is not encrypted with the key**: the server's files are on an ordinary
volume of the cluster, and a server already running keeps answering direct connections through its
host tunnel while its key is disabled. What the key controls is whether the instance can be started
and reached through the API and the connectors.

**Re-encryption (#1614).** `instances.reencrypt` (`gcloud sql instances reencrypt`, the console's
**Re-encrypt**) unwraps the instance's data key and wraps it again with the CryptoKey's current
primary version, which `diskEncryptionStatus.kmsKeyVersionName` then names, so the version that
wrapped it before can be disabled or destroyed without suspending the instance. It is a `REENCRYPT`
operation, and the server keeps running. An instance without a key is 400, and a data key whose
wrapping version is disabled cannot be unwrapped, so it is refused naming the key.

**Backups' keys (#1956).** A backup of a CMEK instance inherits its key and is wrapped with the
key's *latest primary version* when it is taken ("Automated and manual backups use the latest
primary key version"), even when the instance itself is still on an older one: the instance's data
key is wrapped again for the backup, which answers `diskEncryptionConfiguration.kmsKeyName` and
`diskEncryptionStatus.kmsKeyVersionName` (a backup run) or `kmsKey` and `kmsKeyVersion` (the
project's Backups API). `reencrypt` alone leaves the backups on their versions, as on Cloud SQL
("Backups aren't automatically re-encrypted with the new key version when you re-encrypt your
instance"). With `backupReencryptionConfig` it re-encrypts the instance and then wraps its backups of
`backupType` (`AUTOMATED`, the default, or `ON_DEMAND`) again with the primary version, newest
first, at most `backupLimit` of them (0: every one; Google documents the field only as "Backup
re-encryption limit"). A backup whose version is disabled or destroyed cannot be restored
(`restoreBackup`, to the instance or a new one, is 400 naming the version) nor re-encrypted (the
whole call is refused and nothing changes), as Google documents that the backup's data is lost
while its key version is gone. The dump files themselves are not encrypted with the key, as the
data volume is not.

### Backup locations (#1956)

A backup is kept in a location: the region or multi-region (`us`, `eu`, `asia`) that an on-demand
backup names (`backupRuns.insert`'s and `backups.create`'s `location`, `gcloud sql backups create
--location`), else `settings.backupConfiguration.location` (`gcloud sql instances patch
--backup-location`, Terraform's `backup_configuration.location`, the console's Edit **Backup
location**), else the multi-region nearest the instance, `us` for `us-central1`, as Cloud SQL's
default is. Every backup is still a dump on this host: the location is recorded and answered, and
the console's Backups page shows it ("Multi-region: us", "Region: europe-west1"). A location that is
no region or multi-region is 400. A chosen location other than the instance's region must be
allowed by `gcp.resourceLocations` or the backup fails ("Backups fail if they are in a region the
organization policy does not allow"); one in the instance's region always succeeds. Changing the
configured location does not move the backups already taken.

### Read replicas (#1330)

`instances.insert` with `masterInstanceName` (and `instanceType: READ_REPLICA_INSTANCE`, which
may be left out) creates a replica: a server of its own, as above, replicating from its primary
by the engine's own replication. `databaseVersion` and `tier` default to the primary's.

- **PostgreSQL:** the primary gets a replication role, `cloudsqlreplica`, and a `replication`
  line for it in `pg_hba.conf`; the replica's data directory is a `pg_basebackup -R -X stream`
  of the primary, taken once, so it starts as a hot standby streaming from it. A write on it is
  refused by the server (`cannot execute INSERT in a read-only transaction`).
- **MySQL:** the primary's GTIDs are turned on by MySQL's online procedure (`SET PERSIST
  gtid_mode`, as every Cloud SQL for MySQL instance has them) and it gets a `cloudsqlreplica`
  user; the replica, with its own `server_id`, loads the primary's databases with
  `mysqldump --set-gtid-purged=ON` and replicates with `SOURCE_AUTO_POSITION`, with
  `super_read_only` on, so a write is refused by the server. Its `rootPassword` is the
  primary's, and so is its `cloudsqladmin` password (#1993), made on the replica itself.
  It keeps replicating across `instances.restart` of itself or of its primary (#2737): every
  MySQL server of a created instance runs with a fixed relay log name (`--relay-log=relay-bin`;
  MySQL's default is the host's, a pod's, which a restart changes) and
  `--relay-log-recovery=ON`, so a restarted replica fetches what it had not applied again from
  its primary. `TestCloudSQLMySQLReplicaRestart2737`.

The replica answers `instanceType: READ_REPLICA_INSTANCE`, `masterInstanceName`
(`{project}:{primary}`), `replicaConfiguration` and `settings.databaseReplicationEnabled`; the
primary answers `replicaNames`, and `delete` of a primary with replicas is 400 until they are
deleted or promoted. `stopReplica` and `startReplica` pause and resume replication
(`pg_wal_replay_pause` and `resume`; `STOP REPLICA` and `START REPLICA`). `promoteReplica`
makes it a standalone primary (`pg_promote()`; `STOP REPLICA`, `RESET REPLICA ALL` and
`read_only` off, persisted). The connector reaches a replica like any instance. On the console, an
instance's page offers **Create read replica**, and a replica's **Promote**, **Stop replication**
and **Start replication**.

The primary may be a created instance or a server `up` runs (`postgres` or `mysql`): their
config allows it (PostgreSQL's `wal_level` is `replica` by default; MySQL's binary log is on,
and GTIDs are turned on online, persisted in the server's data directory). A replica of a
replica of an external server is 501; a failover replica is 400 (#1462). A replica in another project than its primary's, `masterInstanceName` `PROJECT:INSTANCE`, is served as a same-project one is (#1524): it answers that `masterInstanceName`, the primary lists it in `replicaNames`, and it is promoted, failed over and deleted in its own project. Google documents no cross-project replica and no refusal of one (UNVERIFIED (re-read 2026-12-01)); `TestCloudSQLCrossProjectReplica1524`.
Point-in-time recovery is served for created instances (below).

#### Cascading and cross-region replicas (#1381)

A replica's `masterInstanceName` may name a replica: a **cascading replica**, which replicates
from that replica, as Cloud SQL's do, up to Cloud SQL's four levels under a primary (a fifth
is 400). PostgreSQL's is a `pg_basebackup` of the standby, streaming from it (cascading
replication; the standby's replication role and `pg_hba.conf` line are its primary's). MySQL's
replicates by GTID from the replica, which logs what it applies (`log_replica_updates`); its
`cloudsqlreplica` user is created there with the binary log off for the session, so the
replica gains no GTID of its own. Promoting a replica that has replicas makes it a primary
they go on replicating from (PostgreSQL's standbys follow the new timeline), as Cloud SQL
documents. A replica of a replica of a server `up` runs is served since #1524 (501 before): it has that
server's data and users, its superuser `cloudburrow` included, as the replica it streams from does, and keeps
them when it is promoted (`TestCloudSQLReplicaOfReplicaOfUpsServer1524`).

A replica's `region` may differ from its primary's: a **cross-region replica**. It answers
that `region`, `gceZone` (`{region}-a`) and connection name (`{project}:{region}:{name}`),
and `connectSettings` its region, so the connectors reach it by that name; a replica created
without one is in its primary's region. The server runs in the same cluster as every other:
the region is not a place here, and replication has none of the latency a real cross-region
replica has. On the console, a replica's page also offers **Create read replica**, with a
**Region** field.

### External primaries (#1501, #1524)

Cloud SQL's replication from a MySQL or PostgreSQL server outside Cloud SQL
([MySQL](https://docs.cloud.google.com/sql/docs/mysql/replication/configure-replication-from-external),
[PostgreSQL](https://docs.cloud.google.com/sql/docs/postgres/replication/configure-replication-from-external))
is served. For MySQL:

1. **A source representation instance**: `instances.insert` with `instanceType`
   `ON_PREMISES_INSTANCE` (or just `onPremisesConfiguration`), a MySQL `databaseVersion` and
   `onPremisesConfiguration.hostPort`, `username` and `password` (the replication user). It is
   a record of the outside server: no server runs for it, `get` and `list` answer it
   (`backendType` `EXTERNAL`, the password never), `delete` removes it once it has no replica,
   and other methods on it are 400. Terraform's `google_sql_source_representation_instance`
   applies. `hostPort` is dialed as given from the replica's pod; another CloudBurrow instance is
   `sqlinst-NAME:3306` (its Service in the cluster, `cloudsql-mysql:3306` for the server `up`
   runs) or the address of its host tunnel, which are mapped to each other.
2. **A replica of it**: `instances.insert` with `masterInstanceName` naming it (and
   optionally `replicaConfiguration.mysqlReplicaConfiguration.username` and `password`, which
   win over the source's). It is a MySQL server of its own, read-only, idle until the sync starts;
   `replicaConfiguration.mysqlReplicaConfiguration.username` is answered.
3. **`verifyExternalSyncSettings`** connects to the source from this machine as the
   replication user and answers each problem as Cloud SQL names it: `CONNECTION_FAILURE`,
   `INCOMPATIBLE_DATABASE_VERSION` (another major version), `BINLOG_NOT_ENABLED`,
   `UNSUPPORTED_GTID_MODE` (not `ON`), `UNSUPPORTED_BINLOG_FORMAT` (not `ROW`),
   `INSUFFICIENT_PRIVILEGE` (one of `REPLICATION SLAVE`, `REPLICATION CLIENT`, `SELECT`,
   `SHOW VIEW`, `RELOAD`, `TRIGGER` on `*.*` missing) and `REPLICA_ALREADY_SETUP`.
   `verifyConnectionOnly` keeps the connection's.
4. **`startExternalSync`** (`syncMode` `ONLINE`, the default) verifies first unless
   `skipVerification`, then dumps the source's databases into the replica with `mysqldump
   --single-transaction --set-gtid-purged=ON` and starts GTID replication from it (`SOURCE_SSL`);
   the operation is `START_EXTERNAL_SYNC`, done once the replica replicates. Writes on the source
   reach the replica afterwards.
5. **`promoteReplica`** ends the migration: the replica stops replicating and takes writes.

**Seeding from a dump file** (#1524): with `onPremisesConfiguration.dumpFilePath` (or the
replica's `mysqlReplicaConfiguration.dumpFilePath`), a `gs://` dump in the instance's Cloud
Storage written with the source's GTIDs as purged (`mysqldump --set-gtid-purged=ON`), the
replica resets its GTIDs, loads the dump when it is created, and then replicates from the source
on its own, with no `startExternalSync`; its creation is done once it replicates. It needs
`--services storage`; without it the replica's creation is 501.

**`syncMode` `OFFLINE`** (#1524), for MySQL and PostgreSQL: `startExternalSync` copies the
source's databases once (`mysqldump --set-gtid-purged=OFF`, or `pg_dump` of the schema and then
the rows) and does not replicate after. Its verification skips the binary log, GTID,
`wal_level` and replication-privilege checks.

For PostgreSQL (#1524):

1. **The source** needs `wal_level` `logical` (on a Cloud SQL source, the flag
   `cloudsql.logical_decoding=on`, which a CloudBurrow instance takes and restarts its server
   with), a `max_replication_slots`, `max_wal_senders` and `max_worker_processes` of at least
   its number of databases, and a replication user with `REPLICATION` that can read every table.
   Google's steps also install pglogical; CloudBurrow's images have none, so the sync uses
   PostgreSQL's built-in logical replication, and `cloudsql.enable_pglogical` is recorded
   without effect. The publication it makes needs the user to be a superuser, or to own the
   tables and have `CREATE` on each database.
2. **A source representation instance** with a `POSTGRES_` `databaseVersion`, `hostPort`
   (`sqlinst-NAME:5432` for another CloudBurrow instance, `cloudsql:5432` for the server `up`
   runs), `username`, `password` and optionally `selectedObjects` (the databases; none is every
   database but the templates). `dumpFilePath` is 400: Google documents it for MySQL only.
3. **A replica of it**, a PostgreSQL server of its own of the source's major version or later.
4. **`verifyExternalSyncSettings`** answers `CONNECTION_FAILURE`,
   `INCOMPATIBLE_DATABASE_VERSION` (a source newer than the replica, or before 10),
   `INVALID_WAL_LEVEL`, `INSUFFICIENT_MAX_REPLICATION_SLOTS`, `INSUFFICIENT_MAX_WAL_SENDERS`,
   `INSUFFICIENT_MAX_WORKER_PROCESSES`, `INSUFFICIENT_PRIVILEGE` and `REPLICA_ALREADY_SETUP`.
5. **`startExternalSync`** copies each database's schema (`pg_dump --schema-only --no-owner
   --no-privileges`), publishes its tables on the source and subscribes the replica's database
   to them, which copies the rows and goes on replicating them.
6. **`promoteReplica`** drops the subscriptions, and with them their slots on the source;
   `stopReplica` and `startReplica` disable and enable them.

Not as Google: sequences are set by the schema copy but not replicated after (pglogical
synchronises them); users are not migrated, as on Cloud SQL; the publication stays on the
source after the promotion.

**Demoting an instance** (#1524), the reverse direction, for MySQL: a standalone instance
(not a replica, with no replicas of its own, not `REGIONAL`) becomes a read replica of the server
a source representation instance records. Its server restarts as a replica (a server ID of its
own, GTIDs on, read-only); the source is verified first, as for `startExternalSync`.

- **`demoteMaster`** (`DEMOTE_MASTER`), with `demoteMasterContext.masterInstanceName` the source
  representation instance and optionally `replicaConfiguration.mysqlReplicaConfiguration`'s
  `username` and `password` (else the source representation instance's), keeps the instance's
  data and replicates from the source by GTID auto-positioning. `verifyGtidConsistency`, true
  unless sent false, refuses it 400 when the instance has executed a transaction the source has
  not (`GTID_SUBSET`).
- **`demote`** (`DEMOTE`), with `demoteContext.sourceRepresentativeInstanceName`, is Database
  Migration Service's step for a migration to an existing instance: the instance is left a
  replica waiting for `startExternalSync` (as the source representation instance's `username` and
  `password`), which dumps the source's databases into it and starts
  replicating. Its own databases that the source has not stay.

`promoteReplica` makes it a primary again. In the console, a standalone MySQL instance's page has
**Demote** (either method); gcloud and Terraform have no demote command or resource.

**DR replicas and switchover** (#1614), for MySQL, and for PostgreSQL 12 and later (#1524), as
Cloud SQL documents advanced disaster recovery for an Enterprise Plus primary
(docs.cloud.google.com/sql/docs/mysql/use-advanced-disaster-recovery and
docs.cloud.google.com/sql/docs/postgres/use-advanced-disaster-recovery):

- **Designating a DR replica**: `instances.patch` of the primary with
  `replicationCluster.failoverDrReplicaName` (the replica's name, or `PROJECT:NAME`), as
  `gcloud sql instances patch --failover-dr-replica-name` and Terraform's `replication_cluster`
  send it. Both instances must be Enterprise Plus (`settings.edition`; Cloud SQL's default is
  Enterprise Plus for MySQL 8.4 and 9.7 and PostgreSQL 16 to 18, Enterprise for MySQL 8.0 and
  PostgreSQL 12 to 15), and the replica a direct (not cascading),
  non-external read replica of the primary in another region, with none of the `replicate_*`
  flags; otherwise 400. A designation on a replica, or on a new instance, is 400. The primary then
  answers `replicationCluster.failoverDrReplicaName` as `PROJECT:NAME`, and the replica
  `replicationCluster.drReplica` true. Designating another replica moves it; `""`, or
  `replicationCluster` sent null (`--clear-failover-dr-replica-name`), removes it, and so do
  deleting or promoting the replica. While designated, the replica's binary logging cannot be
  turned off (`backupConfiguration.binaryLogEnabled` false, `skip_log_bin`), 400.
- **`instances.switchover`** (`SWITCHOVER`), called on the DR replica, with `dbTimeout` (default
  10 minutes, at most 24 hours), reverses the roles with no data lost: the primary is made
  read-only, the replica waits for every transaction the primary has executed
  (`WAIT_FOR_EXECUTED_GTID_SET`, bounded by `dbTimeout`) and is promoted, and the old primary then
  replicates from it by GTID auto-positioning, keeping its data, as `demoteMaster`'s replica does.
  Both servers are changed online, without a restart. Afterwards the new primary is
  `CLOUD_SQL_INSTANCE` with the old one in `replicaNames` and as its DR replica
  (`failoverDrReplicaName`), and the old primary is `READ_REPLICA_INSTANCE` with
  `masterInstanceName` the new primary, `drReplica` true and automated backups off. A switchover
  back reverses it again. If the replica does not catch up within `dbTimeout`, the primary takes
  writes again and the operation fails.
- **PostgreSQL switchover** (#1524): the primary is made read-only (`default_transaction_read_only`,
  reloaded), its client sessions are ended, so no write is in flight, and it checkpoints; the
  replica waits until it has replayed the primary's WAL up to there (`pg_last_wal_replay_lsn`,
  bounded by `dbTimeout`) and is promoted (`pg_promote`, a new timeline). A PostgreSQL server
  that has diverged from another becomes its standby only from a copy of its data directory, so
  the old primary's server is started again and its data replaced by a `pg_basebackup` of the
  new primary (an epoch recorded beside the data directory, `rebuildEpoch`, says it was rebuilt,
  so a restart keeps its data), and it streams from the new primary as a hot standby, as
  Google's "the original primary is reconfigured as a read replica of the new primary". The
  instances then answer as for MySQL. If the replica does not catch up, the primary takes writes
  again; if the old primary cannot be rebuilt, the new primary stays the primary and the old one
  is `FAILED`, naming why. The primary's other read replicas (#1614) stay its replicas, so they
  are cascading replicas of the new primary through it, as a MySQL primary's are; Google's DR
  pages say the old primary is "reconfigured as a read replica" and nothing of its other
  replicas, which keep their `masterInstanceName`. Their WAL went on past the point the DR
  replica was promoted at (the old primary's shutdown checkpoint reaches them as its server
  stops to be rebuilt), so they cannot follow the new timeline: each is `MAINTENANCE` during the
  switchover and, once the old primary serves again, rebuilt from a `pg_basebackup` of it, its
  own cascading replicas after it from them; a stopped replica (`stopReplica`) stays stopped.
- **Refused**: switchover of an instance that is not its primary's DR replica (400, also when no
  DR replica is designated), of a primary (400), while either instance is not `RUNNABLE` (409), or
  while the replica's replication is stopped (400); a switchover of a
  PostgreSQL primary while one of its other read replicas is not `RUNNABLE` is 409.
- **Not as Google**: there is no write endpoint (`psaWriteEndpoint`, a DNS name that follows the
  primary): clients connect to the new primary by its own connection name. No backup is taken
  of the new primary after the switchover, and point-in-time recovery is not required of the
  primary. A primary's other read replicas stay its replicas, so they are cascading replicas of
  the new primary (a PostgreSQL primary's are rebuilt, above).
- **gcloud**: `gcloud sql instances patch --failover-dr-replica-name` and
  `--clear-failover-dr-replica-name`, and `gcloud sql instances switchover --db-timeout`. In the
  console, a MySQL or PostgreSQL primary with replicas has **Designate DR replica** and **Remove DR replica**,
  and its DR replica's page **Switchover**, confirmed by typing the primary's instance ID.

**Blue-green deployments** (#1614), for MySQL, as Cloud SQL documents them
([about](https://docs.cloud.google.com/sql/docs/mysql/about-blue-green-deployments),
[create](https://docs.cloud.google.com/sql/docs/mysql/create-blue-green-deployment),
[switchover](https://docs.cloud.google.com/sql/docs/mysql/switchover-blue-green-deployment)):

- **`blueGreenDeployments.create`** (`CREATE_BLUE_GREEN_DEPLOYMENT`) in the blue instance's region
  makes the green instance, `BLUE-green-XXXXXXXX` (the blue name truncated to 48 characters and 8
  hex digits), a read replica of the blue one with `requestedConfig.databaseVersion` applied
  (MySQL 8.0 to `MYSQL_8_4` only). The blue instance must be a RUNNABLE MySQL primary with
  automated backups and binary logging and no read replicas (400 otherwise). Here a green name
  longer than 55 characters (a blue name over 40) is 501: the server's Kubernetes names hold it.
- **The state**: `PROVISIONING` while the green instance starts, then `SWITCHOVER_READY` while
  its replication runs (both threads `ON`), and `SWITCHOVER_NOT_READY` with `errorDetail` when it
  is stopped or broken, or either instance is gone. `deploymentMappings` holds the one pair; the
  `DETAILED` view adds its `diffs` (`database_version`, `tier`, `edition`, `availability_type`).
  Both instances answer `deploymentInfo` (`PRE_SWITCHOVER`, `POST_SWITCHOVER`).
- **`switchover`** (`SWITCHOVER_BLUE_GREEN_DEPLOYMENT`) makes the blue instance read-only, waits
  up to a minute for the green one to apply its GTIDs (else it fails, "replication lag is too
  high", and the blue instance takes writes again), promotes the green one, and makes the blue
  one writable. The blue instance's name, connection name and backups then belong to the green
  server, and the green name to the old blue server, a standalone read and write instance:
  each record names its server (`Spec.Server`), so neither server restarts.
- **A `REGIONAL` blue instance** (#1614): the green instance is "a clone of the blue
  environment", so it is `REGIONAL` too, with a primary and a secondary zone: its primary server
  replicates from the blue instance's primary (through the instance's Service, so it follows a
  failover of the blue instance), and its standby, in the secondary zone, from it,
  semi-synchronously, as a `REGIONAL` instance's standby does (the standby's user is created
  with the replica's binary log off, so the green instance has no transaction the blue one
  lacks). After the switchover both names keep their standbys, and `instances.failover` of
  either moves its zones with no committed row lost. Google's pages do not say how a green
  instance's availability is set; they call it a clone, and its diffs list `availability_type`.
  Google documents blue-green deployments for MySQL only: "Cloud SQL for PostgreSQL and Cloud
  SQL for SQL Server aren't supported", so a PostgreSQL source is 400.
- **`delete`** before a switchover deletes the green instance; after one it deletes the record,
  and with `deleteOldSource` the old blue server (the green name) too.
- In the console, a MySQL primary's page has **Create blue-green deployment**, and either
  instance's page the deployment's role and state, **Switch over blue-green** and **Delete
  blue-green deployment**.

**A physical sync** (#1570), for MySQL: `startExternalSync` with `migrationType` `PHYSICAL`
gives the replica a Percona XtraBackup backup of the source instead of a dump, and then
replicates by GTID auto-positioning from the backup's GTID set (`xtrabackup_binlog_info`).

- **Versions**, as [Google's guide](https://docs.cloud.google.com/sql/docs/mysql/migrate-xtrabackup-physical-file)
  has them (re-read 2026-11-23): "Cloud SQL supports physical file-based migration for MySQL 5.7
  and 8.0. MySQL 5.6 and 8.4 are not supported." A `MYSQL_8_0` replica restores with XtraBackup
  8.0, a `MYSQL_5_7` one with XtraBackup 2.4 (#1524), as the guide names them. A `MYSQL_5_6` or
  `MYSQL_8_4` replica's verification answers `UNSUPPORTED_MIGRATION_TYPE`, and its
  `startExternalSync` is 400 (UNVERIFIED, re-read 2026-11-23: the guide gives the limit, not Cloud
  SQL's error; the wording is CloudBurrow's). Until #1524 a `MYSQL_8_4` replica was synced physically here too.

- **The backup** is the folder `xtrabackup --backup --target-dir` writes, uploaded to Cloud
  Storage, and the source representation instance's `dumpFilePath` names the folder
  (`gs://BUCKET/FOLDER`). A replica created with a folder that holds `xtrabackup_checkpoints` is
  not seeded from it as from a dump: it waits for the physical sync. With no `dumpFilePath`, and a
  source that is a CloudBurrow instance's server (`sqlinst-NAME:3306`, or `cloudsql-mysql:3306`),
  the sync takes the backup itself, with the source's volume mounted and the replication user.
- **How it runs** on a persistent instance: a Kubernetes Job of the official `percona/percona-xtrabackup` image
  of the replica's major version (`8.0`, XtraBackup 8.0.35, multi-arch; or `2.4`, XtraBackup 2.4.29,
  linux/amd64 only like `mysql:5.7`, so it runs wherever a `MYSQL_5_7` instance does; pinned by
  digest, and pulled by the node the first time), on the replica's volume while its server is stopped: the
  backup's files are first written onto that volume, then `xtrabackup --prepare` and
  `--copy-back` replace the data directory, without the source's `auto.cnf` (its server UUID)
  and `mysqld-auto.cnf`. The server starts on the copy with an `--init-file` that sets `root`'s
  password back to the instance's (the copy has the source's accounts), unlogged.
- **On an ephemeral instance** (`--mode ephemeral`, #1614) the server `up` runs for
  `--services cloudsql-mysql` keeps its data in its container's writable layer, with no volume,
  so that Job, which mounts the source's volume, cannot take its backup. Instead the replica's
  server, idle and empty until the sync, is started again on its volume (a created instance's
  server has one in either mode, #1740) with a start that swaps a restored data directory in
  before mysqld starts and passes the `--init-file`. XtraBackup runs in an ephemeral container
  (Kubernetes' debug containers) added to the replica's pod with that volume mounted: it
  prepares the backup and copies it back beside the live data directory, then mysqld is stopped
  and its container, started again, swaps the copy in. When the sync takes the backup, a second
  ephemeral container is added to the source server's pod, in its process namespace: the
  source's data files are reached through its mysqld's `/proc/PID/root`, linked at
  `/var/lib/mysql` so the paths the server reports hold, and `xtrabackup --backup
  --stream=xbstream` over the pod's loopback streams the backup through the host into the
  replica's ephemeral container, which unpacks it (`xbstream -x`). Ephemeral containers stay in
  their pod's spec, ended, until the pod goes. The restored data is on the replica's volume, so
  it is there after the replica's server restarts, as any created instance's is.
- **`verifyExternalSyncSettings`** with `migrationType` `PHYSICAL` answers
  `UNSUPPORTED_MIGRATION_TYPE` (a PostgreSQL replica, or `syncMode` `OFFLINE`),
  `CONNECTION_FAILURE`, `INCOMPATIBLE_DATABASE_VERSION` (the source's or the backup's
  `xtrabackup_info` `server_version` of another major version), `INCOMPATIBLE_DATABASE_MINOR_VERSION`
  (a source newer than the replica's server, which cannot open its files), `BINLOG_NOT_ENABLED`,
  `UNSUPPORTED_GTID_MODE`, `UNSUPPORTED_BINLOG_FORMAT`, `UNSUPPORTED_DATABASE_SETTINGS`
  (`innodb_page_size` other than 16384, `lower_case_table_names` other than 0, which a physical
  copy keeps), `UNSUPPORTED_STORAGE_ENGINE` (a table not in InnoDB), `INVALID_FILE_INFO` (a folder
  without `xtrabackup_checkpoints`, `xtrabackup_info` or `xtrabackup_binlog_info`, an unextracted
  `.xbstream` or a qpress backup, or no `dumpFilePath` for a source outside CloudBurrow),
  `INSUFFICIENT_PRIVILEGE` and `REPLICA_ALREADY_SETUP`. The replication user needs
  `REPLICATION SLAVE`, `REPLICATION CLIENT` and `SELECT` (so every table's engine can be seen),
  and, when the sync takes the backup, XtraBackup's `RELOAD`, `PROCESS`, `BACKUP_ADMIN` and
  `SELECT` on `performance_schema.log_status`; for a MySQL 5.7 source, XtraBackup 2.4's `RELOAD`,
`LOCK TABLES` and `PROCESS` (5.7 has neither `BACKUP_ADMIN` nor `log_status`). A zstd-compressed
backup is decompressed first.
- In the console, a MySQL replica's **Verify external sync settings** and **Start external sync**
  have a **Migration type**, `LOGICAL` or `PHYSICAL`.

`demoteMaster` with `skipReplicationSetup` (#1614) demotes the instance with its data but sets up
no replication: it installs Cloud SQL's stored procedures in the server's `mysql` schema instead,
and the replication is set up with them as Cloud SQL's custom import guide does, after an import
whose GTIDs are the instance's own (so the GTID consistency check is not made):
`CALL mysql.resetMaster()`, `CALL mysql.skipTransactionWithGtid('<the source's executed GTIDs>')`,
`CALL mysql.setupExternalSourceAutoPosition('host', 3306, 'user', 'password', 1, false, false)`
(or `mysql.setupExternalSource` with a binary log file and position) and
`CALL mysql.startReplication()`, which also makes the replica `super_read_only`;
`mysql.stopReplication()` stops it. `promoteReplica` removes them. Both are made outside the
binary log, so they give the instance no GTIDs of its own. The bodies are CloudBurrow's
(the guide gives the calls); `USE_SSL_CLIENT_AUTH` is refused and `mysql.skipReplicationError` is
not installed. The console's Demote has **Skip replication setup**.

`demote` of a PostgreSQL instance (#1614) leaves it a replica of the source representation
instance's server, waiting for `startExternalSync`, which first drops the instance's databases
named as the migrated ones, as Database Migration Service documents for an existing destination,
then copies and subscribes as for any PostgreSQL replica of an external server; its other
databases stay. The console's Demote is on a PostgreSQL instance's page too.

### Database versions and major version upgrades (#1381)

A created instance's `databaseVersion` picks its server's image, the official image of that
major version at the minor version Cloud SQL lists for it, each pinned by digest
(`internal/components.CloudSQLVersionImages`). A node pulls an image the first time an instance
of its version is created, so that create takes longer.

| `databaseVersion` | Image | `databaseInstalledVersion` |
|---|---|---|
| `POSTGRES_9_6` | `postgres:9.6-alpine` | `POSTGRES_9_6_24` |
| `POSTGRES_10` | `postgres:10-alpine` | `POSTGRES_10_23` |
| `POSTGRES_11` | `postgres:11-alpine` | `POSTGRES_11_22` |
| `POSTGRES_12` | `postgres:12-alpine` | `POSTGRES_12_22` |
| `POSTGRES_13` | `postgres:13-alpine` | `POSTGRES_13_23` |
| `POSTGRES_14` | `postgres:14-alpine` | `POSTGRES_14_24` |
| `POSTGRES_15` | `postgres:15-alpine` | `POSTGRES_15_19` |
| `POSTGRES_16` | `postgres:16-alpine` | `POSTGRES_16_15` |
| `POSTGRES_17` | `postgres:17-alpine` (the server `up` runs) | `POSTGRES_17_11` |
| `POSTGRES_18` | `postgres:18-alpine` | `POSTGRES_18_6` |
| `MYSQL_5_6` | `mysql:5.6`, its linux/amd64 manifest (see below) | `MYSQL_5_6_51` |
| `MYSQL_5_7` | `mysql:5.7`, its linux/amd64 manifest (see below) | `MYSQL_5_7_44` |
| `MYSQL_8_0` | `mysql:8.0` | `MYSQL_8_0_46` |
| `MYSQL_8_4` | `mysql:8.4` (the server `up` runs) | `MYSQL_8_4_11` |
| `MYSQL_9_7` | `mysql:9.7.4` | `MYSQL_9_7_4` |

**MySQL 9.7 (#2829)** is served as Cloud SQL documents it
([db-versions](https://docs.cloud.google.com/sql/docs/mysql/db-versions), its 2026-08-13
release note, [editions-intro](https://docs.cloud.google.com/sql/docs/mysql/editions-intro), the
[flags](https://docs.cloud.google.com/sql/docs/mysql/flags) page and
[upgrade-major-db-version-inplace](https://docs.cloud.google.com/sql/docs/mysql/upgrade-major-db-version-inplace),
re-read 2026-12-16): 9.7.4 on the official `mysql:9.7.4` (digest-pinned, linux/amd64 and
linux/arm64), maintenance version `MYSQL_9_7_4.R20261214.00_00` (the image's build date),
Enterprise Plus by default, and reached through the connectors and the Auth Proxy as any MySQL
instance. It is upgraded to from MySQL 8.4 only: `MYSQL_8_4`'s `upgradableDatabaseVersions` is
`MYSQL_9_7`, and an upgrade from 8.0 is 400 (8.0 goes to 8.4 first). Blue-green deployments do
not upgrade to it (Google's "Major version upgrades are supported from MySQL 8.0 to 8.4").
`flags.list` gives 9.7 the 8.0 and 8.4 flags less those 9.7 removed (`innodb_log_file_size`,
`replica_parallel_type`, `replica_parallel_workers`) and with those it added
(`activate_mandatory_roles`, `caching_sha2_password_*`, `connection_memory_status_limit`,
`global_connection_memory_status_limit`, `innodb_native_foreign_keys`,
`performance_schema_max_logger_classes`, `table_open_cache_triggers`); a flag of another MySQL
version is 404 on `insert` and `patch` of an 8.0, 8.4 or 9.7 instance, as mysqld of that version
has no such option, and an upgrade to 9.7 of an instance with a flag 9.7 removed is 400 (and an
`ERROR` in its precheck). MySQL 9.7 has no `mysql_native_password` plugin: an 8.4 instance's
accounts that still use it are carried over by the upgrade with their plugin and hash and cannot
sign in afterwards (`ERROR 1524 ... Plugin 'mysql_native_password' is not loaded`), as Google
says, until they are given a `caching_sha2_password` password; `preCheckMajorVersionUpgrade` to
`MYSQL_9_7` lists them as an `ERROR`. Vector search, the Agent Platform integration
(`enableGoogleMlIntegration`) and `skip_character_set_client_handshake` work on 9.7 (#3027):
see the `cloudsql_vector` row of the settings table. Every 9.7 server runs the Agent Platform
integration image of 9.7 and the vector front. `skip_character_set_client_handshake`, which
Google's flags page lists for every MySQL version (boolean, off by default, restart, no notes;
re-read 2026-12-16), is an option mysqld removed in 8.3.0, so mysqld 8.4 and 9.7 refuse to start
with it: on those versions CloudBurrow never passes it to mysqld, and with it on the server's
front does what mysqld 8.0 does with it (`thd_init_client_charset`): once the server has signed a
session in, and again after each `COM_CHANGE_USER`, it gives the session the global
`character_set_client`, `collation_connection` and `character_set_results`, so the character set
a client asks for in its handshake is ignored, and a later `SET NAMES` still applies
(`TestCloudSQLMySQL97Vector3027`, through the Auth Proxy and the Go connector). That Cloud SQL
emulates it this way, rather than ignoring the flag, is UNVERIFIED (re-read 2026-12-16: Google
documents nothing about it beyond the flags page). On 8.0, mysqld takes the option itself, as
before.


**PostgreSQL 9.6 to 12 (#1462)** are past their end of life upstream; Cloud SQL still offers them
(in extended support), and so does CloudBurrow, on each official image's last build, the final
minor release, whose index still carries linux/amd64 and linux/arm64. On 9.6, 10 and 11, high
availability (`REGIONAL`), read replicas and point-in-time recovery are 501: CloudBurrow promotes
a standby with `pg_promote()` and recovers to a point in time with `recovery.signal`, both new in
PostgreSQL 12. Everything else (databases, users, backups, imports and exports, major version
upgrades) is served, and an upgrade to 12 or later gives the instance the rest. `flags.list` for
9.6 to 12 is served since #1524 round 5 (`TestSQLAdminFlagsOldPostgreSQL1524`): it is Google's flag
table with its notes for those versions ("Supported in PostgreSQL 10 and later", "Supported only in
PostgreSQL 9.6", ...) and the extensions page's versions (pg_cron from 10, pg_squeeze and pgvector
from 11), less the server parameters a version's own server lacks (PostgreSQL's `guc.c` of
REL9_6_STABLE to REL_12_STABLE: `max_parallel_workers` is 10's, `plan_cache_mode` 12's,
`hash_mem_multiplier` 13's), as Google's table notes none of those; 175, 186, 193 and 196 flags.
`databaseFlags` are passed to the server, which checks them.

**MySQL 5.7 (#1524)** is in extended support on Cloud SQL. Its official image, `mysql:5.7`, was last
built in 2023-12 (5.7.44), and only for linux/amd64. CloudBurrow pins that platform's manifest by
digest, so a linux/arm64 node can pull it too. A `MYSQL_5_7` instance is created where the
cluster's node runs linux/amd64 binaries: natively, or through an x86-64 `binfmt_misc` handler
registered with the `F` flag. Docker Desktop on Apple silicon registers Rosetta and
`qemu-x86_64` that way (measured 2026-11-18). The node is asked once. On a node that cannot run
the image, `instances.insert` is 501 and names why. The server starts with `ulimit -n 1048576`,
because mysqld 5.7 sizes its tables from the open-files limit, and containerd's default made it
OOMKilled.

A MySQL 5.7 instance serves its server, databases, users, database flags, restarts and
connections, backups and their restores, `instances.clone` and restores to a new instance (their
`mysqldump` steps are 8.0's, with the accounts from `SHOW CREATE USER`), and a major version
upgrade to `MYSQL_8_0` (#1524). Cloud SQL upgrades MySQL one major version at a time ("You can't
upgrade directly from MySQL 5.6 to MySQL 8.0 or from MySQL 5.7 to MySQL 8.4"), so its
`upgradableDatabaseVersions` is the next version only, and an upgrade that skips one is 400; the
console's Upgrade action offers the same. Read replicas (cascading ones too), `REGIONAL` and its
failover, `binaryLogEnabled` with clones to a point in time or to binary log coordinates,
`demote`/`demoteMaster`, external replicas synced with `mysqldump` and blue-green deployments
without a version change (Cloud SQL's "configuration staging", "MySQL 5.7 and later") are served
too (#1524): CloudBurrow's MySQL 8.0 steps run in 5.7's statements (`CHANGE MASTER TO`, `START
SLAVE`, `SHOW SLAVE STATUS`, `rpl_semi_sync_master`). A 5.7 or 5.6 server runs with its binary log
(`mysql-bin`, row format, `log_slave_updates`) and GTIDs on from its start, as every Cloud SQL for
MySQL instance has GTIDs and MySQL 5.6 turns them on only at startup, so GTID consistency is
enforced, as on Cloud SQL; its binary log starts afresh after its initialisation. What 8.0 keeps
with `SET PERSIST` is `SET GLOBAL` there: a REGIONAL instance's semi-synchronous replication is set
again when its server restarts. A point-in-time recovery stops at the first transaction committed
after the target by the binary log event's time, in seconds, as 5.7's and 5.6's GTID events carry no
commit timestamp (8.0.1 added it). A physical (XtraBackup) external sync is served too (#1524), with
XtraBackup 2.4 ([A physical sync](#external-primaries-1501-1524)). `flags.list` answers no flags for it. The console's version
picker offers it, and its instance page has the same Create read replica, high availability, point-in-
time clone, Demote and Create blue-green deployment actions as 8.0's.

**MySQL 5.6 (#1524)** is served the same way. Its official image, `mysql:5.6`, was last built in
2021-12 (5.6.51), only for linux/amd64, and is pinned by that manifest's digest
(`docker buildx imagetools inspect mysql:5.6`, 2026-11-18). It starts under the same open-files
limit, and serves and refuses what a MySQL 5.7 instance does; its upgrade is to `MYSQL_5_7`. Three
more are 400, as Cloud SQL documents them: a blue-green deployment ("your instance must run Cloud SQL
for MySQL version 5.7, 8.0, or 8.4"), a replica of a 5.6 read replica, as Cloud SQL logs a
replica's binary log on "MySQL 5.7 and later only", and a physical (XtraBackup) external sync
("MySQL 5.6 and 8.4 are not supported", #1524); the console offers neither of the first two. MySQL 5.6 has no
`super_read_only`, so a 5.6 replica is `read_only`; no `WAIT_FOR_EXECUTED_GTID_SET`, so a failover
waits with `WAIT_UNTIL_SQL_THREAD_AFTER_GTIDS`; no lossless (`AFTER_SYNC`) semi-synchronous
replication, so a REGIONAL 5.6 instance's standby acknowledges after the commit; no TLS certificate
of its own, so its replicas connect in the clear; and no `CREATE USER IF NOT EXISTS`, so its
replication users are made with `GRANT ... IDENTIFIED BY`.
`users.update` changes a password with `SET PASSWORD FOR ... = PASSWORD(...)`, because MySQL 5.6's
`ALTER USER` only expires one. MySQL 5.6 has no `SHOW CREATE USER`: a backup, a clone and an upgrade
carry each account as `CREATE USER ... IDENTIFIED BY PASSWORD` with its password hash, which 5.6
and 5.7 both read, and its `SHOW GRANTS` without that clause.

`databaseInstalledVersion` is read from the server. `maintenanceVersion` (#2416) is the release
of the image the instance's servers run, in Cloud SQL's format: the server's minor version, `R`
and the image's build date, and `00_00` (`POSTGRES_16_15.R20260921.00_00`; Google's own build
numbers are not CloudBurrow's, so the `00_00` is UNVERIFIED, re-read 2026-12-03:
https://docs.cloud.google.com/sql/docs/postgres/self-service-maintenance). Each version's releases are
`internal/components/cloudsqlmaintenance.go`, one digest-pinned image each; `POSTGRES_16` has
two, 16.14 and 16.15. `availableMaintenanceVersions` are the newer releases. A new instance runs
the newest; `maintenanceVersion` on `instances.insert` is 400, as Terraform says it "can not be
set during creation". `instances.patch` with a newer `maintenanceVersion` (`gcloud sql instances
patch --maintenance-version`) is self-service maintenance: a `SELF_SERVICE_MAINTENANCE`
operation that restarts the instance's read replicas, then the instance, on the release's image,
keeping their data. Refused with 400, as Google's self-service-maintenance pages document (read
2026-12-03; the wording and status are UNVERIFIED, re-read 2026-12-03:
https://docs.cloud.google.com/sql/docs/mysql/self-service-maintenance): an earlier version, another major version,
on MySQL another minor version, a stopped instance, and a version the instance does not have.
SQL Server instances answer no maintenance version, and a patch of one is 501. A clone keeps
its source's maintenance version. CloudBurrow's control endpoint
`POST /cloudburrow/v1/projects/{project}/instances/{instance}:setMaintenanceVersion` (not a
Cloud SQL API) puts an instance on any of its version's releases, older ones included.

Since #2432 the current majors each have an older release too: `POSTGRES_17` 17.10
(`POSTGRES_17_10.R20260707.00_00`), `POSTGRES_18` 18.4 (`POSTGRES_18_4.R20260707.00_00`) and
`MYSQL_8_4` an earlier build of 8.4.11 (`MYSQL_8_4_11.R20260912.00_00`, the index `mysql:8.4.11`
pointed at on 2026-09-12; a MySQL instance's self-service maintenance keeps its minor version).
"The latest maintenance version is applied in the next scheduled maintenance update"
(https://docs.cloud.google.com/sql/docs/postgres/maintenance, read 2026-12-03): a maintenance event
moves the instance, and each read replica it maintains first, to its version's newest release,
starting their servers on its image in `MAINTENANCE` operations. A primary behind its newest
release is given an event in its first maintenance window a week away (notifications come "at
least one week before maintenance is scheduled"); maintenance windows, deny maintenance periods,
a stopped instance and `instances.rescheduleMaintenance` (`IMMEDIATE`, `NEXT_AVAILABLE_WINDOW`,
`SPECIFIC_TIME`; `gcloud sql reschedule-maintenance`) apply to it as to any event (see
[Maintenance](#maintenance-1524)). How long after a release Google schedules the event is
UNVERIFIED (re-read 2026-12-03, the page above). A SQL Server instance's event only restarts it.

A backup records its source's maintenance version. `instances.restoreBackup` into an instance on
an older release of the same `databaseVersion` is 400 unless `ignoreMaintenanceVersion` is set
("the restore operation proceeds even if the target instance's maintenance version is older than
the source instance's maintenance version", the sqladmin v1 reference).
UNVERIFIED (re-read 2026-12-03, the reference and https://docs.cloud.google.com/sql/docs/postgres/backup-recovery/restore):
the status and wording, whether backups of another `databaseVersion` are compared, and whether
the source's version is read at the backup or at the restore. `gcloud sql backups restore` has no
flag for it, so the refusal stands there. Tests: `TestMaintenanceEventMovesToNewestRelease2432`
(fake clock), `TestRestoreBackupIgnoreMaintenanceVersion2432`,
`TestCloudSQLMaintenanceScheduleAndRestore2432` (compat, Go client and gcloud).

What is 501, each checked with `docker buildx imagetools inspect` on 2026-10-16 rather than assumed:

| `databaseVersion` | Why |
|---|---|
| `MYSQL_5_7`, `MYSQL_5_6` | Only on a node that runs no linux/amd64 binaries (see above): `mysql:5.7` and `mysql:5.6` are linux/amd64 only |
| `MYSQL_8_0_18` to `MYSQL_8_0_4x` | one 8.0 minor runs, `MYSQL_8_0` (8.0.46, the official image's); the 501 says to use it |
| `SQLSERVER_*` | Served once its user accepts Microsoft's licence (412 until then), on a node that runs linux/amd64 images: see [Cloud SQL for SQL Server](#cloud-sql-for-sql-server) |

A created primary or read replica answers `upgradableDatabaseVersions`, every newer served version of its
engine, and **`instances.patch` with a newer `databaseVersion` is a major version upgrade**, as
Cloud SQL's in-place upgrade (`gcloud sql instances patch --database-version`, Terraform's
`database_version`): a `MAJOR_VERSION_UPGRADE` operation, the instance `MAINTENANCE` meanwhile.
The server's data is dumped in its pod and kept on the host, the server is replaced by one of
the new version on a fresh volume, and the dump is loaded into it:

- **PostgreSQL:** `pg_dumpall`, so every role with its password hash and every database with its
  owners and privileges carry over, as they do through `pg_upgrade`.
- **MySQL:** the accounts (`SHOW CREATE USER` with the authentication string, `SHOW GRANTS`)
  and `mysqldump` of every database but the system schemas, which the new server initialises as
  its own version's. MySQL 8.4 removed `SET_USER_ID`; as its in-place upgrade does, it becomes
  `SET_ANY_DEFINER` and `ALLOW_NONEXISTENT_DEFINER`. Into MySQL 9.7 (#2829), which has no
  `mysql_native_password` plugin, an account that uses it is created with
  `caching_sha2_password` and then given back its plugin and hash in `mysql.user`, so it stays,
  with its grants, and cannot sign in.

If the new server cannot start or load the dump, the old version is started again from the same
dump and the operation fails with the reason, so the instance keeps its data. A downgrade or a
change of engine is 400.

**An instance with read replicas (#1421)** is upgraded as Cloud SQL documents: without
`includeReplicasForMajorVersionUpgrade` its replicas must be upgraded first, so a primary with
a replica on the older version is 400 saying so; with it the primary is upgraded, and then
every replica under it, level by level for cascading replicas, is rebuilt on the new version
from its upgraded primary (Cloud SQL "recreates the replicas"), each `MAINTENANCE` meanwhile.
A replica that fails is `FAILED` and the operation's error names it; the primary stays
upgraded. **A MySQL replica is upgraded on its own (#1462)**, before its primary, as Cloud SQL
documents: `instances.patch` of the replica with the newer version is a `MAJOR_VERSION_UPGRADE`
that rebuilds it on that version from its primary, which goes on replicating to it (MySQL
replicates from a source to a replica of the next version). The primary is then upgraded
without `includeReplicasForMajorVersionUpgrade`, and each of its replicas is rebuilt from the
new server. **A PostgreSQL replica is upgraded on its own too (#1524)**, as Cloud SQL documents:
"you must upgrade the read replicas before you upgrade the primary instance", and "The
replicated databases of an upgraded replica are available only after you upgrade the primary
instance." A PostgreSQL replica is a physical standby streaming its primary's WAL, which does not
cross major versions, so its `MAJOR_VERSION_UPGRADE` replaces its server with an empty one of the
newer version. The replica stays the primary's, `RUNNABLE`, at the new version, and replicates
nothing until the primary is upgraded to that version. The primary's upgrade, with or without
`includeReplicasForMajorVersionUpgrade`, then rebuilds it from the upgraded primary with
`pg_basebackup`, and it replicates again. The primary is not upgraded to an older version than a
replica upgraded on its own (400, with or without `includeReplicasForMajorVersionUpgrade`): its
rebuild would roll the replica back, and "After you upgrade a replica, you can't roll back the
database version of the replica" (upgrade-major-db-version-inplace, re-read 2026-11-18; the
refusal's wording is UNVERIFIED, re-read 2026-11-18). `includeReplicasForMajorVersionUpgrade` on the replica
does the same to its own cascading replicas. In between, `promoteReplica`, `stopReplica`,
`startReplica` and a `switchover` to it are 501: Google does not document what they do then.
An external replica (of a source representation instance) cannot be upgraded in place, as Cloud
SQL documents; that is 400 (the message is CloudBurrow's own). The console's instance page
offers **Upgrade** with the versions the instance can go to and **Include replicas**, and the
Create instance form's version picker lists every served version.

**The instances `up` runs stay as they are:** `postgres` and `mysql` cannot be patched,
restarted or deleted through the API; each answers 400 naming the `--services` flag that
starts and stops it.

**A created instance keeps its data while it exists, in either mode** (#1740). Its server has
a volume (a PersistentVolumeClaim of its own, deleted with the instance), so its users,
databases, procedures and rows are there after every restart Google makes without losing them:
a database-flag change, a tier or edition change, `instances.restart`, a failover, a demotion
or promotion. **What lasts past `stop` follows the instance's mode.** In persistent mode the
instance's record is kept in `cloudsql-instances.json` in the instance directory, so the
instance is there, with its data, after `stop` and `up`. In ephemeral mode no record is kept:
the next `up` removes every server an earlier run created, with its volume, and `delete`
removes the cluster and every volume in it. `TestCloudSQLInstanceWrites` checks that a user,
a database and a row are there after a flag change and after a restart, on both engines.

The console's **Cloud SQL instances** page lists every instance, with Create instance,
Delete and Restart; a created instance's page has **Edit instance** (tier, labels, database
flags, deletion protection, automated backups and their start time, sent as one
`instances.patch`).

### Backups, restores and clones (#1330)

`backupRuns.insert`, `list`, `get` and `delete`, `instances.restoreBackup` and
`instances.clone` are served, for created instances and for the servers `up` runs, so
`gcloud sql backups create`, `list`, `restore` and `delete` work.

- **A backup is a real dump**, taken with the mechanism `cloudburrow state save` uses for
  Cloud SQL: `pg_dump -Fc` of each database (or `mysqldump --single-transaction --routines
  --triggers --events` of each database but MySQL's own), run inside the server's pod, and
  kept on the host in `cloudsql-backups/<id>/` in the instance directory. A created
  PostgreSQL instance's `postgres` database is included, since Cloud SQL gives it to the
  application; on the server `up` runs it is the maintenance database and is left out.
- **A restore really restores**: `restoreBackup` drops every application database of the
  target and loads the backup's, ending the sessions connected to them, so the rows written
  after the backup are gone. `restoreBackupContext.instanceId` may name another instance of
  the same engine, as on Cloud SQL. **A created MySQL instance's backup has its users**
  (#1993): Cloud SQL's restore "takes the source instance's settings, databases, and users"
  ([restore](https://docs.cloud.google.com/sql/docs/mysql/backup-recovery/restore)), so a
  restore, a clone or a restore to a new instance drops the target's accounts and gives it the
  source's, with their passwords and grants (a deleted `'root'@'%'` stays deleted), and its
  IAM users; the system accounts are the target's own. `PROXY` grants and MySQL 5.6's
  accounts are not carried, and a backup taken before #1993 leaves the target's accounts as
  they are. PostgreSQL's roles and the MySQL server `up` runs keep the target's users. A MySQL
  backup runs as `cloudsqladmin` (`root` on `up`'s server, with the password it was started with).
- **`instances.clone`** creates a new instance with the source's settings, starts its server,
  and loads a dump of the source taken then; with `pointInTime` it recovers the source to that
  time (next section), and with `binLogCoordinates` (#1421) to a position in a MySQL source's
  binary log: the newest base at or before the coordinates is loaded and the binary log
  replayed up to the first transaction starting at or after `binLogPosition`, so every
  transaction that started before it is in the clone. It needs `binaryLogEnabled`, as Cloud SQL
  does; `binLogCoordinates` on PostgreSQL, with `pointInTime`, on an instance without binary
  logging, or before its first base is 400. `databaseNames` is SQL Server's ("(SQL Server
  only) Clone only the specified databases"), and is 400 on PostgreSQL and MySQL. `gcloud sql
  instances clone --bin-log-file-name --bin-log-position` works, and the console's page of a
  MySQL instance with binary logging has **Clone to binary log position**.
- **`settings.backupConfiguration`** (`enabled`, `startTime`, `backupRetentionSettings`) is
  recorded and answered. **An automated backup is taken at `startTime` (UTC) only if
  CloudBurrow is running then**; a start time that passes while it is stopped is not made up
  afterwards. The newest `retainedBackups` automated backups (7 by default) are kept;
  `backupRetentionSettings.retentionUnit` other than `COUNT`, or `retainedBackups` outside 1 to
  365, is 400, as on Cloud SQL. On-demand backups are kept until they are deleted.
  `pointInTimeRecoveryEnabled` and `binaryLogEnabled` turn on point-in-time recovery (next
  section).
- **Persistence follows the instance's mode**: in persistent mode the dumps and their records
  (`cloudsql-backups/backups.json`) survive `stop` and `up`; in ephemeral mode the next `up`
  removes them. Deleting a created instance deletes its backups, except a `FINAL` one (below).

The operation is `BACKUP_VOLUME`, `RESTORE_VOLUME` or `CLONE`, `RUNNING` until the dump or the
load is done. The console's instance page has a **Backups** tab with **Create backup**,
**Restore**, **Delete backup** and **Clone**.

**The project-level Backups API (#1462).** `projects/{project}/backups/{id}` names the same
backups: `CreateBackup` takes an `ON_DEMAND` one as `backupRuns.insert` does, `ListBackups`
lists the project's (filter by `instance`, `type` and `state`, joined by `AND`), `GetBackup`,
`UpdateBackup` and `DeleteBackup` read, change and delete one, and `restoreBackup` with `backup`
restores one by its name. `ttlDays` or `expiryTime` expire a backup on the retention clock.
`UpdateBackup` changes any backup's `description`, and the retention (`ttl_days`,
`expiry_time`) of a `FINAL` backup only, as Cloud SQL documents. **Final backups**:
`instances.delete` with `enableFinalBackup` dumps the instance before it is removed (when the
dump fails the instance is kept), and the `FINAL` backup outlives the instance, with
`instanceDeletionTime`, for `finalBackupTtlDays` (30 by default) or until
`finalBackupExpiryTime`. `gcloud sql backups list` without `--instance`, and `describe` by name,
use this API. The console's instance page offers **Delete with final backup**, **Edit project
backup**, **Restore project backup** and **Delete project backup**, which reach a final backup
whose instance is gone from any instance's page.

### Physical backups (#2418)

`backupRuns.insert` with `backupKind` `PHYSICAL` takes a physical copy of
the server's data directory instead of a logical dump; `backupRuns.get`,
`list` and the Backups API's `backups.get` answer the run's `backupKind`,
`SNAPSHOT` for every other backup. Google documents only the enum
(`SqlBackupKind`: "Snapshot-based backups", "Physical backups"), and gcloud
has no flag for it, so the choices below are CloudBurrow's (UNVERIFIED,
re-read 2026-12-03: the `SqlBackupKind`, `backupRuns` and backups pages):

- **PostgreSQL**: `pg_basebackup` in tar format with the WAL the copy needs
  (`-X fetch`), run in the server's pod and streamed to the instance
  directory (`<backup>/physical.tar`); CloudBurrow's own folders in the
  data directory (the point-in-time recovery archive) are left out.
- **MySQL 8.0 and later**: the clone plugin's `CLONE LOCAL DATA DIRECTORY`,
  beside the data directory on the server's volume, tarred out and removed.
  The plugin is installed for the clone and uninstalled after when the
  server did not have it. The clone plugin copies InnoDB data only, as
  MySQL documents.
- **MySQL 5.6 and 5.7** (#2667), which have no clone plugin: Percona
  XtraBackup 2.4 ("It can back up data from InnoDB, XtraDB, and MyISAM
  tables on MySQL 5.1, 5.5, 5.6 and 5.7 servers"), the official
  `percona/percona-xtrabackup:2.4` image the physical external sync of a
  `MYSQL_5_7` replica runs (linux/amd64 only, as the servers' images are,
  so emulated on an arm64 node). It runs in an ephemeral container added
  to the server's pod, with the server's volume mounted read-only where the
  server has it, connects over the pod's loopback as CloudBurrow's
  administrative account, copies the data directory while the server
  runs, and prepares the copy (`xtrabackup --prepare`), which is tarred
  out as MySQL 8.0's clone is and restored the same ways (a swap of the
  data directory; a scratch server in 5.6's and 5.7's options where no
  swap is made). The container ends when the backup does.
- **SQL Server** (#2667): Google documents nothing of what a SQL Server
  physical backup holds; SQL Server's own physical backup is `BACKUP
  DATABASE`, which copies a database's pages and the log it needs. A
  `PHYSICAL` run is that: a copy-only `BACKUP DATABASE` of each user
  database with the server's logins, the files a `SNAPSHOT` run of SQL
  Server holds too (see SQL Server's backups), marked physical, and
  restored by `RESTORE DATABASE`, into the instance or another one. Unlike
  a `SNAPSHOT` of SQL Server, which restores into another edition of the
  same release, a `PHYSICAL` one restores only into the same
  `databaseVersion` (400 otherwise), as on the other engines.
- **The console** has no choice of backup kind: Google's **Create backup**
  page takes a description only ("On the Create backup page, add a
  description, if needed, and click Create",
  backup-recovery/backing-up, read 2026-12-13), and gcloud has no flag, so
  a physical backup is taken through the API; the console's backups list
  and restore take one like any other.
- **Restore into a created primary instance** (#2445: `restoreBackup`,
  a restore to a new instance): the target's data
  directory is swapped for the copy, as a physical restore does. The copy
  is unpacked beside the data directory on the server's volume, with the
  server's own configuration and identity (PostgreSQL's `postgresql.conf`,
  `postgresql.auto.conf`, `pg_hba.conf`, `pg_ident.conf`; MySQL's
  `auto.cnf`, `mysqld-auto.cnf` and TLS files); the server's Deployment is
  scaled to none; a Job of the server's own image, with its volume,
  replaces the data directory by the copy; and the server starts on it,
  replaying the log the copy holds. The copy's databases, users and
  passwords are then the instance's, as "Restoring from a backup ...
  overwrites all of the current data on the instance". The server is
  started again whether or not the swap went through.
- **High availability** (#2445): on a `REGIONAL` instance the standby
  replicates the primary's data directory, which the swap replaces. Before
  the swap the primary's synchronous replication is turned off and the
  standby's server and volume are removed; after it the standby is made
  again from the restored primary, as when the instance was created
  (`pg_basebackup`; MySQL's dump with its GTIDs), and synchronous
  replication is turned on again. The restore ends once the standby
  streams synchronously, so a commit right after it already waits for the
  standby, and a failover reaches the restored data.
- **Read replicas** (#2445): "If you are restoring to an instance with
  read replicas, then you must delete all replicas and recreate them after
  the restore operation completes" (backup-recovery/restore, MySQL and
  PostgreSQL, re-read 2026-12-12) and "You cannot restore the primary
  instance of a replica while the replica exists" (replication): a
  restore, of either kind of backup and on every engine, into a primary
  with read replicas is 400 naming them, and one into a read replica,
  which is read-only, is 400 too (both messages' wording UNVERIFIED).
- **Backup and DR**: the Backup and DR Service's backups of an instance
  are `SNAPSHOT` (Google documents no way to choose their kind, and
  `backupKind` is output only), so a Backup and DR restore loads a dump
  and never meets a physical copy. Its restore into an instance is run by
  `TestBackupDRCloudSQLRestore`, and is refused like any other into a
  primary with read replicas.
- **The servers `up` runs** are not created instances: the copy is started
  as a scratch server, on a socket only, with the target's own binaries,
  and its databases are loaded into the target.
- Either way a physical backup restores only into an instance of the same
  `databaseVersion` (400 otherwise), as Cloud SQL's backups page says of
  every backup.
- **Point-in-time recovery**: each backup, of either kind, also takes the
  instance's recovery base. A restore into an existing PostgreSQL or MySQL
  instance, of either kind of backup, drops its recovery bases and archived
  log (on its volume and in the backup store) and takes a new base, as
  "When you restore an existing instance using a backup, these archive logs
  are deleted and won't be available to perform a PITR. Only new logs
  generated after the restore is complete can be used for PITR"
  (backup-recovery/restore, re-read 2026-12-12).

Tested by `TestCloudSQLPhysicalBackups2418` (official Go client and
connector: the servers `up` runs, both engines, created PostgreSQL and
MySQL instances restored in place by the swap, and to a new instance),
`TestCloudSQLPhysicalBackupsMySQL57_2667` and
`TestCloudSQLPhysicalBackupsMySQL56_2667` (#2667: a created `MYSQL_5_7`
and `MYSQL_5_6` instance's XtraBackup copy, restored in place by the swap
and to a new instance, the rows, version and users checked, and the 400
into another version), `TestCloudSQLServerPhysicalBackup2667` (SQL
Server; it runs only for a person who accepts Microsoft's licence, and
no CloudBurrow run does; unit `TestSQLServerPhysicalBackup2667` checks it
against the stand-in server),
`TestCloudSQLPhysicalRestoreHighAvailability2445` (a `REGIONAL` PostgreSQL 17
and MySQL 8.4 instance restored by the swap: the backup's rows, a row
committed after the restore, and both read back after `instances.failover`
onto the rebuilt standby), `TestCloudSQLPhysicalRestoreReplica2445` (the
400s into a primary with a replica and into the replica, then the restore
once the replica is deleted) and `TestGcloudSQLPhysicalBackups2418` (`gcloud sql backups
create`, `describe` showing `backupKind`, `restore`).

### Point-in-time recovery (#1330)

`settings.backupConfiguration.transactionalLogStorageState` (output only) is `DISK` on an
Enterprise edition MySQL or PostgreSQL instance with point-in-time recovery (#1524, 2026-12-02):
its logs stay on the instance's disk, as Google's instances created before the move to Cloud
Storage keep them. On Google, Enterprise instances created with PITR after 2023-08-11 (MySQL) or
2023-01-09 (PostgreSQL) store their logs in Cloud Storage as well (backup-recovery/restore, read
2026-12-05). A local instance has no creation date that early, so here the Enterprise edition
stands in for those older instances, which keeps the switch and the upgrade's automatic switch
reachable.

An Enterprise Plus instance is `CLOUD_STORAGE` from the start (#2550): "All Cloud SQL Enterprise
Plus edition instances store their binary logs [write-ahead logs] used for PITR in Cloud Storage"
(backup-recovery/restore, MySQL and PostgreSQL, read 2026-12-05). This covers `instances.insert`
(with `settings.edition` `ENTERPRISE_PLUS`, or by default on MySQL 8.4 and PostgreSQL 16 and
later), a clone and a restore to a new instance. There is no `DISK` phase. Its log is shipped to the
backup store as a switched instance's is, a recovery replays it from there, and the switch is
refused as already storing in Cloud Storage. `instances.patch` taking an Enterprise instance to
`ENTERPRISE_PLUS` (`gcloud sql instances patch --edition=enterprise-plus --tier=...`, or the
console's Upgrade edition) "switches the log storage location to Cloud Storage automatically"
(configure-pitr, read 2026-12-05). If the log is on disk, the instance goes to
`SWITCHING_TO_CLOUD_STORAGE` at once and to `SWITCHED_TO_CLOUD_STORAGE` after
`transactionLogRetentionDays`, as with the switch ("takes approximately the duration of the
transactionLogRetentionDays PITR configuration setting to complete the switch",
upgrade-cloud-sql-instance-to-enterprise-plus-in-place). An instance without the log, or whose log
is turned on in the same patch, is `CLOUD_STORAGE`. Going back to Enterprise leaves the log in
Cloud Storage. UNVERIFIED (re-read 2026-12-05,
https://docs.cloud.google.com/sql/docs/mysql/backup-recovery/configure-pitr): Google does not name
the states an upgraded instance passes through, so the switch's states are used here. Tested by
`TestCloudSQLLogsEnterprisePlus2550`, `TestCloudSQLLogsUpgradeSwitch2550` and
`TestCloudSQLLogsSwitchReplicaRefused2550`, all using the official Go client.

`instances.patch` with `switchTransactionLogsToCloudStorageEnabled: true` (`gcloud sql instances
patch --switch-transaction-logs-to-cloud-storage`) switches them into the backup store, Cloud
SQL's Cloud Storage (#2422; configure-pitr's "Switch transaction log storage to Cloud Storage",
MySQL and PostgreSQL, read 2026-12-03). The state goes to `SWITCHING_TO_CLOUD_STORAGE` at once and
to `SWITCHED_TO_CLOUD_STORAGE` once the retention clock has passed `transactionLogRetentionDays`
after the switch ("takes approximately the duration of the transaction log retention period"),
with no restart. Each closed log file is shipped into `<backup store>/transaction-logs/<instance>`
at the switch, each minute, after each base and before each recovery: PostgreSQL's archived WAL
segments are moved there, and a point-in-time clone's `restore_command` replays them from the
store; MySQL's closed binary logs are copied there (Cloud SQL "still retains copies of binary logs
on disk" for replication), and the clone's stop is found in the store's copies. The replay reads
the store's copies too (#2478): "Cloud SQL uses transaction logs from Cloud Storage for PITR", and
keeps its disk copies only for the shorter of `transactionLogRetentionDays` and the
`expire_logs_days` or `binlog_expire_logs_seconds` flags (configure-pitr, "Transaction log storage
and configuration after the switch", read 2026-12-05), which MySQL itself enforces on the server's
copies, as it does a `PURGE BINARY LOGS`. The image has no `mysqlbinlog` (and it is GPL), so the
files from the base's to the stop's are copied into the clone as the relay log of a replication
channel of its own (`cloudsqlpitr`), and the clone's applier runs them from the base's position
(`CHANGE REPLICATION SOURCE TO RELAY_LOG_FILE=..., RELAY_LOG_POS=...`) until the stop's
(`START REPLICA SQL_THREAD UNTIL RELAY_LOG_FILE=..., RELAY_LOG_POS=...`); a copy keeps the
source's positions, and the channel is reset afterwards. A recovery into a range the server has
purged from its disk therefore works from the store alone. On MySQL 5.7 the clone's replication
repositories are put in tables first, as a channel needs. MySQL 5.6 has no channels, so its
clone's default channel takes the store's files as its relay log instead (#2550): its replication
is reset, the files are named and indexed as its own relay log (`relay_log_basename`,
`relay_log_index`), and 5.6's `CHANGE MASTER TO RELAY_LOG_FILE=..., RELAY_LOG_POS=...` and `START
SLAVE SQL_THREAD UNTIL RELAY_LOG_FILE=..., RELAY_LOG_POS=...` apply them. A stop at a file's first
transaction, with only the file's header events before it, is moved to the previous file's
closing Rotate event, the same point: 5.6's applier checks the stop only once past the header of a
file it opens, and applied one transaction too many there. Google's switch leaves
out no MySQL version (configure-pitr's refusals are SQL Server, a replica, no log, and already
switching or switched; read 2026-12-12), so 5.7 and 5.6 switch as 8.0 does;
`TestCloudSQLPITRFromStoreLegacy2550` runs both where the node runs linux/amd64 images. A clone to `binLogCoordinates` reads the coordinates' file
from the store too. Prune drops the store's files with the bases they served. Refused, with
Google's messages: SQL Server ("Switching the storage location of the transaction logs used for
PITR is not supported for instances with database type %s."), a replica, an instance without the
log ("PostgreSQL/MySQL transactional logging is not enabled on this instance."), one switching
or switched, and the switch with any other update in the same request ("You can't make additional
updates to the instance in the same request"; an empty `settings`, which gcloud sends, is not an
update). `instances.insert` with it is 400 (UNVERIFIED, re-read 2026-12-03,
https://docs.cloud.google.com/sql/docs/postgres/backup-recovery/configure-pitr: Google documents the field for patch only). A clone or restored instance is a new server: on Enterprise its log is on its own disk (`DISK`),
and on Enterprise Plus it is in Cloud Storage (`CLOUD_STORAGE`). SQL Server's refusal is tested only
by a unit test (`TestSwitchLogsRefusals2550`), because no SQL Server instance is created unless its
user accepts Microsoft's licence. A replica's refusal is tested through a real MySQL replica.

A created instance with `settings.backupConfiguration.pointInTimeRecoveryEnabled`
(PostgreSQL) or `binaryLogEnabled` (MySQL) keeps the engine's own transaction log beside its
data, on the server's volume, and `instances.clone` with `cloneContext.pointInTime` makes a new
instance holding the source's databases as they were at that time, to the microsecond. So
`gcloud sql instances create --enable-point-in-time-recovery` (or `--enable-bin-log`) and
`gcloud sql instances clone SRC DEST --point-in-time T` work.

- **PostgreSQL** runs with `archive_mode=on` and an `archive_command` that copies each
  finished WAL segment into `cloudsql-pitr/wal/` next to the data directory; turning it on
  through `instances.patch` restarts the server with it. A **base** is a `pg_basebackup` into
  `cloudsql-pitr/base/`. A recovery forces a commit and a WAL switch on the source, so the log
  past the target is archived, copies the newest base taken before the target into a scratch
  data directory, and starts a second `postgres` on it, on a Unix socket only, with
  `restore_command`, `recovery_target_time` and `recovery_target_action = 'promote'`.
  PostgreSQL replays the WAL up to the target (a commit at exactly the target is kept,
  `recovery_target_inclusive`); the recovered server is dumped with `pg_dump` as a backup is,
  loaded into the clone, and stopped and removed.
- **MySQL**'s binary log is on in MySQL 8.4 by default; a **base** is a `mysqldump
  --single-transaction --source-data` of the application databases into
  `cloudsql-pitr/base/`, which records the binary log position it is consistent with. The
  image has no `mysqlbinlog`, so the replay is MySQL's own replication applier: the clone
  loads the base, then replicates from the source as a temporary replication user, from the
  base's position, with `START REPLICA UNTIL` the position of the first transaction committed
  after the target, and stops there; the replication setup is then removed. The stop position
  is found by reading the binary logs' (anonymous) GTID events, whose
  `immediate_commit_timestamp` is in microseconds (`firstCommitAfter`). Account changes made
  after the base are replayed too, as they are part of the binary log.
- **Bases are taken** when the instance's server first serves with recovery on, and with each
  of its backups (on demand or automated). A base's time is the first whole second after it
  was complete, by the server's clock. **A base that fails fails its backup**: the backup run
  is `FAILED`, with the error, and its operation fails.
- **The recovery window** is reported by `projects.instances.getLatestRecoveryTime` as
  Google documents it: `earliestRecoveryTime` is the oldest base's time, and
  `latestRecoveryTime` is the server's clock now. A `pointInTime` outside it is 400, naming the
  window. The log lives on the server's volume, so a restart of the server keeps it, in either
  mode, and deleting the instance deletes it.
- **Retention:** `transactionLogRetentionDays` is applied as Google documents it: 1 to 7 days
  on the Enterprise edition, 1 to 35 on Enterprise Plus (out of range is 400), 7 or 14 days
  by default, and returned with the default when it is not set. A sweep, each minute, after
  each base and after the clock is advanced, drops every base older than the newest one
  complete by the window's start, with the log only those needed: PostgreSQL's archived WAL
  segments before the kept base's start (`pg_archivecleanup` with its `backup_label`), MySQL's
  binary logs before the kept base's file (`PURGE BINARY LOGS TO`). `earliestRecoveryTime` is
  then the later of the oldest base and the window's start.
- **The retention clock** is a CloudBurrow extension, so a test need not wait days, as Secret
  Manager's clock is (#1278): `POST /cloudburrow/v1/clock:advance` on the Cloud SQL Admin
  endpoint, with `{"duration": "86400s"}`, ages the log already kept by that much, sweeps, and
  answers `{"now": …}`. The servers' own clocks do not move, so a `pointInTime` is still read on
  them: log written before the advance is a day older, log written after it ages from when it
  was written. The clock only moves forward, and starts again at the real time on `up`.
- **What is not recovered to a time:** the servers `up` runs (`postgres`, `mysql`) keep no
  log, and a clone to a time of one is 400 saying so; a read replica takes no base.
- **The Backup and DR Service** (#1433, #1425): with `--services backupdr`, a backup plan
  association enrolls an instance in a backup vault and its backups are real backup runs kept as
  that service's ([backupdr.md](backupdr.md)). `instances.pointInTimeRestore` (gcloud's `sql
  instances point-in-time-restore DATASOURCE TARGET POINT_IN_TIME`) checks its request as Google
  does (the datasource's format, `targetInstance`, `pointInTime`, `preferredSecondaryZone` not
  equal to `preferredZone`, each a 400 naming the field), resolves the datasource
  (`projects/…/locations/…/backupVaults/…/dataSources/…`) to its instance and creates the target
  by the clone-to-a-time path above; `instances.restoreBackup` with `backupdrBackup` restores a
  Backup and DR backup into an instance, even after its source was deleted. Without
  `--services backupdr` both answer 501 saying the service is not served, creating nothing; the
  same recovery is then `instances.clone` with `cloneContext.pointInTime`.

### High availability (#1408)

On Cloud SQL, `availabilityType: REGIONAL` makes an instance a primary and a standby in a second
zone of the region, its disk replicated synchronously to the standby, so a transaction is
committed only once both have it; `instances.failover` moves the instance to the standby, which
keeps the connection name and the IP address, with no committed transaction lost.

This used to be 501, on the reasoning that a standby built from CloudBurrow's replicas, which
replicate asynchronously, could lose transactions in a failover. **The user's decision
(2026-10-16):** build it on the engines' own synchronous replication instead, so a failover
loses no committed transaction, as Google's regional standby does not; commits on an HA instance
wait for the standby, as on Google. The design:

- **Two servers, one endpoint.** A `REGIONAL` instance `NAME` is two Deployments,
  `sqlinst-NAME` (the server it was created with) and `sqlha-NAME`, each with its own volume.
  The instance's Service, `sqlinst-NAME`, selects whichever is the primary, so the host tunnel,
  the connector route on 3307 and the instance's read replicas always reach the primary, as
  Memorystore's Standard tier does (#1385). The standby serves no client and is not an instance:
  `instances.list` does not list it, and it is not in `replicaNames`. `gceZone` is the primary's
  zone and `secondaryGceZone` the standby's (`REGION-a`, `REGION-b`; every server runs in the one
  kind cluster, so the zones are reported, as replica regions are, #1381).
- **PostgreSQL:** the standby is a `pg_basebackup` of the primary streaming from the Service as
  `application_name` `cloudsqlstandby`; the primary has `synchronous_standby_names =
  'cloudsqlstandby'` and `synchronous_commit = on`, so a commit returns once the standby has
  flushed its WAL to disk. That is Cloud SQL's guarantee (the regional disk is written in both
  zones before a write is acknowledged); `remote_apply` would also wait for the standby to
  replay it, which Cloud SQL does not promise and the standby, serving no reads, does not need.
  Read replicas stream as `walreceiver`, so a replica never stands in for the standby.
- **MySQL:** lossless semi-synchronous replication (`rpl_semi_sync_source` and
  `rpl_semi_sync_replica`), GTID-based, from the user `cloudsqlstandby`:
  `rpl_semi_sync_source_wait_point = AFTER_SYNC` (the commit becomes visible only once the
  standby has acknowledged it), `wait_for_replica_count = 1`, `wait_no_replica = ON`, and
  `rpl_semi_sync_source_timeout = 4294967295` ms, the largest MySQL takes. MySQL cannot be told
  never to fall back to asynchronous replication: when a commit has waited that long, about
  49.7 days, with no acknowledgement, it falls back, and `Rpl_semi_sync_source_status` turns
  `OFF`. Until then a commit with no standby connected waits. The standby is filled from the
  primary as a read replica is (a `mysqldump` with its GTIDs as purged), and its accounts are
  copied with `SHOW CREATE USER` and `SHOW GRANTS`, with the binary log off, so they are there
  when it is promoted.
- **Failover.** `instances.failover` (with `failoverContext.settingsVersion`: a stale one is
  412, as on Cloud SQL; a `ZONAL` instance is 400) answers a `FAILOVER` operation that: points
  the Service at the standby; stops the primary's server; promotes the standby
  (`pg_promote()`; MySQL stops its receiver, waits for every received transaction to be applied,
  and drops its source); and rebuilds the old primary from the new one as the new standby, as
  Cloud SQL makes a new standby after a failover. The connection name, the host port and the
  connector reach the new primary; clients reconnect to the same endpoint. `gceZone` and
  `secondaryGceZone` swap. The promoted server's Deployment is not changed, so it does not
  restart; each server records the failover it was last rebuilt at, and keeps its data across
  restarts otherwise.
- **The window with no standby.** From the promotion until the new standby is streaming, the
  new primary has none, and commits do not wait: PostgreSQL's `synchronous_standby_names` and
  MySQL's semi-synchronous source are set once the standby streams, and the operation is
  `DONE` then. No failover can happen in that window, as there is nothing to fail over to, so
  no committed transaction can be lost; it is the same as Cloud SQL rebuilding a standby.
- **ZONAL ⇄ REGIONAL.** A patch to `REGIONAL` adds the standby (the primary does not restart),
  and to `ZONAL` turns synchronous replication off and removes the standby; the instance keeps
  the server it was left on.
- **Backups, import and export, point-in-time recovery, upgrades** run in the server the Service
  selects, so in the primary after a failover. Read replicas follow the primary: they replicate
  from the Service (PostgreSQL follows the new timeline: the old primary is shut down fast, so
  it has sent every replica the same WAL as the standby, and an HA primary keeps
  `wal_keep_size = 256MB`, so a replica reconnecting finds the new timeline's WAL). A read
  replica can be `REGIONAL` itself (#1524): "Configuring a read replica for high availability is
  done the same way as for a primary instance" (manage-replicas, re-read 2026-12-01). Its standby
  replicates from the replica's server (a PostgreSQL cascading standby, which streams
  asynchronously, as PostgreSQL's cascading replication only can; a MySQL semi-synchronous replica
  of it), and `instances.failover` of the replica points the standby at the primary, where the old
  server left off, instead of promoting it, so the replica stays a read replica; the old server is
  rebuilt as its standby (`TestCloudSQLRegionalReadReplicaFailover1524`,
  `TestGcloudSQLRegionalReplica1524`, `TestTerraformSQLRegionalReplica1524`). A replica of an
  external server is made `REGIONAL` by `instances.patch` too (501 before, #1524 round 4,
  2026-12-02): its standby is a replica of its server; a MySQL one fails over to a server that
  replicates from the source with the source representation's user, from where the old one left
  off (`TestCloudSQLExternalReplicaRegionalByPatch1524`: the Go client's patch, a failover, then
  gcloud's `--availability-type=zonal` and `regional`). A `REGIONAL` primary has a DR replica and switches over (#1524):
  the old primary becomes the new one's replica and keeps `REGIONAL`, its standby rebuilt as a
  standby of it; a `REGIONAL` DR replica, promoted, makes its standby synchronous
  (`TestCloudSQLSwitchoverRegionalPrimary1524`). A PostgreSQL replica of a `REGIONAL` primary is a
  base backup of it, its `synchronous_standby_names` included; promoted (`promoteReplica` or a
  switchover) as a `ZONAL` instance, it drops that setting, which no standby of its own would
  satisfy, so its writes do not wait for one.
- **Not built:** automatic failover when the primary's pod fails (a pod that fails is restarted
  in place, as for a `ZONAL` instance; fail over with `instances.failover`), and the
  point-in-time recovery log of the old primary is not carried to the new one (a recovery to a
  time before the failover recovers from a base taken after it, or is 400). The standby has a
  volume of its own in either mode, so a restart of its server keeps its data.

`TestCloudSQLHighAvailability` checks it on both engines through the official client and
connector: rows written before a failover are all there after it, through the same connection
name, and the new primary has a synchronous standby of its own.

The console's instance page shows **Point-in-time recovery**, the earliest and latest recovery
times, and a **Point-in-time restore** action (a new instance ID and a time); **Create
instance** and **Edit instance** have a **Point-in-time recovery** checkbox, and **Edit
instance** has **Retained automated backups** and **Transaction log retention (days)**, sent in
the same `instances.patch` and refused, in the API's words, out of range.

### The Cloud SQL connectors (#1330)

The official connectors reach both servers by connection name, as they reach Cloud SQL. Point
the connector's Admin API at CloudBurrow and change nothing else:

```go
import (
    "cloud.google.com/go/cloudsqlconn"
    "cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
)

cleanup, err := pgxv5.RegisterDriver("cloudsql-postgres",
    cloudsqlconn.WithAdminAPIEndpoint("http://"+os.Getenv("CLOUDBURROW_SQLADMIN_ENDPOINT")+"/"))
db, err := sql.Open("cloudsql-postgres",
    "host="+project+":us-central1:postgres user=cloudburrow dbname=cloudburrow sslmode=disable")
```

MySQL is the same with `cloud.google.com/go/cloudsqlconn/mysql/mysql`, the instance `mysql`,
and `MYSQL_PASSWORD`. The connector sends a credential to the Admin API, which needs one the instance issued (#3413):
ADC after `eval "$(cloudburrow env)"` (the fixture), `cloudsqlconn.WithTokenSource` with the
instance's token, or, in a pod, its metadata server's token.

What happens underneath is what Cloud SQL does:

1. `connectSettings` returns the instance's **server CA**, the connector listener's host
   (`127.0.0.1` unless `--cloudsql-connector` says otherwise) as its `PRIMARY` address,
   and a DNS name, `{instance}.{project}.us-central1.sql.cloudburrow.internal`. Each instance's
   CA is generated on the host the first time it is needed and kept, with its key, in
   `cloudsql-{instance}-server-ca.json` in the instance directory (mode 0600). It is never
   printed, and it stays the same across restarts, so a connector's cached copy stays valid.
2. `generateEphemeralCert` signs the connector's public key with that CA, for one hour.
3. The connector dials that address at **port `3307`** with TLS 1.3. A listener in the `cloudburrow` process
   picks the instance by the DNS name. It presents a certificate signed by the instance's CA,
   with `project:instance` as its CN, which is what the connector checks. It requires the client
   certificate that was issued for that project's instance, and then forwards the connection to
   the server.

#### Running two instances with the connectors

**Port 3307 is fixed.** It is a constant in every connector (`serverProxyPort` in
`cloud.google.com/go/cloudsqlconn`, and the same in the Java and Python connectors and the Auth
Proxy), so `--port-base` does not move it. What Cloud SQL varies between instances is the
address, and that is what a second CloudBurrow instance varies too (#1364):
`--cloudsql-connector host:port` (`CLOUDBURROW_CLOUDSQL_CONNECTOR`, `cloudsqlConnector` in the
file) is where the listener binds, and `connectSettings` reports its host. When it is set,
`cloudburrow env` exports it as `CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT`. `up` records the
address in the instance's state directory (`cloudsql-connector.json`), so
`cloudburrow env --name … --state-dir …` reports it without the flag being passed again (#1571);
an `up` at the default removes the record.

- **Linux: another loopback address, nothing else changes.** All of `127.0.0.0/8` is routed to
  `lo` with no setup, so `--cloudsql-connector 127.0.0.2:3307` binds without root, and an
  unmodified connector dials `127.0.0.2:3307`. This is as faithful as the first instance.
- **macOS: another port, and a dialer in the application.** Only `127.0.0.1` exists on `lo0`;
  adding `127.0.0.2` takes `sudo ifconfig lo0 alias 127.0.0.2`, which CloudBurrow does not ask
  for (if you run it yourself, the Linux form works). So the second instance takes another port,
  `--cloudsql-connector 127.0.0.1:23307`, and the application redirects the connector's dial,
  which still goes to the reported address at 3307. The Go connector supports that with its own
  documented option, `WithDialFunc`, and still runs the whole handshake itself:

  ```go
  listener := os.Getenv("CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT") // 127.0.0.1:23307
  cloudsqlconn.WithDialFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
      return (&net.Dialer{}).DialContext(ctx, network, listener)
  })
  ```

  The Java and Python connectors and the Auth Proxy document no option that changes the port
  they dial, so an application using them reaches only the instance on 3307: run it against
  that instance, one at a time.

The option that needs no root and changes nothing in the application is the loopback address, so
that is the one to use where it exists. A port is the fallback where it does not, and it is not
the default: an unmodified connector against a moved port would dial whichever instance holds
3307 and fail its CA check. `TestCloudSQLConnectorDialsBothServers` redirects only when the
instance's listener is on another port.

An instance whose address is taken still starts, and the rest of the Admin API serves.
`connectSettings` and `generateEphemeralCert` answer 503 naming the CloudBurrow instance that
holds it (each listener records its instance name and PID in the user's temporary directory
while it serves) and the setting that moves it.

Verified with `cloud.google.com/go/cloudsqlconn` on both servers, with Google's Auth Proxy
(`cloud-sql-proxy` 2.19.0) in a pod, below, and with the same release's linux/amd64 binary in
the compat tools container, on an internal Docker network whose one route is the instance (#2280).

**The Auth Proxy binary (#1421).** Google's `cloud-sql-proxy` runs against an instance unchanged,
pointed at it by its own flags:

```sh
cloud-sql-proxy --sqladmin-api-endpoint "$CLOUDSDK_API_ENDPOINT_OVERRIDES_SQL" \
  "${GOOGLE_CLOUD_PROJECT}:us-central1:postgres?port=6432" "${GOOGLE_CLOUD_PROJECT}:us-central1:mysql?port=6306"
psql "host=127.0.0.1 port=6432 user=cloudburrow dbname=cloudburrow sslmode=disable"
```

`--sqladmin-api-endpoint` is the Admin API's URL, which `cloudburrow env` exports as
`CLOUDSDK_API_ENDPOINT_OVERRIDES_SQL`, and the project is the `GOOGLE_CLOUD_PROJECT` it exports.
Keep the braces: in zsh, macOS's default shell, an unbraced variable followed by `:us-central1`
takes `:u` as its (uppercase) modifier, so a project `demo-a` gives `DEMO-As-central1:postgres`,
which the proxy refuses as a connection name. The proxy signs in to
the Admin API with the instance's own credentials file, which `cloudburrow env` exports as
`GOOGLE_APPLICATION_CREDENTIALS` (or name it with `--credentials-file`). Without either it uses whatever
Google login it finds on this machine, and a credential the instance did not issue is a 401 (#3413). `--auto-iam-authn` signs in as an IAM user, with a token CloudBurrow minted, by the path the Go
connector's `WithIAMAuthN` takes (see [IAM database authentication](#iam-database-authentication-1944);
the proxy itself has not been run with it). The proxy then
calls `connectSettings` and `generateEphemeralCert` and dials the reported address at 3307. It
has no flag for that port (its `--port` is the local listener's), so it reaches only the instance
whose connector holds 3307. Against an instance started with `--cloudsql-connector` on another
port, use a connector with a dial option, as above.

`make cloud-sql-proxy` downloads the release from Google's bucket
(`storage.googleapis.com/cloud-sql-connectors/cloud-sql-proxy/v2.19.0/`) to
`bin/cloud-sql-proxy/`, and checks it against the SHA-256 Google's release page lists before
making it executable. Pinned for linux/amd64, linux/arm64 and darwin/arm64, it is the release the
Cloud Run sidecar image is. `TestCloudSQLAuthProxyBinary` reads, through it, the rows a parallel
import restored (pgx on PostgreSQL, go-sql-driver/mysql on MySQL) and those of a clone to binary
log coordinates. CI's sql shard installs it and runs the test. Connecting to the server directly, as above, still
works for built-in users and needs none of this. Every path checks a built-in user's password
(section 4).

### The connectors over Private Service Connect (#2348)

An instance with Private Service Connect (`settings.ipConfiguration.pscConfig.pscEnabled`) is
reached by the connectors' PSC option: Go's `cloudsqlconn.WithPSC()`, the Auth Proxy's `--psc`,
and the same option of the Java, Python and Node.js connectors. As Google documents it
([configure-private-service-connect](https://docs.cloud.google.com/sql/docs/postgres/configure-private-service-connect),
[configure-dns](https://docs.cloud.google.com/sql/docs/postgres/configure-dns), read 2026-11-30):

- Every PSC instance, read replica and read pool has its own per-instance DNS name,
  `INSTANCE_UID.PROJECT_DNS_LABEL.REGION.sql.goog.`: its `dnsName`, and a `dnsNames` entry
  (`connectionType` `PRIVATE_SERVICE_CONNECT`, `dnsScope` `INSTANCE`, `recordManager` `CUSTOMER`).
  The UID and label are derived from the project and instance, stable across reads and restarts.
- With DNS automation (`pscConfig.pscAutoDnsEnabled`, off by default, as configure-dns has it; the
  Admin API reference says it defaults to true, which is UNVERIFIED, re-read 2026-12-02), a second
  name, `INSTANCE_UID.PROJECT_DNS_LABEL.REGION.sql-psc.goog.` (`recordManager`
  `CLOUD_SQL_AUTOMATION`), comes first in `dnsNames`. Its record is made in every network the
  instance has an automatic endpoint in (`pscAutoConnections`), at that endpoint's address: Cloud
  DNS answers it to the VMs and pods of the network ([clouddns.md](clouddns.md#resolution),
  #2350 round 4; before Cloud DNS was served, the VMs' `/etc/hosts` held it). DNS automation without Private Service
  Connect, or without a `pscAutoConnections` entry, is 400.
- Each read pool node has names of its own, made as an instance's are from the node's name: its
  `dnsName` (the customer's name) and `dnsNames` in `instances.get` (`PoolNodeConfig`) and in
  `connect.get`, which answers a pool's `nodeCount` and `nodes` (`ConnectPoolNodeConfig`: name,
  addresses and names). With DNS automation on the pool, a node's automated name is recorded at
  the node's own automatic endpoint, and reaches that node's server; at 3307 the listener routes a
  node's name to that node, where the pool's names go to the read endpoint.
- The write endpoint (`pscConfig.pscWriteEndpointDnsEnabled`, off on a new instance as Google's is):
  a global name, `INSTANCE_UID.PROJECT_DNS_LABEL.global.sql-psc.goog.` (`dnsScope` `CLUSTER`,
  `recordManager` `CLOUD_SQL_AUTOMATION`), last in `dnsNames`. Its record, in every network with
  an automatic endpoint, is at the automatic endpoint of the current primary of the instance's
  replication cluster: the instance while it is the primary, the primary it replicates from after a
  switchover, so it follows the primary with no change on the client. It needs DNS automation and
  Enterprise Plus (400 otherwise). The name is the instance's own (its UID, as configure-dns's
  example has it); whether a cluster whose two instances both enable it has one name or two is
  UNVERIFIED (docs re-read 2026-11-30, still unanswered:
  <https://docs.cloud.google.com/sql/docs/postgres/configure-dns>).
- A `GOOGLE_MANAGED_CAS_CA` or `CUSTOMER_MANAGED_CAS_CA` instance's server certificate carries its
  Private Service Connect names as SANs beside its own DNS name, so a client checking the hostname
  against the PSC name passes (the names it has when the certificate is issued; a rotation issues
  one with the current names).
- `connect.get` answers `pscEnabled` true, `dnsName` and `dnsNames` as above, and the instance's
  `ipAddresses` as its resource does (no `PRIMARY` address without `ipv4Enabled`).
- The connector with its PSC option dials the automated name (else `dnsName`) at port 3307. Every
  PSC endpoint, automatic or one you made, sends 3307 on to the connector listener, which picks the
  instance by the TLS server name: the instance's own DNS name or either PSC name, all of them in its
  server certificate. A VM's connection to an endpoint's 3307 goes through the VM relay, so the
  listener also knows which endpoint was dialled and serves that endpoint's instance (or pool node)
  to a client that sends no server name, as Google's server-side proxy does: Google's Node.js
  connector sends none (#2348). Pods reach 3307 through the `cloudburrow-host` Service.
- The connector's TLS is the connection's encryption, as on Google: the listener answers a
  PostgreSQL client's `SSLRequest` with `N`, and forwards a MySQL server's greeting without
  `CLIENT_SSL`, so a driver that prefers TLS (pgJDBC's default `sslmode=prefer`, Connector/J's
  `sslMode=PREFERRED`, which the Java connector's documented URLs leave) signs in unencrypted inside
  it. This holds for every connector connection, not only Private Service Connect.
- DNS automation's state: with `pscAutoDnsEnabled`, each `pscAutoConnections` entry answers
  `instanceAutoDnsStatus` (and, with the write endpoint, `writeEndpointAutoDnsStatus`): `AUTO_DNS_OK`
  while the endpoint is `ACTIVE` and the consumer project has the Cloud DNS API enabled, else
  `AUTO_DNS_FAILED`, and the records are not served in a project whose Cloud DNS API is disabled
  ("If the Cloud DNS API isn't enabled, or the PSC service connection policy is missing, DNS
  automation can fail", configure-dns, read 2026-12-02). `instances.patch` takes Google's
  `reconcilePscNetworking` (and `reconcilePscNetworkingForce`) query parameters; every patch
  reconciles the automatic endpoints and their records, so the documented fix (enable the API, then
  patch with `reconcilePscNetworking=true`) brings the status back to `AUTO_DNS_OK`. A value other
  than `true` or `false` is 400.
- An automatic endpoint that is not made answers its network's status in
  `consumerNetworkStatus`: `CONNECTION_POLICY_MISSING`, `POLICY_LIMIT_REACHED` (the policy's
  connection limit) or `CONSUMER_INSTANCE_PROJECT_NOT_ALLOWLISTED` (the policy's custom service
  instance scope leaves out the instance's project), the statuses configure-private-service-connect
  names; raising the limit or adding the project makes the endpoint.
- `pscConfig.pscAutoConnectionPolicyEnabled` ("Whether to set up the PSC service connection policy
  automatically"): a consumer network with no `google-cloud-sql` policy in the instance's region is
  given one, `NETWORK-RANDOM` (eight hex digits, the reference's `$NETWORK-$RANDOM`), in the network's
  project, over the network's regular subnetworks in the region, with no connection limit and the
  default scope; each entry answers it in `serviceConnectionPolicy` and
  `serviceConnectionPolicyCreationResult`. A network that already has a policy keeps it, and no
  entry names it. Which subnetworks Google's policy takes, and the creation result's values (here
  `SUCCEEDED`, or `FAILED: ` and the reason when the network has no subnetwork in the region), are
  UNVERIFIED (re-read 2026-12-02: the reference and configure-private-service-connect do not say).
  The roles Google asks for on the Cloud SQL service agent (Service Automation Consumer Network
  Admin, Compute Network Viewer) are not checked, as no service agent acts here.

So the PSC option works where Google's does: on the instance's VPC network, from a VM. The connector
there needs the Admin API too: a VM reaches it at the `sqladmin` address `cloudburrow status`
reports in the cluster (`cloudburrow-host.NAMESPACE.svc.cluster.local:PORT`). From this machine the
PSC names do not resolve, as they do not outside the network on Google.

The customer's name (`dnsName`) is the customer's to record, as on Google: an A record at the
endpoint and a TXT record of the connection name in a Cloud DNS private zone of
`REGION.sql.goog.` bound to the network (configure-dns). A DNS name given to a connector in place
of the connection name (its DNS-name mode, `WithDNSResolver` in Go) is looked up as a TXT record
naming the instance, or followed through CNAMEs to an instance's DNS name, which the connector
asks `connect.resolve` for; any private zone of the network's may hold it (#2350, round 4). The
connector then sends that domain as its TLS server name: the connector listener looks the domain
up the same way in Cloud DNS's zones to pick the instance.

`TestCloudSQLReadPoolConnectorPSCPostgres` and `TestCloudSQLReadPoolConnectorPSCMySQL` (compat,
sqlreplicas shard) run the official Go connector with `WithPSC` (pgx and the MySQL driver) on a VM
of a network with a `google-cloud-sql` service connection policy. Each reaches an Enterprise Plus
primary (with the write endpoint) and a read pool of it, both with DNS automation and an automatic
endpoint in the network, and reads the row written on the primary. On the same VM the write
endpoint's name and the pool node's automated name resolve to their automatic endpoints and reach
the servers at their own port, and Google's Cloud SQL Auth Proxy (the pinned v2.19.0 release, for
the VM's architecture) runs `cloud-sql-proxy --psc CONNECTION_NAME` for the primary and the pool,
the row read through its local port. Their `DNSName` subtest runs the connector's DNS-name mode
(`WithDNSResolver`) with a TXT record in a Cloud DNS private zone and with a CNAME to the
primary's `dnsName`, whose A record is in a `REGION.sql.goog.` private zone (#2350, round 4);
`TestDomainInstance` (unit) checks the listener's lookup. `TestPSCConnectSettingsAndDNSNames` (unit) checks the names of
a primary, a replica and a pool, the refusals, and the Go connector's dial of the automated name at
3307; `TestPSCNodeNamesWriteEndpointAndCASCertificates` (unit) the nodes' names and routing, the
write endpoint's refusals and its record following a switchover, and a CAS instance's certificate
SANs.

`TestCloudSQLConnectorsPSCJavaPythonNodePostgres2348` and `...MySQL2348` (compat, sqlreplicas
shard) run Google's Java (`postgres-socket-factory`, `mysql-socket-factory-connector-j-8` 1.31.1
with pgJDBC and Connector/J), Python (`cloud-sql-python-connector` 1.24.1 with pg8000 and PyMySQL)
and Node.js (`@google-cloud/cloud-sql-connector` 1.13.1 with pg and mysql2) connectors with their
PSC IP type on a VM of the network, each through the documented connection URL or call, given only
the Admin API's in-cluster address and a static token: the three read the primary's row through
the automatic endpoint, and again in DNS-name mode with a domain whose TXT record in a Cloud DNS
private zone names the instance. The connectors run from an image the test builds and unpacks into
a chroot on the VM, so no Google client runs on the test's host. The PostgreSQL test's
`AutoDNSStatus` subtest disables the Cloud DNS API with the official Service Usage client, reads
`AUTO_DNS_FAILED` and the name no longer resolving on the VM, enables it again and patches with
`reconcilePscNetworking`, and reads `AUTO_DNS_OK` and the name resolving.
`TestCloudSQLPSCAutoConnectionStatuses2348` (compat) checks the three consumer network statuses
through the official `networkconnectivity/apiv1` client, and its `AutoConnectionPolicy` subtest the
policy made by `pscAutoConnectionPolicyEnabled`. `TestMyGreetingWithoutSSL` and
`TestConnectorDialsThroughTheListener` (unit) check the listener's answer to TLS inside its own;
`TestProducerMakesItsPolicy` (unit) the automatic policy.

### IAM database authentication (#1944)

As Google documents it for PostgreSQL and MySQL
([iam-authentication](https://docs.cloud.google.com/sql/docs/postgres/iam-authentication),
[add-manage-iam-users](https://docs.cloud.google.com/sql/docs/mysql/add-manage-iam-users),
[iam-logins](https://docs.cloud.google.com/sql/docs/mysql/iam-logins)), and decided in
[ADR-0004](adr/0004-local-access-and-no-authentication.md)'s amendment of 2026-11-19:

- `users.insert` of type `CLOUD_IAM_USER` or `CLOUD_IAM_SERVICE_ACCOUNT`, with the principal's email
  as `name`, creates a database user named as Google names it. PostgreSQL: the email in lower case,
  a service account's without `.gserviceaccount.com` (`sa@project.iam`), a member of
  `cloudsqliamuser` or `cloudsqliamserviceaccount`. MySQL: the part before the `@` (at most 32
  characters), with the email answered as `iamEmail`. It has no privileges until you `GRANT` them.
- The instance's flag must be on: `cloudsql.iam_authentication` (PostgreSQL) or
  `cloudsql_iam_authentication` (MySQL), set on an instance created through the Admin API. It is kept
  in the settings, never passed to the server, and changing it restarts nothing. The servers `up`
  runs have no flags, so they take no IAM sign-in.
- A sign-in needs an access token **this instance minted** (IAM Credentials `generateAccessToken`, the
  metadata server, the ADC fixture's token endpoint), still live, for the user's own principal,
  which holds `cloudsql.instances.login` on the instance (`roles/cloudsql.instanceUser`). The token
  is checked by its SHA-256 against the instance's log of minted tokens, never with Google.
- Through the connector listener: the Go connector's `WithIAMAuthN` and the Auth Proxy's
  `--auto-iam-authn` send the token to `generateEphemeralCert`, whose certificate carries its hash
  (a URI SAN, `urn:cloudburrow:cloudsql:iam-token-sha256:…`) and expires with it; or the client
  sends the token as its password (PostgreSQL's cleartext password; MySQL's `mysql_clear_password`,
  the `mysql` client's `--enable-cleartext-plugin`, go-sql-driver's `allowCleartextPasswords`). The
  listener then signs in to the server as the user with a password of the user's own, derived from
  a key kept owner-only in the state directory (`cloudsql-iam-role-key`). PostgreSQL's
  `pg_hba.conf` requires that password of the two IAM groups, as it requires every user's
  (section 4), so the server's own port refuses an IAM user whatever is sent.
- `executeSql` with `autoIamAuthn` signs in as the caller's IAM user, the account of the request's
  bearer token, checked the same way; `user` and `passwordSecretVersion` are then ignored.
- A refused sign-in is the server's: PostgreSQL `FATAL 28000 Cloud SQL IAM service account
  authentication failed for user "…"`, MySQL `ERROR 1045 Access denied for user …`, with the reason.

Not served: a token sent as a password to the server's own port.

### IAM group authentication (#1524)

As Google documents it
([postgres/iam-authentication](https://docs.cloud.google.com/sql/docs/postgres/iam-authentication),
[mysql/iam-authentication](https://docs.cloud.google.com/sql/docs/mysql/iam-authentication),
[postgres/add-manage-iam-users](https://docs.cloud.google.com/sql/docs/postgres/add-manage-iam-users),
[mysql/add-manage-iam-users](https://docs.cloud.google.com/sql/docs/mysql/add-manage-iam-users), read
2026-11-25), on PostgreSQL and MySQL 8.0 and later (Google's
[announcement](https://cloud.google.com/blog/products/databases/introducing-cloud-sql-iam-group-authentication)
gives MySQL 8.0+; `MYSQL_5_7` and `MYSQL_5_6` are 400). The groups are this instance's Cloud Identity
groups (`cloudidentity.googleapis.com` on the Resource Manager port):

- `users.insert` of type `CLOUD_IAM_GROUP` with the group's email as `name`
  (`gcloud sql users create GROUP_EMAIL --type=cloud_iam_group`) adds the group, with no privileges.
  PostgreSQL: a `NOLOGIN` role named by the email (at most 63 characters), `GRANT … TO "group@domain"`.
  MySQL: a role `'NAME'@'DOMAIN'`, NAME the part before the `@` (at most 32 characters), `GRANT … TO
  'NAME'@'DOMAIN'`; `users.list` answers it with that host (UNVERIFIED (docs re-read 2026-11-25: <https://docs.cloud.google.com/sql/docs/mysql/add-manage-iam-users>): Google's sample lists only the
  name). At most 200 groups; a duplicate is 409, a password or a host 400. A longer name is reached by
  nesting the group in a parent group with a shorter one.
- A member of the group, directly or through nested groups, signs in with its own IAM account and an
  access token this instance minted, named as an IAM user is (`sa@project.iam`, or `sa` on MySQL), the
  same paths as IAM database authentication above (`WithIAMAuthN`, the token as the password,
  `executeSql` with `autoIamAuthn`, and Cloud SQL Studio's IAM sign-in, which takes the same check but no compat test runs). It needs `cloudsql.instances.login`, usually
  `roles/cloudsql.instanceUser` granted to the group. Its first successful sign-in to the primary
  creates its account, `CLOUD_IAM_GROUP_USER` or `CLOUD_IAM_GROUP_SERVICE_ACCOUNT`, a member of the role
  of each of the instance's groups it is in, whose privileges it inherits (MySQL: as default roles;
  `SET ROLE ALL` takes new ones in an open session). On a read replica it must have signed in to the
  primary first; its account replicates (built, not yet run by a compat test).
- Membership is read from Cloud Identity at every sign-in, `users.list` and `users.get`, and when a
  group is removed, where Google's take about 15 minutes: the account gains or loses the groups'
  roles, and is dropped once it is in none of the instance's groups (on PostgreSQL kept, outside
  every group, while it owns objects, as Google asks for their ownership to be reassigned). On a
  replica nothing is written: a member outside the groups is refused there, its account staying.
- A group deleted from Cloud Identity is `iamStatus: INACTIVE` and passes on no privileges; one that
  exists is `ACTIVE`. Removing a group from the instance (`users.delete`) takes its privileges from its
  members and removes the members in no other group of the instance; a group that owns objects is 400.
- A member's account is neither created (`users.insert` of a group user type is 400) nor deleted
  (`users.delete`, 400) through the API; an individual `CLOUD_IAM_USER` or `CLOUD_IAM_SERVICE_ACCOUNT`
  identical to a member's account is 400; an existing individual user signs in as itself, never
  through a group.
- The console's Users page adds a group (Add user account, Cloud IAM, type IAM group), lists groups and
  members with their authentication, an inactive group's status, and removes a group.

### Cloud Run's Cloud SQL volume (#1346)

A Cloud Run service or job that names an instance in a `cloudSqlInstance` volume gets what Cloud
Run gives it: a Unix socket at `<mountPath>/<connection name>`, PostgreSQL's at
`/cloudsql/<connection name>/.s.PGSQL.5432`. An application connects as it would on Cloud Run:

```sh
psql -h "/cloudsql/${PROJECT}:us-central1:postgres" -U cloudburrow -d cloudburrow
```

```go
Volumes: []*runpb.Volume{{Name: "cloudsql", VolumeType: &runpb.Volume_CloudSqlInstance{
    CloudSqlInstance: &runpb.CloudSqlInstance{Instances: []string{project + ":us-central1:postgres"}}}}},
// and on the container:
VolumeMounts: []*runpb.VolumeMount{{Name: "cloudsql", MountPath: "/cloudsql"}},
```

It is done the way Google does it. Google's Cloud SQL Auth Proxy runs beside the container:
`gcr.io/cloud-sql-connectors/cloud-sql-proxy:2.19.0`, pinned by digest, which the kind node pulls
like a backend's image (and `cloudburrow prefetch` stores for `--offline`). It runs with
`--unix-socket /cloudsql`, `--sqladmin-api-endpoint` at this Admin API as pods reach it, and the
connection names. The volume is an `emptyDir` it shares with the container. The proxy gets a
token from the metadata server, as on Cloud Run, then calls `connectSettings` and
`generateEphemeralCert` and dials port 3307 with TLS 1.3.

A pod cannot reach the host's `127.0.0.1:3307`, so pods get their own connector listener. It
runs on any free port, and the `cloudburrow-host` Service maps port 3307 to it. A
`connectSettings` request that comes through `cloudburrow-host` names that Service's cluster IP
as the `PRIMARY` address. The TLS server name and certificates do not change. So a Cloud SQL
volume works even while another CloudBurrow instance holds the host's 3307.

In a service the proxy is a second container. In a job's task it is a Kubernetes native sidecar,
so the task completes when its container exits. The connection names must be
`project:us-central1:postgres` or `project:us-central1:mysql`, of an enabled server. Anything
else is `INVALID_ARGUMENT` when the service or job is written; with Cloud SQL off, it is
`FAILED_PRECONDITION`. Worker pools and instances refuse the volume. The console's deploy, edit
and job forms have a **Cloud SQL connections** field, which mounts the volume at `/cloudsql`, as
`gcloud run deploy --add-cloudsql-instances` does.

`gcloud run deploy --add-cloudsql-instances`, `--set-cloudsql-instances` and
`--remove-cloudsql-instances` work too. gcloud writes Cloud Run v1's
`run.googleapis.com/cloudsql-instances` annotation on the revision template, and that is the same
volume: named `cloudsql`, mounted at `/cloudsql` in every container, with the same proxy beside
it. `services describe` shows the annotation; the v2 API shows the volume, and the console's
Cloud SQL connections field shows its instances.

```sh
gcloud run deploy web --image=$IMAGE --region=us-central1 \
  --add-cloudsql-instances="${GOOGLE_CLOUD_PROJECT}:us-central1:postgres"
```

MySQL's socket is `/cloudsql/<connection name>` itself:

```sh
mysql -S "/cloudsql/${PROJECT}:us-central1:mysql" -u cloudburrow cloudburrow
```

Verified by `TestRunServiceCloudSQLVolume` and `TestRunJobCloudSQLVolume` (PostgreSQL),
`TestRunServiceCloudSQLMySQLVolume` (MySQL) and `TestGcloudRunDeployCloudSQL` (gcloud and the v1
annotation).

## 4. Authentication: every sign-in is checked by password (#2208)

As on Cloud SQL, a built-in user's wrong password is refused with the server's own error on
every path: a direct TCP connection to the server (`up`'s `PGHOST:PGPORT`, an instance's
tunnel), the connectors' server-side proxy on 3307 (the Go, Java and Python connectors), Google's
Auth Proxy, `gcloud sql connect` (whose `psql` or `mysql` reaches the server by one of those) and
the console. PostgreSQL answers `FATAL 28P01 password authentication failed for user "…"`, MySQL
`ERROR 1045 (28000) Access denied for user '…'@'…' (using password: YES)`.

- **PostgreSQL (9.6 to 18).** The image initialises its data directory, and every start of the
  server then rewrites `pg_hba.conf` before the server listens: every `host` line asks for the
  password (`md5`, which PostgreSQL 10 and later answer with SCRAM-SHA-256 for a password stored
  so), and only the Unix socket inside the server's pod trusts. Passwords are stored as Cloud
  SQL's `password_encryption` flag says by default: `md5` before PostgreSQL 14 and
  `scram-sha-256` from 14 ([flags](https://docs.cloud.google.com/sql/docs/postgres/flags)); the
  flag changes it. A read replica's replication user, `cloudsqlreplica`, is held to its password
  on the pod's loopback, where the tunnel arrives, and replicates from another server's pod as
  before. A created instance's `postgres` signs in with its `rootPassword`; `up`'s `cloudburrow`
  with the generated `PGPASSWORD`.
- **MySQL (5.6 to 8.4)** always checked passwords. A user's plugin is Cloud SQL's default:
  `mysql_native_password` for 5.6, 5.7 and 8.0 ("Cloud SQL for MySQL 8.0 uses
  mysql_native_password as the default authentication plugin for new users",
  [features](https://docs.cloud.google.com/sql/docs/mysql/features)), `caching_sha2_password` for
  8.4. The `default_authentication_plugin` flag changes it on 8.0. As on Cloud SQL, an 8.4 server
  still loads `mysql_native_password`, so the accounts an upgrade from 8.0 copies keep signing in.
- **IAM database authentication** keeps signing in by token (#1944): the connector listener
  checks the token and signs the role in with a password of its own.
- **CloudBurrow's own connections** (the Admin API's users, databases, imports, replicas and the
  rest) sign in as a management role of their own, as Google's do: `cloudsqladmin`, a superuser
  on PostgreSQL, the account above on MySQL. Its password is generated per CloudBurrow instance,
  kept owner-only in `cloudsql-postgres.json` in the instance directory, and given to the servers
  in their pods' environment, so no user knows it; `users.list` leaves it out, `users.get`,
  `update` and `delete` of it are 404 as of any user not listed, and `users.insert` of its name
  is 400. The scripts CloudBurrow runs inside a
  PostgreSQL server's container use its socket.
- The managed connection pooler (#2141) reads the server's `pg_shadow` as the management role, and
  checks each client's password against it, as before.

The servers still bind loopback only, and `--allow-remote` is the only way to bind anything
else. Not served: `cloudsql.allow_passwordless_local_connections` (which lets a socket sign-in
skip the password; no user reaches a server's socket here).

Verified by `TestCloudSQLPasswordAuthentication` (compat): on `up`'s servers directly, and on an
instance of each version (PostgreSQL 9.6 to 18, MySQL 5.6 to 8.4 where the node runs their
images) through `cloud.google.com/go/cloudsqlconn` with pgx and go-sql-driver/mysql, a wrong
password is refused with the server's error, the right one is accepted, the stored password is in
the version's default form, and `cloudsqladmin` is no user; where `CLOUDBURROW_TEST_CLOUD_SQL_PROXY`
names Google's Auth Proxy, the same through it.

**`gcloud sql connect` and the Auth Proxy** (#2208): `TestGcloudSQLConnectInContainer` (compat)
runs gcloud 593.0.0 and `cloud-sql-proxy` v2.19.0 (both checked by SHA-256) in containers built on
the official `postgres` and `mysql` images, which ship `psql` and `mysql`, on an internal Docker
network with no route out. `gcloud sql connect INSTANCE --user U --database D` (GA) starts the
Auth Proxy on its `--port` (9470), as Google's does, and runs `psql` or `mysql` through it; the
Auth Proxy on a port of its own (6543), with a client through it. On each, a wrong password is
refused with the server's error and the right one runs the statements. The proxy dials port
3307 at the address `connectSettings` names; inside the container that port is relayed to the
instance's connector listener, wherever `--cloudsql-connector` put it.

**Cloud SQL Studio** (#2208): an instance's **Cloud SQL Studio** tab, as Google's: the sign-in
dialog takes the database, then **Built-in database authentication** (a user and its password)
or **IAM database authentication** (as the console's principal, an IAM user of the instance with
the IAM flag on); the server's refusal shows in the dialog. Signed in, the **Explorer** lists
the schemas (MySQL: the database) with their tables (columns, indexes and keys, and SELECT,
INSERT, UPDATE, DELETE and DROP statements to open), views, sequences, functions and
procedures, and the saved queries; the editor's tabs run a script or its selection
(Ctrl+Enter), save it as a saved query, and show each query's results, exportable as CSV or JSON
or copied. Google's documented limits hold: results over 10 MB are truncated with partial
results, a query runs at most 5 minutes, at most 10 at once on an instance, a script mixing
statements shows only its queries' results, and MySQL's `root` and empty passwords are refused
([Cloud SQL Studio](https://cloud.google.com/sql/docs/mysql/manage-data-using-studio)). SQL
Server instances' Studio is served since #1916: see [Cloud SQL Studio for SQL
Server](#cloud-sql-studio-for-sql-server-1916). Verified by `TestCloudSQLStudioThroughThePage` (browser, on
PostgreSQL and MySQL, each signed in as a user `users.insert` made; on PostgreSQL that user
creates and owns its own database, as PostgreSQL 15 and later let only a database's owner create
in its public schema), `TestCloudSQLStudioIAMSignIn` (browser: a `CLOUD_IAM_USER` is no built-in
user and is refused a password sign-in; the console's principal, a service account, is refused
as a `CLOUD_IAM_USER`, then signs in as its `CLOUD_IAM_SERVICE_ACCOUNT` role once it holds
`roles/cloudsql.instanceUser`) and `TestStudioSQL`, `TestDBStudioSignInAndRun` (unit).

## 5. The console screen

Lists the server's databases with their owner, encoding and size, read from `pg_database` —
the server's own catalogue, so the screen reports what PostgreSQL holds rather than what
CloudBurrow believes it holds. Opening one lists its tables from `information_schema`, with
column counts and sizes.

Create and drop are offered because `CREATE DATABASE` and `DROP DATABASE` are real
operations. The database the server was initialised with is refused:

```
"cloudburrow" is the database the server was initialised with and cannot be dropped here
```

Identifiers are validated before being quoted, rather than relying on quoting alone. The
form's pattern is the first guard and the validator is the second, because one of them will
eventually be edited.

**The SQL editor** (a database's **Query** tab, and a table's) reads by default. Each statement
runs inside a `READ ONLY` transaction, so PostgreSQL itself refuses a write; the console does not
inspect the SQL to decide.

**Read-write** is a mode the editor is switched to, never inferred from the text, and it is not
remembered: every visit starts read-only (#995, as in Spanner Studio since #798 and the BigQuery
editor since #994). Its Run button reads **Run statement**, and each run asks first, naming the
database (`Write to database cloudburrow on the local PostgreSQL server?`) and showing the
statement; Cancel sends nothing. The statement runs as `cloudburrow`, the application's user, in
one transaction that is committed when it succeeds and rolled back when it fails. The text is sent
as one query, so several statements separated by semicolons run in that one transaction, and a
failure in any of them leaves nothing of the others. The answer is PostgreSQL's own command tag,
with the rows it affected where the tag counts them — `Committed. PostgreSQL answered INSERT 0 2:
2 rows affected.`, `Committed. PostgreSQL answered CREATE TABLE.` — or PostgreSQL's own error, such
as a duplicate key's `SQLSTATE 23505`. A statement PostgreSQL does not run in a transaction block,
such as `CREATE DATABASE` or `VACUUM`, is refused with PostgreSQL's error; databases are created
with **Create database**. A statement is at most 32 KiB.

Verified through the console API, read back with pgx, by `TestConsoleCloudSQLReadWriteEditor`
(`CREATE TABLE`, `INSERT`, `UPDATE`, `DELETE`, `DROP TABLE`, a duplicate key, a two-statement write
rolled back, and the read-only mode's refusal), and in headless Chrome by
`TestCloudSQLReadWriteEditorsThroughThePage`.

## 6. Reproducing this

```sh
cloudburrow up --services cloudsql --name demo
eval "$(cloudburrow env --name demo)"

psql -c "CREATE TABLE widgets (id serial primary key, name text);" \
  -c "SELECT version();"
```

`TestCloudSQLFromTheExportedPGVariables` (compat) connects with pgx given only the `PG*`
variables `env` exported, and with `CLOUDBURROW_CLOUDSQL_URL`, and runs `SELECT 1`.

No live Google endpoint is contacted at any point, and none exists to contact: there is no
Cloud SQL emulator to reach for.

## 7. Cloud SQL for MySQL

Issue: [#297](https://github.com/cloudburrow/cloudburrow/issues/297)

`--services cloudsql-mysql` runs **MySQL 8.4.11** (`mysql:8.4`, the LTS line, digest-pinned,
linux/amd64 and arm64) beside or instead of PostgreSQL. It is a separate service, not an
engine switch on `cloudsql`, so each engine has its own address, port flag, lifecycle and reset.
The terms are the same: **a real MySQL, not the Cloud SQL Admin API.**

| | |
|---|---|
| Server | MySQL **8.4.11** |
| Address | `127.0.0.1:9017` on the host (`--port-cloudsql-mysql`), plus `cloudsql-mysql.cloudburrow.svc.cluster.local:3306` in the cluster |
| User / database | `cloudburrow` / `cloudburrow` |
| Password | **generated per instance** and kept in `<state-dir>/<instance>/cloudsql-mysql.json` (0600) |
| Durability | a PersistentVolumeClaim in `--mode persistent`; nothing in `--mode ephemeral` |

```sh
cloudburrow up --services cloudsql-mysql
eval "$(cloudburrow env)"      # MYSQL_HOST, MYSQL_PORT, MYSQL_USER, MYSQL_PASSWORD, MYSQL_DATABASE
mysql -h "$MYSQL_HOST" -P "$MYSQL_PORT" -u "$MYSQL_USER" -p"$MYSQL_PASSWORD" "$MYSQL_DATABASE"
```

**Why it has a password when PostgreSQL has none.** The MySQL image has no trust mode. The
alternative, `MYSQL_ALLOW_EMPTY_PASSWORD`, names exactly what it is. So the password is
generated locally, once, and never leaves the machine. It authorises nothing beyond this local
server. The password is kept rather than regenerated, because MySQL writes it into its data
directory when it initialises. A new one on the next start would lock a persistent instance
out of its own data.

`cloudburrow env` exports it. `cloudburrow status` names the file that holds it and does not
print it: status output is what people paste into issues, and `cloudburrow diagnose` collects it.

**Reset.** `cloudburrow reset` (or `/admin/reset?service=cloudsql-mysql`) drops every database
except MySQL's own (`mysql`, `information_schema`, `performance_schema`, `sys`), then recreates
an empty `cloudburrow`. The application's user keeps its grant, because the grant is on the
database's name.

**Verified** by `test/compat/cloudsqlmysql_test.go`:
- `go-sql-driver/mysql` from the host;
- the `mysql` client from a pod through the Service name;
- a reset that removes the table.

Durability is measured in CI. A row written before `stop` is read back after `up` in persistent
mode, and is absent after `up --mode ephemeral`.

**Ready means a login** (#1262), for MySQL and PostgreSQL alike. `up` reports ready only once
the application's user has logged in to its database through the host address `up` prints and
run `SELECT 1`. An accepted TCP connection is not enough: after `stop` and `up` the tunnel
once carried a connection that mysqld never answered, and the first query ended in
`unexpected EOF`. The same login gates every re-establishment of the tunnel. `up` waits up
to three minutes for it, then fails, naming the driver's error.

**The console screen** (#868) is Cloud SQL's **MySQL** page, at `/cloudsql-mysql`, beside
**PostgreSQL**. It lists the one server, with its version, and its databases (MySQL's own are
left out), then a database's tables, views, routines, users, server settings and live activity,
and a table's columns and indexes, all from `information_schema`, `performance_schema` and
`mysql.user` (never its password column). It reads as root, from the instance's credentials.

Create and drop are `CREATE DATABASE` and `DROP DATABASE`. A created database is granted to
`cloudburrow`, so the application can open it. As on PostgreSQL, the initial database cannot
be dropped here.

The SQL editor reads by default, and MySQL enforces it rather than the console. Each statement runs
inside `START TRANSACTION READ ONLY`, but that alone is not enough in MySQL: DDL commits the
transaction implicitly and then runs. So the statement also runs as `cloudburrow_console`, an
account the screen creates holding only `SELECT` and `SHOW VIEW` on the database being queried.
A write or DDL gets MySQL's own `command denied` (1142). That account appears on the Users tab
and survives `reset`. Verified by `TestConsoleCloudSQLMySQLSchemaAndReadOnlyQuery` and
`TestConsoleCloudSQLMySQLCreateAndDropDatabase`, and in a browser by
`TestCloudSQLMySQLCreateQueryAndDropThroughThePage`.

**Read-write** (#995) is the same opt-in, confirmed mode as on PostgreSQL, and it does not widen
`cloudburrow_console`: a write runs as a different login, `cloudburrow`, the application's user,
with exactly its privileges — every one on its own database and on databases created here, none on
the others, where a write is MySQL's own access-denied error. One statement runs per click, with
MySQL's default autocommit, so it is committed when it succeeds; MySQL commits a schema change
(`CREATE`, `ALTER`, `DROP`) as it runs, so there is no transaction to roll one back, in MySQL or
here. A second statement after a semicolon is MySQL's own syntax error. The answer is MySQL's
rows-affected count, `Committed as cloudburrow. MySQL answered: 2 rows affected.` (0 for DDL, as
the `mysql` client reports it), or MySQL's own error, such as a duplicate key's 1062. Verified
through the console API, read back with `go-sql-driver/mysql`, by
`TestConsoleCloudSQLMySQLReadWriteEditor`: `CREATE TABLE`, `INSERT` (with `CURRENT_USER()`
recorded as `cloudburrow`), `UPDATE`, `DELETE` and `DROP TABLE` commit, a duplicate key is 1062,
and afterwards the read-only mode still refuses an `INSERT` and a `CREATE TABLE` with 1142 for
`cloudburrow_console`; in headless Chrome by `TestCloudSQLReadWriteEditorsThroughThePage`.

**Not supported:**
- **`cloudburrow state save`** does not capture it. Use `mysqldump`.
- **Creating or changing instances, and the connector path, through the Cloud SQL Admin API**,
  for either engine; instance reads, databases, users and operations are served (#1301, see
  section 3).

## 8. Cloud SQL for SQL Server

<a id="cloud-sql-for-sql-server"></a>
Cloud SQL for SQL Server (#1916) runs **Microsoft's SQL Server container image**,
`mcr.microsoft.com/mssql/server` of the instance's release (2017, 2019, 2022 or 2025), pinned by
the digest of each tag's one linux/amd64 manifest. Every version Google lists is accepted:
`SQLSERVER_2017_*`, `SQLSERVER_2019_*` and `SQLSERVER_2022_*` in `EXPRESS`, `WEB`, `STANDARD` and
`ENTERPRISE`, and `SQLSERVER_2025_EXPRESS`, `STANDARD` and `ENTERPRISE` (Google lists no 2025 Web).
SQL Server instances are created through the Cloud SQL Admin API, which is served with
`--services cloudsql` or `cloudsql-mysql`.

### You accept Microsoft's licence, nobody else

The image starts only with `ACCEPT_EULA` set, which "confirm[s] your acceptance of the
[End-User Licensing Agreement](https://go.microsoft.com/fwlink/?LinkId=746388)"
([Microsoft](https://learn.microsoft.com/sql/linux/configure/environment-variables)). On Cloud SQL
Google holds the licence; here **the user who provisions SQL Server accepts it**, and CloudBurrow
never sets it by default or on anyone's behalf, its tests and CI included. You accept it either:

- **for every SQL Server instance** this CloudBurrow instance creates: `cloudburrow up
  --accept-mssql-eula`, or `CLOUDBURROW_ACCEPT_MSSQL_EULA=Y` (exactly `Y`). A configuration file
  cannot accept it: a repository can ship `./cloudburrow.json`, and you have not necessarily read it.
- **for one instance**: the console's Create instance page, SQL Server engine, check
  *I accept Microsoft's licence terms for SQL Server*, which links Microsoft's End-User Licensing
  Agreement and [the editions' licensing terms](https://www.microsoft.com/licensing/terms/productoffering/SQLServer).
  It sends `X-CloudBurrow-Accept-MSSQL-EULA: Y` with that one `instances.insert`.

Who accepted (the user running CloudBurrow), when, and how is recorded on the instance
(`mssqlEulaAcceptance` in `cloudsql-instances.json`), and `cloudburrow status` shows it, for `up` and
for each SQL Server instance (`mssql_eula` in `status --format json`). The server is given
`ACCEPT_EULA=Y` only for an instance with that record.

Without an acceptance, `instances.insert` of a `SQLSERVER_*` version is **412 FAILED_PRECONDITION**
naming the licence and how to accept it, and nothing is created. UNVERIFIED (re-read 2026-11-19,
docs.cloud.google.com/sql/docs/sqlserver/create-instance): Google documents no such refusal, as it
holds the licence; 412 FAILED_PRECONDITION is what this API answers for another missing precondition
of the local server (an engine whose service is not enabled), and the wording is CloudBurrow's.

### Which edition runs locally, and why

Cloud SQL licenses Standard, Enterprise and Web through Google. Locally nobody holds those licences,
so those editions run Microsoft's free **Developer** edition, which has Enterprise's features and is
licensed for development and test only, which is what a local emulator is for. Do not use these
instances in production. `MSSQL_PID`, per Microsoft's
[edition table](https://learn.microsoft.com/sql/linux/configure/environment-variables#sql-server-editions):

| Google edition | 2017, 2019, 2022 | 2025 |
|---|---|---|
| `EXPRESS` | `Express` (free for any use) | `Express` |
| `WEB` | `Developer` | (not offered) |
| `STANDARD` | `Developer` (Enterprise's features: a Standard instance here allows features Standard lacks) | `StandardDeveloper` (Standard's features) |
| `ENTERPRISE` | `Developer` | `EnterpriseDeveloper` |

The console's version picker names the local edition beside each version.

### linux/amd64 only

Microsoft supports the image only on x86-64 hosts: "Emulation or translation environments (for
example, Rosetta 2, Prism, or QEMU) aren't tested or supported"
([Microsoft](https://learn.microsoft.com/sql/linux/install-upgrade/quickstart-install-docker)). As for
MySQL 5.7 and 5.6, an instance is served where the cluster's node runs linux/amd64 binaries, natively
or through the binfmt_misc emulation Docker Desktop registers on Apple silicon (*Use Rosetta for
x86_64/amd64 emulation*, or qemu-user-static), which the provisioner checks on the node; elsewhere it
is 501 saying why. Under emulation it runs unsupported by Microsoft, and slower.

### What a SQL Server instance serves

- `instances.insert` (with `rootPassword`, required, as `gcloud sql instances create --root-password`
  is for SQL Server), `get`, `list`, `patch` of its database flags, `restart`, stop and start, `delete`.
- **The `sqlserver` user**, with `rootPassword`, a member of the `CustomerDbRootRole` server role, as
  on Cloud SQL. UNVERIFIED (re-read 2026-11-19, docs.cloud.google.com/sql/docs/sqlserver/users): the
  role's exact permissions; it is granted `CREATE ANY DATABASE`, `ALTER ANY LOGIN`, `ALTER ANY SERVER
  ROLE`, `ALTER ANY CONNECTION`, `VIEW ANY DATABASE`, `VIEW ANY DEFINITION`, `VIEW SERVER STATE`,
  `ALTER TRACE` and `ALTER SERVER STATE`. CloudBurrow reaches the server as `sa`, with a password it
  generates, keeps in the record and never answers.
- **Databases**: `databases.insert` (with `collation`), `list`, `get`, `patch` of the collation,
  `delete`; the system databases are not listed and cannot be deleted; `charset` is 400.
- **Users**: `users.insert` (a SQL login in `CustomerDbRootRole`), `list`, `update` of the
  password, `delete`.
- **Flags**: [Google's SQL Server flags](https://docs.cloud.google.com/sql/docs/sqlserver/flags),
  checked against Google's ranges (another flag, or a value out of range, is 400), answered by
  `flags.list`. sp_configure options are set with `sp_configure` and `RECONFIGURE`, trace flags with
  `DBCC TRACEON(n, -1)` at each start; Cloud SQL's own settings (`cloud sql xe *`, `cloudsql enable
  linked servers`, `cloud sql enable polybase`, `cloud sql enable sp_help_revlogin`) are recorded only.
- **The Cloud SQL connectors and the Auth Proxy**: the instance's tunnel is SQL Server's port 1433,
  reached through the connector listener at 3307 like the other engines.

- **Backups, restores and clones** (SQL Server's own `BACKUP DATABASE` and `RESTORE`):
  - `backupRuns.insert` (on demand), automated backups (`backupConfiguration.enabled`, at its
    `startTime`, kept as `backupRetentionSettings` says), a final backup on `instances.delete`
    (`enableFinalBackup`), `backupRuns.list`, `get` and `delete`, and the project's `backups`.
    Cloud SQL's backups "encompass the entire disk of the instance"; here a backup is a
    `BACKUP DATABASE ... WITH COPY_ONLY, CHECKSUM` of each user database (copy-only, so your own
    differential and log chains are as they were) and the instance's SQL logins with their
    password hashes, SIDs, options and `CustomerDbRootRole` membership. `msdb` (SQL Server Agent
    jobs) and the other system databases are not in it.
  - `instances.restoreBackup` into the instance, into another SQL Server instance of the same
    release ("You can only restore from a backup to an instance with the same database version
    as when the backup was taken"; a backup of another release, or engine, is 400), or to a new
    instance (`backup`): the target's user databases and logins are replaced by the backup's
    ("The restore process overwrites all of the current data on the instance"), the files of each
    restored database are put under `/var/opt/mssql/data`, and the target keeps its own
    `sqlserver` password and flags, which it is given again.
  - `instances.clone`, and `cloneContext.databaseNames` ("(SQL Server only) Clone only the
    specified databases"), a database that does not exist failing the clone.
  - A clone or a restore to a new instance makes a new SQL Server instance, so, as for
    `instances.insert`, it needs your acceptance of Microsoft's licence (`up`'s, or
    `X-CloudBurrow-Accept-MSSQL-EULA: Y` on that request, which the console's checkbox on Create a
    clone and Restore to a new instance sends), and is 412 without it. The new instance gets an
    `sa` password of its own.
- **BAK imports and exports** ([Google's guide](https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak),
  read 2026-11-28), to and from the instance's Cloud Storage:
  - `instances.export` with `fileType` `BAK` and exactly one database in `databases` ("You must
    specify one database to be exported"). `bakExportOptions.bakType` `FULL` (the default) is
    copy-only unless `differentialBase` is set (or the deprecated `copyOnly` is false), as "copyOnly
    backup can not be served as differential base"; `DIFF` is `BACKUP ... WITH DIFFERENTIAL`. A
    name ending in `.gz` is gzip. An existing file fails the operation, as Google documents.
  - `instances.import` with `fileType` `BAK` and `database`, the database it is restored as, of a
    `.bak` or `.bak.gz` file with one backup set ("Cloud SQL only supports importing a full backup
    with a single backup set"; `RESTORE HEADERONLY` is checked, and its backup type must be the
    `bakType` asked for). A full import makes a new database ("don't create a database before
    starting the import"); one over an existing database fails the operation (UNVERIFIED, docs re-read 2026-11-28:
    <https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak>; Google does not say how it fails). `bakType` `DIFF` and `TLOG`, `noRecovery`,
    `recoveryOnly` (which reads no file), `stopAt` and `stopAtMark` are `RESTORE`'s `NORECOVERY`,
    `RECOVERY`, `STOPAT` and `STOPATMARK`. Each logical file is moved under `/var/opt/mssql/data`,
    as a backup from Windows names paths this server does not have. A file from a later SQL Server
    release fails with SQL Server's error, as Google documents ("You can't import a database that
    was exported from a higher version").
  - The console's Export and Import on a SQL Server instance's page offer BAK with these options.

- **Point-in-time recovery** ([Google's guide](https://docs.cloud.google.com/sql/docs/sqlserver/backup-recovery/pitr),
  read 2026-11-28), on SQL Server's own transaction log backups:
  - `backupConfiguration.pointInTimeRecoveryEnabled`, which needs `enabled` (400 otherwise, as
    Google's "PITR requires automated backups"); turning it on with `patch` restarts the instance,
    as Google's does. `transactionLogRetentionDays` is Google's: 1 to 7 on Enterprise (default 7),
    1 to 35 on Enterprise Plus (default 14).
  - Each user database is put in the `FULL` recovery model ("Cloud SQL sets the recovery model of
    every database to full"), given a base (`BACKUP DATABASE`, the first one starting its log chain,
    later ones `COPY_ONLY`), then a `BACKUP LOG` about every minute, kept in the instance's backup
    store with each backup's log sequence numbers (`RESTORE HEADERONLY`'s `FirstLSN` and `LastLSN`).
    A gap in a database's chain (a `BACKUP LOG` taken by someone else, a recovery model changed)
    starts it again from a new base. Files older than the retention window go, but never one a read
    replica has yet to restore.
  - `instances.clone` with `cloneContext.pointInTime` (and `databaseNames`) restores each
    database's base and log backups `WITH NORECOVERY`, the last `WITH STOPAT` at the time in UTC,
    then recovers it, into a new instance (whose user accepts Microsoft's licence, as for any
    clone); the logins are the source's current ones (UNVERIFIED: Google does not say which
    logins a point-in-time clone has; docs re-read 2026-11-28: <https://docs.cloud.google.com/sql/docs/sqlserver/backup-recovery/pitr>). A time outside the window is 400, and an instance without
    a log backup answers Google's "Successful backup required for carrying out the operation was
    not found." `getLatestRecoveryTime` answers the window.
  - A restore into the instance ("Restoring from a backup deletes the archived logs") starts the
    chain again. Differential and transaction log BAK imports, and imports with `noRecovery`, are
    400 on an instance with point-in-time recovery, as they would leave a database outside the
    chain.
  - **Transaction log exports**: `bakExportOptions.bakType` `TLOG`, with optional
    `exportLogStartTime` and `exportLogEndTime` (UTC; the start defaults to the retention's, the
    end to now), on an instance with point-in-time recovery (400 otherwise), write each log backup
    of the one database in the window into the folder `uri` names. A file already there is not
    written again, as Google documents. UNVERIFIED: Google does not document the files' names
    (docs re-read 2026-11-28: <https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak>); here they are
    `<database>_log_<firstLSN>_<lastLSN>.trn`.
- **Read replicas** ([Google's guide](https://docs.cloud.google.com/sql/docs/sqlserver/replication),
  read 2026-11-28), of SQL Server 2017, 2019 and 2022 Enterprise ("Read replicas are supported for
  SQL Server Enterprise edition"; another edition or 2025 is 400), up to 8 per primary, each a
  new SQL Server instance whose user accepts Microsoft's licence (412 otherwise).
  - **A difference from Google**: Cloud SQL replicates with Always On availability groups (read-scale
    groups); here a replica is **log shipping**, SQL Server's own: it is seeded from a base of each
    of the primary's databases and the primary's logins, restored `WITH STANDBY` (readable,
    read-only), then restores each of the primary's log backups, at most about 10 seconds behind
    (sessions on a database are ended for each restore). A database made on the primary follows;
    one dropped there is dropped. Logins are copied once, as the replica is made: "Logins aren't
    replicated" afterwards, as Google documents. Its `sqlserver` password is its primary's, as on
    Google (the logins are copied).
  - A primary must be RUNNABLE and its databases eligible: a single-user, offline, read-only,
    auto-close, distribution, published or snapshot database is Google's 400 "Instance is not
    eligible for replica creation."
  - `stopReplica` and `startReplica`, and `settings.databaseReplicationEnabled` false or true
    ("You cannot stop a replica"; replication is disabled with the setting), pause and resume
    restoring. `promoteReplica` recovers each database (`RESTORE ... WITH RECOVERY`), and the
    promoted instance has automated backups, as Google's. An import into a replica is 400, and a
    restore into a primary with replicas is 400.
  - **Cascading replicas**: `replicaConfiguration.cascadableReplica`, of an Enterprise Plus
    primary and in another region (400 otherwise), can have replicas of its own, up to four levels
    with the primary; a replica of a replica that is not cascadable is 400. A cascaded replica
    restores the same log backups after its parent. A replica's `REGIONAL` availability is served.
- **High availability**: `availabilityType` `REGIONAL` on every edition, and `instances.failover`
  with `failoverContext.settingsVersion`. Cloud SQL's standby takes over the instance's regional
  persistent disk; here the primary's and the standby's servers mount the instance's one volume,
  and only one runs at a time: a failover stops the primary's server (SQL Server checkpoints on
  shutdown), then starts the standby's on the same files behind the same Service, which recovers
  each database from its log. Every committed transaction is kept, as on a regional disk.
- **Major version upgrades** ([Google's guide](https://docs.cloud.google.com/sql/docs/sqlserver/upgrade-major-db-version-inplace),
  read 2026-11-28): `patch` of `databaseVersion`, which "must be later than the current version".
  UNVERIFIED (docs re-read 2026-11-28: <https://docs.cloud.google.com/sql/docs/sqlserver/upgrade-major-db-version-inplace>): Google publishes no table of paths; `upgradableDatabaseVersions` lists, and a patch
  takes, a later release of the same or a higher edition, or the same release of a higher edition
  (Express, Web, Standard, Enterprise, in that order); another is 400. The upgrade backs up each
  database and the logins, replaces the server with one of the new version and restores them, which
  upgrades each database and keeps its compatibility level, as Google says; a failed upgrade starts
  the old version again with the backup. A replica is upgraded with its primary
  (`includeReplicasForMajorVersionUpgrade`, 400 without it when the primary has replicas): each is
  rebuilt on the new version and seeded again.
- **SQL file imports** ([Google's guide](https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-sql),
  read 2026-11-28): `instances.import` with `fileType` `SQL` (`.sql` or `.sql.gz`) runs the file as
  `sqlcmd` does, its batches split on `GO` lines (with a count, `GO 3`), on one session that starts
  in `database`, which must exist; a `USE` statement in the file overrides it. `sqlImportOptions`'
  `parallel`, `threads` and `postgresImportOptions` are 400.
- **Refused as Google refuses them**: a SQL export ("Exporting from Cloud SQL to a SQL dump file
  isn't supported for SQL Server") and CSV imports and exports ("CSV is not currently supported in
  Cloud SQL for SQL Server"; bcp runs against the instance from a client, through the Auth Proxy)
  are 400. A differential export, or a full one that is a differential base, from a read replica
  is 400.
- **Striped BAK files**
  ([import-export-bak](https://docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak),
  read 2026-12-01): a striped export (`bakExportOptions.striped`, or `stripeCount` from 1 to 64; 65
  is 400) is one `BACKUP DATABASE ... TO DISK = ..., DISK = ...` across the stripes, written to the
  folder the `uri` names, which must be empty (the operation fails otherwise). With no
  `stripeCount`, "an optimal number of stripes is set automatically": here one per vCPU of the
  tier, at least 2 (UNVERIFIED (re-read 2026-12-01): Google does not say how it chooses). The files are named
  `DATABASE_stripe_NN_of_MM.bak` (UNVERIFIED (re-read 2026-12-01): Google does not document the names). A striped import
  (`bakImportOptions.striped`) restores every file in the folder its `uri` names as one stripe set;
  a folder with a stripe missing fails as SQL Server fails it ("The media set has N media
  families...").
- **TDE certificates** ([use-tde](https://docs.cloud.google.com/sql/docs/sqlserver/use-tde), read
  2026-12-01): an import of `fileType` `TDE` (`tdeImportOptions`: `name`, `certificatePath`,
  `privateKeyPath`, `privateKeyPassword`) is an `UPDATE` operation that creates the certificate in
  `master` as `gcloud_tde_user_NAME_GUID`, with the database master key made first if there is none;
  at most ten imported certificates; refused on a read replica ("You can't directly import external
  TDE certificates to replica instances"). An export of `fileType` `TDE` (`tdeExportOptions`) needs
  the certificate's full name, as `SELECT name FROM sys.certificates` lists it, and writes it with
  `BACKUP CERTIFICATE ... WITH PRIVATE KEY`, the key encrypted by the password given, to the two
  files, which must not exist. The password is never answered in the operation. Each server has
  `msdb.dbo.gcloudsql_drop_tde_user_certificate @certificate_name`, which drops an imported
  certificate no database uses, and refuses Cloud SQL's own and one in use (UNVERIFIED (re-read 2026-12-01): the
  procedure's parameter name and its messages, which Google does not publish).
- **Encrypted BAK imports** (`bakImportOptions.encryptionOptions`: `certPath`, `pvkPath`,
  `pvkPassword`, `keepEncrypted`): the backup's certificate is created in `master` before `RESTORE`
  reads the file. With `keepEncrypted` the certificate stays as an imported one and the database
  stays encrypted; without it "the imported backup will be decrypted, and the TDE certificate won't
  be saved on the server": encryption is turned off, its scan awaited, the database encryption key
  dropped, then the certificate. An import without `keepEncrypted` that leaves the database
  restoring (`noRecovery`) is 400, as it cannot be decrypted until it is online (UNVERIFIED (re-read 2026-12-01): Google
  does not document this case).
- The console: Create instance's point-in-time recovery and Zonal availability, Create read
  replica (with *Cascadable replica* and the licence checkbox), Promote, Stop and Start
  replication, Failover, Upgrade, Export of a transaction log with its start and end, a striped
  export (Striped export, Number of stripes) and a TDE certificate (Format *TDE certificate*), and
  Import of a SQL file, a striped or encrypted BAK file (The backup is encrypted, its certificate,
  private key, password and Keep the database encrypted) and a TDE certificate.

Striped and encrypted BAK files and TDE certificates are checked against a stand-in server by unit
tests (`TestSQLServerStripedBAK`, `TestSQLServerTDECertificates`, `TestSQLServerEncryptedBAKImport`,
`TestSQLServerTDEStatements`); UNVERIFIED (re-read 2026-12-01) against SQL Server itself, which no CloudBurrow test runs
without the user's acceptance of Microsoft's licence.

501, saying why: demotion, blue-green deployments, source representation instances and
customer-managed keys.

### Cloud SQL Studio for SQL Server (#1916)

[Google's page](https://docs.cloud.google.com/sql/docs/sqlserver/manage-data-using-studio), read
2026-12-01. A SQL Server instance's **Cloud SQL Studio** tab is the same Studio as PostgreSQL's and
MySQL's, with SQL Server's rules:

- **Sign-in**: the database, then **Built-in database authentication** with a user (`sqlserver` or
  one `users.insert` made) and its password, which SQL Server checks: a wrong one shows its own
  "Login failed for user 'app'.". There is no IAM database authentication ("Cloud SQL Studio doesn't
  support Active Directory authentication"): the dialog does not offer it, and a Studio or
  `executeSql` request with an IAM sign-in (`autoIamAuthn`) is refused before it reaches the server.
  The statements run as that user's SQL login, never as `sa`.
- **Explorer**: the database's schemas (`dbo` open; `sys`, `INFORMATION_SCHEMA`, `guest` and the
  fixed database roles' schemas left out), each with its tables (columns, indexes and keys), views,
  sequences, functions and stored procedures, as the signed-in user can see them, read from
  `sys.schemas`, `sys.objects`, `sys.indexes` and `INFORMATION_SCHEMA`. View actions write T-SQL:
  `SELECT TOP (1000)` with `[bracketed]` names, `INSERT`, `UPDATE`, `DELETE`, `DROP`, and `EXEC` for a
  stored procedure.
- **Runs**: a script is one T-SQL batch, run on a new session, as SQL Server runs a batch: "The GO
  command isn't supported" (it is `sqlcmd`'s separator, not T-SQL, so SQL Server answers it as it
  answers any batch with `GO`); only the result sets are shown, PRINT and informational messages are
  not; the first error is shown, statements before it having run. Binary columns (`binary`,
  `varbinary`, `image`, `rowversion`) are not displayed, as Google documents, and the results say so
  with Google's `CONVERT(NVARCHAR(4000), my_binary_column, 1)` advice (UNVERIFIED (re-read 2026-12-01): how Google's page
  draws such a column; here its cells are empty). At most 5 runs go at once on an instance with less
  than 10 GB of memory and 10 at 10 GB or more ("At most 'x' concurrent queries may be run on this
  instance. Try again later."), 10 MB and five minutes as on the other engines.
- **`instances.executeSql`** (the Data API) runs on a SQL Server instance with `dataApiAccess`
  `ALLOW_DATA_API` the same way, each statement without rows answered "(N rows affected)", values
  as SQL Server writes them as text (binary as `0x` and its hex digits, times as style 121,
  `uniqueidentifier` in its usual form, `bit` as 0 or 1). UNVERIFIED (re-read 2026-12-01): the 400 wording for
  `autoIamAuthn` on SQL Server, which Google does not document.

Checked against a stand-in that speaks SQL Server's wire protocol (TDS 7.4 with the TLS handshake
inside PRELOGIN, LOGIN7 with SQL authentication, result sets, errors and row counts) through
Microsoft's go-mssqldb with the instance's real connection settings (`TestSQLServerRunSQL`,
`TestStudioSQLServer`), the console backend against a fake server (`TestDBStudioSQLServer`), and the
page in headless Chrome against a stand-in Studio (`TestCloudSQLStudioSQLServerThroughThePage`, in the
sql shard, WCAG 2.1 AA). **UNVERIFIED (re-read 2026-12-01) end to end**: no test has run the Studio against Microsoft's
SQL Server image, which runs only for a user who accepts its licence; the Explorer's catalogue
queries in particular have run only against the stand-in.

### Migrating into it with Database Migration Service (#2257)

With `--services cloudsql,storage,datamigration`, Database Migration Service restores a SQL Server
database's backup files from Cloud Storage into a Cloud SQL for SQL Server instance, as Google's
homogeneous SQL Server migrations do
(<https://docs.cloud.google.com/database-migration/docs/sqlserver/guide>, read 2026-12-02):

1. Upload the backups in Google's layout: one folder per database, holding `full/` (`db.EPOCH.bak`,
   or a striped backup's files in a folder named by its epoch), optionally `diff/`
   (`db.EPOCH.bak`, `.dif` or `.diff`) and `log/` (`db.EPOCH.trn`; the last one `db.EPOCH.trn.final`
   once the source stops taking writes).
2. Create a source connection profile of the bucket
   (`gcloud database-migration connection-profiles create sqlserver SRC --region=us-central1
   --gcs-bucket=BUCKET --gcs-prefix=PATH`) and a destination profile of the instance
   (`sqlserver.cloudSqlId`, the console's **Cloud SQL for SQL Server (destination)**). The instance
   must not have point-in-time recovery on, and takes one migration job at a time.
3. Create a continuous job with `sqlserverHomogeneousMigrationJobConfig` (gcloud
   `migration-jobs create --sqlserver-databases=db1,db2`, at most 20 databases, with
   `--sqlserver-encrypted-databases` for encrypted backups' certificates and
   `--sqlserver-diff-backup`, `--sqlserver-promote-when-ready`), then verify and start it. Each
   database's full backup is restored, then its newest differential backup, then its log backups
   in order, each `WITH NORECOVERY`; a log backup the chain cannot take fails the database with
   "Missing WAL file at Log Sequence Number (LSN) ...", which `restart --restart-failed-objects`
   retries once the missing log is uploaded.
4. Once every database's `.trn.final` is restored the job's phase is `READY_FOR_PROMOTE`; promote
   it, or some databases (`--databases-filter`, the Databases tab's checked rows), to bring them
   online.

The destination runs SQL Server, so this runs only once you accepted Microsoft's licence (above).
Sources at a host or a Cloud SQL instance (migrations to PostgreSQL) and distributed availability
groups (`dagConfig`) answer `UNIMPLEMENTED`; the choices CloudBurrow made where Google documents
nothing are in [gaps.md](gaps.md#database-migration-service).

### Running the SQL Server tests

The compat tests that start SQL Server run only for a person who has accepted Microsoft's licence.
To run them, accept it yourself for both the instance and the test:

```sh
export CLOUDBURROW_ACCEPT_MSSQL_EULA=Y   # you accept Microsoft's SQL Server licence
cloudburrow up --name mssql --services cloudsql,cloudsql-mysql,storage --state-dir /tmp/mssql-state
eval "$(scripts/compat-env.sh mssql 2>/dev/null)"
go test -tags compat -run 'TestCloudSQLServer' -v ./test/compat/
```

`TestCloudSQLServerInstance` then creates a `SQLSERVER_2022_EXPRESS` instance (its first pull is
about 460 MB), checks it becomes `RUNNABLE`, makes a database and a user, and queries the server as
`sqlserver` through the official Go connector, reading back a database flag.
`TestCloudSQLServerBackupsAndBAK` takes an on-demand backup and restores it over a later row, exports
a database to a BAK file and imports it as another, and clones one database, which a user of the
source signs in to with their password. `TestCloudSQLServerPITR` clones a `SQLSERVER_2022_ENTERPRISE`
instance to a time between two writes and exports its transaction logs; `TestCloudSQLServerReadReplica`
makes a read replica, reads its primary's rows, waits for a later one and promotes it;
`TestCloudSQLServerHAUpgradeAndSQLImport` imports a SQL file into a `REGIONAL` instance, fails it
over and upgrades it from 2019 to 2022, keeping the rows. Each makes its instances and deletes them;
together they take about 25 minutes, so run them yourself, not in CI. Without the variable they skip, and
`TestCloudSQLServerRefusedWithoutEULA` checks the refusal instead; the unit tests in
`internal/service/sqladmin`, `internal/config` and `cmd/cloudburrow` always check the refusal and that
`ACCEPT_EULA` is never set without an acceptance on record, and check the backups, restores, clones
and BAK files' API answers and statements against a stand-in server (`TestSQLServerBackupAndRestore`,
`TestSQLServerAutomatedAndFinalBackups`, `TestSQLServerClone`, `TestSQLServerRestoreToNewInstance`,
`TestSQLServerBAKImportExport`, `TestSQLServerBackupStatements`, `TestSQLServerPITR`,
`TestSQLServerPITRPatchAndImports`, `TestSQLServerTLOGExport`, `TestSQLServerReadReplica`,
`TestSQLServerCascadingReplica`, `TestSQLServerHighAvailability`, `TestSQLServerMajorVersionUpgrade`,
`TestSQLServerSQLImport`, `TestSQLServerLogStatements`, `TestSQLServerNodeBackends`,
`TestCloudSQLConsoleSQLServerActions`, `TestCloudSQLConsoleSQLServerReplicaActions`).
No test that runs SQL Server itself has run in CloudBurrow's CI, which never accepts the licence.

## Read pools

Cloud SQL Enterprise Plus read pools (#1524), as Google documents them
(<https://docs.cloud.google.com/sql/docs/postgres/about-read-pools>, `create-read-pool` and
`read-pool-autoscaling`, for MySQL and PostgreSQL, read 2026-11-30):

- `instances.insert` with `instanceType` `READ_POOL_INSTANCE`, `masterInstanceName` and `nodeCount`
  (1 to 20; SQL Server's 1 to 7) makes a pool; `gcloud sql instances create --instance-type=READ_POOL_INSTANCE
  --node-count=N` sends it. Each node is a read replica server of its own, as AlloyDB's read pool nodes
  are (#2277): `sqlinst-<pool>-node-NN`, each with the primary's data through the engine's own
  replication. `instances.get` answers `nodeCount` and `nodes[]`: each node's `name`
  (`<pool>-node-01`...), `gceZone` (alternating across the region's zones), `ipAddresses` (its own
  private IP on a private network, else the host address its server is reached at), `dnsName` and
  `state` (`RUNNABLE`; `PENDING_CREATE` while it starts; `REPAIRING` when its server does not answer;
  `PENDING_DELETE` while it is removed).
- The pool's connection name is its **read endpoint**: the connectors and the Auth Proxy hand each new
  connection to the next node that answers; on a private network the pool's private IP is a Kubernetes
  Service over every node's server, so a VM's connections are spread the same way.
- `instances.patch` `nodeCount` scales it: new nodes start, removed ones go last first; `settings.tier`
  applies to every node. `instanceType` `READ_POOL_INSTANCE` with `nodeCount` makes a zonal read
  replica a pool (its address becomes the read endpoint's), and `READ_REPLICA_INSTANCE` with
  `settings.availabilityType` `ZONAL` makes a pool a read replica again. Each is an `UPDATE` operation.
- Refused as Google documents: a primary or pool that is not Enterprise Plus, a pool in another region,
  a pool of a replica or a pool (no cascading), a replica of a pool, `REGIONAL`, more than 20 nodes,
  `nodeCount` on anything but a pool, and on a pool `promoteReplica`, `stopReplica`, `startReplica`,
  `restart`, `failover`, `import`, `export`, `reencrypt`, `clone`, a major version upgrade (of the pool,
  or of its primary while it has one), stopping it (`activationPolicy` `NEVER`) and the shared-CA and
  customer-managed CA modes. A second pool create or scale of the same primary while one runs is 409,
  "Operation failed because another operation was already in progress." The other refusals are 400
  "Invalid request: ..." (wording UNVERIFIED, re-read 2026-11-30: the pages give none).
- **Autoscaling** (`settings.readPoolAutoScaleConfig`, gcloud's `--auto-scale-*`): `enabled`,
  `minNodeCount` and `maxNodeCount` (1 to 20, the pool's `nodeCount` between them),
  `targetMetrics` (`AVERAGE_CPU_UTILIZATION` 0.1 to 0.9, `AVERAGE_DB_CONNECTIONS` 10 to 100000; with
  both, the one asking for more nodes wins), `disableScaleIn`, and `scaleInCooldownSeconds` and
  `scaleOutCooldownSeconds` (at least 60, 600 by default). Every 15 s CloudBurrow reads each node's
  connections (the server's own count, less its reading) and CPU time (its pod's, as Cloud
  Monitoring's `cpu/utilization` is, over the tier's vCPUs), and scales out by as many nodes as the
  mean asks for and in by one node at a time, each an `UPDATE` operation, no sooner than the cooldown
  after the last scale the same way on the retention clock (which `/cloudburrow/v1/clock:advance`
  moves, for tests).
- **Operations** (#2345): a pool's create is a `CREATE_READ_POOL` operation, as create-read-pool's
  REST response shows (read 2026-12-02); scaling, conversion and autoscaling are `UPDATE`, a repair
  `REPAIR_READ_POOL`.
- **Automatic repair** (#2345; "Automatic repair occurs when the instance is down" or "the replication
  is broken", sqlserver/about-read-pools, read 2026-12-02): every 20 s CloudBurrow reads each node of a
  RUNNABLE pool whose primary is RUNNABLE. A node whose server does not answer is down (it answers
  `REPAIRING`); a PostgreSQL node in recovery with no streaming WAL receiver, or a MySQL node whose
  replication I/O or SQL thread is stopped, has its replication broken. Found so three readings in a
  row, the pool's faulty nodes are repaired in one `REPAIR_READ_POOL` operation: a node that is down is
  started again with its data; one whose replication is broken is rebuilt from the primary (a SQL
  Server node seeded again from its log chain). A SQL Server node's log shipping has no thread to read:
  its replication is broken when two of the primary's log cycles in a row (every 10 s) failed to
  restore the log on it, one failure being retried, the node seeded again, by the next cycle (#2345
  round 3). The pool stays RUNNABLE, its other nodes serving; a patch or delete meanwhile is 409. How
  soon Google repairs, whether it restarts or rebuilds, and how it sees a SQL Server node's replication
  broken (its nodes are Read Scale availability group replicas, not log shipping) are UNVERIFIED (docs
  re-read 2026-12-02, none says).
- **The primary blocked while its pool autoscales** (#2345 round 3): "All other operations on the
  read pool and the primary instance are blocked until read pool autoscaling completes", and "If a
  read pool autoscaling operation is in progress, you must wait for it to finish before running other
  updates on the read pool or on the primary instance" (read-pool-autoscaling for PostgreSQL, MySQL and
  SQL Server, read 2026-12-02). While the autoscaler's `UPDATE` runs, every request that changes the
  primary (a patch, a verb such as `restart`, `users`, `databases` and `sslCerts` changes, delete) is
  409 "Operation failed because another operation was already in progress."; reads, the connectors'
  certificates and `executeSql` are served. A scale by hand (`nodeCount` in a patch) does not block the
  primary, as the pages say only autoscaling does. That Google answers 409 rather than queueing the
  request behind the scale is UNVERIFIED (re-read 2026-12-02: the pages say only "blocked").
- **Maintenance** (#2345): a primary's maintenance event maintains its read pools and read replicas
  first, each in a `MAINTENANCE` operation of its own that ends before the primary's begins, every node
  of a pool restarted: "Cloud SQL always maintains read replicas before the primary instance", "If the
  primary instance has a maintenance window, read replicas observe the same maintenance window"
  (postgres/maintenance), and "A read pool receives maintenance before its primary instance, similar to
  read replicas" (sqlserver/about-read-pools), read 2026-12-02. A deny period on the primary skips
  them all.
- **Audit log** (#2345): each autoscaling change writes "the system event audit log message associated
  with method `cloudsql.instances.readPoolAutoScale`, which contains the old and new node count"
  (read-pool-autoscaling, read 2026-12-02) to Cloud Logging, in
  `cloudaudit.googleapis.com%2Fsystem_event` on the pool's `cloudsql_database`, service
  `cloudsql.googleapis.com`. The counts' names (`metadata.oldNodeCount`, `metadata.newNodeCount`), the
  `resourceName` (`projects/P/instances/I`) and the severity (`NOTICE`) are UNVERIFIED (re-read 2026-12-02:
  no page shows the entry).
- **Private Service Connect** on a pool (#2345; `settings.ipConfiguration.pscConfig` on its create or
  patch: `pscEnabled`, `allowedConsumerProjects`, `pscAutoConnections`): the pool answers its own
  `pscServiceAttachmentLink`, its read endpoint, and each node `nodes[].pscServiceAttachmentLink` and
  `nodes[].pscAutoConnections`, an attachment and automatic endpoints of its own, as the Admin API's
  `PoolNodeConfig` has them. A forwarding rule targeting a node's attachment reaches that node's server
  (and its pooler on 6432); one targeting the pool's reaches the read endpoint, which spreads
  connections over the nodes. Scaling in removes the node's endpoints. Google's guides say only that
  read pools "support connections using public IP, private services access, and Private Service
  Connect"; that the pool itself also has an attachment is UNVERIFIED (docs re-read 2026-11-30,
  still unanswered: <https://docs.cloud.google.com/sql/docs/postgres/about-read-pools>). The Cloud
  SQL connectors' PSC option reaches the pool's read endpoint from a VM of the network (#2348,
  [above](#the-connectors-over-private-service-connect-2348)), and each node has PSC DNS names of
  its own.
- **Managed connection pooling** on a pool (#2345; `settings.connectionPoolConfig`, PostgreSQL and
  MySQL): every node runs the pooler beside its server, with the pool's flags, and the pool answers
  `poolerCount`. The connectors and the Auth Proxy hand each connection to one node's pooler; the read
  endpoint's Service and each node's private or PSC address serve 6432 too. Turning it on or off
  restarts every node. SQL Server has no managed connection pooling, so a SQL Server pool with it is 400.
- **Switchover** of a primary that has a pool (#2345; advanced disaster recovery): the pool stays the
  old primary's (its `masterInstanceName` is unchanged), which becomes the DR replica, so the pool
  replicates the new primary through it; PostgreSQL nodes are rebuilt from the old primary, MySQL's keep
  replicating. The pool can still be scaled and patched, but a new pool of a DR replica is refused as a
  cascading pool. Google's pages say nothing of a pool through a switchover: what happens to it is
  UNVERIFIED (docs re-read 2026-11-30, still unanswered:
  <https://docs.cloud.google.com/sql/docs/postgres/about-read-pools>, which lists failover and promote
  among a pool's unsupported operations but not switchover). A switchover while a pool operation runs is 409.
- **SQL Server read pools** (#2345, <https://docs.cloud.google.com/sql/docs/sqlserver/about-read-pools>,
  `create-read-pool`, `read-pool-autoscaling`, read 2026-11-30): a SQL Server 2017, 2019 or 2022
  Enterprise primary on Enterprise Plus, 1 to 7 nodes, and the primary's replicas and pool nodes at most
  7 in all; no cascadable replica of that primary beside a pool, and not with advanced disaster
  recovery; autoscaling's `AVERAGE_DB_CONNECTIONS` 10 to 32767. Each node is a SQL Server read replica
  as #1916 serves them: seeded from the primary's databases and logins and restoring its log chain
  (`<pool>-node-NN` in the chain), not Google's Read Scale availability groups. The user accepts
  Microsoft's licence for the nodes' servers as for any SQL Server instance (`up --accept-mssql-eula`
  or the request's header; 412 without, before the primary is looked up when the request names a SQL
  Server `databaseVersion`, as create-read-pool's does). Checked only against the stand-in server by
  unit tests, and the refusal by `TestCloudSQLServerReadPoolRefusedWithoutEULA`: no CloudBurrow test
  runs SQL Server's image, so it is untested end to end (UNVERIFIED, re-read 2026-12-02: gaps.md).
  `TestCloudSQLServerReadPool` runs it only for a person who accepts Microsoft's licence
  (`CLOUDBURROW_ACCEPT_MSSQL_EULA=Y` for `up` and the test), and has never run.
  Cloud Monitoring and Query insights see each node by its node name.
- The console: **Create read pool** on an Enterprise Plus primary, SQL Server's too (Read pool instance
  ID, Node count, Machine type, Read pool autoscaling, Enable Private Service Connect with its allowed
  projects and automatic endpoint network, Enable managed connection pooling but not on SQL Server, and
  on SQL Server Microsoft's licence), **Convert to read pool** on a zonal read replica, **Edit read
  pool** (managed connection pooling on or off too) and **Convert to read replica** on a pool, whose
  **Read pool nodes** page lists its nodes, and with PSC each node's service attachment and automatic
  endpoints; a
  pool's page does not offer what Google refuses on one (Restart, Stop, Clone, Import, Export, Upgrade,
  Failover).

Tests: `TestReadPoolsThroughTheGoClient`, `TestReadPoolAutoscaling`, `TestReadPoolPrivateServiceConnect`,
`TestReadPoolManagedConnectionPooling`, `TestReadPoolNodeEndpointsServeThePooler`,
`TestReadPoolAfterSwitchover`, `TestSwitchoverNotRefusedForAPool`, `TestSQLServerReadPool`,
`TestReadPoolRepair`, `TestMaintenanceOfReplicasAndPoolsFirst`, `TestSQLServerReadPoolEULAFirst`,
`TestSQLAdminAuditEntry`, `TestSQLServerReadPoolRepairBrokenLogShipping`,
`TestPrimaryBlockedWhileItsPoolAutoscales` (unit); `TestCloudSQLReadPools` (PostgreSQL 17 and MySQL 8.4),
`TestCloudSQLReadPoolAutoscaling` (with its audit log entry and the primary blocked meanwhile), `TestGcloudSQLReadPools`,
`TestTerraformSQLReadPool2345`, `TestCloudSQLReadPoolPrivateServiceConnect`,
`TestCloudSQLReadPoolManagedConnectionPooling`, `TestCloudSQLReadPoolSwitchover`,
`TestCloudSQLReadPoolRepair`, `TestCloudSQLReadPoolMaintenance`,
`TestCloudSQLServerReadPoolRefusedWithoutEULA`, `TestCloudSQLServerReadPool` (licence opt-in only)
(compat, the sqlreplicas shard); `TestCloudSQLConsoleReadPool`, `TestCloudSQLConsoleReadPoolConnections`,
`TestCloudSQLConsoleReadPoolOperations` (browser).

## Managed connection pooling

`settings.connectionPoolConfig.connectionPoolingEnabled` on a Cloud SQL Enterprise Plus PostgreSQL instance runs a real pooler, PgBouncer 1.26.1 (ISC licence, the pinned `edoburu/pgbouncer` image), in a container of the instance's pod, as Google documents (<https://docs.cloud.google.com/sql/docs/postgres/managed-connection-pooling>, read 2026-11-22):

- Port 6432 is the pooler, 5432 stays the server's. The Cloud SQL connectors and the Auth Proxy (3307) reach the pooler while pooling is on. The pooler's host address is logged when it starts (`... pools connections: its pooler (port 6432) is at 127.0.0.1:PORT`).
- A user signs in with the password it has on the server (SCRAM or MD5): the pooler reads it from the server's `pg_shadow`.
- The flags are Google's, with Google's defaults: `pool_mode` (`transaction`, the default, or `session`), `max_pool_size` (50), `min_pool_size` (0), `max_client_connections` (5000), `max_prepared_statements` (0), `client_connection_idle_timeout` (0), `server_connection_idle_timeout` (600), `query_wait_timeout` (120), `server_lifetime` (3600) and `ignore_startup_parameters`. The three timeouts take 0 to 2147483 seconds. An unknown flag, a repeated one or a value out of range is 400.
- `poolerCount` (output only) is the tier's vCPUs divided by 4, at least 1. One PgBouncer process serves them all here.
- Turning pooling on or off restarts the instance, as Google documents. So does changing a flag here, whether or not Google's does (the page does not say).
- In transaction mode, Google's limitations are PgBouncer's: `SET`, `LISTEN`, session advisory locks and prepared statements without `max_prepared_statements` do not carry across transactions.

An Enterprise instance is refused 400. SQL Server is refused 400.

A VM reaches the pooler on 6432 at the instance's private IP and at its Private Service Connect endpoints, beside the server's 5432: both ports are in the VM's `private-services` NAT chain.

### Cloud SQL for MySQL

Cloud SQL for MySQL's managed connection pooling is, as Google documents it (<https://docs.cloud.google.com/sql/docs/mysql/managed-connection-pooling> and <https://docs.cloud.google.com/sql/docs/mysql/configure-mcp>, read 2026-11-22), "a server-side thread pool rather than an external connection multiplexer": "each open client connection still maintains a dedicated server session and counts toward the `max_connections` limit". The community MySQL server has no thread pool, so CloudBurrow runs one in front of it, in the instance's pod (`internal/mysqlpool`, run from the cloudburrow-storage image as `mysql-thread-pool`):

- The instance's Service's 3306 targets the thread pool, so every path a client takes goes through it: the host tunnel, the connectors and the Auth Proxy (3307), the private IP and the Private Service Connect endpoints. Clients keep connecting on 3306.
- Each client connection signs in to mysqld with a session of its own (the authentication exchange is relayed untouched, TLS included: the pool terminates the client's TLS with a certificate it makes at start, as mysqld does, and signs in to mysqld over TLS too).
- A statement runs only while it holds one of `max_pool_size` threads, from the command's first byte to the last packet of its answer, read by the MySQL client/server protocol (result sets, multiple results, prepared statements, cursors' fetches, `LOAD DATA LOCAL INFILE`). Between statements a connection holds no thread. A connection inside a transaction is given the next thread first. Replication sessions (`COM_BINLOG_DUMP`, `COM_REGISTER_SLAVE`) hold none.
- `max_pool_size` is the only flag, as Google documents. Its default "depends on the number of vCPU cores" (CloudBurrow's: one thread a vCPU, UNVERIFIED, re-read 2026-11-22); it takes a whole number from 1 (the page gives no range). Any other flag, PostgreSQL's included, is 400.
- Enterprise Plus only: an Enterprise instance is 400. Enabling it restarts the instance, as Google documents, and so does changing `max_pool_size` here. `thread_cache_size` defaults to 0 while it is on, unless a database flag sets it. `poolerCount` is not answered.
- Its metrics are in Cloud Monitoring: see [Pooling metrics](#pooling-metrics).

`TestCloudSQLMySQLManagedConnectionPooling` (compat, the official `sqladmin/v1` client and Cloud SQL Go connector for MySQL) shows it pools: with `max_pool_size` 2, eight clients at once have eight sessions (connection IDs), and the server, by its own clock (`SYSDATE(6)` at each statement's start and end), runs at most two of their half-second statements at a time; turned off, more than two run together.

The console has Connections' Enable Managed Connection Pool, with Advanced pooling options (MySQL's: `max_pool_size` alone), on the create page and in Edit. The Overview's Connect to this instance shows whether the instance pools connections.

### Pooling metrics

Managed connection pooling's metrics are in Cloud Monitoring (#2163), with Google's types, kinds, units, labels and monitored resources (<https://docs.cloud.google.com/monitoring/api/metrics_gcp_c>, read 2026-11-22), sampled every 60 seconds with the instance's other `cloudsql.googleapis.com` metrics (a read samples first when the last sample is older than ten seconds):

| Metric | Kind, unit | Resource | Read from |
| --- | --- | --- | --- |
| `database/mysql/conn_pool/threads` (`status`: `active`, `idle`) | GAUGE, 1 | `cloudsql_database` | the thread pool's threads busy and free |
| `database/mysql/conn_pool/pending_connections` | GAUGE, 1 | `cloudsql_database` | the connections queued for a thread |
| `database/mysql/conn_pool/avg_wait_time` | GAUGE, ms | `cloudsql_database` | the average wait of the statements given a thread since the last sample (0 when none was) |
| `per_database/conn_pool/client_connections` (`status`: `active`, `waiting`) | GAUGE, 1 | `cloudsql_instance_database` | PgBouncer's `SHOW POOLS` `cl_active` and `cl_waiting`, summed over the database's pools |
| `per_database/conn_pool/server_connections` (`status`: `active`, `idle`) | GAUGE, 1 | `cloudsql_instance_database` | `SHOW POOLS` `sv_active`, and `sv_idle` plus `sv_used` |
| `per_database/conn_pool/num_pools` | GAUGE, 1 | `cloudsql_instance_database` | the database's rows in `SHOW POOLS` (a pool a user) |
| `per_database/conn_pool/client_connections_avg_wait_time` | GAUGE, us | `cloudsql_instance_database` | `SHOW STATS` `avg_wait_time` (PgBouncer's last 60-second stats period) |
| `per_database/conn_pool/client_connections_attempts_count` | CUMULATIVE, 1 | `cloudsql_instance_database` | the pooler log's `login attempt` lines |
| `per_database/conn_pool/client_connections_error_count` | CUMULATIVE, 1 | `cloudsql_instance_database` | the pooler log's `pooler error` lines: the errors PgBouncer sends a client as it disconnects it (a failed sign-in, a server connection that failed, a timeout, a limit reached) |

The thread pool's figures are its page on pod port 13307 (`mysql-thread-pool --status`), read through the API server's pod proxy; no Service publishes it. PgBouncer's are read on its `pgbouncer` console database as `cloudburrow_stats`, its `stats_users`, which signs in only from the pod's loopback (the port-forward the CLI reads through, as before) and only to that database; the pooler itself reads the server's passwords as CloudBurrow's management role (#2208); every other sign-in is md5 against the server's password, SCRAM where the server keeps SCRAM, as before. The two cumulative counts run from the first time CloudBurrow read the instance's pooler log; each read takes the lines since the last. A database of the server no client has used through the pooler reads zero, with no pools. The console's own reads are not counted.

The instance's Overview offers them in its Chart list while pooling is on: MySQL's Connection pool threads (active), (idle), Connection pool pending connections and Connection pool average wait time; PostgreSQL's Client connections (active), (waiting), Server connections (active), (idle), Number of connection pools, Average wait time (the databases' mean), Client connection attempts count and Error count (both summed over the databases). Metrics explorer lists them under `cloudsql_database` and `cloudsql_instance_database`.

`TestCloudSQLConnectionPoolingMetrics` (compat, the official `sqladmin/v1`, Cloud SQL Go connector and `monitoring/apiv3` clients) runs pooled load and reads the series back: with `max_pool_size` 2 and eight clients looping one-second statements, PostgreSQL's database reads eight clients (at least five waiting), at most two server connections, one pool, an average wait above half a second, an error for each sign-in with a wrong password (pgx tries each address the connector's localhost resolves to) and eight attempts more than that; MySQL's pool reads two threads active, none idle, five or six pending and an average wait above half a second; after the load, nothing waits or is busy. `TestCloudSQLPoolingMetricsThroughThePage` (browser) picks Number of connection pools on a pooled instance's Overview by keyboard and sees its readings, and Metrics explorer's table of `client_connections`.

`TestCloudSQLManagedConnectionPooling` (compat, the official `sqladmin/v1` client and Cloud SQL Go connector) shows it pools. Eight clients signed in through the connector share at most `max_pool_size` 2 server connections. With pooling off, each client has a server connection of its own. `TestCloudSQLPrivateIPAndPSCReachableFromAVM` (compat) shows a VM reaching the pooler of one instance at its private IP and of another at a Private Service Connect endpoint, each answering PostgreSQL's SSLRequest on 6432.

