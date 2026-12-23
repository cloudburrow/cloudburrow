#!/usr/bin/env bash
# compat-env.sh: the CLOUDBURROW_TEST_* environment test/compat reads, from a
# running instance (#711). It is the only place the mapping from an instance
# to those variables is written down: test/compat/README.md tells developers
# to use it, and ci.yml's compat shards and arm64.yml use it, so the two
# cannot drift. test/repo fails when a variable appears in test/compat that
# this script does not set and is not a listed exception.
#
#   cloudburrow up --detach --name ct --state-dir "$PWD/state"
#   cloudburrow wait --name ct --state-dir "$PWD/state"
#   eval "$(scripts/compat-env.sh --name ct --state-dir "$PWD/state")"
#   make test-compat
#
# Usage: scripts/compat-env.sh [options] [--] [cloudburrow flags...]
#
# The cloudburrow flags are the ones the instance was started with, the same
# ones `cloudburrow env` takes. The first argument that is not an option below
# starts them; `--` also does.
#
# Options:
#   --only A,B,...   only these variables, with or without the
#                    CLOUDBURROW_TEST_ prefix; the default is every one
#   --strict         fail, naming it, when a selected variable is empty or is
#                    a port of 0; without it, an empty variable is left out
#                    (its tests skip) and named on stderr
#   --plain          NAME=value lines, for env(1) or mapfile, instead of
#                    export statements for eval; the values are not
#                    shell-quoted, so never source them (a warning names
#                    each value a shell would split or expand)
#   --list           print every variable this script can set, and exit
#   --cli PATH       the cloudburrow binary; default bin/cloudburrow in this
#                    checkout, else bin/cloudburrow-onnx (what `make
#                    build-onnx` writes), else cloudburrow on PATH
#   --gcloud PATH    CLOUDBURROW_TEST_GCLOUD; default gcloud on PATH
#   --tofu PATH      CLOUDBURROW_TEST_TOFU; default tofu on PATH
#   --env-json F     `cloudburrow env --format json` already written to F
#   --status-json F  `cloudburrow status --format json` already written to F
#   --runtime-json F the instance's runtime file; default up.json in its
#                    instance directory
#
# Sources, each read only when a selected variable needs it:
#   env      `cloudburrow env --format json`: the SDK endpoints, and the ADC
#            fixture, whose directory is the instance directory
#   runtime  up.json in the instance directory: the addresses the running
#            `up` bound for the services with no emulator variable
#   status   `cloudburrow status --format json`: the kind cluster's name
#   files    the instance directory's admin-token and kubeconfig, and up.log
#            for the local AI endpoint
# Requires bash and jq.
set -euo pipefail

usage() { sed -n '/^# Usage:/,/^# Requires/p' "$0" | sed 's/^# \{0,1\}//' >&2; }

# Every variable this script sets, and where each comes from. The order is
# the order of the output.
ALL=(
  CREDENTIALS KUBECONFIG CLUSTER CONTROL METADATA CONSOLE ADMIN_TOKEN CLI CLI_ARGS
  STORAGE CORS_ORIGIN PUBSUB TASKS SECRETS SCHEDULER RUN KMS LOGGING RESOURCEMANAGER SERVICEUSAGE APIKEYS RUN_APIKEYS STORAGE_BATCH STORAGE_INSIGHTS STORAGE_TRANSFER
  RUN_STORAGE RUN_PUBSUB RUN_FIRESTORE RUN_DATASTORE RUN_GKE RUN_MEMORYSTORE_ADMIN RUN_KMS RUN_SCHEDULER RUN_LOGGING RUN_TRACE RUN_BIGQUERY RUN_SQLADMIN TASKS_LOGGING PUBSUB_MONITORING BIGQUERY_RESOURCEMANAGER LOGGING_RESOURCEMANAGER RUN_RESOURCEMANAGER SQL_RESOURCEMANAGER MEMORYSTORE_RESOURCEMANAGER FIRESTORE_RESOURCEMANAGER RUN_SERVICEUSAGE SQL_SERVICEUSAGE GKE_SERVICEUSAGE RUN_MYSQL SINK_LOGGING STORAGE_LOGGING SINK_STORAGE SINK_PUBSUB FIRESTORE_STORAGE BQML_STORAGE
  CMEK_KMS RUN_LOCALAI CLOUDSQL_SECRETS NOPUBSUB_STORAGE SQL_LOGGING APPENGINE_URL SCALE_RUN SCALE_SECRETS SQL_PRIVATECA MEMORYSTORE_PRIVATECA SQL_COMPUTE MEMORYSTORE_COMPUTE RUN_COMPUTE IAM_ENFORCEMENT SQL_MONITORING RUN_MONITORING FILESTORE_BACKUPDR ALLOYDB_BIGQUERY VM_STORAGE
  SPANNER SPANNER_REST DATASTORE FIRESTORE FIRESTORE_MONGODB FIRESTORE_MONGODB_CA BIGTABLE MEMORYSTORE MEMORYSTORE_ADMIN MEMORYSTORE_PROJECT MYSQL MYSQL_PASSWORD CLOUDSQL CLOUDSQL_PASSWORD SQLADMIN CLOUDSQL_CONNECTOR BACKUPDR PRIVATECA GKE MONITORING COMPUTE CLOUDDNS DATATRANSFER ANALYTICSHUB DATALINEAGE WORKFLOWS FIREBASERULES PARAMETERMANAGER DATAFORM APPHUB TRACE DATAPROC DATAFLOW DATAMIGRATION DATASTREAM WORKSTATIONS WORKSTATIONS_CA ALLOYDB ALLOYDB_CONNECTOR ALLOYDB_TLS ALLOYDB_CA FILESTORE MANAGEDKAFKA MANAGEDKAFKA_BROKERS MANAGEDKAFKA_CA MANAGEDKAFKA_MTLS
  SERVICEDIRECTORY
  ALLOYDB_OMNI_RELAY ALLOYDB_OMNI_KEYS
  BIGQUERY BIGQUERY_STORAGE BIGQUERY_PROJECT
  LOCALAI PREDICTION EMBEDDINGS GCLOUD TOFU
)

