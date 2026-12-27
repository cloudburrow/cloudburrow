# CloudBurrow in CI

CloudBurrow runs on a CI machine the same way it runs on a laptop: a kind cluster in Docker, with
`cloudburrow up` serving the APIs. Two recipes follow. The first uses the GitHub Action in this
repository, and the second is plain shell that works on any runner with Docker.

> `version` installs a published release, `latest` by default ([docs/install.md](install.md)).
> `version: source` builds CloudBurrow from the action's checkout instead, and needs Go.

## GitHub Actions

```yaml
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1

      # kind and kubectl. Docker is already on GitHub's Ubuntu runners.
      - uses: helm/kind-action@06c1ae10762d3b9c1644e7fe69596ae519e015a2 # v1.15.0
        with:
          install_only: true
          version: v0.33.0
      - name: Install kubectl
        run: |
          curl -fsSLo kubectl "https://dl.k8s.io/release/v1.36.4/bin/linux/amd64/kubectl"
          chmod +x kubectl && sudo mv kubectl /usr/local/bin/

      # Pin the action by commit SHA, as for any third-party action.
      - uses: cloudburrow/cloudburrow@<commit-sha>
        with:
          version: latest            # or a release tag (vX.Y.Z), or source (needs actions/setup-go)
          services: storage,pubsub   # default: CloudBurrow's defaults

      # STORAGE_EMULATOR_HOST, PUBSUB_EMULATOR_HOST, GOOGLE_CLOUD_PROJECT and the
      # rest of `cloudburrow env` are now set for every later step.
      - run: go test ./...
```

What the action does:

1. **Installs CloudBurrow.** For a release, `scripts/install.sh` verifies the archive's SHA-256
   against `checksums.txt`, and its build attestation with the job's token. For `source`, it builds the
   embedded Linux storage servers and then the CLI from the action's checkout (`make
   storage-binaries`, then `go build`), so it needs Go and make (#623); with `bigquery` among the
   services it builds the embedded BigQuery emulator too (`make bigquery-binaries`, #1061), which
   takes minutes on a cold runner. The binary goes on `PATH`.
2. **Checks for Docker, kind and kubectl**, and names whichever is missing.
3. **Reads the installed CLI's version** (`cloudburrow version --short`), and passes only the
   flags that version has ([below](#which-cli-versions-an-action-ref-supports)).
4. **Runs `cloudburrow up --detach --trust`**, which returns once the instance is ready, then
   `cloudburrow wait`. `--trust` because the workflow is yours: a `cloudburrow.json` or
   `.cloudburrow/hooks` in the checkout is used without the prompt a laptop gives
   ([Trust](configuration.md#trust)). Hooks get a minimal environment; name what they need
   from the job's, such as `GITHUB_WORKSPACE`, with `hookEnv` in the config file.
5. **Appends `cloudburrow env --format plain` to `$GITHUB_ENV`.** Nothing needs configuring in
   test code for services that have an emulator variable. For those that don't (Cloud Tasks,
   Secret Manager, BigQuery), see [configuration.md](configuration.md#endpoints-and-sdk-configuration).
6. **Afterwards, always:** it prints `cloudburrow status --format json` and the last 200 log
   lines per container in collapsed groups, then runs `cloudburrow delete`. It checks the cluster
   is gone, and this runs whether the job passed or failed.

Inputs: `version` (`latest`), `services`, `mode` (`ephemeral`), `name` (`ci-<run id>-<job id>`),
`port-base` (empty: the default ports, from 9000), `timeout` (`10m`), `github-token`. Outputs:
`name`, `bin-dir`.

A distinct `name` gives each job its own cluster, but not its own host ports. On a GitHub-hosted
runner each job has a machine to itself, so that is enough. Jobs that can share a self-hosted runner
need a different `port-base` each, such as `9100` and `9200`
([configuration.md](configuration.md#running-two-instances)).

### Which CLI versions an action ref supports

The action's ref and `version` are chosen separately: an action pinned to a commit installs
`latest` unless `version` says otherwise, and `latest` may be older or newer than that commit.
From #679 on, the action reads the installed CLI's `cloudburrow version --short` and passes only
the flags that version has. It needs v0.1.0 or later, and refuses an older CLI before `up`,
naming v0.1.0.

| What the action passes | CLI that has it | With an older CLI |
| --- | --- | --- |
| `up --detach --detach-timeout`, `wait --timeout`, `env --format plain`, `status --format json`, `logs --tail`, `delete`; `--name`, `--mode`, `--services` | v0.1.0 | refused before `up`: the action needs v0.1.0 or later |
| `up --trust` (#598, #619) | v0.2.0 | left out. v0.1.0 has no trust gate and reads a discovered `cloudburrow.json` and `.cloudburrow/hooks` without it, which is what `--trust` asks for |
| `--port-base`, from the `port-base` input (#584) | v0.2.0 | the step fails before `up`, saying the input needs a CLI newer than v0.1.0. v0.1.0 moves ports only one by one, so there is nothing to translate it to |

`version: source` builds the CLI from the action's own checkout, which is the same commit, so it
gets every flag. A CLI whose version cannot be read, such as a local `dev` build, is taken to be
current and gets every flag, with a warning.

Action refs from before #679 always pass `--trust`, which v0.1.0 rejects ("flag provided but not
defined: -trust"). Use such a ref with `version: source` or v0.2.0 or later, or move to a
later ref. To keep a pinned action from picking up a newer CLI unannounced, set `version` to a
tag rather than relying on `latest`.

### Keeping logs from a failed run

The cleanup step runs after every step in the job, so anything it wrote would come too late for an
upload step to see. Collect diagnostics yourself in a step that runs only on failure, before the
job ends. `cloudburrow diagnose` writes a redacted bundle; its `manifest.json` lists what it
collected and what it could not:

```yaml
      - name: CloudBurrow diagnostics
        if: failure()
        run: |
          mkdir -p cloudburrow-diagnostics
          cloudburrow diagnose -o cloudburrow-diagnostics/bundle.tar.gz || true
      - uses: actions/upload-artifact@043fb46d1a93c77aae656e7c1c64a875d1fc6a0a # v7.0.1
        if: failure()
        with:
          name: cloudburrow-diagnostics
          path: cloudburrow-diagnostics
```

`cloudburrow logs` redacts credentials in what it prints ([configuration.md](configuration.md#logs)).

## Any runner, in shell

```sh
set -eu
# Install, verifying the checksum (and the attestation when gh is present).
curl -fsSL https://raw.githubusercontent.com/cloudburrow/cloudburrow/main/scripts/install.sh | sh -s -- --prefix "$HOME/.local"
export PATH="$HOME/.local/bin:$PATH"

NAME="ci-${CI_JOB_ID:-$$}"
FLAGS="--name $NAME --mode ephemeral --services storage,pubsub"

# Delete the cluster however the script exits.
trap 'cloudburrow delete $FLAGS' EXIT

cloudburrow up --detach $FLAGS        # exits 0 only once ready; 1 failed, 2 timed out
cloudburrow wait --timeout 1m $FLAGS
eval "$(cloudburrow env $FLAGS)"

