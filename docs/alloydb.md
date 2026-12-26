# AlloyDB for PostgreSQL

`--services alloydb` serves the AlloyDB Admin API (`alloydb.googleapis.com`) on `--port-alloydb`
(default `9063`), gRPC and JSON on one port, for v1, v1beta and v1alpha (#2191). Its clusters'
instances are PostgreSQL servers in the instance's cluster, and the AlloyDB connectors (the Go,
Java and Python connectors and the AlloyDB Auth Proxy) reach them through the connectors'
server-side proxy on port 5433 (`--alloydb-connector` moves it; with `--port-base` it is at the
base + 85, #2386). `env` exports:

| Variable | For |
|---|---|
| `CLOUDBURROW_ALLOYDB_ENDPOINT` | the client libraries' `WithEndpoint` (`http://` + it for REST), and the connectors' admin API endpoint |
| `CLOUDSDK_API_ENDPOINT_OVERRIDES_ALLOYDB` | `gcloud alloydb` |
| `CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT` | only when the connectors' listener is not on port 5433 (`--alloydb-connector` named another port, the instance has a port base or port range, or another instance holds 5433): its address, for a dialer that redirects |
| `CLOUDBURROW_ALLOYDB_TLS_ENDPOINT` | the same API over TLS, for the Java and Python connectors, which open only TLS channels |
| `CLOUDBURROW_ALLOYDB_CA_FILE` | the certificate authority of the TLS endpoint and of the clusters' servers, PEM |

Terraform's `google_alloydb_*` resources reach it through `cloudburrow terraform`
(`alloydb_custom_endpoint`). The console has AlloyDB's Clusters and Backups pages under Databases:
a cluster's page creates its instances, read pools and secondary clusters, edits an instance
(machine, flags, Managed Connection Pooling), exports and imports, promotes and switches over a
secondary, and backs up and restores.

Since #2251 the cluster's page also has Google's System insights (a Cluster (all instances) view
and one an instance: summary cards, charts and the events timeline), Query insights (an
instance's Database load chart and its queries, with Edit), the Overview's metrics chart, the
Maintenance window's Edit, an instance row's Edit with the database flags picker (Add flag, a flag
from the supported list, its value), and Create backup's Description and Labels; the Backups page
edits a backup's labels. Since #2253 System insights has Log errors, Query latency, Wait time
and Wait count and an instance's node charts, Query insights has each instance's Tags, and a
query or tag opens its details: Database load, Latency (P50, P95, P99, and P99 latency across the
cluster) and, for a query, its Query plan samples, each opening the plan's operations. Since
#2261 the Queries table is by client address too (Google's Client address filter, Load by lock
wait), the Tags table has Avg rows fetched, Load by CPU and Load by IO wait, and a tag's Database
load has its IO wait.

## The engine: PostgreSQL, or AlloyDB Omni

