# The Spanner emulator CloudBurrow patches

CloudBurrow's Spanner runs **Google's Cloud Spanner emulator**. Since #2029 it is **the same
release built from its source with patches**:
`.github/workflows/spanner-emulator-publish.yml` builds it once per version and architecture
into this repository's release `spanner-emulator-<version>`, which each release downloads and
checks against the SHA-256 sums `prebuilt.json` here pins (#2332), every CLI embeds both builds (`internal/spannerimage`), and `up` builds the
image from the one for the cluster's nodes on a distroless base, pinned by digest, and loads it into kind. A CLI built without them (`go build`, or `make build`, which
does not run the hours-long C++ build) runs Google's prebuilt image, pinned by digest
(`internal/components.SpannerImage`, dependencies.json `spannerEmulator`), and `up` warns that
it returns a GQL `RETURN ... ORDER BY` out of order and refuses the graph features below. This
directory holds everything the build reads besides the two upstream sources. No upstream source
is committed here: only the pins and the patches.

## Where each piece comes from

| Source | Version | Commit or archive | Licence | Changed |
|---|---|---|---|---|
| [GoogleCloudPlatform/cloud-spanner-emulator](https://github.com/GoogleCloudPlatform/cloud-spanner-emulator) | v1.5.58 (the release Google's pinned image is) | `a081a7e71aba5f4d05fc8c6b21ef1a269dcbac28` | Apache-2.0 | five patches |
| [google/googlesql](https://github.com/google/googlesql), as the emulator builds it | 2026.7.2 | release archive, sha256 `f734fae677d672c61a278d562473bf8ae2d017f47d4dd2b37fa261e513685278` (the emulator's MODULE.bazel pins its integrity) | Apache-2.0 | one patch, applied after the emulator's own `build/bazel/googlesql.patch` |

Every other dependency is the emulator's own choice in its MODULE.bazel, fetched by Bazel as it
pins them. The build's `licenses.txt.gz` carries the licences of the code `emulator_main` and
`gateway_main` link; the image has it where upstream's has it, and each release archive has it as
`LICENSES-spanner-emulator.txt`. Upstream's Dockerfile collects every `LICENSE` and `COPYING` file
of every Bazel external repository, so its bundle also holds the GPL texts of tools that only run
during the build (GNU m4, Make, Bison, pkg-config and its GLib, the JDKs of Bazel's Java toolchain,
LZ4's command-line program, tests and examples). Since #2719, [licences/bundle.sh](licences/bundle.sh)
writes it instead: the licence and notice files (`LICENSE`, `COPYING`, `NOTICE`, `COPYRIGHT`,
with or without a text suffix) in the directories, and their ancestors, of the source files of
`bazel cquery --notool_deps 'deps(//binaries:emulator_main + //binaries:gateway_main)'`, the
emulator's own tree included, plus the Go SDK's root `LICENSE` and those of the packages it
vendors (the Go standard library reaches `gateway_main` through the Go toolchain, which
`--notool_deps` leaves out). Two linked archives lose their upstream licence to their
`strip_prefix` (zstd 1.5.6's `lib/`, differential-privacy 4.0.0's `cc/`): `licences/<name>/LICENSE`
holds the file from the very archive the build fetches (its SHA-256 is the one MODULE.bazel or
GoogleSQL pins), and the emulator's own `LICENSE`, which its `.dockerignore` keeps out of the build
context, is copied from the clone. A linked repository with no licence file and no copy there fails
the build. Before writing an archive, the build script runs `go run ./tools/spannerlicences -check`
on the bundle, which fails on any GPL, LGPL, AGPL or SSPL text but three named sections of combined
licence files, each kept only while it states its special exception: PostgreSQL's Bison-generated
parsers (Bison's exception) and ICU4C's `aclocal.m4` and `config.guess` (the Autoconf exception;
build-only). Upstream's image copies the build image's GCC 13 libstdc++ over
distroless Debian 12's older one; CloudBurrow's uses distroless `cc-debian13`, whose libstdc++
(GCC 14) has every symbol the build needs, so no library of the compiler's is embedded or
shipped. (Linking libstdc++ statically, `BAZEL_LINKLIBS=-l%:libstdc++.a`, broke the link of
ICU's build tools through rules_foreign_cc: measured.)

## The patches

Each patch begins with a header naming the upstream files it changes and why. They apply in
[sources.json](sources.json)'s order.

| Patch | Upstream files | What and why |
|---|---|---|
| `patches/googlesql/0001-gql-order-and-graph-element-arguments.patch` | `googlesql/reference_impl/algebrizer_graph.cc`, `googlesql/analyzer/function_signature_matcher.cc` | A GQL `RETURN ... ORDER BY` came back with its first two rows swapped. The emulator evaluates with `scramble_undefined_orderings`, and GoogleSQL never marks a graph query's result ordered. The algebrizer now reads the order from the query's final scan. Plain SQL's ORDER BY was never affected (measured). The patch also lets GQL's functions take graph elements, so `COUNT(t)` of a group variable works, as Spanner documents. |
| `patches/googlesql/0002-dml-scan-column-filters.patch` | `googlesql/reference_impl/algebrizer.cc` | The reference evaluator passed a query's WHERE conjuncts to its table scans (`SetColumnFilterMap`) but not a DELETE's or UPDATE's, so a DML statement on one row read, and in the patched emulator locked, the whole table. A DELETE and an UPDATE without FROM now pass their WHERE conjuncts on the scanned table's columns to its scan, as a query's are; the evaluator still applies the whole WHERE to every row it reads (#2388 round 3). |
| `patches/cloud-spanner-emulator/0001-apply-cloudburrow-googlesql-patch.patch` | `MODULE.bazel` | Lists the GoogleSQL patch (copied to `build/bazel/cloudburrow_googlesql.patch`) after the emulator's own. |
| `patches/cloud-spanner-emulator/0002-graph-predicates-and-cheapest-path.patch` | `backend/query/feature_filter/gsql_supported_functions.cc`, `backend/query/analyzer_options.cc`, `backend/query/query_engine.cc` | Turns on Spanner Graph's documented `PROPERTY_EXISTS`, `ALL_DIFFERENT`, `SAME`, `IS SOURCE OF` and `IS DESTINATION OF`, which were missing from the emulator's supported functions. Also turns on `ANY CHEAPEST` and an edge's `COST` (`FEATURE_SQL_GRAPH_CHEAPEST_PATH`). GoogleSQL's evaluator already implements all of them. |
| `patches/cloud-spanner-emulator/0003-graph-regression-tests.patch` | `backend/query/query_engine_test.cc` | Regression tests for the above, on the emulator's own test graph. |
| `patches/cloud-spanner-emulator/0004-graphs-in-named-schemas.patch` | `backend/query/{BUILD,catalog.cc,queryable_named_schema.*,queryable_property_graph.*}`, `backend/schema/{builders/named_schema_builder.h,catalog/named_schema.*,catalog/property_graph.cc,printer/print_ddl.cc,updater/schema_updater.cc,validators/named_schema_validator.cc}`, `common/errors.*` | Property graphs in named schemas, which Spanner Graph documents (`CREATE OR REPLACE PROPERTY GRAPH sch2.FinGraph` over `sch1.Person`, ...). The emulator refused a graph in a named schema ("GetPropertyGraph is not implemented yet.": the named schema's catalog had no graphs) and aborted (`ABSL_LOG(FATAL)`) on a graph over a named schema's table. A named schema's catalog now holds its graphs (`GRAPH sch.G`), element tables keep their schema, `DROP SCHEMA` is refused while a graph is in it, and `PROPERTY_GRAPH_METADATA_JSON` and `GetDatabaseDdl` name the schemas. Tested through the official Go client (`TestSpannerGraphsInNamedSchemas`). |
| `patches/cloud-spanner-emulator/0005-postgresql-roles-and-placements.patch` | `backend/actions/column_value.cc`, `backend/query/information_schema_catalog.cc`, `backend/schema/{catalog/schema.cc,parser/ddl_parser.*,printer/print_ddl.cc,updater/schema_updater.cc,validators/placement_validator.cc,verifiers/column_value_verifiers.*}`, `common/errors.*`, `third_party/spanner_pg/ddl/{pg_parse_tree_validator.cc,pg_to_spanner_ddl_translator.cc,spangres_direct_schema_printer_impl.cc}`, `third_party/spanner_pg/src/{backend/parser/gram.y,include/nodes/parsenodes.h,include/parser/kwlist.h}` (PostgreSQL licence, as upstream's) | PostgreSQL fine-grained access control and placements (#2343, #2346), which Google documents in the PostgreSQL dialect and the emulator refused ("Statement is not supported."; a syntax error at PLACEMENT). CREATE ROLE, DROP ROLE, GRANT and REVOKE are translated to the DDL protos GoogleSQL's make (the updater accepts them, enforcing no role); the PostgreSQL grammar gains CREATE PLACEMENT ... WITH (...), DROP PLACEMENT and a PLACEMENT KEY column, which GetDatabaseDdl prints. Also, in both dialects: the per_placement_routing_metadata database option (refused once a placement exists), a placement key of `default`, DROP PLACEMENT refused while a row is in the placement (Google's message), and a PLACEMENT KEY row in INFORMATION_SCHEMA.TABLE_CONSTRAINTS. Tested through the official Go clients (`TestSpannerPostgreSQLDatabaseRoles`, `TestSpannerPostgreSQLPlacements`, `TestSpannerPlacementRoutingMetadataAndKeys`). |
| `patches/cloud-spanner-emulator/0006-describe-access-for-fine-grained-access-control.patch` | `backend/query/query_engine.{h,cc}`, `backend/query/query_engine_test.cc`, `frontend/handlers/queries.cc` | Fine-grained access control (#2343). The emulator enforces no database role, and enforcing one needs the exact objects and columns a statement reads and writes, in both dialects. `QueryEngine::DescribeAccess` analyzes a statement with unused columns pruned and walks its resolved AST: each table or view scan's columns (SELECT), an INSERT's columns and mode, an UPDATE's SET columns, a DELETE, a DML target column read in WHERE or a SET value, user-defined functions, sequences with the function that uses them, models, table-valued functions (a change stream's read function) and graphs. `ExecuteSql` with the request metadata `x-cloudburrow-describe-access` returns those accesses as rows (kind, object, column, privilege) instead of running the statement, which CloudBurrow's front sends in a single-use read-only PLAN request (an unpatched emulator only plans it) and checks against the session's role. Tests `DescribeAccess*` in both dialects. |
| `patches/cloud-spanner-emulator/0007-root-placement-table-and-placement-key-rules.patch` | `backend/actions/manager.cc`, `backend/query/information_schema_catalog.cc`, `backend/schema/{builders/database_options_builder.h,catalog/database_options.h,catalog/schema.cc,parser/ddl_parser.*,printer/print_ddl.cc,updater/BUILD,updater/schema_updater.cc,validators/database_options_validator.cc,validators/placement_validator.cc,verifiers/column_value_verifiers.*}`, `backend/storage/{storage.h,in_memory_storage.*}`, `common/errors.*`, `third_party/spanner_pg/ddl/translation_utils.*` (PostgreSQL licence, as upstream's) | Geo-partitioning, round 3 (#2346). The automatically-managed root placement table ("Global, local, and remote indexes"): the `auto_managed_root_placement_table_name` database option (GoogleSQL `SET OPTIONS`, PostgreSQL `SET spanner.auto_managed_root_placement_table_name`), which the emulator refused as unknown, creates the table and keeps a row for each placement as they are created and dropped; users can't write, alter or drop it; GetDatabaseDdl prints the option and not the table; DATABASE_OPTIONS lists it. Remote indexes of placement tables only under that table, only of a table with a placement key, led by the key. A placement key can't be added to or dropped from a table, and a placement table is dropped only once it has no rows and the version retention period has passed since they changed (the emulator allowed all of these). ALTER DATABASE keeps the options earlier statements set (upstream replaced them). Applies after patch 0006 (#2343) too: no file in common. Tested through the official Go clients, gcloud and Terraform (`TestSpannerRootPlacementTable2346`, `TestSpannerPostgreSQLRootPlacementTable2346`, `TestSpannerPlacementBackupsAndRestores2346`, `TestGcloudSpannerRootPlacementTable2346`, `TestTerraformSpannerRootPlacementTable2346`). |
| `patches/cloud-spanner-emulator/0008-wound-wait-locks-and-lock-statistics.patch` | `backend/locking/{BUILD,handle.*,manager.*,manager_test.cc,request.h}`, `backend/transaction/{BUILD,transaction_store.cc}`, `frontend/server/{BUILD,handler.h}` | Lock statistics (#2388): Spanner makes a read-write transaction wait for a conflicting lock (wound-wait: an older transaction wounds a younger holder, a younger one waits), and the emulator instead aborted every concurrent read-write transaction. The lock manager now makes the requester wait: an older requester wounds an idle holder at once, a younger one after 10 seconds, a freed lock goes to the oldest waiter, and a waiter gives up (ABORTED) after 60 seconds. The emulator still holds one lock a database, so transactions on different rows also wait for each other; only a wait whose requests genuinely conflict (Google's lock modes: ReaderShared, WriterShared, Exclusive) is reported, in an `x-cloudburrow-lock-wait-bin` trailer (the row key, the time waited and up to 20 conflicting requests), which the front turns into `SPANNER_SYS.LOCK_STATS_*`. Numbered 0008 after #2343's 0006 and #2346's 0007, which it applies with (checked 2026-12-02). Four tests in `manager_test.cc` run in the patch-tests stage. |
| `patches/cloud-spanner-emulator/0009-row-and-range-locks.patch` | `backend/access/write.*`, `backend/locking/{BUILD,manager.*,manager_test.cc}`, `backend/query/{BUILD,query_engine.cc,queryable_table.cc,query_engine_test.cc,queryable_table_test.cc}`, `backend/transaction/{read_write_transaction.*,read_write_transaction_test.cc}`, `frontend/entities/{BUILD,transaction.cc}`, `frontend/server/handler.h` | Row and range locks (#2388 round 3): Spanner locks rows and key ranges, and the emulator kept one lock a database. The lock manager now keeps each transaction's granted requests and grants a request unless another transaction holds a conflicting one on an overlapping key range of the same table (two reads never conflict; a schema change's lock conflicts with everything); wound-wait runs per holder and can wound a waiting transaction, so there are no deadlocks; commits run one at a time. A query's or DML statement's table scan reads lazily, after GoogleSQL has passed it the WHERE clause's column filters, and reads (so locks) only the keys equality, IN and a range on the primary key allow. Each DML statement's bytes written (its inserted values, an UPDATE's key and set columns: `MutationOp` gains `statistics_columns`, as `backend/access/write.*` and `backend/query/query_engine.cc` set it) are returned in an `x-cloudburrow-dml-bytes-written-bin` trailer for `AVG_BYTES_WRITTEN`. Applies after 0008, with or without 0006 and 0007 (checked 2026-12-02). Tests in `manager_test.cc` and `queryable_table_test.cc`, and the upstream query engine and read-write transaction tests, run in the patch-tests stage; an upstream test that expected a transaction writing another row to abort now expects both to commit, and six graph tests that expected rows out of their ORDER BY now expect them in order (GoogleSQL patch 0001). |
| `patches/cloud-spanner-emulator/0010-release-a-destroyed-transactions-locks.patch` | `backend/locking/{handle.*,manager.*,manager_test.cc}`, `backend/transaction/read_write_transaction.*`, `frontend/entities/{session.cc,transaction.*}` | A destroyed transaction's locks are released (#2959; upstream's GoogleCloudPlatform/cloud-spanner-emulator#416 is the same bug class). 0009's lock manager kept a raw `LockHandle*` for each holder and waiter, and only Commit, Rollback and a reset released it, so a read-write transaction destroyed without them (its session deleted, a multiplexed session's old transactions cleared, its database dropped) kept its row locks forever, where Spanner releases them, and the next conflicting writer used the freed handle (the emulator aborted with "Mutex corrupt", exit 255, or hung). `~LockHandle` now calls `LockManager::Forget`, which under the manager's mutex clears the handle's abort function and drops its holder and waiter entries and its pending commit; `ReadWriteTransaction` destroys its handle first; and `frontend::Transaction` holds its session's `std::shared_ptr<Database>`, so the lock manager outlives every handle. Applies after 0009. Tests `DestroyedHandleReleasesItsLocks` and `DestroyedHandleFreesWaitersAndCommits` in `manager_test.cc` (the patch-tests stage), and the compat test `TestSpannerDeletedSessionReleasesLocks2959`. |
| `patches/cloud-spanner-emulator/0011-name-the-signal-that-ends-the-emulator.patch` | `binaries/{emulator_main.cc,BUILD}`, `gateway/gateway.go` | A crash names itself (#2994). The emulator process died silently twice while `TestSpannerQueryStatistics2388` ran (main runs 49362052346 and 49563218583: the container exited 255 with only the gateway's "grpc server is terminated" in its log), because `gateway_main` exits with `ExitCode()`, -1 for a signal, and `emulator_main` had no failure signal handler. `emulator_main` now installs absl's failure signal handler with a symbolizer, so a fatal signal prints its name, the faulting address and a symbolized stack trace on stderr (the container's log, kept by `cloudburrow diagnose` as `kubernetes/previous/<pod>.spanner.txt`), and the gateway's shutdown line names the exit status or signal. No other behaviour changes. Applies after 0010. |
| `patches/cloud-spanner-emulator/0012-time-the-lock-wait-test-from-the-waiters-start.patch` | `backend/locking/manager_test.cc` | A test fix (#2994). `LockManagerTest.YoungerTransactionWaitsForOlderOne` (from 0008) held the lock 200 ms counted from creating the waiter's thread, while the lock manager times a wait from the waiter's request, so on a loaded runner the recorded wait came out 0.19936 s and failed the publish build (run 49615268735). The test now waits for the waiter's thread to start, holds the lock 250 ms and still requires a recorded wait of at least 200 ms. No emulator code changes. Applies after 0011. |

## How it is built and checked

`make spanner-binaries` (and spanner-emulator-publish.yml) runs
[scripts/spanner-emulator-binaries.sh](../../scripts/spanner-emulator-binaries.sh), which:

1. clones the emulator at the pinned tag and checks that the tag is the pinned commit;
2. applies the emulator patches in order with `git apply`, and writes the GoogleSQL patches,
   without their headers, to `build/bazel/cloudburrow_googlesql.patch`;
3. builds with the emulator's own `build/docker/Dockerfile.ubuntu` (Bazel 7.6.1, GCC 13) up to
   its Bazel step, followed by [Dockerfile.tail](Dockerfile.tail) (derived from the rest of it,
   Apache-2.0): one Bazel build of both binaries whose output base is a BuildKit cache mount,
   so an interrupted build keeps what it compiled, with `--jobs` from `BAZEL_JOBS` (default 4,
   since GoogleSQL's generated parser alone takes several gigabytes to compile);
4. exports the two binaries and the licence bundle (the tail's `binaries` stage) and packs them
   as `internal/spannerimage/bin/spanner-emulator-1.5.58-cb.<hash>-linux-<arch>.tar.gz`, which
   the next `go build` embeds. The hash is the first 12 hex digits of the SHA-256 of the
   patches, in order, then of `Dockerfile.tail` and the files under `licences/` in byte order of
   their paths (#2719: they decide the archive's contents too). `internal/spannerimage.PatchHash`
   holds the same value, and its test recomputes it, so a CLI never embeds a build of other
   patches.

`-check` stops after step 2. `SPANNER_ARCH=amd64` builds for another architecture (natively, on a
Docker of that architecture: under emulation it would not finish). `SPANNER_PATCH_TESTS=1` (the
script's `-test`) also runs the patches' regression tests, after the binaries in the same Bazel
output base (the tail's `patch-tests` stage): `//backend/locking:manager_test`, `//backend/query:query_engine_test`
(and its `*Gql*:*DescribeAccess*` pass), `//backend/query:queryable_table_test` and
`//backend/transaction:read_write_transaction_test`. `spanner-emulator-publish.yml` runs them on
both architectures, in test jobs beside the build jobs (the script's `-test-only`, #2994), and
publishes only when all pass (#2976), so no release holds a build whose patch tests fail.

At `up`, `internal/spannerimage` checks the embedded archive (exactly those three files, the
binaries ELF executables for the nodes' architecture), tags the image by the archive's and the
Dockerfile's content hash, and builds it unless Docker already has it.