go test ./...
```

A `cloudburrow.json` or `.cloudburrow/hooks` in the working directory needs `up --trust` (or
`--config` and `--hooks-dir`, which name them) the first time; see
[Trust](configuration.md#trust).

`cloudburrow status --format json $FLAGS` gives a script the instance's state, and exits 0 ready,
3 not running or 4 not ready ([configuration.md](configuration.md#status-for-scripts)).

## What this repository runs

`.github/workflows/action-selftest.yml` runs the action with `version: source` and then a Go test
that creates a bucket and publishes to Pub/Sub, using nothing but the exported environment. A
second job fails a step on purpose. A third runs the action with `version: latest`, the newest
published release, and checks that it is ready and its environment exported, so the action is
tested against the CLI users get by default and not only the one built beside it. A last job
reads the logs of all three and requires the line the cleanup step prints once `kind get
clusters` no longer lists the cluster. That proves the cluster is deleted even when a test fails.
The first job also runs the action's unit tests (`node --test action/lib.test.js`), which cover
which flags each CLI version gets.

The two `version: source` jobs still build the CLI and its storage binaries from the checkout, but
from a warm Go build cache (#3019). Cold, that build took about 8 of their 10 to 14 minutes and ran
one past 15 on a slow runner (Landing 241). Four `build cache` jobs side by side first compile the
same things cold: `make storage-binaries` with the self-test's test package, and the three groups of
`scripts/race-warm.sh pkgs` built the way the action builds the CLI. Their build caches reach the
action jobs as artifacts, not through `actions/cache` (see "The Actions cache budget"). As with `ci.yml`'s
warm jobs ("One Go patch release for a warm cache and its consumer", #3098), the `build cache`
jobs set up the newest 1.27 patch and record it, and the action jobs set up that same one before
the action builds, falling back to 1.27 when there are no caches;
`TestActionSelftestWarmCacheSharesOneGoPatch` checks it. With a
release tag nothing is compiled, and these jobs are skipped. On the pull request's first run (49922305458) the
parts took 3 to 4.5 minutes; in selftest `make storage-binaries` then took 14 s, the CLI 2.6
minutes, and the whole job 5.6 minutes (failing-test 4.6).

The release workflow calls the same self-test once a tag is published, with `version` set to that
tag, so each release is tested with the action at its own ref (#679).

### No job over 15 minutes

No job in `ci.yml` may run longer than 15 minutes, its setup included. A long job that fails starts
again from nothing when it is re-run: on 2026-11-28 the `crossservice` shard, then one job of 75 to
102 minutes, reached its limit, and its re-run took as long again. In main run 46104074032 the
compat shards took 13 to 141 minutes each and the check jobs 47 to 71. Every job therefore has
`timeout-minutes: 15` or less (test/repo's `TestCIJobsTimeOutWithin15Minutes`), and work that does
not fit is split:

- **Built once, used by every job.** Each compat job used to run `make build` (6 to 16 minutes) and
  compile the compat package (3 to 6) before its first test. Now the `build` job makes the CLI, on
  both Go versions, and uploads Linux Go 1.27's as `cloudburrow-cli`. `build-onnx` makes the
  `-tags onnx` CLI for `localai` and `localaispeech` (`make onnx-binary`; `onnx.yml` still vets it).
  `test-binaries` compiles `compat.test` and `browser.test` (`go test -c`) and their test lists,
  and the tools container's shim and sink, which `compat.test`'s `TestMain` otherwise compiled in
  every part with no build cache (`CLOUDBURROW_TEST_TOOLS_PREBUILT`). It also builds
  `test/tools/sdkbox`, the box the Python and Node.js suites run in (#2174). The parts and
  `builtin-storage` pass that box to `make` as `SDKBOX`, and to its self-test as
  `CLOUDBURROW_TEST_SDKBOX`. `TestMain` prints the time of
  each step of its setup ("compat: ..." lines) and takes that time from `-timeout`: `testing` starts
  the timeout's alarm only after `TestMain`'s setup, so a 3.7-minute setup on a slow runner (main
  run 46636109120, `gke` 4/9) had moved the part's deadline past the job's 15 minutes, and the
  job was cancelled with no stack of the test it was in.
  The jobs run those binaries through `.github/scripts/test-bin.sh`, which runs one as `go test`
  runs its package: from its directory, with `-run`, `-timeout` and the rest as `-test.*` flags.
  `test-binaries` also builds `test/tools/gocage` (#2389), and every job that sources
  `test-bin.sh` sets `GOCAGE` to it (`arm64.yml` builds its own, with an arm64 sink, in
  `compat-binary`), so `test_bin` runs `compat.test` and `browser.test` as `gocage -mode require`:
  in a cgroup of their own whose sockets iptables lets reach only the loopback and the private
  ranges, every DNS query and every other connection logged by the sink and refused. Any such
  attempt fails the step, after the binary's own result; the cage's lines ("gocage: ...") are on
  stderr. Each attempt is also printed as the sink logs it ("gocage: HH:MM:SS seen: EGRESS ..."),
  so the test running then can be read off the log: the verdict at the end has no times. The
  escape probe's own expected attempts are not printed there (the verdict tallies them), so they
  do not use up its 50 lines. The cage's DNS queries, and the sink's answers, are tracked in a
  conntrack zone of the cage's own, so a host process that asks the same resolver from a source
  port a caged query used is not taken for the cage's (#3234). The acceptance shard runs test/e2e and test/k8s through `go test -exec "$GOCAGE"`, and
  `remote-compute-shard.sh` its walk-through browser tests through `$GOCAGE`. The go command the
  tests run inside fetches modules through the cage's GOPROXY relay. Putting the block up and
  taking it down takes about a second a run. The storage shard alone sets
  `CLOUDBURROW_TEST_GOCAGE_PROBE=1`, which runs the escape probe
  (`TestGoClientsBlockedAtTheNetworkLayer2389`, 30 s estimated). `TestCompatBinariesRunOnlyInTheCage2389`
  (test/repo) keeps every workflow, the Makefile and `verify-local.sh` on the cage.
  `make -o build compat-node` and `compat-python` use the downloaded CLI without rebuilding it.
  They run their suites only in their box, on an internal Docker network, never on the runner
  (test/compat/README.md). So no job sets up Python or Node.js for them. The box builds its image
  from the suite's committed lock, which takes about 40 to 50 s per image on a cold Docker.
  `remotehosts-binaries` compiles the remotehosts shard's stand-in tests' binaries (#2309):
  `internal/remotecompute`'s and `cmd/cloudburrow`'s (`go test -c -ldflags='-s -w'`, stripped
  for size, since `cmd/cloudburrow`'s is about 400 MB), in a job of its own so the other parts do
  not download them. The part that runs `remote-compute-shard.sh standin-tests` passes them as
  `REMOTECOMPUTE_TEST` and `CLOUDBURROW_CMD_TEST`, and the script runs them as `go test` runs
  them (from the package's directory, the same `-run` patterns, and `all_passed` lists the tests
  with `-test.list`); without them, as in `scripts/verify-local.sh`, it builds them with
  `go test`. Building them in the part was most of that step's 11 minutes (main run
  46411429005, `remotehosts` 3/5: 674 s, of which the tests ran 289 s). If the job fails, that part
  fails at once, naming it (`TestRemotehostsBinariesFailLoudly`).
  The compat parts install Go but restore its module and build cache only in the shards that
  still compile Go: `acceptance` (test/e2e, test/k8s), `localai` (the aac-go conformance
  fetch) and `run` (`tools/osvmirror`).
  Restoring it took a median 21 to 34 s a part, and once 4m53s, which ran a `storage` part past
  15 minutes (main run 46370230558); `TestCompatGoCacheOnlyWhereGoCompiles` keeps the list
  matched to the steps that compile Go.
  AlloyDB's server images are built in two jobs a PostgreSQL version (`go run
  ./tools/alloydbimages`, #2302, #2310, #2311). `alloydb-ext-images` builds each version's
  extensions image (`-stage ext`), and `alloydb-images` loads it and builds the PostGIS image over
  it (`-stage postgis`), each several minutes from source; one job did both until #2311's
  extensions took it to about 13 minutes. Every part whose instance serves AlloyDB (the `alloydb*`
  shards', and `sql`'s and `sqlreplicas'`, whose instance is `alloydb`'s) loads `alloydb-images`'
  artifacts, the images of a version, before its instance starts, which then loads them into its
  cluster instead of building them in the part's 12 minutes (Landing 173's run 46579391478: four of
  `sql`'s AlloyDB browser tests timed out while their instance built PostgreSQL 18's images, about
  7.5 minutes on a runner). Since #2621 a part loads only the versions its tests start AlloyDB
  servers of: `test/alloydb-versions.tsv` gives each test's, and `compat_part_alloydb_majors`
  (`scripts/compat-shards.sh`) the union over the part's `compat_part_items`, which the part step
  passes to `load-alloydb-images` (none for most of `sql`'s parts and all of `sqlreplicas'`). All
  five versions were about 1.2 GB, which every such part downloaded and loaded: a median 50 s of
  its setup over main runs 47715140373, 47738035633 and 47766943133, and 290 s on a degraded runner
  in run 47749768980, whose `alloydb` 9/21 ran out of its setup time. The part's instance then runs
  with `CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES`: it builds no AlloyDB image, and a server of a version
  the part did not load fails its start, naming that variable, rather than build (past 15 minutes)
  or run on the plain PostgreSQL image (a pull the egress block refuses anyway).
  `TestAlloyDBVersionsCoverTheTests` fails when a test that starts AlloyDB servers has no row there,
  or names a version (a cluster's, an upgrade's, a console form's, or the form's default) its row
  does not give; `TestEveryAlloyDBPartLoadsItsTestsVersions` holds each part's versions to its
  tests' rows. A failed build fails the run: `alloydb-images` fails at once, naming
  `alloydb-ext-images`, when that failed, and those parts fail at once, naming `alloydb-images`,
  when it failed or one of their versions' artifacts is missing, rather than build the images past 15 minutes; the other shards' parts still run, and
  `ci-green` needs both jobs.
  `alloydb-images` also builds each version's plv8 and rdkit image over its PostGIS image (#2315)
  with RDKit's libraries, which do not depend on the version and take longer to compile than a job
  may run (5.5 minutes on 4 cores of an M-series Mac, more on a runner): `alloydb-rdkit-1` to `3`
  build them (`-stage rdkit`), the first two for an 11-minute `-budget` each and the third to the
  end, each continuing the last one's step image, which it uploads as `alloydb-rdkit-step-N` when
  its budget runs out. The libraries' image is cached by its tag (`-print-rdkit-tag`), which
  changes only with RDKit's release and the Dockerfiles, so `alloydb-rdkit-1` usually restores it
  and the others are skipped. The step that completes it uploads it as `alloydb-rdkit`;
  `alloydb-images` needs all three, loads it, and fails at once, naming them, when none built it.
  `ci-green` needs them too. The AlloyDB parts load only the server images: an instance that finds
  a version's plv8 and rdkit image does not look for the libraries.
  `alloydb-images` also builds each version's pgAudit image over its plv8 and rdkit image (#3331),
  which a server with `alloydb.enable_pgaudit` runs: an instance with
  `CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES` builds it no more than the others, and one not loaded fails
  the server's start with `FAILED_PRECONDITION` naming the variable. Until then each part built it
  at test time from Alpine's packages and pgAudit's GitHub release, and main run 50855942941's
  `alloydbmetrics 7/8` failed both pgAudit tests when `apk add` found no packages.
  It builds each version's two `google_ml_integration` images as well (#3335), over the plv8 and
  rdkit image and over the pgAudit image, which every server runs (the model gateway is always
  on): with the variable set one not loaded fails the start with `FAILED_PRECONDITION` naming it.
  Before, every part built them at test time from Alpine's packages, and a failed build was only
  logged, so the ML tests failed "not available" naming no cause. The two builds take about
  10 s each on an M-series Mac (8.2 s measured: 6 fetching packages, 2 compiling), about a minute
  or two more on a job whose longest run was 7.8 minutes (main runs 50835980866, 50855942941).
  The jobs' and the parts' steps are composite actions, `.github/actions/alloydb-ext-images`,
  `alloydb-rdkit`, `alloydb-images` and `load-alloydb-images`, which `nightly-sql-ephemeral.yml`
  runs too: its `sql`, `sqlreplicas` and `alloydb` parts serve AlloyDB and built the images inline
  until Landing 175, which gave it the same jobs (`alloydb-ext-images`, `alloydb-rdkit-1` to `3`,
  `alloydb-images`, which its `job-durations` needs), the same "Require AlloyDB's server images"
  step and the same load. `TestEveryAlloyDBWorkflowLoadsTheImages` fails when a workflow starts an
  instance serving AlloyDB without them, and `TestAlloyDBRDKitSteps2315` holds every such
  workflow's RDKit steps to the same rules.
  `scripts/verify-local.sh` builds the images once (`go run ./tools/alloydbimages -stage all`, RDKit's
  libraries and every version's images) before its first shard that serves AlloyDB, as each
  shard's instance deleted what it built and the next built them again. A developer's instance
  still builds the images it does not find.
- **Cloud SQL's ML images, prebuilt (#3342).** The `cloudsql-ml-images` job builds each PostgreSQL
  12 to 18 major's `google_ml_integration` image and MySQL 8.0's, 8.4's and 9.7's Agent Platform
  integration image (`go run ./tools/cloudsqlmlimages`, about one to two minutes a version on a
  runner: 48 to 117 s in main runs 50835980866 and 50785244229), one job a version. A part whose
  instance serves Cloud SQL loads the versions `compat_part_cloudsql_majors` gives it
  (`.github/actions/load-cloudsql-ml-images`), which then sets `CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES`:
  its instance builds none, and a server of a version not loaded fails its start with
  `FAILED_PRECONDITION` naming the variable. A version's artifact missing fails the load step,
  naming it. Before, a missing artifact was a warning, the instance built the image at test time,
  and a build that failed was only logged, so the server ran without the extension and `CREATE
  EXTENSION google_ml_integration` failed naming no cause. An older maintenance version's image
  (#2432), which the job does not build, is still built at test time; a developer's instance
  builds what it does not find, and a build that fails fails the server's start with `UNAVAILABLE`
  and the build's output (the next start builds again).
- **The check job, in four.** `check` keeps `fmt-check`, `vet`, `docs-check`, the coverage check
  and shellcheck. `unit` runs `make test-race` in parts (`make test-race-part RACE_PART=...`,
  `scripts/race-shards.sh`), on the same platforms:
  - `vertexai-wasm-1` and `vertexai-wasm-2` run `internal/service/vertexai`'s three WebAssembly
    tests, the slowest under `-race`: `TestSpeechBatchRecognize` alone, then the other two. They
    were one part until it took 13.9 minutes on macOS (main run 47692260063, #2621).
    `vertexai-rest` runs the rest of that package.
  - `embedding` and `speech` are one WebAssembly package each.
  - `bigquery` is `internal/bigqueryfront` alone: its compile under `-race` and its tests held
    `rest-1` at 12.5 and 12.8 minutes on macOS (main runs 47766943133 and 47796761772, #2621).
  - `cli-1` and `cli-2` are `cmd/cloudburrow`, its tests split in two. The `unit-cli` job runs
    them from the binary `race-binaries` compiles; see below.
  - `rest-1` to `rest-8` hold every other package but `test/repo` and `internal/bigqueryfront`.
    They are balanced by the seconds in `RACE_WEIGHTS`, and a package with no weight goes to a
    part chosen by a hash of its path. A rest part's time is mostly compiling and linking its race
    test binaries, not its tests (`rest-5`'s tests were 200 s of an 11-minute `go test`, the runner
    at 0.1 GiB free), so since #3174 a weight is a package's estimated seconds on macOS with its
    build: 2 s a MB of Go source in its test binary's dependencies that few other rest packages
    share, 0.21 s a MB of all its dependencies, and a third of its longest test time, fitted to
    the parts' times in four main runs. They were four until `rest-4` took 13.4 minutes on macOS
    in run 46314075305, too close to the 15-minute limit, six until `rest-3` took 11.5 to 12.3 in
    four main runs in a row (#2621), and seven until `rest-5` took 13.6 and 13.0 minutes on macOS
    (main runs 50252123894 and 50255312386, #3174); eight plan about 7.5 minutes of `go test` at
    most, `tools/coverage` alone in `rest-1` with only unweighed packages beside it.
  - `repo-1` to `repo-7` are `test/repo`, its tests split in seven by the seconds in
    `RACE_REPO_WEIGHTS` (under `-race` on an M-series Mac), a test with no weight by a hash of its
    name (`TestRaceShardsSplitTheRepoTestsOnce`). It was a package of `rest-1` until it took 708 s
    there on macOS (main run 47374693358), and the job ran out its 15 minutes. It was in three
    parts until Landing 203 added tests past the 150 s a part may plan (454 s weighed in all),
    and in four until `repo-2` ran over 12 minutes on macOS in four main runs in a row: an
    unweighed 141 s test had been hashed into it. Every test of 1.5 s or more is weighed now
    (915 s, at most 141 s a part; #3114).
    A test of a script that retries (`ci-job-trend.sh`, `fetch-url.sh`) must answer every call
    its fake makes: Landing 203's `repo-1` hit its 12-minute timeout because the trend test's
    fake `gh` answered no artifacts listing, and each run slept through 100 s of retries.

  `build` runs `make build`, and `builtin-storage` runs the builtin Cloud Storage suite. The
  storage server and logging agent the CLI embeds are built once a run, by the `embedded` job, one
  job an architecture; `build`, `build-onnx` and `build-macos` take them (see "The embedded
  binaries, once a run" below). `build-embedded-macos` builds those two on macOS, so every step
  of `make build` still runs there. Every package is in exactly one part
  (`TestRaceShardsRunEveryPackageOnce`). Each `go test` has `-timeout 12m`.
- **Each compat shard, in parts.** `COMPAT_SHARD_PARTS` in `scripts/compat-shards.sh` gives each
  shard its number of parts, 401 in all. Each part is a job named
  `official SDK compatibility (<shard> <part>/<parts>)`.
  - GitHub makes no job at all of a matrix over 256 (Landing 181's run 47111099326, with 265 parts
    in one matrix, ran no compat part). So the parts are three jobs with the same steps, `compat`,
    `compat-b` and `compat-c`. `compat-b` and `compat-c` take `compat`'s condition, permissions,
    environment and steps by YAML alias, and only their matrices are their own. The `changes` job
    writes the matrices with `compat_matrix`, each with whole shards in `COMPAT_SHARDS`' order:
    `compat-matrix` (storage to crossservice, 192 parts), `compat-matrix-b` (scale to
    alloydbmetrics, 153; scale moved there with #2838's 21st vpcvms part) and `compat-matrix-c`
    (acceptance to remotehosts, 56; split from `compat-b` when #3147's 27 sqlreplicas parts took
    it to 206, with no whole shard that fitted in `compat`). It fails, naming the matrix, if any
    is over 256.
  - `TestCompatMatricesFitGitHubsCap` keeps each matrix under 200, so new parts leave room. Past
    that, it names the shard to move to the next matrix. `compat-coverage`, `ci-green` and the main
    reports need all three jobs.
  `compat_part_items` decides what a part runs. It takes the shard's compat tests (the
  `COMPAT_RUN`/`COMPAT_SKIP` selection), its browser tests (`compat_browser_select`), its browser
  tests on an instance of their own, and its own steps (`SHARD_STEPS`, the `remotehosts` stand-in
  tests). It weighs each by its measured seconds in `scripts/compat-durations.tsv` and gives each
  to the lightest part, longest first. A test with no measured time goes to a part chosen by a hash
  of its name, so a new test never moves the others. A browser test on an instance of its own, or a
  shard step, gets a part of its own past the first, so that part starts no shard instance.
  - The first part also runs the shard's restart probes, its setup tests and the tests whose data
    the probes read (`PART1_TESTS`). It also runs the Node.js and Python suites and the logs
    check, and its load starts at their seconds (`PART1_SECONDS`).
  - A part's job is its tests' seconds plus 2.5 to 6.5 minutes of setup, instance start and
    browser restart (most in the browser-heavy `run` and `crossservice` shards). A part past the
    first that has browser tests keeps its instance running for them, rather than stopping it and
    starting it again; the first part, with the restart probes, and parts without browser tests
    still stop it and check the stop. Each count keeps
    the fullest part within about 11.5 minutes: its planned seconds, at most 480, plus the 90th
    percentile of its shard's overhead past them in recent main runs (44 to 278 s a part, more in
    a first part; #2621). The exception is a shard's longest single test where that alone is more. The
    most a part may plan is its shard's `compat_part_budget` (`COMPAT_PART_SECONDS`, 480 s, or
    the shard's `COMPAT_SHARD_PART_SECONDS`): `run`'s is 360 s, since its setup (a median 171 s,
    up to 294) and `up` (2 to 4.7 minutes, Knative) are the slowest, and at 469 s planned its
    parts 4 and 10 of 22 timed out in main runs 49123174743 and 49135698956 (#2620).
    `crossservice`'s is 360 s too, as it starts the run shard's instance again: at 480 s its
    part 18 of 27 left its browser tests 14 s in main run 49154379545.
    `TestCompatPartsFitTheirShardsTime` (test/repo) holds every part to its budget. Each `go test`, and each walk-through phase, gets what is left of 12 minutes from the
    moment the part's tools, images and models are in place and its kind nodes' egress block is up
    (`PART_DEADLINE`, set by "Start the part's clock"), and never more than 13 minutes from the
    job's first step (`JOB_DEADLINE`), so a slow download or the block's start takes nothing from
    the tests and the job still ends inside 15.
  - **No hang is silent** (#2620). Every step that starts an instance and runs a suite on it starts
    `.github/scripts/watchdog.sh`'s watchdog. At `STEP_DEADLINE`, 90 seconds before the job's
    `timeout-minutes` (13.5 minutes in a 15-minute job), it prints an `::error` naming the step's
    running tests (or, with none, that the hang is outside them), the step's process tree, sends
    `SIGQUIT` to its Go test binaries (each prints every goroutine's stack) and then stops the
    step, so the log, the egress block's logs and the diagnostics always upload. It stops all of
    the step (#3140): its processes are those under the step's shell and those carrying the
    step's tag (`WATCHDOG_TAG_<id>=1`, exported by `watchdog_start`, found in `/proc` or by
    `ps -E`), so one reparented to PID 1 is still found; they are frozen with `SIGSTOP` sweep after
    sweep, then killed together, so none forks on its way out, and the watchdog ends only when
    none is left holding the step's output. Main run 50162727119's `repo-2` waited until the job's
    watchdog on a descendant of `TestWatchdogStopsAHungStep2620`'s step that held its output pipe. `JOB_DEADLINE` is
    30 seconds earlier, so `go test`'s own `-timeout` names the hung test first; `left`, the
    timeout every step gives `go test`, never runs past `STEP_DEADLINE` less 20 seconds. The 90
    seconds cover the watchdog's own stop (at most 20 s) and the failure path's steps, which took
    at most 33 s together in the failed compat jobs of main's last 40 runs. Main run 47796761772's
    `memorystore 5/16` hung until the job's own timeout and uploaded nothing.
    `TestTestStepsEndBeforeTheJobTimeout2620` checks every such job's deadlines against its
    `timeout-minutes`, and that each such step starts the watchdog. The `unit` and `unit-cli` race
    steps run on the same deadlines (#3125): main run 50141835589's macOS `rest-6`, 3 to 5 minutes
    in the eight main runs before, sat in its step until the job's 15 minutes cancelled it, its
    `go test -timeout 12m` not yet due, and no log was uploaded. With no `-v` log to name the
    running tests, the watchdog's `::error` points at the test binaries' goroutine stacks.
    A race part's `go test` runs its packages' test binaries one after another (`-p` at a
    time), and `-timeout` counts from each binary's own start, after its compile and link, so
    `left`'s timeout bounded only the first binaries (#3256). The steps export
    `RACE_DEADLINE="$JOB_DEADLINE"`: `scripts/race-shards.sh` then runs each binary through its
    `exec` (`go test -exec`) on `-test.timeout` of what is left to `JOB_DEADLINE` when it starts,
    so Go's timeout panic names a hung test by `JOB_DEADLINE` whichever binary hangs, and writes
    each binary's start and end to `RACE_PROGRESS`, from which the watchdog's line each minute
    and its `::error` name the packages still running (`TestRaceDeadlineEndsEveryTestBinary3256`).
    None of this survives a runner that stops reporting: main run 50464044560's macOS `rest-2`
    and 50141835589's `rest-6` both ended exactly 20 minutes after their start, five past
    `timeout-minutes`, their race step never completed, their post steps never ran, no log was
    kept (the logs API returns 404), and no `::error` of `rest-2`'s watchdog, which fires at 13.5
    minutes, reached the run: its runner had stopped talking to GitHub before then (both jobs
    carried GitHub's macOS arm64 capacity notice). A job that times out on a live runner
    ends at its `timeout-minutes` with its log; one that ends five minutes later with its
    step still in progress lost its runner, and only its steps' times are left.
  - The free-disk step removes the runner's unused toolchains only when under 60 GiB are free. The
    removal took 50 to 110 seconds, and runners have come with 81 GiB free.
  - Every test runs in exactly one part of its shard (`TestCompatPartsSplitEachShardOnce`).
    `compat-coverage` checks it again from the logs: every part left one, ran the split
    `compat_part_items` gives (`part-items.tsv`) and reached each of its tests, and no browser test
    ran in two parts of a shard.
- **The guard.** `ci-green`, the required check, also runs `scripts/ci-job-durations.sh` on its own
  run attempt. It lists every completed job's runner time, from its first step's start to its last
  step's end. A job's own `started_at` is when it was queued, so the wait for a runner is not counted. It lists them longest first, and fails the run if any job took longer than 15 minutes,
  naming each in the step summary. So a slow job fails the run the first time it happens, even when
  it is still under its timeout. An optional budgets file (`scripts/ci-job-budgets.tsv`, which the
  nightly passes) holds named jobs to fewer minutes. Run it on any run with
  `sh scripts/ci-job-durations.sh cloudburrow/cloudburrow <run-id> <attempt> [15 scripts/ci-job-budgets.tsv]`.
  It lists the run's jobs once, a page of 30 at a time, through `.github/scripts/gh-api.sh`: a
  page GitHub's rate limit refused is asked again alone once the limit resets, within
  `CI_JOB_DURATIONS_SECONDS` (240; `ci-green` sets 360 of its 10 minutes). When that runs out it
  fails with `::error title=15-minute check not run::`, never a pass (#2816; Landing 206's run
  49104290315 failed on five refusals in 100 s with every job green). Re-run the job.
- **No job over 12 minutes, run after run.** A job at 12 to 15 minutes passes that guard, but has
  three minutes or less to spare on a slower runner. So on a push to main `ci-green` also runs
  `scripts/ci-job-trend.sh` (#2621). It times every job of this run and of the two completed main
  push runs before it (a cancelled run is passed over), and fails, naming the job, when one took
  longer than 12 minutes in all three. A job over 12 in this run alone gets a warning only, since
  runner speed varies (the macOS race build took 5.2 to 15.6 minutes in six runs of one day). A
  job is known by its name, so a split or renamed one starts again from its first run. It costs
  few API calls: the 15-minute guard keeps the times it read (`CI_JOB_DURATIONS_OUT`) for this
  run's check and as the run's `ci-job-durations` artifact (7 days), so each earlier run is two
  calls (its artifact) rather than about 16 pages of jobs, which it falls back to for a run without
  one. It never fails on GitHub's own trouble: a run it cannot read is left out with a warning, and
  with fewer than three runs nothing can fail.
  `scripts/ci-job-trend-allowances.tsv` gives a job that no split can bring under 12 (one test
  longer than a part's share) its own minutes, never more than 15. Each line names the test and
  its issue. Today it names none: `gkeupgrade`'s first part, `TestGKERollbackSafeUpgradeRollback`
  alone (588 s: two control plane upgrades, a rollback and a create), had one until the control
  plane upgrade restarted once (#2621). Run it on any main run with
  `sh scripts/ci-job-trend.sh cloudburrow/cloudburrow <run-id> <attempt> 12 3 scripts/ci-job-trend-allowances.tsv`.

**The compat tools image, built once.** The `tools-image` job builds
`test/compat/testdata/tools` (the Google Cloud CLI, Terraform, OpenTofu and their providers) once a
run, in up to three tries, and uploads it as `compat-tools-image`; each compat part downloads it and
loads it while its instance starts (`.github/scripts/tools-image.sh`, #2621). Each part built it
before, about 300 MB from releases.hashicorp.com and GitHub a part, and one download cut short
failed two parts of main run 49052439799. A part whose download or load fails builds it itself,
and a failed build prints its error lines (ERROR, curl, sha256sum), not only the log's tail.

**The compat tests' own images, built once.** The `test-images` job of `ci.yml` and of
`nightly-sql-ephemeral.yml` builds each image a compat test builds from its own Dockerfile, one
matrix entry an image, once a run, in up to three tries of 220 s, and uploads it as
`compat-test-image-<name>` (`.github/scripts/test-image.sh`, #2806):

| Image (`test/compat/testdata/<name>`) | What it holds | Tests |
|---|---|---|
| `sqlpscconnectors` | Google's Java, Python and Node.js Cloud SQL connectors, run on a VM in a chroot of it | `TestCloudSQLConnectorsPSCJavaPythonNode{Postgres,MySQL}2348` |
| `alloydbconnectors` | the AlloyDB Java and Python connectors and the Auth Proxy | `TestAlloyDBConnectorsSendRealSQL` |
| `egress` | the no-egress container's Python and Node.js clients | `TestServedClientsSendNothingOffTheMachine`, `TestEnvResolvesNoGoogleName` |
| `envdns` | gcloud and Java beside egress's clients | `TestEnvResolvesNoGoogleName` |
| `dmsmysql` | Cloud SQL's MySQL 8.0 server image (`components.CloudSQLMySQL80Image`), a `FROM` of its pin and nothing else | the Database Migration Service tests that start a source (#3203) |
| `dmspostgres` | Cloud SQL's PostgreSQL 15 server image (`components.CloudSQLPostgres15Image`), likewise | those tests, and `TestAlloyDBPoolerStatsConsole2386`'s psql (#3203); the browser tests' sources and bastion (#3207) |
| `xtrabackup80` | Percona XtraBackup 8.0 (`components.XtraBackup80Image`), likewise | `TestDataMigrationMySQLPhysical`, `TestDataMigrationPhysicalThroughThePage` (#3207) |
| `solr` | Apache Solr 9.8.1 (slim), likewise | `TestAlloyDBExtensionsPostgres14` to `18` (#3207) |
| `curl` | curlimages/curl, likewise | `TestAContainerListsBucketsFromPlainEnvFile` (#3207) |
| `predictor` | the Vertex custom prediction container (Go on distroless), tagged `dev.local/cloudburrow-predictor:test` and loaded into the instance's cluster by `buildPredictor` | the prediction tests on custom containers, `TestCloudRunPredictorAnswersOnlinePredictionInTheBrowser` (#3333) |

`predictor` was built by each prediction test under `Harness.Context`'s minute, build and load
together: main run 50855942941's scale 6/9 killed it at 60 s on a slow runner (`WORKDIR` alone took
34.6 s) and failed `TestConsoleOnlinePredictionThroughTheConsoleAPI` (#3333).

`dmsmysql` and `dmspostgres` build nothing. The tests ran those two Docker Hub images by their
references, which no step loads into the runner's Docker, so each `docker run` or `docker create`
of one pulled it from Docker Hub inside the test, behind gocage's block: main run 50300018791's
alloydb 21/24 failed on `EGRESS dns registry-1.docker.io` in
`TestDataMigrationMySQLClientCertReverseSSH`, whose SSH containers ran the PostgreSQL image its
MySQL source had not pulled. Now they come from the job's artifacts like the others, and every run
or create of one passes `--pull=never` (`dmsNoPull`), so an image missing at that point fails there,
naming it, rather than reaching Docker Hub (`TestDMSSourceImagesAreNeverPulled3203`).

#3207 did the same for every other registry image a test in `test/compat`, `test/browser` or
`test/e2e` ran, created or pulled on the runner's Docker: the browser tests' Database Migration
Service sources (`dmspostgres`, `dmsmysql`, through `test/browser`'s own `prebuiltTestImage`, which
tags and fails alike), XtraBackup, Solr and curl above, and the images of the tests only the
nightly Dataflow and Spark jobs and `functions.yml` run: `beampython`, `beamjava17` and
`mavenjdk17` (internal/beamrun's pins), `cassandra`, `clickhouse`, `elasticsearch`, `activemq`,
`kafka` and `apicurio` (the Dataflow templates' servers), `sparkpython` and `registry`. Those are
`test-image.sh relayed`: no job sets `CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES` for their tests,
so `prebuiltTestImage` builds one the runner lacks with `docker build`, which gocage's build relay
runs outside the cage as a step would, and no `test-images` job builds them for parts that never
run their tests (`TestTestImagesArePrebuiltAndLoaded` fails if a compat part's test asks for one).
Every `docker run` and `docker create` in those trees passes `--pull=never`, no test runs
`docker pull` but of its own local registries, and no Go file there names an image by its
registry digest (`TestTestImagesAreNeverPulled3207`).

Each part that ran one of those tests built its image inside the test, with Maven, pip and npm
installs: 34 s to 1m44s in main run 49063106371, and main run 49089741994's sqlreplicas 2/21
stalled after pip's downloads until the build's 6 minutes. Only the parts that run one of those
tests (`COMPAT_TEST_IMAGE_TESTS_<name>`, `compat_part_test_images`) download and load the images
they need, in "Load the compat test images", before the part's clock starts. Unlike the tools
image, nothing falls back: a failed build fails the job and `ci-green`, a part that needs a missing
image fails in that step, naming it, and the test itself fails rather than build it
(`CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES`, checked in `prebuiltTestImage`, the only caller of
`buildTestImage`). An image's tag is the hash of its directory's regular files, which the test and
the script compute alike, so a change to a Dockerfile, a lockfile or a probe is built by the job of
the same run. Every package the images install from a registry is locked with its hash:

- Python: `requirements.txt`, compiled from `requirements.in` (the command is in its header), under
  `pip install --require-hashes --no-deps --only-binary=:all:`, in the first four;
- Node.js: `package-lock.json` under `npm ci`, in `sqlpscconnectors`, `egress` and `envdns`
  (`egress` and `envdns` share their lockfiles byte for byte, and so their first layers);
- Java: Apache Maven 3.9 (checked against Apache's SHA-512), whose resolver checks every jar and
  POM it fetches, the dependency plugin's own included, against `maven-checksums.sha256`;
  `maven.config` turns the trusted-checksums post-processor on and makes it fail on any artifact
  the list lacks. Bookworm's Maven 3.8 cannot. After a change to a `pom.xml`, run
  `.github/scripts/test-image.sh maven-lock <name>`, which resolves the pom from nothing with the
  images' own Maven and JDK and records each artifact's SHA-256 (then remove the tools image it
  names);
- Debian packages come from the snapshot.debian.org pin (#2258), Go modules are checked against
  `go.sum`, and the downloaded binaries (the Auth Proxy, gcloud, Maven) against published checksums.

`TestTestImagesArePrebuiltAndLoaded` (test/repo) holds the jobs, the loads, the tags, the lockfiles
and the lists of tests to each other.
Each test's planned time (`scripts/compat-durations.tsv`) is the test alone.

**Refreshing the durations.** When a part comes close to 12 minutes, or a shard gains many tests,
refresh `scripts/compat-durations.tsv` from a main push run. Run
`scripts/compat-durations.sh <run-id>...`, which reads the runs' `compat-log-*` artifacts and keeps
each test's longest time, then raise that shard's count in `COMPAT_SHARD_PARTS` if its parts are
still too full. Give only runs since #2274: earlier runs time the split tests below as one.

**The LiteRT-LM image.** Building it takes 40 to 57 minutes, so no `ci.yml` job builds it. The
`localai` and `localaispeech` parts restore it from the Actions cache. On a cache miss they take
the latest release's runtime image (`ghcr.io/cloudburrow/litert-lm:<tag>`, built by `release.yml`
from the same `deploy/litert-lm`) if that directory is unchanged since the release, and on main the
first `localai` part saves it to the cache. If the directory has changed, the parts fail and name
`litert-lm-image.yml`. That workflow builds the image and saves the cache. It runs when
`deploy/litert-lm` changes on main, can be run by hand, and nothing waits on it. It may run
past 15 minutes, because no merge or release waits on it.

**The patched Spanner emulator.** Every CLI a release ships embeds CloudBurrow's build of Google's
Spanner emulator (#2029, `third_party/spanner-emulator`), hours of Bazel per architecture, so no
`ci.yml` job builds it either (#2263). The `build` job fetches the same prebuilt, pinned linux/amd64
archive the release embeds (#2336; see [The embedded Spanner emulator](#the-embedded-spanner-emulator)):
`scripts/spanner-emulator-fetch.sh`, which `release.yml`'s `spanner-emulator` jobs run too,
downloads it from the `spanner-emulator-<version>` release `third_party/spanner-emulator/prebuilt.json`
names and checks it against the pinned SHA-256 and its contents, in seconds. The job then checks it
against its `SHA256SUMS-amd64` again and runs `TestEmbeddedBuilds` with
`CLOUDBURROW_REQUIRE_SPANNER_BUILDS=amd64`, holding it to the patches checked out, before
`make build` embeds it. So every compat part's instance runs the patched emulator, and
`TestSpannerGraphOnThePatchedEmulator` runs with the rest of the Spanner suite. A pinned archive
that is missing from its release, or whose sum or contents differ from the pin, fails the `build`
job. While no build is pinned for the patches checked out (the script's status 3: an empty sum, as
before the first publish, or patches changed since the pin), the `build` job reports an error, the
CLI embeds none, and, because the compat job sets `CLOUDBURROW_REQUIRE_PATCHED_SPANNER`, that test
fails, naming the pin and `spanner-emulator-publish.yml`, instead of skipping; the rest of the run
still reports. A pull request that changes the patches therefore needs the publish run and the new
pin before its CI passes. The publish run's build jobs run the patches' C++ regression tests (the
`patch-tests` stage of `third_party/spanner-emulator/Dockerfile.tail`, the script's `-test`) on
each architecture before anything is published (#2976), so a failing patch test blocks the
release, the pin and every CLI that would embed it. No `ci.yml` job runs that stage, not even for
a pull request that changes the patches: it needs the same Bazel build first, about 90 minutes
from nothing, with no cache a job can restore (the output base is many GB in a BuildKit cache
mount), so it could never fit in 15 minutes, and such a pull request cannot pass CI without the
publish run that now tests it. The BigQuery patches' equivalent, `make bigquery-patch-tests`, fits
because it is Go with a restored build cache. There is no cache: `test/repo`'s `TestCIEmbedsThePatchedSpannerEmulator`
holds `ci.yml` and `release.yml` to the script and to no Spanner emulator cache, and
`TestSpannerEmulatorFetch` runs the script against a fake `gh` for each outcome. Outside
GitHub Actions `make build` fetches the archive itself, or fails naming the fetch command (#2392,
`make spanner-emulator`); in Actions its default is `SPANNER_EMULATOR=optional`, which embeds the
archive the job put in place and otherwise warns and builds without it, so the `build` job's own
fetch above, and the other workflows that run `make build` without the patched emulator, are
unchanged (`TestMakeBuildEnsuresTheSpannerEmulator`, `TestSpannerEmulatorEnsure`).

**The sample images.** The compat, browser and test/k8s suites deploy two helloworld-go images,
pinned by digest in `test/sampleimage`. A digest spares Knative's tag resolution, but a node's
kubelet still pulled each image from ghcr.io at test time, and a slow pull failed main run
46411429005's part 19 of 20. Every part whose instance serves Cloud Run (and `acceptance`'s) now
restores the images' archives from an Actions cache keyed by that file, and once the instance is up
runs `go run ./tools/sampleimage`, which imports them into the instance's nodes the way `up` imports
a cached node image (`internal/prefetch`; never ctr's `--digests`, whose `import-<date>` name broke
container creation) and checks each node's CRI has each digest. On a miss it pulls the image once
in the node and archives it, and the part saves the cache for the others. The browser step runs it
again with `-offline` after bringing the instance back up. It is a CI step, not `up`'s: the images
are the suites', and a developer's instance pulls them on first use as a user's would.

**Compute Engine's VM images.** Every part whose instance serves Compute Engine (`--services`
with `compute`) used to build the `debian-12` VM image on its first VM, disk or copy pod: from
snapshot.debian.org and Google's package repository, minutes of the part's 12 on a runner and many
more when those were slow. In main run 46370230558 `computevms` 1/6's first test was still running
when the job reached 15 minutes, and `served` 11/13's build failed in `apt-get` (exit 100). The
`vm-images` job now builds each public image's container image once a run, a job a family
(`go run ./tools/vmimages -families <family> -save <family>.tar`, the same build as the CLI's,
`internal/vmimages`), and those parts download the tars and set `CLOUDBURROW_VM_IMAGES` to them:
the instance loads a family's tar when a VM first needs that image, and builds it only when no tar
is there, as a developer's instance does. If `vm-images` fails, those parts fail at once, naming it,
rather than each build the images. The build retries apt's, dnf's and curl's fetches inside the
Dockerfiles, and runs `docker build` again, up to three times, when it still fails. Each attempt
is stopped after five minutes (`internal/vmimages`, `AttemptTimeout`) and run again, the whole
build is stopped at 12m30s (`-timeout 12m30s`) so it fails, saying where, inside the job's 15, and the job
streams `docker build`'s output step by step (`--progress=plain`): in main run 46394824719 the
`ubuntu-2404-lts` build printed nothing for the job's whole 15 minutes, while `debian-12` took
2m12s and `rocky-linux-9` 2m49s. It had not hung: snapshot.ubuntu.com answers a file it has not
served lately in seconds to minutes, often 5xx first, and apt fetched every Ubuntu index and
package from it one at a time (locally the old build was still in its first `apt-get install`
after 14 minutes). Now apt reads only the indexes from the snapshot and fetches the packages they
name from the live archive first, the snapshot second (apt mirror lists, checked against the
snapshot's signed indexes, so the same versions and bytes install), `guest/apt-install` runs a
failed `apt-get update` again, and apt's lists and packages are BuildKit cache mounts, so a later
attempt keeps what an earlier one fetched.

The snapshot is only the first choice for the indexes. `guest/apt-install` gives `apt-get update`
and the packages' download (`apt-get install --download-only`: a package the live archive has
superseded comes from the snapshot) 120 s in all across a build's steps (`SNAPSHOT_BUDGET`); when
they have not finished in that time, the build falls back to the distribution's live archive
(`deb.debian.org` and its `debian-security`; `archive.ubuntu.com`, `ports.ubuntu.com` for arm64)
for the rest of that build, printing `apt-install: FALLBACK to the live archive: ...` with the
reason. The live indexes' signatures are checked against the base's archive keyring, as the
snapshot's are, and their Valid-Until is checked (the snapshot's alone skip it). A fallen-back
image installs the live archive's current versions rather than `APT_SNAPSHOT`'s. In main run
47311541923 (2026-12-04) snapshot.ubuntu.com answered at 6 to 15 s a file, often 503, and the
`ubuntu-2404-lts` build's second attempt had fetched only `noble InRelease` after 272 s, while
archive.ubuntu.com answered in under a second; 120 s for the snapshot plus the fallback's update and
installs fits an attempt's five minutes.

A run builds a VM image only when what it is built from changed. The job keeps each family's
`<family>.tar` in the Actions cache under `vm-image-<family>-<os>-<arch>-<hash>`, the hash of
`internal/service/compute/images.go` (the base images' digests), `internal/service/compute/guest/**`
(the Dockerfiles with `APT_SNAPSHOT`, the Ops Agent and guest agent pins and distroless's
digest, `apt-install` and the guest scripts) and the build (`internal/vmimages/**`,
`tools/vmimages/**`): the inputs of the image's tag, `PublicImage.ImageRef`, and the build's
arguments. On a hit the job uploads the cached tar as the run's `vm-image-<family>` artifact and
sets up no Go, builds nothing and reaches no mirror. In main run 47303490173 snapshot.ubuntu.com
answered 503 and took 10 to 20 s an index; each of `ubuntu-2404-lts`'s three four-minute
attempts spent about 2m30s in `apt-get update` and was stopped, and about 100 compat jobs that load
the images failed with it. Only exact keys are restored, as another key's tar holds another
image, and only main saves (below). `rocky-linux-9` installs from Rocky's live repositories, not
a snapshot, so its cached image keeps the package versions of the main run that built it until an
input changes. `TestVMImagesAreCachedByTheirInputs` holds the key to the files `ImageRef` and the
build read.

**Tests split to fit.** Five single tests took longer than a part may. Each is now several
top-level tests that keep every check it made, and each part's share is in
`scripts/compat-durations.tsv`, from run 46208758112, the first in parts.

| Was | Seconds | Now |
|---|---|---|
| `TestByocFirstRunWalkThrough` (remotehosts) | 975 | `TestByocFirstRunWalkThrough`, `TestByocWalkThroughMovesAcrossClouds`, `TestByocWalkThroughCarriesAServiceAcrossClouds`, `TestByocWalkThroughOnTheAzureVM` |
| `TestSpeechDiarization2131` (localaispeech) | 646 to 862 | the same, plus `...PerChannelAndBatch` and `...V1` |
| `TestSpeechRecognitionFeatures1799` (localaispeech) | 621 to 813 | the same, plus `...Languages`, `...AMR` and `...Denoise` |
| `TestGKERollbackSafeUpgrade` (gkeupgrade) | 546 to 563 | the same, plus `TestGKERollbackSafeUpgradeComplete` |
| `TestGKERollbackSafeUpgrade` (gkeupgrade), again | 544 to 600 | the same, plus `TestGKERollbackSafeUpgradeRollback` (and a rollback-safe step one restarts the control plane once less, and a step one again after a rollback copies no images) |
| `TestFirestoreCompactsItsVersionsBeforeTheHeapFills` (emulators) | 301 to 540 | the same, writing one and a half heaps rather than two |
| `TestBigQueryMLTranscribe` (localaispeech) | 513 to 532 | the same, plus `TestBigQueryMLTranscribeChannelsAndNormalization` |
| `TestBigQueryMLTranscribeLongAndAMR` (localaispeech) | 467 to 496 | `TestBigQueryMLTranscribeAMR`, `TestBigQueryMLTranscribeLongMP3`, `TestBigQueryMLTranscribeStereoMP3` |
| `TestSpeechBatchRecognize` (localaispeech) | 303 to 487 | the same, plus `TestSpeechBatchRecognizeModels` |
| `TestComputeDiskEncryptionAndInstancePoliciesThroughTheGoClient` (computevms) | 412 to more than 527 | `TestComputeDiskCMEKSealedAndKeyStateThroughTheGoClient`, `TestComputeDiskCSEKStartWithEncryptionKeyThroughTheGoClient`, `TestComputeDiskAsyncReplicationThroughTheGoClient`, `TestComputePlacementPoliciesThroughTheGoClient`, `TestComputeInstanceScheduleStartsTheVMThroughTheGoClient`, a VM each |

The walk-through's three tests each run on an instance of their own (`remote-compute-shard.sh
walkthrough <dir> <cli> <log> <test>`), each with two moves of the instance between machines:

- The first moves the instance onto the AWS VM and back.
- The second moves it onto the AWS VM and then to the Azure VM.
- The third moves it onto the Azure VM and back.

Moving across clouds needs the instance on one VM first, so no test can make fewer than two moves.
Each test logs a line at each step (`walk-through <step> at <time>`), and one at each step of a
move as the move's `move.json` records it (`walk-through move to <VM>: <step> at <time> of the
move`), shown in the job's log as it runs, so even a cancelled part shows the step it reached and
where a move's time went. `byocfakes` is built once, in `test-binaries`.

A phase's test timeout is taken once its instance is up: ci.yml passes the part's deadline
(`WALK_DEADLINE`), and the script gives the test what is left of it then, less 60 s for the
phase's egress checks and cleanup (`walk_timeout`; they took 24 s in main run 49123174743, a
failure's artifacts included, where 90 s left the move to the Azure VM 4 s short). Taken before the phase's prefetch, `up` and
sample images (2 to 3 minutes), as `WALK_TIMEOUT=$(left)` was, the test's own failure, which
names the move's steps, came after the step's deadline, and the watchdog stopped the phase
instead (main run 49089741994, remotehosts 2/6 to 4/6).

A walk-through part plans its whole phase, not its test alone: `compat_part_seconds` counts each
walk-through test's row plus `COMPAT_WALK_PHASE_SECONDS` (190 s), the stand-ins, `byocfakes`,
prefetch, `up`, the sample images and the egress checks and cleanup, which took 144 to 187 s
beside the test in 19 phases of main runs 49527542965 to 49923569636 (381 to 567 s in all). ci.yml
also gives each phase its test's row (`WALK_TEST_SECONDS`, `compat_test_seconds`): the script
starts the test only by the deadline less 60 s less those seconds (`walk_start_by`), `up` waits
for readiness no longer than that (its `--detach-timeout`), and a phase past it starts no test,
cleans up and exits 3, which ci.yml turns into the part's refusal (below). Each step's time is in
the job's log (`== walk-through <test>: <step> in <n> s`), and the phase's `walk-prefetch.log`,
`walk-up.log`, `walk-block.log`, `fakes.log` and its instance's `up.log` are kept in the part's
`walk-logs` even when the watchdog stops the step. Main run 49923569636's remotehosts 6/6
(#3048) ran on a runner that downloaded at 9 MB/s rather than 105: setup took 300 s, the
stand-ins and prefetch 258 s (13 to 21 s on a typical runner) and its kind node's `docker run`
over 3 minutes, and the part, planned at its test's 378 s with 480 s left, ran into the step's
deadline before its test began. Planned at 568 s, it is refused at setup and retried.

The walk-through instance's offline cache is the shard's `instance-images` copy less the console
terminal's image (`walk_cache`, hard links to the rest). `up` imports that image, about 1 GB
compressed and 4 GB in the node, in the background whenever its cache has it, and every move
then carried it with the node's `/var`: with it the first move took 4.5 to 7.5 minutes against 3
before #2641 put the phases on the shared cache, and remotehosts 2/6 to 4/6 ran out of their
parts' time in every main run from 49052439799 to 49089741994. The walk-through never opens the
terminal, and without the image cached `up` does not pull it, as for a user who never prefetched
it.

`cmd/cloudburrow` is also split for `-race`. It imports every service, so compiling it under
`-race` was 12.8 of its part's 13 minutes. `race-binaries` compiles its race test binary once per
platform (`go test -c -race`). `unit-cli` runs that binary in two halves, `cli-1` and `cli-2`,
which split its tests by a hash of their names.

That compile fits in 15 minutes from a cold build cache, with no cache restored. Cold on
macos-latest it ran past 12 minutes (run 46267197759) and past 14 (run 46219642980). About 63% of
it is the packages outside this module (449 of 710 CPU seconds, cold, on an M-series Mac).
`race-warm` compiles those in three jobs a platform, the groups `scripts/race-warm.sh` chooses:
each dependency module goes to the group whose closure it adds the fewest Go files to, so each
group is 218 to 256 of those 449 seconds. Each job packs its build cache as an artifact.
`race-binaries` merges the three, and compiles only this module's packages and links, 259 CPU
seconds with the merged cache (261 after a single cold build of them all). Go's build cache is content-addressed, so
the merge needs no more than extracting each into one directory. Neither job uses `actions/cache`:
the repository's 10 GB of caches is full, and a cache per group would evict the others.
`test/repo`'s `TestRaceWarmGroupsCoverEveryDependencyOnce` checks that every dependency package
is in exactly one group, and that the workflow's part count matches the script's.

On macos-latest `race-binaries` still ran 5.2 to 15.6 minutes in the main runs of 2026-12-06
(cancelled at 15 in run 47643502032), its `go test -c` up to 771 s, as fast and slow runners
came (#2621), and 299 to 742 s with the same inputs after a `race-warm-mod` job had compiled this
module's packages for it (#2730). So macOS's rows of `race-warm` and `race-binaries` run on
ubuntu-latest, cross-compiling for darwin/arm64 (`GOOS`, `GOARCH` and `CGO_ENABLED` from the
row), where the whole of `go test -c` took 159 to 226 s from `race-warm`'s caches. On macOS
`-race` needs no cgo (Go 1.20), so that build is `CGO_ENABLED=0`, as release.yml builds the
darwin CLI. `unit-cli`'s macOS rows still run the binary on macos-latest.
`TestMacOSRaceBinaryIsCrossBuiltOnLinux` keeps it so. And every row links without DWARF
(`-ldflags=-w`): the link was 46 of those seconds with it and 11 without. The race detector's
reports, panics and `runtime.Caller` read the pclntab and the symbol table, which stay.

**The embedded binaries, once a run.** `make build` and `make build-onnx` each built the storage server and logging agent the CLI
embeds, for amd64 and arm64: 290 of the `build` job's 415 to 677 s of `make`, and of
`build-onnx`'s 677 (main run 47766943133), the same binaries in three jobs (#2730). The
`embedded` job builds them once a run, one job an architecture (`make storage-binaries
logging-agent-binaries EMBEDDED_ARCHES=<arch>`). `build` and `build-onnx` do not wait for it in
`needs:`: they start beside it, compile every other package the CLI needs into Go's build cache
(`make cli-deps` and `make onnx-deps`: `scripts/cli-deps.sh` lists all but
`internal/storageimage`, `internal/logagentimage` and their importers), then wait for its
artifacts (`.github/scripts/wait-artifact.sh`, until 7 minutes into the job), so what is left is
those few packages, `cmd/cloudburrow` and the link. If the artifacts are not there by then (the
job queued, or failed), the job builds them itself, which still ends inside its 15 minutes.
`build-macos` needs the `embedded` job and takes them as it took the Linux build's.
`TestBuildJobsCompileBesideTheEmbeddedJob` checks the list and the wiring.

`build-macos`'s `make build` is warmed the same way. It compiled in 2.7 minutes when setup-go
restored a build cache that held its dependencies (run 46636109120), 8 to 12 minutes when that
cache held other jobs' builds, and past the job's 15 minutes when it held nothing (run
46597544467). setup-go's cache is shared by every macOS job and saved by whichever ends first, so
what it restores varies from run to run. `build-warm-macos` compiles the same three groups
without `-race`, as `make build` compiles them (`go build -trimpath`), beside the Linux `build`
that `build-macos` waits for. `build-macos` uses no setup-go cache: it merges their three caches
and compiles only this module's packages and links (33 of the 83 seconds of a cold build on an
M-series Mac).

`make vet` on macos-latest is split the same way. In `check` it took 5.6 to 14.8 minutes there
(main runs 46582854699 and 46627694866), against 5 to 9.3 on ubuntu-latest. Cold, two thirds of it
is compiling the packages outside this module whose export data `go vet` needs (450 of 670 CPU
seconds on an M-series Mac). `vet-warm` compiles those, without `-race`, as `go vet` compiles
them, in three macOS jobs: `scripts/race-warm.sh vet-pkgs <i>` groups the dependencies of `./...`
and its tests as `pkgs` groups `cmd/cloudburrow`'s, 230 to 265 CPU seconds a group. The `vet` job
merges their caches and runs `make vet`, which then compiles only this module's packages and 19
of the standard library's (250 CPU seconds); no package outside the module is compiled again
(checked with `go vet -x`). Every package is still vetted, with every analyzer. `check` skips
`make vet` on macOS only; Linux vets in `check`, inside 10 minutes. Both jobs run on pushes only,
as `check`'s macOS row does. `TestVetWarmGroupsCoverEveryDependencyOnce` checks the groups and
the jobs.

**One Go patch release for a warm cache and its consumer** (#3098). Go's build cache is keyed on
the exact compiler, so a cache built by go1.27.4 is a total miss for go1.27.5. With `go-version:
"1.27"` and `check-latest: false` setup-go took whatever 1.27 the runner image held, and a new
image reaches a runner fleet over days. In main run 50020775565 the three `build-warm-macos` jobs
got go1.27.4 and `build-macos` go1.27.5: its `make build` compiled everything cold and ran out its
15 minutes (13 minutes of `go build`, cancelled). It took 277 to 306 s in the runs where all four
had one patch, and 407 to 427 s where one or two of the three caches matched (49956227427,
49995044167). `vet-warm`/`vet` (493 s against 221 to 369) and `race-warm`/`race-binaries` mixed
patches the same way, on macOS and Ubuntu images alike. Now `vet-warm`, `race-warm` and
`build-warm-macos` set up the newest patch (`check-latest: true`) and upload the `go env
GOVERSION` they built with beside their cache; `vet`, `race-binaries` and `build-macos` download
those first and set up exactly the one part 1 recorded. A cache built by another Go (a Go release
between the warm jobs) is left out with a warning rather than merged. No job runs before the warm
jobs: macOS runners go to jobs in the order they are queued, and a version-picking job in front
put them behind the run's macOS unit jobs. `TestWarmCacheJobsShareOneGoPatch` checks the wiring.
**The Cloud SQL ephemeral nightly, in parts too** (#2276). `nightly-sql-ephemeral.yml` follows the
same rule: its five shard jobs took 44 to 167 minutes (nightly run 46162008268), and the dataflow
one reached go test's 120-minute deadline. It builds the CLI and the test binaries once (`build`,
`test-binaries`), and its `matrix` job writes each part job's matrix with `compat_matrix`:

- `sql`, `sqlreplicas` and `alloydb` are split as `ci.yml` splits them (`COMPAT_SHARD_PARTS`), each
  part on an ephemeral instance. Their browser tests stay `ci.yml`'s.
- `spark` and `dataflow` are split into the parts `COMPAT_NIGHTLY_SHARD_PARTS` gives, by their
  rows in `scripts/compat-durations.tsv`. The spark shard's HDFS restart and its DOCKER refusal on
  an instance without `--allow-unconfined-containers` are steps of their own (`SHARD_STEPS`), each
  given a part as a test is; their tests (`STEP_TESTS`) are in no part's suite.
- What the instance builds on a test's first use is built once, in jobs of its own, with
  `tools/prebuild`, as that first use builds it. It is cached keyed by its pins and handed to the
  parts as an artifact:
  - Google's Dataflow templates: the `dataflow-templates` jobs build Google's DataflowTemplates with
    Maven, one job per module (`beamrun.ProvidedModules`). They are cached by the pins and Maven
    commands in `internal/beamrun/provided.go`, plus `yaml.go` for the python module. The dataflow
    parts that launch one (`COMPAT_DATAFLOW_TEMPLATE_TESTS`) fetch only the builds of the modules
    their tests launch templates from (`scripts/compat-dataflow-modules.tsv`, generated from the
    tests' sources and checked by `test/repo`; `compat_dataflow_modules`), with
    `.github/scripts/dataflow-part-templates.sh`, in the background while the instance starts, into
    its state directory, and wait for them before the tests. Every part used to download and unpack
    all 22 modules' builds (23.7 GB) before `up`: 4 to 6 minutes of its 13 in run 49036253171,
    where 41 of 43 dataflow parts ran out of time (#2276). A part's one to three modules are 1 to
    3 GB. A part whose instance builds a module anyway fails with an error naming it. A module's cold build is longer than a job may take: v1's ran past 15 minutes, and a
    v2 module's took 8.7 to 15, mostly Maven's downloads, one at a time (`sourcedb-to-spanner`'s
    735 s cold build took 190 s with its libraries in place). So:
    - Maven's resolver fetches 16 at a time (`mavenParallel` in `provided.go`: the dependency graph
      breadth-first, artifacts and metadata). On a Mac, `googlecloud-to-googlecloud`'s cold build
      took 593 s against 823 s, and 119 s with its libraries in place.
    - Each module is built in three stages, one job per module each: `dataflow-templates-1` and
      `-2` stop Maven after 6 minutes (`tools/prebuild dataflow-templates -for 6m`), keeping what
      it fetched, and `dataflow-templates` finishes the build. Each stage hands the next what it
      added, the libraries and the build if it finished, as a `dataflow-stage-N-SLUG` artifact of
      the run (`.github/scripts/dataflow-stage.sh`). They are not kept in actions/cache: its 10 GB
      kept a night's builds for a few hours, and would evict a module's 1 to 1.5 GB of libraries
      between stages. A stage does nothing when the build is cached.
    - Each stage is held to 10 minutes (`scripts/ci-job-budgets.tsv`). Maven's own `go-offline`
      (`tools/prebuild dataflow-libraries`, the earlier fetch stages) is no longer used: it fetched
      about twice what the build reads, no faster (still unfinished after 11 minutes on a Mac).
  - The RANGER component's Admin image: `ranger-image` builds it from Apache Ranger's source and
    caches it by its build context (`internal/sparkproc/ranger`). The spark parts that run a Ranger
    test load it. As the vm-images builds (#2327, #2338), its apt packages come from the live
    Ubuntu archive with the pinned snapshot's indexes, apt and Maven fetch from BuildKit cache
    mounts, and `tools/prebuild ranger -timeout 12m` streams `docker build --progress=plain`,
    stopping each attempt after `sparkproc.RangerAttemptTimeout` and retrying, so a stalled build
    fails, saying where, inside the job's 15 minutes.
  - The Spark runner's jars from Maven Central (Google's BigQuery connector for each Spark, the
    Spark Connect server, Google's Cloud Storage connector, the Delta Lake, Iceberg and Hudi jars):
    `spark-jars` fetches them once from `dependencies.json`'s pins, into the CLI's layout under
    `<state-dir>/models/spark`, and caches them by those pins. Every spark part unpacks them there, so
    no part asks Maven Central; when each part fetched its own, the parts starting together drew
    `429 Too Many Requests` (#2254). A part whose instance fetched a jar from Maven Central anyway
    names it in a warning.
- Each part's `go test` gets what is left of 13 minutes from the moment its tests were chosen.
  A part spends about 3.5 minutes before its tests (the dataflow parts about 5, the templates'
  builds and the tools image fetched and built while the instance starts), so the part counts leave about 6 minutes of tests each: 40 dataflow parts of
  about 358 s, each held to 12 minutes (`scripts/ci-job-budgets.tsv`). The runners' disk is not cleared: a part's images fit the 81 GB free.
- The CLI asks Maven Central again, after `Retry-After` or a doubling wait, while it answers
  `429 Too Many Requests` (or 502, 503, 504), as it did to the parallel spark parts.
  Every test of a spark or dataflow part must pass, not skip, as the single jobs required.
- `nightly-coverage` checks the logs: every part left one, ran the split `compat_part_items` gives,
  reached each of its tests and none beyond them, and no test ran in two parts of a shard. Every
  `COMPAT_SPARK_TESTS` and `COMPAT_DATAFLOW_TESTS` test and every spark console test passed in some
  part, as did the tests #1740 fixed. `job-durations` runs `scripts/ci-job-durations.sh` on the
  run, as `ci-green` does, with `scripts/ci-job-budgets.tsv`'s budgets: a job whose name a line
  matches fails past that line's minutes, which may only be fewer than 15.

`scripts/compat-durations.sh` reads a nightly run's spark and dataflow logs too, and leaves out its
ephemeral sql parts' logs. It keeps the rows of shards that the runs it is given have no logs for,
so a `ci.yml` run and a nightly run can each refresh their own shards.

Outside `ci.yml`, the same limit holds wherever a job can be split safely. `functions.yml` builds
the CLI and `compat.test` once (with the tools shim and sink, `CLOUDBURROW_TEST_TOOLS_PREBUILT`)
and runs the Functions tests in parts, each on an instance of its own; its `parts` job fails
unless every selected test is in exactly one part (it was one job of 35 to 75 minutes).
`upgrade.yml` builds the emulator and the CLI in jobs of their own before the test's job (it was
one job of 12 to 21 minutes), and `onnx.yml` builds, vets and tests in three jobs (it was one of
12 to 20). `nightly-sql-ephemeral.yml`'s parts also take the prebuilt tools shim and sink.

`offline.yml`, `footprint.yml` and `arm64.yml` build what their tests run in jobs of their own,
and each has a `durations` job that runs `scripts/ci-job-durations.sh` on its run, as `ci-green`
does (`TestNightlyJobsTimeOutWithin15Minutes`):

- **`offline.yml`** was two jobs: `offline` took 13 to 15.5 minutes, 4.8 of them compiling
  `cmd/cloudburrow`'s integration tests and 3 to 4.4 the storage server, and `egress` 22 to 26,
  7.4 compiling the tests, 4.5 to 11 the embedded binaries and the guarded CLI's build inside
  the test (run 46459807515). As `cli-integration.yml` does, `storage-server` and
  `bigquery-emulator` build the embedded binaries, `test-binary` compiles `cloudburrow.test`
  once for both tests, `cli` builds the CLI the offline test runs (`CLOUDBURROW_TEST_CLI`), and
  `egress-cli` builds the guarded CLI the egress test runs (`CLOUDBURROW_TEST_EGRESS_CLI`). The
  guard is a file of its own now, `cmd/cloudburrow/testdata/egressguard`, so `egress-cli`
  overlays the same source into `net` with `go build -overlay` without compiling the tests. The
  test refuses a CLI whose symbols lack the guard's `net.errCloudBurrowEgress`, and still builds
  its probe with the same overlay to show the guard is in force. The two test jobs run the
  binaries from `cmd/cloudburrow` under `-test.timeout 12m`, with no Go build but the probe's
  (`TestOfflineWorkflowRunsPrebuiltBinaries`). The tests themselves took 4.1 and about 6.5
  minutes.
  Its `functions` job (#2759) deploys Go, Node.js and Python functions built from source on the
  runner's amd64 kind nodes under `up --offline`, which the maintainers' arm64 hosts cannot run
  (Google's builder makes linux/amd64 images only). It runs `compat-binary`'s `compat.test` and
  `cli`'s CLI: `prefetch --on-demand=buildpacks` for storage and Cloud Run, then `up --offline`
  behind `scripts/kind-egress-block.sh` with no image cache of the block's own, then
  `TestFunctionsSubmitBuildRuntimes2696`'s `go`, `nodejs` and `python` subtests, in two parts (`go`;
  `nodejs` and `python`), each with its own prefetch and `up`: in one job a slow runner ran out of
  time in the last build (run 51990955318). It fails unless all three pass deployed, the block's check has no GOOGLE, BLOCKED, LOCALNAME or UNPREFETCHED line
  and no registry.k8s.io, and Docker's image events from `up` on show no pull but the built images' from the build's
  registry on `127.0.0.1` (`TestOfflineWorkflowDeploysFunctionsOnAMD64_2759`). The `nodejs` source has no start
  script, so Google's Node.js buildpack starts it with `node index.js`. With a start script the
  buildpack runs `npm run start`, and npm's update check then looks up registry.npmjs.org from the
  function's pod, which the block refuses (run 49235961955). That path is the
  `nodejs-npm-start` subtest, which `functions.yml` runs online and this job leaves out.
- **`footprint.yml`** was one `make footprint` of 18 to 26 minutes, 13 of them `make build` with
  the BigQuery emulator built from source, and about 7 the measurements (run 46546510527). The
  emulator (from `ci.yml`'s cache) and `make build` are jobs of their own, as in `upgrade.yml`.
  The `footprint` job runs `scripts/footprint.sh`, what `make footprint` runs after `make build`,
  on their CLI. Both profiles stay on one runner, so their numbers stay comparable.
- **`arm64.yml`**'s `cluster` job took 12 to 14 minutes, 7 of them `make build` and 4 compiling
  `compat.test` (run 46453118238). `check`'s `build` part moved into a `build` job of its own
  (still `make build` and the arm64 check), which uploads the CLI. `compat-binary` compiles
  `compat.test` beside it. `cluster` runs both, through `.github/scripts/test-bin.sh`, and
  requires every listed test to pass, as before. It takes about 3 minutes.

What still runs longer, and why it is not split: `spanner-emulator-publish.yml`'s Spanner
emulator build jobs (one Bazel build of Google's sources a platform, 1.5 to 3.5 hours) and its
test jobs, which run the patches' C++ regression tests beside them, each a Bazel build of the test
binaries of its own (#2976; separate jobs since #2994, when the arm64 build and tests together ran
past 6 hours), each job's `timeout-minutes: 360`, and
`release.yml`'s LiteRT-LM build, runtime images and `verify` (`make check` whole) take far longer,
as does `litert-lm-image.yml`, which builds the same image for CI's cache; `release.yml`'s
`require-ci-green` only waits for `ci.yml`'s run, and `sign-macos` waits on Apple's notary
service. No merge waits on any of them.

### Main runs finish

A push to `main` never cancels `ci.yml`'s main run in progress (#2620): its concurrency group is one
per ref, with `cancel-in-progress` true for every ref but `refs/heads/main`. A main run takes about
90 minutes and landings merge faster, so with cancelling on every ref six of the eleven main runs
of 2026-12-13 ended cancelled, each when the next push started (main run 49135698956's last 45
compat parts all stopped at 18:09:36, when 49145002818 began), and none could count towards
#2620's three first-attempt-green runs. GitHub keeps the newest pending main run, which tests
every commit before it too, as `cli-integration.yml` does. Pull requests and merge groups still
cancel their superseded runs. The compat parts' egress check runs only when the block's step ran,
so a part stopped before it shows its cause, not a second "no state" failure
(`TestMainPushRunsAreNeverCancelled2620`, `TestEgressCheckRunsOnlyAfterTheBlockStarted2620`).

Setup is the other thing a slow runner takes from a part's tests: a part's tests and its
instance's start must fit in what is left of 13 minutes from the job's first step
(`JOB_DEADLINE`), and the run shard's setup took up to 291 s and its `up` up to 4m40s in the main
runs of 2026-12-13. The heaviest pieces now run side by side: the Cloud SQL ML images, nine
versions in a run part (70 s one at a time on a typical runner, up to 122 s), are fetched and
loaded three at a time (`TestCloudSQLMLImagesLoadSideBySide2620`), and `up` loads the offline
cache's host images and imports its node images three at a time (`offline-cache-host` and
`offline-cache-nodes`, 1m11s and 1m45s of run 4/22's 4m40s in main run 49123174743). A part
that setup still leaves too little time fails as "setup ran long", before its tests start or
once the instance is up, never as a go test timeout in whichever test was running (#2842). The
second gate counts every test still to run on the part's instance, its browser and walk-through
tests as well as its compat tests (`compat_part_tests`): counting the compat tests alone let main
run 49268166348's run 21/29 start them with 309 s left for 297 s, and its 53 s browser test then
had 38 s (`TestCompatInstanceGateCountsBrowserTests`).

### Parts refused at setup

A slow runner's network and disk, not the code, are what make a part refuse its tests: in main runs
204, 211, 212 and 215 a part's artifact downloads, Go module restore, Cloud SQL ML image loads or
`up`'s cluster create took 185 to 369 s of setup (under 36 s each step on a typical runner), and
each run failed only on those parts (#2902). So such a part is retried once, automatically, on a
new runner, in the same workflow run:

1. Both "setup ran long" gates (`Check the time setup left`, before the instance starts, and the
   one in the suite step once `up` is ready), and a walk-through phase that could not start its
   test in time (exit 3, above), call `scripts/compat-refusal.sh refuse`. If no test
   of the job has started (no `=== RUN` or `--- PASS/FAIL/SKIP` line in the workspace's `*.log`,
   so a `remotehosts` part whose stand-in tests ran is never retried) and the job is not already
   the retry, it writes `compat-refused.tsv` (shard, part, parts, setup seconds and the gate's
   message), sets `COMPAT_REFUSED=1`, prints a `::warning` with the setup time and slow downloads,
   and the step passes. The part's test steps then skip; its logs, its refusal and its diagnostics
   (`up.log`) upload, and a `compat-refused-<shard>-<part>` artifact asks for the retry. Otherwise
   the gate fails the part as before.
2. `compat-refused` ("compat parts refused at setup") needs both compat jobs, downloads only the
   `compat-refused-*` artifacts, and writes `compat-retry`'s matrix, each part's entry with
   `retry: "-retry"`, warning once a part. With none refused it downloads nothing, and
   `compat-retry` is skipped.
3. `compat-retry` ("official SDK compatibility retry (<shard> <part>/<parts>)") runs each of those
   parts with the compat job's steps, environment and 15 minutes, by YAML alias. `COMPAT_RETRY`
   (from `matrix.retry`) makes a second refusal fail the part, and its artifacts are named
   `compat-log-<shard>-<part>-retry`, `compat-diagnostics-…-retry` and
   `browser-screenshots-…-retry`.
4. `every compat test ran in a shard` needs `compat-retry` too. A part whose log holds a refusal,
   and no test line, counts by its `-retry` log instead: it fails if the retry left no log, or did
   not reach every test of the part; a refusal beside a test line fails it too. `ci-green` needs
   `compat-refused` and `compat-retry`, so a failed retry fails the run.

A setup download that fails is retried the same way (#3364): main run 51009628246's run 4/31 ran
out of setup's deadline on one range of `compat-tools-image`, its next download then had no time
left, the step failed, and the part's 92 tests ran nowhere. `fetch-artifact.sh` notes each
artifact of the run it could not list or download (an API call, a range or a digest that failed, or
setup's deadline that ran out; not one that does not exist, nor an optional download such as the
instance images or the tools image) in `$FETCH_ARTIFACT_FAILED`, and each setup step that downloads
a required artifact (the CLI and test binaries, the VM images, the generation model, the stand-in
binaries, the AlloyDB and Cloud SQL ML images, the test images) ends a failed download with
`scripts/compat-refusal.sh download-failed`, which refuses as the gates do, naming the downloads,
when there is such a note, and otherwise fails the step. Every later setup step has
`env.COMPAT_REFUSED != '1'` in its `if:`, so a refused part skips the rest of its setup and passes;
the retry and coverage then go as above.

Nothing else is retried: not a part in which any test started, ran or failed, nor a part refused
again in its retry, nor any other failure. For #2620's count, a main run whose only refused parts
passed on their retry counts as green on its first attempt: its run attempt is 1, every job passed,
and no test ran a second time after a failure, since a refused part ran none. The retry adds a
part's 15 minutes to such a run's wall time; a refused part's job shows green with its warning, and
`compat-refused`'s warnings list every retried part, so slow runners stay visible.
`TestCompatRetryTakesOnlyRefusedParts2902` and `TestCompatRefusalScript2902` (test/repo) keep the
jobs and the script to this.

### The Actions cache budget

A repository's Actions caches share 10 GB, and past it GitHub evicts the least recently used. On
2026-12-01 9.6 GB were held, 5.6 GB of them setup-go's six caches. setup-go saved 0.4 to 1.6 GB
of module and build cache for each ref, OS and Go version, from whichever job of any workflow
finished first (main's Linux one was the `modules` job's), and a landing branch whose `go.sum`
changed saved another 2.6 GB of its own. That evicted the local AI generation model (2.1 GB), the LiteRT-LM
image, the instance's models and ISO's conformance files, and the `localai` and `localaispeech`
parts then fetched the model from Hugging Face inside their deadline and timed out (main run
46564651587, Landing 173 run 46579391478). So:

- **One Go cache.** Every `setup-go` in every workflow has `cache: false`. Each job that used it
  restores `~/go/pkg/mod/cache/download` instead (`go-mod-<hash of go.sum>`, else the newest
  `go-mod-` entry): the module zips, about 0.6 GB, which `go` checks against `go.sum` as it
  extracts them. Only `ci.yml`'s `check` job (ubuntu-latest, Go 1.27) saves it, on main, after
  `make vet` has fetched every module a package imports. The build cache is not kept: what
  setup-go restored was mostly the `modules` job's, which compiles little of the repository, so
  the jobs were already sized for a cold build.
- **Saved from main, restored everywhere.** Every cache of 100 MB or more is saved only by
  main's runs (`github.ref == 'refs/heads/main'`), under keys of their pins, and restored on every
  ref: a run on another branch reads main's. A landing or pull request never saves a copy of its
  own; the BigQuery emulator's patch-test caches, which a landing branch's push saved too (0.8
  GB), are now saved from main alone. Only the emulator binaries (90 MB), the sample images and
  ISO's files are still saved by a branch that changes their inputs.
- **The on-demand node images.** Each `node-images` group's Docker Hub images are cached, keyed
  by their pins (`node-images-v1-<group>-<os>-<arch>-<sha256 of tools/sampleimage -on-demand
  <group> -registry docker.io -list>`, `.github/actions/node-images`): main run 47412096122's
  postgres group got Docker Hub's anonymous `toomanyrequests`. A hit pulls none of them; a miss
  restores the group's newest older entry, `-prune`s the images no longer pinned and pulls only
  the new pins; only ci.yml on main saves. The other registries' images (registry.k8s.io's,
  ghcr.io's: the whole `gke` group, llama.cpp and Text Embeddings Inference in `modelgarden`,
  the NFS server in `workloads`, about 0.75 GB) have no room here; they were pulled every run, in
  a throwaway kind cluster whose node image kind pulled from Docker Hub too (#3244). A group
  with any is now carried whole from main run to main run as an artifact,
  `node-images-main-<group>-<os>-<arch>-<sha256 of tools/sampleimage -on-demand <group> -list>`
  (every registry's pins), kept four days: the action fetches it first
  (`fetch-artifact.sh --from-main`) and, on main, uploads it when it found none. A hit pulls
  nothing and starts no cluster. TestNodeImagesAreCachedByTheirPins holds the action to this.
- **The nightly saves nothing.** `nightly-sql-ephemeral.yml` restores ci.yml's caches (the
  emulator binaries, Go's module downloads, Compute Engine's VM images) and saves none. Its own builds, the Dataflow
  templates (1 to 1.8 GB a module, 22 modules), the Ranger Admin image (0.6 GB) and the Spark
  jars (0.6 GB), held 7 GB of the 10 on 2026-12-05 and evicted main's VM and node images. They
  now go from night to night as artifacts named by their pins (`dataflow-templates-<module>-<pins>`,
  `dataproc-ranger-<hash>`, `spark-jars-<hash>`), kept four days: each job first fetches the newest
  one an earlier run on main uploaded (`.github/scripts/fetch-artifact.sh --from-main`) and builds
  only when there is none. Artifacts do not count against the cache's 10 GB.
- **No setup-go cache anywhere.** The AlloyDB actions and the nightly's jobs had `setup-go`'s
  own cache on, which saved `setup-go-*` entries of their own; every `setup-go` now has
  `cache: false`.
- **The budget.** What main keeps at once, measured with
  `gh cache list -R cloudburrow/cloudburrow --limit 200 --json key,sizeInBytes,ref` on
  2026-12-05 and rounded up, leaving 1.4 GB of GitHub's 10 GB free: room for one key's new entry
  while its old one, no longer restored, waits to be evicted (the generation model, the largest,
  changes only with its pins). TestActionsCacheBudget fails when any workflow or action saves a
  cache this table lacks, when the total leaves less than that, when a cache of 100 MB or more is
  saved from another ref than main, or when the nightly saves one.

| Cache (key prefix) | Saved by | Size (MB) |
|---|---|---|
| `localai-models-` | ci.yml `localai-models` (the generation model) | 2250 |
| `node-images-v1-mysql-` | `.github/actions/node-images` (MySQL 5.6 to 8.0, XtraBackup) | 1300 |
| `vm-image-` | ci.yml `vm-images` (rocky-linux-9 400, debian-12 340, ubuntu-2404-lts 230) | 970 |
| `node-images-v1-postgres-` | `.github/actions/node-images` (PostgreSQL 9.6 to 18) | 850 |
| `localai-instance-models-` | ci.yml `compat` (localai 1) | 800 |
| `bigquery-emulator-tests-` | ci.yml `bigquery-emulator-patches` (Go's caches) | 800 |
| `go-mod-` | ci.yml `check` (Go's module downloads) | 600 |
| `node-images-v1-managedkafka-` | `.github/actions/node-images` (Kafka brokers) | 240 |
| `osv-scanner-` | ci.yml `compat` (run 1) | 220 |
| `node-images-v1-memorystore-` | `.github/actions/node-images` (Redis, Valkey) | 110 |
| `litert-lm-` | litert-lm-image.yml, ci.yml `compat` | 90 |
| `bigquery-emulator-` | ci.yml `bigquery-emulator`, functions.yml, upgrade.yml | 90 |
| `alloydb-rdkit-` | `.github/actions/alloydb-rdkit` | 80 |
| `node-images-v1-modelgarden-` | `.github/actions/node-images` (python:3.11-slim) | 60 |
| `node-images-v1-workloads-` | `.github/actions/node-images` (the pipeline task's python) | 30 |
| `sample-image-` | ci.yml `compat` | 30 |
| `iso-14496-26-ed2-` | ci.yml `unit`, `compat` (localai 1) | 5 |
| **Total** | | **8525** |

### Artifacts in parallel ranges

A compat part downloads its artifacts (the CLI, the test binaries, the VM images, the shard's
instance images, the generation model, the stand-in binaries, and kindblock's on-demand
`node-images-<group>`) with `.github/scripts/fetch-artifact.sh`, not `actions/download-artifact`.
The script asks for each artifact's signed blob URL (of the Actions results service, as
`download-artifact` does: "Artifacts without the REST API") and fetches it in HTTP ranges, 16 at
once, then checks the zip against the service's digest and extracts it. The artifact store's rate is
per stream: with 60 jobs at once (PR #2456's run 47197909045), `download-artifact`'s one stream ran
at 3 to 16 MB/s, and a 2 GB `instance-images-storage` took 146 to 619 s. In the same jobs,
`actions/cache`'s segmented restores ran at 63 to 265 MB/s, and eight ranges of one artifact moved
5.8 times one stream's bytes in the same 15 s. The Actions cache itself is no home for the instance
images: the shards' copies are 1.5 to 2.8 GB each, past its 10 GB.

A plain name is asked of the API by name. A glob (`vm-image-*`, `alloydb-images-*`) reads the
run's whole artifact list, which the API pages by offset, newest first, while the run's other jobs
add and delete artifacts: a row deleted ahead of a page boundary moves the next page's first row
onto the page already read. Main's run 47571039571 lost `alloydb-images-16` that way, and the glob
fetched four of five and exited 0. A pass can also look whole when a row moved: the list is ordered
by id, and an artifact's id does not follow its upload, so an `overwrite: true` upload deletes a row
already read and adds its new copy to a page not yet read; the count holds and the row that moved
back over the boundary is missed. Main's run 47749768980 lost `vm-image-debian-12` that way (served
9/27). The script now keeps only a pass over the pages whose `total_count` held still, that saw that
many distinct artifacts, and that saw the same artifacts as the pass before it (it pages again, up
to 8 times, otherwise), and fails unless every match was fetched (`test/repo/fetchartifact_test.go`).

Since main run 49089741994 the ranges are chunks of `FETCH_CHUNK_MB` (32) MB that `FETCH_STREAMS`
(16) streams take in turn, each the next chunk no stream has taken. In that run 104 of the 106
compat parts that had finished set up in 49 to 188 s (median 101 s), but memorystore 13/17 and
sqlreplicas 1/21 took 671 and 705 s and did not start their tests: `instance-images-memorystore`
had 1482 of its 1836 MB at 96 s and the last 350 MB took 327 s more, and sqlreplicas' two Cloud
SQL image loads of 122 and 239 MB took 150 and 99 s. That points at the runner's disk as much as
at the network, so:

- A stream takes a chunk by creating the chunk's claim file with the shell's noclobber (`O_EXCL`), so
  of two streams at once exactly one gets it. It was `mkdir`, and Ubuntu 26.04's `mkdir` (uutils
  coreutils 0.10.0) exits 0 for both of two concurrent `mkdir`s of one directory (16 of 1000 four-way
  races in an `ubuntu:26.04` container; GNU `mkdir`, 0): two streams took one chunk, and PR #3152's
  run 50217954600 fetched the crawling chunk of `TestFetchArtifactRerequestsACrawlingRange` a second
  time at once and never reported the crawl (#3154; `TestFetchArtifactClaimsEachChunkOnce`).
- A stream that finds no chunk left requests again the chunk that has been on its way longest, once
  its newest copy is past `FETCH_HEDGE_SECONDS` (20), as one try on a new connection; the first
  whole copy wins and the other requests are stopped. A chunk is requested again each
  `FETCH_HEDGE_SECONDS` until it is whole, up to `FETCH_HEDGES` (5) more copies: it was once only,
  and main run 51009628246's run 4/31 (#3364) had both copies of `compat-tools-image`'s first range
  crawl at about 250 KB/s, above the 1 KB/s a stall is, until setup's deadline, with 416 of the
  450 MB there in 31 s. A crawling connection holds back one chunk, never the artifact
  (`TestFetchArtifactRerequestsACrawlingRange`, `TestFetchArtifactRerequestsACrawlingRangeAgain3364`).
  The stall bound, the invocation's bound and the zip's digest check are unchanged.
- The chunks and the zip they are joined into go to `/dev/shm` when it and the memory have room for
  twice the artifact and 1 GiB more (else `FETCH_WORK_DIR` or `RUNNER_TEMP`), so the disk takes the
  unzipped files only, not three copies of each artifact.
- The API calls wait out GitHub's rate limit: a 403 or 429 with `Retry-After`,
  `X-RateLimit-Remaining: 0` or "rate limit" in its answer is tried up to 10 times, after the wait
  it asks for (else 15, 30, then 60 s) plus up to 5 s of jitter, within the invocation's bound. In
  the same run about 340 parts listing the artifacts at once met the secondary limit, and 12 parts
  (gke, gkeupgrade, computevms, vpcvms, run) failed setup on four 403s in 12 to 15 s. The compat
  parts, the nightly's and instance-images now fetch the VM images by name, three calls, rather
  than with the glob `vm-image-*`, which paged through the run's 500 artifacts at least twice.
- A part of a shard that serves Compute Engine only for its networks (`COMPAT_VM_SIDE_SHARDS`:
  memorystore, sql, sqlreplicas, alloydb, alloydbmetrics) downloads the three `vm-image-*`
  artifacts (about 940 MB) only when one of its tests boots a VM (`COMPAT_VM_IMAGE_TESTS`,
  `compat_part_vm`): 29 of those shards' 100 parts, against every part with an instance before.
  `TestEveryPartThatBootsAVMLoadsTheVMImages` holds the list to the tests' code: a compat test
  that names an image project or creates a Compute Engine instance or template, itself or through
  a helper it calls, and reaches Compute Engine through the shard's `MEMORYSTORE_COMPUTE` or
  `SQL_COMPUTE`, or a browser test that does either.

Each download's seconds go to `$FETCH_ARTIFACT_LOG`. Before the suite starts, "Check the time setup
left" compares the part's remaining time with the seconds `scripts/compat-durations.tsv` plans for
its tests (`compat_part_seconds`). When setup has left less, the part fails there, naming setup's
total and every download over 60 s, rather than start its tests with a `-timeout` too short for
them.

### Bounded network calls

Every network call in CI's scripts (`.github/scripts/`), composite actions (`.github/actions/`),
workflow `run:` blocks and the compat parts' setup scripts (`scripts/localai-models.sh`,
`scripts/oci-tools.sh`) has a bound on a stall and on its whole time, a bounded number of tries,
and gives up with an `::error` naming what it was fetching and why. None waits silently: main's
run 47796761772's crossservice 13/27 printed nothing for 8 minutes in "Restore the shard's instance
images", in a `fetch-artifact.sh` API `curl` that retried but had no `--max-time`, until the job's
15 minutes cancelled it (#2620).

- `.github/scripts/fetch-url.sh [-m seconds] [-t tries] <what> <url> <file>` downloads one file:
  a try fails when no byte came for 60 s (`FETCH_URL_STALL_SECONDS`), the whole download has
  `-m` seconds (300), tries and waits included, and a line with the bytes so far is printed every
  30 s. kubectl, Chrome for Testing, pack, the tests' media, the Spark jars, the OCI clients and
  the generation model come through it.
- `.github/scripts/fetch-artifact.sh` gives each API call 30 s (`FETCH_API_SECONDS`) and 4 tries,
  fails a range's try when under 1 KB/s came for 60 s (`FETCH_STALL_SECONDS`), has 480 s for the
  whole invocation (`FETCH_ARTIFACT_SECONDS`), and prints each artifact's bytes so far every 30 s.
- `.github/scripts/bounded.sh [-m seconds] [-t tries] [-q] <what> -- <command>...` bounds a
  command with no timeout of its own (`gh`, `docker pull`, `git fetch`, `apt-get`): it is killed
  at `-m` seconds (120), says it is still running every 30 s, and is tried `-t` times (1; only a
  read, pull or fetch is given more). With `-q` a failure that is an answer (`gh release view` of
  a release that does not exist) gets no `::error`; running out of time still does.
- A job with no checkout, where the scripts are not on disk (report-red-runs.yml's jobs, which
  use no action, `promote`, `tap`, the scheduled release's `tag`), runs each `gh` and `git` call
  under `timeout <seconds>`, with an `::error` naming it if it fails. ci.yml's
  `report-main-failure` and `report-main-recovered` check out `bounded.sh` and `gh-api.sh` alone,
  for the rate limit below.
- `actions/cache/restore` abandons a 128 MB segment that has not finished in 4 minutes
  (`SEGMENT_DOWNLOAD_TIMEOUT_MINS` in ci.yml's `env`, default 10) as a cache miss.

The bounds fit the compat parts' budget: "Note the job's deadline" sets `SETUP_DEADLINE` 10 minutes
after the job's first step, and `fetch-url.sh`, `fetch-artifact.sh` and `bounded.sh` cut every
bound to it, so a stalled setup download fails, named, with 3.5 minutes to the part's
`JOB_DEADLINE`; "Check the time setup left" then names every slow download (`fetch-url.sh` and
`fetch-artifact.sh` both write to `$FETCH_ARTIFACT_LOG`). "Start the part's clock" clears
`SETUP_DEADLINE`, and the egress block's step unsets it for its watch, whose on-demand fetches
outlive setup. `test/repo/networkbounds_test.go` fails on a `curl` without `--max-time` (or
`fetch-url.sh`), and on a `gh`, `docker pull`, `git fetch`/`clone`/`push`/`ls-remote` or `wget`
outside `bounded.sh` or `timeout`; `test/repo/fetchstall_test.go` runs the three scripts against a
server that accepts a connection and never answers, and against one that trickles.

### Checkouts fetch everything in the retried fetch

`actions/checkout` (v7.0.1) retries its `git fetch` (three tries, 10–20 s apart), its `git lfs
fetch` and its default-branch lookup, and no other git call. With `sparse-checkout` and no
`filter` it fetches with `--filter=blob:none`: the clone is partial, and `git checkout` then
fetches the sparse set's blobs lazily from the promisor remote, with no retry. Main run 50381621888
failed that way: `compat test image (sqlpscconnectors)`'s fetch succeeded, then its checkout timed
out connecting to github.com after 300 s ("could not fetch … from promisor remote"; #3228).

So every sparse checkout (23 in the workflows) sets `filter: blob:limit=1g`. `filter` overrides
the implied `blob:none`, and no blob on github.com reaches 1 GiB (GitHub refuses files over
100 MiB), so every blob of the commit comes in the retried fetch and `git checkout` makes no
network call. The working tree stays sparse. Measured from a laptop against
cloudburrow/cloudburrow at `6d60b1c9f` (depth 1, the test-images job's sparse set, 8 runs): the
fetch is about 60 MB instead of 0.5 MB, and fetch plus checkout take 6.2–8.6 s (median 6.7)
instead of 0.8–1.0 s (a full, non-sparse checkout: 3.1–4.3 s): under 10 s a job against a
15-minute budget. A checkout with `submodules`, or with `lfs` and `sparse-checkout`, would make an
un-retried call as well; none does.

`TestNoCheckoutFetchesLazily` (`test/repo/checkoutretry3228_test.go`) fails on any
`actions/checkout` in a workflow or composite action whose options leave a lazy or un-retried
fetch (`sparse-checkout` without `filter`, `blob:none`, `tree:0`, a `blob:limit` of 100 MiB or
less, `submodules`, or `lfs` with `sparse-checkout`), and on a `run:` step that makes a partial
clone of its own (`git … --filter=` or `--sparse`).

### Maven Central, once a pin

Maven Central answers a burst of requests with 429 Too Many Requests, and now and then not at all:
main run 49198198654 lost the `alloydbconnectors` test image (and six compat parts with it) when
it answered the image's Maven download with 429 for longer than curl's 31 s of backoff, and the
`iam` shard's instance images when it answered none of the Kafka Connect jar requests until
`cloudburrow prefetch`'s 6 minutes ran out (#2907). So no job asks it for a pinned file more than
once a pin:

- **The test images' Maven downloads.** Each test image that runs Maven (`sqlpscconnectors`,
  `alloydbconnectors`, `envdns`) has an empty `maven-downloads` stage (`FROM scratch AS
  maven-downloads`), which its Maven steps mount: the Maven release archive is taken from there
  when it is there, and the local repository is seeded from its `m2`. The `test-images` jobs fill
  it with `.github/actions/maven-downloads`: the newest `maven-downloads-<image>-<pins>` artifact
  an earlier run on main kept (`fetch-artifact.sh --from-main`), then
  `.github/scripts/maven-downloads.sh fetch`, which checks every file against the Dockerfile's
  pins and the image's `maven-checksums.sha256` and fetches only what is missing, waiting out a
  429's `Retry-After` within 300 s, with Apache's archive as the release's second source.
  `test-image.sh build` passes the directory as the build's `maven-downloads` context
  (`MAVEN_DOWNLOADS`), and Maven's trusted-checksums still check every jar it reads. A run on
  main uploads the set again, whole, kept four days. A build without the context (a developer's,
  or a CI run whose fetch fell short) fetches from Maven Central as before, curl now honouring
  `Retry-After` and falling back to Apache's archive.
- **The fixtures compat tests build themselves** (#2916). `testdata/relayclients` (built by
  `TestRelayServesOfficialClientsByName*2689`) and `test/compat/testdata/pkgtools`
  (`TestCloudAsset2366Packages`) get the same `maven-downloads` stage, pinned list and trusted
  checksums. Main run 49209574142 lost the relayclients build when Maven Central refused all
  three of its tries. `scripts/compat-shards.sh` lists them in `COMPAT_MAVEN_FIXTURES`, with each
  fixture's tests in `COMPAT_MAVEN_FIXTURE_TESTS_<name>`. A compat part whose tests include one
  runs `.github/actions/maven-downloads` for it (`keep: "false"`, `budget: "120"`). That puts the
  directory in `MAVEN_DOWNLOADS_<NAME>`, and test/compat's `mavenDownloadsArgs` passes it to the
  test's `docker build` as the `maven-downloads` context. The `maven-fixtures` job, one per
  fixture, uploads each set afresh on main. `maven-downloads.sh src <name>` finds a fixture
  under `test/compat/testdata/` or `testdata/`. Regenerate relayclients' list with
  `test-image.sh maven-lock relayclients`. For pkgtools, whose step resolves the deploy plugin
  with Debian's Maven 3.9 rather than a pom, run that step's `mvn` in the tools image with
  `-Daether.artifactResolver.postProcessor.trustedChecksums.record=true` and an empty local
  repository. Then copy `/opt/trusted/checksums.sha256` out, sorted.
- **The poms the nightly's Dataflow tests resolve** (#2918). `testdata/dataflowjava` (Apache
  Beam's Java SDK, Dataflow runner and Google Cloud I/O, for `TestJavaDataflow*`),
  `testdata/dataflowexpansion` (Beam's expansion service for Google Cloud I/O, for the
  cross-language tests) and `testdata/dataflowjdbc` (the PostgreSQL JDBC driver, for
  `TestDataflowProvidedJdbcToBigQuery`) are resolved by test/compat's `mavenCopyDependencies`,
  with Maven's dependency plugin in a container the test runs. That container mounts the
  fixture's `MAVEN_DOWNLOADS_<NAME>` read-only at `/downloads`. Its local repository is seeded
  from `/downloads/m2`, and the fixture's `maven.config` makes Maven check every jar and POM
  against its `maven-checksums.sha256`, failing on any the list lacks. They are in
  `COMPAT_MAVEN_FIXTURES` too. Their tests run only in the nightly, so the nightly's dataflow
  parts fetch them as ci.yml's compat parts fetch the fixtures (`keep: "false"`, `budget: "120"`).
  The nightly's own `maven-fixtures` job uploads each set afresh on main. Regenerate a list with
  `test-image.sh maven-lock <name>`. For a fixture without a Dockerfile, that resolves the pom in
  the tests' own image (`beamJavaBuildImage`, `testdata/mavenjdk17`'s `FROM`); remove that image
  by ID when done.
- **The Kafka Connect plugins.** Before its prefetch each `instance-images` job of a shard that
  serves `managedkafka` fetches the newest `kafka-connect-plugins-<hash of
  internal/kafkaconnectimage/kafkaconnectimage.go>` artifact an earlier main run kept into the
  cache's `kafka-connect-plugins` (`.github/scripts/kafka-connect-downloads.sh`); prefetch checks
  each file against its pin and fetches only the rest. Main's `managedkafka` shard uploads the
  directory again after its prefetch. `httpfetch.File` now bounds an attempt's wait for the
  response by its stall bound (60 s), so an unanswered request is retried rather than held.
- **The Apache releases tests download** (#2922). The nightly's
  `TestDataflowProvidedBigtableChangeStreamsToHBase` downloaded HBase's binary release (386 MB)
  from archive.apache.org in the test binary every night. The binary runs behind gocage, which
  refused it (nightly run 49085529600, dataflow 9/50: "download HBase: ... EOF"). Test code now
  gets a pinned Apache release only through test/compat's `apacheDownload`. It reads the file
  from `APACHE_DOWNLOADS` and checks its SHA-512. Without that copy it downloads the file from
  `dlcdn.apache.org`, then `archive.apache.org/dist`, waiting out a 429 or 503's `Retry-After`,
  within 10 minutes (1 when `APACHE_DOWNLOADS` was set). `.github/scripts/apache-downloads.sh`
  holds the pins (the path under Apache's dist trees, and the SHA-512 Apache publishes) and
  fetches them the same way, within `FETCH_BUDGET` (600 s). `.github/actions/apache-downloads`
  restores the newest `apache-downloads-<hash of the pins>` artifact an earlier main run kept,
  fetches the gaps, and sets `APACHE_DOWNLOADS`. The nightly's dataflow parts whose tests are in
  `COMPAT_APACHE_DOWNLOAD_TESTS` (`compat_part_apache_downloads`) run it with `keep: "false"`
  and `budget: "240"`. The nightly's `apache-downloads` job uploads the set afresh on main. To
  add a release, add it to `apachePins` and the script's `pins`.
  `TestNoJobFetchesFromApacheBeyondItsCache` (test/repo) fails when a test source under `test/`
  or `testdata/` names an Apache download host outside `apacheMirrors` (the Dockerfiles' Maven
  release fallback, inside their `maven-downloads` stage, excepted), and when the pins, the
  test list or the jobs fall out of step.
- These are artifacts, not Actions caches, which have no room for them ("The Actions cache
  budget"). `TestNoJobFetchesFromMavenCentralBeyondItsCache` (test/repo) fails when a test image's
  or a fixture's (any Dockerfile under `testdata/` or `test/*/testdata/`) Maven step does not
  mount `maven-downloads`, seed its local repository, turn on trusted checksums, or log its
  transfers; when a compat function builds a fixture without `mavenDownloadsArgs`, or a fixture's
  test list or parts' fetch falls out of step; when test code runs Maven or Gradle in a container
  other than through `mavenCopyDependencies`, or names a Maven Central URL; when a workflow builds a test image without the
  action or runs an instance-images prefetch without the plugins' fetch, or when any other
  workflow step names a Maven Central or Apache archive host (the nightly's `spark-jars`, which
  carries its jars the same way, excepted).

### Host tools, fetched once a run

Every compat part (about 400 a main run) used to install kind with `helm/kind-action`, which
downloads kind from GitHub's release page and its own kubectl (v1.37.1, put ahead of the part's
on `PATH`) from `dl.k8s.io`; and each part downloaded kubectl again, the tests' media from Hugging
Face, the `iam` parts' registry clients from GitHub and the `sql` parts' Cloud SQL Auth Proxy from
Google's bucket. Main run 50300018791's `crossservice 17/38` failed in setup when github.com
answered kind's download with 403 six times (#3204). Now `test-binaries` fetches each of them
once a run ("Fetch the host tools once", `.github/scripts/host-tools.sh fetch`), checks each
against its pin, and uploads them as the `host-tools` artifact:

- kind v0.33.0 (`components.cluster.kind`) and kubectl v1.36.4 (the node image's version), each
  checked against the SHA-256 its release publishes (`kind-linux-amd64.sha256sum`,
  `kubectl.sha256`), pinned in `host-tools.sh`;
- the Cloud SQL Auth Proxy, through `make cloud-sql-proxy` and its pin;
- oras, cosign and crane's release downloads (`scripts/oci-tools.sh --fetch-only`, against
  `realTools`);
- the tests' media (`test/compat/testdata/media.tsv`); one that cannot be fetched is left out with
  a warning, and fails only the tests that read it.

The compat parts download `host-tools` with the CLI and the test binaries (`fetch-artifact.sh`,
in parallel ranges) and download nothing for these from outside the run: `host-tools.sh install`
checks kind and kubectl against their pins again and puts them in `/usr/local/bin`, `host-tools.sh
media` and `cloud-sql-proxy` check the media and the proxy into `CLOUDBURROW_TEST_MEDIA` and
`CLOUDBURROW_TEST_CLOUD_SQL_PROXY`, and `oci-tools.sh --no-fetch` fails rather than fetch a
registry client again. The `instance-images` jobs (one a shard) install kind and kubectl the same
way, and so need `test-binaries`. A failed fetch fails `test-binaries`, once, naming the download,
instead of one part in 400. `TestCompatPartsDownloadNoHostTools` (test/repo) fails when a compat
or `instance-images` step uses `helm/kind-action` or downloads from an external host other than
the images and caches listed there, and `TestHostToolsPins` holds `host-tools.sh`'s kind version
to `dependencies.json`. The other workflows (`integration`, `node-images`, the nightly, `arm64`
and the rest) still install kind with `helm/kind-action`: each runs it a few times a run, not
once a part.

### The kind node image, once a run

The pinned kind node image (`config.DefaultNodeImage`, `kindest/node:v1.36.4@sha256:099e…`,
367 MiB as an archive, 1.3 GB in Docker) was pulled from Docker Hub by every job that started a
kind cluster outside the compat parts: each of the 25 `instance-images` shards (its prefetch
stores it), `integration (cluster)`, and every `node-images` group that needed a throwaway
cluster. Main run 50421065300's `on-demand node images (workloads)` needed one for its one
registry.k8s.io image (the NFS server), and `kind create cluster`'s own pull of the node image
took the step's whole 4 minutes: kind's pull has no bound, and the step's `-timeout` stopped it
(#3244). Now:

- **The `kind node image` job** (ci.yml and the nightly) stores it once a run as the artifact
  `kind-node-image-<the pin's sha256>` (`.github/scripts/kind-node-image.sh name`): an earlier
  main run's copy of the same digest when there is one (`fetch-artifact.sh --from-main`; main's
  is kept four days, so it takes no Actions cache space), else one `docker pull` by digest
  (`bounded.sh`, two tries of 5 minutes) saved by `tools/sampleimage -node-image -store-only`,
  named as `cloudburrow prefetch` names it. `kind-node-image.sh check` checks the archive by digest
  before it is uploaded and wherever it is used: its `index.json` names the pinned reference at
  the pinned digest, and that blob's SHA-256 is the digest (`docker load` checks every other blob
  against its digest as containerd imports it).
