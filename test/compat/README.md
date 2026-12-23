# Compatibility tests

Black-box tests that drive CloudBurrow through **official Google Cloud SDKs**. They are the
only evidence that promotes an operation off `Planned` in
[`docs/compatibility.md`](../../docs/compatibility.md).

A test written against handwritten HTTP requests does not count: it verifies our reading of
an API, not a real client's.

## Running

```sh
cloudburrow up --detach --name ct --state-dir "$PWD/state"
cloudburrow wait --name ct --state-dir "$PWD/state"
eval "$(scripts/compat-env.sh --name ct --state-dir "$PWD/state")"
make test-compat
```

`up --detach` returns once the instance is ready and leaves it running in the background;
`wait` returns once it reports ready, at once when it already does. `cloudburrow stop --name ct --state-dir "$PWD/state"`
ends it.

[`scripts/compat-env.sh`](../../scripts/compat-env.sh) takes the flags the instance was started
with and prints an `export` for every `CLOUDBURROW_TEST_*` variable below that the instance has
a value for. It reads `cloudburrow env --format json` for the SDK endpoints,
`cloudburrow status --format json` for the kind cluster, and the instance directory for the
runtime file (the addresses `up` bound), the admin token and the kubeconfig. The variables it
cannot fill, because a service is not enabled, it names on stderr: their tests skip. CI's
compat shards run the same script, each with `--strict --only <its variables>`, which fails on
an empty value instead; `--list` prints every variable it sets and `--help` its options. It
needs bash and `jq`.

Pass an absolute `--state-dir`: the tests run the CLI from `test/compat` with the same flags
(`CLOUDBURROW_TEST_CLI_ARGS`), so a relative one would name a different directory.

### Which instance the CLI and gcloud tests reach

The tests that run `cloudburrow` or gcloud find the instance through `CLOUDBURROW_TEST_CLI_ARGS`
alone, and flags that leave out the instance resolve the default one and its ports, which may
be someone else's long-running instance (#927). Three guards keep them on the harness's
instance:

- `scripts/compat-env.sh` always puts `--name` and `--state-dir` in `CLOUDBURROW_TEST_CLI_ARGS`,
  taking any the flags leave out from the instance directory `env` reports, and refuses a flag
  containing whitespace, since the tests split the value on it. Its default output is quoted for
  `eval`. `--plain` output is not quoted: read it with `env(1)` or `mapfile`, never `source` it.
  The script warns about each value a shell would split or expand.