only="" strict="" plain="" cli="" gcloud="" tofu=""
env_file="" status_file="" runtime_file=""
set_gcloud="" set_tofu=""
while [ $# -gt 0 ]; do
  case "$1" in
    --only) only=${2:?--only needs a list}; shift 2 ;;
    --only=*) only=${1#*=}; shift ;;
    --strict) strict=1; shift ;;
    --plain) plain=1; shift ;;
    --list) printf 'CLOUDBURROW_TEST_%s\n' "${ALL[@]}"; exit 0 ;;
    --cli) cli=${2:?--cli needs a path}; shift 2 ;;
    --gcloud) gcloud=${2?--gcloud needs a path}; set_gcloud=1; shift 2 ;;
    --tofu) tofu=${2?--tofu needs a path}; set_tofu=1; shift 2 ;;
    --env-json) env_file=${2:?--env-json needs a file}; shift 2 ;;
    --status-json) status_file=${2:?--status-json needs a file}; shift 2 ;;
    --runtime-json) runtime_file=${2:?--runtime-json needs a file}; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    --) shift; break ;;
    *) break ;;
  esac
done
# The instance's flags, as `cloudburrow env` and `status` take them. Every
# expansion of an array that can be empty is guarded, for bash 3.2's set -u.
FLAGS=("$@")

command -v jq >/dev/null || { echo "compat-env: jq is required" >&2; exit 1; }

if [ -z "$cli" ]; then
  here=$(cd "$(dirname "$0")/.." && pwd)
  if [ -x "$here/bin/cloudburrow" ]; then cli="$here/bin/cloudburrow"
  elif [ -x "$here/bin/cloudburrow-onnx" ]; then cli="$here/bin/cloudburrow-onnx"
  else cli=$(command -v cloudburrow || true); fi
fi
# CLOUDBURROW_TEST_CLI is run from the test's own directory, so absolute.
case "$cli" in
  "") ;;
  /*) ;;
  */*) cli="$(cd "$(dirname "$cli")" && pwd)/$(basename "$cli")" ;;
  *) cli=$(command -v "$cli" || echo "$cli") ;;
esac
[ -n "$set_gcloud" ] || gcloud=$(command -v gcloud || true)
[ -n "$set_tofu" ] || tofu=$(command -v tofu || true)

# The selection, prefix stripped, each checked against ALL.
if [ -n "$only" ]; then
  IFS=', ' read -r -a SELECTED <<< "$only"
else
  SELECTED=("${ALL[@]}")
fi
for i in "${!SELECTED[@]}"; do
  n=${SELECTED[$i]#CLOUDBURROW_TEST_}
  case " ${ALL[*]} " in
    *" $n "*) SELECTED[i]=$n ;;
    *) echo "compat-env: CLOUDBURROW_TEST_$n is not a variable this script sets (see --list)" >&2; exit 2 ;;
  esac
done