- **`node-images`** finds what neither the cache nor the carried copy holds
  (`tools/sampleimage -list -missing`) and, only then, downloads the artifact and loads it
  (`kind-node-image.sh load`: `docker load`, the pinned reference resolved, and the pin's tag
  added). Its pull steps pass `-no-node-pull`: sampleimage refuses to start a throwaway cluster,
  naming the image, unless Docker holds the pinned node image already, so kind never pulls it.
  A group whose images are all held downloads nothing.
- **`instance-images`** puts it, checked, in the state directory's cache (`images/`, which
  prefetch moves under `images/linux-amd64/` after checking its platform), so prefetch stores it
  without pulling. When the `kind node image` job failed, prefetch pulls it as before.
- **`integration (cluster)`** loads it and tags it `kindest/node:v1.36.4`, the name its tests'
  clusters use.

`TestNodeImagesJobsNeverLetKindPullTheNodeImage` (test/repo) fails when the node-images action runs
`tools/sampleimage -store-only` without `-no-node-pull`, starts a cluster or pulls the node image
itself, or does not load the artifact before its first pull, and when a workflow's node-images,
instance-images or integration job does not take the artifact. `TestKindNodeImageScriptFollowsThePin`
holds the script to `config.DefaultNodeImage` and prefetch's path, and checks that it refuses an
archive of another digest.