- When `CLOUDBURROW_TEST_CLI` is set, `TestMain` (`main_test.go`) runs
  `cloudburrow env --format json` and `cloudburrow status --format json` with
  `CLOUDBURROW_TEST_CLI_ARGS` before any test, and compares what they report with every
  endpoint variable set (`CONTROL`, `CONSOLE`, `METADATA`, `CREDENTIALS` and each service's).
  If any differs or is missing, or none is set, the whole run fails before any test runs, and the
  message names each difference (`checkTarget` in `target.go`, unit-tested in `target_test.go`
  without an instance).
- A gcloud test runs gcloud and `gcloud-setup` without the caller's `CLOUDSDK_*`, `GOOGLE_*`,
  `GCE_*`, `BOTO_*` or `*_EMULATOR_HOST` variables. It keeps only the endpoint overrides in
  `gcloud-setup`'s configuration that match the harness's endpoint for their service. An
  override for another endpoint fails the test before gcloud runs. An override for a service
  without a harness variable is replaced by a refusal (the harness's Resource Manager's, or a
  closed loopback port; `gcloudRestrictConfig`), and any call that still goes to Google is
  blocked by the tools container's network.

A test skips when a variable it needs is unset. An instance started with the default services
leaves most suites skipped, so start one with the services your change touches (`--services`),
and read the `--- SKIP` lines in `go test -v` output rather than a green `ok`.

### Every variable

Set by `scripts/compat-env.sh` from a running instance:

| Variable | From | Needed by |
| --- | --- | --- |
| `CLOUDBURROW_TEST_CREDENTIALS` | `GOOGLE_APPLICATION_CREDENTIALS` from `env` | the credentials test (`credentials_test.go`) and the signed URL tests |
| `CLOUDBURROW_TEST_METADATA` | runtime file, `metadata` | the credentials and IAM Credentials tests |
| `CLOUDBURROW_TEST_CONTROL` | runtime file, `control` | the admin API: events, faults, reset, seed, and the tests that inject faults or reset state through it |
| `CLOUDBURROW_TEST_CONSOLE` | runtime file, `console` | the console tests |
| `CLOUDBURROW_TEST_ADMIN_TOKEN` | `admin-token` in the instance directory | every `/admin` call (`adminauth_test.go`); read from the state directory in `CLOUDBURROW_TEST_CLI_ARGS` when unset |
| `CLOUDBURROW_TEST_KUBECONFIG` | `kubeconfig` in the instance directory, or `--kubeconfig` | the tests that restart a backend, run a pod or port-forward the Knative gateway: Spanner, prediction, Cloud Run, functions, the cluster host services |
| `CLOUDBURROW_TEST_CLUSTER` | `cluster.name` from `status` | the tests that `kind load` a fixture image into the instance's own cluster: prediction, Cloud Run environment, functions, Spanner, the cluster host services |
| `CLOUDBURROW_TEST_CLI` | `--cli`, else `bin/cloudburrow`, else `cloudburrow` on PATH | every test that runs a `cloudburrow` command: `env`, `status`, `logs`, `diagnose`, `state`, `terraform`, `gcloud-setup`, the hooks and the restart tests |
| `CLOUDBURROW_TEST_CLI_ARGS` | the flags given to the script, with `--name` and `--state-dir` added from the instance directory when they are missing | the same tests, to name this instance; checked against the endpoints before any test runs |
| `CLOUDBURROW_TEST_STORAGE` | `STORAGE_EMULATOR_HOST` | Cloud Storage |
| `CLOUDBURROW_TEST_CORS_ORIGIN` | the first `--cors-allow-origin` among the flags given to the script | `TestStorageCORSAllowlistedOriginWorks` |
| `CLOUDBURROW_TEST_PUBSUB` | `PUBSUB_EMULATOR_HOST` | Pub/Sub, and Storage notifications |
| `CLOUDBURROW_TEST_TASKS` | runtime file, `tasks` | Cloud Tasks, and the console and Terraform tests that use it |
| `CLOUDBURROW_TEST_SECRETS` | runtime file, `secretmanager` | Secret Manager, gcloud secrets, seed and Terraform |
| `CLOUDBURROW_TEST_SCHEDULER` | `CLOUDBURROW_SCHEDULER_ENDPOINT` | Cloud Scheduler, gcloud scheduler, Terraform |
| `CLOUDBURROW_TEST_RUN` | runtime file, `run` | Cloud Run |
| `CLOUDBURROW_TEST_KMS` | `CLOUDBURROW_KMS_ENDPOINT` | Cloud KMS, gcloud kms, Terraform |
| `CLOUDBURROW_TEST_LOGGING` | `CLOUDBURROW_LOGGING_ENDPOINT` | Cloud Logging, gcloud logging |
| `CLOUDBURROW_TEST_RESOURCEMANAGER` | `CLOUDBURROW_RESOURCEMANAGER_ENDPOINT` | Resource Manager |
| `CLOUDBURROW_TEST_SERVICEUSAGE` | `CLOUDBURROW_SERVICEUSAGE_ENDPOINT` | the Service Usage API (#1352), gcloud services and Terraform's `google_project_service` |
| `CLOUDBURROW_TEST_APIKEYS` | `CLOUDBURROW_APIKEYS_ENDPOINT` | the API Keys API v2 (#1915), gcloud services api-keys and Terraform's `google_apikeys_key` |
| `CLOUDBURROW_TEST_STORAGE_BATCH` | `CLOUDBURROW_STORAGEBATCHOPERATIONS_ENDPOINT` | the Storage Batch Operations API v1 (#1957), gcloud storage batch-operations |
| `CLOUDBURROW_TEST_STORAGE_INSIGHTS` | `CLOUDBURROW_STORAGEINSIGHTS_ENDPOINT` | the Storage Insights API v1's inventory reports (#1957), gcloud storage insights inventory-reports and Terraform's `google_storage_insights_report_config` |
| `CLOUDBURROW_TEST_STORAGE_TRANSFER` | `CLOUDBURROW_STORAGETRANSFER_ENDPOINT` | the Storage Transfer Service API v1 (#1957), gcloud transfer and Terraform's `google_storage_transfer_job` |
| `CLOUDBURROW_TEST_RUN_STORAGE`, `CLOUDBURROW_TEST_RUN_PUBSUB` | as `STORAGE` and `PUBSUB` | the Cloud Run revision tests; see below |
| `CLOUDBURROW_TEST_RUN_FIRESTORE` | as `FIRESTORE` | the Eventarc Firestore triggers (#1877), on the run shard |
| `CLOUDBURROW_TEST_RUN_DATASTORE` | as `DATASTORE` | the Eventarc Datastore mode triggers (#1877), on the run shard |
| `CLOUDBURROW_TEST_RUN_GKE` | as `GKE` | the Eventarc GKE destination (#1877), on the run shard |
| `CLOUDBURROW_TEST_RUN_MEMORYSTORE_ADMIN` | as `MEMORYSTORE_ADMIN` | the Eventarc Memorystore for Redis direct events (#1997), on the run shard |
| `CLOUDBURROW_TEST_RUN_KMS`, `CLOUDBURROW_TEST_RUN_SCHEDULER`, `CLOUDBURROW_TEST_RUN_LOGGING` | as `KMS`, `SCHEDULER` and `LOGGING` | the Cloud Run revision tests; see below |
| `CLOUDBURROW_TEST_RUN_TRACE` | as `TRACE` | `TestCloudRunRequestTraces` (#2118): the run shard's Cloud Trace, which Knative's request spans are exported to |
| `CLOUDBURROW_TEST_RUN_LOCALAI` | as `LOCALAI`: the local Vertex AI endpoint, which Cloud Run starts without a model | the run shard's Document AI and Speech-to-Text customer-managed key tests (#1972), with `RUN_KMS` |
| `CLOUDBURROW_TEST_TASKS_LOGGING` | as `LOGGING` | the Cloud Tasks dispatch log (#1256), in the storage shard, so the Logging tests stay in served |
| `CLOUDBURROW_TEST_STORAGE_LOGGING` | as `LOGGING` | `TestTerraformLoggingBillingAccount` (#2109), in the storage shard beside OpenTofu and Resource Manager, so the Logging tests stay in served |
| `CLOUDBURROW_TEST_PUBSUB_MONITORING` | as `MONITORING` | the Pub/Sub notification channel test (#1966), in the storage shard beside its Pub/Sub, so the Monitoring tests stay in served |
| `CLOUDBURROW_TEST_BIGQUERY_RESOURCEMANAGER` | as `RESOURCEMANAGER` | BigQuery's `JOBS_BY_FOLDER` and `JOBS_BY_ORGANIZATION` (#1392) and the purged project's emulator data (#1568), in the emulators shard, so the Resource Manager tests stay in storage |
| `CLOUDBURROW_TEST_MEMORYSTORE_RESOURCEMANAGER` | as `RESOURCEMANAGER` | the principals the Memorystore IAM auth tests grant the connect roles to (#1614), in the memorystore shard, so the Resource Manager tests stay in storage |
| `CLOUDBURROW_TEST_FIRESTORE_RESOURCEMANAGER` | as `RESOURCEMANAGER` | the roles the Firestore with MongoDB compatibility tests grant a sign-in's principal (#1738, #1742, #1743), in the emulators shard, so the Resource Manager tests stay in storage (#1761) |
| `CLOUDBURROW_TEST_SQL_RESOURCEMANAGER` | as `RESOURCEMANAGER` | the purged project's Cloud SQL, Backup and DR and Artifact Registry, and Backup and DR's folder and organization fetch (#1568), in the sql shard, so the Resource Manager tests stay in storage |
| `CLOUDBURROW_TEST_SQL_LOGGING` | as `LOGGING` | Backup and DR's job logs in Cloud Logging (#1924), in the sql shard, so the Logging tests stay in theirs |
| `CLOUDBURROW_TEST_RUN_RESOURCEMANAGER`, `CLOUDBURROW_TEST_RUN_SERVICEUSAGE` | as `RESOURCEMANAGER` and `SERVICEUSAGE` | gcloud's Resource Manager and Service Usage overrides in the run shard: `gcloud functions deploy --trigger-service-account` reads the project number through the one and checks `run.googleapis.com` is enabled through the other (main run 38929852240), so neither suite runs twice; the run shard's browser suite enables the Container Scanning API through `RUN_SERVICEUSAGE` (#1912) |
| `CLOUDBURROW_TEST_RUN_APIKEYS` | as `APIKEYS` | the API key a Cloud Build webhook trigger's URL carries (`?key=`), made through the API Keys API in the run shard, so the API Keys suite stays in storage (#1915) |
| `CLOUDBURROW_TEST_GKE_SERVICEUSAGE` | as `SERVICEUSAGE` | gcloud's Service Usage override in the served shard: `gcloud container clusters create` checks `container.googleapis.com` is enabled through it (#1913), so the Service Usage suite does not run there too |
| `CLOUDBURROW_TEST_LOGGING_RESOURCEMANAGER` | as `RESOURCEMANAGER` | the Cloud Logging folder and organization tests, which make a folder (#1395), and the other served and gke shard tests that need Resource Manager beside their own service (Service Directory's quotas, #2357; Cloud Asset Inventory's GKE objects, #2395), so the Resource Manager tests stay in storage |
| `CLOUDBURROW_TEST_SINK_LOGGING`, `CLOUDBURROW_TEST_SINK_STORAGE`, `CLOUDBURROW_TEST_SINK_PUBSUB` | as `LOGGING`, `STORAGE` and `PUBSUB` | the Cloud Logging sinks that deliver to Cloud Storage, Pub/Sub and BigQuery (#1404), in the emulators shard beside BigQuery, and `gcloud logging copy` and `CopyLogEntries` to a bucket (#1394) |
| `CLOUDBURROW_TEST_CMEK_KMS` | as `KMS` | the customer-managed keys of Memorystore (memorystore shard) and of Cloud SQL and a Backup and DR vault (sql shard) (#1568), and of Spanner's databases and backups (emulators shard, #1950), so the Cloud KMS tests stay in served |
| `CLOUDBURROW_TEST_SQL_SERVICEUSAGE` | as `SERVICEUSAGE` | gcloud privateca roots create's `generateServiceIdentity` of the CA service agent (#1834), in the sql shard, so the Service Usage tests stay in storage |
| `CLOUDBURROW_TEST_SQL_COMPUTE` | as `COMPUTE` | Cloud SQL's private networks checked against Compute Engine's (#1936), in the sql shard, so the Compute Engine suite stays in served |
| `CLOUDBURROW_TEST_FILESTORE_BACKUPDR` | as `BACKUPDR` | Backup and DR of Filestore instances (#1524), in the served and gke shards, so the Backup and DR suites stay in sql |
| `CLOUDBURROW_TEST_RUN_COMPUTE` | as `COMPUTE` | `TestComputeExternalHTTPLoadBalancerThroughTheGoClient` (#2153): the run shard's Compute Engine, whose load balancers front its Cloud Run services and VMs and which App Hub discovers, so the Compute Engine suite stays in served |
| `CLOUDBURROW_TEST_SQL_MONITORING` | as `MONITORING` | Cloud SQL's managed connection pooling metrics (#2163), in the sql shards, so the Monitoring suites stay in theirs |
| `CLOUDBURROW_TEST_ALLOYDB_BIGQUERY` | as `BIGQUERY` | bigquery_fdw's foreign tables over the instance's BigQuery (#2317), in the alloydb shard, so the BigQuery suites stay in theirs |
| `CLOUDBURROW_TEST_RUN_MONITORING` | as `MONITORING` | `TestAgentPlatformModelMonitoringInputsAndAlerts` (#2214): Vertex AI Model Monitoring's alerts in the run shard's Cloud Monitoring, so the Monitoring suites stay in theirs |
| `CLOUDBURROW_TEST_MEMORYSTORE_COMPUTE` | as `COMPUTE` | Memorystore's networks and reserved ranges checked against Compute Engine's (#1936), in the memorystore shard |
| `CLOUDBURROW_TEST_SQL_PRIVATECA` | as `PRIVATECA` | the CA pools of Cloud SQL's `CUSTOMER_MANAGED_CAS_CA` instances (#1834), in the sql shard, so the Certificate Authority Service tests stay in their shard |
| `CLOUDBURROW_TEST_MEMORYSTORE_PRIVATECA` | as `PRIVATECA` | the CA pools of Redis clusters' `SERVER_CA_MODE_CUSTOMER_MANAGED_CAS_CA` (#1907), in the memorystore shard, so the Certificate Authority Service tests stay in their shard |
| `CLOUDBURROW_TEST_CLOUDSQL_SECRETS` | as `SECRETS` | Cloud SQL's Data API, whose password is a secret version, in the sql shard (#1568), so the Secret Manager tests stay in storage and run |
| `CLOUDBURROW_TEST_SCALE_RUN`, `CLOUDBURROW_TEST_SCALE_SECRETS` | as `RUN` and `SECRETS` | the tests that take minutes each, in the scale shard (#1821): Cloud Run's scaling and instance splits, the custom prediction containers, and Secret Manager's 2,000 versions; they read only these names, so they run once, and the Cloud Run and Secret Manager suites stay in the run and storage shards |
| `CLOUDBURROW_TEST_NOPUBSUB_STORAGE` | as `STORAGE` | Cloud Storage notifications refused 501 on an instance without Pub/Sub, in the sql shard, the one that serves none (#1568) |
| `CLOUDBURROW_TEST_FIRESTORE_STORAGE` | as `STORAGE` | the Cloud Storage Firestore's exports and imports go through (#1500), in the emulators shard beside Firestore |
| `CLOUDBURROW_TEST_BQML_STORAGE` | as `STORAGE` | the bucket BigQuery ML's imported models are read from (`TestBigQueryMLImportedXGBoostModel`), in the emulators shard beside BigQuery (#1761) |
| `CLOUDBURROW_TEST_VM_STORAGE` | as `STORAGE` | the Cloud Storage a VM guest reads by name through the shared Google API relay (`TestComputeVMGuestCurlsGoogleAPIsByName2689`), in the computevms shard beside Compute Engine (#2689) |
| `CLOUDBURROW_TEST_RUN_BIGQUERY` | as `BIGQUERY` | the Cloud Run revision refused by the BigQuery front (#874); see below |
| `CLOUDBURROW_TEST_RUN_SQLADMIN` | as `SQLADMIN` | the Cloud Run services and job with a Cloud SQL volume (#1346), without the Cloud SQL suite |
| `CLOUDBURROW_TEST_RUN_MYSQL` | as `MYSQL` | the Cloud Run service with a Cloud SQL for MySQL volume (#1346, #1568), without the MySQL suite |
| `CLOUDBURROW_TEST_SPANNER` | `SPANNER_EMULATOR_HOST` | Spanner |
| `CLOUDBURROW_TEST_SPANNER_REST` | `CLOUDBURROW_SPANNER_REST_ENDPOINT` | Spanner's REST API, the Terraform provider's `spanner_custom_endpoint` (#1331) |
| `CLOUDBURROW_TEST_DATASTORE` | `DATASTORE_EMULATOR_HOST` | Datastore |
| `CLOUDBURROW_TEST_FIRESTORE` | `FIRESTORE_EMULATOR_HOST` | Firestore |
| `CLOUDBURROW_TEST_FIRESTORE_MONGODB` | `CLOUDBURROW_FIRESTORE_MONGODB_ENDPOINT` | Firestore with MongoDB compatibility's wire protocol, for the official MongoDB Go driver (#1703) |
| `CLOUDBURROW_TEST_FIRESTORE_MONGODB_CA` | `CLOUDBURROW_FIRESTORE_MONGODB_CA_FILE` | the CA certificate file of that endpoint's TLS, the driver's `tlsCAFile`: it serves TLS only, as Google's does (#1738) |
| `CLOUDBURROW_TEST_BIGTABLE` | `BIGTABLE_EMULATOR_HOST` | Bigtable |
| `CLOUDBURROW_TEST_MEMORYSTORE` | `REDIS_HOST`:`REDIS_PORT` | Memorystore |
| `CLOUDBURROW_TEST_MEMORYSTORE_ADMIN` | `CLOUDBURROW_MEMORYSTORE_ENDPOINT` | Memorystore admin API (#1302) |
| `CLOUDBURROW_TEST_MEMORYSTORE_PROJECT` | `GOOGLE_CLOUD_PROJECT` | the project the one Memorystore instance is in |
| `CLOUDBURROW_TEST_MYSQL`, `CLOUDBURROW_TEST_MYSQL_PASSWORD` | `MYSQL_HOST`:`MYSQL_PORT`, `MYSQL_PASSWORD` | Cloud SQL for MySQL |
| `CLOUDBURROW_TEST_CLOUDSQL`, `CLOUDBURROW_TEST_CLOUDSQL_PASSWORD` | `PGHOST`:`PGPORT`, `PGPASSWORD` | Cloud SQL for PostgreSQL (#2208: the server checks the password) |
| `CLOUDBURROW_TEST_SQLADMIN` | `CLOUDBURROW_SQLADMIN_ENDPOINT` | the Cloud SQL Admin API (#1301), with either Cloud SQL service |
| `CLOUDBURROW_TEST_BACKUPDR` | `CLOUDBURROW_BACKUPDR_ENDPOINT` | the Backup and DR Service (#1433), `--services backupdr` with either Cloud SQL service; gcloud backup-dr and Terraform's `google_backup_dr_*` |
| `CLOUDBURROW_TEST_COMPUTE` | `CLOUDBURROW_COMPUTE_ENDPOINT` | the Compute Engine API's VPC networking (#1936), `--services compute`; JSON under `/compute/v1/`, in process |
| `CLOUDBURROW_TEST_CLOUDDNS` | `CLOUDBURROW_CLOUDDNS_SERVER` | Cloud DNS's own DNS server (#2350), UDP and TCP, `--services compute`: public zones answered authoritatively (`dig @HOST -p PORT`); the API is on `CLOUDBURROW_TEST_COMPUTE` under `/dns/v1/` |
| `CLOUDBURROW_TEST_SERVICEDIRECTORY` | `CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT` | Service Directory (#2357 round 4), gRPC and JSON (`/v1/`, `/v1beta1/`), `--services compute`: its own port, as Google serves it at `servicedirectory.googleapis.com`; the Compute port answers it too under `/servicedirectory/` |
| `CLOUDBURROW_TEST_GKE` | `CLOUDBURROW_GKE_ENDPOINT` | the Kubernetes Engine API (#1913), `--services gke`; gRPC and JSON on one port; its clusters are kind clusters, so it needs Docker, kind and kubectl |
| `CLOUDBURROW_TEST_DATATRANSFER` | `CLOUDBURROW_DATATRANSFER_ENDPOINT` | the BigQuery Data Transfer Service (#1948), served with `bigquery`; gRPC and JSON on one port |
| `CLOUDBURROW_TEST_FIREBASERULES` | `CLOUDBURROW_FIREBASERULES_ENDPOINT` | the Firebase Rules API v1 (#2048), served with `firestore`; JSON, and Terraform's `google_firebaserules_ruleset` and `_release` |
| `CLOUDBURROW_TEST_ANALYTICSHUB` | `CLOUDBURROW_ANALYTICSHUB_ENDPOINT` | BigQuery sharing, formerly Analytics Hub (#1960), served with `bigquery`; gRPC and JSON on one port; its subscriptions make linked datasets in the instance's BigQuery |
| `CLOUDBURROW_TEST_DATALINEAGE` | `CLOUDBURROW_DATALINEAGE_ENDPOINT` | The Data Lineage API (#2783), served with `bigquery`; gRPC and JSON on one port; Dataform's invocations send it their OpenLineage events |
| `CLOUDBURROW_TEST_PRIVATECA` | `CLOUDBURROW_PRIVATECA_ENDPOINT` | Certificate Authority Service (#1834), `--services privateca`; gRPC and JSON on one port |
| `CLOUDBURROW_TEST_WORKFLOWS` | `CLOUDBURROW_WORKFLOWS_ENDPOINT` | Workflows and Workflow Executions (#1986), `--services workflows`; gRPC and JSON on one port; run in the run shard, beside the Cloud Run, Cloud Storage and Pub/Sub its workflows call |
| `CLOUDBURROW_TEST_DATAPROC` | `CLOUDBURROW_DATAPROC_ENDPOINT` | The Dataproc API's serverless surface, Serverless for Apache Spark (#2156), `--services dataproc` with `bigquery`; gRPC and JSON on one port; its batches and sessions run in the spark shard beside the BigQuery, Cloud Storage and Cloud Logging they use, with `CLOUDBURROW_TEST_SPARK` |
| `CLOUDBURROW_TEST_DATAFLOW` | `CLOUDBURROW_DATAFLOW_ENDPOINT` | The Dataflow v1b3 API (#2215), `--services dataflow`; gRPC and JSON on one port; its Beam pipelines run on the pinned Flink job server in Docker, in the nightly dataflow shard beside the Cloud Storage, Pub/Sub, BigQuery and Cloud Logging they use, with `CLOUDBURROW_TEST_SPARK` |
| `CLOUDBURROW_TEST_DATAMIGRATION` | `CLOUDBURROW_DATAMIGRATION_ENDPOINT` | Database Migration Service v1 (#2252), `--services datamigration` with `cloudsql`, `cloudsql-mysql` or `alloydb`; gRPC and JSON on one port. Its tests start source MySQL and PostgreSQL containers on the `kind` network, which the destinations' servers reach. |
| `CLOUDBURROW_TEST_DATASTREAM` | `CLOUDBURROW_DATASTREAM_ENDPOINT` | Datastream v1 (#3040), `--services datastream`; gRPC and JSON on one port. Its tests (alloydb shard) stream from private-IP Cloud SQL for PostgreSQL and MySQL instances into `NOPUBSUB_STORAGE`'s Cloud Storage and `ALLOYDB_BIGQUERY`'s BigQuery. |
| `CLOUDBURROW_TEST_WORKSTATIONS` | `CLOUDBURROW_WORKSTATIONS_ENDPOINT` | Cloud Workstations v1 (#3374), `--services workstations`; gRPC and JSON, and the workstations' hosts (the gateway, TLS or plain HTTP by `Host`), on one port. Its runtime tests start the predefined Code OSS image as a pod in the instance's cluster and need 4 spare CPUs and 16 GB for an `e2-standard-4`. |
| `CLOUDBURROW_TEST_WORKSTATIONS_CA` | `CLOUDBURROW_WORKSTATIONS_CA_FILE` | The CA certificate the gateway's cluster certificates are signed by (#3374), which gcloud's `start-tcp-tunnel` and `ssh` and the tests' TLS clients trust. |
| `CLOUDBURROW_TEST_DATAFORM` | `CLOUDBURROW_DATAFORM_ENDPOINT` | Dataform (#2105), `--services dataform`; gRPC and JSON on one port; run in the run shard, beside the BigQuery its invocations run on, the Secure Source Manager its git remotes are and the Secret Manager their tokens are in; needs Docker and git |
| `CLOUDBURROW_TEST_TRACE` | `CLOUDBURROW_TRACE_ENDPOINT` | Cloud Trace (#2118), `--services trace`; the Cloud Trace API v1 and v2, gRPC and JSON, and OTLP trace ingestion (OTLP/gRPC and `POST /v1/traces`) on one port; run in the served shard beside Cloud Logging |
| `CLOUDBURROW_TEST_PARAMETERMANAGER` | `CLOUDBURROW_PARAMETERMANAGER_ENDPOINT` | Parameter Manager (#2054), `--services parametermanager`; gRPC and JSON on one port; run in the storage shard beside the Secret Manager and Cloud KMS its renders and keys use, and its IAM test in the iam shard |
| `CLOUDBURROW_TEST_ALLOYDB` | `CLOUDBURROW_ALLOYDB_ENDPOINT` | AlloyDB for PostgreSQL (#2191), `--services alloydb`; gRPC and JSON on one port; run in the sql shard |
| `CLOUDBURROW_TEST_ALLOYDB_CONNECTOR` | `CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT` | the AlloyDB connectors' listener, set only when it is not at port 5433 (`--alloydb-connector` or `--port-base` moved it, #2386, or another instance holds it); the connector's WithDialFunc redirects to it. Unset, a test dials 5433 only when the instance under test's `cloudburrow env` reports no listener of its own elsewhere; otherwise it fails naming the variable (#3031) |
| `CLOUDBURROW_TEST_ALLOYDB_TLS` | `CLOUDBURROW_ALLOYDB_TLS_ENDPOINT` | the AlloyDB Admin API over TLS, which the Java and Python connectors of `TestAlloyDBConnectorsSendRealSQL` need (they open only TLS channels) |
| `CLOUDBURROW_TEST_ALLOYDB_CA` | `CLOUDBURROW_ALLOYDB_CA_FILE` | the certificate authority of that endpoint and of the clusters' servers, PEM: those connectors' trust store |
| `CLOUDBURROW_TEST_ALLOYDB_OMNI_RELAY` | `CLOUDBURROW_ALLOYDB_OMNI_RELAY_ENDPOINT` | the AlloyDB Omni engine's model relay (#2290), which `TestAlloyDBOmniModelRelay2290` signs in to and calls Vertex AI through with the official Go clients, standing in for Omni's ML agent |
| `CLOUDBURROW_TEST_ALLOYDB_OMNI_KEYS` | `CLOUDBURROW_ALLOYDB_OMNI_KEYS_DIR` | each AlloyDB server's service account key, which that test signs in with |
| `CLOUDBURROW_TEST_MANAGEDKAFKA` | `CLOUDBURROW_MANAGEDKAFKA_ENDPOINT` | Managed Service for Apache Kafka (#2358), `--services managedkafka`; gRPC and JSON on one port; run in the managedkafka shard |
| `CLOUDBURROW_TEST_MANAGEDKAFKA_BROKERS` | `CLOUDBURROW_MANAGEDKAFKA_BROKERS` | the brokers' SASL_SSL front on the host, which every cluster's bootstrap and broker names reach (by SNI); a Kafka client dials it with the cluster's bootstrap address as the TLS server name |
| `CLOUDBURROW_TEST_MANAGEDKAFKA_MTLS` | `CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS` | the brokers' mTLS listener on the host (Google's port 9192), which a client with a certificate its cluster's CA pools issued reaches by SNI |
| `CLOUDBURROW_TEST_MANAGEDKAFKA_CA` | `CLOUDBURROW_MANAGEDKAFKA_CA_FILE` | the certificate authority of the brokers' certificates, PEM: the Kafka clients' trust store |
| `CLOUDBURROW_TEST_APPHUB` | `CLOUDBURROW_APPHUB_ENDPOINT` | App Hub (#2110), `--services apphub`; gRPC and JSON on one port; run in the run shard, which deploys the Cloud Run service and job it discovers |
| `CLOUDBURROW_TEST_FILESTORE` | `CLOUDBURROW_FILESTORE_ENDPOINT` | Filestore (#2192), `--services filestore`; gRPC and JSON on one port; each instance an NFS server in Docker on the `kind` network; run in the gke shard, whose clusters' pods mount the shares |
| `CLOUDBURROW_TEST_MONITORING` | `CLOUDBURROW_MONITORING_ENDPOINT` | Cloud Monitoring (#1939), `--services monitoring`; gRPC and JSON on one port |
| `CLOUDBURROW_TEST_CLOUDSQL_CONNECTOR` | `CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT` | the Cloud SQL connectors' TLS listener (#1364); `TestCloudSQLConnectorDialsBothServers` redirects the connector's dial of port 3307 to it only when an instance was started with `--cloudsql-connector` on another port. Every shard serving Cloud SQL exports it (empty, so unset, in CI). Unset, a test dials 127.0.0.1:3307 only when the instance under test holds it: its `cloudburrow env` reports no listener elsewhere and no other running instance recorded 3307; otherwise the test fails naming the variable, never reaching another instance's (the demo's) listener (#3031) |
| `CLOUDBURROW_TEST_BIGQUERY`, `CLOUDBURROW_TEST_BIGQUERY_STORAGE`, `CLOUDBURROW_TEST_BIGQUERY_PROJECT` | `CLOUDBURROW_BIGQUERY_ENDPOINT`, `CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT`, `GOOGLE_CLOUD_PROJECT` | BigQuery, whose emulator serves the instance's one project |
| `CLOUDBURROW_TEST_LOCALAI` | the `local AI:` line of `up.log` | the generation tests and `TestBigQueryMLRemoteGenerateText` and `TestBigQueryMLRemoteDefaultConnection` (#1760, #1765; `TestBigQueryMLRemoteConnectionPermissions` needs only `CLOUDBURROW_TEST_BIGQUERY` and Resource Manager; BigQuery ML's remote models on the local runtime, with `CLOUDBURROW_TEST_BIGQUERY` and `--services bigquery`); only with `--local-ai-model` |
| `CLOUDBURROW_TEST_PREDICTION` | the `local AI:` line of `up.log` | `TestPredictionClientReachesACustomEndpoint` and the other prediction tests, with `SCALE_RUN`; any instance with Cloud Run, which starts the local AI endpoint for PredictionService (#1193); CI's scale shard sets it (#1821) |
| `CLOUDBURROW_TEST_APPENGINE_URL` | the `--appengine-url` the instance was started with, from its flags, such as `http://127.0.0.1:18506`, which the run shard passes (#1568), on a free port | `TestTasksAppEngineDelivery` and `TestSchedulerAppEngineDelivery` (#1506), which serve the stand-in App Engine app there; when it is set, `TestTasksAppEngineTargets` and `TestSchedulerAppEngineTarget` (the 404s of an instance without it) skip |
| `CLOUDBURROW_TEST_PIPELINE_IMAGE` | an image already on the host's Docker, with `sh`, that the Vertex AI Pipelines tests' tasks run (default `python:3-alpine`; CloudBurrow never pulls a task's image) (#2173) | `TestVertexAIPipeline*` and `TestIAMEnforcementVertexAIRunIdentity`, which skip when the image is not on the host |
| `CLOUDBURROW_TEST_IAM_ENFORCEMENT` | `on` when the instance was started with `up --iam-enforcement=on`, from its runtime file (#1879) | every `TestIAMEnforcement*` test, which skips unless it is `on`; CI's `iam` shard runs them against an instance of their own. With it `on`, the suite's default HTTP transport adds the instance's own ID token to a request for a Cloud Run service's host that carries no `Authorization` (`ownerinvoke1879_test.go`), so the Cloud Run suites invoke as the owner |
| `CLOUDBURROW_TEST_EMBEDDINGS` | the `local AI:` line of `up.log`, set only when that block's `embeddings: POST …` line says the embedding runtime loaded (#1765; `embeddings: not loaded` leaves it unset) | `TestBigQueryMLRemoteGenerateEmbedding` (#1760, with `CLOUDBURROW_TEST_BIGQUERY`), `TestEmbeddingGemmaThroughTheOfficialSDK`, `TestEmbeddingGemmaThroughThePredictionClient`, `TestEmbedContentThroughThePredictionClient`, `TestRawPredictOnTheEmbeddingModel`, `TestStreamingPredictOnTheEmbeddingModel` and, with `CLOUDBURROW_TEST_CONSOLE`, `TestEmbedContentEmbedsImagesThroughThePredictionClient` (#1454, which downloads and loads `embeddinggemma-2-onnx-community`, 882 MB, through the console's Local models), `TestEmbedContentEmbedsAudioThroughThePredictionClient` (#1651, the same, and with `CLOUDBURROW_TEST_STORAGE`; it fetches the model card's 1.9 MB `jfk.wav` from Hugging Face, pinned by SHA-256), `TestEmbedContentEmbedsMP3ThroughThePredictionClient` (#1721, the same; it embeds `testdata/jfk.mp3` beside that WAV), `TestEmbedContentEmbedsMPEG25MP3ThroughThePredictionClient` (#1734, the same; it embeds `testdata/jfk-mpeg25-8k.mp3` and `testdata/jfk-mpeg25-11k.mp3`), `TestEmbedContentEmbedsAVideosAudioTrackThroughThePredictionClient` (#1732, the same; it embeds `testdata/turtle-jfk.mp4` with its audio track), `TestEmbedContentEmbedsVP9AndAV1ThroughThePredictionClient` (#1731, the same; VP9 and AV1 clips from `internal/embedding/testdata`), `TestEmbedContentEmbedsMultichannelWAVAndGrayVideoThroughThePredictionClient` (#1651, the same; a 5.1 copy of `jfk.wav`, `testdata/jfk-alaw.wav`, a monochrome H.265 clip and a 5.1 PCM MOV from `internal/embedding/testdata`), `TestEmbedContentEmbedsADPCMWAVAndLosslessAndMultichannelTracksThroughThePredictionClient` (#1651, the same; `testdata/jfk-ima.wav`, `testdata/jfk-ms.wav` and clips with FLAC, ALAC and 5.1 AAC tracks, `testdata/va-jfk-*.mp4`), `TestEmbedContentEmbedsSurroundAACAndG711TracksAnd3BitADPCMThroughThePredictionClient` (#1651, the same; clips with 7.1, 5.1 HE-AAC and µ-law tracks, `testdata/va-jfk-*`, and `testdata/jfk-ima3.wav`), `TestEmbedContentEmbeds2And5BitADPCMAndMP3WAVsThroughThePredictionClient` (#1651, the same; `testdata/jfk-ima2.wav`, `testdata/jfk-ima5.wav` and `testdata/jfk-mp3.wav`), `TestEmbedContentEmbedsHEICAndAnimatedWebPThroughThePredictionClient` (#1724, the same, with `CLOUDBURROW_TEST_STORAGE`), `TestConsoleEmbeddingsPlaygroundMatchesTheOfficialSDK` (#1305) and `TestConsoleLocalModelsUnloadDeleteDownloadLoad` (#1306, which downloads the model again) and `TestConsoleLocalModelsLoadEmbedUnload` (#1396, with `CLOUDBURROW_TEST_CONTROL` and the admin token); only from a `make build-onnx` binary started with `--local-ai-embeddings` and `ONNXRUNTIME_LIB` set (#41) |
| `CLOUDBURROW_TEST_ONNX` | set by hand (`1`) when the instance is a `make build-onnx` binary started with `ONNXRUNTIME_LIB` set | `TestBigQueryMLImportedONNXModel` (#1711, BigQuery ML's imported ONNX models, with `CLOUDBURROW_TEST_STORAGE`); without it, `TestBigQueryMLONNXNeedsTheOnnxBuild` checks the default build's 501 |
| `CLOUDBURROW_TEST_SPARK` | set by hand (`1`), or by the spark shard of scripts/compat-shards.sh, on a host whose Docker may pull the pinned `apache/spark` images (about 1.5 GB each, one per Spark of the runtime versions) and fetch Google's BigQuery connectors for Spark from Maven Central | `TestBigQuerySparkStoredProcedures`, `TestBqSparkStoredProcedure`, `TestBigQuerySparkProcedureRuntimesAndTypes`, `TestBigQuerySparkProcedureContainerImage` (with `CLOUDBURROW_TEST_RUN`, whose port serves Artifact Registry) and `TestBigQuerySparkProcedureInvoker` (with `CLOUDBURROW_TEST_METADATA` and Resource Manager) (#2104, BigQuery's stored procedures for Apache Spark, with `CLOUDBURROW_TEST_BIGQUERY`, `CLOUDBURROW_TEST_STORAGE` and `CLOUDBURROW_TEST_LOGGING`); set nightly by nightly-sql-ephemeral.yml's spark job, and never in ci.yml, whose `never` list names them |
| `CLOUDBURROW_TEST_REMOTE_STANDIN`, `CLOUDBURROW_TEST_REMOTE_INGRESS` | set for an instance started with `up --compute ssh://…` on the stand-in remote host (#2209): the stand-in's container name, which `scripts/remote-compute-standin.sh` prints, and the instance's ingress, `127.0.0.1:<--port-ingress>`, which the host publishes and the instance forwards here; run the tests with the `DOCKER_HOST` `cloudburrow env` exports for the instance, so `kind load` reaches the host | `TestRemoteComputeTheClusterRunsOnTheHost`, `TestRemoteComputeServesTheDefaultServices` ([remote-compute.md](../../docs/remote-compute.md)); the rest of the suite runs against such an instance unchanged. CI's `remotehosts` shard sets both (`scripts/remote-compute-shard.sh`, `compat_remote_exports`; #2259) |
| `CLOUDBURROW_TEST_DOWNLOADS` | set by hand (`1`) to let tests download test data that is not cached yet; not an instance's | `TestEmbedContentEmbedsAFullParametricStereoTrackThroughThePredictionClient` (#1754, with `CLOUDBURROW_TEST_EMBEDDINGS` and `CLOUDBURROW_TEST_CONSOLE`, as the other EmbedContent tests): it reads ISO/IEC 14496-26's `al_sbr_ps_06.mp4` and `al_sbr_ps_06_ur.wav` through `internal/isoconformance`, which fetches them (about 3 MB, by HTTP range requests out of ISO's zips, pinned by SHA-256 and ISO's MD5) into the user's cache directory, never the repository; without the variable a file not cached yet skips the test |
| `CLOUDBURROW_TEST_GCLOUD` | `--gcloud` (CI: `tools-container`), else `gcloud` on PATH | the gcloud, gsutil and bq tests, which then fail rather than skip without the tools container; the gcloud that runs is always the tools image's (#2174) |
| `CLOUDBURROW_TEST_TOFU` | `--tofu` (CI: `tools-container`), else `tofu` on PATH | the `TestTofu*` tests, which then fail rather than skip without the tools container; the tofu that runs is the tools image's (#2174) |

Not set by the script, because no instance has a value for them: each is a test mode or a
fixture a job makes for itself. `test/repo` fails when a variable in `test/compat` is in
neither list.

| Variable | Needed by |
| --- | --- |
| `CLOUDBURROW_TEST_KMS_PROBE`, `CLOUDBURROW_TEST_SECRETS_PROBE`, `CLOUDBURROW_TEST_TASKS_PROBE`, `CLOUDBURROW_TEST_SCHEDULER_PROBE`, `CLOUDBURROW_TEST_WORKFLOWS_PROBE`, `CLOUDBURROW_TEST_GKE_LOGS_PROBE`, `CLOUDBURROW_TEST_COMPUTE_REOPEN_PROBE`, `CLOUDBURROW_TEST_COMPUTE_TUNNELS_PROBE`, `CLOUDBURROW_TEST_METADATA_BOOT_PROBE` | the restart probes' setup: the file each writes its fixture to |
| `CLOUDBURROW_TEST_KMS_EXPECT`, `CLOUDBURROW_TEST_SECRETS_EXPECT`, `CLOUDBURROW_TEST_TASKS_EXPECT`, `CLOUDBURROW_TEST_SCHEDULER_EXPECT`, `CLOUDBURROW_TEST_DATASTORE_EXPECT`, `CLOUDBURROW_TEST_FIRESTORE_EXPECT`, `CLOUDBURROW_TEST_MEMORYSTORE_EXPECT`, `CLOUDBURROW_TEST_MYSQL_EXPECT`, `CLOUDBURROW_TEST_CLOUDSQL_EXPECT`, `CLOUDBURROW_TEST_WORKFLOWS_EXPECT`, `CLOUDBURROW_TEST_GKE_LOGS_EXPECT`, `CLOUDBURROW_TEST_COMPUTE_REOPEN_EXPECT`, `CLOUDBURROW_TEST_COMPUTE_TUNNELS_EXPECT`, `CLOUDBURROW_TEST_METADATA_BOOT_EXPECT` | the restart probes: `present` after a persistent restart, `absent` after an ephemeral one; `TestComputeReopenAcrossRestart2572`, `TestComputeTunnelsAcrossRestart2679` and `TestMetadataRedirectAcrossRestart2687` also take `crash`, a developer's check after the setup, a `kill -9` of `up`'s process and `up` again (#2572, #2679, #2687); `TestMetadataRedirectAcrossRestart2687` reads `CLOUDBURROW_TEST_KIND_EGRESS`'s log, skipping without it |
| `CLOUDBURROW_TEST_CLOUDSQL_SETUP` | `TestCloudSQLRestartSetup` |
| `CLOUDBURROW_TEST_DATAPROC_HDFS_SETUP`, `CLOUDBURROW_TEST_DATAPROC_HDFS_EXPECT` | `TestDataprocHDFSRestartSetup` and `TestDataprocHDFSAcrossRestart` (#2188), the spark job of nightly-sql-ephemeral.yml: a Dataproc cluster's HDFS across a persistent restart (`present`) |
| `CLOUDBURROW_TEST_FIRESTORE_SETUP` | `TestFirestoreRestartSetup` |
| `CLOUDBURROW_TEST_STORAGE_RESTART_PROBE` | `TestStorageAcrossRestart`: `<mode>:<file>` |
| `CLOUDBURROW_TEST_STORAGE_VERSIONING_PROBE` | `TestStorageVersioningPersistentMode`, against the builtin `storage-server` |
| `CLOUDBURROW_TEST_SIGNING_KEY`, `CLOUDBURROW_TEST_SIGNING_EMAIL` | the signed URL tests, against a builtin `storage-server` started with `--signing-cert` |
| `CLOUDBURROW_TEST_FUNCTIONS` | `TestFunctionsFrameworkBuiltWithBuildpacks`, `TestFunctionsRebuildReusesLayers` and `TestFunctionsBuildBrokenModulePathFails`, which run only when it is `1` |
| `CLOUDBURROW_TEST_STEP_IMAGE` | the Cloud Build arbitrary-step tests (#1382): the shell image their steps run, instead of `alpine:3.20`, for one already on the host |
| `CLOUDBURROW_TEST_CLOUD_SQL_PROXY` | `TestCloudSQLAuthProxyBinary` (#1421): Google's `cloud-sql-proxy` binary, the linux/amd64 release pinned by SHA-256, as `make -s cloud-sql-proxy` downloads it and prints its path; it runs in the tools container, never on the host, and `TestCloudSQLAuthProxyEscapeIsCaught` checks that its attempt on Google's Admin API is blocked and counted (#2280); CI's sql shard sets it |
| `CLOUDBURROW_TEST_KIND_EGRESS` | `TestKindNodesBlockGoogleAtTheNetworkLayer`: the directory of `test/tools/kindblock`'s watch (its logs and the probe's expected lines), which `scripts/kind-egress-block.sh start` makes. Unset, the probe skips (#2390) |
| `CLOUDBURROW_TEST_TOOLS_PREBUILT` | `TestMain` and the tools container: a directory holding the tools shim (`toolshim`) and the sink (`sink`, linux/amd64), built ahead of the run, used instead of building them; ci.yml's `test-binaries` job builds them beside `compat.test`. Unset, they are built from `testdata/tools/shim` and `testdata/egress/sink` |
| `CLOUDBURROW_TEST_SDKBOX` | `TestSDKBoxBlocksGoogleAtTheNetworkLayer` (#2174): the prebuilt `test/tools/sdkbox` runner, which ci.yml's `test-binaries` job builds beside `compat.test` (the same binary `make compat-python`/`compat-node` run as `SDKBOX`). Unset, the test builds it |
| `CLOUDBURROW_TEST_GOCAGE_LOG` | `TestGoClientsBlockedAtTheNetworkLayer2389` (#2389): the sink's log of the cage compat.test runs in (`test/tools/gocage`), which the cage sets and nothing else; the probe appends its `GOCAGE-EXPECT` window to it |
| `CLOUDBURROW_TEST_GOCAGE_PROBE` | `TestGoClientsBlockedAtTheNetworkLayer2389` (#2389): `1` runs the escape probe, which then requires the cage; ci.yml sets it in the storage shard alone, and it is never set on a developer's host |
| `CLOUDBURROW_TEST_OSV_REQUIRED` | `TestArtifactRegistryVulnerabilityScanning`, `TestGcloudArtifactsVulnerabilityScanning` (#1917), `TestArtifactRegistryLanguagePackageLicenses` (#2072), and the browser suite's `TestCloudRunArtifactRegistryVulnerabilitiesTabThroughThePage` and `TestCloudRunArtifactRegistryLanguageLicensesThroughThePage`: set, a scan that finds the scanner not prefetched fails the test instead of skipping it; CI's run shard sets it after `go run ./tools/osvmirror fetch -dir <state dir>/cache -ecosystems Alpine,Go,Maven,PyPI,npm`; a scan of an ecosystem whose snapshot is not prefetched is reported as not prefetched too |
| `CLOUDBURROW_TEST_VISION_LABELS` | `TestBigQueryMLAnnotateImageLabels` (#1799): when set, runs ML.ANNOTATE_IMAGE's `LABEL_DETECTION`, for which the instance downloads MediaPipe's EfficientNet-Lite0 classifier (18.6 MB, pinned by SHA-256) from storage.googleapis.com the first time; needs `CLOUDBURROW_TEST_LOCALAI` and `CLOUDBURROW_TEST_BIGQUERY` |
| `CLOUDBURROW_TEST_VISION_DETECT` | `TestBigQueryMLAnnotateImageDetections` (#1799): when set, runs ML.ANNOTATE_IMAGE's `FACE_DETECTION` and `OBJECT_LOCALIZATION`, for which the instance downloads MediaPipe's EfficientDet-Lite0 object detector (13.8 MB) and BlazeFace short-range face detector (0.2 MB), pinned by SHA-256, from storage.googleapis.com the first time; needs `CLOUDBURROW_TEST_LOCALAI` and `CLOUDBURROW_TEST_BIGQUERY` |
| `CLOUDBURROW_TEST_TIMESFM` | `TestBigQueryAIForecast2293` (#2293): when set, runs BigQuery's `AI.FORECAST`, `AI.DETECT_ANOMALIES` and `AI.EVALUATE`, for which the instance starts its own TimesFM 2.5 on its cluster the first time (a pod that installs PyTorch's CPU build and `timesfm` and downloads `google/timesfm-2.5-200m-pytorch`, 925 MB, Apache-2.0, anonymously from Hugging Face at a pinned revision); needs `CLOUDBURROW_TEST_BIGQUERY`; the bqforecast shard sets it. And the `TestModelGardenTimesFM*2292` tests (#2292): Model Garden's TimesFM publisher models deployed through `ModelGardenClient.Deploy` on the instance's cluster (TimesFM 2.0, 2.0 GB, 1.0, 814 MB, and 2.5, `google/timesfm-*-pytorch`, Apache-2.0, anonymously at pinned revisions), with Predict's timestamps, `freq` and covariates; needs `CLOUDBURROW_TEST_LOCALAI`; the mgtimesfm and mgtimesfm1 shards set it |
| `CLOUDBURROW_TEST_GATED_MODEL_FIXTURE` | `TestBigQueryGatedModels2295` (#2295): set to `1` for `up` and the test, the instance's model broker serves a fake hub of bytes that are not the checkpoints and answers the fixture's headers: the fixture's acceptance is recorded and the TimesFM 3.0 download is attempted from the fake hub and refused by its pinned hash, and the stub model answers multivariate `AI.FORECAST`, TimesFM 3.0 and `AI.EVALUATE`'s TabFM form so their output schemas are checked. It accepts no licence: no test sets `--accept-timesfm-noncommercial-terms`, `--accept-tabfm-noncommercial-terms` or their variables, and nothing downloads `google/timesfm-3.0-pytorch` or `google/tabfm-*-pytorch`. Without it the test checks the refusals alone; the bqforecast shard sets it |
| `CLOUDBURROW_TEST_HF_DEPLOY` | `TestModelGardenDeploysOnHuggingFacePyTorchInference`, `TestModelGardenDeploysAnONNXModel` and `TestModelGardenDeploysAnMLXModel` (#2148): when set, deploy M-FAC/bert-tiny-finetuned-sst2 (18 MB) and hf-internal-testing/tiny-stable-diffusion-torch (9 MB) on the PyTorch Inference runtime, onnx-community/bert-tiny-finetuned-sms-spam-detection-ONNX on ONNX Runtime and mlx-community/SmolLM-135M-Instruct-4bit (79 MB) on mlx-lm, onto the instance's cluster, each pod installing about 1 GB of pinned Python packages; in the localai shard's list, skipped there without it. `TestModelGardenDeploysHuggingFaceModels` (#1840): when set, deploys Qwen/Qwen2.5-0.5B-Instruct (0.95 GB) and BAAI/bge-small-en-v1.5 (0.38 GB) from huggingface.co through ModelGardenService.Deploy, which pulls the vLLM CPU (5.5 GB) and Text Embeddings Inference CPU (0.9 GB) images; needs `CLOUDBURROW_TEST_PREDICTION` (Cloud Run enabled) and Docker, and runs in no CI shard |
| `CLOUDBURROW_TEST_METAL` | `TestModelGardenDeploysAGGUFModelOnTheAppleGPU` and `TestModelGardenDeploysAnMLXModelOnTheAppleGPU` (#2155): when set on macOS with Apple silicon, deploy Qwen/Qwen2.5-0.5B-Instruct-GGUF (Q4_K_M, 491 MB) on llama.cpp and mlx-community/Qwen2.5-0.5B-Instruct-4bit (290 MB) on mlx-lm with `NVIDIA_L4` (the Apple GPU, as host processes), check Predict, RawPredict and chat through the official Go client, the Metal device and offload log lines in Cloud Logging and a chat from the cluster through the Service, and log GPU against CPU (a CPU deploy of the same GGUF in the cluster) tokens per second; `TestGenerateContentOnTheAppleGPU` (#2159), against an instance with `--local-ai-model` on `--local-ai-accelerator metal` and the macOS `cloudburrow_generate` installed, checks that a Gemini stream through the official SDK is generated by a host `cloudburrow_generate --backend=gpu` with no runtime container, and logs its rate (every other generation test runs unchanged against that instance); the first run downloads llama.cpp (17 MB) and mlx-lm (about 300 MB); in no CI shard (CI has no Mac GPU) |
| `CLOUDBURROW_TEST_ALLOYDB_LOG_BURST` | `TestAlloyDBLogBurst2810` (#2810): set to `<MB/s>,<seconds>` (for example `70,60`, the 4 GB a minute the collector must keep up with), a PG17 primary with the user's auto_explain on every execution writes plan lines at that rate for that time, and the test fails on any WARNING line saying the collector passed over part of the server log; it refuses more than 10 GiB a run. Unset, it skips; in no CI shard, since the burst writes gigabytes to the instance's node |
| `CLOUDBURROW_TEST_SKIP_RUN_PULL` | `TestArtifactRegistryDockerRegistry` (#1383): when set, skips deploying a Cloud Run service from the pushed image, the slower part of the test |
| `CLOUDBURROW_TEST_NAMESPACE` | the Spanner restart and in-cluster tests; defaults to `cloudburrow`, the namespace every instance uses |

The restart probes are driven by ci.yml's compat job, which runs each setup, stops the
instance, brings it up again and runs each probe with these set; see
[docs/compatibility.md](../../docs/compatibility.md).

`GOOGLE_APPLICATION_CREDENTIALS` is deliberately **not** exported for the run: the harness
refuses to start with cloud credentials in the environment, and the credentials test sets the
fixture for its own call only. That is what proves the fixture answered rather than a
developer's real gcloud login.

The cluster name is needed to `kind load` the fixture image into **CloudBurrow's own**
cluster, and the kubeconfig to port-forward the Knative gateway — CloudBurrow does not
publish it on a host port. Both are skips, not failures, when unset.

### gcloud and Terraform run behind a network-layer egress block (#2174)

Every gcloud, gsutil, bq, docker-credential-gcloud, Terraform and OpenTofu command the
tests run, runs in the **tools container** (`toolscontainer_test.go`), never on the host:

- **The image** (`testdata/tools/Dockerfile`) is Google's `google/cloud-sdk:593.0.0-slim`, by
  digest, with Terraform 1.16.6, OpenTofu 1.12.6, and the `hashicorp/google` and
  `google-beta` 8.12.0 providers in a filesystem mirror. Each download is checked against a
  pinned SHA-256 at build time. The image's Terraform configuration names only that
  mirror, so `init` never reaches a registry. The image is linux/amd64, the one platform
  Google publishes, and runs emulated on an arm64 host.
- **The network** is a `docker network create --internal` network, with no route out. The
  test checks that Docker reports it as internal before any tool runs.
  - The one other container on it is a relay, which forwards to a listener in the test
    process. That listener dials only the host's loopback, and only for a connection that
    carries the run's token.
  - In the tools container, the nat table (`testdata/tools/init.sh`) does four things:
    - it carries every TCP connection to a loopback address to the same port on the
      host's loopback, where the instance and the tests' own servers listen;
    - it answers every DNS query with 198.18.0.1, which is routed nowhere. That covers
      `*.googleapis.com`, `*.google.com` and `metadata.google.internal`;
    - it sends every other connection or datagram to the sink, which logs it and
      refuses it (`testdata/egress/sink`);
    - it refuses IPv6.
  - Each logged attempt is an **escape**. The test whose tool made it fails, and so does
    the run, at the end.
- **The shim** (`testdata/tools/shim`) is what `PATH` names `gcloud`, `terraform` and the
  rest. `TestMain` puts it first on `PATH`, before any test runs. It runs the tool with
  `docker exec`, with the caller's working directory, environment and uid.
  - Only the temporary directory (read-write), the repository, and the instance's state
    directory, fixture and kubeconfig are mounted. Each is mounted at its own path.
  - The shim refuses a path outside those mounts, and any path under
    `~/.config/gcloud`. Until a test has started the container, it runs nothing.
- **It fails closed.** Without Docker, or without an internal network, these tests skip and
  give the reason. They fail instead when `CLOUDBURROW_TEST_GCLOUD` or
  `CLOUDBURROW_TEST_TOFU` is set, as CI sets them. A tool is never run on the host.
- **No proxy is part of the block.** The harness sets no proxy variable for a tool
  (`toolEnv`, `withoutProxy`), and the shim passes none the run inherited, nor gcloud's
  `CLOUDSDK_PROXY_*`, into the container. Before #2174 a refusing proxy stopped a client that
  honoured it without counting the attempt, and a client that ignored it (as one did on
  2026-11-20) got round it; a developer's proxy on the loopback would be reached through the
  relay. Now every attempt meets the network and is counted. The one proxy a tool sees is the
  one the command under test sets itself: `cloudburrow terraform --intercept-hardcoded`'s
  loopback intercept, which refuses all but the hosts it serves locally.
- **A test that measures a known attempt** (a provider's or bq's hard-coded Google host:
  `TestTerraformBigQueryTableDropColumnHardCoded`, `TestBqIgnoresTheOverrideWithoutNouseGoogleAuth`)
  calls `expectEscapes` with the host and port, and asserts that the lookup and the
  connection were logged. Those lines alone fail neither the test nor the run; any other
  escape does. `toolEscapes` gives a test every escape since a point, to assert none.

`TestToolsContainerBlocksGoogleAtTheNetworkLayer` is the self-test. It runs on a stack of its
own, and checks these things:

- a bare container on the internal network cannot reach 192.0.2.1 or 169.254.169.254, and
  cannot resolve `storage.googleapis.com`;
- in the tools container, with no proxy variable set, curl to `https://storage.googleapis.com`,
  `http://169.254.169.254` and `http://metadata.google.internal` fails, and so does gcloud
  with no endpoint override. Each attempt is logged as an escape;
- through the shim, the path every compat test's tools take, with the caller's environment
  naming an inherited proxy (`HTTPS_PROXY` and the rest, and `CLOUDSDK_PROXY_*`, at a
  recording server on the host's loopback): gcloud with no endpoint override, and a
  Terraform plan reading a bucket with no custom endpoint, fail; the proxy is sent nothing;
  and the lookup of `storage.googleapis.com` and the connection to its answer are logged as
  escapes;
- the relay still reaches a server on the host's loopback.

None of these requests leaves the machine.

### The Python and Node.js suites run in their box (#2174)

The official Python and Node.js suites (`test/compat-python`, `test/compat-node`) run only
in a container on an internal Docker network, never on the host. Before this change they ran
on the host, and only their in-process guards (`conftest.py`, `guard.mjs`) stood between
them and Google. A patched socket is not a block: Python's gRPC clients connect from C,
which `conftest.py` cannot see, and a subprocess, or a library with sockets of its own,
gets round a patch.

`make compat-python` and `make compat-node` run the suites through `test/tools/sdkbox`
(`SDKBOX`). It is the tools container's design:

- **The image** comes from the suite's own `Dockerfile`, pinned by digest: Python 3.12,
  or Node.js 24.21.0, with `iptables`. The clients are installed from the committed
  `requirements.lock` (`--require-hashes`) or `package-lock.json` (`npm ci
  --ignore-scripts`). The image is tagged by the hash of those files, so a lock change
  rebuilds it. The install is the only step that uses a network.
- **The network** is internal (`docker network create --internal`), and `sdkbox` checks it
  before anything runs. A relay is the one container that can reach the host. It dials only
  `sdkbox`'s listener, which carries a connection to the host's loopback only when the
  connection names the run's token.
- **The entrypoint** (`test/tools/sdkbox/init.sh`) installs the tools container's nat rules,
  then runs the suite as the caller's uid:
  - a connection to a loopback address reaches the same port on the host's loopback, where
    the instance listens;
  - every DNS query is answered with 198.18.0.1;
  - every other connection or datagram is logged and refused by the sink
    (`testdata/egress/sink`);
  - IPv6 is refused.
- **What the suite sees.** It runs on a copy of the suite and of `docs/examples`, with the
  instance's variables as a file (`CLOUDBURROW_ENV_JSON`). `sdkbox` writes that file from
  `cloudburrow env --format json`, or copies the caller's `CLOUDBURROW_ENV_JSON`. Each
  variable that names a file, such as the ADC fixture, gets that file's directory mounted
  read-only. Nothing under `~/.config/gcloud` is ever mounted. No other variable of the
  caller's goes in, apart from `CLOUDBURROW_TEST_SIGNING_KEY`, `CLOUDBURROW_TEST_SIGNING_EMAIL`,
  `NO_COLOR` and `FORCE_COLOR`. In particular, no proxy variable is part of the block.
- **The verdict.** Before the suite runs, the box connects to 192.0.2.1 as the suite's user.
  After the suite, `sdkbox` requires that control connection in the log: an empty log proves
  nothing unless the counter counts. Any other logged attempt fails the run, even when every
  test passed.
- **It fails closed.** Without Docker, or with a network Docker does not report as internal,
  nothing runs.

`TestSDKBoxBlocksGoogleAtTheNetworkLayer` (`sdkbox_test.go`, storage shard) is the
self-test. It runs each image's probe (`probe.py`, `probe.mjs`) with no guard, no proxy
variable and no instance. The probes try to reach Google:

- HTTPS to `storage.googleapis.com` and `oauth2.googleapis.com`;
- the metadata server, by address and by name;
- google-auth's and google-auth-library's own metadata lookup and token request;
- a gRPC channel to `pubsub.googleapis.com`.

The test checks these things:

- every attempt fails and is logged;
- the same attempts, without `-allow-escapes`, fail the run;
- an internal network's own Docker resolver does not resolve `example.com`. The KFP, GCPC,
  Vertex AI SDK, Beam and connector containers on `internalNetwork` use that resolver without
  the sink, so a lookup there never leaves the machine either.

`TestSDKSuitesRunOnlyInTheirBox` (`test/repo`) keeps the two Makefile recipes on `$(SDKBOX)`.
It also checks that no workflow runs either suite, or installs its clients, any other way.

### compat.test's own Go clients run in a cage (#2389)

`compat.test` (and `browser.test`, and test/e2e's and test/k8s's binaries) builds Google's
official Go clients in process, on the host. The harness keeps them local by configuration:
`requireLocal` refuses an endpoint variable that is not loopback, and each client is built with
the harness's endpoint and options. A client or library that ignored those (a token source that
refreshes at a hard-coded host, a metadata probe, a metrics exporter) would have reached Google
from the host, and nothing counted it. `test/tools/gocage` adds the network-layer block.

It cannot be the SDK suites' box. The binary drives the host's Docker with bind mounts of its
own temporary directories, starts the tools container and the probes' containers as siblings,
binds loopback ports the instance and those containers dial back (the Cloud SQL connectors'
`127.0.0.1:3307`, `httptest` servers, the tools and sdkbox relays), runs the CLI against the
instance's state directory, and runs Chrome against the console. In a container, every one of
those would need a relay of its own, or would break. So the binary stays on the host, and the
block goes round its process tree:

- **The cgroup.** `gocage` starts the command in a cgroup v2 of its own
  (`/sys/fs/cgroup/cloudburrow-gocage/<pid>`). Every process it starts inherits it: Chrome, the
  CLI, `kubectl`, `kind`, `docker`, `go build`. The command waits, running nothing, until it is
  in the cgroup.
- **The rules.** `iptables` and `ip6tables` rules in `OUTPUT` match that cgroup's sockets
  (`-m cgroup --path`), so nothing else on the host is touched. The Actions runner keeps GitHub,
  and Docker's containers, whose traffic is forwarded rather than sent, keep their own blocks.
  - **Allowed:** a connection or datagram to the loopback (the instance's ports, kind's API server,
    the relays) or to 10/8, 172.16/12 or 192.168/16 (Docker's and kind's networks, the Compute
    Engine VM containers).
  - **Sent to the sink:** every DNS query, to any server. The sink (`testdata/egress/sink`, on
    the loopback) logs the name and answers 198.18.0.1, routed nowhere; `*.localhost` gets
    127.0.0.1, unlogged. Every other TCP connection and UDP datagram goes to the sink too, which
    logs it and refuses it.
  - **Refused and counted:** anything else the nat table did not take, in the filter table, and
    IPv6 anywhere but `::1` and `fc00::/7`.
  - **Dropped, not counted:** multicast and broadcast, which stay on the local segment.
- **The count.** Before the command runs, a control connection to 192.0.2.1 is made from inside
  the cgroup. The command runs only once the sink has counted it. After the command, any other
  EGRESS line, or any packet in the filter table's count, fails the run, whatever the tests did.
- **Modules.** The `go build`s some tests run fetch modules through a GOPROXY relay on the
  loopback. `gocage` serves the relay from outside the cgroup, from the caller's GOPROXY. It
  speaks the module proxy protocol only, so it is not a general proxy. No proxy variable goes
  into the cage.
- **Image builds.** BuildKit's client fetches a base image's registry token itself, so a
  `docker build` or `docker buildx build` from inside the cgroup failed at Docker Hub's token
  endpoint (main run 47127606197's `cloudburrow-compat-tools`). `gocage` puts a `docker` shim
  first on the command's PATH (`dockerrelay.go`). The shim runs every other docker command as
  the real docker does, through the daemon, which is outside the cgroup. A build it hands
  over a socket in the cage's directory to `gocage`, outside the cgroup, which runs it with the
  caller's arguments, directory and `DOCKER_*`/`BUILDX_*` variables and streams its output back.
  The relay runs builds and nothing else, and refuses one that would push (`--push`, a
  registry output). Nothing in the cgroup gains a route out: what the build fetches, the
  outside docker fetches, as a developer's would. `TestImageBuildsReachTheCagesRelay`
  (`test/repo`) checks that no test runs docker by an absolute path, past the shim.
- **Fail closed.** `-mode require` (CI, through `test_bin`) runs nothing without cgroup v2,
  iptables, and root or `sudo -n`.
- **Where it runs.** `make test-compat`, `test-e2e` and `test-browser`, and `verify-local.sh`,
  run the binaries through it (`go test -exec`). On a Linux host with `sudo -n` that is the
  block. On macOS (`-mode auto`, the default) there is no per-process filter short of changing
  the host's firewall, so `gocage` says so and runs the binary as it is. There, only the
  configuration checks stand, as before (2026-12-02, open).

A process the command leaves running, such as an instance a test restarted, keeps the cgroup.
Once the rules are taken down it runs unblocked, and `gocage` names its pids.

The first full run in the cage found one escape of the harness's own: the metadata package's GCE
check, which `credentials.DetectDefault` and `google.FindDefaultCredentials` run when they find no
credentials file, sent an HTTP request to `169.254.169.254` from the host (the ADC guard tests).
`compat.test`'s `TestMain` now replaces the check's two probes with ones that answer "not on GCE"
and send nothing (`gcecheck.go`). `GCE_METADATA_HOST` still turns the check on, as for any client.
`TestTheHarnessNeverProbesTheMetadataServer2389` checks both. The escape probe below puts the
library's own probes back for its window.

PR #2456's first run under the cage found four more, each from the tests and none from the
product's workloads:

- `browser.test` links the same Google clients and made the same probe (`EGRESS tcp
  169.254.169.254:80`, the emulators parts). `test/browser/gcecheck_test.go` stubs both probes
  in an `init`, as `gcecheck.go` does here.
- The Marketplace browser tests' in-process console fetched the Docker Hub fixture's logos from
  Docker Hub's CDN (`djeqr6to3dedg.cloudfront.net`). `console.Marketplace.Logos` is the transport
  it reads logos through, and the tests give it `marketplacetest.Logos()`, which serves a PNG.
- `cloudburrow diagnose`, which `TestDiagnoseBundleHoldsNoCredentials` and the KMS test run,
  probes Docker Hub, `gcr.io`, `ghcr.io` and GitHub for `doctor`'s reachability rows. Both run it
  with `-offline`, which leaves the probes out ("unknown: not probed").
- The embedding tests fetched their pinned clips (`jfk.wav`, `sea-turtle.mp4`) from Hugging Face.
  `testdata/media.tsv` lists every such file with its SHA-256; CI fetches them once a run, before
  the cage, in the `host-tools` artifact (#3204), and each part checks them into
  `CLOUDBURROW_TEST_MEDIA` ("Check the tests' pinned media"), and the tests read them from
  there (`prefetchedMedia`), failing rather than fetching when one is missing. Without the
  variable (a developer's run) they fetch as before. `TestPinnedMediaIsListed` (`test/repo`)
  holds the tests' pinned media URLs to the list.

`TestGoClientsBlockedAtTheNetworkLayer2389` (`gocage2389_test.go`) is the escape probe. It runs
only when `CLOUDBURROW_TEST_GOCAGE_PROBE=1`, which ci.yml sets in the storage shard alone, never
on a developer's host. It refuses to run outside the cage, and first checks that its own
connection to 192.0.2.1 is counted. Then, from inside `compat.test` itself, it clears the
emulator, metadata and credentials variables and tries these clients, with no endpoint override:

- the Storage JSON API at `storage.googleapis.com`, with no credentials;
- the same with authorized-user credentials, whose token request goes to
  `oauth2.googleapis.com`;
- the metadata package's GCE check and project lookup (`169.254.169.254` and
  `metadata.google.internal`);
- a Pub/Sub gRPC channel to `pubsub.googleapis.com`.

Each must fail in the client, and each must be counted: the lookup of each name, and the
connection to 198.18.0.1:443 or 169.254.169.254:80. The probe writes `GOCAGE-EXPECT <regexp>`
lines to the sink's log (`CLOUDBURROW_TEST_GOCAGE_LOG`) before it starts and `GOCAGE-EXPECT-END`
after. EGRESS lines between them that match are the probe's: `gocage` prints them as `EXPECTED`
and does not count them against the run. Anything else, before or after, fails it.

`test/tools/gocage`'s own tests (`TestCageBlocksAndCounts`) put the block round a helper on a
Linux host that allows it. The helper must reach a loopback listener, see a name resolve to
198.18.0.1, and have its TCP connection, UDP datagram and lookup to TEST-NET addresses logged,
and the run must fail. `TestCompatBinariesRunOnlyInTheCage2389` (`test/repo`) checks that every
workflow that sources `test-bin.sh` sets `GOCAGE`. It also checks that every `go test` of these
packages that runs tests passes `-exec` through the cage, and that the Makefile's recipes do.

The Terraform and OpenTofu modules require `hashicorp/google` exactly. Each test copies
`testdata/terraform/.terraform.lock.hcl` into its module before init, so a provider package
that matches no locked hash fails init. Every one of these tests logs `gcloud version`,
`gsutil version`, `bq version`, or `terraform version -json` (`tofu version -json`).

`TestCloudRunRevisionReachesStorageAndPubSubWithNoClientOptions` needs Cloud Run, Storage and
Pub/Sub in one instance. It reads `CLOUDBURROW_TEST_RUN_STORAGE` and `CLOUDBURROW_TEST_RUN_PUBSUB`
when set, else `CLOUDBURROW_TEST_STORAGE` and `CLOUDBURROW_TEST_PUBSUB`; CI's run shard sets the
first pair, so the Storage and Pub/Sub suites do not run there a second time.
`TestCloudRunRevisionUsesInjectedMetadataADCAndServedEndpoints` also needs KMS, Scheduler and
Logging, read from `CLOUDBURROW_TEST_RUN_KMS`, `CLOUDBURROW_TEST_RUN_SCHEDULER` and
`CLOUDBURROW_TEST_RUN_LOGGING` when set, else `CLOUDBURROW_TEST_KMS`, `CLOUDBURROW_TEST_SCHEDULER`
and `CLOUDBURROW_TEST_LOGGING`.
`TestCloudRunRevisionGetsBigQueryRefusalsThroughTheFront` and
`TestCloudRunRevisionDialingTheBigQueryServiceGetsTheFront` (#881) need Cloud Run and BigQuery in one
instance, and read `CLOUDBURROW_TEST_RUN_BIGQUERY` when set, else `CLOUDBURROW_TEST_BIGQUERY`,
with `CLOUDBURROW_TEST_BIGQUERY_PROJECT`.
`TestAPodDialingTheBigQueryServiceGetsTheFrontWithoutCloudRun` (#902) runs a one-off pod on an
instance without Cloud Run, and needs `CLOUDBURROW_TEST_BIGQUERY`, `CLOUDBURROW_TEST_BIGQUERY_PROJECT`,
`CLOUDBURROW_TEST_KUBECONFIG` and `CLOUDBURROW_TEST_CLUSTER`, with docker, kind and go to build the
env probe; it skips where Cloud Run is enabled, whose tests cover it.

The `TestTofu*` tests run `cloudburrow terraform --binary tofu`, with the tools image's
OpenTofu. CI's storage shard sets `CLOUDBURROW_TEST_TOFU`, so they fail there without it.

`TestFunctionsFrameworkBuiltWithBuildpacks` (#678) runs only with
`CLOUDBURROW_TEST_FUNCTIONS=1`, and then needs `CLOUDBURROW_TEST_CLUSTER`,
`CLOUDBURROW_TEST_KUBECONFIG`, `pack`, and cluster
nodes that are amd64, the only platform Google's builder publishes. It starts a local
registry on a Docker network of its own, builds `testdata/function` twice through
`internal/buildpacks`, and deploys both images through the Cloud Run client. It removes its
registry, network and the function images it made; the builder and run images `pack` pulls
stay cached for the next run. No CI shard runs it; see
[docs/compatibility.md](../../docs/compatibility.md#what-ci-does-not-run-and-why).

`TestFunctionsRebuildReusesLayers` and `TestFunctionsBuildBrokenModulePathFails` (#678) are
gated by the same variable and need `pack` and Docker, but no cluster or instance: each
builds into a local registry of its own and runs nothing. The first builds
`testdata/function` twice to one image and asserts the rebuild's log reports
`Reusing layer '…'`; the second builds a copy whose `go.mod` declares a module path with no
dot and asserts the `build failed` error carries the buildpack's message. Both remove their
registry, network and the `pack-cache-*` volumes they created.

`TestPredictionStartupFailureIsReported` takes about **ten minutes**: Knative declares a
revision failed only after its 600s progress deadline. That latency is the finding, not an
accident — see [docs/prediction.md](../../docs/prediction.md).

### The instance's kind nodes run behind a network-layer egress block (#2390)

The workloads the tests deploy into the instance's kind cluster (Cloud Run revisions, Functions,
Kubernetes Engine pods, the AI model servers) and the nodes themselves (containerd, kubelet) are
behind a block of their own in every CI run that starts an instance, the remotehosts shard's
included (#2641: there the block reaches the stand-in host's Docker, and the stand-in itself has
no route off the machine; see docs/ci.md). It is the harness's opt-in, `scripts/kind-egress-block.sh` around `test/tools/kindblock`;
the product leaves its workloads' egress as it was.

- **Where.** In each kind node's network namespace: the instance's nodes and those of every
  Kubernetes Engine cluster it makes (`cloudburrow-NAME`, `cloudburrow-NAME-gke-*`). The
  watch blocks the nodes already running, then every node Docker starts or restarts.
- **What passes.** The loopback, the private ranges (RFC 1918's: the kind network, every
  cluster's pod and service ranges, the emulated VPCs and their Filestore and Compute Engine
  addresses; RFC 6598's; the link's) and the host's gateway, where the instance listens. Not
  the rest of Docker Desktop's 192.168.65.0/24 (its resolver and its HTTP proxy), and not
  169.254.169.254 unless the node holds it. An address of the node itself passes: a Cloud DNS
  cluster's nodes have 169.254.169.254 on their loopback, where CloudBurrow's node DNS server
  listens.
- **What does not.** Every other connection and datagram, and every DNS query but the
  cluster's own (CoreDNS's, which forwards an outside name to the node's resolver), go to a
  sink on the node (`testdata/egress/sink`). It logs each one and refuses it, answering a query
  with 198.18.0.1, which is routed nowhere; only a single-label name and `*.docker.internal`
  are answered from Docker's resolver. IPv6 off the link is refused.
- **The search walk.** A pod resolves a cluster name (`storage.cloudburrow.svc.cluster.local`)
  with `ndots:5` through its search list, which ends with the node's own search domains (an
  Azure-hosted runner's `<id>.cx.internal.cloudapp.net`). CoreDNS forwards such a suffixed name
  upstream, to the sink, and the sink's 198.18.0.1 answer ended the walk before the bare name was
  tried: the pod connected to 198.18.0.1's 8080, 9007 and 9031, the instance's own fronts, and
  was refused (main run 47127606197). The watch reads each node's search domains and the sink
  answers NXDOMAIN, unlogged, for a name under one of them, so the walk goes on to the cluster's
  name. The names themselves, Google's among them, are still answered 198.18.0.1 and logged.
  `rules_test.go` checks the rules' verdicts (the instance's ports on the host's gateway, the
  cluster and the kind network pass; everything off the machine goes to the sink) and the
  sink's answers.
- **The verdict.** `scripts/kind-egress-block.sh check` runs last. It prints every blocked
  attempt and fails the job on any attempt at a Google host (`*.googleapis.com`, `*.google.com`,
  `gcr.io`, `*.pkg.dev`, `metadata.google.internal`, 169.254.169.254, Google's DNS and the
  private access ranges, among others), on a node whose block failed or is gone, or if the
  watch died. The escape probe's own attempts are listed as EXPECTED, and so is a test's own
  attempt at a public-looking address that exists only on this machine, which the test lists
  for its own run (`to ADDR FROM UNTIL` in the expected file; never a Google address): the
  #2443 hybrid tests' on-premises site hosts, 11.0.73.10 and 11.0.74.10 (`expectSiteHost`,
  #2787). A connection made to a
  Google address with no lookup counts as one too: the ranges Google's front ends answer from
  (142.250.0.0/15, 2607:f8b0::/32 and the like) and DirectPath's (34.126.0.0/18,
  2001:4860:8040::/42), as does a TCP connection to port 53 that carries no query, such as HTTP
  to 8.8.8.8:53, which the sink logs as `dns-tcp` (#2390). A UDP datagram counts the same way:
  the nat table's DNAT rewrites its destination before the sink reads it (so
  `IP_RECVORIGDSTADDR`, which reads the delivered header, sees the sink's own address), and the
  sink asks the node's conntrack table (ctnetlink, by the flow's reply tuple) where it was going.
  QUIC to 142.250.0.1:443 is `udp 142.250.0.1:443 from IP`, a datagram to 8.8.8.8:53 that is no
  query `dns-udp 8.8.8.8:53 from IP`, and both are GOOGLE (#2726). A line still reads
  `udp ? from IP` when the table has no such flow.
- **Images.** A node pulls nothing from outside the machine. CI runs `cloudburrow prefetch`
  before `up`, which pulls every image the instance runs in a throwaway kind cluster outside
  the block, into the state directory's cache that `up` imports from; `tools/sampleimage
  -pull-in-throwaway` does the same for the sample images and the workload images the tests
  run in a pod (`test/sampleimage.Workloads`: `busybox:1.36`). A Kubernetes Engine cluster's
  nodes start mid-test, so the watch (`start`'s fourth argument, the sample image cache)
  imports the workload images into each node it blocks, with the import `up` runs
  (`images.Loader`). Nothing runs `ctr images import` by hand.
- **Images a test asks for.** Some images a node pulls only when a test creates an instance of
  another version: Cloud SQL's other database versions, the connection pooler and XtraBackup,
  Memorystore's other Redis and Valkey versions, Managed Kafka's brokers, and the Model Garden
  engines a deployment runs (Text Embeddings Inference, llama.cpp's server, the Python image of
  the PyTorch and TimesFM runtimes), and, for each Kubernetes version a Kubernetes Engine node can
  be made at or upgraded to, kubeadm's kube-proxy, CoreDNS and pause (the upgrade's health check),
  with the tests' agnhost (`gke`: `components.GKENodeImages` and `sampleimage.Agnhost`, imported
  into each Kubernetes Engine node that lacks them as it starts, and named by their tags, which
  kubeadm and the tests ask for) (`components.OnDemandNodeImages`, which
  `TestEveryPinnedNodeImageIsPrefetchedOrOnDemand` holds to every image constant of
  `internal/components` and `internal/modelgarden`). CI's `node-images` jobs pull each group once a run, outside the block
  (`tools/sampleimage -store-only -on-demand`), as the `node-images-<group>` artifact. The watch
  follows each node's containerd log. When a node asks for an image a cache holds, the watch
  imports it into that node, downloading the group's artifact the first time
  (`KINDBLOCK_FETCH_NODE_IMAGES=1`). An image no cache holds is named in `check`'s output as
  `UNPREFETCHED`; a failed download fails the check.
- **Model Garden's downloads.** A Model Garden deployment's pod installs its runtime from PyPI and
  PyTorch's index and fetches the model from Hugging Face. The watch's relay
  (`test/tools/kindblock/relay.go`) is an HTTPS CONNECT proxy for exactly those hosts (and
  GitHub's, for the PyTorch runtime's toolkit), which `up --model-garden-proxy` gives Model
  Garden's pods alone. `check` prints each `RELAYED` request and fails on each `REFUSED` one.
- **The cluster's own names.** A pod's AAAA lookup of an IPv4-only Service (Knative's
  `net-kourier-controller.knative-serving`) walks its search list to the bare name, which CoreDNS
  sends upstream. The sink answers the cluster's `<service>.<namespace>` names NXDOMAIN, unlogged,
  from a list the watch refreshes in each node. That list lags a new Service by up to a refresh,
  and Knative's lookup came within it once a run (#2726), so the sink also asks the cluster's
  DNS (the kubelet's `clusterDNS`) whether it knows a name it was asked as itself under
  `svc.cluster.local` or `cluster.local`: a Service's `<service>.<namespace>` (and `.svc`), a
  port's SRV name, a headless Service's endpoint. Such a name is the end of a search walk through
  the cluster's own domains, and is answered NXDOMAIN, unlogged; any other is logged.
- **The escape probe.** `TestKindNodesBlockGoogleAtTheNetworkLayer` (`kindblock_test.go`,
  run shard) runs a pod with the official Go Cloud Storage client and no endpoint override
  (`testdata/kindblock/probe`). Its lookups of `storage.googleapis.com`, `oauth2.googleapis.com`
  and `metadata.google.internal` get 198.18.0.1, the client fails, its own GET to
  169.254.169.254 gets no answer, the instance's metadata server through the cloudburrow-host
  Service answers, and the node logged each attempt. The GET is the probe's own because the
  credentials search reaches the address only through `compute/metadata`'s OnGCE, which races a
  lookup of `metadata.google.internal` against it and cancels the loser: when the sink's answer
  came first, the GET never dialed and the node had nothing to log (main run 47374693358).

`CLOUDBURROW_TEST_KIND_EGRESS` names the watch's directory; the probe skips without it. On a
developer's machine, with an instance named `dev`:

```sh
scripts/kind-egress-block.sh start "$PWD/.kindblock" cloudburrow-dev   # before `up`
export CLOUDBURROW_TEST_KIND_EGRESS="$PWD/.kindblock"
# ... cloudburrow prefetch, cloudburrow up, the tests ...
scripts/kind-egress-block.sh check "$PWD/.kindblock" cloudburrow-dev
scripts/kind-egress-block.sh stop  "$PWD/.kindblock" cloudburrow-dev   # the nodes as they were
```

## Safety

The harness refuses to run against anything but a local instance:

- **Cloud credentials in the environment are a hard failure**, not a skip.
  `GOOGLE_APPLICATION_CREDENTIALS`, `GOOGLE_CLOUD_PROJECT` and `GCLOUD_PROJECT` all abort the
  run. A compatibility suite that silently talked to real GCP would be expensive and wrong.
- **Non-loopback endpoints are refused**, and any `*.googleapis.com` or `*.google.com` host
  is rejected outright.
- Clients are built with `WithoutAuthentication`; application default credentials are never
  loaded.

## Isolation

Every test uses a **unique project ID** derived from the clock, so concurrent runs cannot
collide and no test depends on another's leftovers. Buckets, topics and subscriptions are
removed in `t.Cleanup`. The default ports are fixed, from 9000, so a second instance beside
the first needs its own `--port-base` (for example `--port-base 9200`), or port 0 for a
service to have the OS assign one; the script reads whatever each instance bound.

Every call is made under a bounded context, so a hanging operation fails its test instead of
stalling the suite.

## What a skip means

A test skips when its service endpoint is not exported — the service may legitimately not be
deployed. That is not the same as a blanket skip: each service asks for **its own** endpoint,
so an unimplemented operation can never pass by being skipped wholesale.

A test asks for each endpoint (`h.Endpoint`, or a helper that does) before it uses it, and
never reads a `CLOUDBURROW_TEST_*` endpoint with `os.Getenv` without skipping when it is
empty. A subtest asks through a harness of its own, `h := h.For(t)`: the parent's skip, called
from the subtest, fails it instead (#1625). test/repo's
`TestCompatTestsSkipWhereTheirEndpointsAreNotServed` finds each of these.

## Unverified error codes

Some errors are not documented by Google: for example, the code Cloud KMS returns when a
disabled key version is used. A test that asserts one marks it in the test function's doc
comment:

```go
// covers: google.cloud.kms.v1.KeyManagementService/Decrypt
// unverified: google.cloud.kms.v1.KeyManagementService/Decrypt FAILED_PRECONDITION: a DISABLED version
func TestDecryptRefusesADisabledVersion(t *testing.T) { ... }
```

The format is `// unverified: <Service>/<Method> <CODE>: <case>`, where `<CODE>` is a
canonical gRPC code name. In-process tests under `internal/service` may carry it too, for
cases that only a fake clock can reach. `go run ./tools/coverage` lists every annotation in an
**Unverified error codes** table on the service's coverage page and marks the method's row.
`-check` fails, naming the file and line, for an unknown method, a code that is not a gRPC code
name, or an annotation outside a test's doc comment.

**Pinning one.** A maintainer records an observation of Google's real behaviour: a Google
documentation URL, or an issue comment with the captured request and response. They link it
from the test and remove the annotation. No CI job ever calls Google to find out.

UNIMPLEMENTED for a method CloudBurrow does not serve is CloudBurrow's own policy, not a claim
about Google, so it is never marked unverified.