# The sources, loaded once, when first needed.
ENV_JSON="" STATUS_JSON="" RUNTIME_JSON="" INSTANCE_DIR="" RUNTIME_PATH=""
need_env() {
  [ -z "$ENV_JSON" ] || return 0
  if [ -n "$env_file" ]; then
    ENV_JSON=$(cat "$env_file")
  else
    [ -n "$cli" ] || { echo "compat-env: no cloudburrow binary; pass --cli" >&2; exit 1; }
    ENV_JSON=$("$cli" env ${FLAGS[@]+"${FLAGS[@]}"} --format json) ||
      { echo "compat-env: \`cloudburrow env ${FLAGS[*]+${FLAGS[*]}} --format json\` failed; is the instance running?" >&2; exit 1; }
  fi
  # The ADC fixture is written to the instance directory (metadata.WriteADC),
  # wherever --state-dir, CLOUDBURROW_STATE_DIR or a config file put it.
  local adc
  adc=$(jq -r '.GOOGLE_APPLICATION_CREDENTIALS // empty' <<< "$ENV_JSON")
  [ -z "$adc" ] || INSTANCE_DIR=$(dirname "$adc")
}
need_runtime() {
  [ -z "$RUNTIME_PATH" ] || return 0
  if [ -n "$runtime_file" ]; then
    RUNTIME_PATH=$runtime_file
  else
    need_env
    RUNTIME_PATH=${INSTANCE_DIR:-.}/up.json
  fi
  RUNTIME_JSON=$(cat "$RUNTIME_PATH" 2>/dev/null || true)
  [ -n "$RUNTIME_JSON" ] || RUNTIME_JSON='{}'
}
need_status() {
  [ -z "$STATUS_JSON" ] || return 0
  if [ -n "$status_file" ]; then
    STATUS_JSON=$(cat "$status_file")
  else
    # 0 ready, 3 not running, 4 not ready: each still prints the report.
    local rc=0
    STATUS_JSON=$("$cli" status ${FLAGS[@]+"${FLAGS[@]}"} --format json) || rc=$?
    case "$rc" in 0|3|4) ;; *) echo "compat-env: \`cloudburrow status --format json\` exited $rc" >&2; exit 1 ;; esac
  fi
}
from_env() { need_env; VALUE=$(jq -r "$1" <<< "$ENV_JSON"); }
from_runtime() { need_runtime; VALUE=$(jq -r "$1" <<< "$RUNTIME_JSON"); }
# The instance's kubeconfig: --kubeconfig among the flags, else the one `up`
# writes to the instance directory. Never the developer's default.
kubeconfig_path() {
  local i
  for ((i = 0; i < ${#FLAGS[@]}; i++)); do
    case "${FLAGS[$i]}" in
      --kubeconfig|-kubeconfig) VALUE=${FLAGS[$((i + 1))]:-}; return ;;
      --kubeconfig=*|-kubeconfig=*) VALUE=${FLAGS[$i]#*=}; return ;;
    esac
  done
  need_env
  VALUE=${INSTANCE_DIR:+$INSTANCE_DIR/kubeconfig}
}

# The first origin the instance was started with --cors-allow-origin for
# (#677), from the flags; empty when it was given none.
cors_origin() {
  local i v=""
  for ((i = 0; i < ${#FLAGS[@]}; i++)); do
    case "${FLAGS[$i]}" in
      --cors-allow-origin|-cors-allow-origin) v=${FLAGS[$((i + 1))]:-} ;;
      --cors-allow-origin=*|-cors-allow-origin=*) v=${FLAGS[$i]#*=} ;;
      *) continue ;;
    esac
    break
  done
  VALUE=${v%%,*}
}

# flag_value <name>: the value the instance was started with --<name> for,
# from the flags; empty when it was given none.
flag_value() {
  local i v=""
  for ((i = 0; i < ${#FLAGS[@]}; i++)); do
    case "${FLAGS[$i]}" in
      "--$1"|"-$1") v=${FLAGS[$((i + 1))]:-} ;;
      "--$1="*|"-$1="*) v=${FLAGS[$i]#*=} ;;
      *) continue ;;
    esac
    break
  done
  VALUE=$v
}

# The tests run the CLI with CLOUDBURROW_TEST_CLI_ARGS from test/compat, not
# from here, so a relative state directory would name another one.
warn_relative_state_dir() {
  local i d
  for ((i = 0; i < ${#FLAGS[@]}; i++)); do
    case "${FLAGS[$i]}" in
      --state-dir|-state-dir) d=${FLAGS[$((i + 1))]:-} ;;
      --state-dir=*|-state-dir=*) d=${FLAGS[$i]#*=} ;;
      *) continue ;;
    esac
    case "$d" in
      /*) ;;
      *) echo "compat-env: --state-dir $d is relative, but the tests run the CLI from test/compat; pass an absolute path" >&2 ;;
    esac
  done
}

# The flags naming this instance, for CLOUDBURROW_TEST_CLI_ARGS (#927). The
# tests split the value on whitespace, so a flag with whitespace in it is
# refused rather than split into two. It always names the instance and its
# state directory: without them, a test's `cloudburrow` resolves them from
# its own environment, which can name the default instance, and gcloud
# created resources on a developer's instance that way. Missing ones come
# from the instance directory env reports (the ADC fixture's directory,
# <state dir>/<name>). test/compat's TestMain checks the result against the
# endpoints before any test runs.
cli_args() {
  local i f has_name="" has_state=""
  for ((i = 0; i < ${#FLAGS[@]}; i++)); do
    f=${FLAGS[$i]}
    case "$f" in
      *[[:space:]]*)
        echo "compat-env: the flag \"$f\" contains whitespace, which CLOUDBURROW_TEST_CLI_ARGS cannot carry: the tests split it on whitespace" >&2
        exit 1 ;;
      --name|-name|--name=*|-name=*) has_name=1 ;;
      --state-dir|-state-dir|--state-dir=*|-state-dir=*) has_state=1 ;;
    esac
  done
  VALUE="${FLAGS[*]+${FLAGS[*]}}"
  [ -n "$has_name" ] && [ -n "$has_state" ] && return
  need_env
  if [ -z "$INSTANCE_DIR" ]; then
    echo "compat-env: CLOUDBURROW_TEST_CLI_ARGS: the flags name no --name and --state-dir, and env reports no instance directory to take them from" >&2
    exit 1
  fi
  case "$INSTANCE_DIR" in
    *[[:space:]]*) echo "compat-env: the instance directory $INSTANCE_DIR contains whitespace, which CLOUDBURROW_TEST_CLI_ARGS cannot carry" >&2; exit 1 ;;
  esac
  [ -n "$has_name" ] || VALUE="${VALUE:+$VALUE }--name $(basename "$INSTANCE_DIR")"
  [ -n "$has_state" ] || VALUE="$VALUE --state-dir $(dirname "$INSTANCE_DIR")"
}

# value <name>: sets VALUE to the variable's value, empty when the instance
# has none.
value() {
  VALUE=""
  case "$1" in
    # The generated ADC fixture, for the official auth library test (#346).
    # The harness refuses GOOGLE_APPLICATION_CREDENTIALS itself; the test sets
    # it only for its own call.
    CREDENTIALS) from_env '.GOOGLE_APPLICATION_CREDENTIALS // empty' ;;
    # The instance's own kubeconfig and kind cluster, for the tests that
    # restart a backend, run a pod or load a fixture image (#346).
    KUBECONFIG) kubeconfig_path; [ -s "$VALUE" ] || VALUE="" ;;
    CLUSTER) need_status; VALUE=$(jq -r '.cluster.name // empty' <<< "$STATUS_JSON") ;;
    # The admin API, the metadata server (which also serves IAM Credentials,
    # #303) and the console are not SDK endpoints: the runtime file records
    # the addresses they bound.
    CONTROL) from_runtime '.endpoints.control // empty' ;;
    METADATA) from_runtime '.endpoints.metadata // empty' ;;
    CONSOLE) from_runtime '.endpoints.console // empty' ;;
    # The admin token every /admin call needs (#553), which `up` keeps
    # owner-only in the instance directory.
    ADMIN_TOKEN) need_env; [ -z "$INSTANCE_DIR" ] || [ ! -r "$INSTANCE_DIR/admin-token" ] || VALUE=$(cat "$INSTANCE_DIR/admin-token") ;;
    # The CLI and the flags naming this instance, for tests that drive a
    # cloudburrow command, such as `cloudburrow terraform`.
    CLI) VALUE=$cli ;;
    CLI_ARGS) cli_args; warn_relative_state_dir ;;
    # NOPUBSUB_STORAGE, CMEK_KMS and CLOUDSQL_SECRETS: the shards' names for a
    # service beside their own (#1568), as RUN_STORAGE and the rest.
    # BQML_STORAGE: BigQuery ML's imported models' bucket, in emulators (#1761).
    # VM_STORAGE: the computevms shard's, for a VM guest's read through the
    # Google API relay (#2689).
    STORAGE|RUN_STORAGE|SINK_STORAGE|FIRESTORE_STORAGE|NOPUBSUB_STORAGE|BQML_STORAGE|VM_STORAGE) from_env '.STORAGE_EMULATOR_HOST // empty' ;;
    # An origin the storage server answers beyond loopback ones (#677).
    CORS_ORIGIN) cors_origin ;;
    # Where Cloud Tasks and Cloud Scheduler deliver App Engine targets
    # (#1506), from the flags; empty when the instance was given none.
    APPENGINE_URL) flag_value appengine-url ;;
    # Whether the instance enforces IAM (#1879): `up --iam-enforcement`, as the
    # runtime file records it; the enforcement tests skip unless it is on.
    IAM_ENFORCEMENT) from_runtime '.iamEnforcement // empty' ;;
    PUBSUB|RUN_PUBSUB|SINK_PUBSUB) from_env '.PUBSUB_EMULATOR_HOST // empty' ;;
    # Cloud Tasks, Secret Manager and Cloud Run have no emulator variable.
    TASKS) from_runtime '.endpoints.tasks // empty' ;;
    # SCALE_RUN and SCALE_SECRETS: the scale shard's names for Cloud Run and
    # Secret Manager (#1821), which only its minutes-long tests read, so
    # they run there and not a second time in the run and storage shards.
    SECRETS|CLOUDSQL_SECRETS|SCALE_SECRETS) from_runtime '.endpoints.secretmanager // empty' ;;
    RUN|SCALE_RUN) from_runtime '.endpoints.run // empty' ;;
    SCHEDULER|RUN_SCHEDULER) from_env '.CLOUDBURROW_SCHEDULER_ENDPOINT // empty' ;;
    KMS|RUN_KMS|CMEK_KMS) from_env '.CLOUDBURROW_KMS_ENDPOINT // empty' ;;
    # SQL_LOGGING: the sql shard's name for Cloud Logging, for Backup and
    # DR's job logs (#1924); LOGGING is not exported there.
    LOGGING|RUN_LOGGING|TASKS_LOGGING|SINK_LOGGING|SQL_LOGGING|STORAGE_LOGGING) from_env '.CLOUDBURROW_LOGGING_ENDPOINT // empty' ;;
    # BIGQUERY_RESOURCEMANAGER: the same, for BigQuery's JOBS_BY_FOLDER test
    # in the emulators shard, and LOGGING_RESOURCEMANAGER, for the Logging
    # folder and organization tests in served, and SQL_RESOURCEMANAGER, for
    # the purged project's Cloud SQL and Backup and DR's folders in sql
    # (#1568), and MEMORYSTORE_RESOURCEMANAGER, for the IAM auth tests'
    # principals in memorystore (#1614), and FIRESTORE_RESOURCEMANAGER, for
    # the Firestore with MongoDB compatibility tests' grants in emulators
    # (#1761), so the Resource Manager suite stays in storage.
    RESOURCEMANAGER|BIGQUERY_RESOURCEMANAGER|LOGGING_RESOURCEMANAGER|RUN_RESOURCEMANAGER|SQL_RESOURCEMANAGER|MEMORYSTORE_RESOURCEMANAGER|FIRESTORE_RESOURCEMANAGER) from_env '.CLOUDBURROW_RESOURCEMANAGER_ENDPOINT // empty' ;;
    # Service Usage (#1352), always served beside Resource Manager;
    # SQL_SERVICEUSAGE, the sql shard's name for it, for gcloud privateca's
    # generateServiceIdentity, and GKE_SERVICEUSAGE, the gke shard's, so the
    # Service Usage suite stays in storage.
    SERVICEUSAGE|RUN_SERVICEUSAGE|SQL_SERVICEUSAGE|GKE_SERVICEUSAGE) from_env '.CLOUDBURROW_SERVICEUSAGE_ENDPOINT // empty' ;;
    # The API Keys API (#1915), always served beside it; RUN_APIKEYS, the
    # run shard's name for it, for the keys Cloud Build's webhook URLs
    # carry, so the API Keys suite stays in storage.
    APIKEYS|RUN_APIKEYS) from_env '.CLOUDBURROW_APIKEYS_ENDPOINT // empty' ;;
    # The Cloud Storage companion APIs (#1957), served beside Cloud Storage.
    STORAGE_BATCH) from_env '.CLOUDBURROW_STORAGEBATCHOPERATIONS_ENDPOINT // empty' ;;
    STORAGE_INSIGHTS) from_env '.CLOUDBURROW_STORAGEINSIGHTS_ENDPOINT // empty' ;;
    STORAGE_TRANSFER) from_env '.CLOUDBURROW_STORAGETRANSFER_ENDPOINT // empty' ;;
    SPANNER) from_env '.SPANNER_EMULATOR_HOST // empty' ;;
    # Spanner's REST API, which the Terraform provider uses (#1331).
    SPANNER_REST) from_env '.CLOUDBURROW_SPANNER_REST_ENDPOINT // empty' ;;
    DATASTORE|RUN_DATASTORE) from_env '.DATASTORE_EMULATOR_HOST // empty' ;;
    FIRESTORE|RUN_FIRESTORE) from_env '.FIRESTORE_EMULATOR_HOST // empty' ;;
    # Firestore with MongoDB compatibility's wire protocol (#1703).
    FIRESTORE_MONGODB) from_env '.CLOUDBURROW_FIRESTORE_MONGODB_ENDPOINT // empty' ;;
    # Its CA certificate's file, for tlsCAFile: TLS only (#1738).
    FIRESTORE_MONGODB_CA) from_env '.CLOUDBURROW_FIRESTORE_MONGODB_CA_FILE // empty' ;;
    BIGTABLE) from_env '.BIGTABLE_EMULATOR_HOST // empty' ;;
    # Memorystore, Cloud SQL for MySQL and Cloud SQL for PostgreSQL from the
    # host and port variables env exports for each (#296, #297, #584).
    MEMORYSTORE) from_env 'if .REDIS_HOST and .REDIS_PORT then "\(.REDIS_HOST):\(.REDIS_PORT)" else empty end' ;;
    # The admin API (#1302), and the project its one instance is in.
    MEMORYSTORE_ADMIN|RUN_MEMORYSTORE_ADMIN) from_env '.CLOUDBURROW_MEMORYSTORE_ENDPOINT // empty' ;;
    MEMORYSTORE_PROJECT) from_env '.GOOGLE_CLOUD_PROJECT // empty' ;;
    # RUN_MYSQL: the same, for the run shard's Cloud SQL for MySQL volume
    # (#1568), so the MySQL suite stays in sql.
    MYSQL|RUN_MYSQL) from_env 'if .MYSQL_HOST and .MYSQL_PORT then "\(.MYSQL_HOST):\(.MYSQL_PORT)" else empty end' ;;
    MYSQL_PASSWORD) from_env '.MYSQL_PASSWORD // empty' ;;
    CLOUDSQL) from_env 'if .PGHOST and .PGPORT then "\(.PGHOST):\(.PGPORT)" else empty end' ;;
    # The cloudburrow user's generated password, which the server checks (#2208).
    CLOUDSQL_PASSWORD) from_env '.PGPASSWORD // empty' ;;
    # The Cloud SQL Admin API over both servers (#1301).
    SQLADMIN|RUN_SQLADMIN) from_env '.CLOUDBURROW_SQLADMIN_ENDPOINT // empty' ;;
    # The Backup and DR Service over the Admin API's backups (#1433).
    # FILESTORE_BACKUPDR: the served and gke shards' name for it (#1524),
    # whose Filestore instances it protects, so its suites stay in sql.
    BACKUPDR|FILESTORE_BACKUPDR) from_env '.CLOUDBURROW_BACKUPDR_ENDPOINT // empty' ;;
    # Certificate Authority Service (#1834), gRPC and JSON on one port.
    # SQL_PRIVATECA: the sql shard's name for it, for CUSTOMER_MANAGED_CAS_CA
    # (#1834), so the Certificate Authority Service suite stays in its shard.
    PRIVATECA|SQL_PRIVATECA|MEMORYSTORE_PRIVATECA) from_env '.CLOUDBURROW_PRIVATECA_ENDPOINT // empty' ;;
    # The Kubernetes Engine API (#1913), gRPC and JSON on one port.
    GKE|RUN_GKE) from_env '.CLOUDBURROW_GKE_ENDPOINT // empty' ;;
    # BigQuery sharing (Analytics Hub, #1960), gRPC and JSON on one port.
    ANALYTICSHUB) from_env '.CLOUDBURROW_ANALYTICSHUB_ENDPOINT // empty' ;;
    # The Data Lineage API (#2783), gRPC and JSON on one port.
    DATALINEAGE) from_env '.CLOUDBURROW_DATALINEAGE_ENDPOINT // empty' ;;
    # Cloud Monitoring (#1939), gRPC and JSON on one port.
    # PUBSUB_MONITORING: the storage shard's, for the Pub/Sub notification
    # channel test (#1966), so the Monitoring suite stays in served;
    # SQL_MONITORING the sql shards', for Cloud SQL's pooling metrics (#2163);
    # RUN_MONITORING the run shard's, for Vertex AI Model Monitoring's alerts
    # (#2214).
    MONITORING|PUBSUB_MONITORING|SQL_MONITORING|RUN_MONITORING) from_env '.CLOUDBURROW_MONITORING_ENDPOINT // empty' ;;
    # Workflows and Workflow Executions (#1986), gRPC and JSON on one port.
    WORKFLOWS) from_env '.CLOUDBURROW_WORKFLOWS_ENDPOINT // empty' ;;
    # Parameter Manager (#2054), gRPC and JSON on one port.
    PARAMETERMANAGER) from_env '.CLOUDBURROW_PARAMETERMANAGER_ENDPOINT // empty' ;;
    # Dataform (#2105), gRPC and JSON on one port.
    DATAFORM) from_env '.CLOUDBURROW_DATAFORM_ENDPOINT // empty' ;;
    # The Dataproc API's serverless surface (#2156), gRPC and JSON on one port.
    DATAPROC) from_env '.CLOUDBURROW_DATAPROC_ENDPOINT // empty' ;;
    # Dataflow (#2215), gRPC and JSON on one port.
    DATAFLOW) from_env '.CLOUDBURROW_DATAFLOW_ENDPOINT // empty' ;;
    # Database Migration Service (#2252), gRPC and JSON on one port.
    DATAMIGRATION) from_env '.CLOUDBURROW_DATAMIGRATION_ENDPOINT // empty' ;;
    # App Hub (#2110), gRPC and JSON on one port.
    APPHUB) from_env '.CLOUDBURROW_APPHUB_ENDPOINT // empty' ;;
    # AlloyDB for PostgreSQL (#2191), gRPC and JSON on one port, and the
    # connectors' listener when it is not at port 5433.
    ALLOYDB) from_env '.CLOUDBURROW_ALLOYDB_ENDPOINT // empty' ;;
    ALLOYDB_CONNECTOR) from_env '.CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT // empty' ;;
    ALLOYDB_TLS) from_env '.CLOUDBURROW_ALLOYDB_TLS_ENDPOINT // empty' ;;
    ALLOYDB_CA) from_env '.CLOUDBURROW_ALLOYDB_CA_FILE // empty' ;;
    ALLOYDB_OMNI_RELAY) from_env '.CLOUDBURROW_ALLOYDB_OMNI_RELAY_ENDPOINT // empty' ;;
    ALLOYDB_OMNI_KEYS) from_env '.CLOUDBURROW_ALLOYDB_OMNI_KEYS_DIR // empty' ;;
    FILESTORE) from_env '.CLOUDBURROW_FILESTORE_ENDPOINT // empty' ;;
    # Datastream (#3040): gRPC and JSON on one port.
    DATASTREAM) from_env '.CLOUDBURROW_DATASTREAM_ENDPOINT // empty' ;;
    # Cloud Workstations (#3374): gRPC and JSON, and the workstations'
    # hosts (the gateway), on one port; the CA the hosts are signed by.
    WORKSTATIONS) from_env '.CLOUDBURROW_WORKSTATIONS_ENDPOINT // empty' ;;
    WORKSTATIONS_CA) from_env '.CLOUDBURROW_WORKSTATIONS_CA_FILE // empty' ;;
    # Managed Service for Apache Kafka (#2358): the API, gRPC and JSON on
    # one port; its clusters' SASL_SSL listener and the CA it is signed by.
    MANAGEDKAFKA) from_env '.CLOUDBURROW_MANAGEDKAFKA_ENDPOINT // empty' ;;
    MANAGEDKAFKA_BROKERS) from_env '.CLOUDBURROW_MANAGEDKAFKA_BROKERS // empty' ;;
    MANAGEDKAFKA_MTLS) from_env '.CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS // empty' ;;
    MANAGEDKAFKA_CA) from_env '.CLOUDBURROW_MANAGEDKAFKA_CA_FILE // empty' ;;
    # Cloud Trace (#2118): the Cloud Trace API and OTLP ingestion on one port.
    TRACE|RUN_TRACE) from_env '.CLOUDBURROW_TRACE_ENDPOINT // empty' ;;
    # The Compute Engine API's VPC networking (#1936), JSON.
    # SQL_COMPUTE and MEMORYSTORE_COMPUTE: the sql and memorystore shards'
    # names for it, whose private networks and reserved ranges are checked
    # against its networks, so its own suite stays in served.
    COMPUTE|SQL_COMPUTE|MEMORYSTORE_COMPUTE|RUN_COMPUTE) from_env '.CLOUDBURROW_COMPUTE_ENDPOINT // empty' ;;
    # Cloud DNS's DNS server (#2350), UDP and TCP; its API is on COMPUTE.
    CLOUDDNS) from_env '.CLOUDBURROW_CLOUDDNS_SERVER // empty' ;;
    # Service Directory's own port (#2357 round 4).
    SERVICEDIRECTORY) from_env '.CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT // empty' ;;
    # The BigQuery Data Transfer Service (#1948), gRPC and JSON on one port.
    DATATRANSFER) from_env '.CLOUDBURROW_DATATRANSFER_ENDPOINT // empty' ;;
    # The Firebase Rules API (#2048), REST, served with Firestore.
    FIREBASERULES) from_env '.CLOUDBURROW_FIREBASERULES_ENDPOINT // empty' ;;
    CLOUDSQL_CONNECTOR) from_env '.CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT // empty' ;;
    # BigQuery has no emulator variable in any client library; the project
    # is the instance's, the one project the emulator serves (#277).
    # ALLOYDB_BIGQUERY the alloydb shard's, for bigquery_fdw (#2317).
    BIGQUERY|RUN_BIGQUERY|ALLOYDB_BIGQUERY) from_env '.CLOUDBURROW_BIGQUERY_ENDPOINT // empty' ;;
    BIGQUERY_STORAGE) from_env '.CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT // empty' ;;
    BIGQUERY_PROJECT) from_env '.GOOGLE_CLOUD_PROJECT // empty' ;;
    # The local generation endpoint, only with --local-ai-model: neither env
    # nor the runtime file carries it, so the line `up` prints in its log.
    # A detached instance's log stamps each line, hence the optional prefix.
    # PREDICTION is the same endpoint, which Cloud Run alone also starts, for
    # PredictionService on custom prediction containers (#1193); RUN_LOCALAI
    # the run shard's name for it, for Document AI and Speech-to-Text (#1972).
    LOCALAI|PREDICTION|RUN_LOCALAI)
      need_runtime
      local log
      log=$(jq -r '.log // empty' <<< "$RUNTIME_JSON")
      [ -n "$log" ] || log=${INSTANCE_DIR:+$INSTANCE_DIR/up.log}
      [ -z "$log" ] || [ ! -r "$log" ] || VALUE=$(sed -n -E 's|^([0-9TZ:.-]+ )?local AI: *http://||p' "$log" | tail -n 1) ;;
    # The same endpoint, only when `up --local-ai-embeddings` loaded the
    # embedding runtime (an onnx build): the last local AI block of the log
    # has an `embeddings: POST` line then, and `embeddings: not loaded`
    # otherwise (#1765).
    EMBEDDINGS)
      need_runtime
      local log
      log=$(jq -r '.log // empty' <<< "$RUNTIME_JSON")
      [ -n "$log" ] || log=${INSTANCE_DIR:+$INSTANCE_DIR/up.log}
      [ -z "$log" ] || [ ! -r "$log" ] || VALUE=$(sed -E 's|^[0-9TZ:.-]+ ||' "$log" | awk '
        /^local AI: *http:\/\// { addr = $0; sub(/^local AI: *http:\/\//, "", addr); emb = ""; next }
        /^  embeddings: POST / { emb = addr }
        END { print emb }') ;;
    GCLOUD) VALUE=$gcloud ;;
    TOFU) VALUE=$tofu ;;
    *) echo "compat-env: internal error: no source for $1" >&2; exit 2 ;;
  esac
}

# In strict mode, what the variables came from, for the failure's log.
dump_sources() {
  [ -z "$ENV_JSON" ] || printf '%s\n' "$ENV_JSON" >&2
  [ -z "$RUNTIME_PATH" ] || cat "$RUNTIME_PATH" >&2 2>/dev/null || true
}

OUT=() UNSET=()
for n in "${SELECTED[@]}"; do
  value "$n"
  v=CLOUDBURROW_TEST_$n
  if [ -n "$strict" ]; then
    # A port of 0 would mean env fell back to configuration.
    # ALLOYDB_CONNECTOR is set only when the AlloyDB connectors' listener is
    # not at their port 5433 (--alloydb-connector, --port-base, or another
    # instance holds it; docs/alloydb.md), so empty is its normal value.
    # CLOUDSQL_CONNECTOR likewise: `env` exports the Cloud SQL connectors'
    # listener only when --cloudsql-connector moved it off 127.0.0.1:3307
    # (#1364), and the tests dial 3307 when it is unset, only after the
    # instance under test's own report says it holds 3307 (#3031). The managedkafka
    # shard, which names it and passes no --cloudsql-connector, failed here
    # before any test ran (main's run 47033607547, PR #2456's 47207823942).
    if [ -z "$VALUE" ]; then
      case "$n" in ALLOYDB_CONNECTOR|CLOUDSQL_CONNECTOR) UNSET+=("$v"); continue ;; esac
    fi
    [ -n "$VALUE" ] || { echo "$v is empty" >&2; dump_sources; exit 1; }
    case "$VALUE" in *:0) echo "env exported an unbound port: $v=$VALUE" >&2; exit 1 ;; esac
  elif [ -z "$VALUE" ]; then
    UNSET+=("$v")
    continue
  fi
  if [ -n "$plain" ]; then
    # Unquoted: a shell that sources the line splits the value, and a
    # split CLOUDBURROW_TEST_CLI_ARGS names another instance (#927).
    case "$VALUE" in
      *[[:space:]\'\"\$\`\\\;\&\|\<\>\(\)]*) echo "compat-env: $v is not shell-quoted in --plain output; read it with env(1) or mapfile, never source it (without --plain the output is quoted for eval)" >&2 ;;
    esac
    OUT+=("$v=$VALUE")
  else
    q=\'
    OUT+=("export $v='${VALUE//$q/$q\\$q$q}'")
  fi
done
[ ${#OUT[@]} -eq 0 ] || printf '%s\n' "${OUT[@]}"
# Not a CLOUDBURROW_TEST_* variable, so eval form only: the official Spanner
# clients (Go, Java, Python, Node) export built-in metrics to Google's Cloud
# Monitoring whatever endpoint a test gives them unless it is "true", and a
# test that sets no SPANNER_EMULATOR_HOST would otherwise reach Google.
# ci.yml sets it for every job, and compat-shards.sh for verify-local.sh.
[ -n "$plain" ] || echo "export SPANNER_DISABLE_BUILTIN_METRICS='true'"
if [ ${#UNSET[@]} -gt 0 ]; then
  echo "compat-env: not set, so the tests that need them skip: ${UNSET[*]}" >&2
fi