Times. The `kind node image` job, with main's copy: checkout and the lookup about 10 s, the
367 MiB download about 3 to 8 s (`fetch-artifact.sh` gave 45 to 145 MB/s to the compat parts'
artifacts in main run 50403128836), the check under a second, and the upload about 10 to 20 s:
under a minute. Without one it adds setup-go, the pull (28 s for the whole throwaway cluster,
node image included, in main run 50421065300's `gke` group; the job's bound is 10 minutes) and
the save (3 s for the arm64 archive on a laptop). A `node-images` group that needs a cluster adds
the download (single stream, about 10 to 30 s for 367 MiB) and `docker load` (about 10 to 15 s:
the compat parts loaded 231 MB in 7 s in main run 50403128836) and saves kind's pull, 28 s to
over 4 minutes; one that needs none adds about 2 s for `-list -missing`. Each `instance-images`
shard adds the download (3 to 8 s) and saves its pull (about 30 s, unbounded). Every job stays
within its 15 minutes: the node-images pulls keep their 8 + 4 minutes (TestNodeImagesAreCachedByTheirPins).

Other images still pulled live each run, by job, not changed here: the `compat` parts of
`crossservice` and `iam` pull the pipeline task image (`python:3.15.2-alpine3.24`, about 20 MB, bounded,
three tries); a compat part whose LiteRT-LM image is not in the Actions cache pulls it from
ghcr.io; `remotehosts`' sample-image store (`DOCKER_HOST="" tools/sampleimage -store-only`, on a
sample cache miss only) can start a cluster on the runner's Docker; `gkeupgrade`'s prefetch pulls
the previous node image (`config.GKEPreviousNodeImage`, v1.35.8); and the other workflows'
instances (`cli-integration`, `functions`, `upgrade`, `footprint`, `offline`, `arm64` and
`action-selftest`, a few jobs a run each, none in ci.yml) pull the node image through `up` or
prefetch. `node-images` and `integration`
still install kind with `helm/kind-action` (GitHub's release page), as "Host tools, fetched once
a run" says.

### GitHub's rate limit

A refusal by GitHub's rate limit is not an answer, and a fixed few retries seconds apart do not
outlast it: Landing 206's `ci-green` (run 49104290315) failed its 15-minute check on "API rate
limit exceeded for installation" five times in 100 s, every job it checks having passed, and main
run 49089741994's compat parts failed setup on four 403s in 12 to 15 s (#2805, #2816). So every
script and workflow step that calls the GitHub API waits it out, within a bound that fits its job:

- `.github/scripts/gh-api.sh` (POSIX sh, sourced) holds the handling. `gh_api_init <who>
  <seconds> [<deadline> <its name>]` sets the bound; `gh_api_curl <what> <curl args>` and
  `gh_api_gh <what> <gh args>` make one call, tried `GH_API_TRIES` (4) times on an error. A
  refusal that is the rate limit (a 403 or 429 with `Retry-After`, `X-RateLimit-Remaining: 0` or
  "rate limit" in the answer; for `gh`, whose headers are not seen, "rate limit" or "HTTP 429" in
  its message, or "not found" or "HTTP 404" while `gh api rate_limit` gives a resource as spent:
  main run 49109352314's build jobs failed when `gh release download` said "release not found"
  of a release that was there) is tried up to 10 times, after `Retry-After`, else until `X-RateLimit-Reset` (for
  `gh`, the earliest reset of a spent resource in `gh api rate_limit`, which costs nothing), else
  `GH_API_RATE_WAIT` (15) s, doubling twice, plus up to 5 s of jitter. A wait that would end past
  the bound is not begun: the call fails at once with an `::error` naming the call, the limit's
  headers and when the next try was due.
- Its callers: `fetch-artifact.sh` (480 s, or setup's deadline), `scripts/ci-job-durations.sh`
  (240 s, `CI_JOB_DURATIONS_SECONDS`; a failure is `::error title=15-minute check not run::`),
  `scripts/ci-job-trend.sh` (150 s, `CI_JOB_TREND_SECONDS`; a run it cannot read is still left
  out with a warning), and the release scripts `scripts/require-ci-green.sh` (600 s,
  `CI_GREEN_API_SECONDS`) and `scripts/scheduled-release.sh` (600 s,
  `SCHEDULED_RELEASE_API_SECONDS`), whose other failures keep their one try each.
- `bounded.sh` reads a `gh` command's message (printed once its try ends): a rate-limit refusal is
  tried again after the same wait, up to 10 tries whatever `-t` says and with `-q` too (a
  `gh release view` refused is no "not found"), within `BOUNDED_RATE_SECONDS` (300) or setup's
  deadline. ci.yml's report jobs set 180 of their 5 minutes.
- Every other `gh` call that can fail a run goes through `bounded.sh`, not a bare `timeout`, which
  bounds a call but takes a refusal by the limit for a failure. The jobs that had no checkout check
  out `bounded.sh` and `gh-api.sh` alone (`sparse-checkout`, pinned, `persist-credentials:
  false`): report-red-runs.yml's two jobs (from the default branch, never the watched run's
  commit; 180 s for the limit, `contents: read` their one added scope), action-selftest.yml's
  `verify-cleanup` (its job listing and log reads), and release.yml's `runtime-image-publish`
  (`gh attestation verify`), `promote` (`gh release edit`) and `tap` (`gh release download`),
  which take the tag's own copies (`ref: ${{ env.RELEASE_REF }}`, as every release.yml checkout:
  a release never runs main's scripts; `verify` already runs the tag's `bounded.sh`, so a tag
  without it fails there, before anything is published). scheduled-release.yml's `tag` is the one
  exception: it holds `contents: write`, so it checks out nothing and runs nothing from the source
  tree, and its two `gh api` writes wait out the limit inline in the step (each try `timeout 60`,
  tried once but for a refusal by the limit, which created nothing, then after the reset `gh api
  rate_limit` gives, else 15 s doubling, up to 10 tries and no wait past 220 s;
  `TestTagJobWaitsOutTheRateLimitInline`). `scripts/spanner-emulator-fetch.sh` (ci.yml's build job,
  release.yml) downloads the pinned archive through it with `curl` from the release's plain download
  URL, no API call (300 s a try, `SPANNER_FETCH_SECONDS`; "Artifacts without the REST API" below), and
  `scripts/osv-mirror.sh` makes each of its `gh` calls through it: reads and the `--clobber`
  upload 3 tries, a pull request, issue or comment one.