Google publishes AlloyDB Omni, AlloyDB's own engine, as the
[`google/alloydbomni`](https://hub.docker.com/r/google/alloydbomni) image. Its use is governed by
Google's [AlloyDB Omni License Terms](https://cloud.google.com/terms/alloydb-omni-marketplace-terms)
(free for development, evaluation and non-commercial use), which only you, the end user, may
accept. CloudBurrow never accepts them on anyone's behalf, in code, tests or CI. So an instance runs
one of two engines (#2207):

- **PostgreSQL** (the default, and what every cluster ran before #2207): the PostgreSQL server
  Cloud SQL for PostgreSQL uses here, of the cluster's major version (`POSTGRES_14` to
  `POSTGRES_18`; `POSTGRES_18` by default, [below](#database-versions-and-upgrades-2291)). The
  differences listed below follow.
- **AlloyDB Omni**, once you accept the terms: Google's image of the cluster's major version,
  pinned by digest in `dependencies.json` (15.18.0, 16.14.0 and 17.10.0, linux/amd64 and
  linux/arm64, arm64 in preview as Google marks it; Google publishes no Omni of PostgreSQL 14, and
  its PostgreSQL 18 images are behind a registration form, so a `POSTGRES_14` cluster runs
  PostgreSQL 14 whatever you accepted). The server keeps Omni's own `shared_preload_libraries`
  (`g_stats,google_columnar_engine,google_job_scheduler,google_ml_integration,google_storage`, as
  each image's published build steps set them), adding Query insights' `pg_stat_statements` and
  `auto_explain` after them (`shared_preload_libraries` is system-managed, not a flag, #2311), so System insights and Query
  insights read an Omni server as they do a PostgreSQL one, and AlloyDB's engine features are there: the columnar engine, the `google_ml_integration` extension
  and model endpoint management, `alloydb_scann`, the query plan cache and the index advisor. Their
  flags (`google_columnar_engine.*`, `google_db_advisor.enabled`, `google_ml_integration.*`) take
  effect as Omni's settings. Its container's shared memory is sized for the columnar engine's store
  (`google_columnar_engine.memory_size_in_mb`, 1024 MB by default, plus 256 MB), and it asks for the
  2 GB of memory Google's requirements name. Its `google_ml_integration`'s Vertex AI calls go to
  CloudBurrow's model relay, never to Google, and are counted
  ([below](#on-the-alloydb-omni-engine-2290)).

### Accepting the terms

Accept them yourself in one of these ways; each is recorded with the cluster as who accepted (the
user running CloudBurrow), when (UTC) and how, and `cloudburrow status` shows it (`status --format
json` as `alloydb_omni_terms`):

- for every new cluster of `POSTGRES_15`, `16` or `17`: `cloudburrow up --accept-alloydb-omni-terms`,
  `CLOUDBURROW_ACCEPT_ALLOYDB_OMNI_TERMS=Y` (exactly `Y`), or `"alloydb": {"acceptOmniTerms": true}`
  in a configuration file you name with `--config` or `CLOUDBURROW_CONFIG`. A `./cloudburrow.json`
  found in the working directory, which a repository can ship, cannot accept them: `up` refuses it;
- for one cluster: the console's Create cluster checkbox, "I accept the AlloyDB Omni licence terms",
  which links Google's terms; or the request header `X-CloudBurrow-Accept-AlloyDB-Omni-Terms: Y` on
  `CreateCluster` or `RestoreCluster` (gRPC metadata `x-cloudburrow-accept-alloydb-omni-terms`),
  which the checkbox sends.

A cluster's engine is chosen when it is created and kept: a cluster made before you accepted stays
on PostgreSQL, and one made under an acceptance keeps running Omni after an `up` without one. A
secondary cluster runs its primary's engine, under its primary's acceptance, as its servers
replicate the primary's. A backup or point-in-time restore makes a new cluster whose engine is
chosen as any new cluster's; a dump of an Omni cluster that uses Omni's extensions loads into a
PostgreSQL cluster only without them. The console shows each cluster's Database engine.

### What an explicit Omni request is

Google's AlloyDB API has no engine field: every Google cluster runs AlloyDB's engine, so nothing in a
request Google documents asks for Omni rather than PostgreSQL. CloudBurrow therefore takes as
explicit only its own request headers, on `CreateCluster` and `RestoreCluster`:

| Header (gRPC metadata in lower case) | Without an acceptance | With `up`'s acceptance |
|---|---|---|
| none | PostgreSQL | Omni (PostgreSQL for `POSTGRES_14` and `POSTGRES_18`, the default) |
| `X-CloudBurrow-AlloyDB-Engine: OMNI` | `FAILED_PRECONDITION`, saying how to accept; no cluster is made | Omni |
| `X-CloudBurrow-AlloyDB-Engine: POSTGRES` | PostgreSQL | PostgreSQL |
| `X-CloudBurrow-Accept-AlloyDB-Omni-Terms: Y` | Omni, accepted by this request | Omni, accepted by this request |

An explicit Omni request for `POSTGRES_14`, an engine other than `OMNI` or `POSTGRES`, an acceptance
other than `Y`, or both `Y` and `POSTGRES`, is `INVALID_ARGUMENT`; so is one for `POSTGRES_18`.

The version a cluster gets when its request names none (#2291): AlloyDB's default, `POSTGRES_18`,
has no Omni image here, so an explicit Omni request (`OMNI` or `Y`) that names no version takes the
Omni engine's own default, the image Google publishes untagged: `google/alloydbomni:latest` is
16.14.0 (the same digest, Docker Hub's tag list read 2026-11-29; Omni's version policy names no
default), so `POSTGRES_16`. Every other request takes `POSTGRES_18`, as Google's API answers it,
even when `up` accepted the terms: that cluster runs PostgreSQL 18, which `up` says when it starts.
The console's Create cluster preselects PostgreSQL 18; with the Omni box checked, choose 15, 16 or
17. AlloyDB's engine flags are not
taken as a request for Omni: clusters and Terraform configurations made before #2207 carry them, and
on PostgreSQL they are still accepted and stored, as before. With the Go client, set a header with
`callctx.SetHeaders(ctx, "x-cloudburrow-alloydb-engine", "OMNI")`
(`github.com/googleapis/gax-go/v2/callctx`), which sends it over gRPC and REST; the name must be in
lower case there, as gRPC metadata keys are.

### Running the Omni test yourself

No test of CloudBurrow's, and no CI job, runs Omni, so the Omni engine is Implemented, not
Verified. `TestAlloyDBOmniEngine` runs it, and skips unless you opt in. Only if you accept Google's
AlloyDB Omni License Terms, run, from a CloudBurrow checkout (it pulls the Omni images of 16 and 17,
about 1 GB each):

```sh
make build
export CLOUDBURROW_ACCEPT_ALLOYDB_OMNI_TERMS=Y
bin/cloudburrow up --detach --name omni --services alloydb --accept-alloydb-omni-terms
eval "$(scripts/compat-env.sh --name omni --services alloydb)"
go test -tags compat -count=1 -timeout 40m -run '^TestAlloyDBOmniEngine$' ./test/compat/
bin/cloudburrow stop --name omni && bin/cloudburrow delete --name omni
```

It creates a `POSTGRES_16` cluster whose primary runs with the columnar engine, index advisor and
model support flags on, checks the server is Omni 16 with `google_columnar_engine`,
`google_ml_integration` and `alloydb_scann` (and creates them), that each flag took effect, and
that a table goes into the column store, that Omni's preloads are kept beside `pg_stat_statements`
and `auto_explain` and the server writes the csvlog Query insights reads; then a `POSTGRES_17` cluster asked for by
`X-CloudBurrow-AlloyDB-Engine: OMNI`, which runs Omni 17, and a `POSTGRES_14` one, which runs
PostgreSQL. Without the opt-in, `TestAlloyDBOmniRefusedWithoutAcceptance` runs instead.

### Differences on the PostgreSQL engine

- `google_ml_integration` is CloudBurrow's own build of its SQL surface, calling model endpoints on
  this machine ([AlloyDB AI](#alloydb-ai-google_ml_integration-2285)).
- `alloydb_scann`, `google_columnar_engine`, `google_db_advisor`, `bigquery_fdw`,
  `google_plan_management`, `parameterized_views` and `external_search_fdw` are CloudBurrow's own
  builds of their SQL surface ([AlloyDB's own
  extensions](#alloydbs-own-extensions-2317)): the columnar engine plans and runs a columnar scan
  but keeps no column store in memory, and ScaNN indexes are IVF indexes without quantization.
- AlloyDB's other engine features are absent: adaptive autovacuum and the AlloyDB query plan
  cache. Their flags (`alloydb.*`) are accepted, validated and stored, and PostgreSQL keeps them as
  placeholder settings with no effect.

## Database versions and upgrades (#2291)

New clusters are `POSTGRES_14` to `POSTGRES_18`, and one whose request names no version is
`POSTGRES_18`, which Google's version policy names the default ("PostgreSQL 18 (default)",
re-read 2026-11-29: <https://docs.cloud.google.com/alloydb/docs/db-version-policies>). The API
reference says only that "a default database version will be used" and `gcloud alloydb clusters
create` names no default for `--database-version`, so the API's default is what gcloud without the
flag, Terraform without `database_version` (optional and computed: it reads `POSTGRES_18` back and
plans clean) and the console's Create cluster (PostgreSQL 18 preselected, labelled "(default)")
get. A secondary cluster takes its primary's version.

Database flags follow the version notes of Google's flags page (re-read 2026-11-29:
<https://docs.cloud.google.com/alloydb/docs/reference/database-flags>): the PostgreSQL settings it
marks "(PostgreSQL 16 or later)" (`createrole_self_grant`, `debug_io_direct`,
`debug_logical_replication_streaming`, `enable_presorted_aggregate`, `gss_accept_delegation`,
`icu_validation_level`, `max_parallel_apply_workers_per_subscription`, `reserved_connections`,
`scram_iterations`, `send_abort_for_crash`, `send_abort_for_kill`, `vacuum_buffer_usage_limit`),
"(PostgreSQL 17 or later)" (`allow_alter_system`, `commit_timestamp_buffers`,
`enable_group_by_reordering`, `event_triggers`, `max_notify_queue_pages`,
`multixact_member_buffers`, `notify_buffers`, `serializable_buffers`, `subtransaction_buffers`,
`trace_connection_negotiation`, `transaction_buffers`, `transaction_timeout`) and "(PostgreSQL 18 or
later)" (`autovacuum_vacuum_max_threshold`, `autovacuum_worker_slots`,
`enable_distinct_reordering`, `enable_self_join_elimination`, `file_copy_method`,
`io_max_combine_limit`, `io_max_concurrency`, `io_method` with only `sync` and `worker`, as Google
supports, `max_active_replication_origins`, `md5_password_warnings`, `ssl_groups`,
`ssl_tls13_ciphers`, `vacuum_max_eager_freeze_failure_rate`, `vacuum_truncate`) are accepted from
that version, listed by `ListSupportedDatabaseFlags` with those `supported_db_versions` (and
offered by the console's flags picker only on such a cluster), and refused with
`INVALID_ARGUMENT` on an older one. The page gives no types or bounds for them: they are
PostgreSQL's own (UNVERIFIED, re-read 2026-11-29: Google's wording of the refusal). On
PostgreSQL 18 the extensions are pgAudit 18.0 ([pgAudit](#pgaudit-2278)),
`google_ml_integration` with `ai.extract` and `ai.classify`, the [extensions image's](#extensions-by-version-2302)
(`pgcrypto` at Google's 1.3 among them) and PostgreSQL's contrib modules (`hstore` 1.8, `pg_trgm`
1.6 and `uuid-ossp` 1.1, the versions Google lists).

## Extensions by version (#2302)

Google's extensions page (re-read 2026-11-30, "Last updated 2026-11-17":
<https://docs.cloud.google.com/alloydb/docs/reference/extensions>) says "All of these extensions
are available on every AlloyDB instance". On the PostgreSQL engine every server runs its version's
extensions image. CloudBurrow builds that image on the machine from the version's pinned
PostgreSQL image (`components.AlloyDBExtBuild`), once per version, and loads it into the cluster;
pgAudit's and `google_ml_integration`'s images are built over it. With
`CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES=1` set on `up`, the instance builds none of a version's
extensions, PostGIS, and plv8 and rdkit images: it uses them only as they already are in Docker
(`go run ./tools/alloydbimages` builds them ahead, as CI does), and a server whose version's images
are not there fails to start, saying so, rather than start without the extensions (#2621). Each
release in it is pinned by the hash of its GitHub archive:

| Extension | 14 | 15 | 16 | 17 | 18 | Google lists |
| --- | --- | --- | --- | --- | --- | --- |
| `pg_hint_plan` | 1.4.2 | 1.5 | 1.6.0 | 1.7.0 | 1.8.0 | the same, by version |
| `pg_cron` | 1.6 | 1.6 | 1.6 | 1.6 | 1.6 | 1.6.7 (the release; its control file's version is 1.6) |
| `pglogical` | 2.4.8 | 2.4.8 | 2.4.8 | 2.4.8 | 2.4.8 | 2.4.8 |
| `vector` | 0.8.5.google-1 | 0.8.5.google-1 | 0.8.5.google-1 | 0.8.5.google-1 | 0.8.5.google-1 | 0.8.5.google-1 (pgvector 0.8.5 with Google's `evaluate_query_recall`, [below](#alloydbs-own-extensions-2317)) |
| `pg_textsearch` | — | — | — | 1.3.0 | 1.3.0 | 1.3, "supported only on ... PostgreSQL 17 or higher" |
| `pgcrypto` | 1.3 | 1.3 | 1.3 | 1.3 | 1.3 | 1.3 |

Each version is the extension's `default_version` in `pg_available_extensions` and the
`extversion` that `CREATE EXTENSION` makes. On PostgreSQL 18, `pgcrypto`'s control file has
default 1.3, which the contrib's own `pgcrypto--1.3.sql` installs, and its update to 1.4 is removed
(#2311). On 14 to 16, `pg_textsearch` is not listed and
`CREATE EXTENSION pg_textsearch` fails with PostgreSQL's "not available" error. UNVERIFIED
(re-read 2026-11-30): the wording of that error and of the flag-off refusals below, which Google
does not show; and that Google's `pg_textsearch` is 1.3.0 and not a later 1.3.x.

The page says to set a flag "before you can use CREATE EXTENSION" for `pg_cron`
(`alloydb.enable_pg_cron`), `pg_hint_plan` (`alloydb.enable_pg_hint_plan`) and `pglogical`
(`alloydb.enable_pglogical` and `alloydb.logical_decoding`). With its flag `on`, the server
preloads the library, which restarts it as the flag's restart does. With the flag off it is not
preloaded:

- `CREATE EXTENSION pg_cron` and `pglogical` fail with the extensions' own errors.
- `pg_hint_plan` can still be made, and `LOAD 'pg_hint_plan'` loads it for one session, as the
  page allows.

`alloydb.logical_decoding=on` sets `wal_level=logical`. `pg_cron` runs its jobs over the server's
own socket (`cron.host`); the database is `cron.database_name` (default `postgres`). The
`pg_textsearch` library must be preloaded and has no flag, so a 17 or 18 server always preloads
it ("AlloyDB manages shared preload libraries automatically").

### PostGIS and pgRouting (#2310)

The page lists PostGIS 3.6.4 and the extensions it includes, and pgRouting "3.3.0 (PostgreSQL 14)
3.6.2 (PostgreSQL 15 and later)", with no flag. Every PostgreSQL-engine server runs its version's
PostGIS image, built over its extensions image (`components.AlloyDBPostGISBuild`), once per
version per machine and reused by its tag's hash:

| Extension | 14 | 15 | 16 | 17 | 18 | Google lists |
| --- | --- | --- | --- | --- | --- | --- |
| `postgis` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 |
| `postgis_raster` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | included in PostGIS |
| `postgis_sfcgal` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | included in PostGIS |
| `postgis_tiger_geocoder` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | included in PostGIS |
| `postgis_topology` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | included in PostGIS |
| `address_standardizer` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | included in PostGIS |
| `address_standardizer_data_us` | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | 3.6.4 | included in PostGIS |
| `pgrouting` | 3.3.0 | 3.6.2 | 3.6.2 | 3.6.2 | 3.6.2 | the same, by version |

PostGIS is OSGeo's 3.6.4 release tarball and pgRouting its GitHub release archive, each pinned by
hash; alpine's own `postgis` package is 3.6.3 and built for alpine's PostgreSQL, not the images'.
They are compiled against alpine's GEOS, PROJ, GDAL (raster), SFCGAL, JSON-C, protobuf-c and Boost
packages. PostGIS and pgRouting are GPL: their source is downloaded and compiled into the local
image on your machine, as alpine's packages are installed into it, and none of it is in this
repository. The build takes about 1.5 minutes per version on an M-series Mac, the first time a
server of that version starts; a build that fails leaves the server on its extensions image
without PostGIS and pgRouting, and says why in the log. UNVERIFIED (re-read 2026-11-30): the
GEOS, PROJ, GDAL and SFCGAL versions Google builds PostGIS with, and the GDAL drivers it enables
(`postgis.gdal_enabled_drivers`, which here is PostGIS's default), which the page does not give.

### plv8 and rdkit (#2315)

The page lists `plv8` 3.2.3 ("Provides a procedural language for enabling JavaScript") and `rdkit`
4.8.0 ("Provides functions for comparing, manipulating, and identifying molecular structures"),
one version each, with no flag. Every PostgreSQL-engine server runs its version's plv8 and rdkit
image, built over its PostGIS image (`components.AlloyDBPLV8RDKitBuild`), once per version per
machine and reused by its tag's hash:

| Extension | 14 | 15 | 16 | 17 | 18 | Google lists |
| --- | --- | --- | --- | --- | --- | --- |
| `plv8` | 3.2.3 | 3.2.3 | 3.2.3 | 3.2.3 | 3.2.3 | 3.2.3 |
| `rdkit` | 4.8.0 | 4.8.0 | 4.8.0 | 4.8.0 | 4.8.0 | 4.8.0 |

alloydbsuperuser's members create both, as they do the page's other extensions (both control files
are marked trusted), and own them; a user without alloydbsuperuser is refused. plv8's language is a
trusted one, so any role with `USAGE` writes functions in it.

**plv8** is upstream's 3.2.3 release, pinned by hash. Its own build compiles V8 from source, which
takes hours and does not build on musl (the images are alpine), so it is compiled against the V8
that alpine's `nodejs-libs` package ships as `libnode` (V8 13.6, a few releases past the 11.x that
3.2.3 vendors). That takes a few renames, made by `sed` in the Dockerfile and none of them a change
of behaviour: `GetInternalField` returns `Local<Data>` since V8 12, `ScriptOrigin` no longer takes
an isolate, `ArrayBuffer::Allocator::Reallocate` (which V8 never called) is gone, and PostgreSQL
18's `TupleDesc` is read with `TupleDescAttr`, as plv8's own 3.2.4 does. On PostgreSQL 14 and 15,
whose `DatumGetNumeric` macro casts to `Numeric`, the cast is ambiguous with V8's `v8::Numeric`
after `using namespace v8`, so the macro is redefined in `plv8_type.cc` to cast to `::Numeric`
(PostgreSQL 16 made it an inline function). `plv8_version()` answers
3.2.3. UNVERIFIED (re-read 2026-12-01): the V8 release Google builds plv8 3.2.3 with, which the
page does not give.

**rdkit** is RDKit's cartridge from RDKit's `Release_2025_09_6`, the last release of the first
series whose cartridge is 4.8.0, pinned by hash and statically linked, with InChI, the Avalon
toolkit and CommonChem JSON as RDKit's own cartridge builds have them (`mol_inchi`, `avalon_fp`,
`mol_to_json`). `CREATE EXTENSION` makes 4.8.0; `rdkit_toolkit_version()` answers 2025.09.6 and
`rdkit_version()` the cartridge's own 0.77.0, as upstream's does. RDKit's libraries do not depend on the PostgreSQL
version, and compiling them takes longer than anything else here (5.5 minutes on 4 cores of an
M-series Mac), so they are an image of their own, `dev.local/cloudburrow-alloydb-rdkit`, built
once per machine the first time any AlloyDB server starts; each version's image then compiles only
the cartridge's sources against that version's headers, with the libraries mounted for the build
and not copied into the server's image. UNVERIFIED (re-read 2026-12-01): which RDKit release Google
builds the 4.8.0 cartridge from (`Release_2025_09_1` to `Release_2026_09_3` all make 4.8.0), and
whether it has InChI and Avalon.

Licences: plv8 PostgreSQL, V8 BSD-3-Clause, `libnode` MIT (with the ICU, OpenSSL, c-ares, nghttp2,
brotli, zstd, simdjson, simdutf and ada libraries it links), RDKit and the Avalon toolkit
BSD-3-Clause, InChI MIT, RingDecomposerLib BSD-3-Clause, better-enums BSD-2-Clause and Boost BSL-1.0:
no GPL, LGPL or AGPL. Cairo and FreeType, which RDKit can draw with, are off. As with PostGIS, the
sources are downloaded and compiled into a local image on your machine, and none of them is in this
repository. A build that fails leaves the server on its PostGIS image without plv8 and rdkit, and
says why in the log.

### AlloyDB's own extensions (#2317)

Google publishes no source of the extensions only AlloyDB has. CloudBurrow builds them from
their documented SQL surface (re-read 2026-12-01: the extensions page, `create-scann-index`,
`tune-indexes`, `reference/ann-index-reference`, `columnar-engine/*`, `use-index-advisor`,
`configure-access-real-time-data`, `query-plan-management`, the parameterized secure views pages,
`elastic-search`, `opensearch`, `solr-search`), as C and SQL in
`internal/components/alloydbgoogle/`, compiled into each version's `google_ml_integration` image
when the instance builds it, with `alloydb_scann`, `google_columnar_engine`,
`google_plan_management` and `parameterized_views` preloaded on every PostgreSQL-engine server (the
last two idle until their flag is on). Each is trusted, so a member of alloydbsuperuser creates it.

| Extension | 14 | 15 | 16 | 17 | 18 |
|---|---|---|---|---|---|
| `alloydb_scann` | 0.1.3 | 0.1.3 | 0.1.3 | 0.1.3 | 0.1.3 |
| `google_columnar_engine` | none | 10.5 | 10.6 | 10.6 | 10.6 |
| `google_db_advisor` | 1.1 | 1.1 | 1.1 | 1.1 | 1.1 |
| `bigquery_fdw` | 1.1 | 1.1 | 1.1 | 1.1 | 1.1 |
| `google_plan_management` | 1.0 | 1.0 | 1.0 | 1.0 | 1.0 |
| `parameterized_views` (and `parameterized_secure_views`) | 1.0 | 1.0 | 1.0 | 1.0 | 1.0 |
| `external_search_fdw` | none | none | none | 1.0 | 1.0 |
| `vector_assist` | none | none | none | 1.0 | 1.0 |

**alloydb_scann** adds the `scann` index access method with the `l2`, `dot_product` and `cosine`
operator classes over pgvector's `vector`, and its options: `mode` (`AUTO`, the default, or
`MANUAL`), `num_leaves`, `quantizer` (`SQ8`, `AH`, `FLAT`), `optimization`, `max_num_levels` and
`auto_maintenance`, validated as Google's pages give them. Each index is an IVF index (pgvector
0.8.5's IVFFlat, built and searched through it) of `num_leaves` lists; in `AUTO` mode
`num_leaves` is the square root of the rows (`tune-indexes`). The build refuses what Google's
does, in its words: an empty table (`FAILED_PRECONDITION`), fewer than 10,000 rows in `AUTO` mode,
one row or no more rows than leaves (`INVALID_ARGUMENT`), and a partitioned parent; the
`scann.allow_blocked_operations` setting (alloydbsuperuser's members only) and the
`scann.enable_index_with_insufficient_data` flag bypass them. The search settings
`scann.num_leaves_to_search`, `scann.pct_leaves_to_search`, `scann.pre_reordering_num_neighbors`,
`scann.num_search_threads` and `scann.satisfy_limit` set how many lists a search reads.
`pg_stat_ann_indexes` (with `indexconfig` such as `{num_leaves=110,max_num_levels=1,quantizer=SQ8}`
and the leaves' size distribution), `pg_stat_ann_index_creation` and
`scann_index_maintenance('index')` (a rebuild, a `MANUAL` index's leaves grown with its rows) are
there. Automatic maintenance (`maintain-vector-indexes`, #2317 round 3) runs as Google's does: a
"ScaNN index maintenance launcher" background worker wakes every
`scann.maintenance_background_naptime_s` (60 seconds by default) and starts up to
`scann.max_background_workers` workers, which rebuild (`REINDEX INDEX CONCURRENTLY`) each
maintained index (`AUTO` mode, or `auto_maintenance = on`) whose table has changed by a tenth since
its build; a `MANUAL` index gets leaves in proportion to its rows, so it splits as the table grows.
With `scann.enable_preview_features` on (or `scann.enable_index_with_insufficient_data`), a
maintained index on a table with too few rows is made anyway and built once the table has enough
(10,000 rows in `AUTO` mode, more than `num_leaves` in `MANUAL`); `scann.enable_index_maintenance`
off stops it all. Not built: quantization (vectors are stored whole, so recall is IVFFlat's and an
index is larger than Google's) and two- and three-level trees, which an IVF index cannot be
faithfully; `halfvec`, which Google does not document for ScaNN.

**google_columnar_engine** needs the `google_columnar_engine.enabled` flag, as on Google
(`CREATE EXTENSION` refuses it otherwise; PostgreSQL 14 has none). Its functions
(`google_columnar_engine_add`, `_drop`, `_estimate`, `_refresh`, `_recommend`,
`_reset_recommendation`, `_add_index`, `_drop_index`, `_memory_available`), the
`google_columnar_engine.relations` flag and its views (`g_columnar_relations`,
`g_columnar_columns`, `g_columnar_recommended_columns`, `g_columnar_indexes`) record which columns
are in the column store. A `SELECT` over a table of at least 5,000 rows whose needed columns are all
in it is planned as Google's "Verify columnar engine usage" shows: an `Append` of a `Custom Scan
(columnar scan)`, with `Rows Removed by Columnar Filter` and `Columnar cache search mode`, over a
`Seq Scan` that is `(never executed)`. The columnar scan reads the heap: there is no in-memory
column store, so it is no faster, and `google_columnar_engine.memory_size_in_mb` reserves nothing.
`google_columnar_engine_recommend` recommends the needed columns of the most scanned tables.

Round 3 (#2317) adds `monitor-tune`'s and `add-frequent-expressions`' surfaces. `EXPLAIN
(COLUMNAR_ENGINE)` adds a `Columnar Check:` line under each scan the columnar scan was not chosen
for, with the first cause: `table is too small`, `column "c" is not in the CE store` or `column
"c" has a CE unsupported data type` (the last two worded from the page's prose; UNVERIFIED, re-read 2026-12-01), and
with `ANALYZE` the columnar scan's `Bytes fetched from storage cache` (the needed columns' bytes it
read). `g_columnar_stat_statements` (which, as Google's, needs the `pg_stat_statements` extension)
has each statement's `columnar_unit_read` (a unit is 4,096 blocks, as Google's example's numbers
give it), `page_read`, `rows_filtered` and `columnar_scan_time` (milliseconds; UNVERIFIED, re-read 2026-12-01), by user,
database and query ID; the vectorized times are 0, as there is no vectorized execution. Virtual
columns for expressions (PostgreSQL 16 and later): `google_columnar_engine_add(...,
expressions => '"profile ->> ''email''"')` adds `->` and `->>` expressions on `json` and `jsonb`
columns, in Google's quoted syntax, to `g_columnar_virtual_columns` (`category`, `database_name`,
`schemas`, `relations`, `description` such as `profile->>'email'`, `column_data_type`, `status`,
`last_accessed_time`, `num_times_accessed`); with `google_columnar_engine.enable_virtual_columns_scan`
on, a filter on the expression is satisfied by the virtual column, so the scan is columnar without
its base column in the store. `_drop` removes them. The job scheduler, a "google_job_scheduler"
background worker, runs auto-columnarization (`google_columnar_engine_recommend()`) every
`google_columnar_engine.auto_columnarization_schedule` (`EVERY N HOURS` or `EVERY N DAYS`, every
hour by default) while `enable_auto_columnarization` is on, and the index advisor's analysis (below)
in each database that has the extension; `g_columnar_schedules` shows them (`schedule_name`,
`schedule`, `last_run_start_time`, `last_run_end_time`, `next_run_time`, `run_count`,
`last_run_status`: Google documents the view but not its columns, so these are UNVERIFIED, re-read 2026-12-01), and
`google_columnar_engine_internal.run_schedule('AUTO_COLUMNARIZATION' | 'INDEX_ADVISOR')`
(CloudBurrow's, alloydbsuperuser's members) runs one now. The `google_columnar_engine.*`,
`google_db_advisor.*`, `google_job_scheduler.*` and `scann.*` flags of `reference/database-flags`,
`columnar-engine-flags`, `index-advisor-flags` and `alloydb-flags` are accepted, with their restarts
and bounds; the schedules are checked to be `EVERY N HOURS` or `EVERY N DAYS`.

**google_db_advisor** gives `google_db_advisor_recommend_indexes()`, `google_db_advisor_reset()`
and the views `google_db_advisor_recommended_indexes`, `google_db_advisor_workload_report` and
`google_db_advisor_workload_statements`. It reads the statements `pg_stat_statements` (preloaded on
every server) recorded, plans each generically with hypothetical indexes (HypoPG's, in the image
since #2311) on the columns its sequential scans filter, up to `google_db_advisor.max_index_width`,
and recommends each index that lowers a statement's cost, in Google's form (`CREATE INDEX ON
"School"."Students"("age")`) with its estimated size. With
`google_db_advisor.enable_vector_index_advisor` on (the default) and `alloydb_scann` created, a
statement that orders a sequential scan of a table of at least 10,000 rows by a vector distance
(`<->`, `<=>`, `<#>`) of a column no ScaNN index has gets `CREATE INDEX ON "s"."t" USING scann
("embedding" cosine)` (the form is CloudBurrow's; UNVERIFIED, re-read 2026-12-01). The analysis also runs on a schedule
(`google_db_advisor.enable_auto_advisor`, every `google_db_advisor.auto_advisor_schedule`, 24 hours
by default), as postgres, within `recommendation_max_time_in_seconds` a run and
`auto_advisor_max_time_in_seconds_per_day` a day; it plans each statement with the extension's
schema and `public` as its `search_path`, so a statement naming a table elsewhere unqualified is
passed over. The
console's Query insights Edit has Google's Enable index advisor, Enable recommendations and the
refresh frequency, as those flags.

**bigquery_fdw** reads the instance's own BigQuery, never Google's: `CREATE SERVER ... FOREIGN DATA
WRAPPER bigquery_fdw OPTIONS (runtime_project ...)`, a user mapping, and foreign tables `OPTIONS
(project, dataset, table [, runtime_project])` whose columns are named as BigQuery's. A scan sends
its GoogleSQL (the needed columns, and the filters BigQuery evaluates: a column compared with a
constant, `LIKE`, `IS [NOT] NULL`, `AND`, `OR`, `NOT`) through the server's gateway, which runs it
with BigQuery's `jobs.query` as the project's AlloyDB service agent (#3413; Google's page says the
cluster's `serviceAccountEmail` and gives no form for it): with `--iam-enforcement on` grant that
agent BigQuery's roles, as on Google. The server is named in the gateway URL `up` starts it with; a
scan that names no server of the instance is refused, never run as another account. The first `up`
of this release therefore restarts each AlloyDB server an earlier one started, once. `EXPLAIN VERBOSE` shows it as
`BigQuery Query`. Values follow Google's type mapping (`TIMESTAMP` as `timestamptz`, `BYTES` as
`bytea`, `ARRAY` as an array, or a `vector` with `bigquery_fdw.enable_vector_downcasting` on). The
foreign tables are read-only. An instance that does not serve BigQuery answers that it is not
reachable. Not built: aggregate, `LIMIT` and join pushdown.

**google_plan_management** (Preview on Google) needs the `google_plan_management.enabled` flag,
which restarts the instance, as on Google; `google_plan_management.enable_track_plans` and
`google_plan_management.enable_steer_plans` (both on by default) need no restart. `CREATE
EXTENSION google_plan_management` makes `google_plan_management_role` (granted to
alloydbsuperuser with ADMIN OPTION), the views `tracked_plans_view` and `managed_plans_view` with
Google's columns in Google's order, and `approve_plan`, `deny_plan` and `update_plan_status(...,
'delete')`. The plan repository is the preloaded library's shared memory, up to 100,000 plans with
no retention, kept across restarts as `pg_stat_statements` keeps its statistics. A query's
`logical_query_id` is PostgreSQL's query identifier and its `plan_id` a hash of the plan's shape,
so constants make neither another; the plan text is `EXPLAIN (VERBOSE, COSTS OFF)` with constants
written `?`, as Google's example shows. A query with approved plans is steered: when its usual plan
is not approved, it is planned again under the settings each approved plan was tracked under, then
under a bounded set of `enable_*` combinations, and the cheapest approved plan found runs; when none
can be reached, the usual plan runs. Partitioned tables, grouping sets and standbys are not tracked,
as Google's limitations say. Differences: steering is a search over planner settings, not a stored
plan, so an approved plan the settings cannot reproduce is not used; `plan_id` values are
CloudBurrow's, not Google's.
UNVERIFIED (re-read 2026-12-01, query-plan-management, which shows none of these): `total_execution_time` in seconds (Google's example
`0.003937501` reads as seconds), the functions returning `void`, the wording of their errors, and
`managed_plans_view` showing only the current database's plans.

**parameterized_views** (parameterized secure views) needs the `parameterized_views.enabled` flag,
which restarts the instance. The extensions page names it `parameterized_secure_views` and the
how-to pages `CREATE EXTENSION parameterized_views`; both work, `parameterized_secure_views` making
`parameterized_views` with it. A view is declared with Google's `$@NAME` parameters (`WHERE
customer_id = $@app_end_userid`); PostgreSQL's parser has no hook for that syntax, so the instance
rewrites it, outside quotes, comments and dollar quotes, into a call of
`parameterized_views.view_parameter('NAME')` on every connection it serves (the AlloyDB connectors',
direct and pooled ones, and ExecuteSql/AlloyDB Studio), only when the flag is on.
`CREATE VIEW` gives each parameter the type PostgreSQL infers for it, so a value of the wrong type
fails as Google's does (`invalid input syntax for type integer: "abc"`), and
`parameterized_views.all_parameterized_views` lists each view with its definition in `$@` form.
`execute_parameterized_query(query, param_names, param_values)` returns each row as `json`, and
the form with `cursor_name` opens a forward-only cursor in the current transaction. `PREPARE name
[(types)] AS RESTRICTED query` and `EXECUTE name [(args)] WITH VIEW PARAMETERS (NAME = value, ...)`
work as Google's page shows. Inside the API, as Google documents: the query is read-only; only
`SELECT` (without `FOR UPDATE`/`FOR SHARE` or data-modifying `WITH`), `SHOW`, `CALL`, `DO` and,
with `parameterized_views.enable_explain` (settable only by alloydbsuperuser's members), `EXPLAIN`
run; calls cannot nest; `dblink`, `pg_cron` and `pg_background` functions are refused; and the
flags `parameterized_views.json_results_max_rows`, `json_results_max_size`,
`max_parallel_workers_per_gather`, `statement_timeout`, `temp_file_limit` and `work_mem` limit
each call. Outside the API, a parameterized view fails for its unset parameter. Differences:
connections between pods inside the kind cluster do not pass through the instance's listeners, so
`$@` is not rewritten on them; `pg_views` and `\d+` show the `view_parameter` form; the cursor
API's limits apply while the cursor is opened, not at each `FETCH`.
UNVERIFIED (re-read 2026-12-01, the parameterized secure views pages, which show none of them): the wording of the errors this extension raises.

**external_search_fdw** (PostgreSQL 17 and 18, as Google's page lists it) reads Elasticsearch,
OpenSearch and Solr as Google's `elastic-search`, `opensearch` and `solr-search` pages show: `CREATE
SERVER ... FOREIGN DATA WRAPPER external_search_fdw OPTIONS (server, search_provider, auth_mode
'secret_manager', auth_method, secret_path [, max_deadline_ms, pagination_num_results,
pagination_context_timeout_ms])`, a user mapping, and foreign tables `OPTIONS (remote_table_name [,
unique_key_sort_suffix])` with a `metadata external_search_fdw_schema.OpaqueMetadata` column and
the index's fields. `ORDER BY metadata <@> 'QUERY'` is the search, in Lucene syntax or the backend's
Query DSL as JSON. Each scan goes through the server's gateway, which reads the credentials from
the instance's Secret Manager (Elasticsearch's API key as `ApiKey`; a `username:password`, or Solr's
base64 of it, as Basic) and calls the backend's REST API: `_search` and the Scroll API for
Elasticsearch and OpenSearch, the JSON Request API paged by `cursorMark` for Solr. The scan sends
the needed fields, the filters comparing a field with a constant, the score sort and `LIMIT`, as
Google's pushdown tables list, and `EXPLAIN VERBOSE` shows them (`Remote Query`, `Remote Filters`,
`Remote Limit`). The foreign tables are read-only. The gateway calls only a server on this machine
or a private network: one on the internet, or Google's, is refused. Not built: `ai.hybrid_search`,
which joins these searches with a vector search. Differences: the error texts are CloudBurrow's.
UNVERIFIED (re-read 2026-12-01, the three pages, which show none of them): the wording of the
errors and of `EXPLAIN`'s lines.

**Vector search tooling (round 4, #2317).** Re-read 2026-12-02: `measure-vector-query-recall`,
`filtered-vector-search-overview`, `activate-adaptive-filtering`, `reference/ai/scann-index-reference`,
`use-vector-assist`, `reference/ai/vector-assist` and `alloydb-flags`.

- `vector` is Google's `0.8.5.google-1` (the default; `0.8.0.google-3` can be created too and
  updates to it): pgvector 0.8.5 with `evaluate_query_recall(ann_query, vector_search_configurations
  json, index_methods text[] DEFAULT ARRAY['scann'])`, returning `id`, `query`, `configurations`,
  `recall`, `ann_execution_time`, `ground_truth_execution_time` and `index_type` for each method of
  `scann`, `hnsw`, `ivf` and `ivfflat`. The ground truth is the query run with every vector index
  hidden from the planner; each method's run sees only that method's indexes; the configurations
  (`scann.num_leaves_to_search`, `hnsw.ef_search`, ...) apply to both runs and are undone after.
  When the plan uses no index of the method the recall is 1, with Google's notice.
- `alloydb_scann` plans ScaNN's filtered vector search as Google's overview gives it. A query with a
  `WHERE` filter on a column with a B-tree index and an `ORDER BY` distance `LIMIT k` on a ScaNN
  index has three plans, chosen by cost from the filter's selectivity: pre-filtering (PostgreSQL's
  own: the filter's scan, then a sort), post-filtering (the ScaNN `Index Scan` with a `Filter`), and
  inline filtering, a `Custom Scan (vector scan)` with `Execution Strategy: Bitmap assisted vector
  Scan on <index>`, `Order By` and `Limit` over the filter's `Bitmap Index Scan`, which keeps the
  index scan's rows that are in the filter's bitmap. With `scann.enable_preview_features` on
  (adaptive filtering), the vector scan pre-filters at run time when the bitmap has no more rows
  than the search would read (the table's rows times the leaves searched over the leaves), and
  `EXPLAIN ANALYZE` then shows `Execution Strategy: Pre-filtering on <table>`; `Bitmap Rows`
  counts the filter's rows. `evaluate_query_recall` sees the vector scan's index.
  `scann.enable_pca` (on by default) is accepted and has no effect, as there is no quantization.
- `vector_assist` 1.0 (PostgreSQL 17 and 18; it needs `vector`) with the `vector_assist.enabled`
  flag (on by default, no restart; off refuses its functions with `vector assist is disabled`):
  `define_spec` (a table's vector or text column, the index type `hnsw` or `ivfflat`, the distance,
  quantization, prefilter columns, memory budget, target recall and top k, and
  `tune_vector_index`), `modify_spec`, `get_spec`, `list_specs`, `get_recommendations`,
  `apply_recommendation`, `apply_spec`, `modify_recommendation`, `generate_query` and
  `vector_assist.evaluate_query_recall`, with the `vector_assist.vector_specs` and
  `vector_assist.recommendations` tables. A spec's recommendations are the SQL to run: for a text
  column, a vector column and `ai.initialize_embeddings`; the index (with tuning, the HNSW `m` and
  `ef_construction` or IVFFlat `lists` whose measured recall reaches the target); a B-tree for each
  prefilter column; and the query-time `hnsw.ef_search` or `ivfflat.probes` that reaches the target
  recall, measured on sampled rows against the exact answer. ScaNN is refused, as Google's page
  says vector assist supports HNSW and IVFFlat.

UNVERIFIED (re-read 2026-12-01): each function's return type where Google's pages give only examples, and the wording
of the columnar engine's and bigquery_fdw's errors, which Google does not show.

### The page's other extensions, contrib versions and alloydbsuperuser (#2311)

The extensions image also builds the page's other extensions and its two logical decoding plugins
(`components.AlloyDBMoreExtVersions`). Each comes from its source archive, pinned by hash, at the
page's "Latest supported version" on every database version: `anon` 1.3.2, `hypopg` 1.3.2, `ip4r`
2.4, `orafce` 4.13, `pg_background` 1.4, `pg_bigm` 1.2, `pg_ivm` 1.11, `pg_partman` 5.4.3,
`pg_proctab` 0.0.10, `pg_repack` 1.5.3, `pg_similarity` 1.0, `pg_squeeze` 1.9, `pg_wait_sampling`
1.1, `pgfincore` 1.4, `pgtap` 1.3.4, `pgtt` 4.6.0, `plproxy` 2.12.0, `hll` (postgresql-hll) 2.20,
`prefix` 1.2.0, `rum` 1.3, `temporal_tables` 1.2.2 and `tds_fdw` 2.0.5. The plugins are `wal2json`
and `decoderbufs`, beside PostgreSQL's `pgoutput` and `test_decoding`. Every server allows them
and pglogical's `pglogical_output` as output plugins (`output_plugin_libraries`). They are
plugins, not extensions, so `decoderbufs` is not in `pg_available_extensions`.

Some releases of Google's version do not build on every PostgreSQL version. For those, the image
uses a newer release's library with Google's version's SQL, which that library still serves:

- `hypopg` 1.3.2 was never tagged. It is the last commit before 1.4.0, and its C does not build on
  16 and later, so the library is 1.4.5's and the SQL is 1.3.2's. Its ExecutorEnd hook is patched to
  clear its EXPLAIN flag after the hooks it chains to: query insights has `auto_explain` log every
  plan, and upstream's order made `auto_explain` fail to name a hypothetical index in an EXPLAIN.
- `pg_ivm` 1.11 does not build on 18, so the library is 1.12's with its 1.11 scripts.
- `pg_background`'s v1.5 tag still makes 1.4. `pg_similarity` 1.0 is the last commit before the
  page's date. `pg_proctab` 0.0.10 and `pgfincore` 1.4 are the last commits at those versions.

Four extensions need their flag before `CREATE EXTENSION`: `anon` (`alloydb.enable_anon`),
`pg_bigm` (`alloydb.enable_pg_bigm`), `pg_squeeze` (`alloydb.enable_pg_squeeze`) and
`pg_wait_sampling` (`alloydb.enable_pg_wait_sampling`). With the flag off, `CREATE EXTENSION`
fails with "extension "…" is not enabled on this instance", and its hint names the flag. The flags
page says three of these flags restart the instance; with one of them on, the server preloads its
library. `alloydb.enable_pg_squeeze` does not restart the instance, so `pg_squeeze` is always
preloaded. `pg_squeeze` and the plugins decode WAL, which needs `alloydb.logical_decoding=on`.

**Contrib versions.** The page gives one version for each contrib module. Those versions are
PostgreSQL 15's contrib. On 16 to 18, each module the server's contrib has at a later version is
lowered to the page's: its control file's default, with the update scripts past it removed, so
`ALTER EXTENSION ... UPDATE` cannot go past the page either (`components.AlloyDBContribCaps`):

| Server | Lowered to the page's version |
| --- | --- |
| 16 | `earthdistance` 1.1, `fuzzystrmatch` 1.1, `pageinspect` 1.11, `pg_buffercache` 1.3 |
| 17 | those, and `amcheck` 1.3, `ltree` 1.2, `pg_stat_statements` 1.10 |
| 18 | those, and `btree_gist` 1.7, `citext` 1.6, `isn` 1.2, `lo` 1.1, `pg_freespacemap` 1.2, `postgres_fdw` 1.1, `pgcrypto` 1.3 |

PostgreSQL 14's contrib is older than the page for three modules: `btree_gist` 1.6,
`pageinspect` 1.9 and `pg_stat_statements` 1.9. 14's extensions image builds those three from
PostgreSQL 15.19's contrib (its source archive, pinned by hash) and installs them over 14's, so 14
also makes `btree_gist` 1.7 (with its `bool` operator class), `pageinspect` 1.11 (with the GiST
page functions and `bigint` block numbers) and `pg_stat_statements` 1.10 (with the JIT and
temporary-block columns) (`components.alloyDBContrib14Args`). Each library still serves its older
versions' SQL, so a database made before keeps working and `ALTER EXTENSION ... UPDATE` takes it to
the page's version. `btree_gist` builds unchanged. `pageinspect` and `pg_stat_statements` call a
few functions 15 added, which a header supplies from 15's own definitions. 15's
`pg_stat_statements` asks for its shared memory from a hook 14 does not have, so on 14 it asks at
load, as 14's own does. 14 does not time temporary blocks' reads and writes, so on 14
`temp_blk_read_time` and `temp_blk_write_time` stay 0, as they do on 15 with `track_io_timing`
off. Statistics that `pg_stat_statements` saved before the new library start again, as after any
change of its file format.

Query insights reads `pg_stat_statements`'s IO times from whichever columns its version has: 1.10's
`blk_read_time` and `blk_write_time`, or 1.11's `shared_`, `local_` and `temp_` columns.
UNVERIFIED (re-read 2026-12-01): that AlloyDB's 14 and 16 to 18 servers make the page's contrib
versions, and what AlloyDB 14 reports for `temp_blk_read_time` and `temp_blk_write_time`. The page
gives one version for every database version, and AlloyDB Omni's extensions pages give none.

**alloydbsuperuser.** "Only database users who are members of the alloydbsuperuser role can run
the CREATE EXTENSION command." Every extension the page lists is marked trusted (pgAudit's and
PostGIS's images too), so a member creates even the extensions PostgreSQL reserves to its superuser, and owns them.
A trusted extension also needs `CREATE` on the database, so alloydbsuperuser is granted it on
each database the primary has and on each one created later.
CloudBurrow's `alloydb_extensions` library is preloaded on every server, and it refuses `CREATE
EXTENSION` to any other role: "permission denied to create extension "…"", hinting that only
alloydbsuperuser's members can. It also lets a member `LOAD 'auto_explain'` and `LOAD
'pg_hint_plan'` "for one session", as the page says, where PostgreSQL allows that only to its
superuser. UNVERIFIED (re-read 2026-11-30): the wording of these refusals, which Google does not
show; that Google gives alloydbsuperuser `CREATE` on databases rather than another route; and `pg_available_extension_versions.trusted`, which is `true` here for the page's
extensions. Objects that an extension's script keeps from PUBLIC, such as `pg_buffercache`'s view,
stay that way: a member reads them once granted.
`postgis_tiger_geocoder`'s control file says `superuser = false`, so its script runs as the
member who creates it rather than as the bootstrap superuser that a trusted extension's script
switches to. The script's `postgis_extension_AddToSearchPath` runs `ALTER DATABASE <database> SET
search_path = …, tiger`, which PostgreSQL allows only the database's owner (#2320). While a
member's `CREATE EXTENSION` or `ALTER EXTENSION` of `postgis_tiger_geocoder` runs its script,
`alloydb_extensions` runs that one statement as the bootstrap superuser: only on the current
database, and only setting `search_path` to the value the function computes (the database's own
`search_path`, or the default, with `tiger` appended). Every other `ALTER DATABASE` a member runs
keeps PostgreSQL's owner check, and a user without alloydbsuperuser is refused the extension. The
tiger schema's objects are the member's, so the member loads TIGER data into them and geocodes.
UNVERIFIED (re-read 2026-11-30, docs.cloud.google.com/alloydb/docs/reference/extensions and
postgis.net/docs/manual-3.6/postgis_installation.html): how AlloyDB lets a member run this script. The extensions page lists
`postgis_tiger_geocoder` among PostGIS's extensions and says only alloydbsuperuser's members run
`CREATE EXTENSION`, but it says nothing about database ownership or the script's `ALTER
DATABASE`, and PostGIS's install page does not give the privileges either. AlloyDB may instead
make alloydbsuperuser the owner of its databases; CloudBurrow takes the narrower route.

**Only the page's extensions (round 4).** The page "lists all of the extensions supported by
AlloyDB" (re-read 2026-12-02, "Last updated 2026-12-01"). The extensions image's last layer
(`components.alloyDBPageOnlyRun`) removes the control file and scripts of every extension it does
not list, so `pg_available_extensions` has the page's extensions alone (with
`parameterized_views` and `vector_assist`, which Google's own AlloyDB pages tell you to create,
#2317), and `CREATE EXTENSION` of any other answers PostgreSQL's "extension "…" is not
available". Removed: the contrib modules the page leaves out (`dict_xsyn`, `file_fdw`,
`pg_surgery`, `seg` and `xml2`; `adminpack` and `old_snapshot` on 14 to 16, `pg_walinspect` on 15
and later, `pg_logicalinspect` on 18), the procedural languages `plperl`, `plperlu`,
`plpython3u`, `pltcl` and `pltclu` and their `hstore`, `jsonb`, `ltree` and `bool` transforms
(and 14's `plpython2u` ones), and pglogical's `pglogical_origin`. Their libraries stay: they cannot be created without a control
file. `pgaudit` is listed once `alloydb.enable_pgaudit` is set (its image, #2278), and
`oracle_fdw` only on your acceptance of Oracle's terms (#2316). UNVERIFIED (re-read 2026-12-02):
that AlloyDB's own `pg_available_extensions` leaves out what it does not support, and the
wording of its refusal; Google shows neither.

`shared_preload_libraries` is not a flag here. Both the extensions page ("setting
shared_preload_libraries directly isn't supported because it's a system-managed flag") and the
flags page ("Requests to set system-managed flags are rejected", re-read 2026-12-02) say so, so
`CreateInstance` and `UpdateInstance` answer `INVALID_ARGUMENT`, "database flag
"shared_preload_libraries" is system-managed and can't be modified directly" (wording and code
UNVERIFIED, re-read 2026-12-02 at docs.cloud.google.com/alloydb/docs/reference/database-flags). An extension that needs preloading has its `alloydb.enable_*` flag.
`pg_prewarm` works by hand (`pg_prewarm()`), and its automatic prewarming is off on every server:
"You can't enable or configure automatic prewarming features". pg_prewarm defines
`pg_prewarm.autoprewarm` only when it is preloaded, and a session that merely loads it could start
the prewarming worker with `autoprewarm_start_worker()`, so every server preloads `pg_prewarm` with
`pg_prewarm.autoprewarm=off` (not a flag either): no worker starts with the server, and
`autoprewarm_start_worker()` answers "autoprewarm is disabled". UNVERIFIED (re-read 2026-12-02 at
docs.cloud.google.com/alloydb/docs/reference/extensions): how AlloyDB itself keeps it off.

**auto_explain (round 5).** The page lists `auto_explain` 1.0: "Before you can use the LOAD
command to enable this extension, you must first set the database flag
`alloydb.enable_auto_explain` to the value on", or a member of alloydbsuperuser can `LOAD
'auto_explain'` "for one session" (re-read 2026-12-02). The flags page says the flag "Controls the
availability of the auto_explain extension" and restarts the instance, and lists twelve
`auto_explain.*` flags that do not: `log_analyze`, `log_buffers`, `log_format`, `log_level`,
`log_min_duration`, `log_nested_statements`, `log_settings`, `log_timing`, `log_triggers`,
`log_verbose`, `log_wal` and `sample_rate`, with PostgreSQL's types and bounds (the page gives
none). With `alloydb.enable_auto_explain` on, the server preloads `auto_explain`; the instance's
`auto_explain.*` flags are its settings, and the plans it logs go to `postgres.log` as the server
writes them. With the flag off, they apply in a member's session that loads it.
Query insights' plans used to come from `auto_explain` itself, with its settings fixed on the
server's command line (#2253, #2261), which would have overridden your flags. The extensions image
now builds that instrument as a library of its own, `alloydb_insights_explain`: PostgreSQL's
`contrib/auto_explain/auto_explain.c` of the server's release (14.24, 15.19, 16.15, 17.11, 18.6,
pinned by SHA256), with its settings named `alloydb_insights_explain.*` and its log line "insights
plan:", which the collector reads and never sends to Cloud Logging. It logs nothing while a
`CREATE EXTENSION` or `ALTER EXTENSION` runs its script (#2810): those statements run at
auto_explain's top level, so it logged each one with the whole script as its query text (hundreds of
MB a minute for PostGIS), and they are not client queries: `pg_stat_statements`, whose top-level
statements Query insights groups, counts them as nested. Your own `auto_explain` keeps PostgreSQL's
behaviour and logs them; every `auto_explain.*` flag has PostgreSQL's default ("Standard default"
on the flags page). A server older CloudBurrow
releases started has `auto_explain.log_min_duration` and `sample_rate` in its
`postgresql.auto.conf`; the collector resets them once. An Omni server
([the engine](#the-engine-postgresql-or-alloydb-omni)) keeps Query insights on Omni's own
`auto_explain`. UNVERIFIED (re-read 2026-12-02 at docs.cloud.google.com/alloydb/docs/reference/database-flags):
whether AlloyDB itself preloads `auto_explain` for the flag or loads it in every session, and the
flags' types and bounds, which Google does not give.

Not built: `oracle_fdw` 1.2 unless you accept Oracle Instant Client's terms
([below](#oracle_fdw-on-your-acceptance-of-oracle-instant-clients-terms-2316)); otherwise
`CREATE EXTENSION oracle_fdw` answers that it is not available. AlloyDB's own extensions
are in [AlloyDB's own extensions](#alloydbs-own-extensions-2317). [gaps](gaps.md) has the follow-up
issues.

The licences of the sources compiled into the local image are PostgreSQL, BSD, 0BSD, ISC,
Apache-2.0, MIT and, for `pg_background`, GPL-3.0. As with PostGIS, none of their source or
binaries is in this repository, only their addresses and hashes. `tds_fdw` links alpine's FreeTDS
and `decoderbufs` alpine's protobuf-c.

`UpgradeCluster` is an in-place major version upgrade as Google documents it (re-read 2026-11-29:
<https://docs.cloud.google.com/alloydb/docs/upgrade-db-inplace-major-version>): from any version to
any later one (14 to 15, 16, 17 or 18; 15 to 16, 17 or 18; 16 to 17 or 18; 17 to 18); the same or
an earlier version is `INVALID_ARGUMENT`. A secondary cluster, and a primary with secondary
clusters ("in-place major version upgrades don't support cross-region replicas"), are
`FAILED_PRECONDITION`. A cluster whose databases have large objects (`pg_largeobject_metadata`)
fails the upgrade's pre-upgrade check: the operation ends `FAILED_PRECONDITION`, and the cluster
stays on its version with its instances `READY`. Otherwise the primary's data is dumped and loaded
into a server of the new version, and the read pools are rebuilt from it. UNVERIFIED (re-read 2026-11-29): the
codes and wording of the refusals, which Google does not show.

### oracle_fdw, on your acceptance of Oracle Instant Client's terms (#2316)

Google's extensions page lists `oracle_fdw` 1.2, "a foreign data wrapper (FDW) for accessing Oracle
databases", with no database flag, on every instance, and notes that "Clusters running on N2
machine types use an Oracle 21c client" and the C4A series "a stable Oracle 19c client" (re-read
2026-12-01: <https://docs.cloud.google.com/alloydb/docs/reference/extensions>). `oracle_fdw` links
Oracle Instant Client, whose use is governed by Oracle's licence terms
([Oracle Technology Network License Terms for Instant Client](https://www.oracle.com/downloads/licenses/instant-client-lic.html)).
CloudBurrow never accepts them for you and never downloads Instant Client on its own: without your
acceptance `CREATE EXTENSION oracle_fdw` answers, as before, `extension "oracle_fdw" is not
available`.

Accept them yourself in one of these ways; each is recorded with the cluster as who accepted (the
user running CloudBurrow), when (UTC) and how, and `cloudburrow status` shows it (`status --format
json` as `alloydb_oracle_instant_client_terms`):

- for every new cluster: `cloudburrow up --accept-oracle-instant-client-terms`,
  `CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y` (exactly `Y`), or
  `"alloydb": {"acceptOracleInstantClientTerms": true}` in a configuration file you name with
  `--config` or `CLOUDBURROW_CONFIG` (a discovered `./cloudburrow.json` cannot: `up` refuses it);
- for one cluster: the console's Create cluster checkbox, "I accept Oracle's licence terms for
  Oracle Instant Client", which links Oracle's terms; or the request header
  `X-CloudBurrow-Accept-Oracle-Instant-Client-Terms: Y` on `CreateCluster` or `RestoreCluster`
  (gRPC metadata `x-cloudburrow-accept-oracle-instant-client-terms`), which the checkbox sends. Any
  other value is `INVALID_ARGUMENT` and makes no cluster.

The record is made when the cluster is created and kept: a cluster made before you accepted has no
`oracle_fdw`, and one made under an acceptance keeps it after an `up` without one. A secondary
cluster takes its primary's record. The console's cluster page shows `oracle_fdw` as available or
not, with the acceptance. Unlike the Omni engine, the acceptance asks for nothing Google's API
lacks, so a request without it is never refused.

Only for a cluster with that record, its PostgreSQL servers run an image built over the one they
would run otherwise (`components.AlloyDBOracleFDWBuild`). Its build, on your machine:

- downloads Instant Client's Basic and SDK ZIPs from `download.oracle.com`, each pinned by version
  and the SHA256 Oracle's download page lists: 21.24.0.0.0 on x86-64 servers and 19.33.0.0.0 on
  Arm (Google's N2 and C4A clients; Oracle publishes no 21 for linux/arm64);
- builds `oracle_fdw` 2.9.0 (PostgreSQL licence, its GitHub archive pinned by hash), whose control
  file makes extension version 1.2, Google's; its control file is marked trusted, so
  alloydbsuperuser's members create it, as the page's other extensions;
- runs Instant Client, built for glibc, on the alpine (musl) server through alpine's `gcompat` and
  `libc6-compat`, with `libaio` and `libnsl`, `oracle_fdw` linked against `libgcompat` ahead of
  `libclntsh`, and Instant Client's directory on musl's library path; the build fails (and the
  server keeps its image without `oracle_fdw`, and `up`'s log says why) when `ldd` finds a missing
  library or an Instant Client symbol that does not resolve. The SDK is removed after the build.

Nothing of Instant Client is in this repository, which has only the archives' addresses and hashes.
No CloudBurrow test or CI job accepts the terms or builds this image (`test/repo`'s
`TestNothingAcceptsOracleInstantClientTerms`): the tests check the refusal without an acceptance
(`TestAlloyDBOracleFDWRefusedWithoutAcceptance`, the official client and connector) and that an
acceptance is recorded and reaches the image's build arguments, where a fake stands in for the
download (`TestOracleFDWAcceptancePlumbedToTheBuild`). So the extension itself, `CREATE EXTENSION
oracle_fdw` on an accepted cluster and its queries against an Oracle database, is UNVERIFIED
(re-read 2026-12-01: <https://docs.cloud.google.com/alloydb/docs/reference/extensions>; [gaps](gaps.md)). Google's caution about `BLOB` columns on its 21c client is not reproduced on
purpose.

To use it yourself, only if you accept Oracle's terms:

```sh
bin/cloudburrow up --detach --name ora --services alloydb --accept-oracle-instant-client-terms
```

then, on a new cluster's primary, as Google's codelab does: `CREATE EXTENSION oracle_fdw;`,
`CREATE SERVER ora FOREIGN DATA WRAPPER oracle_fdw OPTIONS (dbserver '//host:1521/service');`,
a `CREATE USER MAPPING`, and `IMPORT FOREIGN SCHEMA`.

### On both engines

- `alloydbsuperuser` is an ordinary role, made at a primary's creation, which a cluster's users
  can be granted; as on Google, it is not PostgreSQL's superuser.
- An instance's machine (vCPUs, memory) is recorded; the server takes what the machine gives it.

## Instances and read pools

A cluster's primary instance is one PostgreSQL server; `REGIONAL` availability is recorded (with
a standby node in `nodes`), and failover swaps the nodes' names and restarts the server. A read
pool runs a server per node, as Google runs a VM per node (#2277): each of its `node_count`
nodes is a streaming replica of the primary, its ID in `nodes`. The instance's address (and the
connectors' route to it) hands each new connection to the next serving node in turn, so a
connection stays on its node, as Google advises new connections to spread load over added nodes.
`UpdateInstance` of `read_pool_config.node_count` starts the added nodes' servers, one at a time,
or removes the last nodes', while the others serve on (the instance stays `READY`, reconciling);
`RestartInstance`'s `node_ids` restarts those nodes alone. A cluster's read pools have at most 20
nodes between them (`instance-read-pool-scale`). Every server has `max_wal_senders` 32 unless its
flags set it, for the nodes streaming from the primary. A read pool takes the primary's
`max_connections`, `max_worker_processes`, `max_wal_senders`, `max_prepared_transactions` and
`max_locks_per_transaction` where those are higher than its own, as a hot standby must.
`STOP`/`ALWAYS` activation stops and starts every node's server.

### Read pool autoscaling (#2278)

Google's REST API has `read_pool_config.auto_scaling_config` in v1, v1beta and v1alpha (the
discovery documents; the published gRPC protos and `cloud.google.com/go/alloydb` do not have it
yet). CloudBurrow serves it on the JSON API, where `google.golang.org/api/alloydb/v1` and gcloud
send it, and keeps it with the instance. It is set on a read pool's create or patch, read back on
every answer that names the instance, and refused on any other instance type. It works as
`instance-read-pool-scale` describes:

- The policies are `cpu_utilization.utilization_target`, `connections_count.target_count`, and
  `schedules`. A schedule has a cron expression, a time zone (UTC by default), a duration and a
  minimum node count.
- The autoscaler takes whichever policy recommends the most nodes. It keeps at least the pool's
  `node_count` and at most `policy.max_node_count`, and a cluster's read pools have 20 nodes at
  most between them.
- After a scale-out, `cool_down_period_sec` (300 by default) passes before the next one.
- It scales in once every policy has recommended fewer nodes for 10 minutes.
- Turning the policy off, or removing the configuration, returns the pool to its `node_count`.
- The nodes it scales to are the instance's `nodes` and servers, added and removed while the
  others serve on, as an update of `node_count` does. `node_count` itself keeps the value that was
  set.
- The connections it reads are published as `instance/postgres/autoscaler_total_connections` on
  `generic_node`.
- The console's Edit of a read pool has the Autoscaling settings, and the Instances list shows
  the nodes the pool runs on.

UNVERIFIED (re-read 2026-11-29: <https://docs.cloud.google.com/alloydb/docs/instance-read-pool-scale>), because Google documents none of these:

- the arithmetic:
  - every 15 seconds, each policy's recommendation is computed;
  - CPU: the nodes times their mean utilization, divided by the target, rounded up;
  - connections: the connections across the pool's nodes, divided by the target, rounded up;
- that a scale-out adds every recommended node at once;
- the bounds' error messages;
- `generic_node`'s label values: `project_id`, `location`, `namespace` as the cluster and
  `node_id` as the instance.

## pgAudit (#2278)

Each PostgreSQL major has the pgAudit release Google lists: 1.6.1 for 14, 1.7 for 15, 16.0 for
16, and 17.0 for 17. Each is built from its source tarball (PostgreSQL licence, checked by its
SHA-256) into an image derived from the instance's PostgreSQL image, on this machine, the first
time an instance sets `alloydb.enable_pgaudit`.

With the flag present (on or off), the server preloads `pgaudit`. Turning it on or off restarts
the instance, as on Google. With it on:

- `CREATE EXTENSION pgaudit` works.
- The `pgaudit.*` flags Google lists (`log`, `log_catalog`, `log_client`, `log_level`,
  `log_parameter`, `log_relation`, `log_statement_once`, `role`) take effect. `pgaudit.log`'s
  classes are checked.
- Each audit record is written to Cloud Logging as Google writes it, when the project's IAM
  policy enables Data Access audit logs for `alloydb.googleapis.com` (or `allServices`):
  - log `projects/P/logs/cloudaudit.googleapis.com%2Fdata_access`;
  - resource `alloydb.googleapis.com/Instance`;
  - an `AuditLog` whose `methodName` is `alloydb.instances.query`;
  - its `request` is a `google.cloud.alloydb.audit.v1.PgAuditEntry` with `auditClass`,
    `auditType`, `chunkCount`, `chunkIndex`, `command`, `database`, `databaseSessionId`,
    `parameter`, `statement`, `statementId`, `substatementId` and `user`.
- The records go to the audit log, not to `postgres.log`.
- Each node publishes `node/database/logging/audit/backlog_bytes_count`, `processed_bytes_count`
  and `processed_entries_count`.

With the flag off, nothing is audited, and the instance keeps its `pgaudit.*` settings.

UNVERIFIED (re-read 2026-11-29: <https://docs.cloud.google.com/alloydb/docs/pgaudit/view-audit-log>), because Google does not show these:

- the log type a record needs: `DATA_READ` for the READ class, `DATA_WRITE` for the others;
- `serviceName` and `resourceName`;
- the chunk size (100 KiB);
- that the backlog is the bytes of the server's log not yet read.

On the Omni engine, Omni's own pgAudit is used.

## AlloyDB AI: google_ml_integration (#2285)

On the PostgreSQL engine every server's image has CloudBurrow's `google_ml_integration` 1.6.5,
built on this machine the first time a server of that version starts. As Google ships it on every
instance, a server never starts without it (#3335): a build that fails (Alpine's packages not
fetched, say) fails the server's start, and the operation, with `UNAVAILABLE` and the build's
output, and the next start builds again; with `CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES` set the image is
never built (`go run ./tools/alloydbimages` builds it ahead, as CI does) and one not in Docker is
`FAILED_PRECONDITION` naming the variable. It is PL/pgSQL over a small
C function that posts with libcurl (curl licence), and the extension is trusted, so the `postgres`
user can `CREATE EXTENSION google_ml_integration`. Its calls go to a model gateway in the
CloudBurrow process, never to Google:

- A Vertex AI model's URL (`*aiplatform.googleapis.com`, the pre-registered models' and
  `google_ml.create_model`'s `google` provider) is sent to the instance's local Agent Platform
  endpoint (`up --local-ai-model` / `--local-ai-embeddings`, or Cloud Run, which starts it for
  deployed endpoints), under the same path, as the project's AlloyDB service agent,
  `service-PROJECT_NUMBER@gcp-sa-alloydb.iam.gserviceaccount.com` (#3413): with `--iam-enforcement
  on` it needs `roles/aiplatform.user`, as
  [Google's setup](https://docs.cloud.google.com/alloydb/docs/ai/configure-vertex-ai) grants it. Only the models that endpoint serves answer
  (EmbeddingGemma for embeddings, the local generation model for `ai.*`), the same answers the
  official aiplatform client gets there (`TestAlloyDBAgentPlatformModels2287`, #2287); a model it
  does not serve is its `NOT_FOUND`, and with no local endpoint the call is refused. Any other Google host, such as the
  Discovery Engine ranking API the semantic rankers use, is refused.
- Another provider's URL (`open_ai`, `anthropic`, `hugging_face`, `custom`) is called only when
  its host is on this machine or a private network (loopback, RFC 1918, link-local); a host on
  the internet is refused before anything is sent. HTTPS is required, as on Google; the
  endpoint's certificate is not checked.
- `secret_manager` authentication reads the version through the local Secret Manager and sends
  it as `Authorization: Bearer` (`x-api-key` for `anthropic`), with `generate_headers_fn`'s
  headers.

The SQL surface (re-read 2026-11-29: <https://docs.cloud.google.com/alloydb/docs/reference/model-endpoint>):

- `google_ml.create_model`, `alter_model`, `drop_model`, `list_model`, `model_info_view` (the
  pre-registered models with the registered ones), `create_sm_secret`, `alter_sm_secret`,
  `drop_sm_secret`, with Google's checks: an https URL, a known provider and type, transform
  functions only on typed models, a pre-registered model or a secret in use is not dropped;
- `google_ml.embedding` / `public.embedding` / `ai.embedding` (real[]), `ai.text_embedding`,
  `ai.image_embedding`, `ai.video_embedding`, the Vertex AI text embedding transforms;
- `google_ml.predict_row` / `public.ml_predict_row` (json);
- `ai.if`, `ai.rank` (an LLM's score, or a reranking model's rows), `ai.generate`, in scalar and
  array forms, `ai.analyze_sentiment`, and the Preview `ai.summarize` and `ai.agg_summarize`
  behind `google_ml_integration.enable_preview_ai_functions`; each also as `google_ml.*`;
- the flags: `enable_model_support` (off refuses model calls, as on Google, except
  `embedding()`), `enable_ai_query_engine` (off refuses `ai.*`), `enable_preview_ai_functions`,
  and the others Google lists, checked and stored.

Each node publishes `node/mlintegration/model_call_count`, `model_error_count` (`ERROR_QUOTA`,
`ERROR_TIMEOUT`, `ERROR_4XX`, `ERROR_5XX`, `ERROR_OTHERS`), `prediction_function_call_count`,
`prediction_function_latencies` and `registered_models`, from the gateway's counts.

A call the gateway refuses (no local endpoint, a host on the internet) reaches no provider, so it
is counted by `prediction_function_call_count` and not by `model_call_count` or
`model_error_count`.

UNVERIFIED (re-read 2026-11-29: the model-endpoint reference and register-model-endpoint), because Google does not show them: `model_info_view`'s columns beyond the model's
registration, and the `function_name` label's values (`text_embedding`, `mm_text_embedding`,
`mm_image_embedding`, `mm_video_embedding`, `predict_row`, `llm_if`, `llm_rank`, `llm_generate`,
`llm_sentiment`, `llm_summarize`, `llm_agg_summarize`, `sem_rank`).

### Auto embeddings, cursor forms, extract and classify, optimized functions (#2286)

`google_ml_integration` is preloaded (`shared_preload_libraries`, after Query insights' and
pgAudit's), as Google's is, for the optimized `ai.if` and its training worker. PostgreSQL 18
clusters (`POSTGRES_18`, which Google lists for new clusters, re-read 2026-11-29:
<https://docs.cloud.google.com/alloydb/docs/db-version-policies>) are created, with pgAudit 18.0;
since #2291 it is the default.

- Auto embeddings (re-read 2026-11-29: <https://docs.cloud.google.com/alloydb/docs/ai/generate-manage-auto-embeddings-for-tables>):
  `ai.initialize_embeddings` (behind `enable_faster_embedding_generation`) fills an embedding
  column in batches, committing each, `incremental_refresh_mode` `manual` (an insert or an update
  of the content marks the row stale; `ai.refresh_embeddings` embeds the stale rows) or
  `transactional` (a trigger embeds each insert and update in its transaction; refresh is
  refused); `ai.embedding_progress_view`, `ai.drop_embedding_config`,
  `ai.embedding_prepare_partition` and partitioned tables; each also as `google_ml.*`. The batch
  request is Google's `instances` format (and the model's batch transforms for a custom model).
- The cursor forms of `ai.if`, `ai.rank`, `ai.generate`, `ai.analyze_sentiment`, `ai.summarize`,
  `ai.extract` and `ai.classify`: a cursor of `(input, output)` rows, `batch_size` 10 by default.
- `ai.extract` and `ai.classify` (Preview, PostgreSQL 18 only, behind
  `enable_preview_ai_functions`): scalar, array and cursor forms; an older version is refused with
  Google's "supported on PostgreSQL version 18 and later".
- Optimized `ai.if(prompt, embedding, llm_model_id)` (re-read 2026-11-29: <https://docs.cloud.google.com/alloydb/docs/ai/accelerate-queries-optimized-functions>),
  behind `enable_cost_optimized_ai_functions` and `enable_ai_function_acceleration`: a query's
  `ai.if` whose arguments are one table's columns is rewritten at parse time to carry the table,
  the content expression and the embedding column. Its first query registers a proxy model and a
  background worker, "Cost Optimized AI Function Worker" (`google_ml.proxy_training_jobs`),
  trains it: the LLM answers a sample of the table (`proxy_models_sampling_percentage`,
  `proxy_models_max_sampling_count`) and the model gateway fits a logistic regression to the
  rows' embeddings and answers. Once `READY` (`ai.optimized_functions_view`) the proxy model
  answers each row with no model call; until then, or when the table has row-level security,
  the LLM does, with Google's warning, or Google's error when
  `proxy_models_enable_llm_fallback` is off. `proxy_models_enable_online_training` trains in the
  query, at most `proxy_models_training_wait_timeout` seconds; `proxy_models_enable_accuracy_check`
  has the LLM answer a sample once a statement and sends the statement to it when the F1 score is
  below `proxy_models_f1_score_threshold`. `ai.retrain_optimized_model`, `retrain_optimized_models`,
  `delete_optimized_model` and `delete_all_optimized_models`.
- Periodic retraining of the proxy models (#2289), as Google's page documents it: on an instance
  of 32 or more vCPUs (`machine_config.cpu_count`), every `proxy_models_retraining_interval_minutes`
  (1440 by default; 0 never) a background job retrains `proxy_models_retraining_batch_size` models
  (1 by default), the least recently trained first, across the instance's databases; below 32 vCPUs,
  and on read pools, nothing is retrained in the background. Each model is `RETRAINING_IN_PROGRESS`
  in `ai.optimized_functions_view` (and a "Cost Optimized AI Function Worker" in
  `google_ml.proxy_training_jobs`) while it trains, as the user whose query trained it, then `READY`
  with `times_trained` one more. Retrained on the table's current rows, a model whose rows changed
  since it was trained answers as the LLM now does (`TestAlloyDBAIProxyRetraining2289`). A failed
  retraining leaves `RETRAINING_FAILED` with the old weights, and the interval's 0 and default are
  read as documented; no compat test exercises those.
- `ai.forecast` (behind `enable_forecasting`, #2288) checks its arguments (one of `source_table`
  and `source_query`, `horizon` 1 to 128, `conf_level` between 0 and 1, a `ts_forecasting` model, a
  date or timestamp `timestamp_col`) and forecasts with TimesFM deployed as Google's page deploys it:
  from Model Garden to a Vertex AI endpoint. `ModelGardenService.Deploy` of
  `google/timesfm-2.5-200m-pytorch` (Google's public Apache-2.0 checkpoint) serves it on the local
  Agent Platform endpoint with Google's `timesfm` package ([prediction.md](prediction.md#timesfm-2288-2292));
  register the endpoint's `https://REGION-aiplatform.googleapis.com/v1/projects/P/locations/REGION/endpoints/ID:predict`
  URL as a `ts_forecasting` model and `ai.forecast` (or `google_ml.forecast`) answers one row a step:
  `forecast_timestamp` (the last timestamp plus the series' median interval, each step),
  `forecast_value` (the point forecast), `confidence_level`, and `prediction_interval_lower_bound` and
  `_upper_bound`, the `(1 - conf_level) / 2` and `(1 + conf_level) / 2` quantiles of TimesFM's
  deciles (interpolated between them, and past p10 and p90 extended by the normal distribution's
  quantiles).

The nodes also publish `node/mlintegration/incremental_bulk_embedding_call_count`
(`ai.initialize_embeddings`), `refresh_bulk_embedding_call_count` (`ai.refresh_embeddings`;
`total` when it starts), `optimized_models` (a gauge per `function_type`),
`proxy_model_rows_evaluated_count`, `proxy_model_estimated_token_savings_count` and
`queries_redirected_to_llm_count`.

UNVERIFIED (re-read 2026-11-29: the pages above and the model-endpoint reference), because Google
does not show them: the manual mode's tracking column's name (`<embedding column>_ai_stale`);
which call each bulk metric counts; the proxy model's kind (a logistic regression) and its model
ID's form (`com_if_<table oid>_<hash>`); the retrain and delete functions' return type (void);
the token savings estimate (four characters a token of the prompt the LLM would have read); and
`ai.forecast`'s output columns (BigQuery's `AI.FORECAST`'s), its request (Model Garden's TimesFM
container's `{"input", "horizon"}` instance), its interval from the deciles and its timestamps' step.

### On the AlloyDB Omni engine (#2290)

An Omni server runs Google's own `google_ml_integration`, which does not call the model gateway:
with `omni_enable_ml_agent_process` on, its ML agent signs in with the service account key that
`omni_google_cloud_private_key_file_path` names and calls Vertex AI (Google's steps, re-read
2026-12-02: <https://docs.cloud.google.com/alloydb/omni/containers/current/docs/install-with-alloydb-ai>).
CloudBurrow gives each Omni server what those steps give it, pointed at a relay in the CloudBurrow
process instead of Google:

- a service account key of its own, `<server>@<project>.iam.gserviceaccount.com`, a 2048-bit RSA
  key in the IAM API's key file format, which only the relay accepts: kept in the instance's
  `alloydb-ml-keys/<server>.json` (0600; `env` names the directory as
  `CLOUDBURROW_ALLOYDB_OMNI_KEYS_DIR`), and written into the server's container at
  `/etc/cloudburrow-ml/private-key.json`, owned by `postgres` with mode 600, by an init container of
  Omni's image, before the server starts. Every server has one, whichever its engine, so a node's
  calls are told apart; only an Omni server is given it, and it goes when the server does;
- `-c omni_enable_ml_agent_process=on -c omni_google_cloud_private_key_file_path=...`;
- `/etc/hosts` entries sending `oauth2.googleapis.com`, `discoveryengine.googleapis.com`,
  `aiplatform.googleapis.com` and every region's `REGION-aiplatform.googleapis.com` to the relay's
  Service, `cloudburrow-host-alloydb-googleapis`, at port 443 (a Service of its own: the
  `cloudburrow-host` Service's 443 is Managed Kafka Connect's relay), and the key file's other
  hosts, `accounts.google.com` and `www.googleapis.com`, to the same address, where the relay
  refuses them at the TLS handshake, so no Google name an Omni server is given resolves to Google;
- the AlloyDB CA (`CLOUDBURROW_ALLOYDB_CA_FILE`), which signs the relay's certificates, as
  `/etc/cloudburrow-ml/ca.pem`, named by `SSL_CERT_FILE`, `CURL_CA_BUNDLE` and
  `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH`.

An Omni server never starts without the relay (#2681). Its start waits, for at most two minutes,
for the relay's Service to be published in the cluster, reading it again every second, so a relay
published meanwhile, or published again at a new address, is what the server is given; a relay
that failed to start with `up` is started again by the next Omni server's start. When the relay
cannot serve, or its Service is not published in time, the start fails with an error naming the
relay and `cloudburrow-host-alloydb-googleapis`, and nothing is applied to the cluster: Omni is
never run with Google's endpoints to fall back to. A server on PostgreSQL does not wait for it.
`TestAlloyDBOmniStartWaitsForTheRelay2681`, `TestAlloyDBOmniStartFailsWithoutTheRelay2681`,
`TestAlloyDBOmniRelayComingBackIsPickedUp2681` and `TestAlloyDBOmniConfigHasNoGoogleHost2681`
check this with a stand-in kubectl in place of the cluster, as no test runs Omni.

The relay (`CLOUDBURROW_ALLOYDB_OMNI_RELAY_ENDPOINT` on this machine; TLS only, the name sent as SNI,
any other name refused at the handshake):

- answers the key's JWT-bearer grant at `oauth2.googleapis.com/token` (audience the key's
  `token_uri`, at most an hour, signed by the key) with an hour's access token, and Google's errors
  (`invalid_grant`, `unsupported_grant_type`, `invalid_scope`) otherwise; it takes the key's
  self-signed JWT in place of a token, as Google's APIs do;
- serves a Vertex AI call that carries one from the instance's local Agent Platform endpoint, called as
  the project's AlloyDB service agent and never with the relay's own token (#3413), as the
  gateway serves the PostgreSQL engine's Vertex AI URLs: REST and gRPC (`PredictionService`) alike,
  the same answer the official client gets there, a model the endpoint does not serve its
  `NOT_FOUND`, generation under `v1beta1` for REST; with no local endpoint, `UNAVAILABLE` and
  nothing sent;
- refuses a call without a token, or with one it did not issue, as Google's front end does
  (`UNAUTHENTICATED`, 401), and a request with an `Origin` (403);
- answers the Discovery Engine ranking API (the semantic rankers) `UNIMPLEMENTED` (501): it is not
  served locally, and CloudBurrow never calls Google;
- counts each call it sends as the server's `node/mlintegration/model_call_count` (`provider`
  `google`, `model_qualified_name` the model's ID or `endpoints/ID`, `model_type` a pre-registered
  model's, else the call's: generation `llm`, `:rank` `reranking`, an embedding model's
  `text_embedding` or `multimodal_embedding`, else `generic`), and its failure as
  `model_error_count`, a gRPC status by its HTTP code (`RESOURCE_EXHAUSTED` is `ERROR_QUOTA`).

`TestAlloyDBOmniModelRelay2290` (the alloydbai shard) checks the relay with the official Go clients
standing in for Omni's agent, as no test runs Omni: a primary's key file, read by
`golang.org/x/oauth2/google`, gets a token from the relay; the official Vertex AI client embeds
(the local endpoint's vector, unchanged) and generates through it over gRPC, a self-signed JWT
embeds over REST, a call without a token is `UNAUTHENTICATED`; Cloud Monitoring's client reads the
calls and the `NOT_FOUND` as the node's series; and the server's pod reaches the relay's Service at
443. `TestOmniRelayServesTheOfficialClients2290` checks the same against a stand-in endpoint, and
the error counts.

UNVERIFIED (re-read 2026-12-02; Google's Omni pages above, re-read 2026-12-02, do not say, and no test runs
Omni, whose terms only the end user accepts): that Omni's ML agent reads the key from that path with
the settings on the command line, trusts the CA through those variables, dials these names at port
443 and sends these requests (REST or gRPC, `v1` or `v1beta1`) to them; and the `model_type` and
`model_qualified_name` values it would label a call with.

Not counted on Omni (docs/gaps.md, #2290): what Google's extension reports only inside the server
(`prediction_function_call_count`, `prediction_function_latencies`, `registered_models`, and #2286's
auto embeddings and optimized functions series), and calls of other providers' models (`custom`,
`open_ai`, `anthropic`, `hugging_face`), which Omni's extension sends to their URLs itself.

## Managed connection pooling

`connection_pool_config.enabled` on a primary or read pool instance runs a pooler beside its
server: PgBouncer (`edoburu/pgbouncer`, ISC licence), as Cloud SQL's managed pooling does here
(#2141). Clients reach it on port 6432 at the instance's address (its private IP's, when it has
public IP: see [Public IP](#public-ip-2462-2548)); the connectors and the Auth Proxy are pooled
too, in a pool of their own. Google's pooling flags (`pool_mode`,
`max_pool_size`, `min_pool_size`, `max_client_connections`, `client_connection_idle_timeout`,
`server_connection_idle_timeout`, `query_wait_timeout`, `max_prepared_statements`,
`ignore_startup_parameters`, `server_lifetime`, `stats_users`) are checked against Google's
ranges and become PgBouncer's settings; `pooler_count` is the poolers running on the instance, one
a serving node (a primary's active node, each node of a read pool; #2386).
Changing the configuration restarts the instance. A secondary instance is not pooled.

Its metrics (#2261), as Google's "Monitor managed connection pooling" lists them (docs re-read
2026-12-02: <https://docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling>), on the
`alloydb.googleapis.com/Database` resource, each GAUGE labelled with its `pooler`, and seen in
Metrics explorer: `database/conn_pool/client_connections` (`status` `ACTIVE`, `WAITING`: PgBouncer's
`SHOW POOLS` `cl_active` and `cl_waiting`, summed over the database's pools),
`server_connections` (`ACTIVE`, `IDLE`: `sv_active`, and `sv_idle` plus `sv_used`), `num_pools`
(the database's rows in `SHOW POOLS`, a pool a user) and `client_connections_avg_wait_time`
(`SHOW STATS` `avg_wait_time`, microseconds, over PgBouncer's last 60-second stats period). Each
node runs two poolers, the direct clients' and the connectors' and Auth Proxy's, with Google's
pooler IDs (#2386): node `i`'s are `i+1` and `authproxy_pooler{i+1}`, each the `pooler` label of
its series; a database appears once a client has used it through that pooler.
UNVERIFIED (re-read 2026-12-02: <https://docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling>), because Google does not show them: the Auth Proxy pooler's
`pooler` label (its statistics database's ID here) and the case of the `status` values (Google's
descriptions list them in capitals).

### The statistics console (#2386)

As Google's "Monitor managed connection pooling" describes it (re-read 2026-12-02:
<https://docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling>), each pooler
keeps its figures in a database of its own: `alloydb_mcp_stats_{pooler_id}` on port 6432, the IDs
running from `1` to `pooler_count`, and `alloydb_mcp_stats_authproxy_pooler1` for the Auth Proxy
pooler, reached only through the Auth Proxy or the connectors. No user may read them until the
`stats_users` flag lists it (gcloud's `--connection-pooling-stats-users`; the console's Edit
instance has Connection pooling stats users); a listed user signs in with its own password and runs
PgBouncer's `SHOW` commands, `SHOW STATS`, `SHOW POOLS`, `SHOW CLIENTS` and the rest of PgBouncer's
list, over the simple query protocol, as with psql:

```sh
psql "host=127.0.0.2 port=6432 user=statsreader dbname=alloydb_mcp_stats_1 sslmode=require" -c 'SHOW POOLS;'
```

Each pooler here is PgBouncer, whose console is its database `pgbouncer`, and `stats_users` is its
`stats_users`. A sign-in to a statistics database reaches that pooler's console whichever node the
connection landed on (node `i`'s for ID `i+1`), and the console's rows name the database as the
client did. A user `stats_users` does not list is refused with PgBouncer's `not allowed` (SQLSTATE
08P01) once its password is checked (a wrong password is PgBouncer's `SASL authentication failed`,
08P01, against a SCRAM secret), and a command a stats user may not run (`RELOAD`, `PAUSE`,
`KILL_CLIENT` and PgBouncer's other admin commands) with `admin access needed`. Another pooler's or
the other side's statistics database is not a console: the sign-in goes on to the server, which
answers `database "…" does not exist` (3D000).

Round 2 (#2386, docs re-read 2026-12-03):

- **Client addresses.** `SHOW CLIENTS` (and `SHOW SOCKETS`) give each client the address and port
  it connected from, as Google's does: on 6432 the client's own, through the Auth Proxy and the
  connectors the address the connector's TLS connection came from. Every client of a pooler comes
  through CloudBurrow's listeners and the CLI's port-forward, and PgBouncer has no PROXY protocol,
  so each pooled sign-in is matched to PgBouncer's client: when the pooler has signed it in, the
  newest `SHOW CLIENTS` row of its user and database that is no other client's (PgBouncer's unique
  client `id`) is recorded with its address, before its first `ReadyForQuery` is passed on.
  Sign-ins of one user to one database through one pooler are matched one at a time.
- **A database named `pgbouncer`.** PgBouncer keeps the name `pgbouncer` for its console, so the
  poolers know the server's database `pgbouncer` as `cloudburrow_pgbouncer_database`; the listeners
  send a sign-in to `pgbouncer` there, and the console's rows and the `database/conn_pool/*`
  metrics name it `pgbouncer`. A server database named `cloudburrow_pgbouncer_database` is the one
  a pooler cannot reach.
- **REPLICATION roles.** Google's Limitations: "Connections from users with the PostgreSQL
  REPLICATION role aren't supported." The poolers find no password for a role with the
  `REPLICATION` attribute, so PgBouncer refuses it with its `no such user` (08P01); it signs in on
  5432 as before. A superuser is exempt: CloudBurrow's `postgres` is a PostgreSQL superuser, which
  has the attribute, where Google's `postgres` is not one.
- **Port 6432 everywhere.** An instance with no address of its own (macOS without `lo0` aliases, or
  a Private Service Connect cluster's) has its 5432 and 6432 at ports of its own (see
  [Connecting](#connecting)), so the console is reached on every host.

Verified by `TestAlloyDBPoolerStatsConsole2386` (the official Go client and connector, pgx, and psql
from the official `postgres` image) and `TestAlloyDBPoolerStatsUsersThroughThePage2386` (browser).
UNVERIFIED (re-read 2026-12-03: <https://docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling>): Google documents no error of the console, so `not allowed`,
`SASL authentication failed`, `admin access needed` and a REPLICATION role's `no such user` are
PgBouncer's; the page says how many poolers run only as "The ID is `1`, up to the number of poolers
running on the instance" and names no sizing, so CloudBurrow runs one a serving node; the address
the Auth Proxy pooler's console shows for a client of the Auth Proxy (Google's proxy may show its
own).

## Connecting

The connectors' server-side proxy listens on `<bind address>:5433`, the port every AlloyDB
connector and the Auth Proxy dial. With `--port-base` it moves with the instance's other ports, to
the base + 85, and `--alloydb-connector host:port` puts it anywhere (#2386,
[configuration.md](configuration.md)): two instances on one machine then do not collide. At any
port but 5433, `env` exports `CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT`, and the application redirects
the connectors' dial to it (the Go connector's `WithDialFunc`), as Cloud SQL's connectors do with
`--cloudsql-connector`; on Linux `--alloydb-connector 127.0.0.2:5433` needs no redirect. Verified
by `TestEnvReportsTheAlloyDBConnector`, `TestAlloyDBConnectorAddress`, and the compat suite run
against an instance whose listener `--alloydb-connector` moved.

`GetConnectionInfo` gives every instance this host's address (or none, with its PSC DNS name, in a
Private Service Connect cluster), and `GenerateClientCertificate` signs the connector's key with
one certificate authority per instance, kept in `alloydb-ca.json` in a persistent instance. The
proxy on port 5433 speaks the connectors' protocol: TLS 1.3 with the client certificate, then, when
the certificate was asked for with `use_metadata_exchange`, the length-prefixed
`MetadataExchangeRequest` and its response. `AUTO_IAM` (IAM database authentication) checks the
OAuth 2.0 token against those this instance minted, and needs an IAM user of the cluster for its
principal.

Every sign-in is checked by password, as on Google (#2208): a built-in user's wrong password is
refused with PostgreSQL's own `FATAL 28P01 password authentication failed for user "…"`, through
the connectors, the Auth Proxy, `ExecuteSql` and a direct connection alike, as Cloud SQL's servers
here are ([cloudsql.md](cloudsql.md#4-authentication-every-sign-in-is-checked-by-password-2208)).
An IAM user signs in by its token: with `AUTO_IAM` the proxy checks the token from the metadata
exchange, and without it the token sent as the password, and then signs the role in with a
password of the role's that only CloudBurrow knows, so the role is refused without a token.
CloudBurrow's own connections sign in as `alloydbadmin`, a superuser with a generated password kept
owner-only in the instance directory, which `ListUsers` leaves out. Verified by
`TestAlloyDBPasswordAuthentication`.

**AlloyDB Studio** (#2208): a cluster's **AlloyDB Studio** tab signs in to its primary as Google's
does, with a database and a built-in user's password or IAM database authentication (the
console's principal, once it is an IAM user of the cluster), and serves Cloud SQL Studio's
Explorer, editor, saved queries and exportable results through `ExecuteSql`
([cloudsql.md](cloudsql.md#4-authentication-every-sign-in-is-checked-by-password-2208)).
Verified by `TestAlloyDBStudioThroughThePage` (browser).

On Google each instance has an IP address of its own, where it serves PostgreSQL on 5432 (and its
pooler on 6432), and the connectors reach it on 5433; they send no TLS server name for an address,
so the address dialled is what tells the instances apart. Here each instance of a
private-services-access cluster takes a loopback address of its own, from 127.0.0.2 onwards, and
the server listens there on 5433, 5432 and 6432; deleting the instance frees it. On Linux every
address of 127.0.0.0/8 is the host's. On macOS only 127.0.0.1 is, until an administrator aliases
more onto `lo0` (`sudo ifconfig lo0 alias 127.0.0.2 up`, one per address); set
`CLOUDBURROW_ALLOYDB_INSTANCE_ADDRESSES` (comma-separated) to choose the addresses instances take,
in order. An instance that finds no free address shares the connectors' address, 127.0.0.1, where
a connection reaches the one instance of the client certificate's cluster with no address of its
own, else the cluster's primary; a read pool is then reached by its PSC DNS name (`WithPSC()`),
under `alloydb-psc.localhost`, which resolves to this host: give the cluster
`psc_config.psc_enabled`.

Such an instance, and every instance of a Private Service Connect cluster, has its 5432 and its
6432 at two ports of its own on the connectors' address instead (#2386): they serve what an address
of its own serves on 5432 and 6432 (TLS, `ssl_mode`, `require_connectors`, the pooler and its
statistics consoles). The cluster's **Connectivity** shows the primary's as **Port 5432 (direct)**
and **Port 6432 (connection pooling)**, and the Instances list has both columns (Column display
options) for every instance. Set `CLOUDBURROW_ALLOYDB_INSTANCE_PORTS=low-high` (for example
`27700-27739`) to have them taken in order from that range; without it the system picks free
ports. An instance keeps its ports across restarts while they are free, and deleting it frees them.
Verified by `TestHostPorts`, and on macOS by `TestAlloyDBPoolerStatsConsole2386`,
`TestAlloyDBConnectionPoolingAndAddresses`, `TestAlloyDBPoolMetrics2261` and
`TestAlloyDBPasswordAuthentication`, which reach 5432 and 6432 there.

**Where the connectors' listener binds** (#2376). The connectors dial port 5433, a constant in
each, at the address `GetConnectionInfo` reports. By default the listener binds
`<bind address>:5433`, and when another instance holds that, a free port of the same address.
`--alloydb-connector host:port` (`CLOUDBURROW_ALLOYDB_CONNECTOR`, `alloydbConnector` in the
configuration file) names its address outright, as `--cloudsql-connector` does Cloud SQL's, and
`GetConnectionInfo` then reports its host: a second instance on Linux takes
`--alloydb-connector 127.0.0.2:5433`, which the connectors reach with no redirect. An instance
with a port range (`--port-base` or `--port-range`, see
[configuration.md](configuration.md#confining-an-instance-to-a-port-range)) and no
`--alloydb-connector` takes a port of its range instead of 5433, the same one again after a
restart while it is free, and records it (`alloydb-connector.json`). Whenever the port is not 5433
`env` exports the address as `CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT`, and an application beside the
instance redirects the connectors' dial to it: `alloydbconn.WithDialFunc` in Go, as Cloud SQL's
([cloudsql.md](cloudsql.md#running-two-instances-with-the-connectors)). An instance's own address
(above) listens on the same port as the shared listener.

A direct connection on 5432 or 6432 negotiates TLS as PostgreSQL does (an `SSLRequest`, or
PostgreSQL 17's direct TLS) with a certificate the cluster's CA signs for the address. A plaintext
one is refused unless `ssl_config.ssl_mode` is `ALLOW_UNENCRYPTED_AND_ENCRYPTED`, and every one is
refused when `client_connection_config.require_connectors` is set. Any instance answers
`ExecuteSql`, and the console shows each server's local PostgreSQL address.

Google's connectors work unchanged, each pointed at this instance's admin API;
`TestAlloyDBConnectorsSendRealSQL` runs each, pinned, in a container with no route out, writing
and reading rows, and counts every attempt to leave:

- The Go connector (`cloud.google.com/go/alloydbconn`): `WithAdminAPIEndpoint("http://" +
  CLOUDBURROW_ALLOYDB_ENDPOINT)`, a token source, `WithOptOutOfBuiltInTelemetry()`, and
  `WithHTTPClient(&http.Client{Transport: &oauth2.Transport{Source: ts, Base: &http.Transport{}}})`
  with the same token source: the connector calls the Admin API with the client it is given as it
  is, without its own token source, so a plain client is a 401 (#3413). The opt-out alone still leaves `NewDialer` opening a Cloud
  Monitoring gRPC client, which connects to `monitoring.googleapis.com`; an HTTP client makes that
  client fail to start, so nothing leaves the machine.
- The Python connector (`google-cloud-alloydb-connector`, 1.15.0):
  `Connector(credentials=..., alloydb_api_endpoint=CLOUDBURROW_ALLOYDB_TLS_ENDPOINT)` with
  `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH` naming `CLOUDBURROW_ALLOYDB_CA_FILE`. Its credentials need an
  expiry (it logs it).
- The Java connector (`com.google.cloud:alloydb-jdbc-connector`, 1.4.1): a `ConnectorConfig` with
  `withAdminServiceEndpoint(CLOUDBURROW_ALLOYDB_TLS_ENDPOINT)` and credentials, registered by name
  (`alloydbNamedConnector`), and a JVM trust store holding the CA.
- The AlloyDB Auth Proxy (v1.18.0): `--alloydbadmin-api-endpoint http://` +
  `CLOUDBURROW_ALLOYDB_ENDPOINT`, `--token` and `--disable-built-in-telemetry`. The v1.18.0
  release binary still tries `monitoring.googleapis.com` once with that flag: it is built with
  alloydbconn v1.20.0, whose `NewDialer` creates the Cloud Monitoring client above whatever its
  options. alloydbconn v1.21.0 creates it only when built-in telemetry is on, and the proxy's main
  branch requires v1.21.0, but no proxy release does yet. So the test builds the proxy from a
  pinned commit of its main branch (b6febc47bb98, 2026-12-12, checked against the Go checksum
  database), and fails on any attempt at Google's telemetry (main run 49135698956 had the release
  binary's). v1.18.0's source with only alloydbconn raised does not start: v1.21.0 needs
  `WithDNSAllowedTargets` once its DNS resolver is on, which main passes only with
  `--allowed-dns-targets`. v1.18.0's `--disable-metrics` and `--disable-traces` apply only with
  `--telemetry-project` (which is not passed, so the proxy's own Cloud Monitoring and Cloud Trace
  exporters stay off; re-read 2026-11-24 in the v1.18.0 `cmd/root.go`). With the release binary,
  run it where nothing leaves the machine, as the tests do, in a container on an `--internal`
  Docker network.

Built-in telemetry of the other clients, at the pinned releases (checked 2026-12-13 against each
release's source and changelog; `TestAuthProxiesAndConnectorsOptOutOfTelemetry` in `test/repo`
fails when a run lacks the opt-out, or a bump reaches the release that turns telemetry on):
the Python connector exports it by default from 1.16.0 (`enable_builtin_telemetry=False` turns it
off; 1.15.0 has neither), the Java connector from 1.5.0 (the `alloydbEnableBuiltinTelemetry`
property, which the probe already sets to `false`, and `withEnableBuiltinTelemetry(false)`; 1.4.1
keeps it off), and the Cloud SQL Auth Proxy from v2.27.0 (`--enable-builtin-metrics=false`;
v2.19.0, the pin, has no built-in metrics). The Cloud SQL Python connector 1.24.1, the Java
socket factories 1.31.1 and the Node.js connector 1.13.1 have none.

### Public IP (#2462, #2548)

As <https://docs.cloud.google.com/alloydb/docs/connect-public-ip> has it (re-read 2026-12-05),
`network_config.enable_public_ip` gives an instance a public IP address (this machine's address for
it), and `network_config.authorized_external_networks` restricts the direct connections to it:

- `CreateInstance` and `UpdateInstance` refuse, `INVALID_ARGUMENT`, authorized external networks
  without public IP, an entry not in CIDR format (or an IPv6 range: the public IP is IPv4), and a
  private network (RFC 1918). Disabling public IP while the list is left fails the same way:
  clear it in the same update mask (`network_config.enable_public_ip` and
  `network_config.authorized_external_networks`, the latter an empty list), as the console and
  gcloud's `--assign-inbound-public-ip=NO_PUBLIC_IP` do. Update masks take each
  `network_config.<field>` on its own.
- A direct PostgreSQL connection on 5432 at the public IP is accepted only from an address of an
  authorized external network; with none, only the connectors and the Auth Proxy connect
  (UNVERIFIED, re-read 2026-12-05, as Cloud SQL's public IP). The connectors' port 5433 and the
  private IP's listeners are not checked. A refused connection is closed at once.
- "Managed connection pooling isn't supported for public IP connections"
  (<https://docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling>, re-read
  2026-12-07, #2574): the pooler's 6432 at the public IP resets every connection, from an
  authorized network too, before anything is read. Google documents no message or error for it
  (UNVERIFIED, re-read 2026-12-07): the reset is how a port nothing serves answers. The pooler, and its
  statistics console, are reached at the private IP's 6432: the cluster's **Connectivity** and
  the Instances list's **Port 6432 (connection pooling)** give where this machine serves it, and
  the hidden column **Port 6432 (public IP, not pooled)** the public IP's. The connectors keep
  their pool. Verified by `TestAlloyDBPoolingNotOverPublicIP2574` (the official Go client and
  connector, and pgx) and `TestPoolingNotOverPublicIP2574`.
- `network_config.enable_outbound_public_ip`, on primary and secondary instances only, gives two
  `outbound_public_ip_addresses` (from 192.0.2.0/24, a documentation range), and is the
  instance's way out (#2573): Google's "so your database can initiate connections to external
  sources", such as `dblink` or `postgres_fdw` to an external database
  (<https://docs.cloud.google.com/alloydb/docs/connection-overview>, re-read 2026-12-07).
  Without it, a server's own connections reach only its network: the cluster's other servers and
  pods, the kind network's containers (Database Migration Service's sources, the VMs), and
  Google's services as this machine serves them (its published ports: the model gateway, the
  search and BigQuery relays). Anything else, the internet and this machine's other ports, is
  dropped by the server's NetworkPolicy, so the connection's connect hangs until it times out
  (dblink and postgres_fdw ignore `connect_timeout` from PostgreSQL 17 on, so they wait out TCP's
  SYN retries, about two minutes, unless a `statement_timeout` ends them first). With it, the
  policy is removed and the server's connections go out as any pod's. Turning it on or off is an
  update operation that changes the running servers without a restart; a read pool never has
  it. A destination sees this machine's address (the kind node's on Linux, the host's loopback
  through Docker Desktop), not one of the two reported addresses, which nothing here can send
  from (UNVERIFIED, re-read 2026-12-07: <https://docs.cloud.google.com/alloydb/docs/connect-public-ip>; so is
  how Google's refusal shows, which is not documented).
  Verified by `TestAlloyDBOutboundPublicIP2573` (the official Go client and connector, pgx, and
  `dblink` to a PostgreSQL server the test starts on this machine) and
  `TestOutboundPublicIPEgress2573`, `TestAlloyDBOutboundPolicy2573`.
- The console has Enable Public IP and Authorized external networks with **Use my IP** (this
  browser's IPv4 address as a /32), Edit's **Outbound Public IP Connectivity**, the Connectivity
  rows, and each instance row's **View connectivity configuration**.

Clients on this machine connect from 127.0.0.1, so a direct connection to an instance's public IP
needs `127.0.0.1/32` (or 127.0.0.0/8) among its authorized external networks; loopback is accepted
as an authorized network here for that reason.

## Export and import

`ExportCluster` writes one Cloud Storage object of this instance (`--services storage` with
`alloydb`) from a database: SQL, a `pg_dump` with `tables`, `schema_only`,
`clean_target_objects` and `if_exist_target_objects`; or CSV, the rows of `select_query`, with
the delimiter, quote and escape characters as hex codes (`2C`, or `0x2C`). `ImportCluster` reads
one: SQL through `psql` (a `\connect` in the file moves to another database; the database is
optional) or CSV into `table` and its `columns`, as `user` when one is given, answering
`bytes_downloaded`. An object whose name ends in `.gz` is compressed or decompressed. Both run on
the cluster's primary instance.

## Cross-region replication

`CreateSecondaryCluster` makes a secondary of a primary cluster (at most five, in any region; the
primary's backup policies are copied, and it takes no initial user), and
`CreateSecondaryInstance` its one secondary instance: a streaming replica of the primary's
server, which refuses writes, with the primary's users. A secondary cluster takes read pools. The
primary cluster is not deleted while it has secondaries, nor the secondary instance on its own.
`PromoteCluster` makes a secondary a standalone primary cluster, its server promoted.
`SwitchoverCluster` swaps the roles: the secondary's server is promoted, the old primary's is
rebuilt as its replica, its read pools follow, and the other secondaries replicate the new
primary.


## Backups and recovery

An on-demand or automated backup is a dump of the primary, kept with the cluster's users in the
instance's state directory; restoring it makes a new cluster whose primary, once created, holds
the data and the users, the `postgres` user with the password it had when the backup was taken
(a point-in-time restore: the source cluster's), so it signs in as before (#2208). Continuous backup keeps the primary's write-ahead log from a base taken at
the primary's creation, so a point-in-time restore recovers to any moment from then on within the
recovery window. Automated backups follow `automated_backup_policy.weekly_schedule` (each minute,
`up` takes the ones due) and its time- or quantity-based retention.

## Backup and DR (#1524)

A Backup and DR plan of `resourceType` `alloydb.googleapis.com/Cluster` protects a cluster: its
own automated and continuous backups are turned off while the plan applies, `backupdrInfo` reports
the protection windows, and `clusters.restore` with `backupdrBackupSource` or `backupdrPitrSource`
makes a new cluster from a vault's backup or at a point in time inside a window. Those fields are
served over JSON (they are in AlloyDB's REST discovery document, not in the published
`alloydbpb`). See [backupdr.md](backupdr.md#alloydb-clusters-and-filestore-instances-1524).

## Monitoring and insights (#2251)

With Cloud Monitoring served, every 60 seconds CloudBurrow reads each running instance's server
and records Google's alloydb.googleapis.com metrics on the `alloydb.googleapis.com/Cluster`,
`Instance` and `Database` monitored resources, so Metrics Explorer, alert policies,
`ListTimeSeries` and the console read the same series:

- the pod's CPU time and working set from the kubelet: `instance/cpu/average_utilization`,
  `maximum_utilization`, `vcpus_allocated` and `memory/min_available_memory` (the machine's
  8 GB a vCPU less the working set);
- `pg_stat_activity` and `pg_stat_database`: connections by state and application, the
  connection limit, transactions, commits and rollbacks, blocks, tuples, temporary files,
  deadlocks and new connections, per instance and per database;
- the transaction ID utilization and the oldest transaction's age, by type;
- a read pool's replay lag, as `replication/maximum_lag` on its primary, labelled
  `replica_instance_id`;
- `pg_stat_statements` (preloaded on every server): `insights/aggregate` execution, IO and lock
  time, rows and shared blocks, and the statements executed, by operation type, as DELTAs;
- the cluster's storage (its databases' size and the primary's WAL, #2253) and its last backups'
  times.

Query insights lists the top 100 normalized queries by total time from `pg_stat_statements` on the
chosen instance, with Google's Database and User filters. Its Edit sets `query_insights_config`
(query lengths 256 to 4500, a sampling rate up to 20), which the API checks as Google's does.
[gaps.md](gaps.md) lists what has no local reading.

## The servers' own telemetry (#2253)

Each PostgreSQL server CloudBurrow runs for an instance (not an Omni one) starts with
`logging_collector` writing csvlog files it rotates every minute, `log_min_duration_statement=0`,
`compute_query_id=on`, and `auto_explain` (JSON, with ANALYZE and BUFFERS) preloaded beside
`pg_stat_statements`: on the extensions image its copy `alloydb_insights_explain`, so your own
`auto_explain` and its flags stay yours ([auto_explain](#the-pages-other-extensions-contrib-versions-and-alloydbsuperuser-2311), #2311 round 5). Every second CloudBurrow, as the cluster's management role, with its own
session's logging off:

- samples `pg_stat_activity`: each client backend's wait event while it is active, as
  `instance/postgresql/wait_count` (the waits begun) and `wait_time` (microseconds waited), and
  the time sessions wait on a lock, by user, database, client address, lock type, query and tag,
  as the `insights` `lock_time` metrics (sampled, so a wait shorter than a second may be missed);
- reads the log files' new lines with `pg_read_binary_file` (every 5 seconds): each statement's
  duration becomes the `insights/aggregate`, `perquery` and `pertag` `latencies` distributions
  (wall-clock µs, 64 exponential buckets, growth 1.4) and `pertag/execution_time`; a statement's
  sqlcommenter comment (`action`, `application`, `controller`, `db_driver`, `framework`,
  `route`) is its tags, when the instance's Store application tags is on; the client address is
  the line's connection, when Store client IP addresses is on; every other line the server logs
  under the instance's flags, and a duration line only where the instance's own
  `log_min_duration_statement` would log it, is written to Cloud Logging as `projects/P/logs/alloydb.googleapis.com%2Fpostgres.log` on the
  `alloydb.googleapis.com/Instance` resource, which System insights' Log errors counts (severity
  ERROR and above, the last day) and opens in Logs Explorer. A line over Cloud Logging's 256 KiB
  entry limit ([quotas](https://docs.cloud.google.com/logging/quotas)) is truncated to fit, with
  nothing added, as "Any LogEntry exceeding the size limit is dropped for jsonPayload logs and
  truncated for textPayload logs" ([About GKE logs](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/about-logs),
  read 2026-12-07); UNVERIFIED (re-read 2026-12-07) whether Google marks a truncated line. A record over 4 MiB is read as
  its first 4 MiB. The log is read in order, as the server wrote it, however far behind: a burst
  (such as `auto_explain.log_min_duration` 0 during `CREATE EXTENSION postgis_tiger_geocoder`)
  delays the lines after it but never drops the ones before it (#2810; it used to read on from a
  file's last 32 MiB once 256 MiB behind). A pass reads up to 256 MiB of a file in the time it
  has, and a collector behind reads at every second's tick until it has caught up. The disk the
  csvlog files take is kept to about 1 GiB, by punching out the bytes already read, oldest file
  first, checked every second (#2659); only if the bytes not yet read are over it alone are some
  passed over, and then `postgres.log` gets a WARNING line saying how many bytes of which file
  were not read (its text is CloudBurrow's), never a silent gap. The collector reads the files in
  PostgreSQL's binary result format, hands each line to Cloud Logging as it is read, and writes
  them in batches; a pass that is behind logs its read rate in CloudBurrow's own log, split into
  reads, parsing and shipping. The files' bytes are read where the server writes them (#2810):
  from the kind node, through the server container's root, gzipped on the node and read with
  `docker exec`, 128 MB at a time, with the next chunks read while the last is parsed; a read that
  fails is made over SQL (`pg_read_binary_file`, about 9 MB/s through the server's tunnel), and
  the collector reads over SQL for a minute after it. Measured on Docker Desktop for Mac, the
  collector sustains about 150 MB/s: your own `auto_explain` logging every statement of an
  extension script (8.7 GB of csvlog in a minute) is read with no gap. A burst of about 220 MB/s
  still reaches the bound, and its gap line appears (#2810, open).
  UNVERIFIED (re-read 2026-12-07): Google documents no retention or disk bound for a managed instance's own
  log files, nor how its log shipping behaves under such a burst; AlloyDB Omni rotates at 200 MB
  and keeps archives 7 days ([log rotation](https://docs.cloud.google.com/alloydb/omni/kubernetes/current/docs/configure-log-rotation));
- has auto_explain (`alloydb_insights_explain` on the extensions image) log every top-level
  execution's plan (`sample_rate` 1 and `log_min_duration` 0, with `ALTER SYSTEM` and a reload,
  #2261): each execution's rows (the top
  node's, or for an INSERT, UPDATE, DELETE or MERGE without RETURNING the rows it wrote: ON
  CONFLICT's and MERGE's tuples, else its subplan's rows), its shared blocks hit and read and its
  IO read and write time (with the instance's `track_io_timing` flag on, as PostgreSQL counts it),
  by user, database, client address, query and tag, with its duration line's execution time.
  These are the `insights/aggregate`, `perquery` and `pertag` `execution_time`, `io_time`,
  `row_count` and `shared_blk_access_count` DELTAs, each with its `client_addr`; while a server's
  log is not read, the aggregate and per-query ones come from `pg_stat_statements` instead, with
  no `client_addr`, and a series never mixes the two. A query's series starts once its normalized
  text is read from `pg_stat_statements` (within seconds), its executions until then included.
  Sessions on the server's own socket are CloudBurrow's set-up, left out as AlloyDB leaves out its
  own;
- keeps the first plans of each minute, at most the instance's Maximum sampling rate, as the
  Query plan samples (none with Query plan sampling off).

An instance on a C4A machine with local SSD (`c4a-highmem-N-lssd`, N from 4, which the API now
accepts) has `instance/postgres/ultrafastcache_hitrate` (and its node's): of the blocks its server
read that were not in its buffer cache (`pg_stat_database.blks_read`), the share its storage did
not serve, from its container's cgroup `io.stat` read bytes; the page cache on the server's disk
is the cache between them. 0 with no such read, as Google's "a zero value indicates either no
workload being run or the traffic being served from the buffer cache or the storage layer".
Each cluster's storage quota is published on the `alloydb.googleapis.com/Location` resource:
`quota/storage_usage_per_cluster/usage` (its `cluster/storage/usage`), `limit` (Google's default,
16 TiB) and `exceeded` (0), labelled `cluster` and `limit_name`.

Each node's metrics are also published as Google's `node/*` and `node/database/*` series on the
`alloydb.googleapis.com/InstanceNode` and `NodeDatabase` resources, `node_id` being the node's ID
in the instance's `nodes` (a primary's `writable_node`). A read pool of several nodes has each
node's from its own server (#2277), and its instance-wide series are theirs together: counters
summed, CPU utilization's mean and maximum, the least available memory, the most lag, and
`postgres/instances` counting the nodes up and down one by one. System insights draws Node CPU
usage and Node database availability once per node, named by its ID.

Replication (#2261): every server runs with its own name as `cluster_name`, which a standby's WAL
receiver streams as, and a node being built takes its base backup under that name too, so its
primary's `pg_stat_replication` names each standby's server. The primary (or a secondary cluster's
instance, for its own read pools) publishes `instance/postgres/replication/replicas`, its read
pools' nodes by WAL sender state (`startup`, `catchup`, `streaming`, `backup`, `stopping`) and
`replica_instance_id`, which a read pool's System insights view draws as Google's "Nodes and
replication status", a chart a state; and, for each secondary cluster's instance streaming from
it, `replication/maximum_secondary_lag` (its `replay_lag`) and `network_lag` (its `flush_lag`),
labelled with the secondary's project, location, cluster and instance, its `application_name`
(the secondary's server name) and `client_addr`. Every instance has `instance/postgresql/version`,
a STRING gauge of its cluster's `database_version`, and `instance/postgres/average_connections`,
its connections over its serving nodes; each node has `node/postgres/written_tuples_count`.
Transparent query forwarding's `node/postgres/workload/distributed/tqf_query_count` is
[its own section's](#transparent-query-forwarding-2354), and managed connection pooling's
`database/conn_pool/*` [its](#managed-connection-pooling).

## Advanced query insights (#2353)

An instance's `observability_config` is advanced query insights, as Google documents them (docs
re-read 2026-12-01: <https://docs.cloud.google.com/alloydb/docs/using-advanced-query-insights>,
<https://docs.cloud.google.com/alloydb/docs/monitor-active-queries>):

- **Fields and defaults.** A config given is stamped with Google's defaults for what it leaves
  unset: `enabled` false, `preserve_comments` (Store query comments) false, `track_wait_events`
  (Wait event analysis) true, `track_wait_event_types` (output only) true,
  `max_query_string_length` (Query lengths) 10240, `record_application_tags` false,
  `query_plans_per_minute` (Query plan sampling) 20 (the docs' default; the proto comment says
  200), `track_active_queries` (Active query analysis) false. An instance that never set one has
  none (UNVERIFIED, docs re-read 2026-12-01). A query length outside 1024 to 100000 bytes, or plans outside 0 to 200, is
  INVALID_ARGUMENT; turning them on for a secondary cluster's instance is FAILED_PRECONDITION
  (Google: "you can't enable advanced query insights on secondary clusters"; codes and messages
  UNVERIFIED, docs re-read 2026-12-01). An update mask may name the whole config or a field of it
  (`observability_config.preserve_comments`).
- **Restart.** Turning them on or off, or a new query length while on, restarts a PostgreSQL 17
  or earlier instance (`MAINTENANCE`, then `READY`), as Google's does; PostgreSQL 18 and later do
  not restart. Each server runs with `track_activity_query_size` at the query length while on
  (PostgreSQL's 1024 while off), so `pg_stat_activity` keeps that much of each query. A
  PostgreSQL 18 instance, which does not restart, takes a new length at its next restart:
  PostgreSQL itself only reads it at start; until then the texts shown are cut to the length.
- **What they change.** While on, they replace standard Query insights' query length, plan
  sampling and application tags (`query_insights_config`'s are kept, and used again once off),
  and, when it is set, v1beta's `track_client_address` decides whether each execution's client
  address is recorded ("Enable to track client IP addresses and analyze that data"); unset, Store
  client IP addresses stays `query_insights_config.record_client_address`'s. The console's Store
  client IP addresses sets both. v1beta's `track_client_address` and
  `assistive_experiences_enabled` are kept (v1 has neither: they travel as v1's unknown fields
  and are saved beside the instance), each settable by its own update mask path
  (`observability_config.track_client_address`); `assistive_experiences_enabled` ("enables
  assistive experiences to collect enhanced telemetry for monitoring and troubleshooting", Gemini
  Cloud Assist's) has no effect: Google's hosted model is never called.
  Query texts lose their comments unless Store query comments is on; constants are shown as
  `$n`. Wait event analysis off leaves wait events out of the load. The standard Query insights
  metrics are still published; Google documents no Cloud Monitoring metric of advanced query
  insights' own, and none is published.
- **Dashboard.** The telemetry collector's one-second `pg_stat_activity` samples (#2253) are
  kept by database, user, query, wait event type and wait event (CPU when a backend waits on
  nothing), each sample one second of load: per minute for the last day and per hour for the last
  30 days. The dashboard's Time range is 1 hour (the default), 6 hours, 1 day, 7 days or 30 days
  (Google's page names "1 or 6 hours, or a custom time"; the other entries and the chart's steps,
  1, 5 and 15 minutes over the minutes, 1 and 6 hours over the hours, are CloudBurrow's,
  UNVERIFIED, re-read 2026-12-02 at docs.cloud.google.com/alloydb/docs/using-advanced-query-insights), or a Custom range: its
  Start and End (the viewer's time zone), held within the 30 days kept and now, the step by its
  span and the hours read when it reaches back past a day. The choice is kept in the address
  (`sfilter.qi-<instance>-range`, `custom:START/END` in UTC for a custom one) for every tab. Query insights' view of the
  instance becomes Google's Database load chart by Query, Wait event type, Wait event, Database
  or User (the top ten, or the top nine and Others when there are more, beside CPU capacity) and
  its Top dimensions by database load table with Google's columns for each (Queries: Avg Exec
  Time (ms), Total execution time (ms), Rows Returned, Times Called, %load by chart dimension;
  Wait event types and Wait events: Avg and Total time spent in wait (ms) and their count;
  Database and User: Avg and Total time spent in the database or user (ms)). Turning advanced
  query insights on resets the dashboard, as Google's does.
- **Active queries** (`track_active_queries`). Read from `pg_stat_activity` on each of the
  instance's nodes when the page is drawn: the scorecards Connections by connection state,
  Connections by wait event type (CPU for an active connection waiting on nothing) and
  Transaction durations (buckets `< 1 s` to `> 10 min`, UNVERIFIED, docs re-read 2026-12-01: Google names none);
  the Longest running transactions table, the top 50 `active` and `idle in transaction`
  transactions longest first, in Google's columns (Query duration 0 when idle in transaction);
  each transaction's blocked processes (`pg_blocking_pids`) under it, up to three levels deep,
  marked waiting and blocking; Database and User filters, and Node ID for a read pool; Auto-refresh
  every 60 seconds; and a row's Terminate connection, confirmed, which runs
  `pg_terminate_backend` on that node and, as Google's, says nothing when it fails. CloudBurrow's
  own connections (its admin user and its insights sampler) are not listed and cannot be
  terminated.
- **Tools.** gcloud's `alloydb instances update --[no-]observability-config-enabled` and its
  `--observability-config-*` flags, and `gcloud beta`'s `--observability-config-track-client-address`
  and `--observability-config-assistive-experiences-enabled`; Terraform's `observability_config` block, which only
  `hashicorp/google-beta` has, which `cloudburrow terraform` points at v1beta, google-beta's own base
  path (v1's JSON refuses v1beta's fields), as it points google at v1
  (`TestTerraformAlloyDBObservability2353`).

Query insights' Edit also has Google's Enable index advisor ("Surface index creation
recommendations on a cluster's query insights page"), with Enable recommendations and the refresh
frequency (#2317 round 3): the API has no field of its own for it, so the Edit sets its database
flags, `google_db_advisor.enabled`, `google_db_advisor.enable_auto_advisor` and
`google_db_advisor.auto_advisor_schedule`, which `UpdateInstance`'s `database_flags`, gcloud's
`--database-flags` and Terraform's `database_flags` set as well (see AlloyDB's own extensions
above).

## Transparent query forwarding (#2354)

A PostgreSQL 17 or 18 cluster's primary forwards eligible read-only queries to its read pools, as
Google documents transparent query forwarding (Preview; docs read 2026-12-01:
<https://docs.cloud.google.com/alloydb/docs/transparent-query-forwarding>). CloudBurrow's
`alloydb_tqf` library, built into the 17 and 18 extensions images and preloaded on their servers,
does the forwarding inside PostgreSQL:

- **Setting.** `alloydb.enable_query_forwarding`, a boolean, off by default, no restart: `SET
  alloydb.enable_query_forwarding = TRUE;` for a session, `ALTER DATABASE app SET
  alloydb.enable_query_forwarding = ON;` for a database's new connections. A value that is not a
  boolean is PostgreSQL's `parameter "alloydb.enable_query_forwarding" requires a Boolean value`
  (22023). It is no database flag (Google's flags reference does not list it). On 14 to 16 there is
  no library: the name is a placeholder, as any `alloydb.*` name is, and nothing is forwarded.
- **Where to.** Only the primary forwards, only to the serving nodes of its own cluster's read
  pools (never a secondary cluster, never the standby); the telemetry collector keeps the list
  every few seconds, so a read pool created, scaled, stopped or deleted counts within seconds. A
  query goes to the node with the fewest active client connections among those with fewer than
  their vCPUs ("underutilized"); with none, the primary runs it.
- **Eligible.** A read-only `SELECT` with no row-level lock; no temporary, unlogged or catalog
  tables; no volatile, user-defined or SQL-language function or procedure, no `nextval()` and no
  SQL value function (`CURRENT_DATE`, `LOCALTIME`, `USER`, `CURRENT_SCHEMA`...); every result
  column's type has binary send and receive functions; the forwarding overhead small beside the
  query's cost, so index lookups stay on the primary. Inside a transaction block ("limited
  support") only a `READ COMMITTED` transaction that has written nothing yet forwards. Only the
  simple query protocol's queries are forwarded (a prepared or extended-protocol statement runs on
  the primary), and only a built-in user's ("IAM-based authentication isn't supported"): each IAM
  user's role carries `cloudburrow.iam_authenticated = on` as its own setting (`ALTER ROLE ...
  SET`, when the user is created, when a primary's roles are set up, and by the collector for a
  role made before), so its sessions are never forwarded however they sign in, through the
  connectors, the managed connection pooler (PgBouncer signs in to the server as the client's
  role) or AlloyDB Studio. The setting is superuser-only: the role cannot `SET` it off (42501).
  It shows in `pg_db_role_setting`, which Google's servers would not have.
- **EXPLAIN.** An eligible query's plan, with the setting on, ends with `Query Forwarding:
  Eligible. (overhead=1250.02)`; an ineligible one's has no such line. The overhead is 1250 plus
  two `cpu_tuple_cost` a row returned, and a query is eligible when it is at most a tenth of the
  plan's total cost (UNVERIFIED, docs re-read 2026-12-01: Google publishes neither; its example's 1250.02 for one row is
  what the formula gives). On PostgreSQL 18 the JSON, YAML and XML formats carry it as `Query
  Forwarding`; PostgreSQL 17 has no hook for those formats, so only the text format shows it.
- **Read-your-writes.** Before running a query on a node the primary flushes its WAL and waits up
  to 500 ms for the node to have replayed it, so a session sees its own writes; a node behind
  longer, gone or failing is a fallback to the primary. The node runs the statement in the
  client's role and settings and returns its rows in binary.
- **Metric.** `node/postgres/workload/distributed/tqf_query_count` (DELTA INT64, `status`
  `completed`, `fallback` or `disqualified`) on the primary's node: each top-level `SELECT` run
  with the setting on is one of them. Google's page names an internal CUMULATIVE metric
  (`internal/database/postgresql/workload/distributed/tqf_query_count`); the public metrics list's
  DELTA one is served.
- **Console.** Google's console has no control of its own: AlloyDB Studio and `ExecuteSql` run
  the statements in one session over the simple protocol, so `SET` and `EXPLAIN` show the line
  and the query is forwarded; Metrics explorer has TQF query count under the Instance node
  resource (`TestAlloyDBQueryForwardingThroughThePage2354`).

`TestAlloyDBQueryForwarding2354` (alloydbmetrics shard) checks all of it through the official
AlloyDB and Cloud Monitoring clients and the Go connector, on PostgreSQL 17, an IAM user's
sessions through the connector and through the managed connection pooler included.

## Customer-managed encryption keys (#2313)

A cluster's `encryption_config.kms_key_name` is a key of this instance's Cloud KMS (`--services
kms`), as Google's CMEK pages describe (docs re-read 2026-11-30:
<https://docs.cloud.google.com/alloydb/docs/cmek>, <https://docs.cloud.google.com/alloydb/docs/use-cmek>):

- **At create** the key must be in the cluster's region (INVALID_ARGUMENT otherwise), exist, have
  an enabled primary version (FAILED_PRECONDITION), and be usable by the project's AlloyDB service
  agent, `service-PROJECT_NUMBER@gcp-sa-alloydb.iam.gserviceaccount.com`, which needs
  `roles/cloudkms.cryptoKeyEncrypterDecrypter` on it (PERMISSION_DENIED under
  `--iam-enforcement on`). Without Cloud KMS a key is FAILED_PRECONDITION. A secondary cluster
  takes a key of its own region; the primary's is not copied.
- **The data is encrypted.** The cluster gets a random 256-bit data key, which Cloud KMS wraps
  with the key's primary version; only the wrapped key is stored (`alloydb.json`). Each instance's
  server runs on a dm-crypt volume (aes-xts-plain64, the key derived from the data key with
  HKDF-SHA256) on the cluster's node, as a Compute Engine disk with a key does: the node's kernel
  opens it while the server runs and the image under `/var/lib/cloudburrow-alloydb` is ciphertext
  alone (the WAL archive and continuous backup's bases included). `encryption_info` names the
  version that wrapped it: AlloyDB does not re-encrypt a cluster when the key rotates.
- **Storage grows on its own**, as AlloyDB's does: a volume starts at 10 GiB (sparse: only the
  blocks written take disk) and, once less than 20% of it (or 256 MiB) is free, doubles while the
  server runs (the image extended, the dm-crypt mapping reloaded, ext4 resized mounted), up to
  Google's default storage quota of 16 TiB a cluster (docs re-read 2026-11-30:
  <https://docs.cloud.google.com/alloydb/quotas>). `--alloydb-volume-initial-mib` starts it
  smaller, for tests.
- **Loop devices are released.** An open volume holds a dm-crypt mapping on one of the Docker
  VM's loop devices, which are the VM kernel's and outlive the node. Deleting an instance or a
  cluster removes its volumes' mappings, and with them their loop devices, even while one is still
  busy (unmounted lazily, the mapping removed once nothing has it open). `cloudburrow stop` and
  `cloudburrow delete` release every open volume of the instance before the node goes (a next
  `up` opens them again), and `up` releases the ones an interrupted run left behind, and deletes
  the images no server keeps. Only mappings named for the instance whose loop device is on that
  volume's own image are touched (#2519).
- **Backups.** An on-demand backup with `encryption_config` is sealed with a data key of its own,
  wrapped by that key's primary version at the time of the backup; one without it has Google's
  default encryption, as Google's backup docs say. An automated backup takes
  `automated_backup_policy.encryption_config`, else the cluster's key; continuous backup takes
  `continuous_backup_config.encryption_config`, else the cluster's. A sealed dump is cut into
  64 KiB chunks, each AES-256-GCM under a key of its own (derived from the data key, a random
  salt and the file's name), so none of it reaches disk in the clear.
  `encryption_info` on a backup and on `continuous_backup_info` names the version.
- **The key disabled or destroyed.** Every five minutes, as Google checks ("about every five
  minutes"; `--alloydb-key-check-interval` shortens it, for tests), the cluster's version is
  checked. While it cannot
  be used, the cluster's servers are stopped and their volumes closed, then the cluster and its
  instances are `STOPPED`, and work on them (backups, updates, new instances) is
  FAILED_PRECONDITION. Enabled again, the instances start (`BOOTSTRAPPING`, then `READY`) with
  their data. A destroyed version never comes back: the data stays unreadable. A backup or
  point-in-time restore is refused (FAILED_PRECONDITION naming the version) while the version that
  sealed it is disabled. A restored cluster has Google's default encryption unless the request
  gives a key, as Google documents.
- **Backup and DR.** "AlloyDB cluster backups use the Backup and DR backup vault key to encrypt
  the backup, rather than the source cluster key" (docs re-read 2026-11-30:
  <https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/alloydb/alloydb-backup>):
  a backup into a vault with `encryptionConfig.kmsKeyName` is sealed, dump and users, with a key
  derived from the vault's data key, which the vault's key unwraps. While that key cannot be used
  the backup fails and its restore (and a point-in-time restore from the vault's data source,
  whose recovered data is sealed the same way) is FAILED_PRECONDITION. A vault without a key
  holds Google-managed backups, as it does for a cluster without one.
- **Console.** Create cluster, Create backup, Restore (a backup, or a point in time) have
  Google's choice, Google-managed encryption key or Customer-managed encryption key (CMEK), with
  "Select a customer-managed key"; a cluster's Overview has Encryption, Encryption key and the
  key versions in use; Clusters and Backups have the Encryption column.

UNVERIFIED (docs re-read 2026-11-30: <https://docs.cloud.google.com/alloydb/docs/cmek>): Google
documents the downtime but not the states or error texts a cluster reports while its key is
disabled; `STOPPED` and FAILED_PRECONDITION are CloudBurrow's.

## Not served

[gaps.md](gaps.md) lists what is open;
[compatibility.md](compatibility.md) has the per-method evidence.