- `compat-coverage` (ci.yml) and `nightly-coverage` (nightly-sql-ephemeral.yml) keep
  `actions/download-artifact` for the parts' `compat-log-*`, with no permissions beyond the
  workflow's: fetching them through `fetch-artifact.sh` would add about 340 API calls a run
  against the same installation rate limit.
- `tools/depcheck` (the Dependencies nightly) waits a refusal of `releases/latest` out the same
  way, within `-rate-wait` (5 minutes) for the whole run; past it the component is reported
  unreachable, saying it was the rate limit.
- `.github/scripts/wait-artifact.sh`: a failed poll is no answer there, it asks again 10 s later,
  and at its deadline the job builds what it waited for. It asks the results service, not the REST
  API (below).

The durations jobs' sparse checkouts take `.github/scripts/gh-api.sh` with
`scripts/ci-job-durations.sh`. `test/repo/ghratelimitrest_test.go` fails on a `gh` call in CI's
workflows and scripts outside `bounded.sh` (or `gh-api.sh`'s helpers), checks the sparse
checkouts and that the coverage jobs keep `actions/download-artifact`, and runs
`osv-mirror.sh upload` against a `gh` refused once; `TestReportRedRunsJobsAreBoundedAndLeastPrivilege` allows its jobs that one checkout and no
other action, and `actions: read`, `contents: read` and `issues: write` alone. `test/repo/ghratelimit_test.go` runs `ci-job-durations.sh`,
`bounded.sh` and `gh-api.sh` against a `gh` that refuses with the rate limit and a `rate_limit`
whose reset is 2 s or an hour away, and `fetch-artifact.sh` against a server answering 403 with
`X-RateLimit-Reset`: the first pass after the reset, asking a refused page alone again; the second
fail at once with the `::error` and pass nothing.

### Artifacts without the REST API

Waiting out the rate limit is no fix when a run's own jobs spend it. `GITHUB_TOKEN` has 1,000 REST
requests an hour for the repository (15,000 only for an Enterprise Cloud account's; this
repository's organisation is on the Team plan), shared by every run and job of the repository
([docs](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api)). Each
compat part made about ten of them in `fetch-artifact.sh`, two an artifact (the lookup by name,
then the download URL): the CLI, the test binaries, the shard's instance images, the tools image,
each test image, the AlloyDB and Cloud SQL ML images, the VM images and kindblock's on-demand
`node-images-<group>`. With some 360 parts a run, about 4,000 calls, main run 49198198654 (Landing
216) failed 42 parts in setup on `X-RateLimit-Remaining: 0` with the reset 14 minutes away, and the
Landing 217 pull request's build job failed "Fetch the pinned Spanner emulator" on `gh release
download`'s lookups.

So a CI job's own downloads make no REST call:

- **The run's artifacts come through the Actions results service**, as `actions/download-artifact`
  gets them: `ListArtifacts` and `GetSignedArtifactURL` of
  `github.actions.results.api.v1.ArtifactService`, with the job's runtime token, which counts
  against no REST limit. The runner gives that token to JavaScript actions only, so
  `.github/actions/results-token` (a few lines of Node, no dependencies) writes it to
  `$RUNNER_TEMP/.results-token/token` (mode 0600 in a 0700 directory, masked in the log, printed
  nowhere) and sets
  `FETCH_RESULTS_URL`, `FETCH_RESULTS_TOKEN_FILE` and the run's and job's backend IDs from its
  `scp` claim (`FETCH_RESULTS_RUN`, `FETCH_RESULTS_JOB`) for the rest of the job.
  `fetch-artifact.sh` then lists by name (one call), or the whole run at once for a glob (one call,
  no pages, so none of the paging races above), and asks for each blob's signed URL (one call); the
  parallel ranges, the bounds, the rate-limit waits and the zip's SHA-256 against the service's
  digest are as before. `wait-artifact.sh` makes one `ListArtifacts` call a poll.
- **In GitHub Actions both scripts refuse to run without it** (an `::error` naming the step to add),
  so a new job cannot quietly go back to the REST API. Only `fetch-artifact.sh --from-main` (an
  earlier run's artifacts, which only the REST API lists: the nightly's builds, and each run's
  `test-images` Maven downloads and `instance-images` Kafka Connect plugins ("Maven Central, once a
  pin"), a few calls a job in a handful of jobs, never in a compat part) and the repository
  tests, outside Actions, still use the REST API with `GH_TOKEN`.
- **The pinned Spanner emulator comes from the release's plain URL**,
  `https://github.com/<repo>/releases/download/<tag>/<archive>` (the repository is public), with
  `curl`, no token; the pinned SHA-256 and the archive's contents are checked as before. The
  compat parts' LiteRT-LM fallback reads the latest release's tag from the
  `/releases/latest` page's redirect, not `gh release view`.

**The token lives only for a job's downloads.** It can write the run's artifacts and the Actions
cache, and a compat part's tests run official SDKs, third-party clients and containers, so a push
to main could otherwise poison a cache. Each job that runs `results-token` then runs "Drop the
artifact service token" (`if: always()`) once its downloads are done and before any test: the file
and its directory are deleted, `FETCH_RESULTS_*` are emptied for the later steps (so the scripts
refuse to run there), and the step fails if the file is still there. The scripts read the token
once, into a shell variable no child inherits, and hand it to `curl` as a header read from a pipe
(`-H @<(printf ...)`), so it is on no command line. kindblock's watch, started in setup, reads it
then and keeps it in memory for its on-demand `node-images-<group>` fetches (several gigabytes in
all, so not fetched up front), passing it to each `fetch-artifact.sh` on a pipe
(`FETCH_RESULTS_TOKEN_FILE=/dev/fd/3`). The nightly's dataflow parts start their templates'
download in a setup step before the drop, in the background, and the test step waits for it.
Nothing mounts `$RUNNER_TEMP`, `$HOME` or `/home/runner` themselves into a container (the tests
mount their own subdirectories). The windows: ci.yml's `build` and `build-onnx` around "The
embedded job's storage server and logging agent"; `instance-images` from its checkout to its VM
images; the compat parts (`compat`, `compat-b`, any job on `*compat-steps`) from their checkout
to the egress block (the localai parts' ISO conformance fetch, a `go test`, now comes after the
drop); nightly-sql-ephemeral.yml's `sql-ephemeral`, `spark` and `dataflow` from their checkout
to the egress block.
`TestCIJobsFetchArtifactsWithoutTheRESTAPI` (`test/repo/restapibudget_test.go`) fails when a
job, or a local action it uses, runs `fetch-artifact.sh` (but `--from-main`), `wait-artifact.sh`,
`dataflow-part-templates.sh` or kindblock's on-demand fetch outside the token's window, and
when a compat or matrix job's steps call the REST API for release assets or artifacts (`gh
release`, `gh run download`, `gh api`, `api.github.com`, `/actions/artifacts`);
`TestResultsTokenIsDroppedBeforeTests` fails on a job whose token is never dropped, a drop that
is not `always()` or does not delete and check the file, a step that runs tests (`go test`,
`test_bin`, the test binaries, `make test*`) while the token is there, a mount of `$RUNNER_TEMP`
or a directory above it, and any other file naming `.results-token`; kindblock's
`TestFetcherHandsTheResultsTokenOnAPipe` checks its pipe. `TestFetchArtifactThroughTheResultsService` runs `fetch-artifact.sh` and `wait-artifact.sh`
against a fake results service whose REST side fails the test if called. A run's REST calls from
these downloads went from about 4,000 (two an artifact a part, plus up to 42 a poll pair in the
build jobs) to none; what is left is the run's few single-job calls (`ci-green`'s job listing, the
report jobs).

### The kind nodes' egress block

Every job that starts an instance (ci.yml's compat parts, remotehosts' included, functions.yml,
arm64.yml and the Cloud SQL ephemeral, spark and dataflow nightlies) runs
`scripts/kind-egress-block.sh start` before `up` and `check` as its last step but the uploads
(#2390, test/compat/README.md). `TestEveryInstanceJobRunsTheKindEgressBlock2390` (test/repo)
holds every workflow job with a `cloudburrow up` step to that: the block starts in a step before
its first `up` and is checked in a step after its last. The nodes of the instance's kind cluster and of its Kubernetes
Engine clusters then reach only the loopback, the private ranges and the host's gateway; every
other attempt, and every outside DNS query, is logged and refused on the node, and an attempt at
a Google host fails the job. The logs (`kindblock.log`, `egress.log`, `kindblock-check.log`)
are in the part's `compat-log-*` artifact, under `kindblock-logs/` (`kindblock-check.log` at its root).

What the filter table refuses (ICMP, other protocols, and what kube-proxy sent off the machine
after the nat table let it by) is named too (#2756). An NFLOG rule before each of its REJECTs, and
before `cbkbdoc`'s, copies the packet's headers to group 2390, which the node's sink reads and
logs once a second for each flow: `EGRESS refused-tcp 142.250.80.10:443 packets 3 pod
default/probe container probe from 10.244.0.5`. The pod, its namespace and container (all of
them, for a pod of several, which share its address) come from the node's containerd as the
watch copies the line; the node's own address is `the node`, and `pod ?` an address no sandbox
holds any more. A packet from the node's own address (IPv4 or IPv6) also names the process that
holds its source port, which the sink reads from the node's socket tables and its processes' open
files: `process kubelet[812]`, `process outside the node` for a socket in the node's network
namespace that no process of the node holds (Docker's embedded resolver, forwarding from inside
the node), or `process ? (socket closed)`. An ICMP error is the kernel's, and names the packet it
answers: `refused-icmp 127.0.0.11 type 3 code 3 answering udp 127.0.0.11:46322 packets 1007 the
kernel the node`. When the sink's relay answered the address for a name (the only way a client
learns an outside address from the block's DNS), `dns NAME` follows the packet count.

The sink relays a single-label name to the node's resolver, Docker's, which forwards a name it does
not know to the host's upstream server from inside the node; the nat table sends that query back to
the sink. The sink relays only a query sent to the node's resolver: one sent to another server is
the name leaving the machine, logged as `dns NAME type T to ADDR:53` (GOOGLE when ADDR is Google's)
and answered NXDOMAIN, as the internet's DNS answers a name of one label. Relayed back, the name
looped through Docker's resolver up to its 1,024 concurrent forwards, each answered after its 4 s
timeout to a closed socket: about 1,024 refused port unreachables every 4 s to 127.0.0.11 from `up`
to the end of the suite (#2756, main run 49123174743). The node's own IPv6 subnet of the kind
network is let by, as its IPv4 subnet is: a Kubernetes Engine node dialled its control plane by
name at its IPv6 address. check
prints these as it prints the sink's other lines, BLOCKED or GOOGLE, and a refusal of a Google
address, or of a Google name's, fails the job. The rules' counters are still read: refusals that no
line named within two reads (a lost NFLOG message) are reported as `EGRESS refused N packets
(the filter table: no refused line named them)`.

RFC 5737's documentation ranges (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24), which the
tests use as "an address outside", are ordered rather than allowed. Nothing to them leaves the node
either, but they are not sent to the sink ahead of the node's own filter. The nat and filter chains
let them by, so on a Kubernetes Engine node CloudBurrow's VPC egress firewall (`table inet
cloudburrow`, at the forward and output hooks' filter priority) judges them first: a deny drops the
packet and logs it as DENIED. Whatever the firewall lets by is then rejected by kindblock's
`table ip cbkbdoc`, at priority filter + 10 on the same hooks, a TCP connection with a reset. A
reply is let by first, as in the filter chain: Cloud NAT's NAT IPs are in 203.0.113.0/24, so the
reply to a VM's connection through Cloud NAT is forwarded to one once the node's masquerade is
undone (PR #2456's run 47228442488, vpcvms 6 and 8: every reply from
`TestCloudNATTranslatesVMTraffic2140`'s echo target was refused). A new connection to these ranges is
still refused. Its
packets are logged as the filter table's are (`EGRESS refused-*`, below), and counted. A lookup sent to such an address
is still the sink's. Sent to the sink at nat's PREROUTING, a pod's connection to 203.0.113.10:443
was the sink's before the forward hook: the egress deny never saw it
(`TestGKEAutomaticFirewallRulesAndLogging2365`, PR #2456's run 47197909045, gke 8/18). No test
expects kindblock's sink to see these ranges: the tools container's, gocage's, sdkbox's and the
console terminal pod's blocks use 192.0.2.1:443 as their control, and each has a sink of its own,
ahead of the node's. `TestDocumentationRangesMeetTheVPCFirewallFirst` holds the rules to this
order. The order was also checked on a kind node with a stand-in VPC chain: the denied address was
dropped and counted there, the allowed ones were reset by `cbkbdoc`, and no packet left `eth0` or
was DNAT'd to the sink.

Since a node pulls nothing from outside the machine, the job runs `cloudburrow prefetch` before
`up`: it pulls the instance's images in a throwaway kind cluster, outside the block, into
`$RUNNER_TEMP/cb`'s cache, and `up` and the restarts import them from there. The sample images
and the workload images the tests run in a pod (`busybox:1.36`) are pulled the same way
(`tools/sampleimage -pull-in-throwaway`) on a cache miss, now also in the parts whose instance
serves Kubernetes Engine, and the watch imports the workload images into each Kubernetes
Engine node as it starts. The instance's images are prefetched once a run for every part of a
shard by the `instance-images` job (one matrix entry a shard), which uploads
the cache as `instance-images-<shard>`; a part restores it into `$RUNNER_TEMP/cb/cache`, and its
own `prefetch` then finds every image there and starts no cluster. Each part prefetching for
itself took about three minutes of its twelve (PR #2456's run 47148810910: emulators 12/13's
suite step took 654 s against 288 s before the block, and its browser step ran out of time). A
part whose artifact is missing prefetches what is missing itself. The prefetched images are not
kept in the Actions cache (the budget below has no room for them). Compute Engine's VM images are
not built there: `instance-images` needs `vm-images`, downloads its tars where a prefetch stores
the `compute` on-demand group (remotehosts' walk-through, whose prefetch stores the default groups;
the parts' own prefetches store only `CI_PREFETCH_ON_DEMAND`'s groups, from `scripts/compat-shards.sh`)
and sets `CLOUDBURROW_VM_IMAGES`, and `prefetch` loads a family's tar rather than build it (it builds only one it does not find, as when `vm-images` failed). In main run
49075073682 alloydb's and sqlreplicas' `instance-images` each built `rocky-linux-9` from a Rocky
Linux mirror serving 3 to 10 kB/s, ran out both 6-minute tries, and failed `ci-green`. The
`rocky-linux-9` build itself now reads one fixed minor release (`ROCKY_RELEASE`, the base's) from
dl.rockylinux.org, `pub/rocky/<release>` and then `vault/rocky/<release>`, instead of the mirror list.
The Cloud SQL ephemeral nightly (`nightly-sql-ephemeral.yml`) does the same since #3290: its
`instance-images` job and its sql-ephemeral, spark and dataflow parts' prefetches store only
`CI_PREFETCH_ON_DEMAND`'s groups, and its dataflow parts, like its sql-ephemeral parts, take the
mysql and postgres images from `node-images` and the VM images from `vm-images`. Before, its
prefetches stored every default group: the dataflow shard's plan was 70 artifacts, 8.2 GB, and
its `instance-images` job's 6-minute tries were stopped by `timeout` mid-pull on four of five
nights (nightly run 50627798866: `ctr images pull` of the emulators' Cloud SDK image, `signal:
killed`), after which every dataflow part prefetched all of it itself and ran out of time.

What the block costs a part, measured on main run 47766943133 (bffe38b85, 317 compat parts of
24 shards; remotehosts' did not run in it): restoring the shard's `instance-images` copy takes a
median of 21 s (90th percentile 35 s, longest 50 s, crossservice's), the suite's own `prefetch`
then 1 s (longest 86 s, an sqlreplicas part that found an image missing), and starting the block
29 s (longest 42 s, most of it building `test/tools/kindblock`, which the `test-binaries` job has
built once for every part since #3462). That is about 50 s of the part's
setup, none of it in its 12 minutes, which start after the block is up. The run's 24
`instance-images` jobs took a median of 144 s each (longest 282 s) and its 7 `node-images` jobs
72 s (longest 116 s), once a run, in parallel with the other jobs the parts wait for.

The `remotehosts` shard's instance runs on a stand-in remote host (#2209) and is behind the same
block and check since #2641. The stand-in has no route off the machine: it is on a network made
with `docker network create --internal`, and a relay container publishes its sshd
(`REMOTEHOST_INTERNAL=1`, `scripts/remote-compute-standin.sh`). Its Docker uses the containerd
image store, as a provisioned VM's Docker 29 does. The part's `prefetch` runs with the shard's
`--compute`, so it loads the node image and the storage image from the cache into the stand-in's
Docker. `up` then imports the cluster's images into its nodes, also from the cache, and nothing
is pulled on the host. The watch and the check reach the stand-in's Docker through a socket the
harness forwards with an ssh of its own (`remote-compute-shard.sh docker-socket`,
`REMOTEHOST_DOCKER`). They cannot use the socket `up` forwards, because that socket goes away
whenever the instance stops. That shard runs no Model Garden, so it runs no relay. A sample
image the Actions cache lacks is stored from the runner's Docker before it is imported.

The rest of the shard is behind the block too (#2641). The stand-in tests' two stand-ins share
one internal network (`REMOTEHOST_NETWORK`), since a move between them copies directly from
host to host. They get busybox, which the tests run on them, from a stand-in image cache: it is
stored from the runner's Docker and loaded into theirs (`test/tools/standinimages`, built by the
`remotehosts-binaries` job), so they pull nothing. Each walk-through phase does the same for its
two VM stand-ins. It also prefetches its own instance's images before `up`, from the shard's
`instance-images` copy (that job prefetches the walk-through instance's flags too, as
`WALK_CACHE`), and imports the sample images it deploys into the instance's node before the
first move carries them. Its kind nodes are watched from before `up` on the runner's Docker and
on each stand-in's, through sockets the harness forwards. A stand-in has no kind nodes of its
own to watch, so its check is that it sat on one `--internal` network alone and that its
Docker's log shows no attempt to pull an image (`standin_check`). The stand-in tests' step and
each walk-through phase fail on their check, as on a failed test. A phase's verdict is
`walkthrough-egress-<test>.log`, kept with the block's logs.

The images a node pulls only when a test creates an instance of another version or a Model
Garden deployment (Cloud SQL's, Memorystore's, Managed Kafka's and the Model Garden engines',
`components.OnDemandNodeImages`) are pulled once a run by the
`node-images` job (a group a matrix entry: `postgres`, `mysql`, `memorystore`, `managedkafka`,
`modelgarden`, `gke`: kubeadm's kube-proxy, CoreDNS and pause of each Kubernetes version a
Kubernetes Engine node can run (`components.GKENodeImages`) and the tests' agnhost, which the watch
imports into each Kubernetes Engine node that lacks them as it starts; `workloads`: the pinned
images a few tests run in the instance's own cluster, test/sampleimage's alone (Kubernetes' e2e NFS
server, which the Cloud Run NFS volume tests mount);
nightly-sql-ephemeral.yml's has the first two), through `.github/actions/node-images`, and kept
as the run's `node-images-<group>` artifact for a day. A part's watch downloads a group's
artifact only when one of its nodes asks for one of its images (`KINDBLOCK_FETCH_NODE_IMAGES`,
with the job's token and `actions: read`), so a part that creates only default versions downloads
nothing. The compat parts run whatever `node-images`' result: a missing artifact fails the part's
check, naming it. `check` also names any image a node asked for that no cache held
(`UNPREFETCHED`). A test pins such an image in test/sampleimage, never in its own source
(`TestSuitesPinNodeWorkloadsHere`), and every pin there is preloaded or in a group
(`TestEveryPinnedTestImageReachesTheBlockedNodes`). A pull from a registry host the node's
containerd sends to the machine (the `hosts.toml` the instance writes for each
`{location}-docker.pkg.dev`, CloudBurrow's own Artifact Registry) is local, not `UNPREFETCHED`.

Inside `gocage` (#2389), a test's `docker build` goes through the cage's relay to the docker
outside it, which fetches the base images (test/compat/README.md, "Image builds"). A command a
test runs with an environment of its own (only `PATH` and `HOME`, say) still finds the cage's
`docker` on `PATH`; that shim then reads the real docker and the relay's socket from the cage's
directory beside its `bin`, not from the variables the test left out (PR #2456's run 47207823942,
alloydb 16: Database Migration Service's generated SSH script exited 127). The media files
the tests read from outside the repository (`test/compat/testdata/media.tsv`) are fetched once a run,
before the cage, by `test-binaries` into the `host-tools` artifact ("Host tools, fetched once a
run"), and each compat part checks them into `CLOUDBURROW_TEST_MEDIA` ("Check the tests' pinned
media").

A Model Garden deployment's pod downloads its runtime (PyPI, PyTorch's CPU index, the inference
toolkit's GitHub archive) and its model's weights (Hugging Face) itself. Behind kindblock, the
watch runs a relay for those alone (`KINDBLOCK_RELAY=1`, `test/tools/kindblock/relay.go`): an
HTTPS CONNECT proxy on the Docker bridge's gateway that carries port 443 of an exact list of
hosts and refuses everything else, Google's above all. The suite step passes its URL to `up
--model-garden-proxy`, which sets `HTTPS_PROXY` in Model Garden's pods and no other; the rest of
the cluster has no route out. Every request is a line in `relay.log`, and `check` fails the part
on any refused one. The list was read from the hosts the downloads actually reach: a new host is a
REFUSED line naming it.

### The upgrade test

`.github/workflows/upgrade.yml` ("Upgrade test", #1714, #2624) runs the end-to-end upgrade test,
`test/upgrade`, nightly at 05:37 UTC, by hand (`gh workflow run upgrade.yml`; `-f
older=v1.0.1` upgrades from just that release, one the test lists in `olderReleases`), and for
every release: `scheduled-release.yml` calls it (`workflow_call`, its one input `ref`, the commit
being released, which every checkout checks out) and tags and publishes nothing unless it passed,
and a tag pushed by hand needs a passing full run of it on the tagged commit ([Releasing](#releasing),
#3373). A called run is in its caller's run's own concurrency group, so the nightly and a release's
gate never cancel each other. It upgrades
from the newest published release and each release the test's `CIReleases` names (the latest
release and the two before it, today `v1.0.4`, `v1.0.3` and `v1.0.2`), and runs each part its
`CIParts` names (`core`, `infra`, `alloydb`), one job a release and part, side by side (`upgrade
from v1.0.2 (core)`, `upgrade from v1.0.2 (alloydb)`, ...; `fail-fast` off, so one job's failure does not hide
the others' results). The build job reads the parts from the test and makes the release list with
`.github/scripts/upgrade-releases.sh`, from the test's `CIReleases` and the repository's published
releases (`gh release list`, drafts and prereleases left out), so it only ever names a release
whose archive exists (#2624): a tag, a CHANGELOG section or a prerelease is not one. Run
49055763289 failed in every job downloading `v0.16.0`, tagged but never published, and every
scheduled run from v1.0.0 to v1.0.3 failed the same way while `CIReleases` still named it (#3368).
A `CIReleases` entry newer than the newest published release (moved forward before its release is
published) is left out with a warning until it is published; an older unpublished one, or an
`older` input that is not published, fails the run. A newly published release is upgraded from
the next night without a change here, and its job fails with "add it to olderReleases" until the
test has its expectations. `CIReleases` must then move forward: a release refuses, in
`scheduled-release.yml`'s `promise` job before its tag is pushed (#3378) and in `release.yml`'s
`release-notes` job, while either of the two published releases before its tag is missing from it
(`scripts/upgrade-policy.sh`, #3368). Each
upgrade job downloads its release from this repository's GitHub release with `gh release
download` and the run's token, checks the archive against the release's `checksums.txt` before
unpacking it, and runs `TestUpgradeFromOlderRelease` against this commit's CLI (`make build`): a
persistent instance is brought up with the older binary, seeded through the official clients
(`core`, sixteen services: Cloud Storage buckets and objects, Pub/Sub topics, subscriptions and a
backlog, Firestore and Datastore documents, Spanner and BigQuery tables with rows, Bigtable, Cloud
SQL for PostgreSQL and MySQL rows, Memorystore, Cloud Tasks, Cloud Scheduler, Secret Manager,
Cloud KMS, Resource Manager and Logging; `infra`, the default services with a Kubernetes Engine
cluster running a Deployment and its ConfigMap, and a Compute Engine VM that wrote a file to its
boot disk on its first boot, which must still be there when it boots under the new release;
`alloydb`, the default services with a PostgreSQL 18 AlloyDB cluster's primary and a table's
row, and a Cloud Run service with a Cloud Storage volume and an Eventarc trigger to it, which must
work after the upgrade with the same revision and no step of the user's, #3443), saved with `state save` and stopped, then brought up from the same
state directory with the new CLI and read back: every service the older release keeps across a
`stop`, resource by resource and row by row. The test then checks that the directory is in this
release's state format (`state-format.json`: migrated from format 0 to 1 from a release before the
record; from a 1.0 release, which writes format 1 already, with no step added), loads the archive and reads
that back (Pub/Sub's resources among it), and last stops the instance, marks its directory as a
newer release's and wants `up` refused with the downgrade message and the record left as it was.
The official clients run only on the runner, which reaches nothing of Google's: every client is
built from an endpoint `cloudburrow env` printed and refuses an empty one. The run fails unless the
test passed, so a skip does not count.

Spanner, BigQuery, Bigtable and Logging's entries are seeded but not read back: their emulators
hold them in memory, so the older release loses them at its own `stop`
([What survives a restart](install.md#what-survives-a-restart)). The connectors' listeners are
given ports of the test's own block, so a run by hand never takes 3307 or 5433 from another
instance on the machine.

**AlloyDB's server images (#3368).** An instance that finds no AlloyDB server image builds its
version's images when its first server starts, about 7.5 minutes on a runner. With AlloyDB in
`core`, `CreateInstance` never finished within the job: from 2026-12-13, when AlloyDB joined the
test, every `core` job ran out of its 12 minutes (main's runs 50617118551 and earlier; from
`v1.0.3`, run 51250945708, in `seedAlloyDB`). AlloyDB is now the `alloydb` part, and the workflow
builds PostgreSQL 18's images as `ci.yml` does, with the same shared actions
(`alloydb-ext-images`, `alloydb-rdkit-1` to 3, the libraries restored from the cache `ci.yml`
saves, and `alloydb-images`, each within 12 minutes); the `alloydb` part loads them
(`.github/actions/load-alloydb-images`, which sets `CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES`, so
neither release builds any) and fails at once, naming `alloydb-images`, when that job did not
succeed; the other parts run either way. The images' tags are content hashes of what they build:
PostgreSQL 18's are the same at `v1.0.0` to `v1.0.3` as on main, so the older release finds them
too. A release whose tags differ fails its AlloyDB seed, naming that variable. The test stops its
instance between the releases, and `cloudburrow stop` removes the AlloyDB images the instance
referenced (#2152), so in run 51372426367 the newer release found none and its instance never
answered. After loading them, the job tags each with a reference for an instance the test never
runs (`cloudburrow.local/ref/upgrade-workflow:<id>`, dockergc's `RefTag`), and an image another
instance references stays through every stop (#2597).

Timing: from `v0.2.0` the test took 3.6 to 5.5 minutes, its job about 6 (run 47662214898), and the
build job 8.5 with the emulator from `ci.yml`'s cache (about 8 more when the emulator must be
built, in its own job). The storage server and logging agent the CLI embeds are built in an
`embedded` job per architecture, as in `ci.yml`: with them in the build job's `make build`, that
took 8 to over 11 minutes, and runs 51258545575 and 51364749909 ran out of its 12 (#3368). The
CLI's dependencies outside this module are compiled cold in three `build-warm` jobs
(`scripts/race-warm.sh`'s groups, `go build -trimpath` as `make build` compiles them), as
`ci.yml`'s `build-warm-macos` does for `build-macos`; the build job sets up the Go patch release
they recorded, merges their build caches and compiles only this module's packages and links. Every
job's timeout is 12 minutes, and go test's `-timeout 10m` fires first. The test ends its own waits
2.5 minutes before that, so a stuck one fails with what it last saw (a VM's status and the system
operations on it) and leaves the bundle, taken while the instance still runs (#3430). That is twenty-one runners
per run at most (emulator, the embedded binaries, the three build-warm jobs, build, the AlloyDB
image jobs, three releases times three parts), so it runs neither on pull
requests nor on every push to main, and it is not a required check: it gates releases instead. A failed upgrade job uploads
`upgrade-diagnostics-<release>-<part>` (the test log, the instance's `up.log` and its `cloudburrow
diagnose` bundle), and a red scheduled run, or one dispatched on main, opens a `workflow-red`
issue through `report-red-runs.yml`. `test/repo/upgrade_workflow_test.go` keeps the workflow's
triggers, its matrix, its download, its timeouts and its pass check in shape.

### The Cloud SQL ephemeral nightly

`.github/workflows/nightly-sql-ephemeral.yml` ("Cloud SQL ephemeral nightly", #1752) runs the
compat job's `sql`, `sqlreplicas` and `alloydb` shards, as `scripts/compat-shards.sh` defines them (services,
`-run`/`-skip` patterns), in the compat job's parts, each part on an instance brought up with
`--mode ephemeral`, nightly at 06:47 UTC and by hand (`gh workflow run nightly-sql-ephemeral.yml`).
It runs the nightly `spark` and `dataflow` shards too, in parts of their own; no job runs over 15
minutes (see "No job over 15 minutes").
The compat job runs the shard on a persistent instance only, and a created Cloud SQL server keeps
its data differently in ephemeral mode: on a volume of its own that goes with the instance's record
(#1740). The run fails unless every part's suite passed and `TestCloudSQLInstanceWrites` (sql),
`TestCloudSQLDemoteSkipReplicationSetup`, `TestCloudSQLDemotePostgres`,
`TestCloudSQLExternalPostgresPrimary` and `TestCloudSQLExternalMySQLPhysical` (sqlreplicas), the
tests that failed only in this mode, passed rather than skipped. Run as one shard, without sql's
`-skip`, the suite passed its 60m deadline (#1813). The restart probes are not run: they measure persistent mode first, which the compat job
already does. Its parts' VMs run on Compute Engine's images from its own `vm-images` job, as
ci.yml's compat parts do (`CLOUDBURROW_VM_IMAGES`; the job restores ci.yml's cache by ci.yml's key
and builds only on a miss): until #2254 each part built the debian-12 image itself, and when
Google's package repository replaced the guest agent's pinned version (it lists only the newest),
every such build failed and 17 sql, sqlreplicas and alloydb parts failed or timed out on VMs that
never started (runs 48138406548 to 49036253171). A guest agent pin that Google's repository no
longer lists now installs the listed version with a build-log warning naming both
(`internal/service/compute/guest/Dockerfile.debian`). It never runs on a pull request, a merge group or a push, it is not a required check,
and nothing in it reaches Google. A red scheduled run, or one dispatched on main, opens a
`workflow-red` issue through `report-red-runs.yml`. `test/repo/nightly_sql_workflow_test.go` keeps it
in shape.

### The crossservice shard

The compat job's `crossservice` shard runs on the `run` shard's instance again. It runs only
`COMPAT_CROSSSERVICE_TESTS` from `scripts/compat-shards.sh`, which the `run` shard skips: these are
Eventarc's tests, Artifact Registry's cleanup policies, and the tests that need services that no
other shard serves together. Until #2088 it was called `cross`, which was also the name of the
cross-compile job (`make cross`, checks `cross (<target>)`). `test/repo`'s
`TestCompatShardsAreNotNamedAsOtherJobs` now fails if a shard is named like another ci.yml job.

### The gke shard

The compat job's `gke` shard runs on the `served` shard's instance again. It runs only
`COMPAT_GKE_TESTS` from `scripts/compat-shards.sh`, the Kubernetes Engine API's tests (through the
client, gcloud and Terraform), which make kind clusters beside the instance's; the `served` shard
skips them. Together they passed the served suite's 60-minute deadline in main runs 45023269046
and 45047408927: no test hung, and the Kubernetes Engine tests took 2,828 s of it.
It skips `COMPAT_GKE_UPGRADE_TESTS`, which the `gkeupgrade` shard runs.

### The gkeupgrade shard

The compat job's `gkeupgrade` shard runs on the `served` shard's instance again too. It runs only
`COMPAT_GKE_UPGRADE_TESTS` from `scripts/compat-shards.sh` (named in `COMPAT_GKE_UPGRADE_TEST_NAMES`):
Kubernetes Engine's upgrades, rollbacks and IP and credential rotations, through the client and
gcloud. The `gke` shard reached go test's 60-minute deadline in main run 45382531465 once Landing
168 (#2100) added them: its tests had run 3,558 s, 2,080 s of them these. `test/repo`'s
`TestCompatGKEShardsSplitTheKubernetesEngineTests` fails unless each Kubernetes Engine test runs in
exactly one of the two shards.

### The computevms and vpcvms shards

The compat job's `computevms` and `vpcvms` shards run on the `served` shard's instance again too.
`computevms` runs only `COMPAT_COMPUTE_VM_TESTS` from `scripts/compat-shards.sh` (named in
`COMPAT_COMPUTE_VM_TEST_NAMES`): Compute Engine's VMs, disks, instance groups, rolling updates and
metadata servers, through the client, gcloud and Terraform. `vpcvms` runs only
`COMPAT_VPC_VM_TESTS` (`COMPAT_VPC_VM_TEST_NAMES`): the VPC networking tests that carry VM traffic
(Cloud Router BGP, Cloud NAT, IPv6, load balancers and Private Service Connect to VMs, IAP tunnels).
The `served` shard skips both. It reached go test's 60-minute deadline in main run 45422957668 once
Landing 168 gave every VM its own metadata server, vTPM and VPC data plane: its tests had run
3,592 s, 2,654 s of them these, and 430 never ran. `test/repo`'s
`TestCompatVMShardsSplitTheServedShard` fails unless each of the served instance's tests but the
Kubernetes Engine ones runs in exactly one of the three shards.

`vpcvms` runs a browser step too: Landing 168's Compute Engine and VPC console tests
(`COMPAT_BROWSER_VPCVMS_TEST_NAMES`: VM instances, Shared VPC, Cloud Router and NAT, Private Service
Connect, Serverless VPC Access, load balancer Edit, Cloud Armor, Cloud CDN, IAP, Certificate
Manager, network security, Secure Web Proxy), whose screens are drawn only where Compute Engine is
served. They fell to the `storage` shard's browser step, the rest of the suite, which skipped all 43
in main run 45422957668 and failed. Each shard's browser tests come from `compat_browser_select`,
which ci.yml and `scripts/verify-local.sh` both call, and `cmd/cloudburrow`'s
`TestBrowserTestsRunWhereTheirScreensAreServed` fails unless every browser test but the never-run
ones is selected by exactly one browser shard whose `--services` draw each screen it names with
`needService`.

### The remotehosts shard

The compat job's `remotehosts` shard (#2259) runs the remote compute and bring-your-own-cloud
tests (#2209), which need hosts no other shard has: Docker-in-Docker sshd stand-ins
(`testdata/remotehost`, started by `scripts/remote-compute-standin.sh`, every one on 127.0.0.1)
and the local fakes of AWS and Azure (`test/tools/byocfakes`). `scripts/remote-compute-shard.sh`
does the work, for ci.yml and `scripts/verify-local.sh` alike:

- `hosts` runs the stand-in tests of `internal/remotecompute` (`TestStandIn*`,
  `TestProvisionedVMBecomesTheInstancesCompute`, `TestSessionManagerTunnelReachesTheStandIn`) and
  `cmd/cloudburrow` (`TestProvisionedCompute*`) against two stand-ins that accept one bootstrap
  key, with the pinned busybox image (`dependencies.json`'s `realTools.busybox`), and fails unless
  every one passed; then it starts the stand-in the shard's instance runs on (`up --compute`), its
  own key already authorized. `standin-tests` and `instance-host` are its two halves, which
  `ci.yml` runs in separate parts (the stand-in tests are a part of their own, from the
  `remotehosts-binaries` job's compiled tests since #2309; the step prints each phase's seconds).
- The compat suite runs `^TestRemoteCompute` against that instance, with the `DOCKER_HOST` and
  ingress `compat_remote_exports` reads from `cloudburrow env`; compat-coverage counts them, and
  no `never` entry hides them.
- The browser step runs `TestRemoteComputeConsole` there. Until #2274 it was also on the never-run
  list (`COMPAT_BROWSER_NEVER_TESTS`), so it skipped there too. Then `walkthrough` runs each of the
  walk-through's tests (`TestByocFirstRunWalkThrough` and `TestByocWalkThrough*`) on an instance
  of its own on the runner's Docker, started with
  `CLOUDBURROW_BYOC_FAKES`, whose AWS and Azure VMs boot as two more stand-ins
  (`BROWSER_OWN_INSTANCE` in `compat_browser_select`); its result joins the suite's, which must pass.
- `walk_up_flags` names the services a walk-through test's instance serves, for its `prefetch` and
  `up`; a test it does not name gets `up`'s default services. `TestByocWalkThroughCarriesAServiceAcrossClouds`
  deploys only a Cloud Run service, so its instance serves Cloud Run alone (#2958): with the default
  services, each of its two moves copied about 2.3 GiB of images in the node's volume (the Pub/Sub
  backend's Cloud SDK image the largest), about two minutes a copy on a runner, and the test ran past
  its 15-minute job. A move restarts the instance with the flags `up` was given, so the instance serves
  Cloud Run alone on each VM. `TestByocWalkThroughMovesAcrossClouds` still moves an instance of the
  default services from one VM to the other.

### The localaispeech shard

The compat job's `localaispeech` shard runs on the `localai` shard's instance again (the same
`make build-onnx` CLI, models and LiteRT-LM image, which only `localai` and `localai-models` save
to the caches, from main). It needs the generation model too:
`TestSpeechRecognitionFeatures1799Languages` translates a transcript with it. It
runs only `COMPAT_LOCALAI_SPEECH_TESTS`, the local AI tests that transcribe with whisper.cpp
(Speech-to-Text's and BigQuery's `ML.TRANSCRIBE`), which the `localai` shard skips: they took 3,360 s
of its 6,765 s suite in main run 45047408927, before Landing 167's six new local AI tests.

### The local AI shard

The compat job's `localai` shard (#1985) runs the compat tests that need the local generation or
embedding runtime, which skip on every other shard's instance: Vertex AI's generation and
embeddings through the official SDKs, BigQuery's AI and ML functions over them, `ML.ANNOTATE_IMAGE`'s
MediaPipe models, Document AI's Tesseract, Speech-to-Text's whisper.cpp, BigQuery ML's imported
ONNX models, and the console's Studio and Embeddings pages. `scripts/compat-shards.sh` names them
(`COMPAT_LOCALAI_TESTS`, `COMPAT_BROWSER_LOCALAI_SHARD_TESTS`), and the shard runs those alone.
Its instance is the `make build-onnx` CLI, started with `--local-ai-model` and
`--local-ai-embeddings`, and needs, beyond the other shards:

- **The LiteRT-LM image**, built as `make litert-lm` builds it, from `deploy/litert-lm`, and kept
  as a saved image in an Actions cache keyed by that directory's files (a Bazel build from Google's
  source; 6m17s on 16 cores, 40 to 57 minutes on a runner). No `ci.yml` job builds it: see
  [No job over 15 minutes](#no-job-over-15-minutes).
- **The pinned generation model and ONNX Runtime**: `scripts/localai-models.sh <dir>` fetches
  `localai.generationModel` (Gemma 4 E2B's community LiteRT-LM conversion, 2,588,147,712 bytes, at
  the pinned Hugging Face revision; public and ungated, so no sign-in and no token) and, on Linux
  amd64, `localai.onnxRuntime` (`libonnxruntime.so` from Microsoft's PyPI wheel), checks each file's
  size and SHA-256 from `dependencies.json`, and prints `CLOUDBURROW_LOCALAI_MODEL` and
  `ONNXRUNTIME_LIB`. Cached keyed by those pins alone. The `localai-models` job looks the cache up
  beside the build jobs. On a miss it fetches the files once, saves the cache on main, and hands
  them to the run's parts as an artifact on any ref, so no part fetches 2.6 GB from Hugging Face
  inside its own 15 minutes (8 seconds to 5 minutes; main run 46564651587's `localaispeech` 2/10
  ran out of time after one).
- **The instance's own models**, which `up` and the tests fetch into `<state-dir>/models`, each
  verified by its pin in `internal/localai`: EmbeddingGemma's and EmbeddingGemma 2's community ONNX
  conversions, whisper.cpp's, Tesseract's and MediaPipe's. Cached keyed by those files, restored
  from the newest set when they change (the instance fetches only a file that no longer matches
  its pin), and saved after the suite whatever its result, on main.

The shard is part of the compat job, so it gates `ci-green` and, through main's push run, the
scheduled release, like every other shard. Run it locally with
`scripts/verify-local.sh --shards localai`, after `scripts/localai-models.sh <dir>` and with
`ONNXRUNTIME_LIB` set (on macOS, Homebrew's `onnxruntime`).

### The embedded BigQuery emulator

Every CLI embeds CloudBurrow's build of the BigQuery emulator (#1061,
[third_party/bigquery-emulator](../third_party/bigquery-emulator/PROVENANCE.md)): two Go builds of
about 200 MB, linux/amd64 and linux/arm64. Each check and compat job used to make them itself,
`make build` taking 8 min 28 s and 8 min 31 s on the two Linux check jobs and 12 min 24 s on macOS
(run 36488974273, #1118's landing branch). Since #1087 `ci.yml` builds them once per run:

- The `bigquery-emulator` job restores them from `actions/cache`, under a key of everything
  `tools/bqengine` reads (its Go files, `sources.json`, the wrapper module's `go.mod` and `go.sum`,
  and the patches) and the exact Go version, and runs `make bigquery-binaries`, which keeps a
  binary whose `.inputs` stamp matches and builds any other from source. A run that changes none
  of those inputs builds nothing; one that changes any builds them, here only, and saves them.
  It uploads them as the run's `bigquery-emulator` artifact with a `SHA256SUMS` file, and reports
  the SHA-256 of that file as a job output.
- The `build` jobs (both Go versions, and macOS) and `build-onnx` download the artifact,
  check the sums file against the job output and each file against the sums, put the files in
  `internal/bigqueryimage/bin/`, and build with `BQENGINE_FLAGS=-prebuilt`, which builds nothing
  and fails unless each binary's stamp names the sources checked out. So a binary built by
  another Go version or on another platform is used, and one built from other sources is not.

Releases do not use the cache. `release.yml` builds the binaries from source once per run, with the
release's Go (`dependencies.json` `toolchain.goRelease`), in its own `bigquery-emulator` job, and
its four `build` jobs check them the same way and embed them with `-prebuilt`: every CLI of a
release embeds the same bytes, built from the pinned, checksummed modules by that run.

### The embedded Spanner emulator

Every CLI embeds CloudBurrow's patched build of Google's Spanner emulator (#2029,
[third_party/spanner-emulator](../third_party/spanner-emulator/PROVENANCE.md)), linux/amd64 and
linux/arm64. Bazel builds GoogleSQL and the emulator from nothing: 1 h 40 min to 2 h 20 min an
architecture on a standard runner, and v0.10.0's arm64 build lost its runner after 2 hours. So the
release no longer builds it (#2332):

- **Built once a version.** `.github/workflows/spanner-emulator-publish.yml`, run by hand
  (`gh workflow run spanner-emulator-publish.yml -R cloudburrow/cloudburrow [--ref <branch>]`),
  builds both architectures on their own runners with `scripts/spanner-emulator-binaries.sh` and
  publishes them as this repository's prerelease `spanner-emulator-<version>`, never marked
  latest: the two archives, the licence bundle of each as `LICENSES-spanner-emulator-linux-<arch>.txt`,
  `SHA256SUMS` and a `prebuilt.json`. `<version>` is `scripts/spanner-emulator-binaries.sh
  -version`, `internal/spannerimage.Version`: the upstream tag and a hash of the patches,
  `Dockerfile.tail` and `licences/` (whose `bundle.sh` writes the licence bundle, #2719). It
  refuses a version that already has a release or tag, so a published build is never replaced. Its
  two build jobs are the only jobs over 15 minutes on this path, and unavoidably: Bazel's output
  base is many gigabytes in a BuildKit cache mount that no later job can resume from. Nothing
  waits on them.
- **Pinned in the repository.** `third_party/spanner-emulator/prebuilt.json` names the version, the
  release and each archive's SHA-256. After the workflow publishes, copy the release's
  `prebuilt.json` (also in the run's summary) over it in a pull request.
- **The release only downloads it.** `release.yml`'s `spanner-emulator` jobs (one an
  architecture, under 15 minutes, seconds in practice) fail unless the pin's version is this
  checkout's, a SHA-256 is pinned, the release has the archive, and the archive's SHA-256 is the
  pinned one. There is no fallback to a build of their own, a cache or an unpinned file. They hand
  the `build` jobs the same `spanner-emulator-linux-<arch>` artifacts as before, archive and
  `SHA256SUMS-<arch>`, which check the sums again and run `TestEmbeddedBuilds` with
  `CLOUDBURROW_REQUIRE_SPANNER_BUILDS=1`, holding each archive to the patches checked out.

So a change to the patches needs the workflow run, on its branch or on `main`, and the new pin,
before the next release: until then the release fails, naming the workflow. `ci.yml`'s `build` job
fetches the same pinned amd64 archive with the same script (#2336), so until then CI's test of the
patched emulator fails too.

## Releasing

A release goes out every one to two days on its own (#1898). `.github/workflows/scheduled-release.yml`
runs four times a day; [`scripts/scheduled-release.sh`](../scripts/scheduled-release.sh) decides,
and the release itself is `release.yml`, the same jobs a pushed tag runs: the CI gate, `make check`
in parallel parts, the builds, macOS signing and notarization, the smoke installs on every
platform, promotion to latest and the Homebrew tap.

**Which commit.** The newest commit on `main` whose own push run of `ci.yml` passed in full: every
job passed or was skipped by design, and the compatibility shards, the check that every compat test
ran in a shard, the integration suite and `ci-green` all passed. A pull request's `ci-green` is not
enough, because pull-request CI runs the fast jobs only, and a push run cancelled by the next push to
`main` proves nothing. `scripts/require-ci-green.sh --main-push <sha>` is the check, and
`release.yml` applies it to every release, a tag pushed by hand included. It tries each GitHub API
listing three times, and when a run's jobs cannot be listed (the jobs endpoint can answer HTTP 502
for a run with several attempts), it reads the latest check runs of the run's check suite instead.

**When.** Nothing happens when that commit is already tagged or is not newer than the last release,
or while the last release (its tag's date) is under 24 hours old. From 24 to 48 hours, the commit is
released only if it is `main`'s head, so a release does not go out while newer work is still in CI.
From 48 hours on, the newest fully green commit is released whatever `main`'s head is doing.

**A tag that was never released is released again first.** When the last tag is at least 4 hours
old and has no GitHub release (its run failed or was cancelled after the tag was pushed), the next
run releases that tag again, with its own commit and notes, before anything newer: the plan
outputs `retry=true`, the tag job is skipped, and the release job runs `release.yml` for the
existing tag (#2625). An API error other than "not found" while reading the release stops the run
instead. The build jobs no longer build the embedded Linux storage server and logging agent: one
`embedded-linux` job builds them for all four, as the `bigquery-emulator` job builds the BigQuery
emulator.

**A stale unreleased tag is skipped, not deleted** (#3062). v0.16.0 was tagged on 2026-12-09 and
never published: every retry built the tag's own tree, whose old `golang.org/x/net`, `etree` and
Go 1.27.4 made `release.yml`'s govulncheck run out of time or memory, so nothing newer went out for
a week. For a last tag with no release, `scripts/scheduled-release.sh` now decides, in order:

1. while a release run has not finished (any `release.yml` run not completed, or another
   `scheduled-release.yml` run in progress; this run and one queued behind it do not count),
   nothing: the run may yet publish it, and the reason names the run;
2. under 24 hours old (`STALE_AFTER`), it is released again, as above. The schedule runs every 6
   hours, so that is three retries, and 24 hours is the least time between releases anyway;
3. from 24 hours on, when a commit on `main` newer than the tag has passed `main`'s full CI run, the
   tag is skipped: it stays where it is, the plan outputs `skipped=<tag>` and logs a notice saying
   which tag and why (the run's summary too), and that commit is released as the next version
   after the tag on the usual rules (v0.17.0 after v0.16.0 when a feature landed). Its notes link the
   changes since the last tag with a published release (v0.15.0), and carry the skipped tag's
   entries, its `CHANGELOG.md` section at the commit (else its tag's generated notes), under "From
   vX.Y.Z (tagged, never released)";
4. with no such commit, the tag is released again, as before.

A dry run shows the decision without tagging: `gh workflow run scheduled-release.yml -R
cloudburrow/cloudburrow -f dry_run=true`, then read the plan job's log and summary.

**The upgrade promise and the Upgrade test gate the tag** (#3373, #3378). `v1.0.1`, `v1.0.2` and
`v1.0.3` shipped while every nightly run of the [Upgrade test](#the-upgrade-test) failed (12-minute
timeouts from 2026-12-18 to 20, then `CIReleases` naming the unpublished `v0.16.0`, #3368): the
release only needed `ci.yml` green, so the promise in each release's notes was never checked. And
`release.yml`'s `release-notes` job, which refuses while either of the two published releases
before the tag is missing from `CIReleases` (`scripts/upgrade-policy.sh`), ran after the tag was
pushed, so a refused release left a stale tag. After the plan, `scheduled-release.yml` now runs, in
order, for the plan's commit:

1. `promise` ("check the upgrade promise", under a minute): `scripts/upgrade-policy.sh <tag>` at the
   commit, with the repository's published releases. It fails, naming the release missing from
   `CIReleases`, and writes the notes' "Upgrading" section to the summary when it passes;
2. `upgrade` ("upgrade test"): `upgrade.yml`, called with `ref` set to the commit: from the newest
   published release and every `CIReleases` entry, every `CIParts` part, each job within 12 minutes
   and side by side (twenty-one jobs at most; 19m51s from start to end with warm caches, the
   longest job 8m45s, in run 51393729163; the AlloyDB RDKit steps add up to 24 minutes in a row
   when their cache is cold).

The `tag` job needs both and runs only when both succeeded (`needs.promise.result == 'success' &&
needs.upgrade.result == 'success'`, and no status function, so a failed, cancelled or skipped gate
skips it); so does the `release` job, which for a retry runs with no tag job. **force** skips
neither, and a **dry run** runs both: its run fails when either would refuse the release, and
passes only when the release would. The `upgrade.yml` that runs is the run's ref's (`main`'s for the
schedule); what it checks out, builds and tests is the commit's. `release.yml`, called by the
scheduled release, does not run the Upgrade test again. For a tag pushed by hand, its first job,
`require-ci-green`, also needs a successful `upgrade.yml` run on exactly the tagged commit that
upgraded from every release of the default list in every part (`scripts/require-upgrade-green.sh`;
a run by hand with `older` does not count), and fails otherwise, naming the commit: dispatch
`upgrade.yml` with `--ref <tag>`, then re-run the release's failed jobs. A manual dispatch of
`release.yml` reports the same as a warning. It is a step, not a called `upgrade.yml` job skipped
when the scheduled release calls `release.yml`: a skipped job before `verify` would skip every job
after it whose `if` has no status function, `publish` and `promote` among them. `release-notes`
still runs the policy, for the tag pushed by hand. test/install's
`TestScheduledReleaseTagNeedsTheUpgradeGate`, `TestScheduledReleaseDryRunRunsTheUpgradeGate`,
`TestReleaseRequiresTheUpgradeTest` and `TestRequireUpgradeGreen` keep this wiring: every job that
calls `release.yml` needs the Upgrade test's success.

**Dead OSV pins block the release** (#3262). v1.0.0 was tagged and built at a commit whose Debian
pin of the OSV database (`internal/osvscan/pins.go`, generation 1797109413407479 of 2026-12-12) OSV
no longer served, and no earlier release had mirrored it, so `release.yml`'s `osv-mirror` job failed
after the release was published. Before it tags, and before it releases an unreleased tag again,
`scripts/scheduled-release.sh` now checks the commit's own pins (`git show <sha>:internal/osvscan/pins.go`)
with `scripts/osv-mirror.sh check`: for each mirrored ecosystem (`osvscan.Mirrored`; not Ubuntu),
`tools/osvmirror check` asks the sources `osv-mirror.sh stage` would try for that tag, OSV's bucket at
the pinned generation and then the asset of the five newest earlier releases, for the first byte
only (`Range: bytes=0-0`, checking the size the answer gives against the pin), each request bounded
to 30 seconds and the whole check to 5 minutes. The plan job builds the tool once (`OSVMIRROR`).
When any pin is served by none, nothing is tagged or released again: the plan outputs `blocked`,
its `reason`, its `::error` and the run's summary name each missing ecosystem and generation
("Debian generation 1797109413407479"), and the plan job fails, a dry run and **force** included. A
check that fails without an answer blocks too. The fix is fresher pins on `main`: land the newest
`auto/osv-pins-*` branch from `osv-pins.yml` (below), or run `go run ./tools/osvmirror bump`, then
run the release again. An unreleased tag with dead pins is skipped on the usual rule once it is 24
hours old and a newer commit has passed `main`'s full CI run. To check a tree by hand: `go run
./tools/osvmirror check` (this tree's pins, upstream only) or `GITHUB_REPOSITORY=cloudburrow/cloudburrow
sh scripts/osv-mirror.sh check <next tag> internal/osvscan/pins.go`.

**Notes go from job to job as a file** (#3459): the plan job's `scheduled-release-notes` artifact,
never a job output, which GitHub drops whole, with only a warning, when it looks as if it holds a
secret. v1.0.5's notes describe credentials, so its tag was pushed without them and `release.yml`
refused it. The `promise` job, which a dry run runs too, fails unless the notes arrived, and the tag
job tags nothing without them. A tag that has no notes can never be released: it is not retried but
skipped, whatever its age, once a newer commit has passed `main`'s full CI run, and the next
version's notes hold every entry since the last published release.

**Notes that do not fit.** A GitHub release body holds at most 125,000 characters, and the tag job
passes the notes in one command argument, which Linux caps at 128 KiB. Notes over 115,000 bytes
(`NOTES_MAX`) keep as many of the new entries, in order, as fit, and then say how many more there
are and link `CHANGELOG.md` at the release's commit; a skipped tag's entries are always kept. The
entries added after v0.16.0 came to 152 KB.

A hand-written `## [X.Y.Z]` section in `CHANGELOG.md` wins over the tag's notes
(`scripts/release-notes.sh`), so release.yml's publish step fits the body again: over 120,000 bytes
(`NOTES_BODY_MAX`), it keeps as many of the section's entries, in order, as fit and links
`CHANGELOG.md` at the tag for the rest. The code is inline in the step, not a script, since the step
checks out the tag, which may predate it. v1.0.0's 300-entry section came to 197 KB, and GitHub
refused the release (#3259).

**Which version.** While CloudBurrow is before 1.0, a minor bump (`v0.3.0` to `v0.4.0`) when a
feature branch landed since the last tag, else a patch bump (`v0.3.0` to `v0.3.1`). A feature
branch landed when any merge commit in `<last tag>..<commit>` merged a branch named `feat/...`: a
landing's `Merge feat/1799-nl (...) into Landing 149`, a pull request's `Merge pull request #N
from cloudburrow/feat/...`, or `Merge branch 'feat/...'`. The rule reads branch names git records
in every merge, so it needs no API, label or issue lookup; name a branch `fix/...` when it only
corrects behaviour. The major version never moves on its own.

**Release notes.** Nothing is committed to `main`. The notes are what `CHANGELOG.md` says at the
release's commit: its `## [X.Y.Z]` section for the version when one was written, else the entries
added under **Unreleased** since the last tag (`scripts/release-notes.sh --unreleased`), under their
`###` headings. They are stored as the annotated tag's message, after a line linking the commit and
the full diff, and before a collapsed list of the pull requests that leaves out the ones that only
fix CI or the tests (titles starting "Fix main CI" or "CI:", or naming "Landing N", "round N",
"flaky" or "main run N"). Branch names, merge subjects and issue titles are never used: they name
work in progress and problems, not what a release does. `scripts/release-notes.sh` uses a tag's
`## [X.Y.Z]` section of `CHANGELOG.md` when there is one, and otherwise the tag message, if it
starts with the generated-notes marker and holds at least one entry.

**An empty Unreleased blocks the release.** With no entry added under **Unreleased** since the last
tag, nothing is tagged: the plan job fails with "CHANGELOG Unreleased is empty", in a dry run too,
so dispatching with **dry run** ticked first shows whether the entries are there. Write them in a
pull request to `main` (for users, one per feature or fix, naming the issue), land it, and run the
release again. So the notes are only as good as the entries landings add
([CONTRIBUTING.md](../CONTRIBUTING.md#landings)).

**Starting a release without the schedule.** Actions › Scheduled release › Run workflow:

- with **dry run** ticked (the default), it decides and shows the commit, the version and the notes
  in the run's summary, and tags and releases nothing;
- untick **dry run** to release for real, on the same rules;
- tick **force** to skip the 24 and 48 hour rules (the commit must still have passed `main`'s full CI
  run and be newer than the last release);
- set **version** (`vX.Y.Z`, newer than the last tag) to choose the version, for example `v1.0.0`.

The same from a shell: `gh workflow run scheduled-release.yml -R cloudburrow/cloudburrow -f
dry_run=false -f force=true`.

**Skipping releases.** Set the repository variable `RELEASE_SCHEDULE_PAUSED` to `true` to pause the
schedule (a manual run still works), or disable the workflow with `gh workflow disable
scheduled-release.yml`. A commit that should not be released needs nothing: a newer green commit
replaces it at the next run.

**By hand.** Pushing a `vX.Y.Z` tag still releases, through the same gate: the tagged commit needs
`main`'s full CI run and a passing full Upgrade test run (#3373, above). `release.yml`'s own manual dispatch remains a dry run that builds the
archives and renders a tag's notes, and publishes nothing.

**The checks before anything is built.** `release.yml` runs what `make check` runs (fmt-check,
vet and all of `make test-race`), plus `go mod verify`, `govulncheck ./...` and the tag's release
notes, at the release's ref (`RELEASE_REF`) on the release's exact Go (`toolchain.goRelease`). Until
#3070 that was one `verify` job of 75 to 80 minutes: `make check` took about 55 and govulncheck the
rest, and every v0.16.0 retry died in it (#3062). It is now parallel jobs within 15 minutes each
(test/install's `TestReleaseVerifyIsSplitWithin15Minutes`), split as `ci.yml` splits the same
checks for its Linux Go 1.27 row (estimates from those jobs on `ubuntu-latest`, main runs
49454393724, 49787124439 and 49942834446):

| Job | Runs | ci.yml job it follows | Time there |
| --- | --- | --- | --- |
| `verify-vet` | `make fmt-check`, `make vet` | `check` (which does four more checks) | 6-7 min |
| `verify-race-warm` (3) | `go build -race` of `scripts/race-warm.sh pkgs <i>`, cache uploaded | `race-warm` | 2-4 min |
| `verify-race-binary` | merges the 3 caches, `go test -c -race ./cmd/cloudburrow/` | `race-binaries` | 4-9 min |
| `verify-unit` (17) | `make test-race-part` for every `scripts/race-shards.sh` part but `cli-*` | `unit` | 2-7 min |
| `verify-unit-cli` (2) | `cli-1`, `cli-2` from the race binary (`CLI_RACE_TEST`) | `unit-cli` | 2 min |
| `verify-modules` | `go mod verify`, `govulncheck ./...` | `modules` | 2 min |
| `release-notes` | `scripts/release-notes.sh` and `scripts/upgrade-policy.sh` for the tag | (was verify's last step) | under 1 min |

The longest chain is `verify-race-warm`, `verify-race-binary`, then `verify-unit-cli`: about 10
to 15 minutes, against the old job's 55 or more. `verify` itself is now a gate that `needs` every
part and does nothing else, so it runs only when all of them passed; `runtime-image`,
`litert-lm-macos` and `build` (and so everything after) still need `verify`. govulncheck runs
alone on its runner: on `main`'s dependencies it peaks at 10.9 to 11.5 GB RSS (16 GB runners), it
runs with `GOMEMLIMIT=12GiB`, and the step writes its peak to the run's summary, so growth shows
before it kills a runner. Without a cached ISO/IEC 14496-26 download the release's race parts skip
the same conformance tests the old `make check` skipped.

**Trying the verify jobs without releasing.** `release.yml`'s manual dispatch is a dry run, and
its `verify_only` input (#3070) cuts it down to the checks: `require-ci-green` (the commit needs a
successful `ci-green`, which a pull request's CI gives its head, and warns without a passing
Upgrade test run of the commit), every verify part, the gate, and nothing after. `litert-lm-macos` (a macOS build of up to 150 minutes), the emulator and embedded
builds, `build` and so `sign-macos` are skipped; `runtime-image` and every publishing job run only
for a tag anyway. From a branch: `gh workflow run release.yml -R cloudburrow/cloudburrow --ref
<branch> -f verify_only=true -f tag=v1.0.3` (`tag` only picks the notes `release-notes` renders;
leave it out to skip them; the two published releases before it must be in the branch's
`CIReleases`, as for a release). Without `verify_only` the dry run also builds and, with the signing
secrets set, signs and notarizes the macOS archives, publishing nothing. Only the maintainer
dispatches `release.yml`; workers never do.

### The vulnerability scanner's mirror and pins

Artifact Registry's vulnerability scanning (#1912) runs Google's OSV-Scanner against snapshots of
the OSV database pinned by object generation and SHA-256 (`internal/osvscan/pins.go`,
`dependencies.json` `scanning`). OSV keeps an old generation for only about a week, so (#1917):

- **Each release mirrors its pins.** `release.yml`'s `osv-mirror` job, after `publish`, runs
  `scripts/osv-mirror.sh stage` (`tools/osvmirror stage`): it downloads the four OSV-Scanner
  binaries and the pinned snapshots of Alpine, Debian, Go, Maven, npm and PyPI, from upstream
  first and then from the five newest earlier releases (the asset names carry the SHA-256, so the
  same name is the same bytes), checks every file against the pin at the release's tag, and
  uploads them (about 600 MB) with `osv-mirror-SHA256SUMS` and `osv-mirror-NOTICE.txt`. Only the
  workflow's `GITHUB_TOKEN`. `cloudburrow prefetch --vulnerability-scanning` tries its own
  release's copy, then the latest release's, then upstream. It does not gate `promote`: a
  release without its mirror still prefetches from upstream while OSV serves its pins, and the
  job failing means the pins are older than OSV's week and no earlier release has them. The
  scheduled release checks the same sources before it tags, so that no longer happens after a
  release is built ([Releasing](#releasing), "Dead OSV pins block the release").
- **Ubuntu is not mirrored**: 820 MB, more than twice the six above together, on a release
  every one to two days. [Install](install.md) says what prefetch does without it.
- **The pins move every few days.** `.github/workflows/osv-pins.yml` runs daily; once the pins are
  three days old, `tools/osvmirror bump` reads each archive's live generation from the bucket's
  metadata, downloads and hashes it, and rewrites `pins.go` and `dependencies.json` together; the
  unit tests check they agree; `scripts/osv-mirror.sh propose` pushes the change to a branch
  `auto/osv-pins-<date>` with the workflow's `GITHUB_TOKEN` and opens a pull request. This
  repository does not let GitHub Actions create pull requests ("Allow GitHub Actions to create
  and approve pull requests" is off), so `gh pr create` is refused and the script files (or
  updates) an issue titled `OSV database pins: move to <date>` linking the branch instead. A push
  with `GITHUB_TOKEN` starts no CI run: land the branch like any other, and its landing's CI checks
  it. To move the pins now: Actions > OSV database pins > Run workflow, with `min_age` 0.
- **CI scans for real.** The compatibility job's `run` shard prefetches the scanner and the
  Alpine snapshot into the instance's prefetch cache before `up` (`tools/osvmirror fetch`, about
  67 MB), from an Actions cache keyed by `pins.go`, else the latest release's mirror, else
  upstream, and sets `CLOUDBURROW_TEST_OSV_REQUIRED`, so the scanning compat tests fail rather
  than skip without it.
