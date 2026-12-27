# Changelog

All notable changes to CloudBurrow are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html); before 1.0.0, a minor
version may change behaviour.

The release workflow publishes a tag's section of this file as the release notes. A scheduled
release (every one to two days, [docs/ci.md](docs/ci.md#releasing)) commits nothing here: its
notes are the entries added under **Unreleased** since the previous tag (or this file's section for
its version, when one was written first), kept in its annotated tag and used only when this file
has no section for the tag. With no such entries it is not released: its run fails with
"CHANGELOG Unreleased is empty", a dry run included, so every landing adds an entry here for each
user-visible change it carries ([CONTRIBUTING.md](CONTRIBUTING.md#landings)). Before tagging
`vX.Y.Z` by hand, move the entries under **Unreleased** into a new `## [X.Y.Z] - YYYY-MM-DD`
section and add its link at the bottom.

The sections for scheduled releases are written here afterwards, so that **Unreleased** holds only
what no release has shipped yet. Each one is exactly the notes its tag published: `sh
scripts/release-notes.sh --unreleased <previous tag> <tag>` (0.8.0 to 0.16.0 were added on
2026-12-12, #2625). An entry rewritten after it shipped appears again in the next release's
section, as it did in that release's notes. Moving entries out of **Unreleased** does not change
the next scheduled release's notes, which are only the entries its tag's commit added. 1.0.0 is
released only on the maintainer's go, by scheduled-release.yml with `version: v1.0.0`; its
`## [1.0.0]` section is written and landed first, so its notes are that section.

0.16.0 was tagged but never released: its release kept failing, and the scheduled release skipped
it (#3062, [docs/ci.md](docs/ci.md#releasing)). Its section stays here as history; the next
release's notes carry its entries, under "From v0.16.0 (tagged, never released)".

## [Unreleased]

### Added

- Cloud Workstations (#3374): `--services workstations` serves `workstations.googleapis.com` v1 on
  `--port-workstations` (default 9083): clusters, configurations and workstations as long-running
  operations, start, stop, `GenerateAccessToken`, `ListUsable*`, IAM on configurations and
  workstations, with Google's defaults and validation (machine types, disks, timeouts). A running
  workstation is a pod in the instance's cluster of its configuration's image (default Google's
  predefined Code OSS) with its machine type's vCPUs (pinned cores: `nproc` in an `e2-standard-4`
  is 4) and memory; a start the host cannot supply fails as Google's zone stockout. Its `/home`
  disk outlives stop and start, and idle and running timeouts stop it. Its host serves Code OSS
  through a gateway on the same port (TLS from the instance's CA, access-token or cookie), with the
  TCP tunnel gcloud's `start-tcp-tunnel` uses. `cloudburrow env`, `gcloud-setup` and `terraform`
  (`workstations_custom_endpoint`) point at it. The console's pages are #3375.

### Changed

- **Breaking:** every service API call now needs a credential the instance issued (#3413), as on
  Google; there is no switch to turn it off. A call without one, or with a token the instance did
  not issue (including Firestore's emulator token `Bearer owner`), is Google's 401
  `UNAUTHENTICATED` over gRPC and JSON, on every port: the services `up` serves, the Cloud
  Storage, Pub/Sub, Bigtable, BigQuery, Spanner, Firestore and Datastore fronts, the Docker
  registry and package formats, IAM Credentials and the internal runners. **Tokenless `curl` and
  scripts now get 401**: use `cloudburrow env` (whose credentials file the client libraries read)
  or `gcloud auth print-access-token` after `cloudburrow gcloud-setup`, which now configures gcloud
  with the instance's credential instead of disabling credentials. An application using an SDK's
  emulator mode (`PUBSUB_EMULATOR_HOST` and the like, which send no credential) must attach the
  instance's token itself: [docs/credentials.md](docs/credentials.md) shows how per language. What
  Google serves without a credential still is: public (`allUsers`) objects, website buckets and
  repositories, signed URLs, unauthenticated Cloud Run and Functions invoke, Firebase client SDK
  calls under Security Rules, the CA certificates and CRLs Certificate Authority Service publishes,
  and health, readiness, token and certificate endpoints. The console, controllers and fronts
  present the instance's own credentials. Notebook code has its own identity's: a Colab Enterprise
  runtime and a BigQuery Studio notebook have their end user's credentials (none when the template
  disables them, or when anyone but the owner or that user started the runtime), an execution its
  service account's or execution user's, and a Dataform notebook action its service account's or
  the Dataform service agent's (which needs BigQuery roles with `--iam-enforcement on`, as on Google). The console's terminal
  acts as you, as Cloud Shell does: each shell gets its own short-lived credential for the
  console's user, refreshed while it is open and revoked when it ends, so `gcloud auth list` names
  `developer@cloudburrow.local` (before, gcloud in the terminal had credentials disabled). Nothing
  else in the terminal pod has it (docs/credentials.md). ADR-0004 is amended.
  **For existing setups:**
  - Terraform: `cloudburrow terraform` and `cloudburrow env --format terraform` no longer send the
    literal `owner`, which every API now answers with 401. The provider signs in with the
    instance's credentials file (`credentials`, exchanged at the instance's token endpoint and
    refreshed as each token nears expiry, so a long apply keeps working). The env output now
    exports `GOOGLE_CREDENTIALS` and unsets `GOOGLE_OAUTH_ACCESS_TOKEN`: run `eval "$(cloudburrow
    env --format terraform)"` again in an open shell. The wrapper ignores a leftover
    `GOOGLE_OAUTH_ACCESS_TOKEN=owner` and says so. A module's own provider blocks, aliased ones
    and `google-beta` included, are overridden: the wrapper's credential replaces a placeholder
    `access_token` or a `credentials` there, and the other argument is set to null. Before, an
    aliased provider block got neither the credential nor the instance's endpoints. The
    provider's Bigtable clients, which send no credential in emulator mode, reach the Bigtable
    port through a loopback front the wrapper runs for the apply, which adds the provider's
    credential. The env output also exports `GCE_METADATA_HOST`, so the provider's auth library
    no longer probes `169.254.169.254`. As before, Bigtable tables need `cloudburrow terraform`:
    the env output does not point the provider's Bigtable clients here.
  - The instance's own fronts present their pod's metadata token to the other services (Pub/Sub's
    BigQuery and Cloud Storage exports, BigQuery's loads, CMEK calls of Cloud KMS). The token is
    marked as a service's, and BigQuery serves it as the instance's account, as it served those
    tokenless calls before. Pub/Sub's own check of the writing account's roles
    (`--iam-enforcement=on`) is unchanged.
  - Cloud Run Cloud Storage FUSE volumes now read the bucket as the workload's service account,
    one mount per account, instead of anonymously. Nothing needs to be deployed again (#3443):
    shortly after `up` returns, the mounts an earlier release made are made again with the account
    of the workloads that use them, and those workloads' instances are restarted. Where workloads
    of several accounts share an old mount, it gets one of the accounts, which reads the same with
    IAM enforcement off. With `--iam-enforcement on` it gets none, as each account's access is its
    own, and reads only a public bucket: a warning in `up.log` names the workloads to deploy again.
    With enforcement on, the account needs access to the bucket.
  - Eventarc and Cloud Build triggers' push subscriptions now carry an OIDC token, without which
    their deliveries are refused. `state load` adds it to a trigger's subscription in an archive an
    earlier release saved (#3443); your own subscriptions are loaded as they were saved. As
    before, triggers are not kept across a `stop`, so there is none to update.
  - Workflows calling Firestore and the Firestore with MongoDB compatibility endpoint now
    present their service account's or the front's own credential.
  - Cluster image pulls now need the node pull key that `up` writes into each node's
    registry configuration, those of clusters an earlier release made included.

### Fixed

- A Compute Engine VM that was running before an upgrade is running again after it (#3430). The
  first `up` that encrypts an earlier release's Secrets (#3385) restarts the cluster's API server,
  and an instance looked up during that restart was taken for gone and left `TERMINATED` until
  started by hand. `up` now takes instances back, and starts Managed Service for Apache Kafka's
  brokers again, once the API server is done restarting, and a failed lookup is tried again.
- `up` no longer leaves a service unreachable after the cluster's API server restarts, as it does
  during an upgrade (#3455). Kubernetes could take up to 17 minutes to connect a Service to its
  running pod again; Cloud Run's gateway then kept restarting and `up` did not finish. `up` now checks
  that every Service lists its pods, and has Kubernetes look again at once at one that does not.
- Upgrading a GKE node pool to 1.36 after its control plane works on a machine without a copy of the
  earlier CoreDNS image (#3458). The new node could not download the image of its own DNS server, as
  it needed that server to do so, and the upgrade failed with "NodeLocal DNSCache pod is not Ready".
  A joining node is now given its cluster's system images by the control plane.
- A Cloud Run service's mounted bucket is not left empty after an upgrade (#3450). The same restart of
  the API server could end the replacement of an earlier release's mount half way, for good. `up` now
  goes on with it once the API server answers.
- The nightly Upgrade test covers state written by v1.0.4 (#3428): it upgrades from v1.0.4, v1.0.3
  and v1.0.2. From v1.0.1, which answered a Cloud Run service's `latestReadyRevision` with the
  revision's ID alone, it no longer mistakes the full name for a new revision.
- Cloud Run, builds, Artifact Registry, Secure Source Manager and Compute Engine after #3413's
  credential on every API (#3435). **git, docker, npm, pip and the go command now need one of the
  instance's**, as on Google: [how each gets it](docs/credentials.md#git-docker-and-the-package-tools-3435).
  The Run port speaks https beside http, so gcloud's git credential helper (which `gcloud-setup` and
  `env` have answer for the instance) and the go command, which send a credential to an https URL
  alone, work. The console's Setup instructions, `gcloud-setup` and the docs no longer say that none
  is asked for. A Cloud Run request's spans reach Cloud Trace again; an Application Load Balancer
  finds its Cloud Run service, function or backend bucket again; and the Ops Agent's metrics reach
  Cloud Monitoring from a VM with a service account again, over TLS. A VM an earlier release made
  needs no restart: `up` renews the agent's script in a running one, and a stopped one gets it when it
  starts (#3443).
- CloudBurrow's own calls of its own service ports present the right credential again after
  #3413 (#3436). Before this fix, Firebase Rules rulesets and tests, Firestore and Datastore
  exports, imports and database deletes, and Firestore with MongoDB compatibility `$text` could
  answer 401. Under IAM enforcement, Storage CMEK writes, Pub/Sub's Cloud Storage subscriptions,
  Analytics Hub subscriptions and BigQuery remote models were refused even with the grant.
  - A front's own call is judged as the instance's, as it was before #3413.
  - A call Google makes as a service agent presents that agent's token, so Cloud KMS judges the
    Cloud Storage service agent's grant on a CMEK key.
  - Internal clients get their credential one way (`internal/apiauth`), and an architecture test
    fails a new client of an instance port built without one.

- Plain `bq` no longer goes to `bigquery.googleapis.com` (#3441). Since #3413, gcloud holds the
  instance's credential, and bq used it without reading the BigQuery override, so `bq ls` called
  Google with the instance's token. `cloudburrow env` and `gcloud-setup` now export `BIGQUERYRC`,
  a flags file in the instance directory with `--api` and `--project_id` for this instance. Plain
  `bq ls`, `bq mk` and `bq query` work with no flags and reach nothing else. When BigQuery is not
  served, bq is refused on this machine. While it is set, `BIGQUERYRC` replaces `~/.bigqueryrc`.
  `gcloud-setup` also exports `GCE_METADATA_ROOT`, `GCE_METADATA_HOST` and `GCE_METADATA_IP`, as
  `env` does. Without them, bq's launcher looks up `metadata.google.internal`. Apply its output
  with `eval`: activating the configuration alone leaves bq calling Google.

- Storage clients, hooks and API keys after #3413's credential on every API:
  - Ready and stop hooks get the variables `cloudburrow env` exports, gcloud's credential and
    `BIGQUERYRC` among them, so gcloud and the client libraries work in a hook unchanged. A hook
    that uses curl gets a token as the [hooks docs](docs/configuration.md) show.
  - Every front checks an API key before the credential, as Google does. A key restricted to
    another API is now `API_KEY_SERVICE_BLOCKED` on Pub/Sub, BigQuery and Bigtable too, whether
    or not the call carries a credential. Before, those fronts answered `UNAUTHENTICATED` first.
  - Cloud Identity's `deviceUsers.lookup` refuses a service account's credentials again (403),
    the instance's own among them, as it "must be called with end-user credentials".
  - The docs, the console's snippets and the Node example set `useAuthWithCustomEndpoint: true`
    for `@google-cloud/storage`, without which a resumable upload to the instance sends no
    credential. The docs say which other languages' Cloud Storage clients drop it, and when: Go's
    ignores `option.WithCredentials` while `STORAGE_EMULATOR_HOST` is set. They also say how to give
    `gsutil` the instance's credential.

- With IAM enforcement off, BigQuery serves the project's Compute Engine default service account
  as the instance again (#3436). A Cloud Run service or pod using ordinary credentials, with no
  account of its own, no longer gets 403 without a BigQuery grant. A service account or user you
  name is still checked (#1767), and with enforcement on every account is checked.

- CloudBurrow's own calls in the AI, SQL and pipeline paths present a credential again, after every
  API began to need one (#3432, part of #3413):
  - A credential check whose instance does not answer yet is refused for that call only. The refusal
    was kept for 5 seconds, so just after `up` valid tokens were a 401, among them the instance's
    own (`up --seed`, RAG Engine imports and Speech batch recognition reading Cloud Storage).
  - Cloud SQL's `mysql.ml_embedding`, `mysql.ml_predict_row` and PostgreSQL's
    `google_ml_integration` call the Agent Platform as the instance's service account, which
    `instances.get` now returns as `serviceAccountEmailAddress`. AlloyDB AI, the AlloyDB Omni model
    relay and `bigquery_fdw` call as the project's AlloyDB service agent. With `--iam-enforcement on`
    these accounts need the roles Google's setup pages grant them. For `bigquery_fdw` the first `up`
    of this release restarts each AlloyDB server an earlier one started, once; no image is rebuilt.
  - Agent Platform Pipelines read a `template_uri` in Cloud Storage, and Google Cloud Pipeline
    Components call the APIs, as the job's service account; with `--iam-enforcement on` a job that
    names none runs as the Compute Engine default service account, as on Google.
  - Database Migration Service's generated SSH script points `gcloud` at the instance's credential
    file, so its `gcloud compute` commands are not refused.
  - The docs give the credential the Cloud SQL Auth Proxy, the Google Gen AI SDK, the AlloyDB Go connector's
    `WithHTTPClient`, `client_golang` and proxyless gRPC clients must present.
- Security: a create, update or run that has the instance read a Secret Manager secret for the
  caller now needs authentication (#3393), with the same check as Secret Manager's payloads (#3385).
  **These tokenless calls are now 401 `UNAUTHENTICATED`** (`CREDENTIALS_MISSING`), over gRPC and
  JSON, and so is a token the instance did not issue, when the request or the stored resource
  references a secret: Cloud Run services, jobs (and `jobs.run`) and worker pools with `secretKeyRef`
  env or secret volumes (v2 and v1); Cloud Functions with secret env or volumes (v2 and v1); Cloud
  Build builds, triggers (create, patch, run), retries and approvals with `availableSecrets` or
  `secretEnv`, and 2nd-gen connections; Dataform repositories with a git token, SSH key or `.npmrc`
  secret, and the calls that reach their remote; Datastream profiles with
  `secretManagerStoredPassword` and the streams using them; Managed Kafka Connect clusters with
  `secretPaths` and their connectors; workflows calling Secret Manager, and their executions; and
  Cloud SQL `executeSql` with `passwordSecretVersion`. The same calls naming no secret are unchanged,
  and resources from earlier state keep running. The official clients after `eval "$(cloudburrow
  env)"`, gcloud through `gcloud-setup`, `cloudburrow terraform` and the console keep working. See
  [credentials.md](docs/credentials.md#having-the-instance-read-a-secret-needs-a-credential-3393).
- Security: the console no longer answers credential material, or anything else, to a local
  process without the user's browser session (#3392). Its own refusal of cross-site requests let
  any non-browser caller (`curl`, a script) read a secret's payload (`POST /api/reveal/…`), create a
  service account key, read an API key's string or a Redis AUTH string, create an HMAC key, or set
  a Firestore user's password through the console, which called the services in process with the
  instance's own token. As Google's console is, the console is now served only to a browser signed
  in to the instance: **`cloudburrow console` opens it signed in** (and `up` prints a one-time
  sign-in link under its address); a browser that is not signed in gets a sign-in page naming the
  command, and every `/api/` call without the session is 401. The session is the one the OAuth
  consent screen uses (#3399), so one sign-in serves both. Test harnesses mint the link through
  the admin API's new `POST /admin/console/signin`. See
  [credentials.md](docs/credentials.md#the-console-needs-a-signed-in-browser-3392).
- Security: every other method whose answer is a credential now needs authentication too (#3386),
  with the same check as Secret Manager's payloads (#3385). **These tokenless calls are now 401
  `UNAUTHENTICATED`** (`CREDENTIALS_MISSING`), over gRPC and JSON, and so is a token the instance did
  not issue: IAM `serviceAccounts.keys.create` (`privateKeyData`) and a SCIM tenant's
  `tokens.create`; API Keys `keys.create`, `operations.get` of a create and `keys.getKeyString`;
  Cloud Storage `hmacKeys.create`; Cloud SQL Admin `sslCerts.insert`; Memorystore for Redis
  `instances.getAuthString`; Cloud Workstations `generateAccessToken`; Firestore `userCreds.create`
  and `userCreds.resetPassword`; and GKE `clusters.get`/`clusters.list` when the answer carries a
  client key or password (`issueClientCertificate`). There is no switch to turn it off. The official
  clients after `eval "$(cloudburrow env)"`, gcloud through `gcloud-setup`, `cloudburrow terraform`
  and the console keep working; a client built with no credentials must send the metadata server's
  token for these calls. See [credentials.md](docs/credentials.md#credential-material-needs-a-credential-3386).
- `cloudburrow storage-server --credentials DIR` (#3386): run alone, the builtin Storage server is its
  own credential issuer, writing an ADC fixture (`DIR/credentials.json`) whose `token_uri` is its own;
  `hmacKeys.create` accepts the tokens it issues. Without it, alone, `hmacKeys.create` is 401 for every
  caller.
- Security: naming the instance's own account (`cloudburrow-local@…`, `-`) as the account a Cloud
  Tasks task, Cloud Scheduler job, Workflows workflow, Eventarc trigger, Cloud Function, Cloud Run
  service or Pub/Sub push subscription mints tokens for is now `PERMISSION_DENIED`
  (`iam.serviceAccounts.actAs`) unless the caller presents the instance's own token, whatever
  `--iam-enforcement` (#3386). Before, any tokenless caller could have the owner's ID token minted and
  sent to an endpoint of its choosing. Other accounts are unchanged.
- Security: a user can no longer create a service account whose email is the instance's own
  (#3402). The account ID `cloudburrow-local`, the owner account's, is now kept in every project:
  `serviceAccounts.create` (and undelete) answers `ALREADY_EXISTS`, as Google does for a taken ID
  (UNVERIFIED, docs re-read 2026-12-23: Google documents no reserved IDs,
  https://docs.cloud.google.com/iam/docs/reference/rest/v1/projects.serviceAccounts/create). Owner rights are now decided by how a token was
  minted, never by the email it names: only the ADC fixture's assertion, gcloud-setup's refresh
  token, IAM Credentials called by the owner and the instance's own services mint owner tokens. The
  metadata server and Workbench instances mint nothing for an account with that ID, IAM Credentials
  never impersonates one, and its keys are refused. State from an earlier release that already
  holds such an account keeps it (listed, readable, deletable), but it gets no credentials; `up`
  names it in a warning and revokes the tokens the earlier release minted for its email. Delete it
  and give its workloads an account of their own.

- Security: Secret Manager no longer serves a secret's payload without authentication, and secrets
  are encrypted at rest in the cluster (#3385). `AccessSecretVersion` (gRPC, and `GET …:access`
  over JSON, global and regional) and Parameter Manager's `RenderParameterVersion` now require a
  bearer credential this instance issued: an access token it minted (its token endpoint, metadata
  server or IAM Credentials) or a self-signed JWT from a key it holds. **A tokenless request, such
  as `curl …/versions/latest:access`, is now 401 `UNAUTHENTICATED`** (`CREDENTIALS_MISSING`), and a
  token the instance did not mint, or `owner`, is 401 as well, as on Google. There is no switch to
  turn it off. The official clients after `eval "$(cloudburrow env)"`, the console, Cloud Run's
  `secretKeyRef` and secret volumes, pods using their metadata server's token, `cloudburrow
  terraform` and gcloud through `gcloud-setup` (whose configuration now sends gcloud's credential)
  keep working; a client built with no credentials (`WithoutAuthentication`, a bare insecure
  channel) must now send application default credentials' token to read a payload. This stops a caller that
  holds nothing, such as a web page or a stray request; **a process running as the same macOS user
  can still read the instance's key files, and so the payloads**, as it can read
  `~/.config/gcloud`. Kubernetes Secrets (where versions are kept) are
  now encrypted in etcd with `secretbox`, keyed by `etcd-encryption-key` (`0600`) in the state
  directory; an instance from an earlier release has its existing Secrets rewritten encrypted on
  its next `up`, which restarts the cluster's API server once.
- Security: the metadata server no longer mints the instance's token to any caller (#3388). It
  minted the owner's access token to anything that sent `Metadata-Flavor: Google`: any local
  process, another macOS user over loopback, any pod through `cloudburrow-host`, and with it a
  caller read every secret's payload. Now, as on Google, where the server answers only its own VM
  or its node's pods: **a token or identity token request from a program on this machine is 403**
  (the metadata values are still served); use application default credentials, which `cloudburrow
  env` already points at the fixture. **A pod is told and minted its own account** through a relay
  on its node at `169.254.169.254` / `metadata.google.internal` (no app change), which tags each
  connection with the pod's address and a node token keyed by the new per-instance `metadata-key`
  (`0600`) in the state directory: a Cloud Run revision's service account, otherwise the project's
  Compute Engine default service account, never the instance's. `cloudburrow env --format
  kubernetes` now sets `GCE_METADATA_HOST=metadata.google.internal`. Workload account hosts
  (`cloudburrow-sa-…`) are now keyed by the same key. A Cloud Run revision deployed by an earlier
  release keeps working with no redeploy and no new revision: `up` points its old account host at the
  node relay, where only its own pods are answered as its account. IAM Credentials for the instance's
  own account now needs that account's credential as its bearer (401 without, 403 with another's).
  A process running as the same macOS user can still read the state directory.
- Security: a Vertex AI Workbench instance's metadata server now answers its own notebook alone
  (#3398). It listened on the host's loopback and minted the instance's service account's token to
  any caller that found its port: any local process, another macOS user, a container through
  `host.docker.internal`, or a container on Docker's default bridge through the instance's relay.
  Now, as #3388 did for the instance's own metadata server, the relay begins each connection with a
  PROXY protocol v2 header carrying the notebook's address and a token made at the instance's start
  and given to the relay container alone; every other connection is closed unanswered. The notebook
  is still told and minted its instance's service account (or the Compute Engine default one), as
  on a Workbench VM, and never the CloudBurrow instance's own account's token (`403`, even for an
  instance whose service account has that email). No change in the notebook; a running instance
  picks this up when it is next started.
- Security: Google Auth Platform's OAuth authorization endpoint no longer grants consent to any
  local process (#3399). Any process that reached the metadata server could fetch the consent
  screen, post its Allow and exchange the code for a token, with no user involved. As on Google,
  the consent screen is now shown only to a browser signed in as the instance's user, and only
  that browser's own Allow issues a code: `cloudburrow signin` opens a one-time sign-in link
  (minted through the admin API with the instance's admin token) that sets an HttpOnly session
  cookie for 12 hours. A browser not signed in gets a sign-in page that continues by itself once
  you run the command; an Allow without the session that was shown the screen, without `Origin`
  naming the page, or with cross-site fetch metadata is 403 `access_denied`. The admin API's
  `POST /admin/oauth/signin` mints the link for test harnesses. docs/credentials.md and ADR-0004
  describe it.
- Security: CloudBurrow never runs your Docker credential helpers or uses your host registry
  credentials (#3377). A host `docker pull` of a `*-docker.pkg.dev` image, on a machine where
  `gcloud auth configure-docker` had run, executed `docker-credential-gcloud`, which runs gcloud and
  reads your gcloud configuration and credentials (`ecr-login`, `acr` and `desktop` helpers were
  reached the same way). Every host `docker` and `kind` command now runs through one helper
  (internal/hostdocker) with `DOCKER_CONFIG` at the instance's `docker-config` directory, whose
  `config.json` has no credentials, no `credsStore` and no `credHelpers` (an empty placeholder
  `auths` entry stops the CLI's fallback to the platform's default store) and keeps your Docker
  context, so Docker Desktop, colima and remote contexts still work; `DOCKER_AUTH_CONFIG` is
  dropped. Registry pulls are anonymous. A test/repo test fails on any new direct `docker` or
  `kind` exec. docs/credentials.md says CloudBurrow never uses host Docker credentials.

- CI: the egress block's watch recognises a deleted node under Docker 29 again, whose `docker inspect`
  writes `error: no such object` in lower case. A test that deleted a Kubernetes Engine node while the
  watch was importing images into it failed its job (main run 51601402844, gke 26/39).
- CI: the AlloyDB compat and browser tests' connector redirect keeps the instance's own address
  and moves only the port (#3379). With the connectors' listener moved, the official Go
  connector's dial of the instance's public IP at 5433 went to the listener's whole address; on
  Linux each instance has a loopback address of its own (127.0.0.2 onwards) whose server
  certificate names it, so the dial reached 127.0.0.1 and failed TLS verification ("certificate
  is valid for 127.0.0.1, not 127.0.0.2"). The dial now goes to the instance's address on the
  listener's port, with certificate verification on and the connector's built-in telemetry
  still off; the connectors image test forwards to the same address.

- `up --offline` after an upgrade says why it refuses (#3369). When an image the new release pins
  at another tag is missing, and the offline cache holds the same image repository at the tag the
  previous release pinned, the refusal (and `cloudburrow doctor`'s `offline cache` line) names the
  cached tag, says another CloudBurrow version prefetched it, and says to run `cloudburrow prefetch`
  again with this release, with the same flags. Before, it said only that the image was not cached.
  An image cached for another architecture keeps its own message. docs/install.md's "Upgrading" and
  "Offline and air-gapped use" say an offline instance must prefetch again after an upgrade.

- A release is made only once the Upgrade test passed for its own commit (#3373). v1.0.1, v1.0.2
  and v1.0.3 shipped while every nightly Upgrade test run failed, because a release only needed
  `ci.yml` green, so the upgrade promise in their notes was never checked. The scheduled release
  now runs the Upgrade test (`upgrade.yml`, called for the commit) from the newest published
  release and every release in `CIReleases`, every part, before it pushes the tag, and tags and
  releases nothing unless every job passed; **force** does not skip it, and a dry run runs it
  too, so a dry run shows whether the release would pass. A tag pushed by hand is released only
  when a full Upgrade test run passed on its commit (`scripts/require-upgrade-green.sh`).
- A release refused because its upgrade promise is not current no longer leaves a stale tag
  behind (#3378). The check that the two published releases before the tag are in
  `test/upgrade`'s `CIReleases` (`scripts/upgrade-policy.sh`) ran in `release.yml`, after the
  scheduled release had pushed the tag; it now runs before the tag is pushed, in a dry run too.
- The release notes' "Upgrading" section promises an upgrade from the two releases before the
  release, as their summary line says, and the Upgrade test workflow upgrades from the 1.0
  releases (#3368). `test/upgrade`'s `CIReleases` had never moved past `v0.16.0 v0.15.0 v0.14.0`,
  so v1.0.0 to v1.0.3's notes promised an upgrade from those and said "Before 1.0 the promise
  covers only these releases", seed failures from a 1.0 release were only logged, and every
  scheduled Upgrade test run since v1.0.0 failed on `v0.16.0`, which was tagged but never
  published. `CIReleases` is now `v1.0.3 v1.0.2 v1.0.1` and `OlderRelease` `v1.0.3`, the test
  expects a 1.0 release's state directory to be in format 1 already (no migration added), and
  `scripts/upgrade-policy.sh` names the two published releases before the tag, reading them from
  `gh release list` in `release.yml`, and refuses, failing the release before anything is built,
  while either is missing from `CIReleases`.
- CI: the Upgrade test's AlloyDB check runs in a part of its own, `alloydb`, on PostgreSQL 18
  server images the workflow builds with `ci.yml`'s AlloyDB image actions and the part loads
  (#3368). In the `core` part, AlloyDB's first server built those images itself, about 7.5
  minutes on a runner, so `CreateInstance` never finished and every `core` job ran out of its 12
  minutes from 2026-12-13 on, whichever release it upgraded from. Every service is still seeded and
  read back, each in one part; no job's timeout changed. The part's connector dial keeps the
  instance's own loopback address (127.0.0.2 on Linux), whose certificate names it, and the CLI's
  embedded storage server and logging agent are built in jobs of their own, as in `ci.yml`, and its
  dependencies' build cache in three `build-warm` jobs, as `ci.yml`'s `build-warm-macos` does,
  since the build job's cold `make build` ran 8m40s to past its 12 minutes. The loaded AlloyDB
  images carry another instance's reference, so the older release's `stop` keeps them for the
  newer one.
- A Document AI processor's Batch process dialog answers as soon as its batch is done (#3365). The
  console waited on BatchProcessDocuments' operation with the client library's Wait, which pauses a
  random time up to 1, 2, 4, 8, 16 s between polls, so a finished batch was seen up to that much late:
  measured on a laptop, 3.3 s and 15.6 s after a 6.5 s batch wrote its last shard, and in main run
  51009628246 (crossservice 27/38, TestDocumentAIProcessorVersionsAndEvaluationsThroughThePage) the
  dialog stayed open past the page's 30 s. Every Document AI page's wait (Batch process, Enable,
  Disable, Delete, Default version, Deploy, Undeploy and Delete of versions, a custom processor's
  dataset, import, training and evaluation) now polls its operation every 500 ms, as Speech-to-Text's
  batch transcription and Cloud Run's create already did.
- CI: a compat part whose setup could not download an artifact is now retried on a new runner, as a part
  whose setup ran long is, and a range of an artifact that crawls is requested again on a new connection
  every 20 s, up to five times, rather than once (#3364). Main run 51009628246's run 4/31 had both copies
  of one 32 MB range of `compat-tools-image` crawl at about 250 KB/s until setup's 10 minutes ran out
  (416 of its 450 MB had come in 31 s); its next download then had no time left, the step failed, the
  part was not retried, and its 92 tests ran nowhere. `fetch-artifact.sh` now notes each artifact it could
  not list or download in `FETCH_ARTIFACT_FAILED`, the setup steps that download one refuse the part's
  tests through `scripts/compat-refusal.sh download-failed`, the part's later setup steps skip, and
  `compat-retry` runs it again, its logs standing for the part in the shard check.
- A Cloud Run service with an NFS or Cloud Storage volume no longer fails to deploy because its volume's
  claim was not bound yet (#3356). The claim, pre-bound to its PersistentVolume, was applied in the same
  request as the Knative Service; on a loaded node the revision's first pod reached the scheduler before
  the cluster bound the pair, Knative copied "0/1 nodes are available: pod has unbound immediate
  PersistentVolumeClaims" into the revision, and the deployment failed on it (run 22/31, main run
  50936363148, TestConsoleRunNFSVolume). Create and update now apply the claims first and wait, up to a
  minute, until each is Bound before applying the Knative Service, for the console, the v2 API and
  gcloud's v1 path alike. A revision still refused for an unbound claim is waited for, as a registry
  timeout is, and fails with the scheduler's message only at the readiness bound.
- Memorystore for Redis: a Standard tier instance whose replica's first connection to the primary
  hangs is now created in about 20 seconds, not 30 (#3355). The replica is connected again once
  ROLE has said "connecting" for 3 seconds (inside the cluster a connection is answered in
  milliseconds), where #3240 waited 15 seconds for any replica that had not started syncing; that
  bound stays for a handshake that hangs. A create that took 30 seconds was seen by the Go client
  only after a minute, its operation polling backing off to pauses of up to a minute (main run
  50936363148). A relink whose REPLICAOF fails no longer leaves the replica a primary until the
  create's 3-minute bound: the wait asks it to replicate the primary again, and logs each failure.
- Agent Platform hyperparameter tuning trials that run the same Artifact Registry image no longer
  fail with "AlreadyExists: image ... already exists" (#3354). Each trial loaded the image into
  Docker on its own, and with Docker's containerd image store the second concurrent load failed.
  Image loads (Agent Platform jobs and pipelines, Dataproc Serverless container images, Dataflow
  Flex Templates) now go through one loader that runs one load of an image at a time, skips the
  load when the image is already there, and counts a load that another process raced as loaded.
- Compute capacity draws the instance's move with the cards, so a VM's buttons no longer jump down
  under the pointer (#3351). The page drew every VM card first, then read the instance's move and
  drew its steps above them: after a move back, thirty-odd finished steps pushed each card's Delete
  down, and the BYOC walk-through's click on the second VM's Delete, aimed just before, landed on
  nothing, so its dialog never opened (remotehosts 4/6, main run 50920441413). The page now reads the
  move before it draws, for the instance's section and the VM card it moved onto. The walk-through
  clicks a button only where it stays, and reports the card's error if Delete opens no dialog.
- A Cloud Run v2 service's `latestReadyRevision` and `latestCreatedRevision` are the full revision
  name, `projects/{project}/locations/{location}/services/{service}/revisions/{revision}`, as Google
  returns them, not the bare revision ID (#3350). The CreateService and UpdateService operations'
  result, `GetService` and `ListServices` all carry the full name, so passing it to `GetRevision`
  works (`TestRunServiceFromLocalImage3297` failed with "is not a Cloud Run revision name"). Traffic
  and traffic statuses still name a revision by its ID, and the v1 API's `latestReadyRevisionName`
  stays the ID, both as on Google. Jobs' `latestCreatedExecution.name` was already the full name.

- The Colab Enterprise browser test no longer reads a runtime's state before the console's Stop has
  reached it (#3332). Stop asks for no confirmation, as on Google's runtimes page, so the test's wait
  for a dialog to close passed at once and the console API read the runtime still `Running` while the
  stop was on its way (main run 50855942941). The test now waits for the Runtimes list to redraw the
  row as `Stopped` (or for the error the page reports) before it checks the API, which must still say
  `Stopped`.

- The prediction tests' custom container (`test/compat/testdata/predictor`, moved from
  `testdata/predictor`) is a prebuilt compat test image: CI's `test-images` job builds it once a
  run and the parts that run a prediction test load it, as the other test images. Each test built
  it itself under `Harness.Context`'s minute, build and `kind load` together, and main run
  50855942941's scale 6/9 killed the build at 60 s on a slow runner in
  `TestConsoleOnlinePredictionThroughTheConsoleAPI`. A developer's run still builds it, under the
  test images' 6-minute budget, and a failed build fails the test with its log (#3333).
- A Cloud SQL server never starts without its Agent Platform integration image (`google_ml_integration`
  on PostgreSQL 12+, `mysql.ml_embedding` and `mysql.ml_predict_row` on MySQL 8.0.36+): a build of
  the image that fails fails the server's start, and the operation, with `UNAVAILABLE` and the
  build's output (the next start builds again), where it was only logged and the server started
  without the extension, whose `CREATE EXTENSION` then answered "not available"; under the new
  `CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES` an image not loaded is `FAILED_PRECONDITION` naming the
  variable. CI's Cloud SQL parts set it when they load the `cloudsql-ml-images` job's images, and a
  version's artifact missing now fails the load step instead of a warning and a build at test time;
  `compat_part_cloudsql_majors` no longer misses the versions a test names after a raw string's
  column-0 `}` (#3342).
- An AlloyDB server never starts without `google_ml_integration`, which Google ships on every
  instance: a build of its image that fails fails the server's start, and the operation, with
  `UNAVAILABLE` and the build's output (the next start builds again), where it was only logged and the
  server started without the extension, whose `CREATE EXTENSION` then answered "not available"; under
  `CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES` an image not loaded is `FAILED_PRECONDITION` naming the
  variable. The `alloydb-images` CI job now builds each version's two `google_ml_integration` images
  (over the plv8 and rdkit image and over the pgAudit image), so CI's AlloyDB parts load them instead
  of fetching Alpine's packages and compiling the extension at test time (#3335).
- An AlloyDB operation whose server does not start says why: a pgAudit image that is not loaded
  under `CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES` is `FAILED_PRECONDITION` naming the variable, a pgAudit
  image build that fails is `UNAVAILABLE` with the build's output (the next start builds again), and
  any other failure is `INTERNAL` with its cause, never a bare "internal error". The `alloydb-images`
  CI job now builds each version's pgAudit image too, so CI's AlloyDB parts load it instead of
  fetching Alpine's packages and pgAudit's source at test time, which failed main run
  50855942941's `TestAlloyDBPgAudit2278` and `TestAlloyDBPgAudit18Default2291` (#3331).
- Cloud Run's SIGKILL of a drained revision pod is timed on the monotonic clock, so it never comes
  before its 10 s grace after the SIGTERM. When queue-proxy's exit tied with the stop's start (common
  on macOS, whose wall clock ticks in microseconds), the drain's end took the stop's wall-clock-only
  time, and the kill was timed on the wall clock, which drifts from elapsed time: a macOS run killed
  28 µs early. The exit's own stamp now wins a tie, and the kill is armed once, in elapsed time
  (#3346).

- A Vertex AI Workbench instance's Reset and Start answer once their operation has started, as
  Google's `ResetInstance` and `StartInstance` and its Instances page do: Reset's confirm dialog
  closes on Reset, the instance shows Provisioning, and the kernel's start goes on in
  Notifications. The console waited inside the request for the new kernel container to connect,
  so the dialog stayed open with its button busy for as long as that took (main run 50903517782,
  crossservice 9/38: `TestWorkbenchInstancesThroughThePages` timed out waiting for the dialog to
  close, and the "Reset applied" toast appeared only afterwards). An action performed from a
  row's menu that answers pending is now recorded running in Notifications and says it started,
  as the same action from a form did; and a browser test's confirm that the dialog refuses now
  fails with the dialog's error rather than a timeout (#3347).
- A Compute Engine VM on a Managed Service for Apache Kafka cluster's subnet resolves the cluster's
  bootstrap and broker names to the subnet's Private Service Connect addresses again, as on Google.
  The instance's first cluster wrote the Kafka and Cloud SQL rewrite rules into CoreDNS's Corefile
  with its own `kubectl get` and `patch`. Cloud DNS gives the same Corefile that cluster's endpoint
  names' server blocks at about the same moment. When its write came between the other's read and
  write, the blocks were lost, and Cloud DNS took them as written and did not write them again. The
  main block's rewrite then answered the VM with the `cloudburrow-host` Service's cluster IP
  (main run 50801867341, managedkafka 8/12: "resolves to 10.96.52.121 on the VM"). The rules are
  now written through the same serialized CoreDNS change as every other writer (#2998), so each
  edit reads the one before it and both are kept (#3320).
- `TestCustomMetricsBalancingMode` now waits until both backends are healthy and the balancer holds
  the busy backend's ORCA report before it counts requests. It had stopped waiting as soon as either
  backend answered. Each endpoint becomes healthy on its own first probe, so on a slow runner the
  busy backend could be the only healthy one. A load balancer sends traffic to its only healthy
  backend even when that backend is over its `maxUtilization`, which is a best-effort target and
  not a cap, so the busy backend got 2 of the 50 counted requests (main run 50817405202). The
  balancer itself was correct: it applies a report before the response reaches the client, and once
  both backends can serve, the backend over its maxUtilization gets no traffic (#3322).
- Cloud Run reports a container's image exactly as the client sent it. A service deployed with a
  bare local name (`myapp:v1`) read back as `dev.local/myapp:v1`, the reference the cluster runs it
  as, while one built through Cloud Build read back as sent, so `terraform plan` on
  `google_cloud_run_v2_service` showed an image diff. An untagged Artifact Registry image read back
  with `:latest`, and a revision's image (v2 and v1) showed the cluster's reference even for a built
  image. Every rewrite the cluster runs (dev.local, `:latest`, this instance's registry by digest,
  a build's local image) is now recorded on the revision template, and services, revisions, the v1
  API and the console's service page and edit form read the image back as deployed, so an update
  that sends the same image changes nothing. A v1 revision reports the digest Knative resolved in
  its output-only `imageDigest` and `containerStatuses`, in the repository the client named (#3327).
- `cloudburrow terraform -- fmt -check` no longer exits 3 on a module that is already formatted.
  The wrapper wrote its `cloudburrow_providers*.tf` files for every subcommand, `fmt` and
  `version` included, and their attributes were not aligned as `terraform fmt` aligns them, so
  `fmt -check` reported the wrapper's own file. Subcommands that load no provider (`fmt`,
  `version`, `get`, `login`, `logout`, `metadata`, and no subcommand) now run with no file written,
  and every generated file (plain, override, google-beta, under every sign-in) is in canonical
  form, checked in Go and, where terraform is installed, by `terraform fmt -` itself (#3326).
- Spanner Studio's Explorer no longer closes a node the user opened while the saved queries were
  still loading: drawing the Queries section re-applied every node's default open state, so a named
  schema opened right after the tree appeared closed again and its objects left the tab order
  (main run 50741630034's keyboard subtest). A node's open state now changes only when the search
  term changes, and a browser subtest holds the saved queries back to open sch1 in between (#3305).
- `TestGKEMetricPackagesAndManagedPrometheus` reads a node's allocatable memory as a Kubernetes
  quantity in any unit. It had read only `Ki`, but the kubelet writes the canonical form, which is
  `Mi` when the host's `MemTotal` is a whole number of MiB. On such a CI runner the correct
  2972 MiB of an e2-medium node was reported as `2972Mi`, and the test failed on it with
  "allocatable memory = 2972Mi, want 2972 MiB". The assertion is unchanged, and the message now
  gives the parsed bytes (#3309).
- The Agent Studio browser test for Thinking and Context caching waits for the usage line before it
  reads it. The response's text streams in chunk by chunk, but its `usageMetadata` arrives with the
  stream's last chunk and the console writes the usage line only when the stream ends, so a slow
  runner read the line between the last text chunk and the final one and saw it empty (`usage with
  the cache ""`, #3312, main run 50769867176). The console's behaviour is unchanged; the test's
  assertions are the same.
- CI: the sqlreplicas compat shard is planned by its tests' measured times again, so a slow runner no
  longer pushes a part past its time. Main run 50769867176's sqlreplicas 22/27 timed out in
  `TestCloudSQLReadPoolPrivateServiceConnect` (and never ran `TestCloudSQLServerReadPool`) on a runner
  slow at every step: its tests started 417 s into the job, against 195 s at the median and 263 s at
  most in the shard's other 269 parts over ten main runs. 22 of the shard's rows in
  `scripts/compat-durations.tsv` were under their tests' longest passing times in those runs
  (`TestCloudSQLHighAvailabilityBeforePostgres13` 173 against 199 s, `TestCloudSQLReadPoolConnectorPSCPostgres`
  152 against 192), and `TestCloudSQLMySQLHighAvailabilityML3276` (about 2 minutes) had no row, so its part
  planned it at nothing. The rows are raised and added, and sqlreplicas goes from 27 parts to 28, each
  planned within its 365 s. The compat suite's tools container start now logs each stage's time, so a
  slow one says which stage (#3313).
- The Cloud SQL ephemeral nightly's image prefetches store only the on-demand image groups CI uses
  (`CI_PREFETCH_ON_DEMAND`), as `ci.yml`'s do, and its Dataflow parts take the Cloud SQL versions'
  images and Compute Engine's VM images from the run's `node-images` and `vm-images` jobs. The
  Dataflow shard's prefetch had stored every default group, 70 images and 8.2 GB, and ran past its
  6-minute limit, which stopped it mid-pull ("signal: killed" on the emulators' Cloud SDK image);
  each of the 50 Dataflow parts then prefetched it all itself and ran out of time (#3290, nightly
  run 50627798866).
- The Cloud SQL password compatibility test starts its one-minute limit for sign-ins once the
  instance is up, not when it asks for the instance. A MySQL 8.0 or 8.4 instance's first server
  builds that version's ML image, which takes about a minute on a cold runner, so the wrong-password
  checks failed with "context deadline exceeded" before they reached the server. The Cloud SQL
  ephemeral nightly now builds the Cloud SQL ML images once a run and loads them, as `ci.yml` does
  (#3291, nightly run 50627798866).
- The nightly offline egress test (`TestNoGoogleEgress`) no longer times out: its prefetch stores no
  on-demand images (`--on-demand=none`), which had taken it from 6.5 to over 11 of its 12 minutes,
  and each of its steps now ends before the test's timeout, so its stop and cluster deletion finish
  and the log names the step that overran (#3063, Offline run 50613369299).
- The nightly SQL workflow pulls the Kubernetes Engine nodes' on-demand images (the `gke` group),
  which its Dataproc on GKE parts' nodes import; without them the parts' egress-block check failed
  with "has no artifact node-images-gke" (#3063, nightly run 50627798866).
- The Cloud SQL ephemeral nightly's Spark parts fit their 13 minutes again. A part's setup, from its
  job's start to its first test, took 284 to 459 s (median 367) over four nights, which left less
  than its 470 s of planned tests, and 10 to 16 parts a night stopped mid-test (nightly run
  50627798866: spark 15/31's `TestDataprocSecondaryWorkerNames` while its cluster was still being
  created, and nine others the same way). The pinned Spark images are now pulled in the background
  from the job's start, `kindblock` comes prebuilt from the test-binaries job rather than compiled in
  each part, the Spark tests' planned times are raised to their longest in those runs, and the shard
  goes from 31 parts to 40, each planning at most 380 s of tests, which the repository tests now
  check for the nightly shards as for `ci.yml`'s (#3295).
- A Cloud Run service, job execution, worker pool or instance created or updated through the API
  with a locally built image that names no registry (`myapp:v1`) now runs it. CloudBurrow rewrote
  the reference to `dev.local/myapp:v1` with `imagePullPolicy: Never` but never loaded the image
  into the cluster, so the pod waited in `ErrImageNeverPull` and the operation never completed. The
  image is now tagged and loaded with `kind load` before the workload is applied, after checking
  that it has an explicit tag, exists locally (or is already on the nodes) and matches the node
  architecture; a missing image fails the operation with "Image '...' not found", and a
  wrong-architecture image with the `--platform` flag to rebuild with, and `up.log` records each
  load. `cloudburrow env` now exports gcloud's `run` override, and the other overrides
  `gcloud-setup` writes, at this instance: it exported the local refusal for them, which gcloud
  reads over its configuration, so `gcloud run` was refused as "not served" with `run` enabled
  (#3297).
- The Valkey drained-node TLS compatibility test checks the size of each file it copies into its
  client pod and copies it again when it differs: `kubectl exec -i` could leave the CA file empty
  and the test failed before its first check (#3288, main run 50705439865).
- The Colab Enterprise runtimes browser test waits for the Create runtime dialog to open before it
  reads the dialog title; it could read the title before the dialog was marked open (#3286, main run
  50693673914).
- `cloudburrow up` restarts a stopped instance even when another program took its cluster's API
  server port while the instance was stopped. kind fixed that host port when it made the cluster,
  so `docker start` failed with "address already in use" (main run 50653369764, emulators 1/14).
  An instance with no port range now leaves the port to Docker, which picks a free one each time
  the node starts, and the kubeconfig is written again with it; with a range the port stays the
  range's (#2376). A cluster whose fixed port is taken now fails with an error that names the
  port and how to recover (#3270).
- Cloud SQL for MySQL: a high-availability instance's standby no longer fails its first start.
  Its command ran PostgreSQL's password set-up script, which MySQL's entrypoint sourced as an
  initialisation script and which called `psql`, absent from MySQL's image, so every new standby's
  initialisation stopped after its temporary server had started and the container restarted on a
  half-initialised data directory. CloudBurrow's account creation on a server is also run again
  when the server's container is replaced under it, once the new one is ready, and a kill with no
  restart names the server's restarts and how its last run ended. A physical backup's restore into
  a REGIONAL MySQL instance failed on one main run with "create CloudBurrow's account on
  sqlha-...: command terminated with exit code 137" (#3271).
- Console: a dialog keeps focus when a choice hides the field focus is on. Add trigger with Cloud
  Audit Logs hides Cloud Pub/Sub's Event type and topic when Secret Manager is chosen; chosen while
  focus was on one of them, focus fell to the page behind the dialog until the next key, and the
  keyboard audit's Tab walk found it there at key 3 (#3272, after #2934's key 4). The dialog now
  moves focus lost that way at once to the control in its place, and records where focus is on
  each Tab and change, since Chrome sends no focus events to a page without the window's focus.
- `cloudburrow up` also restarts an instance whose cluster's API server port was fixed when the
  cluster was made (an instance with a port range, or a cluster made before #3270) after another
  program took that port. The kind node is made again with the same state: its filesystem is
  committed, and the new node keeps the old one's `/var` volume, mounts, labels, privileges,
  devices and network addresses. Its API server gets a new port from the instance's range, or,
  with no range, a port Docker picks at each start. The kubeconfig is written again with the new
  port. A taken port that a port mapping's setting fixes still fails with the error that says how
  to recover (#3273).
- Cloud SQL for MySQL: a high-availability instance's standby runs its image's own entrypoint, so
  the Agent Platform integration's functions (`mysql.ml_embedding`, `mysql.ml_predict_row`) and the
  vector functions (`string_to_vector`, `l2_squared_distance` ...) work on whichever server is the
  primary, as on Google. The standby's command started `docker-entrypoint.sh` itself, skipping the
  MySQL 8.0.36+ image's entrypoint that makes those functions at every start; they are made out of
  the binary log and the standby's fill skips the `mysql` schema, so after a failover the new
  primary had none of them (#3276).
- Cloud SQL for MySQL: on an ephemeral instance, a physically synced replica (a Percona XtraBackup
  migration through `startExternalSync` or Database Migration Service) runs its image's own
  entrypoint, so the Agent Platform integration's functions (`mysql.ml_embedding`,
  `mysql.ml_predict_row`), the vector functions and the vector plugin are on the replica and on the
  instance its promotion makes, as on Google. Its start ran `docker-entrypoint.sh` itself, so a
  replica restored from a source without those functions (any MySQL server not Cloud SQL's) had
  none: "FUNCTION mysql.ml_embedding does not exist" (#3278).
- AlloyDB AI: `ai.if` asks its model for greedy decoding (`generationConfig` temperature 0), as
  BigQuery's `AI.IF` already does, so the same statement gets the same answer. It sent no
  generationConfig, so the local Agent Platform model sampled at temperature 1.0 with a new random
  seed on every call, and `ai.if('The Moon is larger than the Earth.')` answered true on one main
  run (#3265).
- Releases: a release whose `CHANGELOG.md` section is longer than a GitHub release body allows is
  published with as many entries as fit and a link to `CHANGELOG.md` for the rest, instead of
  failing after its binaries were built and signed. v1.0.0's 300-entry section stopped its first
  release run at "body is too long" (#3259).
- Vulnerability scanning: the OSV database pins move to 2026-12-20. v1.0.0 shipped with the
  2026-12-12 pins, whose Debian snapshot OSV no longer served, so its release has no `osv-*`
  mirror and `cloudburrow prefetch --vulnerability-scanning` cannot fetch its pinned databases once
  the rest expire too (#3262).
- Releases: the scheduled release no longer tags, or releases an unreleased tag again, at a commit
  whose mirrored OSV database pins are no longer served by OSV or by any earlier release; it stops
  before tagging and names each missing ecosystem and generation. v1.0.0 was tagged with a Debian
  pin OSV had already dropped, and its vulnerability-scanner mirror failed after the release was
  built (#3262).

## [1.0.0] - 2026-12-20

CloudBurrow 1.0.0: the first stable release. From 1.0.0 on, versions follow Semantic Versioning
strictly: a minor version adds behaviour and never changes it, and only a major version may. The
README's support matrix is generated from the API surface audit (`go run ./tools/surface`).

### Datastream
- Datastream (`datastream.googleapis.com` v1) is served with `--services datastream` on `--port-datastream`
  (default 9082), over gRPC and JSON, with IAM permission checks (#3040). It covers connection profiles (MySQL,
  PostgreSQL, Cloud Storage, BigQuery) with discover, private connectivity configurations and routes,
  fetchStaticIps, streams (validate, run, pause, resume), stream objects and their backfill jobs, and
  operations. Streams really replicate: they backfill and then stream changes from Cloud SQL for MySQL (binary
  log) and PostgreSQL (`pgoutput` logical replication) into Cloud Storage, as Datastream's JSON or Avro files in
  its folder layout, or into BigQuery, in merge or append-only mode. A private connection reaches Cloud SQL and
  AlloyDB private IPs on its network. Running streams resume after a restart. Verified with the official Go
  client. Oracle, SQL Server and the other sources answer 501 (#3058), and Google's Datastream Dataflow
  templates follow in #3057.

### AlloyDB
- System insights' CPU utilization has a reading at the first sample after an instance's server starts serving, a
  minute at most, as the page says. Before, the first sample only set a baseline, so a new instance showed "No
  readings yet" for up to two minutes (main run 49711450474, sql 12/35, TestAlloyDBInsightsThroughThePage2251). A
  server's pod started since the last sample now has its CPU time over the time since the pod started. A restarted
  pod (after a flag change, say) is read the same way. Before, its utilization was the difference between the old
  pod's counter and the new one's, which was wrong.

### Dataform
- Pull from (and Push to) a remote branch over SSH no longer fails now and then with "No ED25519 host key is known
  ... Host key verification failed" (main run 49749187297, crossservice 35/38,
  TestDataformRemoteBranchesThroughThePage2299, #3007). Every call that reaches the remote wrote the repository's
  SSH key and known_hosts again, truncating them first, while git's ssh in another call (the page's ahead/behind
  read, say) read them, and found them empty. They are now rewritten only when they change, through a temporary
  file renamed over the old one, so ssh always reads them whole.

### Dataplex Universal Catalog
- Dataplex's API v1 is served on the Resource Manager port, over gRPC and JSON (#3041, first part). It covers lakes,
  zones and assets, created, updated and deleted through long-running operations, and the metadata API's entities
  and partitions, with Google's documented rules: ID formats, a zone ID unique in the project, immutable zone types,
  update masks, etags and page sizes. Zone and asset discovery, the Universal Catalog, tasks and the other
  services answer UNIMPLEMENTED for now. The console has Dataplex Universal Catalog > Manage lakes, with lakes, zones,
  assets, entities and partitions.
- Google's Dataplex: Convert Cloud Storage File Format and Dataplex JDBC Ingestion Flex Templates run with Google's
  own code. They read and register their entities and partitions through the instance's Dataplex API.
  Dataplex: Tier Data from BigQuery to Cloud Storage is not served yet.
- Dataplex data quality and data profile scans run on the instance's BigQuery (#3064). A data quality scan checks
  its rules (null, range, set, regex, uniqueness and statistic checks, SQL row and aggregate checks and SQL
  assertions, with thresholds, ignore-null, debug queries and `${data()}`) over a row filter, a sample or the rows
  added since the last job, and reports each rule's counts, a failing rows query and the scores of the job, its
  dimensions and its columns. A data profile scan reports each column's null and distinct ratios, top values,
  string lengths and number statistics with quartiles. Scans run on demand, on a cron schedule or once, one job
  at a time, can be cancelled, export their results to a BigQuery table and mail their notification reports to
  the instance's mail sink; GenerateDataQualityRules recommends rules from a profile. IAM checks each method's
  `dataplex.datascans.*` permission, `getData` for the FULL view. The console has Dataplex Universal Catalog > Data
  profiling & quality. Data discovery and documentation scans, rule templates and catalog publishing answer
  UNIMPLEMENTED.

### Cloud DNS
- A VM no longer gets NXDOMAIN, or public DNS's answer, for a name of a private zone just after the zone is made,
  right after a first correct answer. The cluster's two CoreDNS pods each loaded the new zone's Corefile block on
  their own, a few seconds apart. The pod without the block answered `.internal` names NXDOMAIN itself and sent
  other names to the node's resolver (main run 49494834870, vpcvms 14/20, TestCloudDNSRound3FromVMs2350). The
  instance's cluster now sends every name its Kubernetes plugin doesn't answer to Cloud DNS first, as a Kubernetes
  Engine cluster already did and as a VM's metadata server does on Google. Its Corefile no longer changes when a
  zone is made, bound or deleted (except a zone under googleapis.com, which keeps a block of its own), so every pod
  answers from the zone as soon as the change is done. A name Cloud DNS doesn't hold is answered REFUSED and goes
  on to the node's resolver. A failed exchange with Cloud DNS is never sent on. The instance's CoreDNS no longer
  caches Cloud DNS's answers, since its cache can't tell one VM's network from another's. CoreDNS is restarted
  once, on the first write after the instance's cluster is made.
- Knative comes back after a warm restart again (#2990). Since the change above, every lookup of every pod in the
  instance's cluster reaches Cloud DNS first, including a system pod's search walk under the node's search domains.
  For each query from an address it didn't know, Cloud DNS listed every pod of the cluster to look for a new Cloud
  Run pod with VPC egress (at most once a second), and the query waited for the list. Knative's activator dials the
  autoscaler with a 3-second budget that includes the lookup. On a loaded CI runner the list took longer than that,
  so the activator never became Ready and `up` failed after 5 minutes (main run 49527542965, run 1/31). Cloud DNS
  now answers a pod that the last list saw without VPC egress at once. Only a pod it hasn't seen yet waits for a new
  list.
- A Cloud Run pod with Direct VPC egress or a connector resolves its network's private zones from its first query,
  even when it is given the address of a pod without VPC egress that was just deleted (#2992). Since the change
  above, Cloud DNS remembers the addresses the last list of the cluster's pods saw without VPC egress, and until the
  next list (about 3 seconds) it took a new pod at such an address for the old one, so it didn't answer the private
  zones bound to the new pod's network. A watch of the cluster's pods, started from that list, now forgets an
  address when its pod is marked for deletion, is deleted or finishes, or when another pod is given it. A pod's
  deletion is written before its node frees the address, so the watch sees it first. If the watch fails, each list
  replaces the addresses as before, until the next list starts the watch again.
- On Docker Engine (Linux), Knative's activator becomes Ready after a warm restart again (#2990, main runs
  49527542965 and 49563218583, run 1/31). The instance's CoreDNS forwards to Cloud DNS through a relay on the kind
  network's gateway, and that relay started only with the cluster host, after `up` had waited for Knative. During
  the restart nothing listened at the port the Corefile names, and since a failed exchange with Cloud DNS is never
  sent on, each lookup of a name outside the cluster (the last step of a search walk under the runner's search
  domain) spent CoreDNS's 5 seconds before SERVFAIL. The activator's dial of the autoscaler never got through. The
  relay now starts as soon as Cloud DNS asks for it, before the cluster's pods start. Docker Desktop, where pods
  reach this machine through host.docker.internal, was not affected.
- `up` no longer fails to serve the metadata server to the instance's cluster because CoreDNS was restarted twice in
  one second (#2998, main run 49711450474, memorystore 14/19 and computevms 7/12: "restart CoreDNS: ... if restart
  has already been triggered within the past second"). Since the change above, Cloud DNS makes its first write to
  CoreDNS while `up` sets the metadata server's. Both read the Corefile, wrote their own edit of it and ran
  `kubectl rollout restart`, which marks a restart to the second and refuses a second one in the same second; the
  later write could also drop the other's lines. Every change to a cluster's CoreDNS (its Corefile and its restarts)
  now goes through one path, one change at a time per cluster: each edits the Corefile the one before it left, and
  a restart waits for the one before it to roll out. A restart marks CoreDNS's pod template with the Corefile's
  digest and the time to the nanosecond, so one right after another is a new rollout, never refused, and CoreDNS
  ends up running the newest Corefile.
- When a readiness wait of `up` runs out, `up.log` now holds why: the pods that are not Ready (their description
  without the containers' environment, their last log lines, current and previous), the namespace's last events,
  the cluster's CoreDNS Corefile and CoreDNS's last lines. `up --detach` prints that block when it fails.

### Managed Service for Apache Kafka
- On a Compute Engine VM, a cluster's bootstrap and broker names again resolve to the cluster's endpoint addresses
  in the VM's subnet, as Google's Private Service Connect endpoints do, rather than the cloudburrow-host Service's
  cluster IP (main run 49527542965, managedkafka 8/12, TestManagedKafkaFromVMs). Since the instance's cluster sends
  every name to Cloud DNS first (#2986), those names had no CoreDNS block of their own, so the main block's Kafka
  rule answered them before its forward to Cloud DNS. A Cloud DNS zone under `cloud.goog`, where that rule's names
  are, now keeps a block of its own, as a zone under `googleapis.com` does. Every other zone still gets none.
- An ACL change (CreateAcl, UpdateAcl, DeleteAcl, AddAclEntry, RemoveAclEntry) now returns only once every broker
  has applied it, not broker 0 alone. A client's request is authorized by the broker it reaches, such as a produce
  by its partition's leader. So right after RemoveAclEntry deleted a topic's last entry, a produce could still be
  refused by a leader that had not yet applied the deletion (main run 49406700312, managedkafka 5/12,
  TestManagedKafkaAclsAndAuth). Google documents no propagation delay for Kafka ACLs. The wait is bounded at 30 s.

### Pub/Sub
- When the Pub/Sub front and the emulator restart together, the first call no longer finds the emulator empty.
  The front now holds calls before it accepts the first one, not just after its servers start. Until now, a call
  that came in at once could reach the new, empty emulator before the front had created its topics,
  subscriptions, schemas and snapshots again, and get NOT_FOUND for a subscription that came back a moment later
  (#2981, main run 49468251769, TestRestoredDefinitionsOutliveTheFront).

### Sensitive Data Protection
- New (#2571): Sensitive Data Protection's DLP API v2 (`dlp.googleapis.com`), gRPC and JSON on the
  Resource Manager port, always served. Inspection and de-identification templates, `inspectContent`,
  `deidentifyContent`, `reidentifyContent` and `listInfoTypes` on text, tables and CSV/TSV, with eleven
  built-in detectors (email, phone, credit card, US SSN and ITIN, IP and MAC addresses, URL, IBAN, JSON
  web token, Google Cloud API key), custom regex, word list and surrogate infoTypes, hotword and
  exclusion rules, and every primitive transformation: replace, redact, infoType name, character mask,
  crypto hash, deterministic encryption (AES-SIV), format-preserving encryption (FF1), bucketing, time
  part, date shift and dictionary replacement, with transient, unwrapped or Cloud KMS-wrapped keys.
  IAM enforcement checks the `dlp.*` permissions. The console has Sensitive Data Protection's
  Configuration > Templates page (Inspect and De-identify tabs) with Create, Edit, Delete and Test.
  Image redaction, DLP jobs and triggers, stored infoTypes and Google's other built-in infoTypes
  return 501 (#3042).
- Dataflow: Google's `Stream_DLP_GCS_Text_to_BigQuery_Flex` Flex Template and its hidden classic
  version `Stream_DLP_GCS_Text_to_BigQuery` run (#2571). They de-identify each new CSV file's rows
  with the instance's de-identification and inspection templates and write them to BigQuery. A job's
  workers reach `dlp.googleapis.com` through the job's relay. Datastream's and Dataplex's templates
  need those services first (#3040, #3041).

### Memorystore
- A maintenance event (or a maintenance version update) on a Memorystore for Valkey instance no longer reports the
  ACTIVE instance with no endpoints while its primary is replaced: the new node becomes the instance's primary, and
  its primary endpoint points at it, at the moment the old one hands over, rather than once the old node is gone
  (main run 49301631734, memorystore 3/18, TestValkeyMaintenanceV1Beta2467).

### Testing
- CI: no node-images job lets `kind create cluster` pull the kind node image from Docker Hub any more. Main run
  50421065300's `on-demand node images (workloads)` started a throwaway cluster for its one registry.k8s.io image,
  and kind's own pull of `kindest/node:v1.36.4` took the step's whole 4 minutes (#3244). A new `kind node image` job
  stores the pinned image once a run (an earlier main run's copy of the same digest when there is one, else one
  bounded pull) as the `kind-node-image-<digest>` artifact, checked by digest
  (`.github/scripts/kind-node-image.sh`); the node-images groups load it only when they need a cluster, and
  `tools/sampleimage -no-node-pull` refuses to start one without it. A group's registry.k8s.io and ghcr.io images
  (`gke`, `modelgarden`, `workloads`), pulled every run before, are carried from main run to main run as an
  artifact named by the sha256 of the group's full pinned list. The 25 `instance-images` shards and the
  `integration (cluster)` job, which each pulled the node image every run, take the same artifact.
  `TestNodeImagesJobsNeverLetKindPullTheNodeImage` (test/repo) holds the jobs to it.
- The Go compat binaries' egress cage (`test/tools/gocage`) tracks every DNS query it redirects to its sink, and the
  sink's answer, in a conntrack zone of its own. A redirected query's conntrack entry outlives its socket (30 s for
  UDP), and the nat table decides only a connection's first packet, so a process outside the cage that asked the
  host's resolver (127.0.0.53:53) from a source port a caged query had just used met the cage's entry and was logged
  as the cage's lookup: main run 50400369367, storage 4/13, failed on
  `hosted-compute-request-orchestrator-prod-eus-01.githubapp.com` (type 1 only), a name of the runner's own
  provisioner, after every test had passed (#3234). Every lookup a caged process makes is still answered by the sink,
  logged and counted, and the block is unchanged. The live "seen:" lines no longer spend their 50 on the escape
  probe's own expected attempts, so an unexpected one after the probe keeps its time.
- The compat tests that run the mysql client through the Cloud SQL Auth Proxy in a container
  (TestCloudSQLMySQLVectorNearestTo2666, TestCloudSQLMySQLVectorPreviewProcedures2666 and
  TestCloudSQLMySQLVectorMySQLClient2545) read the container's stdout and stderr apart, stdout first, then stderr.
  With no terminal the client buffers its stdout but not its stderr, so one shared buffer took an error's `ERROR`
  mid-line ahead of rows still to be flushed, and the error parser missed it (main run 49763715780, sql 13/35,
  #3013). Every expected line, the warning, the fallback count and the three errors in order are checked as before.
- The Bigtable request-log compat test (TestBigtableCallsReachMetricsAndTheRequestLog) waits up to 20 s for the
  refused GetClientConfiguration call's INVALID_ARGUMENT entry in `/admin/events`, as it already did for the other
  calls, and now requires the method and the code in the same entry. The CLI reads the Bigtable front's call log
  every 2 s, so a read could land between ReadRows and the refused call and see only the earlier calls (main run
  49733603548, emulators 10/14, #3001). The front records the call before it replies; the entry was late, not lost.
- CI's `fetch-artifact.sh` streams claim a chunk by creating its claim file with the shell's noclobber (`O_EXCL`),
  not with `mkdir`. Ubuntu 26.04's `mkdir` (uutils coreutils 0.10.0) exits 0 for both of two concurrent `mkdir`s of
  one directory, so two streams could take one chunk: on PR #3152's run 50217954600 a second copy fetched the
  crawling chunk of TestFetchArtifactRerequestsACrawlingRange at once, and the crawl was stopped without being
  reported or requested again (#3154). TestFetchArtifactClaimsEachChunkOnce puts a `mkdir` that always succeeds
  first on `PATH` and requires each range to be asked for once. A copy stopped before its first byte no longer
  prints the shell's "No such file or directory" for its missing `.part`.
- CI's `fetch-artifact.sh` gives each copy of a chunk its own `.part`, `.curl` and `.err` files. Two copies of one
  chunk shared them on main run 49468251769: one renamed the `.part` away under the other (`mv: cannot stat
  .../c8.p.part`), and one removed the pid file of the other's crawling curl, so the fetch could not stop the crawl
  once the chunk was whole and waited 60 s for it (#2982). A chunk whose worker has claimed it but not yet stamped
  its start now keeps the other workers waiting, so it is always requested again if it crawls.
- The Spanner emulator publish workflow now runs the patches' C++ regression tests (the `patch-tests` stage, lock
  manager, query engine, queryable table and read-write transaction tests) on both linux/amd64 and linux/arm64 before
  it publishes, so a patch whose tests fail is never released, pinned or embedded in the CLI (#2976). The build jobs'
  timeout rises from 330 to 360 minutes to cover them.
- `scripts/compat-durations.tsv` is re-timed from main push runs 49406700312, 49383339891 and 49362052346 (Landings
  227, 225 and 224, #2971): the 95 tests that ran more than 15% and 8 s past their rows now plan 110% of their longest
  CI time (the Filestore NFS volume test 50 to 99 s), and 29 tests timed at 2 s or more get rows of their own. To keep
  every part within its budget, sql goes to 35 parts, crossservice to 38, gke to 39, run to 31, served to 30 and
  memorystore to 19.
- The tunnel tests' fake kubectl now refuses a port it cannot bind in kubectl's own words ("Unable to listen on
  port N ..."), which Start reads to move kubectl to another port. Its own wording ("unable to listen: ...") made
  Start give up on a kubectl port another process had taken meanwhile (main run 49362052346, unit tests rest-1,
  TestStartWaitsBrieflyForAReadyPod); a new test holds the kubectl port and checks Start moves off it.
- The Go escape probe (TestGoClientsBlockedAtTheNetworkLayer2389) makes the metadata library's lookup of
  metadata.google.internal to the end itself. The library's GCE check cancels that lookup as soon as its request to
  169.254.169.254 is answered, which the cage's sink does at once, so its A query was sometimes never sent and the
  probe's count of it failed (main run 49362052346, storage 4/13). Nothing left the machine: every client failed, and
  every attempt sent was counted.
- The browser suite's TestLoopbackGuardCatchesAnOffLoopbackRequest expects the error Chrome logs for its own request
  to 192.0.2.1 (the sinkhole's 502), which can arrive after the test has seen the request caught and sunk (main run
  49362052346, storage 6/13). Every other error the page reports still fails the test.
- CI plans TestAlloyDBAutoExplainBurst2659 at 253 s. It had no row, so it was planned at 0 s, and it took 240.6 s in
  main run 49362052346's alloydb 18/22, leaving TestDataMigrationMySQLToCloudSQL 123 s of its 173 s: that test failed
  at go test's deadline with its one-time job still in its full dump. The two now run in different parts; every
  alloydb part plans at most 451 s of its 480 s budget. TestRunRetiredInstanceStopsTenSecondsAfterItsDrain is
  planned at 252 s (its estimate was 150 s; it ran 438 s in that run before go test's deadline stopped it) and
  TestByocWalkThroughCarriesAServiceAcrossClouds at 436 s, its longest passing time.
- TestRunRetiredInstanceStopsTenSecondsAfterItsDrain stops following the retired revision's pods 30 s short of
  go test's deadline, and fails with when each pod began to stop, drained and went. In main run 49362052346's
  crossservice 26/36 it waited 7m18s for a pod that never went and ended in a timeout panic that named neither.
- The bring-your-own-cloud walk-through test that carries a Cloud Run service from the AWS VM to the Azure VM
  (TestByocWalkThroughCarriesAServiceAcrossClouds) now runs on an instance that serves Cloud Run alone (#2958). With
  the default services, each of its two moves copied their images in the node's 2.3 GiB volume, the Pub/Sub
  emulator's Cloud SDK image the largest, at about two minutes a copy, and the test ran past its 15-minute CI job in
  main runs 49135698956, 49301631734 and 49362052346. Every move and check is kept, and
  TestByocWalkThroughMovesAcrossClouds still moves an instance of the default services across clouds.
- CI plans TestCloudSQLIAMGroupDatabaseRoles1524 at 110 s (it took 100.2 s in main run 49342179737, against a 56 s
  row) and the Backup and DR Compute Engine page test (TestBackupDRComputeRestoresThroughThePages) at 300 s (its
  body took 255 s in that run and its VM cleanup was still running when the 260 s it had left ran out, against a
  270 s row). That run's sql 6/33 planned 473 s, and the overrun left the page test short of its time. The sql
  shard stays at 33 parts, each planning at most 479 s of its 480 s budget.
- CI plans TestCloudSQLPhysicalBackupsMySQL57_2667 at 278 s, 110 % of the 252.6 s it took in main run 49317512828,
  not the 180 s estimated before CI had timed it. That run's sql 12/33 planned 472 s around the 180 s, and its
  compat tests ran so far past it that the browser step had 89 s left and the Database Migration Service page test
  timed out in its cleanup. The sql shard stays at 33 parts, each planning at most 477 s of its 480 s budget.
- `go test -count=3 ./internal/adapter/run` passes (#2952): ten Secure Source Manager, Cloud Build, Developer Connect and
  Firestore-event tests passed once and failed when run again in the same process. Choosing a Secure Source Manager
  root now replaces what memory held for the previous root (instances, repositories and their children, and Cloud
  Build 2nd-gen and Developer Connect connections saved beside them) instead of merging the new root's saved state
  into it; the worker-pool test forgets its pools when it ends, and the Firestore-event test's document carries an
  update time, as Firestore's always do. TestConsoleArtifactRegistryPackageFormats (cmd/cloudburrow) deletes its
  process-wide repositories when it ends, so `-count=2 ./cmd/cloudburrow` passes too.
- The BYOC walk-through (TestByocWalkThroughCarriesAServiceAcrossClouds) requests the moved Cloud Run service on the
  Azure VM's node while no container of its revision runs there, rather than only looking: Cloud Run scales an idle
  revision to zero, as Google's does, and in main run 49301631734 (remotehosts 4/6) Knative did so 20 s after the
  node started it, so the walk-through waited out its timeout. The request starts the revision on that node.
- The kind egress block (test/tools/kindblock) no longer reports a node whose processes are all gone as
  unblocked while Docker, which has not had its exit event yet, still lists it running (main runs
  49221467433 and 49268166348). It excuses such a node only on proof read from the host's /proc: its
  init has left its network namespace and no process on the host is in its cgroup; on Docker Desktop
  or a remote Docker nothing is proved and the node is reported as before.
- `cloudburrow stop` gives each kind node's stop its own bound (`cluster.NodeStopTimeout`, 3 minutes) rather than
  what was left of the instance's 30-s shutdown timeout, which killed the second `docker stop` of a node whose exit
  Docker missed (#2897) mid-way (main runs 49221467433 and 49268166348: "docker stop ...: signal: killed").
- `cloudburrow stop` can be interrupted again (#2940). Ctrl-C (SIGINT) or SIGTERM ends a node's stop at once, and
  each node keeps its own 3-minute bound. The node listing before it (`docker info`, `kind get clusters`,
  `kind get nodes`) is bounded to a minute. An interrupted stop names the nodes it stopped and those it left running,
  as Docker then reports them, and says to run `cloudburrow stop` again.
- The kind egress block keeps following a node after Docker says it stopped (#2940). If Docker starts the node again
  and no start event reaches the watch, the block is applied again a poll later (and checked every few seconds as
  usual). A block that cannot be applied again is an ERROR, which fails the check. Before, the watch forgot a
  stopped node, and only the final check found it unblocked.
- The compat suite's Cloud Run NFS server now outlives the pods that mount it: its cleanup waits for every unfinished
  pod with its export (inline, or through a claim on its PersistentVolume), then deletes it and waits. Deleted first,
  it left a hard mount nothing answered, and the node could not stop (run 4/29 and crossservice 23/36).
- TestBigQueryMLExportModel and TestDocumentAIBatchShardsAndFieldMask bound their calls with three minutes rather
  than the harness's one minute for the whole test: on a busy runner the TensorFlow steps, and the part's first
  Document AI call starting the OCR engine, used it up before the last call (main run 49221467433).
- TestGcloudStartIAPTunnel reads `gcloud config get-value auth/credential_file_override` from stdout alone: through
  the tools container's shim gcloud's stderr note came after the value and was taken for the file's path (main run
  49221467433, vpcvms 18/20).
- TestCustomerManagedKey (Memorystore) waits for the instance its restart restores to be READY, not only provisioned:
  Restore's background run then still rendered the instance, and raced with TestClusterMaintenanceInProcess2447's
  change to the package's release list, failing that test under -race on macOS (main run 49301631734).
- The tunnel tests' fake kubectl world is now changed by writing a new file and renaming it over the old one.
  `os.WriteFile` truncates before it writes, and a `get pod` read in between saw an empty file, a pod of one other
  container: the supervisor took every container as replaced and re-established the tunnel, so it never saw the
  in-place restart TestATunnelIsKeptWhenOneContainerRestartsInPlace makes (main run 49527542965, unit tests rest-1,
  #2991). Rewriting the unchanged pod for two seconds before the restart failed 10 of 10 runs this way, and 0 of 10
  with the rename.

### Kubernetes Engine
- CI: the "fetch the local AI generation model" job checks out `.github/scripts/fetch-url.sh`, which `scripts/localai-models.sh` calls on a cache miss. The whisper pin changed the cache key, so main run 49145958734 missed the cache and the fetch stopped on the missing script.

- A private cluster's control plane reached over VPC Network Peering opens its connections to its nodes
  from its control plane /28 over the network (#2563), so VPC firewall rules and firewall policies decide
  them as on Google: GKE's `-master` rule lets `kubectl logs` and `exec` reach the kubelet on 10250, an
  admission webhook on another pod port needs a rule allowing it from the /28, and a deny of the /28 stops
  both.

### Compute and networking

- `cloudburrow cloud move` carries about 40% less (#3222). A kind node's `/var` held two copies of
  each image that `up` imports from the offline cache, and of the kind node image's own images: the
  unpacked one the node runs, and the compressed layers that `ctr import` keeps beside it. Kind's
  containerd drops the compressed layers after every pull. In a default instance's node they were
  978 MiB, incompressible, and half of the 1.7 GB the move streamed for the volume. Once the node's
  pods have stopped, the move now drops them with containerd's own `ctr content prune references`,
  but only when every image is unpacked. A Kubernetes Engine node pool's nodes keep theirs, because
  an upgrade exports their loaded images. Each move of the BYOC walk-through carried 1.2 GiB rather
  than 2.0 GiB on a Mac. On a loaded CI runner each move had carried 2.3 GiB at about 13 MB/s, and
  `TestByocWalkThroughMovesAcrossClouds` ran past its time in main run 50360006132.
- Compute Engine VMs take more than one network interface (#2838); `instances.insert` answered 501
  for a second one. Each additional vNIC (nic1 and on) is on its own VPC network's data path: the
  guest gets `vpc1` (and so on), a VXLAN device on that network's segment with the interface's
  address, its subnet's route (the default route stays nic0's, as Google's DHCP gives it), that
  network's peers, and a firewall table of that network's rules and policies on that device only;
  the network's other VMs reach the interface, and internal DNS names stay nic0's. Packet Mirroring
  mirrors each interface by its own network's policies, on its own device, so a policy on nic1's
  network sends its collector nic1's traffic only. Insert enforces Google's limits: at most the
  machine type's vNICs (2 up to 2 vCPUs, one per vCPU to 10, then 10), a unique subnet per
  interface whose ranges overlap no other's, and further vNICs on one network only when it holds
  nic0. The console's Create an instance adds them (Networking > Add a network interface). Still 501:
  a second interface on nic0's network and IPv6 on additional interfaces (#3020), Dynamic NICs and
  Private Service Connect interfaces (#3021); external IPs, load balancers and dynamic routes on an
  additional interface are nic0's only (#3022).
- Compute Engine instances take an `instanceEncryptionKey` (#2568): a Cloud KMS key, or a
  customer-supplied `rawKey` or `rsaEncryptedKey`, which "encrypts suspended data". The instance
  answers the key version that wrapped its data key (or only the `sha256` of a customer-supplied
  key); a disabled or destroyed version refuses suspend and resume, and resuming an instance with a
  customer-supplied key needs it in the request. A suspended VM here is a frozen container whose
  memory stays in RAM, so the key is checked rather than used to write suspended data out. Backup
  and DR restores apply `computeInstanceRestoreProperties.instanceEncryptionKey` (gcloud
  `--instance-kms-key`; it answered 501). The console's Create an instance (Security) and Backup
  and DR's Restore take the key, and an instance's details show it. Reservations, storage pools,
  Confidential VMs and GPUs, the other restore settings that still answer 501, are #3053 to #3056.
- Compute Engine reservations are served (#3053): `reservations.insert`, `get`, `list`,
  `aggregatedList`, `delete`, `resize`, `update` and IAM, with specific or automatic consumption,
  shared reservations (gated by `compute.sharedReservationsOwnerProjects`, as on Google), instance
  templates as the source, auto-delete, and an instance's `reservationAffinity` (instances and
  instance templates), which takes a slot while the VM runs and is refused with Google's "No
  available resources in specified reservations" when it can't. Backup and DR restores apply
  `computeInstanceRestoreProperties.reservationAffinity` (gcloud `--reservation-affinity`,
  `--reservation`; it answered 501). The console has a Reservations page, Create an instance's
  Advanced > Reservations, an instance's Consumed reservation and the restore's Reservations choice.
- Firewall policy rules' FQDN objects (`srcFqdns` in ingress, `destFqdns` in egress rules of
  hierarchical, global and regional network policies) are served (#2561); they answered 501. Names
  are checked as Google's FQDN objects page states (two or more labels, no wildcard, 255 bytes, IDNs
  to Punycode, no equivalent names in a rule; 100 a rule, 64 rule attributes each, 1,000 a network),
  the "Firewall rule FQDNs per region per VPC network" quota of regional policies is enforced, and associating a hierarchical policy with a folder or organization checks every network under it; names are resolved by this instance's Cloud DNS in the target network's resolution order (private zones bound
  to the network included) from the target's region, programmed as their first 32 IPv4 and 32 IPv6
  addresses, and refreshed when their TTL ends; a name with no answer is ignored. They are enforced on
  VMs and GKE nodes like the other matchers, logged as `source_fqdn`/`destination_fqdn`, and the
  console's rule form has Source FQDNs and Destination FQDNs. A console detail address with fewer
  segments than its page needs (a network firewall policy's scope alone) answers that it has no such
  level instead of dropping the connection.
- Packet Mirroring (#2562): `packetMirrorings` (insert, get, list, aggregatedList, patch, delete,
  testIamPermissions) with Google's fields and limits (5 subnets, 50 instances, 5 tags, 30 filters,
  a collector forwarding rule with `isMirroringCollector`), and real mirroring: the selected VMs'
  guests copy matching packets, original headers intact, to the collector load balancer's backend VMs.
  IPv6 traffic is mirrored for a filter's IPv6 ranges, and Kubernetes Engine nodes (and their pods'
  traffic) are selected by tag, subnet or instance. Console: VPC network > Packet mirroring.
  Firewall policies' packet mirroring rules remain 501 (#2832); second interfaces are not mirrored (#2838).
- Compute Engine: an operation's outcome is written to the state file before the operation is
  reported done, so `zoneOperations.wait` (or `cloudburrow stop`) no longer returns while the state
  file is still being written (#2843).
- GKE: a control-plane upgrade no longer fails at kubeadm's preflight with
  `[ERROR CoreDNSUnsupportedPlugins]` on a cluster whose CoreDNS answers googleapis.com names with the
  shared relay (#2689): kubeadm's Corefile migration does not know the `template` plugin those
  answers use. While kubeadm's preflight and addon phase read the Corefile, those lines are held as
  `rewrite` rules and a `hosts` block it can migrate, which answer the same (the relay's names, the
  metadata server's address for metadata.google.internal, NXDOMAIN for other Google names, never
  upstream), and they come back afterwards on the migrated Corefile, so CoreDNS moves to the new version as on GKE.
- GKE: NodeLocal DNSCache is now on by default for new Standard clusters created at
  1.34.1-gke.3720000 or later, as Google's are (#2880): with no `addonsConfig.dnsCacheConfig` the
  cluster reads back `enabled: true` and its nodes run the `node-local-dns` cache from the start, so
  a Cloud DNS cluster's pods use 169.254.20.10. `dnsCacheConfig: {enabled: false}` at create
  (`gcloud container clusters create --addons=NodeLocalDNS=DISABLED`) keeps it off; clusters made
  before keep their add-on, upgrades included. Every version CloudBurrow serves is past the cutoff.
  The console's **Enable NodeLocal DNSCache** now starts checked, and clearing it disables the
  add-on.

- Console: Kubernetes Engine's Create cluster has Google's **Enable NodeLocal DNSCache** checkbox
  (Standard only, under Networking's Advanced networking options), which sends
  `addonsConfig.dnsCacheConfig.enabled` (#2866). A cluster's Details show **NodeLocal DNSCache**,
  and the DNS provider row's **Edit DNS provider** changes the DNS provider, its Cloud DNS scope
  and NodeLocal DNSCache, as Google's console steps do; Autopilot's is shown enabled, with the edit
  disabled and its reason.

- GKE: enabling or disabling NodeLocal DNSCache on a running Standard cluster (`gcloud container
  clusters update --update-addons=NodeLocalDNS=ENABLED|DISABLED`) now re-creates its nodes as GKE
  does (#2862): an `UPDATE_CLUSTER` operation records the add-on, then each node pool is re-created
  with surge upgrades in an `UPGRADE_NODES` operation once its maintenance window and exclusions
  allow, or at once by `gcloud container clusters upgrade --cluster-version` with the pool's own
  version. The re-created nodes run the `kube-system/node-local-dns` DaemonSet (labelled
  `addon.gke.io/node-local-dns-ds-ready=true`), which answers pods' queries on their own node; a
  Cloud DNS cluster's pods move to 169.254.20.10 and back. Before, the update changed the API field
  only.

- GKE: pods and nodes get GKE's DNS settings (#2851). A `ClusterFirst` pod's `/etc/resolv.conf` is
  `search NAMESPACE.svc.cluster.local svc.cluster.local cluster.local c.PROJECT_ID.internal
  google.internal` with `options ndots:5`, its name server the kube-dns Service (kube-dns clusters),
  169.254.169.254 (Cloud DNS) or 169.254.20.10 (Cloud DNS with NodeLocal DNSCache); `dnsPolicy:
  Default` and `hostNetwork` pods get `nameserver 169.254.169.254` and `search c.PROJECT_ID.internal
  google.internal`; and each node's own `/etc/resolv.conf` is a Compute Engine VM's with zonal DNS.
  Pods of kube-dns clusters had the kind node's search path, so a VM's short name did not resolve,
  and Cloud DNS clusters' pods had the zonal domain GKE's documented examples do not show.
- Network Connectivity Center: gateway spokes (`Spoke.gateway`) and their advertised routes are served
  (#2771): `CreateGatewayAdvertisedRoute`, `GetGatewayAdvertisedRoute`, `ListGatewayAdvertisedRoutes`,
  `UpdateGatewayAdvertisedRoute` and `DeleteGatewayAdvertisedRoute`, which the networkconnectivity
  1.31.0 SDK added, over gRPC and JSON, with Google's validation (a CIDR or bare address, priority 0 to
  65335, 100 when unset, the IP range fixed after creation). They answered 501. With no SSE gateway
  modelled, the routes stay out of the hub's route tables, as on Google until one is active.
- GKE: the L4 load balancers (GKE subsetting's internal and the backend service based external
  ones) now sync a Service only when it is enqueued, as ingress-gce's work queue does: when an
  update their handlers take, the informer's 10-minute resync or a controller restart adds it, or
  when a failed sync's backoff retry is due. Before, every Service whose last sync succeeded was
  synced again every 3 s, so a forwarding rule deleted by hand came back at once; on GKE it comes
  back at the Service's next enqueue, as it now does here. Its NEGs and instance groups still follow
  the nodes (#2683).
- Kubernetes Engine: additional pod ranges (discontiguous multi-Pod CIDR) and shared pod ranges are served
  (#2665): `additionalPodRangesConfig` at creation and through `UpdateCluster` (gcloud's
  `--additional-pod-ipv4-ranges` and `--remove-additional-pod-ipv4-ranges`), node pools on a named range
  (`--pod-ipv4-range`) or one GKE makes (`--create-pod-ipv4-range`), whose nodes take their ranges of it,
  utilization reporting, the `-all` firewall rule over every pod range, and a user-managed pod range
  shared by several clusters (`IN_USE_SHAREABLE_POD`). Terraform's `ip_allocation_policy.additional_pod_ranges_config`
  and `google_container_node_pool`'s `network_config.pod_range` / `create_pod_range` apply. On the console,
  Create cluster's Networking takes Cluster Pod IPv4 ranges (additional) and each further pool a Pod
  secondary CIDR range; Details show the additional ranges, with Edit additional Cluster Pod IPv4 ranges,
  and the default range's utilization; Add node pool's Networking gives a pool an existing secondary range
  or one GKE creates, and the Node pools tab shows each pool's Pod IPv4 address range and its utilization.
- Egress (#2689): every `*.googleapis.com` name a pod of the instance's cluster asks its DNS is now
  answered with a local relay, `cloudburrow-host-googleapis`, rather than sent to the node's resolver:
  the relay serves each API the instance serves (HTTP/2 to the API's port as it is, HTTP/1.1 proxied)
  and refuses every other name with `PERMISSION_DENIED`, so a client that dials one of Google's API
  names, whatever its settings, never reaches Google, on a machine without an egress block too.
  gRPC's `_grpclb._tcp` lookups and `p.googleapis.com` names stay NXDOMAIN, and a pod's host aliases
  (Managed Kafka Connect's, Cloud Trace's and AlloyDB Omni's relays) still answer first. Kubernetes
  Engine clusters' pods reach the same relay: each running cluster gets a `kube-system/cloudburrow-googleapis`
  Service to it, and its CoreDNS and node DNS server answer every `*.googleapis.com` name with that
  Service's address (NXDOMAIN until it has one) instead of asking Cloud DNS (which asked public DNS)
  or the node's resolver; a zone Cloud DNS binds for a cluster still answers first. The Private Google
  Access addresses, `private.googleapis.com`'s 199.36.153.8/30 and `restricted.googleapis.com`'s
  199.36.153.4/30, which a private `googleapis.com` zone answers with, reach the relay too, at ports
  443 and 80, in the instance's cluster and in every Kubernetes Engine cluster.
- Egress (#2689): the instance's own workloads now trust the Google API relay's CA, so a served API's
  `*.googleapis.com` name works through the relay from an official client with no emulator setting.
  Cloud Run services, jobs and worker pools, Cloud Functions and the console terminal mount the
  `cloudburrow-googleapis-ca` ConfigMap and get `SSL_CERT_FILE` (a bundle of Mozilla's roots plus the CA,
  with `SSL_CERT_DIR` still naming the image's own directories), `NODE_EXTRA_CA_CERTS`,
  `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH`, a PKCS#12 trust store through
  `JAVA_TOOL_OPTIONS` and `JDK_JAVA_OPTIONS`, `PHP_INI_SCAN_DIR` and `CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE`,
  never over a variable the workload sets. A Compute Engine guest gets the CA in its own system store at
  each boot (the distribution's anchors directory, its bundle, a oneshot unit running
  `update-ca-certificates` or `update-ca-trust`, and `/etc/environment`). The ConfigMap is applied
  server-side: a client-side apply copied it into its annotation, past Kubernetes' 256 KiB limit, so
  no workload got the CA. Kubernetes Engine clusters' pods get the same: a MutatingAdmissionPolicy
  (`cloudburrow-googleapis-ca`, Kubernetes 1.36) adds the volume, mount and variables to every pod
  outside the `kube-*` namespaces, and the ConfigMap is copied into each namespace as it appears. A
  cluster on the 1.35 node image has no MutatingAdmissionPolicy v1: it gets the ConfigMap in each
  namespace, and a pod trusts the relay only if it mounts the ConfigMap and sets the variables itself.
- Kubernetes Engine (#2689): a cluster's pods now reach the instance's metadata server as on a GKE
  node: each node serves it at 169.254.169.254:80 (held on the node, as the instance's own nodes are,
  #2641), and the cluster's DNS answers `metadata.google.internal` with that address and the rest of
  `google.internal` NXDOMAIN. Before, a pod's official client found no credentials, and its lookup of
  `metadata.google.internal` and its dial of 169.254.169.254 left the node.
- Cloud Run: under `PRIVATE_RANGES_ONLY`, a connector's or Direct VPC egress's traffic to any RFC 1918,
  RFC 6598, 199.36.153.4/30 or 199.36.153.8/30 destination now goes into the VPC network, as Google's
  does, and is dropped there when no route of the network covers it; it had left from the Cloud Run
  node. Kubernetes Engine pods' masquerade toward an on-premises site's public LAN, and Cloud Run's
  `ALL_TRAFFIC` egress through Direct VPC egress and a Serverless VPC Access connector to it over HA
  VPN, and Kubernetes Engine pods and Cloud Run reaching a site over Dedicated and Partner
  Interconnect VLAN attachments, are tested end to end (#2443, #2668).
- A pod that dials 169.254.169.254 as an instance's kind node restarts (`stop` and `up` with the
  cluster kept, Docker restarting, the host rebooting) no longer reaches for Google's metadata
  server (#2687). The kubelet starts a restarted node's pods at once, seconds before `up` pointed
  the address at the instance's metadata server again, so a pod reading the metadata server as it
  started (Cloud Storage FUSE's mounter, gcloud) sent packets to the real 169.254.169.254: on a
  Linux host running on Compute Engine, Google's own metadata server. A systemd unit in each node,
  required by containerd and the kubelet and started before them, now puts the address on the
  node and refuses it there until `up` redirects it.
- GKE: maximum pods per node. A Standard cluster's `defaultMaxPodsConstraint` and a node pool's
  `maxPodsConstraint` (8 to 512, 110 by default) size each node's pod range from /28 to /22, as
  GKE's do, and set the kubelet's pod capacity; pod ranges down to /28 are accepted, and nodes
  that do not fit the pod range are refused with GKE's "IP space ... is exhausted". The control
  plane no longer takes part of the cluster's pod range. Create cluster and Add node pool have
  Maximum pods per node (#2575).
- A browser test now covers the Kubernetes clusters list's **Set auto-repair delay (CloudBurrow
  extension)** (#2538): it opens the dialog, sets 45s and then 0s (GKE's ten minutes again), checks
  each result row against the API's `autoRepair:setDelay`, and audits the dialog for WCAG.
- Compute Engine: the debian-12 and rocky-linux-9 VM images fetch Google's guest agent
  (1:20261204.00-g1) by its own package URL and check its SHA-256 against `dependencies.json`,
  instead of asking Google's repository index for the pinned version, which the index stops
  listing as soon as Google publishes the next one (main run 49052439799 failed building
  debian-12 on 1:20261021.00-g1). Rocky Linux had installed whichever version the repository
  listed. The daily Dependencies workflow's `tools/depcheck` now fails (status withdrawn) when a
  pinned file is no longer served, and reports a candidate when the index lists a newer version.
- Compute Engine: the Debian VM images install Google's guest agent 1:20261204.00-g1. Google's
  package repository lists only the agent's newest version, and the old pin (1:20261021.00-g1)
  was no longer found, so building a Debian VM image failed; a pin the repository no longer lists
  now installs the listed version, with a warning in the build log, instead of failing (#2254).
- GKE control plane upgrades and rollbacks are much faster: about 45 s instead of 4 to 5 minutes
  on an M-series Mac (#2621). kubeadm's control-plane step restarted etcd, the API server, the
  controller manager and the scheduler one at a time. After etcd's restart the old API server
  could not reach etcd for up to a minute. The new kubelet then restarted each component again.
  Now kubeadm's manifests for the new version replace the running ones while the kubelet is
  stopped, so the control plane restarts once. kubeadm upgrade apply's other phases still run.
  The operation's states, versions and rollback-safe steps are unchanged.
- Cloud Run reconciles a new or changed service at once after `cloudburrow up` of a stopped
  instance, and so after each `cloud move`, instead of about 60 s later (#2621). Knative's leader
  election leases were still held by processes from before the stop. client-go lets a new process
  take a lease only after watching it go unrenewed for the full 60 s, so Knative's new pods sat
  idle that long. A warm start now deletes the leases last renewed before this boot's API server
  started, so no live process can hold them.
- `cloudburrow up` of a stopped instance with Cloud Run is ready about 25 s sooner: about 28 s
  instead of 55 s on an M-series Mac (#2621). metrics-server started with the node before the
  cluster's Service network worked, crashed, and the kubelet's restart backoff held it back. Its
  release readiness probe also first asked 20 s after it started. Now a warm start replaces its
  pod along with Knative's once the network answers, and its probe asks every 2 s from the start.
  CoreDNS, net-kourier-controller and the Kourier gateway, which a warm start waits on in turn,
  also get readiness probes that ask every 2 s from the start. Each probe's check is unchanged.
- The console's Cloud Run deploy page shows a new service as soon as it is ready. It polls the
  create operation every 0.5 s instead of with the client library's backoff, which waited up to a
  minute between polls (#2621).
- `cloudburrow prefetch` for an instance on a remote compute host (`--compute ssh://…`, or a host
  its `up` recorded) now runs against that host's Docker, as `up` does (#2641). Before, it used
  this machine's Docker and architecture. The cache is filled for the host's architecture, and
  the kind node image and the images the CLI builds are loaded into the host's Docker. `up` then
  imports the cluster's images from the cache, so the host pulls nothing from a registry and
  can run without internet access. The host's Docker needs the containerd image store (the
  default in Docker 29, which `cloudburrow cloud create` installs).
- Pods in an instance's cluster now find the metadata server where a GKE pod does (#2641).
  `metadata.google.internal` resolves to 169.254.169.254 in the cluster's DNS, and
  169.254.169.254:80 on each node is the instance's own metadata server. Other names under
  `google.internal` get NXDOMAIN. Clients that ignore `GCE_METADATA_HOST` (such as the gcloud
  behind the Pub/Sub emulator and gcsfuse for Cloud Run's Cloud Storage volumes) get the
  instance's project instead of looking for Google's server. gRPC's `_grpclb._tcp.*.googleapis.com`
  lookups, and `p.googleapis.com` names that no Private Service Connect zone serves, get
  NXDOMAIN from the cluster's DNS, as they do from public DNS, without being forwarded upstream.
- The instance's cluster DNS and Cloud DNS now answer locally the names that GCP's resolver
  answers inside the VPC, instead of sending them upstream (#2755). Reverse lookups of the
  cluster's pod and Service addresses get the cluster's PTR records or NXDOMAIN, as the
  `10.in-addr.arpa.` internal DNS zone answers them on GCP. When no zone holds them, these names
  get NXDOMAIN: names under `.internal` (a VPC's or VM's name looked up from another network, a
  search walk into `c.PROJECT.internal`), Cloud SQL's `sql.goog` and `sql-psc.goog` names,
  RFC 6761's `.invalid`, `.test` and `.example`, names under `example.com`, `example.net` and
  `example.org` other than the domain and its `www`, and a Service asked as
  `SERVICE.NAMESPACE` at the end of a search walk (Knative's
  `net-kourier-controller.knative-serving`). Cloud DNS's private zones, response policies, public
  zones and server policies still answer first. The test harness's egress check now counts every
  name under Google's `.goog` domain as a Google name.
- The cluster DNS of the instance and of each Kubernetes Engine cluster no longer sends root
  `NS` queries off the machine (#2765). These were CoreDNS's health checks of the node's
  resolver. After any failed exchange, CoreDNS sent one every half second until an answer came
  back. Each forward to the node's resolver now sets `max_fails 0`, which turns the check off.
  That resolver is the forward's only upstream, so the check never changed which server was
  asked. A failed lookup still fails over within its deadline and is still logged.
- Kubernetes Engine: a cluster of the previous minor version (1.35) is made again. Its controller
  manager had kept node IPAM on, refused the control plane's pod range (outside the cluster's) and
  ran no controllers, so cluster-info was never signed and no node joined ("could not find a JWS
  signature"). Its control plane now gets the same controller manager and scheduler settings as a
  1.36 cluster's (node IPAM off, no leader election) and its private endpoint's certificate
  addresses (#2794).
- Kubernetes Engine: a cluster that uses Cloud DNS is made again. Its nodes' DNS server sent the
  control plane's local name to Cloud DNS, which now answers such a name NXDOMAIN, so a new node's
  kube-proxy and network plugin never reached the API server and the node stayed NotReady. The
  name now goes to the node's own resolver (#2794).

### Databases

- Cloud SQL for MySQL 9.7: `MYSQL_9_7` is a database version (#2829), as Google documents it: 9.7.4
  on the official `mysql:9.7.4` image, maintenance version `MYSQL_9_7_4.R20261214.00_00`,
  Enterprise Plus by default, reached through the connectors and the Auth Proxy, and in the
  console's version picker. MySQL 8.4 upgrades to it (an 8.0 instance goes to 8.4 first);
  `flags.list` gives it 9.7's flags (those 9.7 removed are gone, the ones it added are there), a
  flag of another MySQL version is refused, and accounts that still use `mysql_native_password`
  are kept by the upgrade but cannot sign in, which the upgrade precheck reports.
- Cloud SQL for MySQL 9.7: vector search, the Agent Platform integration and
  `skip_character_set_client_handshake` work (#3027, completing #2666), as Google documents them.
  Embeddings are MySQL 9.7's own `VECTOR` type (`VECTOR([dims]) [USING VARBINARY]`, 2,048 dimensions
  by default, up to 16,383), several to a table unless it has a vector index; `cloudsql_vector` is
  needed only for vector indexes, `approx_distance`, `NEAREST ... TO` and
  `mysql.create_vector_index`; `vector_to_string` is in scientific notation. An 8.4 upgrade to 9.7
  converts the embeddings, and fails (the instance stays on 8.4, and the precheck reports it) when a
  vector column has a non-vector secondary index with `cloudsql_vector` on, or holds embeddings with
  it off. `skip_character_set_client_handshake`, which mysqld 8.4 and 9.7 no longer have, is no
  longer passed to them (an 8.4 server with it on failed to start); the server's front gives each
  session the server's character sets instead, as mysqld 8.0 does with it.
- Spanner: deleting a session while its read-write transaction holds row locks now releases those
  locks, as Spanner does, and the next transaction to write the same rows proceeds at once. Before,
  the locks were never released and the next writer used freed memory: the patched emulator crashed
  (exit 255) or the writer hung (#2959; upstream GoogleCloudPlatform/cloud-spanner-emulator#416).
  Emulator patch 0010 releases a destroyed transaction's locks; the emulator build is
  `1.5.58-cb.39d1160e1d9c`.
- Spanner: when the patched emulator process dies from a signal, the `spanner` container's log
  (and `cloudburrow diagnose`'s previous-container log) now names the signal, the faulting address
  and a symbolized stack trace, and the gateway's shutdown line names the signal. Before, a crash
  left only "grpc server is terminated" and exit 255, as in #2994, where every database of the
  instance vanished mid-test. Emulator patches 0011 and 0012; the emulator build is
  `1.5.58-cb.eb24b3d40b97`.
- AlloyDB: `TestAlloyDBInsightsExecutions2261` now waits for the Ultra Fast Cache hit rates
  (`instance/` and `node/postgres/ultrafastcache_hitrate`) for up to Google's documented 60 s
  sampling period plus its 180 s visibility delay. The hit rate is a rate between two samples, but
  a new instance's tagged rows can appear after its first sample (#2723). Main run 49165304090 read
  the hit rates after a single sample and found no series. The emulator's emission is unchanged.
  A unit test now covers the gap between the first and second reading.

- Cloud SQL: `databaseCenterIntegrationEnabled` and `databaseCenterIntegration` are served (#2566). They
  answered 501 (`DISABLED` and `UNSPECIFIED` were taken and dropped). `instances.insert`, `patch` and
  `update` take them on every engine and edition, and `get` answers them as set, `false` included; a
  patch changes them at once with no restart, `null` clears the enum, and a value outside the enum is
  400 naming the field. CloudBurrow serves no Database Center, so nothing is sent anywhere. gcloud's
  hidden `--[no-]database-center-integration-enabled`, `--database-center-integration` and
  `--clear-database-center-integration` work. The console has **Enable Database Center integration**
  on Create instance (Flags) and Edit, and **Database Center integration** on the Overview; their
  labels are UNVERIFIED (re-read 2026-12-13), as Google's pages give none.
- Spanner fine-grained access control closes its gaps after #2343 (#2694), in both dialects. A graph
  query (`GRAPH`, `GRAPH_TABLE`) as a database role runs with the privileges on the columns of the
  element tables it reads, instead of being refused `UNIMPLEMENTED`. `INFORMATION_SCHEMA`'s tables,
  columns, indexes, views, change streams, routines, property graphs and sequences list only what a
  role's privileges reach, unless it is a `spanner_info_reader` member. `ROLE_COLUMN_GRANTS` lists the
  privileges a column inherits from its table. `GRANT ... ON ALL TABLES IN SCHEMA` is a one-time
  grant, a `GRANT` on a missing change stream, sequence, read function, schema or model is refused
  `NOT_FOUND`, and a GoogleSQL database's `GetDatabaseDdl` prints the privileges as they stand.
- Cloud SQL (#2667): `backupRuns.insert` with `backupKind` `PHYSICAL` is served on MySQL 5.6 and 5.7
  and on SQL Server (it was 501). A MySQL 5.6 or 5.7 instance's copy is taken by Percona XtraBackup
  2.4 (the official linux/amd64 `percona/percona-xtrabackup:2.4` image, emulated on arm64) in an
  ephemeral container in the server's pod, prepared, and restored like MySQL 8.0's clone: by a swap
  of the target's data directory, into the instance or to a new instance of the same
  `databaseVersion`. A SQL Server instance's physical backup is SQL Server's own, `BACKUP DATABASE` of
  each user database with its logins, and restores only into the same `databaseVersion`.

- AlloyDB: the server log collector reads each csvlog file in order, however far behind, and no
  longer drops the lines written before a burst (#2810). It used to read on from a file's last
  32 MiB once it was 256 MiB behind, so an `auto_explain` plan logged just before a run of
  `CREATE EXTENSION` never reached `postgres.log` (main run 49089741994's
  `TestAlloyDBExtensions2311Postgres15/auto_explain`). A collector behind now reads at every tick
  until it catches up, and if the csvlog files' 1 GiB disk bound ever forces it to pass over
  unread bytes, `postgres.log` gets a WARNING line naming the file and the bytes. Query insights'
  own `auto_explain` copy (`alloydb_insights_explain`) no longer logs the statements of an
  extension's script, which are not client queries: it logged each with the whole script as its
  query text, hundreds of MB of csvlog a minute during PostGIS's `CREATE EXTENSION`. Your own
  `auto_explain` keeps PostgreSQL's behaviour. Removing a server now logs any step that takes 10 s
  or more.

- AlloyDB: the server log collector's own parsing is about 13 times faster (#2810). It no longer
  runs a regular expression over each plan's whole query text, parses csvlog records with two
  allocations instead of a `csv.Reader` each, reads the log in PostgreSQL's binary result format
  instead of hex, hands its lines to Cloud Logging as it reads them, and writes them in batches
  rather than one `WriteLogEntries` a line. The entries, their order and the 256 KiB entry limit
  are unchanged. On a 2 GiB synthetic burst it parses 617 MB/s of plans (45 MB/s before) and
  248 MB/s of short lines (108 MB/s before). A pass that is behind logs its read rate in
  CloudBurrow's own log.

- AlloyDB: the server log collector keeps up with far larger bursts (#2810). It now reads the log
  where the server writes it: from the kind node, through the server container's root, gzipped
  on the node (`pigz`) and read with `docker exec`, in 128 MB chunks, with the next chunks read
  while the last is parsed. Before, `pg_read_binary_file` went through the server's port-forward
  at about 9 MB/s. Listing, the disk bound and any read that fails still go over SQL; after a
  failed read, the collector uses SQL for a minute and logs it once. The burst's other cost was
  the console: every Cloud Logging entry was redacted whole, twice, before the console kept its
  first 2 KiB, at about 5 MB/s. Redaction now runs a pattern only on text holding one of its words,
  and the console's own copy is redacted only as far as it keeps (plus a 32 KiB margin). Logs
  Explorer reads and tails still redact the whole entry. On Docker Desktop for Mac, a burst of
  your own `auto_explain` (8.7 GB in a minute) is now read at about 150 MB/s with no lines passed
  over. A faster one, about 220 MB/s, still reaches the 1 GiB bound, and its WARNING line appears.
  The pass's rate line now splits its time into reads, parsing and shipping.

- AlloyDB: the server log collector reads and ships continuously through a burst (#2810). Each
  server now has two long-lived `docker exec` streams on its kind node, which answer the
  collector's reads in order (`dd | pigz`, one gzip member each), instead of one `docker exec` per
  128 MB chunk. Up to six 64 MB chunks are read ahead of the collector, between its passes too,
  and a pass ships one chunk's lines while it parses the next. A failed stream is opened again
  once; a second failure falls back to SQL for a minute, as before. Line order, the 256 KiB entry
  limit, the 1 GiB bound with its WARNING line and redaction are unchanged. A pass that reads
  64 MB or more now logs its rate line even when it keeps up.

- AlloyDB: the server log collector parses a burst faster and redaction costs less (#2810). The
  record splitter jumps between quotes and newlines instead of looking at every byte, a doubled
  quote is passed over in one step, a line's text is built in one buffer, and the server's UTC
  `log_time` is read without `time.Parse`. On an Apple M4 Max, a pass parses 1,500-column
  auto_explain plans at about 1.2 GB/s, up from 580 MB/s, and short statement lines at about
  380 MB/s, up from 250 MB/s. Redaction finds its trigger words in one pass over the message,
  about 730 MB/s instead of 190 MB/s. What is parsed, kept or redacted does not change.

- Cloud SQL (#2445): a `PHYSICAL` backup restored into a high-availability (`REGIONAL`) PostgreSQL
  or MySQL instance swaps its primary's data directory too, and makes its standby again from the
  restored primary, with synchronous replication on, before the restore ends. A restore into a
  primary with read replicas, or into a read replica, is now 400 on PostgreSQL and MySQL as on SQL
  Server: Cloud SQL requires the replicas to be deleted first.
- Cloud SQL for PostgreSQL: google_ml_integration (1.4.2 and 1.4.3, 1.4.3 by default) is
  available on every PostgreSQL 12 and later server, as Google's extensions page lists it, with
  or without `settings.enableGoogleMlIntegration` (#2556). Before, a server without the setting
  had it only once the instance had built its version's image for a server with it. Without the
  setting the extension installs and stays, and a model call fails with "Failed to connect to
  remote host: Connection refused." The first server of a version on an instance builds that
  version's image (12 to 30 s on an M-series Mac); `go run ./tools/cloudsqlmlimages` builds them
  ahead, and CI builds them once a run (cloudsql-ml-images) for the parts that serve Cloud SQL.
- Cloud SQL for MySQL: `mysql.ml_embedding` and `mysql.ml_predict_row` are on every MySQL 8.0.36 or
  later server, as on Google's, including one that never had `settings.enableGoogleMlIntegration`
  (#2732). Before, such a server had them only once the instance had built its version's image
  for a server with the setting. Without the setting a call fails "Failed to connect to remote
  host: Connection refused.". The image's start SQL now stays out of the binary log and lifts
  `super_read_only` while it runs, so read replicas and standbys, which run it too, hold no GTID
  of their own and restart cleanly. `go run ./tools/cloudsqlmlimages` builds MySQL 8.0's and 8.4's
  images too, and CI's cloudsql-ml-images job builds them once a run for the parts that serve
  `cloudsql-mysql`.
- Cloud SQL for MySQL's Agent Platform integration matches more of Google's documented behaviour
  (#2454). `mysql.ml_embedding` and `mysql.ml_predict_row` stay on a MySQL 8.0.36 or later
  server after `settings.enableGoogleMlIntegration` is turned off. A call then fails "Failed to
  connect to remote host: Connection refused.", as Google's troubleshooting table gives it. A
  model in another region than the instance's is refused with Google's region-mismatch message.
  A Google base model's 1,501st call in a minute, per project, region and model, is refused
  with Vertex AI's `online_prediction_requests_per_base_model` quota message. MySQL 8.4 is
  tested as well as 8.0. CI now checks `mysql.ml_embedding`'s vector against the official
  PredictionClient's in the alloydbai shard, which serves Cloud SQL and the local embedding
  model; that shard goes from 4 parts to 5.
- `cloudburrow gcloud-setup --name x` (and `env`, `status`) now see a running instance's local AI
  endpoint even without `up`'s `--local-ai-model`/`--local-ai-embeddings` flags (#2454). Before,
  gcloud's `aiplatform` override was written as unserved for an instance started with
  `--local-ai-embeddings` and without Cloud Run. The runtime file now records both settings.
- Cloud SQL for MySQL vector search (#2545): the `VECTOR(n) USING VARBINARY` syntax, `CREATE VECTOR
  INDEX`, the index's counters and the DDL a vector index refuses now work on every path to the
  server, not only through the connectors: Cloud SQL Studio, Run SQL (Data API) and the console
  terminal's `gcloud sql instances execute-sql`, direct connections to the public and
  private IP, Private Service Connect, the compressed protocol (zlib and zstd), query attributes,
  prepared statements (`COM_STMT_PREPARE`, and SQL's `PREPARE ... FROM` and `EXECUTE`), and an
  `ALTER TABLE` that also renames the table, which is checked without its rename and lands in
  the session's own database. A front in the server's pod does it, in front of mysqld and the
  thread pool. A MySQL server's image whose build an operation's deadline cut off is built again
  for the next server, rather than left unbuilt until CloudBurrow restarts.
- Spanner database roles follow Google's documented rules in both dialects (#2343). A role name
  must start with a letter and use only letters, numbers and underscores, up to 128 characters.
  `public` and `spanner_` names are reserved, and a database holds up to 100 roles. A second role
  whose name differs only in case is refused. System roles can't be dropped, and `DROP ROLE` of
  a role that does not exist is refused. `GRANT` and `REVOKE` must name roles, tables and columns
  that exist, in the case they were created with. Before, the emulator accepted all of these.
  A PostgreSQL database's `GetDatabaseDdl` now prints its privileges as they stand, in Google's
  form: `ON TABLE`, the `GRANT` of whatever a partial `REVOKE` left, and no `REVOKE` statements.
- Cloud SQL for MySQL 5.6: once its transaction log is switched to Cloud Storage, a point-in-time
  clone now replays the backup store's binary logs through the clone's default replication
  channel, as 5.7 and later already did through a channel of their own. A recovery no longer fails
  after the server purges its own copies. Store replay on MySQL 5.7 and 5.6 is now tested
  (`TestCloudSQLPITRFromStoreLegacy2550`) (#2550).
- AlloyDB managed connection pooling is refused at an instance's public IP, as Google's
  "Managed connection pooling isn't supported for public IP connections" says (#2574): port 6432
  there resets every connection, from an authorized network too. The pooler is reached at the
  private IP's 6432, which the console's Port 6432 (connection pooling) now shows, and through
  the connectors.
- AlloyDB outbound public IP is the instance's way out (#2573): without it, a server's own
  connections (`dblink`, `postgres_fdw`, a subscription) reach only its network and Google's
  services as this machine serves them, and a connection to anywhere else times out; with it they
  reach any address. Turning it on or off changes the running servers without a restart.
- Cloud SQL for MySQL vector search (#2460, #2463): a vector column carries Cloud SQL's `COMMENT`
  beside its `CONSTRAINT`, so `SHOW CREATE TABLE` shows both, and dropping or altering the
  constraint is refused; `information_schema.innodb_vector_indexes` lists only the indexes opened
  in memory since the server started (built, searched or changed), as Google's does, and
  `innodb_vector_indexes_memory` follows them; an invisible vector index and a table the optimizer
  estimates at no more rows than the `LIMIT` fall back to KNN with a warning; the vector tests now
  run on `MYSQL_8_4` too.
- Cloud SQL for MySQL vector search (#2716): an `ALTER TABLE ... MODIFY` or `CHANGE` of a vector
  column that drops its `COMMENT` or changes its type is refused (1235) and leaves the table as it
  was, with or without a vector index, as Google's "You can't modify or delete the comment or
  constraint" says; a restatement of the column as it is, and changes to other columns, still
  run. A search in a transaction whose snapshot was taken before the vector index was built falls
  back to KNN with the warning "the vector index is invisible to the current transaction" and
  counts in `Cloudsql_vector_knn_fallback`.
- Cloud SQL for MySQL vector search (#2666): Google's Preview procedures are served with
  `cloudsql_vector` on: `CALL mysql.create_vector_index('INDEX_NAME', 'DB_NAME.TABLE_NAME',
  'COLUMN_NAME', 'PARAMETERS')`, `mysql.alter_vector_index` (a rebuild with new parameters, or with
  those it was created with) and `mysql.drop_vector_index`, with Google's parameters (`index_type`
  `BRUTE_FORCE`, `TREE_SQ` or `TREE_AH`, `distance_measure`, `num_neighbors`, `num_partitions`),
  defaults and documented rules, and the `mysql.vector_indexes` dictionary, which keeps its
  entries with the flag off. A Preview index is a vector index like a GA one: `SHOW INDEX`,
  `information_schema.innodb_vector_indexes`, its counters and `approx_distance` see it.
  `NEAREST(column) TO (vector[, 'num_neighbors=N,num_partitions=P'])` works in a `SELECT`'s `WHERE`,
  with Google's options and defaults (the index's `num_neighbors` and distance measure), scalar
  predicates applied after it, and the ANN search counted in `QUERIES` (or the KNN fallback's
  warning); other statements and subqueries with it are refused. MySQL 9.7 remains open
  (`MYSQL_9_7` is not served yet).
- Cloud SQL (#2445): a `PHYSICAL` backup restored into a created PostgreSQL or MySQL instance's lone
  server now swaps the server's data directory for the copy (stop, replace, start), instead of
  loading its databases from a scratch server; a restore into an existing instance now deletes its
  archived transaction logs and starts point-in-time recovery again from the restore, as Cloud SQL
  documents.
- Memorystore for Valkey: PSC auto-created endpoints are real Compute Engine forwarding rules
  (#2543). When the consumer network has a `gcp-memorystore` service connection policy in the
  instance's region, the Network Connectivity API's service connectivity automation creates one
  endpoint per service attachment in each network (a pair per network). Their addresses come from
  the policy's subnets: IPv4-only subnets give IPv4 endpoints, dual-stack subnets either version,
  and IPv6-only subnets IPv6 endpoints, each a `/96` of an internal IPv6 range. The connection's
  `ipAddress`, `forwardingRule` and `pscConnectionId`, and `discoveryEndpoints`, show that
  endpoint. A VM in the network connects to the instance at that address. An IPv6 endpoint
  reaches the IPv4 service attachment through the guest's IPv6 relay. A create or endpoints
  update fails with `INVALID_ARGUMENT` when the policy has no subnet for the connection's IP
  version. An endpoint the policy's connection limit blocks has no address and status
  `NOT_FOUND` until the limit is raised. Deleting the instance removes its forwarding rules. A
  network without a policy still gets the host address. Compute Engine's `forwardingRules.insert`
  now creates IPv6 Private Service Connect endpoints (`ipVersion` `IPV6`, or a reserved IPv6
  address). The instance page's Connections tab lists each connection with its forwarding rule.

### Data and analytics

- Dataflow: Google's `Bigtable_Change_Streams_to_Vector_Search` Flex Template runs (#2569). It
  reads a Bigtable table's change stream and upserts and removes the datapoints of an Agent
  Platform Vector Search STREAM_UPDATE index of the instance: each row's embedding column is a
  datapoint's vector, its mapped columns the restricts and crowding tag, and deleting the row
  removes the datapoint. A job's containers reach `aiplatform.googleapis.com` and the
  regional hosts of its region and of the locations its options name
  (`REGION-aiplatform.googleapis.com`) through the job's relay, which sends them to the instance's
  Agent Platform endpoint. Vector Search indexes are now also found by their project's number
  (`projects/NUMBER/locations/REGION/indexes/ID`), the only form the template accepts.
- The Data Lineage API (`datalineage.googleapis.com` v1, #2783), served with BigQuery on `--port-datalineage`
  (default `9081`), gRPC and JSON on one port: processes, runs and lineage events, `SearchLinks`,
  `BatchSearchLinkProcesses`, `SearchLineageStreaming`, `ProcessOpenLineageRunEvent` with Google's OpenLineage
  mapping, and the Config Management service, Verified with `cloud.google.com/go/datacatalog/lineage`.
  Dataform invocations with lineage enabled now send their actions' OpenLineage events to it, as on Google
  Cloud, and a BigQuery table's console page has a Lineage tab (graph and list) in place of "Unavailable".
  See [docs/datalineage.md](docs/datalineage.md).
- Dataform v1beta1: `lineage_emission_mode` and `effective_lineage_emission_mode` are now Verified with
  the official client on a workflow invocation and a workflow config (#2772): every combination of the
  override and `workflow_settings.yaml`'s `lineage.enabled`, a workflow config's override carried to
  its invocations, and an unknown value refused. With neither set the effective mode is DISABLED, as
  Dataform's lineage guide documents. No OpenLineage event is sent yet: CloudBurrow serves no Data
  Lineage API (#2783).
- Managed Kafka Connect: connectors can no longer reach Google hosts that the instance does not
  serve (#2680). The workers' Google API relay now also serves the BigQuery Storage API (the
  BigQuery sink's `useStorageWriteApi`), every region's locational and regional Pub/Sub
  endpoints (`REGION-pubsub.googleapis.com` and `pubsub.REGION.rep.googleapis.com`, the Pub/Sub
  connectors' `cps.endpoint`) and Managed Kafka's own API (a converter's schema registry). It
  answers the other Google hosts the connectors' libraries can dial only to refuse them with
  `PERMISSION_DENIED`: the token endpoints (`oauth2`, `accounts.google.com`, `iamcredentials`,
  `sts`), the mTLS endpoints, Cloud Storage's metrics exporter and DirectPath. A connector or
  Connect cluster configuration that names any other Google host is refused with
  `INVALID_ARGUMENT`.
- BigQuery Storage Write API: a table's default stream named as Google's Java client names it
  (`projects/P/datasets/D/tables/T/_default`) is the same stream as `.../streams/_default`, and
  every `WriteStream` now gives its dataset's `location`, without which the Java `StreamWriter`
  refuses to write (#2680, the BigQuery sink's `useStorageWriteApi=true`). The Kafka Connect
  workers no longer load gRPC's glibc OpenSSL library, which crashed their JVM on the first TLS
  connection the Storage Write API opened.

### Agent Platform

- Compat tests that read a Python fixture's `RESULT` line (Agent Platform Pipelines, GCPC,
  datasets, hyperparameter tuning, Model Registry, Vector Search, Metadata, Storage gRPC cancel)
  now read it from the fixture's stdout alone (main run 49209574142). `docker run` copies a
  container's stdout and stderr through separate pipes, so in the combined output the
  dataset-errors run's "the run failed: Job failed with:" landed inside the RESULT JSON and
  `TestPythonGCPCDatasets` failed with "invalid character 't' after top-level value". Failure
  messages still show both streams.
- The local AI runtime image, `ghcr.io/cloudburrow/litert-lm`, is now built on Google's
  distroless `gcr.io/distroless/cc-debian13` instead of `debian:trixie-slim` (#2718). It holds
  14 Debian packages instead of 80, with no shell, coreutils or package manager. Each
  release also publishes the Debian source of every package in the image, at the exact
  versions, as `ghcr.io/cloudburrow/litert-lm:<release tag>-source`. NOTICE says how to extract
  it, and the image's `com.cloudburrow.debian-source` label names it.
  `deploy/litert-lm/runtime-packages.tsv` lists the image's Debian packages and marks the GPL and
  LGPL ones; the image build and the release fail when the image holds any other package.
- The litert-lm images already released on `debian:trixie-slim` (v0.2.0 to v0.16.0) get their
  Debian source too (#2742). `deploy/litert-lm/released-images.tsv` records each by digest with
  the manifest of its Debian packages (`deploy/litert-lm/released/`), and the hand-run workflow
  `litert-lm-released-sources.yml` reads each image's own dpkg database, fails unless it matches
  that manifest, and publishes `ghcr.io/cloudburrow/litert-lm:<tag>-source` the way releases do.
  `debian-sources.sh` keeps a tag2upload source's `.git.tar.xz`, which snapshot.debian.org lists
  beside the `.dsc` (debianutils 5.23.2), instead of failing on it.

### Developer tools
- A host tunnel (`up`'s port forwards) whose launch could not read its pod's containers, because the API server
  did not answer in time, now takes the next answer as its baseline. Before, it never noticed its pod's containers
  restarting for as long as it ran, so a tunnel to a restarted emulator hung instead of being re-established (#2991).
- `cloudburrow diagnose`: the bundle now holds the previous run's log (its last 2000 lines) of every container that restarted, in any pod, init containers included, as `kubernetes/previous/<pod>.<container>.txt`. Before, only a VM's serial console kept its previous run, so an emulator's crash output (a CHECK failure, a heap corruption message) was lost when its container restarted: `logs.txt` has only the new run's lines (#2959).
- CI: offline.yml's new nightly `functions` job proves Cloud Run functions offline on amd64 nodes. It prefetches the buildpacks group, starts `up --offline` behind the kind egress block, then builds, deploys and calls Go, Node.js and Python sources with `TestFunctionsSubmitBuildRuntimes2696`. The job fails on any GOOGLE, BLOCKED, LOCALNAME or UNPREFETCHED line or registry.k8s.io in the block's check, and on any Docker pull from off the machine after `up` starts (#2759).
- Tests: `TestFunctionsSubmitBuildRuntimes2696`'s `nodejs` source has no start script, so Google's buildpack starts it with `node index.js`. A new `nodejs-npm-start` subtest keeps the `npm run start` path, which Google uses when `package.json` has a start script. offline.yml's job leaves that subtest out: npm's update check looks up registry.npmjs.org, which an offline instance cannot reach (#2759).
- Tests: `TestFunctionsSubmitBuildRuntimes2696`'s Python source answers POST, as its Go and Node.js sources do. Its first amd64 deploy, offline in the run above, got 501 "Unsupported method ('POST')": the source had only `do_GET`, and the harness calls functions with POST.

- **`up` loads its offline cache three images at a time (#2620).** The host images (the kind node,
  storage and BigQuery images) and the node images `cloudburrow prefetch` cached load side by side
  rather than one after another, which took nearly three minutes of a 4m40s start on a slow CI
  runner. A failed import is still `up`'s error, naming its image. In CI, a push to `main` no
  longer cancels the main run in progress, and the compat parts load the Cloud SQL ML images three
  at a time.
- **The kind nodes pull through a local image mirror (#2754).** Each node's containerd, the
  instance's cluster's and every Kubernetes Engine cluster's (pool nodes added later included),
  sends its pulls from Docker Hub, registry.k8s.io, ghcr.io, gcr.io (and its regional hosts),
  quay.io and mcr.microsoft.com, and from Artifact Registry's `*-docker.pkg.dev` while the
  instance serves no Artifact Registry, to a registry the instance runs on the machine
  (`/etc/containerd/certs.d/<registry>/hosts.toml`). It answers from the offline cache
  `cloudburrow prefetch` filled, reading each image's archive in place for the Docker's
  architecture (#2641), and finds an on-demand group prefetched while the instance runs. With
  `up --offline`, or the new `--local-image-pulls` (`CLOUDBURROW_LOCAL_IMAGE_PULLS`), it is the
  nodes' only registry: a pull of an image the cache lacks fails at once, and the instance logs
  it `UNPREFETCHED`, naming the image and `cloudburrow prefetch`. Otherwise a miss goes on to the
  registry as before. CI sets it behind its egress block, so no node asks a
  registry outside the machine; the block's sink also answers `example.invalid`, the console tests'
  deliberately unpullable registry, NXDOMAIN, as public DNS does.
- Observability API reports (#2771): `projects.locations.reports` create, get, list, patch, delete
  and send are served on the Logging port; they answered 501. A report snapshots a Cloud Monitoring
  dashboard; send renders it as PDF, PNG or HTML and emails it, attached, to its recipients through
  the local mail sink. The console's Mail page now lists and downloads attachments, and Monitoring's
  Dashboards gains a Reports tab.
- Developer Connect: a git repository link's pull request, commit and blame methods are served
  (#2771), which the developerconnect 1.4.0 SDK added and which answered 501:
  `OpenGitRepositoryLinkPullRequest`, `FetchGitRepositoryLinkPullRequest`,
  `FetchGitRepositoryLinkPullRequestList`, `ModifyGitRepositoryLinkPullRequest`,
  `AddGitRepositoryLinkPullRequestComment`, `AddGitRepositoryLinkPullRequestReviewComment`,
  `FetchGitRepositoryLinkCommit`, `FetchGitRepositoryLinkCommitList`, `DiffGitRepositoryLinkCommit`
  and `FetchGitRepositoryLinkFileBlame`, over gRPC and JSON, each with its IAM permission. They act on
  the linked Secure Source Manager repository: its pull requests and comments are the ones the link
  opens and changes. A linked repository's console page has Open, Modify and Comment on pull request
  through link.
- `cloudburrow prefetch` no longer leaves what it stores in Docker as well (#2759): each image it pulls
  or builds is removed from Docker by its image ID once its archive is in the cache, and `up` loads it
  from there, so a prefetch needs about half the disk (Dataproc's group fell from about 70 GB while it
  was stored). A built image's reference tag for the instance, made by the same prefetch, goes with
  it (that exact tag, never another). An image Docker held before the prefetch started is never removed; `--keep-images`
  keeps them all, and a prefetch for a remote compute host keeps them in its Docker.
- `cloudburrow prefetch --on-demand=dataproc --dataproc-versions=2.2,...` stores only the Dataproc
  runtime and image versions named (their Spark images, the node, Jupyter and kernel images Dataproc
  builds, their connectors, Spark Connect servers and Pythons), with every optional component's
  images and downloads (#2759). The whole group needs about 70 GB of disk while it is stored; a
  machine short of space stores the versions it runs.
- `cloudburrow prefetch --on-demand=dataproc` on an arm64 machine now stores Zeppelin 0.10.1's image
  (the ZEPPELIN component of image versions 2.1 to 2.3), which is published for linux/amd64 only: it
  refused the archive ("is for linux/amd64, not linux/arm64"), so an offline cluster with ZEPPELIN had
  no image (#2759). It is kept under `images/linux-amd64/` and runs under emulation, as online.
- Offline Dataflow YAML templates and GPU nodes: `prefetch --dataflow-templates=python` (and
  `=yaml`) now also stages every Beam expansion service a YAML pipeline's Java transforms may need
  (ReadFromBigQuery, ReadFromKafka, ...), which a launch fetched from Maven Central for its own
  pipeline; under `up --offline` a launch whose jar or launcher package is not staged is refused at
  once, naming the prefetch flag, instead of failing on the download, and Yaml_Template's launcher
  loads its Java and Python SDK containers from the offline cache before Docker would pull them.
  The nodes' image mirror now also answers for nvcr.io and gke.gcr.io, so NVIDIA's device plugin
  (`prefetch --on-demand=gpu`), which `up` applies before its on-demand importer starts, comes
  from the cache, and a new test fails when any node image of the offline plan is from a registry
  the mirror does not cover. A GPU node without NVIDIA's container toolkit refuses under `up
  --offline`, saying why, rather than wait on NVIDIA's apt repository (#2696).
- Offline runs of each on-demand group, listed: docs/install.md has a table that names, for
  every `prefetch --on-demand` group, the compat tests that passed under `up --offline` behind
  the kind egress block, from a cache `prefetch` wrote. XtraBackup 8.0 and 2.4 now run offline
  too, for the mysql group's physical syncs and MySQL 5.7's physical backups. Dataproc (#2759),
  Model Garden and the GPU images (#2760) have not been run offline yet.
  `TestEveryOnDemandGroupHasAnOfflineRun2696` fails when a group has no row, or when a row names
  a test that does not exist (#2696).
- The instance's image mirror now serves an image the cache keeps for another platform, by its
  pinned digest: XtraBackup 2.4 and MySQL 5.7's and 5.6's servers, which are published for
  linux/amd64 only. On an arm64 host, a node's first pull of XtraBackup 2.4 under `up --offline`
  failed `UNPREFETCHED` before `up`'s import on the pull took over (#2696).
- Source builds offline: `up --offline` builds with Google's buildpacks (Cloud Run source
  deploys, `SubmitBuild`'s `buildpack_build`, Cloud Run functions) instead of refusing them.
  Google's builder installs the language runtime during the build, from dl.google.com; offline it
  installs it from the build's own registry, through the builder's own setting for another
  registry (`GOOGLE_TPC_HOSTNAME`), and the build resolves no outside name. `prefetch
  --on-demand=buildpacks` now also stores the runtime of each language at the version the builder
  picks by default: Node.js 22, Python 3.13, PHP 8.4, Ruby 3.4, Java 21, .NET 8 and Go 1.27 (built
  from Docker's official golang image, pinned), about 2.5 GB. A source that asks for another version, or downloads
  dependencies (npm, PyPI, Maven, Go modules, NuGet), still needs the network; vendor them to
  build offline (#2696).
- Offline source builds of PHP and .NET apps: `prefetch --on-demand=buildpacks` also stores what
  their builds install besides the language runtime, so they build under `up --offline`: nginx
  1.31.10 and Google's pid1 1.0.9, which a PHP app's build installs to serve it, and ASP.NET Core
  8.0.0, the exact version a `net8.0` project's build installs. Proven offline behind the egress
  block with no other cache: Java 21 (an executable JAR), Ruby 3.4 (no Gemfile), PHP 8.4 and .NET 8
  builds, a VM from each public image (debian-12, ubuntu-2404-lts, rocky-linux-9) and the
  Word_Count template, with no request to Google and no image pulled. Still online-only: a Ruby
  app with a Gemfile.lock (the builder fetches RubyGems, #2776) and a PHP function (the functions
  builder fetches Composer, #2775) (#2759).
- Offline source builds of Ruby apps with a Gemfile.lock and of PHP functions (#2775, #2776).
  Google's Ruby buildpacks download RubyGems 3.3.15 from rubygems.org and then the lockfile's gems
  (and its Bundler); the PHP functions builder downloads Composer from getcomposer.org and the
  Functions Framework's packages from GitHub. Those URLs are fixed in the builder, so `prefetch
  --on-demand=buildpacks` now builds a download mirror image (nginx, pinned) holding those files,
  each pinned by sha256: RubyGems 3.3.15, Bundler 2.6.9, Rack 3.2.8, Composer 2.2.24 and its
  installer, and the 7 packages of the Functions Framework's lockfile. Under `up --offline` a Ruby
  or PHP build runs the mirror beside it: the build resolves those hosts to it, and trusts a CA
  made for that one build (`SSL_CERT_FILE`). Other gems still need the network or `vendor/cache`.
- CI: the Compute Engine image import tests load the debian-12 VM image from the vm-images job's tar
  (`CLOUDBURROW_VM_IMAGES`), as the instance does, instead of building it from nothing (#3121).
  `TestComputeImageImportFromAVirtualDiskThroughTheGoClient` ran 213 to 328 s in main runs and
  timed out its crossservice 3/38 part in main run 50117738506 with its VM already booted. No
  operation hung: the import, the disk's copy and the boot each finished, and the test's own
  `docker build` used most of the 2m47s before the import began. The same image is used either way,
  since its tag is named by its build's inputs. The image is still built when there is no tar.
- CI: the compat parts' "setup ran long" gate after `up` counts the part's browser tests as well as
  its compat tests, since both still have to run on the instance. Main run 49268166348's run 21/29
  had a slow runner: setup took 216 s and `up` 230 s. The gate passed it with 309 s left for 297 s
  of compat tests, and its 53 s browser test then timed out after 38 s. Such a part now refuses
  before any test starts and is retried on a new runner.
- CI: a compat part that a slow runner's setup left too little time is retried once, on a new
  runner, in the same run (#2902). Such a part refuses its tests ("setup ran long") before any
  starts; when no test of its job had started it now passes with a warning, marked refused, and the
  new `compat-refused` and `compat-retry` jobs run it again with the same steps and 15 minutes. A
  part in which any test ran, or whose retry refuses again, still fails. `every compat test ran in
  a shard` counts a refused part by its retry's logs, `ci-green` needs both jobs, and with nothing
  refused the retry is skipped. Main runs 204, 211, 212 and 215 each failed only on such parts.
- CI: the build jobs under 12 minutes (#2730). The storage server and logging agent the CLI embeds
  are built once a run, by a new `embedded` job (one job an architecture), instead of in `build`'s
  two rows and `build-onnx` (290 s of each job's 12 minutes). Those jobs compile the rest of the CLI
  meanwhile (`make cli-deps`, `make onnx-deps`), then take the binaries as soon as they are
  uploaded, or build them themselves if they are not there 7 minutes in. macOS's race test binary
  for `unit-cli` is cross-compiled on ubuntu-latest for darwin/arm64 (on macOS `-race` needs no
  cgo): on macos-latest its compile took 299 to 742 s with the same inputs, after a 3-minute
  `race-warm-mod` job, which is gone.
- The nightly upgrade test upgrades only from releases this repository has published (#2624): the
  newest published release and the test's `CIReleases` (`v0.16.0`, `v0.15.0`, `v0.14.0`), listed by
  `.github/scripts/upgrade-releases.sh` from `gh release list` with drafts and prereleases left
  out. A run asked for `v0.16.0`, tagged but never published, and failed in every job downloading
  it; a `CIReleases` entry not yet published is now left out with a warning, and a newly published
  release is upgraded from without a change to the workflow.
- The compat tests `TestTerraformSpannerInstanceAndDatabase` and `TestGcloudAppHub` give their
  whole run three minutes rather than the harness's one-minute context: each holds one context
  across many Terraform or gcloud commands and reads back through it at the end, so a slow or
  loaded machine (63 s and 105 s against 44 s quiet for the first; up to 47 s on CI for the
  second) failed the next read on the deadline rather than on a fault (#2620).
- The nightly dataflow parts fetch only the Dataflow template builds their tests launch (one to
  three modules, not all 22, 23.7 GB), while the instance starts, and build the compat tools image
  meanwhile too: 4 to 6 minutes of every part's 13 went to the templates before, and 41 of 43
  parts ran out of time (#2276).
- CI: no job over 12 minutes, continued (#2621). `internal/bigqueryfront` is a unit part of its own
  (`bigquery`): with it, macOS's `rest-1` took 12.5 and 12.8 minutes. The `alloydb` compat shard
  goes from 21 parts to 22 (two parts at 12.2 and 13.1 minutes). The main-run trend check reads each
  earlier run's job times from its `ci-job-durations` artifact (two API calls instead of about 16
  pages) and never fails on an API error. The compat tools image is built once a run by a new
  `tools-image` job and loaded by every part, instead of each part downloading Terraform, OpenTofu
  and the providers (about 300 MB) itself; one such download failed two parts of main run
  49052439799, and a failed build now prints its error lines.
- CI: every workflow job that starts an instance runs the kind nodes' network-layer egress block
  before its first `up` and checks it after its last, and a repository test now fails any job that
  does not (#2390). The check also fails a run on a pod's connection to a Google address made with
  no lookup (Google's front-end and DirectPath ranges), and on a TCP connection to port 53 that
  carries no DNS query, which were refused but not counted. The block's cost to each
  compatibility part (about 50 s of setup, outside its 12 minutes) is measured in docs/ci.md.
  Nothing changes for an instance you start yourself.
- The nightly upgrade test also upgrades from `v0.16.0`, and runs a second part per release
  (#2624): an AlloyDB cluster's row (in the core part), and a Kubernetes Engine cluster's workload
  and a Compute Engine VM's boot disk (the infra part), are written by the older release and read
  back after `up` with the new one. One job a release and part, each under 12 minutes. The test
  gives the Cloud SQL and AlloyDB connectors' listeners its own ports, so a run by hand never
  takes 3307 or 5433 from another instance.
- Upgrades: an instance's state directory now records its state format and the release that last
  brought it up (`state-format.json`, #2624). `up` migrates a directory written by v0.15.0 or
  earlier (format 0) to format 1, reading its layout as it is, and refuses a directory a newer
  release wrote (`downgrading is not supported`) or one too old to migrate, before it creates or
  changes anything. State from v0.14.0 and v0.15.0 is checked to come up intact every night, one
  job per release; see [Upgrading](docs/install.md#upgrading).
- Every release's notes now state its upgrade policy under "Upgrading" (#2624): the releases whose
  state upgrades in place (test/upgrade's `CIReleases`, the ones the nightly upgrade test checks),
  the state format the release writes, and that a directory in a newer format is refused
  (`downgrading is not supported`). `scripts/upgrade-policy.sh` renders it from the tag's own tree,
  and the release's verify job fails on a tree it cannot read. docs/architecture.md no longer says
  only the latest release's state loads.
- The upgrade test fails when an older release covered by the promise cannot seed a service its part
  serves (#2624). Before, a failed seed only left that service out of what was read back, so a run
  could pass without upgrading AlloyDB, a GKE cluster or a VM at all. The core part no longer tries
  to seed Kubernetes Engine and Compute Engine, which it does not serve. Local runs from the
  published v0.15.0 (core and infra parts, every seed and read-back ok) pass.

### Fixed

- Cloud Run: a fresh `up` no longer logs `WARN Cloud Run could not watch its instances' shutdown` (before the cluster exists) or `WARN Cloud Run could not scale on CPU utilization ... the server doesn't have a resource type "ksvc"` (before Knative Serving is installed). The adapter starts early, and its CPU utilization driver and instance shutdown watch started with it; they now start from a new `run-watchers` component once Knative is ready. A failure they meet from then on, such as no metrics-server, is still warned of once (#3253).
- Vertex AI Model Garden and the console's Hugging Face pages: every read of Hugging Face's API (a model's info and card, a search, a card's README, a model's small files such as config.json, a gated model's access check) is retried when the Hub answers 429, 408 or a 5xx, or the connection is reset or times out, with backoff, honouring Retry-After (in seconds or as a date, cut to 20 s), up to 6 tries within 90 s; a 404 still fails at once. A deployment's model lookup failed on the Hub's first 429 ("read google/timesfm-1.0-200m-pytorch from Hugging Face: HTTP 429"), as a burst of anonymous reads from one address gets; the error after the last try names the status and the tries. Only file downloads were retried before (#2329). The retry is the new `httpfetch.Do`, with a new `MaxRetryAfter` option (#3247).
- Memorystore for Redis: creating a Standard tier instance no longer stalls for a minute when the replica's first connection to the primary hangs. The replica reaches the primary through the primary node's Service, applied moments before; until kube-proxy has written that Service's rules nothing answers, and Valkey waits out repl-timeout (60 seconds) before it tries again. A replica that has never synced and has not started syncing within 15 seconds is now connected again; a create takes 12 to 14 seconds as before. Main run 50403128836's create took over 70 seconds this way (#3240).
- Memorystore for Redis: import, self-service maintenance and backup restore no longer copy an empty or short RDB file into the server pod. The copy's shell gave its stdout to the file (`head -c N > F`), and containerd's CRI exec stops passing an exec's stdin on once its stdout has closed, so under load a 100-byte file arrived empty (14 of 400 in kind) and a 1 MiB file was cut to 32-98 KiB every time, whatever the kubectl version or protocol. The copy now keeps its stdout open until it has read the file, then answers the file's size, which is checked (#3237).
- Cloud SQL: file copies into a server's container no longer arrive empty or short: SQL Server's .bak files (backups, restores, clones, BAK imports, log shipping), a physical backup's files (MySQL replication from a physical backup) and MySQL CSV imports' scratch files. Each ran `sh -c '... && cat > F'` through `kubectl exec -i`; the shell runs that last cat in its own place with the file for its stdout, and containerd's CRI exec stops passing an exec's stdin on once its stdout has closed (#3237). They now go through one helper whose shell keeps the exec's stdout open while `head -c N` reads exactly the file, then answers the file's size, which is checked, and a short copy is made once more. A shipped transaction log's chunks pushed back for a point-in-time recovery, whose shell already held its stdout and checked each chunk, are read with `head -c N` too, so a chunk's copy no longer waits for the end of stdin (#3238).
- Tests: the DNS resolver's port-retry test allows the several retries a busy machine can need, still requiring one fresh port for both UDP and TCP (#3231).
- CI: sparse checkouts no longer fail a job on a brief github.com outage. With `sparse-checkout`, actions/checkout made a partial clone, and `git checkout` then fetched the files lazily, with no retry; main run 50381621888 failed when that fetch timed out. Every sparse checkout now sets `filter: blob:limit=1g`, so all files arrive in the fetch that actions/checkout retries (about 60 MB and 6 s more a job), and a repo test refuses a checkout that could fetch lazily. The release's Homebrew tap clone is also retried (#3228).
- Request quotas: per-minute request quotas (Parameter Manager's read, write and render requests; Service Directory's registration and lookup requests) count Google's rolling minute, which resets one minute after the first request (<https://docs.cloud.google.com/docs/quotas/overview>), not the calendar minute, which refilled every quota at the clock's whole minute and let a burst that ran across it past the limit (#3220).
- Inventory: dependencies.json now records every Cloud SQL, Memorystore, GKE and XtraBackup image the product runs (29 were missing), each verified by digest, and a unit test fails if an image constant in internal/components is not recorded (#3216).
- Tests: no compat, browser or e2e test pulls a registry image any more; each is a prebuilt, digest-pinned test image run with --pull=never, recorded in dependencies.json, and a repo test refuses a pull or a raw digest in the test trees (#3207).
- Tests: Secret Manager's and Cloud KMS's expiry loops arm their timers at an absolute deadline (sched.At), so a test's fake clock moving while a timer is armed can no longer push the deadline past the one it waits for (#3205).
- Tests: the Database Migration Service compat tests' MySQL and PostgreSQL source images are prebuilt, digest-pinned test images run with --pull=never, so no test pulls from Docker Hub inside the egress cage (#3203).
- CI: the compat parts no longer download kind, kubectl, test media or registry clients from external hosts each; the test-binaries job fetches them once a run, checks each against a pinned SHA-256, and hands them on as an artifact (a GitHub releases 403 had failed a part) (#3204).
- Memorystore for Valkey (`CLUSTER` mode) and Redis Cluster: a new client given only the discovery endpoint now bootstraps while a shard's primary is down. The endpoint went to the first shard's primary first and passed over a node only when the dial failed, but a down node's host tunnel keeps listening and closes each connection it accepts, so every new connection ended with `EOF`; GCP's discovery endpoint "remains unchanged throughout the lifecycle of the instance" and "each shard is designed to fail independently". The endpoint now tries last the nodes the health check (every second) found not answering, or answering with a new identity not yet rejoined (#3193).
- Memorystore for Valkey (`CLUSTER` mode) and Redis Cluster: with half or more of the shards down (in an instance of two shards, one), the other shards no longer refuse every key. Valkey marks the cluster down on a node that reaches fewer than a majority of the primaries holding slots; GCP documents that "each shard is designed to fail independently" and that a zone outage without replicas leaves only "the portion of the keyspace that is provisioned in the affected zone" unavailable. CloudBurrow's health check now has the nodes still serving release the down shards' slots (`CLUSTER DELSLOTSRANGE`) about 3 seconds after every node of a shard fails, before Valkey finds them a minority, so they keep serving; a key of a down shard answers `CLUSTERDOWN Hash slot not served`, and the shard takes its slots again when its nodes rejoin (#3194).
- Memorystore for Valkey (`CLUSTER` mode) and Redis Cluster: a shard none of whose nodes serves no longer takes the other shards down. The nodes ran `cluster-require-full-coverage yes`, so every node refused every key (`CLUSTERDOWN The cluster is down`) while one shard was down; GCP documents that "each shard is designed to fail independently" and that "shard failure limits the impact to the shard responsible for serving the slot". Nodes now run `cluster-require-full-coverage no` (Memorystore lists neither it nor `cluster-allow-reads-when-down` as a configuration users set, and both stay refused in `engine_configs` and `redis_configs`): the other shards keep reading and writing their keys, and answer a key of the down shard with `MOVED` to that shard's own node, whose connection fails. Valkey still refuses keys on a node that reaches fewer than half of the slot-serving primaries, so with two shards one down still refuses both (#3194). CloudBurrow's own waits for a formed cluster now also check that each node sees every slot assigned and none on a failed node, which `cluster_state:ok` no longer implies (#3188).
- Memorystore for Valkey and Redis Cluster CMEK: with the kms_key's primary version disabled or destroyed, encryption_info's `kms_key_primary_state` was reported before the nodes' persistence was switched off, so a write made after a read that showed it could still reach the persistent volume. The state is now reported once every node's persistence is off, as Memorystore "immediately stops writing new data to the disk". TestMemorystoreValkeyCMEKFilesOnDisk waits for that state and the keeper's own stop instead of a fixed 8 s, and reads the sealed files as one listing: after the key is enabled again, the AOF rewrite that re-enables persistence replaces the node's files, and the keeper dropping the old sealed copies between `find` and `cat` failed the test (#3186).
- Tests: the Memorystore drain port test starts from a clean port range, so a port an earlier test in the same process took can no longer make it fail on Linux (#3183).
- CI: the race tests' rest packages now run in eight parts, weighted by each package's measured build and test time on macOS, so no part runs near the 12-minute limit (macOS rest-5 had taken 13.6 and 13.0 minutes) (#3174).
- Pub/Sub: changing or deleting a BigQuery or Cloud Storage export subscription could deadlock the front's exports, and with them every call that reads a subscription's state: the sync waited for the stopped delivery while holding the lock the delivery takes to record its state on the way out. It now waits with the lock released (#3171).
- CI: the sqlreplicas compat split goes from 21 to 27 parts by measured test time (365 s budget), so no part runs over about 11 minutes (part 5 ran 12.4 and 12.5 in consecutive main runs); the extra parts take the compat matrices to three jobs (compat 192, compat-b 150, the new compat-c 56) under GitHub's cap (#3147).
- Memorystore for Valkey (`CLUSTER` mode) and Redis Cluster: when every node of one shard started again while the other shards stayed healthy, the shard never served its slots again: its nodes rejoined through each other (neither knowing the cluster), so the primary came back with no slots and waited minutes for its replica; with RDB or AOF persistence a node that loaded keys also failed `CLUSTER ADDSLOTSRANGE` ("already busy") and `CLUSTER REPLICATE` ("must be empty and without assigned slots"). The shard's nodes now rejoin together through a node that kept its identity: the primary keeps what its persistence loaded and is given the rest of its shard's slots (from the healthy nodes' view and the recorded slot layout), its replica is emptied and reset (`CLUSTER RESET HARD`) and resyncs, and the healthy shards keep their node IDs, roles, slots and keys ("each shard is designed to fail independently"; "if both the primary and the replica fail simultaneously, then the nodes recover from the most recent snapshot"). A rejoin that fails half way is tried again from the start (#3184).
- Memorystore for Valkey (`CLUSTER` mode) and Redis Cluster: an instance every node of which started again (each with a new identity, no peers and no slots) never served again (`CLUSTERDOWN Hash slot not served`): the node repair had no node left to rejoin through. Once every node answers, the cluster is now formed again with the shards, roles and slot layout it had (recorded while healthy); with RDB or AOF persistence each shard's primary keeps the data it loaded from its files ("if both the primary and the replica fail simultaneously, then the nodes recover from the most recent snapshot") and its replicas resync from it; without persistence the instance comes back empty. This also covers a `CLUSTER` mode former primary detached while still down after a switchover (#3180).
- Memorystore for Valkey (`CLUSTER` mode) and Redis Cluster cross-cluster replication: a switchover promotes the secondary even when every node of the primary instance is down, as GCP documents ("even if the primary instance isn't available"); it failed writing the ACL that refuses the former primary's writes. The former primary is reported a secondary from the switchover on and is left alone by the automatic failover; once all its nodes serve again (with new identities: a node's cluster configuration is not kept across a pod start) it is emptied, formed again with writes refused, and linked to the new primary with the same slot assignments ("the unavailable primary instance becomes a secondary instance") (#3175).
- Memorystore for Valkey: a cross-instance switchover promotes the secondary even when every node of the primary instance is down, as GCP documents ("even if the primary instance isn't available"); it no longer waits 3 minutes and fails. The API reports the former primary as a secondary from the switchover on; its nodes are skipped (logged) and its endpoints carry no connections until it serves again, when it rejoins as a secondary of the new primary ("the unavailable primary instance becomes a secondary instance"). A detach of such a former primary while it is still down skips its nodes too (#3167).
- Memorystore for Valkey: a cross-instance switchover or detach waits (up to 3 minutes, logged) for a node that does not answer, such as the failed primary of an automatic failover whose pod is starting again, before it writes to it; a TLS switchover a second after a failover failed with `CONFIG SET tls-ca-cert-file ... EOF` (#3165).
- Database Migration Service: after an SSH tunnel's Service has a ready endpoint, the source is used only once every node of the instance's cluster forwards it (a fresh probe connection each 500 ms, up to a minute). A destination's first connection could beat kube-proxy's rules and stay un-NATed in conntrack until psql's "timeout expired" (#3155).
- Browser tests: the BigQuery Studio pipeline and scheduled-notebook tests open a 15-minute tab, so their 10-minute execution wait applies while a fresh instance builds the notebook runtime image; under the default 3-minute tab the pipeline test ran out 5 s after the image was built (#3156).
- Memorystore for Valkey: the node-replacement drain tests read back through a cluster client the way GCP documents (a refused dial to a removed node triggers a topology refresh through the discovery endpoint), and now also check that the discovery endpoint's CLUSTER SLOTS and the client's CLUSTER NODES name only the new nodes (#3151).
- `cloudburrow up`: when `kind create cluster` fails on a transient control-plane error (for example `etcdserver: request timed out` while installing the CNI on a busy machine), the partial cluster is deleted and created again, up to 3 runs in all; other failures still fail at once (#3149).
- Spanner emulator: an instance no longer vanishes from a long-running query-statistics wait; the action registry is read-only once built (patch 0013, emulator 1.5.58-cb.0687dfa9b699) (#3100).
- CI: the slowest jobs are split by measured time (Cloud SQL compat 36 → 48 parts, local AI 10 → 13, macOS/Linux test/repo race parts 4 → 7), so no job runs over 12 minutes (#3114).
- Memorystore cluster mode with in-transit encryption: while a replaced node drains, the node its address
  leads to presents a certificate that also names the old node's cluster IP and Service names, so a client
  that verifies the server's name connects; the names are dropped when the drain ends (#3138).
- CI: the watchdog stops every process of a hung step, including ones that left its process tree, and exits
  only when none is left, so a leaked output pipe can no longer hang the step past its deadline (#3140).
- Memorystore cluster mode: a replaced node's in-cluster Service address also drains to a node of its shard for
  2 minutes, as its host address does, and the Service is deleted when the drain ends, also after a server
  restart (#3112).
- BigQuery: ALTER TABLE rebuilds and renames, WRITE_TRUNCATE copy, query and load jobs, schema-adding
  tables.patch/update, CREATE OR REPLACE MATERIALIZED VIEW and object table replaces are never seen half done.
  A concurrent read gets the old table or the new one, never "Not found" or an empty table (#3130).
- BigQuery: a materialized view refresh and an object table cache refresh are never seen empty by a
  concurrent read (#3136).
- Memorystore for Redis: a self-service maintenance no longer leaves an empty snapshot file in the new server
  pod. The copy reads exactly the file's size and keeps kubectl's stdin open until the exec ends, so the
  close of stdin can no longer overtake the data (#3124).
- BigQuery: `CREATE OR REPLACE TABLE` on an existing table is never seen half done. A query that arrives while
  the old table is being replaced reads the old table or the new one, never "Not found" (#3122).
- Console: Export model on a BigQuery model page starts the extract job and closes the dialog while the job
  runs, as Google's console does, instead of failing with 400 when the export took over 60 seconds (#3126).
- CI: the unit and unit-cli jobs record step deadlines and run the watchdog, so a hung unit test leaves its
  goroutine stacks in the log before the 15-minute job limit (#3125).
- Memorystore for Redis: a Standard tier maintenance waits up to 10 seconds for a replica to reach the primary's
  replication offset before it fails over, as a planned failover does, so a write acknowledged just before the
  maintenance is not lost (#3115).
- Compute Engine: a zonal instance group managers list or get, and a network or subnetwork delete, no longer
  deadlock with a Kubernetes Engine node sync. Compute asks the other services what a call needs before it takes
  its own lock (#3117).
- Memorystore: a node replaced by a node type change, maintenance or a release change in a cluster-mode instance
  drains for 2 minutes, as Google's does: its host address leads to a node of its shard, which answers keyed
  commands with MOVED and cluster topology with the new nodes, so a client that has not refreshed yet finds them
  instead of a refused connection (#3109).
- Tunnels: a direct port-forward tunnel ends when the pod refuses a connection even if the client reset its side
  first, so the supervisor binds again instead of keeping a tunnel to a pod that refuses everything; and stopping a
  tunnel that never started listening no longer panics (#3107).
- `up` retries a Kubernetes call that is safe to repeat when the API server or etcd does not answer (an etcd
  timeout, a refused connection while the API server restarts), for about 23 seconds, instead of failing the whole
  instance on the first such error (#3101). Real errors still fail at once.
- Console: Dataform's Releases & Scheduling tab shows its Release configurations and Workflow configurations
  sections one after the other, each with its own Create, as Google's console does, instead of as sub-tabs (#3102).
- CI: the jobs that warm Go's build cache and the jobs that use it run the same Go patch release, so a runner image
  rollout no longer turns a 5-minute macOS build into a 15-minute timeout (#3098).
- Console: a page's grouped sections are one tab in its tab strip, as in Google's console (#3095). A BigQuery
  table's Lineage tab holds its Graph and List views, with no separate List tab, and the strip inside a group's
  tab stays when the selected view is unavailable.
- Resource Manager: purging a project removes it again (#3086). Dataplex's per-project reset, added in #3041,
  looked the purged project up in a way that registered it again, so `GetProject` still found it and creating the
  ID again failed with `ALREADY_EXISTS`. While a purge runs, no service can bring the project back, and a repo
  check makes every service's reset part of a purge.
- Agent Platform: cancelling a training pipeline while its image was still loading reaches `CANCELLED` (#3088).
  The cancelled `docker load` left the image writer blocked forever. Every place that feeds a started process's
  input (Dataflow Flex templates, Dataproc custom images, remote compute copies) now ends the write when the
  process ends (#3092).
- Console: the Cloud SQL version picker test expects MySQL 9.7, offered after 8.4 as Google's console does (#3087).
- Releases: `LICENSES-spanner-emulator.txt` now holds the licences of the code the embedded Spanner emulator links,
  54 files instead of about 300 (#2719). It was collected as Google's emulator build collects it, every `LICENSE`
  and `COPYING` file of every repository Bazel fetched, so it also held the GPL texts of tools that only build it
  (GNU m4, Make, Bison, pkg-config, the JDKs of Bazel's Java toolchain, LZ4's command-line program). It now also
  holds licences the old bundle missed: the emulator's own, PostgreSQL's (its PostgreSQL dialect), zstd's,
  differential-privacy's, LZ4's library's, c-ares', nlohmann/json's, BoringSSL's fiat-crypto's, golang.org/x/text's,
  and the gRPC and gRPC-Go `NOTICE` files. Each build, its publication and
  each release check that it holds no GPL, LGPL, AGPL or SSPL text (`go run ./tools/spannerlicences -check`), as
  `tools/clilicences -check` does for the CLI. The emulator is rebuilt as 1.5.58-cb.60d531c55959; its behaviour is
  unchanged.
- Cloud SQL for MySQL 8.4: an instance with `skip_character_set_client_handshake` on starts again (#3047). The flag
  was passed to mysqld as `--skip-character-set-client-handshake`, an option MySQL removed in 8.3.0, so the 8.4
  server failed to start; Google lists the flag for every MySQL version, 8.4 included. It is no longer passed to
  mysqld 8.4: while it is on, the server's front gives each session the server's own `character_set_client`,
  `collation_connection` and `character_set_results` once it is signed in and again after each `COM_CHANGE_USER`,
  as mysqld 8.0 does with the option, so the character set a client asks for in its handshake is ignored and a later
  `SET NAMES` still applies. MySQL 8.0 is unchanged: its mysqld still takes the option itself.
- Cloud Logging keeps entries for their buckets' retention instead of the newest 100,000 (#2895).
  An entry goes once every bucket holding it has aged it out by its `retention_days`, from the
  entry's timestamp: 30 days for `_Default` and user buckets unless set, 400 for `_Required`, a
  user bucket's own up to 3,650. As Google documents, a shortened retention's expired entries are
  hidden at once but kept for 7 days, and extending the retention within them shows them again; a
  deleted bucket keeps its entries until it is purged 7 days later. Entries are aged out by the
  Logging clock, at most once a minute as writes come in and at each clock advance. There is no
  count bound any more: each entry keeps a small stub in memory, its body spilled to disk past 256
  MiB. `CopyLogEntries`, linked datasets and Log Analytics queries read a bucket one entry at a
  time instead of loading its spilled entries into memory at once: a copy spools its objects to an
  unlinked file and uploads each streamed, and datasets are filled 500 rows or 10 MB at a time.
  Copying or querying a 600 MB bucket keeps the live heap near 50 MB (it reached 625 MB before).
- Console terminal: a newly opened drawer tab no longer sometimes says "Reattached" in place of "Connected"
  (#3010). The shell starts sending output as soon as it opens, and when its first prompt arrived before the tab
  attached, the console counted that waiting output as a resume. Only a later attach to the same shell, by its
  session id, is reported as resumed now; the first prompt is still shown.
- Filestore: an instance's NFS server no longer sometimes exits at start with "Cannot bind NLM tcp6 socket, error 98
  (Address already in use)", which failed CreateInstance (#3004). Its lock manager was on 32803, inside Linux's
  ephemeral port range, and the NSM status monitor, started before it, listened on a port the kernel picks from that
  range, so now and then it took NLM's port in the server's own network namespace. The server now listens on
  Filestore's documented ports, all fixed and outside that range: 111 (rpcbind), 2046 (the status monitor), 2049 (NFS),
  2050 (mountd) and 4045 (NLM), as Google's firewall guide has clients reach them (mountd was on 20048).

- Cloud Run: an instance that stops, for a deleted service or revision, scale-in, scale to zero or an old revision's
  retirement, gets Cloud Run's 10 seconds from SIGTERM to SIGKILL once its requests are drained (#2945, #2955).
  Knative gives a revision's pods its request timeout (300 s by default) as one grace for the drain and the SIGTERM
  together, so a container that ignores SIGTERM ran on for the rest of it, still mounting its volumes. Deleting the
  pod again with a 10-second grace did not help: Kubernetes v1.36's kubelet keeps the grace a stop began with, and the
  pod's status lags while it does. The instance now follows each stopping revision pod on its node, by the container
  runtime (crictl), and kills what still runs 10 seconds after queue-proxy has drained the in-flight requests and
  exited. In-flight requests still run up to the request timeout. Worker pools, instances and job tasks set the 10
  seconds on their pods. Every background call of the shutdown code is bounded (30 s), and the pod watch is started
  afresh every 10 minutes. Found by the compat suite's NFS cleanup wait (crossservice 25/36's
  TestRunNFSVolumesAndCloudRunEnv, main runs 49301631734 and 49342179737), whose failure now kills the remaining
  clients on their node before the NFS server goes, so a failing run no longer leaves the kind node wedged on a dead
  mount.
- Console: a dialog keeps keyboard focus until it closes, whatever its content does (#2934). Tab
  and Shift+Tab wrap round the controls the browser actually stops on, so a hidden input, a control
  hidden by its style, a folded section or an unchecked radio group at either end no longer lets a
  Tab walk leave the dialog; a Tab pressed after the focused control was hidden, removed or redrawn
  (content that arrives after the dialog opened) goes on inside the dialog. The navigation menu's
  trap counts its stops the same way. Seen as "key 4 of a Tab walk took focus out of the dialog" on
  Eventarc's Add trigger with Cloud Audit Logs (main run 49221467433).
- Memorystore for Redis: an import, a version upgrade or a self-service maintenance move no longer
  hangs for up to 30 minutes when one step in the server's pod stalls (main run 49234822310: a
  move's operation stayed not done for 8 minutes, its new server up and never told to load the
  data). Each exec in the pod is bounded; a copy of the RDB file that hangs is made once more, as a
  short one is, and a stalled check, start or PING of the server that serves the file fails the
  operation and says which step stalled. A server that is still loading a large file is waited for.

- CI: `TestComputeImageImportFromAVirtualDiskThroughTheGoClient` imported and booted both a VMDK
  and a VHD, and overran its 480 s part in main run 49234822310 (crossservice 2/35; 406 s in
  49221467433). It is now two tests, the VMDK (with the descriptor-only refusal) and
  `TestComputeImageImportFromAVHDThroughTheGoClient`, each planned at 300 s, with the same checks;
  crossservice has 36 parts.

- CI: the CLI integration workflow's first shard no longer asks Maven Central for Google's BigQuery
  connector for Spark 3.5 in every run. `TestCancelledBatchLeavesNoContainers` failed on main
  7ab917b1e (run 49234822255) when Maven answered the connector's download with 429 Too Many
  Requests for longer than the CLI's one minute of retries. The jar now goes from run to run as an
  artifact named by its pin, fetched with ten tries over five minutes only when no earlier run on
  main kept it, and the test puts it in its instance's `models/spark`, where the CLI checks its
  SHA-256 (`CLOUDBURROW_TEST_SPARK_JARS`).

- Database Migration Service console: a migration job's **Databases** tab follows its last **Fetch
  source objects** to the end, as Google's console follows the operations it starts. While the
  fetch runs the tab says "Fetching source objects…" and reloads itself; when it fails the tab shows
  "Fetch source objects failed:" and the operation's error. Before, an error that came after the
  action's first 3 seconds went only to the operation, so the tab stayed empty and said nothing
  (main run 49234822310, #2926). A source reached through a forward-SSH tunnel is also tried again
  for up to 30 seconds when the tunnel accepts the connection and then closes it because its sign-in
  to the SSH host failed (psql's "server closed the connection unexpectedly"), as a refused
  connection already was, instead of failing the fetch, test or migration at once.

- Cloud Run creates several services at once on a new instance again (main run 49198198654):
  each CreateService applies the shared `cloudburrow-run-k-env` MutatingAdmissionPolicy, and
  when two applied it together one failed with "Error from server (AlreadyExists): error when
  creating". `kubectl apply` that loses such a create race now runs again (up to three times)
  and patches the object the other made (`TestRelayServesOfficialClientsByName2689`).
- Managed Service for Apache Kafka brokers' disks, Compute Engine's sealed disks and AlloyDB's
  encrypted volumes attach to a loop device the kind node has no device node for again (main
  run 49198198654, `TestManagedKafkaSchemaRegistrySerde`: "device node /dev/loop8 (7:8) is
  lost"). The node's `/dev` is a copy made when it started, so a loop device the Docker VM's
  kernel added later had no node there. The node scripts now attach through one `loop_attach`,
  which makes the missing node (as Filestore's server does) and asks again when another node
  takes the device first.
- CI: a run's jobs no longer spend `GITHUB_TOKEN`'s 1,000 REST API requests an hour on their own
  downloads. Main run 49198198654 (Landing 216) failed 42 compat parts in setup on GitHub's rate
  limit, about 14 REST calls a part (two an artifact) over some 360 parts, and the Landing 217 pull
  request's build job failed its fetch of the pinned Spanner emulator the same way. The run's
  artifacts now come through the Actions results service with the job's runtime token, as
  `actions/download-artifact` gets them (the new `.github/actions/results-token` action, before
  `fetch-artifact.sh` and `wait-artifact.sh`, which refuse to run in Actions without it), and the
  Spanner emulator from its release's plain download URL; every digest and the pinned SHA-256 are
  still checked. About 5,000 REST calls a run from these downloads before, none after
  (`TestCIJobsFetchArtifactsWithoutTheRESTAPI`; docs/ci.md, "Artifacts without the REST API").
  The runtime token, which can write the run's artifacts and the Actions cache, lives only for a
  job's downloads: each job drops it ("Drop the artifact service token", `always()`) before any
  test, the scripts keep it off every command line, and kindblock holds its own copy in memory
  for on-demand node images (`TestResultsTokenIsDroppedBeforeTests`).
- CI: the fixture images compat tests build themselves no longer fetch from Maven Central every
  run (#2916). Main run 49209574142 lost `TestRelayServesOfficialClientsByName2689` when Maven
  Central refused all three tries of the `testdata/relayclients` build's `mvn copy-dependencies`.
  `testdata/relayclients` and `test/compat/testdata/pkgtools` now take their jars and POMs (and
  relayclients its Maven 3.9 release) from a `maven-downloads` stage, as the test images do since
  #2907. The parts that run such a test fetch an earlier main run's copy into
  `MAVEN_DOWNLOADS_<NAME>`, and the test passes it to its build. A new `maven-fixtures` job keeps
  the copy fresh on main. Every file is pinned in the fixture's `maven-checksums.sha256`, and
  Maven's trusted checksums check it. The Maven step logs its transfers (no `-q`), so a refusal
  names its HTTP status. `TestNoJobFetchesFromMavenCentralBeyondItsCache` now also covers every
  Dockerfile under `testdata/` and `test/*/testdata/`, the compat functions that build them, and
  the parts that run their tests.
- CI: the nightly's `TestDataflowProvidedBigtableChangeStreamsToHBase` no longer downloads HBase's
  binary release (386 MB) from archive.apache.org in the test binary every night (#2922). The
  binary runs behind the egress cage, which refused the download (nightly run 49085529600). The
  release is now pinned in `.github/scripts/apache-downloads.sh` and test/compat's `apachePins`.
  The nightly's dataflow parts that run the test fetch an earlier night's copy into
  `APACHE_DOWNLOADS`, and a new nightly `apache-downloads` job keeps it fresh on main. Gaps come
  from Apache's CDN, then its archive, waiting out `Retry-After`. test/compat's `apacheDownload`
  checks the copy's SHA-512, and downloads the file the same way when there is no copy. The new
  `TestNoJobFetchesFromApacheBeyondItsCache` fails when test code under `test/` or `testdata/`
  names an Apache download host outside that helper.
- CI: the nightly's Dataflow tests no longer resolve Apache Beam's jars, Beam's expansion service
  for Google Cloud I/O and the PostgreSQL JDBC driver from Maven Central every night (#2918).
  They ran `mvn -q dependency:copy-dependencies` and `dependency:copy` in containers they
  started, with no pinned list, and fetched the JDBC driver over HTTP from the test binary, which
  the egress cage refuses. `testdata/dataflowjava`, and the new `testdata/dataflowexpansion` and
  `testdata/dataflowjdbc` poms, now each pin every jar and POM in a `maven-checksums.sha256`
  (2,083, 221 and 221 files), which Maven's trusted checksums enforce (`failIfMissing`).
  test/compat's `mavenCopyDependencies` mounts the fixture's `MAVEN_DOWNLOADS_<NAME>` read-only and
  seeds the local repository from it. It logs each transfer (no `-q`) and how many files came from
  Maven Central. The nightly's dataflow parts fetch an earlier night's copy with
  `.github/actions/maven-downloads`, and a new nightly `maven-fixtures` job keeps it fresh on
  main. Without the copy, Maven fetches from Maven Central as before, checked against the same
  list. `TestNoJobFetchesFromMavenCentralBeyondItsCache` now also fails when test code runs Maven
  or Gradle in a container other than through `mavenCopyDependencies`, or names a Maven Central
  URL.
- Managed Kafka Connect's plugin downloads no longer wait forever on a server that never answers
  (#2907): each request's wait for a response is bounded by the same 60 s stall bound as a stalled
  body, and retried, where before it lasted until the caller gave up (main run 49198198654's
  `cloudburrow prefetch` sent every Kafka Connect jar's request to Maven Central, got no answer,
  and ran into its 6-minute timeout twice). CI fetches Maven Central's files once a pin rather
  than once a run: the compat test images' Maven release and jars, and the Kafka Connect
  plugins, go from run to run as artifacts named by their pins and checked against them, and a
  429's Retry-After is waited out, with Apache's archive as the Maven release's second source.
- **Offline instances clean up after themselves (#2913).** `stop` and `delete` now remove, by image
  ID, the images `up` loaded into Docker from the offline cache, which carry no instance label and
  were kept as "not CloudBurrow's" (10 images, 28.5 GB per instance in the #2759 proof). `up`
  records each load in the instance directory (`loaded-images.json`), with whether Docker held that
  ID before; an image that was there before, one a container uses, another instance references or
  that was tagged since is kept, and a load an `up` died in is still settled from what it recorded.
  `up --offline`'s refusal of a Dataproc version its cache lacks now fails the batch, session or
  cluster with `FAILED_PRECONDITION` and the refusal's own message, not `UNKNOWN` behind "Apache
  Spark is not available on this instance". `prefetch` removes the BuildKit cache its Dataproc image
  builds made (some 10 GB): only the records new since it started that descend from those builds'
  base images or their own Dockerfile steps, the new unnamed base layers below those, their `ADD`
  downloads and their `cloudburrow-*` cache mounts, each by `docker buildx prune --filter
  id=<ID>`, so no other project's build cache is touched.

- Cloud Logging keeps a burst's earlier entries again (#2875, main run 49172733506):
  `TestAlloyDBExtensions2311` failed on all five PostgreSQL versions with "no auto_explain plan
  line for ae2311-on-… in postgres.log", as the store's 1 GiB bound (Landing 213) dropped the plan
  the test wrote, the oldest entries, when `postgis_tiger_geocoder`'s script then flooded
  postgres.log with 256 KiB plans. Cloud Logging keeps a bucket's entries for its retention, whatever
  their size, so nothing goes by size now: past 256 MiB of entries in memory, the oldest entries'
  bodies go to an unlinked spill file on disk, zstd-compressed, and every read that needs one reads
  it back (a listing matches each, and reads only its page's back whole). The count bound is
  100,000 entries, from 20,000, which the script's about 24,000 plans (9.5 GB of csvlog) also
  overran. A 1.1 GiB burst of 256 KiB entries leaves the heap under 512 MB, and lists the entry
  written before it (`TestBurstKeepsEarlierEntries2875`, which fails on Landing 213's store).
- Console: Communication, Mail and Instance close the Settings and utilities panel they are
  reached from even when their link is followed before the panel's opening frame. They asked
  only whether the panel was drawn open, which it is a frame after it is shown, so a quick
  keyboard user (main run 49172733506, `TestCloudSQLCommunicationPageOptIn2480`) was left with
  the panel open over the page; they now use `closeSettingsPanel`, which reads its button too.
- `cloudburrow stop` no longer fails when Docker kills a kind node but misses its exit event
  ("tried to kill container, but did not receive an exit event", main run 49172733506, run
  4/29): it asks Docker again, up to six times five seconds apart, until Docker reports the
  node stopped. Before, the stop failed and left a node Docker listed as running with no
  processes, which the kind egress block's check then reported as a node it could not reach.
- CI: the three Google API relay tests of #2689 run in their shards again. The run shard serves
  Cloud Storage and Kubernetes Engine as `RUN_STORAGE` and `RUN_GKE`, which
  `TestRelayServesOfficialClientsByName2689` and its GKE twin now read, and the computevms shard
  now serves Cloud Storage as `VM_STORAGE` for `TestComputeVMGuestCurlsGoogleAPIsByName2689`;
  each had skipped in every shard. The compat coverage check leaves the SubmitBuild runtime builds
  (#2696, #2759, #2775) to functions.yml, `TestCloudSQLServerPhysicalBackup2667` to a run whose
  user accepted SQL Server's licence and `TestAlloyDBLogBurst2810` to a run that sets its rate,
  as it does their siblings (main run 49172733506).
- Packet Mirroring mirrors a VM or Kubernetes Engine node a policy selects before its first network
  configuration (#2893): its mirror rules name `vpc0` as their `dup` device, which nft resolves when
  it loads them, and the node or guest made `vpc0` only after loading its ruleset, so the load failed
  ("Interface does not exist") on every pass and `vpc0` was never made (main run 49172733506's
  TestPacketMirroringGKENodes2562, its cluster slow under load). `vpc0` is now made, down, before
  the ruleset loads, which also binds the rules to a `vpc0` remade for a new VNI. Mirror rules
  count what they copy, a failed load names nft's error, and the test's failure shows the node's side.
- A pod of a GKE cluster with NodeLocal DNSCache (on by default since #2880) resolves
  `*.googleapis.com` to the Google API relay again, not NXDOMAIN. Cloud DNS's target and the relay's
  address rewrote the cluster's node DNS record and the cache's manifest at once ("no objects
  passed to apply"); the relay's retry found its address already saved and skipped the cache, which
  kept answering NXDOMAIN (main run 49184785455, `TestGKEUpgradeMasterThenNodePool`). The record's
  writers now hold a lock per cluster, and the relay's address is saved only once the node DNS
  server and the cache have it, and is applied again on every retry.
- `TestGKEAsset2395KubernetesObjects` waits for a GKE node's relationships both ways. One
  ListAssets reads Compute Engine's instances before the cluster's nodes, so the listing that first
  had the node's `NODE_TO_COMPUTE_INSTANCE` could still lack the instance's
  `COMPUTE_INSTANCE_TO_K8S_NODE`, made by the node joining its network in between (main run
  49184785455, gke 14/38). Both are still required.
- `up --offline` no longer reaches the network when a Dataproc workload asks for a version its cache
  lacks (#2759). With a cache prefetched `--dataproc-versions=1.2,2.2,2.3`, a runtime 3.0 or 4.0
  session fetched the BigQuery connector for Spark 4.0 and 4.2 from Maven Central, and Docker pulled
  their `apache/spark` images from Docker Hub, on the host, where the kind egress block does not look.
  Offline, a pinned Dataproc download (a connector, Spark Connect server, Python build, Pig, IPython or
  table format jar) and an image of the Dataproc group (a Spark image, or a node, Jupyter, kernel or
  Ranger image to be built) that the cache lacks are now refused, naming what is missing and how to
  prefetch it, unless Docker already holds the image. Online nothing changes.
- A new Standard GKE cluster is RUNNING only once kube-dns has left its control plane node for
  its nodes again (#2546, #2575): the CLI's Kubernetes Engine backend lacked `SettleSystemPods`,
  so the wait never ran and kube-dns pods kept the control plane's address (main run
  49165304090, `TestGKEServicesAndPodRanges2546`). A unit test now checks the backend has every
  optional interface the service asserts.
- CI's remotehosts stand-in step no longer fails on `TestStandInMoveSpeed`, a timing test run by
  hand (#2858) that skips without `CLOUDBURROW_TEST_MOVE_SPEED_IMAGE`: the step leaves the tests
  in `standin_by_hand` out of its run and its every-test-passed check, and a repo test keeps that
  list to the stand-in tests that skip on a variable the step never sets (main run 49165304090,
  remotehosts 5/6).
- AlloyDB's server log collector and Cloud Logging no longer run a machine out of memory in a
  log burst (#2875): `TestAlloyDBExtensions2311Postgres18` took a 16 GB CI runner from 12.8 GiB free
  to 0.1 GiB while `postgis_tiger_geocoder`'s auto_explain plans (about 9.5 GB of csvlog) were
  read. Measured offline on a synthetic 4 GiB burst of those plans over four of the server's
  per-minute files, through the node's streams: the collector's heap peaked at 9.1 GB (6.1 GB live),
  as a pass held each newer file's lines (up to a gigabyte of each) until the oldest was read, with
  six 64 MB chunks read ahead; it now reads a newer file only while 64 MB of lines wait, in 16 MB
  chunks, at most 128 MB ahead, and peaks at 0.6 GB (0.34 GB live) at 4 or 10 GiB, at the same speed.
  Cloud Logging kept 8.2 GB of that burst's 10,956 entries, each 256 KiB entry holding the whole
  line it was cut from, and the line's record by its labels; a truncated entry's text, and a long
  record's short columns, are now copies, and the store keeps at most 1 GiB of entries besides its
  20,000 (the oldest go first, as before), so it holds 1.0 GB after any burst. No line is passed over.
- On Docker Engine on Linux, `up` no longer fails "publish SERVICE to the cluster: relay
  GATEWAY:PORT -> 127.0.0.1:PORT: ... bind: address already in use". Another relay on the kind
  network's gateway (the metadata server's, whose port the OS chooses) could already hold the port a
  loopback service was bound to; the service's relay now takes another port of the instance's range
  there, which its EndpointSlice names, while the Service keeps the port pods dial. Two services on one
  listener share one relay, and a listener on `0.0.0.0` gets none. (Main run 49165304090.)
- On Docker Engine on Linux, `up` no longer looks `host.docker.internal` up inside the kind node to find
  the address pods reach this machine at. The name is not defined there, so Docker's embedded resolver
  sent the lookup to the host's upstream DNS server, off the machine; the kind network's gateway is
  used straight away instead. Cloud Run's VPC egress routes on the nodes now use that address too,
  rather than resolving the name on each node. Docker Desktop is unchanged. (Main run 49154379545.)
- On Docker Engine on Linux, the remaining `host.docker.internal` lookups are gone too (#2871): a
  Model Garden host server's Service now names the kind network's gateway without asking the node,
  the CI egress block takes the host's address from the resolver kind's entrypoint already wrote
  into the node, and the compat tests that find where pods reach this machine use the gateway
  straight away. kind's own node entrypoint still looks the name up once at node start; the issue
  records why that cannot be pre-answered without replacing Docker's `/etc/hosts` in the node.
- Compat test `TestGKEControlPlaneToNodesUnderTheFirewall2563` creates its cluster with Cloud
  Monitoring off. GKE's system metrics are read from each kubelet through the API server every
  60 s, over the API server's pooled connection to the kubelet that `kubectl logs` also uses, so
  that connection never idled out, and under the test's deny rule `kubectl logs` kept working on
  it (the firewall is stateful) until the check's 2 minutes ran out (main run 49154379545, gke
  9/35; part of #2620).
- Compat test `TestGKEDualStackCrossClusterIPv6_2483` waits for cluster b's hostNetwork pod to
  have a name. Before the DaemonSet's pod existed, `kubectl get pods -o jsonpath` failed with
  "array index out of bounds", and the test took that error text for the pod's name and dialled
  through a pod of that name for its 2 minutes (main run 49154379545, gke 14/35; part of #2620).
- CI: the `run` compat shard runs in 29 parts, not 22, each planning at most 360 s of tests
  rather than 469. Its setup (Cloud SQL's ML images, the vulnerability scanner) and its instance's
  start (Knative) take about twice another shard's, so a part's tests at their planned times did
  not fit in what was left of its 13 minutes on a slow runner: parts 4 and 10 timed out in main
  runs 49123174743 and 49135698956. Every shard's parts are now held to a budget in
  `scripts/compat-shards.sh` (`compat_part_budget`: 480 s, `run` 360 s) by test/repo's
  `TestCompatPartsFitTheirShardsTime`, rather than by hand at each landing (part of #2620).
- DNS: a lookup of systemd's `_gateway` no longer leaves the machine (#2874). The MySQL image's
  `mysqld` checks each client's reverse name: the image's nss-myhostname names the pod's gateway
  (where a client from the host arrives) `_gateway`, and its `nsswitch.conf` asks DNS before
  myhostname, so the forward lookup went from the cluster's CoreDNS to the host's upstream DNS
  server. The cluster's CoreDNS and Cloud DNS now answer a name whose top-level domain has an
  underscore NXDOMAIN, as public DNS does (the root zone delegates none), and myhostname answers it
  in the pod as before. (Main run 49154379545: sql 20, alloydb 4, 13 and 20.)
- CI: the kind egress block's move of its jumps back to the top of a chain is one `iptables-restore`
  transaction (#2876). It was a delete and then an insert, and a node's DNS lookup in between met
  the refusal of Docker's resolver instead of the block's DNS sink (main run 49154379545: gke 9 and
  15).
- CI: the `crossservice` compat shard runs in 35 parts, not 27, at `run`'s budget of 360 s a part.
  It starts the run shard's instance again (Knative), so its setup and `up` take as long as
  `run`'s, and at 469 s a part its part 18 of 27 left its three browser tests 14 s in main run
  49154379545. `TestRunDirectVPCEgressOverVLANAttachments2443`'s row there is 210 s, as measured
  in that run, not 90 (part of #2620).
- DNS: names that never leave a VPC on Google no longer leave the kind nodes (#2839). The
  `c.PROJECT.internal.`, `google.internal.` and RFC 1918 reverse-zone blocks of the instance's
  CoreDNS and each Kubernetes Engine cluster's now ask Cloud DNS alone. When Cloud DNS was
  unreachable across an instance restart, a Compute Engine guest's search-walk lookup of
  `cloudburrow-host...ZONE.c.PROJECT.internal` used to go to public DNS, and the guest dialled the
  answer (main run 49123174743, computevms 1/12). Cloud DNS now answers names under `.local` and
  under an all-numeric top-level domain NXDOMAIN, as public DNS does. A Cloud DNS for GKE node used
  to send CoreDNS's loop-check name and its `svc.cluster.local` search-walk forms to the node's
  resolver (gke 19, 23, 30, 32, 33 and served 22). The egress sink no longer asks the cluster's DNS
  about a name already under `cluster.local`, which multiplied those lines. The kind egress check
  fails a run on any such lookup (`LOCALNAME`).
- `cloudburrow cloud move` copies two to three times faster (#2858). The helper containers that
  read and write a moved volume, and the one that compresses an image on a direct copy, also
  wrote everything they streamed into Docker's json-file log, line by line: that was the move's
  bottleneck (about 14 MiB/s on CI's runners, which timed out both remotehosts walk-throughs in
  main run 49135698956). They now run with `--log-driver none`. A direct copy also no longer
  gzips an image saved from Docker's containerd image store (a VM's Docker 29), whose layers
  are compressed already. On a loaded Mac a kind node image with a 1 GiB volume moved from one
  stand-in host to another in 29 to 34 s, not 78 to 110 s, and from this machine to a host in
  30 to 33 s, not 46 to 55 s (`TestStandInMoveSpeed`, run by hand with
  `CLOUDBURROW_TEST_MOVE_SPEED_IMAGE`).
- CI: every packet the kind nodes' egress block refuses now says what sent it (#2756). A packet from
  the node's own address names the process holding its source port (`process kubelet[812]`, or
  `process outside the node` for Docker's resolver), an ICMP error names the packet it answers and the
  kernel, and a Kubernetes Engine node's IPv6 address is `the node`, not `pod ?`. The ~1,024 refused
  port unreachables to 127.0.0.11 every 4 s in some parts (main run 49123174743) were a DNS loop: the
  sink relayed a single-label name to Docker's resolver, which forwarded it to the host's upstream
  server, which the block sent back to the sink. The sink now relays only queries sent to the node's
  resolver; one sent elsewhere is logged (`dns NAME type T to ADDR:53`, GOOGLE for Google's servers)
  and answered NXDOMAIN. The node's IPv6 subnet of the kind network is let by, as its IPv4 subnet is.
- CI (main run 49123174743): the localai, localaispeech and alloydbai parts no longer fetch
  whisper.cpp's model from Hugging Face, whose 429 failed `TestSpeechV1Channels2131LongRunning` and
  `TestBigQueryMLTranscribeLongMP3`: it is pinned in dependencies.json (`localai.whisperModel`, held
  to internal/localai's pin by `TestWhisperPinMatchesDependencies`), fetched once with the
  generation model by `scripts/localai-models.sh`, cached keyed by both pins, and copied into the
  instance's models directory, where the instance verifies it and fetches nothing. A compat part
  whose instance's start leaves its compat tests less than their planned time now fails before
  them as "setup ran long", naming setup and `up`, instead of a timeout that blamed the test it
  stopped (run 4/22's `TestWorkbenchJupyterLab`, 54 s into its planned 196, after a 291 s setup and
  a 4m40s `up`). The BYOC walk-through keeps 60 s, not 90, for its checks and cleanup (they take
  about 24 s): `TestByocWalkThroughMovesAcrossClouds`' move to the Azure VM, which ran normally,
  finished 4 s past its deadline; its planned time is 440 s (416).
- Kubernetes Engine: a new Standard cluster is RUNNING only once kube-dns (CoreDNS) and kind's
  local-path provisioner have left its control plane node for its nodes. Since #2575 the control
  plane node takes a pod range outside the cluster's, as GKE's control plane takes none, and its
  old kube-dns pods kept serving, with an address of that range (10.111.255.2), while the new ones
  started on the nodes; on GKE a RUNNING cluster's kube-dns pods all have addresses of its pod range
  (TestGKEServicesAndPodRanges2546, main run 49123174743). The wait is bounded at three minutes, for
  a cluster whose nodes cannot take them, whose kube-dns then stays Pending as on GKE.
- Compat: TestAppHubMultiRegional reads a MULTI_REGIONAL scope back over REST too: since the App Hub
  client bump to v1.5.0 (#2711), which names `Scope_MULTI_REGIONAL`, the REST client no longer
  discards it. TestMemorystoreValkeyInstance starts a new cluster client from the discovery endpoint
  after a node type change, which replaces every node (#2750), and checks that endpoint stays the
  same, as #2803 did for TestMemorystoreRedisCluster.
- GKE: pods of a cluster with Cloud DNS (cluster or VPC scope) resolve names again. The metadata
  server's hold on each node, which Kubernetes Engine nodes gained with the Google API relay (#2689),
  refused every new connection to 169.254.169.254 but the metadata server's port 80, so the node's
  DNS server at that address, the pods' resolver, never answered (lookups timed out or were
  refused). DNS to the address (port 53, UDP and TCP) now passes, as Google's metadata server
  answers DNS there; the address stays on the node, so such a query never leaves it.
- CI's 15-minute job check (`scripts/ci-job-durations.sh`, in `ci-green` and the other workflows'
  durations jobs) no longer fails a green run on GitHub's rate limit: it waits until the limit
  resets, within 240 s (360 in `ci-green`), asking only the refused page again, and when that
  runs out fails with "15-minute check not run" rather than pass unchecked. The trend check, the
  release scripts' API calls (`require-ci-green.sh`, `scheduled-release.sh`), `bounded.sh`'s `gh`
  calls (release view and download, the main-broken issue) and
  `fetch-artifact.sh` share the same handling, `.github/scripts/gh-api.sh` (#2816).
- The rest of CI's GitHub API calls that could fail a run on GitHub's rate limit wait it out
  too, through `bounded.sh` (#2816): the Report red runs jobs' issue calls, the action
  self-test's job and log reads, the release's attestation check, promotion and tap download,
  the scheduled release's tag, `scripts/spanner-emulator-fetch.sh` (every CI build) and
  `scripts/osv-mirror.sh`; and `tools/depcheck`, the Dependencies nightly, waits a refusal out
  within `-rate-wait` (5 minutes). The coverage jobs keep `actions/download-artifact` for the
  parts' logs, which spends none of the API limit. A `gh` "release
  not found" (or other "not found") while `gh api rate_limit` gives a resource as spent is taken
  for the rate limit, not an answer: main run 49109352314's build jobs failed in
  `spanner-emulator-fetch.sh` on a release that was there.
- No Cloud SQL or AlloyDB Go connector dialer in the repository exports built-in telemetry to
  Google any more. Since cloudsqlconn v1.27.2 (#2711) a dialer sends its built-in metrics to
  `monitoring.googleapis.com` unless told not to, and a host run of `internal/service/sqladmin`'s
  unit tests sent one `CreateServiceTimeSeries` call there (with the tests' placeholder token, no
  credentials; Google refused it). Every `cloudsqlconn` dialer, through `NewDialer` or a driver's
  `RegisterDriver`, now passes `cloudsqlconn.WithBuiltInMetrics(false)` (the compat suite's
  `connectorOptions` helpers carry it), and every `alloydbconn` dialer keeps
  `WithOptOutOfBuiltInTelemetry()` with its HTTP client. Every Cloud Storage JSON client
  (`storage.NewClient`) passes `storage.WithDisabledClientMetrics()` too, so a shell's
  `GCP_STORAGE_GO_ENABLE_OTEL_METRICS` cannot turn its export on. test/repo's
  `TestSQLConnectorsOptOutOfTelemetry` fails on a connector dialer without its opt-out, following
  options through helpers, local variables and pass-through wrappers, and
  `TestOfficialClientsGoThroughLocalclient` now covers `storage.NewClient` and files not yet
  committed.
- The AlloyDB Auth Proxy in `TestAlloyDBConnectorsSendRealSQL` no longer tries
  `monitoring.googleapis.com`. Its v1.18.0 release binary does even with
  `--disable-built-in-telemetry` (main run 49135698956, stopped in the no-egress container): its
  alloydbconn v1.20.0 opens a Cloud Monitoring gRPC client whatever its options. The test image
  now builds the proxy from a pinned commit of its main branch (b6febc47bb98, checked against the
  Go checksum database), which requires alloydbconn v1.21.0, which creates that client only when
  telemetry is on, until a proxy release ships it (#2855); and the test fails on any attempt at Google's telemetry instead of logging it. The Java
  probe sets `alloydbEnableBuiltinTelemetry=false`. test/repo's
  `TestAuthProxiesAndConnectorsOptOutOfTelemetry` fails on an AlloyDB Auth Proxy run without
  `--disable-built-in-telemetry`, and on a pin bump that turns built-in telemetry on (the Cloud SQL
  Auth Proxy from v2.27.0, the AlloyDB Python connector from 1.16.0, the Java connector from
  1.5.0) until each run carries its opt-out. The Cloud SQL Auth Proxy v2.19.0 that Cloud Run's
  Cloud SQL volumes and the tests run has no built-in metrics.
- The CI kind egress block (`test/tools/kindblock`) now names a UDP datagram's original
  destination, from the node's conntrack table, as it does a TCP connection's, and fails the run on
  one to a Google address (QUIC to 142.250.0.0/15, or a datagram that is no query to 8.8.8.8:53),
  which it had counted only as blocked. A lookup that ends a search walk at one of the cluster's
  own names (Knative's `net-kourier-controller.knative-serving`) is answered by asking the cluster's
  DNS, so it no longer shows as a blocked line when the Service is only moments old (#2726).
- CI: remotehosts' walk-through parts (2/6 to 4/6) ran out of time in every main run since their
  phases took their images from the shared offline cache (#2641): the cache holds the console
  terminal's image, which `up` imports into the instance's node in the background, so each move
  carried about 4 GB more and the first took 4.5 to 7.5 minutes instead of 3. The walk-through
  instance's cache now leaves that image out (the walk-through never opens the terminal), as for a
  user who never prefetched it. Each phase's test timeout is now taken once its instance is up, so a
  move still running fails the test with the steps it reached before the job's deadline, and the
  test logs each move step with its time as it happens.
- `cloudburrow prefetch` stores Cloud SQL's and AlloyDB's managed connection pooler (PgBouncer) with the
  instance's own images, and `up` imports it into the nodes before anything starts, rather than as an
  on-demand image of the `postgres` group: a pooled instance of the default version runs it too. Behind
  CI's egress block a pooled instance's node otherwise had to wait for the run's node-images-postgres
  artifact (every other PostgreSQL version's server), whose download the GitHub API refused (403) in main run 49089741994,
  so TestCloudSQLManagedConnectionPooling's instance never started (ImagePullBackOff).
- Cloud Run: a Direct VPC egress or connector gateway under `ALL_TRAFFIC` now names each prefix its
  network's routes carry (an on-premises site's public-looking LAN learned over a VPN tunnel among
  them) in the nodes' routing table, beside its default route. The CI kind egress block lets a pod
  reach such a prefix through its gateway pod (never the default route, a Google range or the
  metadata server), and a test lists its own site host (`to ADDR FROM UNTIL` in the block's
  expected file), so the #2443 hybrid tests' probes of 11.0.73.10 and 11.0.74.10 show as EXPECTED,
  not BLOCKED (#2787).
- CI: the compat tests' own images (`test/compat/testdata/` `sqlpscconnectors`, Google's Java,
  Python and Node.js Cloud SQL connectors; `alloydbconnectors`; `egress`; `envdns`) are built once
  a run by a `test-images` job, in `ci.yml` and in `nightly-sql-ephemeral.yml`, and loaded by the
  compat parts that run a test of one, rather than built inside each of those tests: 34 s to 1m44s
  of a part, and in main run 49089741994's sqlreplicas 2/21 a stall after pip's downloads until the
  build's 6 minutes. A failed build fails the run, a part without its image fails naming it, and in
  CI a test never builds one. Every image's packages install from lockfiles with hashes:
  `requirements.txt` with `pip --require-hashes`, `package-lock.json` with `npm ci`, and Maven's jars
  and POMs checked by Maven 3.9's trusted checksums against `maven-checksums.sha256`
  (`test-image.sh maven-lock` regenerates it). The tests' planned times are the tests alone (#2806).
- CI: a compat part's setup no longer runs out of its 10 minutes on one slow download (main run
  49089741994's memorystore 13/17 and sqlreplicas 1/21). `fetch-artifact.sh` fetches 32 MB chunks
  that its 16 streams take in turn, requests a chunk again once it has been on its way 20 s with
  nothing left to take, and puts the chunks and zip together in memory when there is room, so the
  disk writes each artifact once, not three times. The memorystore, sql, sqlreplicas, alloydb and
  alloydbmetrics parts download Compute Engine's VM images (about 940 MB) only when one of their
  tests boots a VM. Its GitHub API calls wait out the rate limit (`Retry-After`,
  `X-RateLimit-Reset`) instead of failing after four tries in 15 s, and the parts fetch the VM
  images by name rather than paging through the run's whole artifact list.
- Cloud Run Cloud Storage volumes: workloads in different projects that mount the same bucket with
  the same options no longer share one Cloud Storage FUSE mounter. The shared mounter filed every
  gcsfuse span under whichever project created it. Each project now gets its own mounter, node
  directory and service claim, as each Cloud Run instance runs its own gcsfuse on Google Cloud, so
  each service's gcsfuse spans land in that service's own project. A mounter an earlier version
  shared stays in place for the workloads that use it, until they are updated or deleted (#2677).
- Cloud Run Cloud Storage volumes: the `stackdriver-export-interval` mount option (and gcsfuse's
  `cloud-metrics-export-interval-secs`) now writes gcsfuse's metrics, such as
  `custom.googleapis.com/gcsfuse/fs/ops_count`, to the instance's Cloud Monitoring, in the
  workload's own project. Before, gcsfuse's exporter could dial Google's Cloud Monitoring. Without
  Cloud Trace's relay the option is accepted but exports nothing, and the OTLP endpoint options
  (`experimental-otel-metrics-endpoint`, `experimental-otel-logging-endpoint`), which could name
  any host, are refused. Existing mounters are replaced (#2798).

- Cloud SQL: an instance on an older maintenance version (`POSTGRES_17_10.R20260707.00_00`,
  `POSTGRES_16_14.R20260708.00_00`, `POSTGRES_18_4.R20260707.00_00`, MySQL 8.4's earlier build) runs
  that release's server again, so its `databaseInstalledVersion` is the release's minor version
  (`POSTGRES_17_10`), as Google's is. Since every PostgreSQL 12+ and MySQL 8.0.36+ server runs
  `google_ml_integration`'s image (#2556, #2732), that image was always built from the version's
  newest release, and an instance put on an older one kept running the newest minor; the image is
  now built over the instance's own release (#2432, #2416).
- An image imported into a kind node from the offline cache (`up`'s on-demand images, #2696) is
  copied into a file of its own import, not one named for the image alone: two imports of the same
  image into one node at once, such as a new Kubernetes Engine node's kube-proxy and CoreDNS, could
  remove each other's copy and fail with "no such file or directory". The test harness's egress
  block now also lets a Kubernetes Engine node reach the prefixes its VPC routes (a VPN or
  Interconnect site's LAN), and CI's compat parts store in their instance cache only the on-demand
  images no other artifact brings them, and load Compute Engine's VM images rather than build them.
- Compute Engine's `rocky-linux-9` image installs Rocky Linux's packages from one fixed minor
  release (9.9, the base image's) on dl.rockylinux.org, falling back to its vault once that release
  is superseded, rather than through the mirror list, whose mirror could serve a few kB/s and run
  the build past every attempt; the build stops, naming the fix, if the base is another release.
  `cloudburrow prefetch` now loads a VM image saved under `CLOUDBURROW_VM_IMAGES` instead of
  building it again (part of #2620).
- Kubernetes Engine: a node pool's node joins only once the controller manager's bootstrap signer
  has signed `kube-public/cluster-info` with the node's bootstrap token. The signer signs only on
  an event and does not retry a failed update, so a missed one left the token unsigned, and
  `kubeadm join` polled for 5 minutes and failed ("could not find a JWS signature in the
  cluster-info ConfigMap"), leaving a new 1.35 cluster in ERROR. The node now waits for the
  signature, touches the token's Secret while it is missing, and after 90 s fails with the
  controller manager's last log lines. The browser tests' `gkeIdle` now stops on a cluster in
  ERROR and names its failed operation, instead of waiting out its time (part of #2620).
- `cloudburrow prefetch` no longer fails on an arm64 Docker (Apple silicon) when Cloud SQL for
  MySQL is enabled (#2768). The default `mysql` on-demand group's MySQL 5.6 and 5.7 servers and
  XtraBackup 2.4 are published for linux/amd64 only, and prefetch refused their archives as the
  wrong platform and stopped. It now stores them for linux/amd64 under `images/linux-amd64/`, and
  `up` imports them into the node for that platform, which runs them through Docker Desktop's
  x86-64 emulation as it does when it pulls them, so an offline MySQL 5.6 or 5.7 instance works on
  arm64. An on-demand node image prefetch still cannot store is left out with a one-line message
  naming it, and the rest of the plan is stored.
- Dataflow's Google-provided templates no longer fail to build when Maven Central answers the
  Artifact Registry wagon as missing (#2254, #2276). The release's `.mvn/extensions.xml` loads
  only that wagon, which only publishing to Artifact Registry uses, so the build now removes it
  before Maven runs. A Maven attempt that follows a failed one now adds `-U`, so a miss Maven
  recorded in its local repository is asked for again.
- CI: the Cloud SQL ephemeral nightly's parts no longer run out of time behind the egress block
  (#2254, #2276). A new `instance-images` job prefetches each shard's images once a run (as in
  `ci.yml`), and every sql, spark and dataflow part restores its shard's copy. The tools image
  now builds while the instance starts. The sql parts get the shard's `UP_FLAGS`, so
  `TestAlloyDBCMEK`'s cluster restarts within the part. Every spark part prefetches before any
  `up`, including one with only browser tests. A spark part keeps its instance running for the
  browser step. The Spark 3.5 image reaches a Kubernetes Engine node through a new
  `dataprocgke` on-demand image group, for the Dataproc on GKE tests. `TestBigQuerySparkProcedureContainerImage`
  now pulls its base image through the local Docker, and `TestAlloyDBCMEK`'s mount check has its
  own deadline. The spark shard now has 31 parts, timed by the branch nightly's durations.

- CI: the egress check now names every packet the kind nodes' filter table refuses (#2756). It
  printed only `EGRESS refused N packets (the filter table: no sink saw them)`, in 25 jobs of main
  run 49052439799, with no destination or sender. An NFLOG rule before each refusal now copies
  the packet's headers to the node's sink, which logs its protocol and destination; the watch adds
  the pod, namespace and container that sent it, and the name the sink's DNS relay answered for
  the address, if any: `BLOCKED ... EGRESS refused-tcp 44.208.254.194:443 packets 2 pod
  default/p container c from 10.244.0.5`. A refusal of a Google address, or of a Google name's,
  is a GOOGLE line and fails the job. The rules' counters still report any refusal no line named.
- Pods no longer look up `metadata.google.internal` while `up` starts a new cluster (#2641). `up`
  rewrites CoreDNS's Corefile so that name resolves to the instance's metadata server, then
  restarts CoreDNS. It went on to install the components at once. CoreDNS's Deployment was still
  Available, but its old pods were still answering, and they forward the name upstream. On main
  run 49052439799, managedkafka 7/11, a component's first pod asked one of them, and the egress
  block refused 2 lookups of Google's name. `up` now waits for the restart to roll out
  (`kubectl rollout status`, at most 3 minutes) before it installs anything.
- CI: a nightly spark part with only console tests now prefetches its instance's images (#2641).
  The compat step prefetched only for parts with compat tests or steps; it now prefetches for
  every part. The browser step starts the instance itself and prefetches nothing. On nightly run 49036253171, spark 28/30's node pulled
  gcloud's image from gcr.io behind the egress block: 798 Google lookups, and Pub/Sub never became
  ready. `test/repo` now runs every workflow's egress-check step with a check that fails, and
  requires the step to fail too, so a `| tee` without `pipefail` cannot hide an attempt again.
- Dependencies (#2625): `golang.org/x/sys` 0.51.0, `golang.org/x/image` 0.49.0,
  `github.com/jackc/pgx/v5` 5.13.0 and `github.com/apache/arrow-go/v18` 18.9.0 (with their
  indirect updates), and `actions/setup-go` 7.1.0 in every workflow and composite action, the
  updates Dependabot had open. No module was added; the CLI's linked modules all still carry a
  permissive licence (`go run ./tools/clilicences -check`). The README's coverage total now
  matches the coverage pages (3,708 of 4,009 methods Verified across 80 API surfaces; it had
  kept v0.6.0's numbers), and a test keeps it so.
- Dependencies (#2762): the Google Go SDK group Dependabot had open (#2711, 36 modules, among
  them `cloud.google.com/go/bigtable` 1.59.0, `storage` 1.71.0, `firestore` 1.29.2, `pubsub/v2`
  2.9.0, `dataform` 1.10.0 and `google.golang.org/api` 0.317.0), and `firebase` 13.4.0 in the Node
  compatibility suite (#2166). What the new clients changed is served: Bigtable 1.59.0 reads only
  `session_diversion_configuration` and sends `CheckAndMutateRow` and `ReadModifyWriteRow` through
  sessions too, which the front now answers and serves; Secure Source Manager webhooks'
  `serviceAccountAuth` can be turned off again by an update (1.14.0 made it a field of its own);
  Cloud Storage ignores the new output-only `zonalAvailabilityInfo` in a request body instead of
  refusing it; Dataform v1beta1 keeps `lineage_emission_mode` and reports
  `effective_lineage_emission_mode`, serves `CreateWorkspaceLongRunning`, and refuses a property
  graph at compilation rather than dropping it. The APIs' new Developer Connect pull request and
  commit methods, Network Connectivity gateway advertised routes and Observability reports answer
  501 (the reports had answered 404).
- CI: the CLI integration run's `TestStopKeepsSharedImageAnotherInstanceUses` (#2597) no longer
  hangs its shard (#2727). Its first on-premises site builds the routers' image from Compute
  Engine's debian-12 VM image. A fresh runner had to build that image from nothing, which
  `ci.yml` allows 12.5 minutes for, inside a shard whose four tests had 12 minutes in all. Main
  run 49052439730 timed out with the build still running. The test now runs alone in a third
  shard. That shard loads the debian-12 image (`CLOUDBURROW_VM_IMAGES`) from a new `vm-image`
  job, which restores the tar `ci.yml`'s `vm-images` job saves on main. A site that never runs
  now fails before the binary's timeout, with its last status and the tail of the instance's
  `up.log`.
- Cloud SQL for MySQL: a MySQL 8.0 or 8.4 read replica keeps replicating after `instances.restart`
  of the replica or of its primary, as Cloud SQL's does (#2737). A restarted replica had its
  replication threads stopped, with no error in `SHOW REPLICA STATUS`, and no new write reached
  it: MySQL names the relay log after the host, which is the pod and changes at each restart, so
  the restarted server could not find the relay log its metadata named ("Could not find target log
  file mentioned in applier metadata", in the error log only). Every MySQL server of a created
  instance now runs with a fixed relay log name (`relay-bin`, as 5.7 and 5.6 servers already did)
  and `relay_log_recovery`, so a replica, a high-availability standby or a former primary
  resumes after a restart. A replica already stuck this way resumes at its first start on this
  version.
- AlloyDB: a server logging far more than usual (`alloydb.enable_auto_explain` with
  `auto_explain.log_min_duration` 0 logs a 1 MB plan for each INSERT of `CREATE EXTENSION
  postgis_tiger_geocoder`, 13 GB a minute) no longer holds its later log lines back for hours or
  fails to write them (#2659). A `postgres.log` line over Cloud Logging's 256 KiB entry limit is
  truncated to fit, as Google's agents truncate an over-limit text entry, instead of being refused
  with InvalidArgument; a record of any length no longer stops the log's reading; the collector
  reads up to 32 MiB of each file every 5 seconds and, more than 256 MiB behind on one, reads on
  from its last 32 MiB; and the disk a server's csvlog files take is kept to about 1 GiB, by
  freeing the bytes the collector has read, oldest first, checked every second, so no unread line is lost to it.
- Compute Engine: a VM that was running or suspended with a disk encrypted with a Cloud KMS key or a
  customer-supplied key now comes back with its disks after `cloudburrow stop` and `up`, or after a
  crash. Before, nothing opened its encrypted disks again, so the guest found an empty directory where
  each disk should be. `up` now handles the restart as Compute Engine handles a host event. A VM whose
  guest still runs with its disks open, because only the CloudBurrow process was killed, is left
  running. Any other VM is restarted with its disks opened again, recorded as a
  `compute.instances.automaticRestart` operation. The keys come from Cloud KMS, or, for a
  customer-supplied key, from the wrapped copy kept while a VM with automatic restart runs, as
  Google keeps one. When a key is not available, the VM is left `TERMINATED` with its disks sealed,
  recorded as a `compute.instances.hostError` operation: a Cloud KMS key version that is disabled or
  scheduled for destruction, Cloud KMS not served, or a customer-supplied key on a VM whose
  `scheduling.automaticRestart` is off. Starting it then needs the key again, through
  `instances.startWithEncryptionKey` or an enabled key version (#2572).
- Compute Engine: a running VM is reachable again after `cloudburrow stop` and `up`, or after a
  crash, whatever its disks. Before, only a VM whose encrypted disks `up` reopened got its SSH tunnel
  back (#2572); any other running VM had no `cloudburrowSshAddress`, so `gcloud compute ssh` and the
  console's SSH button could not reach it until it was stopped and started. `up` now takes back every
  running or suspended VM whose guest still runs, waiting for its node to start again, and starts its
  SSH tunnel, as a running VM stays reachable on Google after a host event. A suspended VM is frozen
  again, and its tunnel starts when it is resumed. A load balancer's or forwarding rule's route to a
  VM's port starts again on its first connection. A VM whose guest is gone is restarted as a
  `compute.instances.automaticRestart` operation, or, with `scheduling.automaticRestart` off, left
  `TERMINATED` as a `compute.instances.hostError` operation (#2679).
- Kubernetes Engine: a LoadBalancer Service whose load balancer sync failed with a user error
  (such as an address no longer reserved after a network tier change) is left alone until its
  next enqueue, as ingress-gce's L4 controllers forget it (`skipUserError`): an update their
  handlers take, or the informer's 10-minute resync. It was synced again every 3 s, so a tier
  change, for one, was made at the next pass. A sync that fails with another error is retried
  only when its work queue's backoff (5 ms doubled, at most 1000 s) is due; a skipped Service's
  resources stay as its last sync left them, its network endpoint groups still following the
  nodes. An empty or invalid `service.beta.kubernetes.io/load-balancer-source-ranges`
  annotation, or an invalid `loadBalancerSourceRanges` entry, is now the user's error, as
  ingress-gce parses them; it was taken as no ranges (#2587).
- AlloyDB: an AlloyDB Omni server (the end-user opt-in) is no longer started without CloudBurrow's
  model relay. When the relay's Service was not published yet, Omni started with no relay, so its
  `google_ml_integration` model calls failed, with nothing pinning Google's names to a local
  address. Its start now waits for the relay (at most two minutes, picking up a relay published or
  started again meanwhile) and otherwise fails with an error naming the relay; the key file's other
  Google hosts are pinned to the relay too (#2681).
- `cloudburrow prefetch` now stores Managed Service for Apache Kafka's broker image (the pinned
  `apache/kafka`), so `up --offline --services managedkafka`, or an instance whose nodes cannot
  reach a registry, starts a cluster's brokers. Before, every cluster's nodes pulled the image
  from Docker Hub and the cluster never became ready offline. The first Managed Kafka Connect
  cluster's image build loads the same image into Docker from the cache instead of pulling it.
  Prefetch also stores every Memorystore Redis and Valkey version's server image (before, only the
  previous maintenance releases'). New tests fail when a runtime image is in neither the offline
  plan nor an exemption list, which names its follow-up (#2696) (#2695).
- Kubernetes Engine: recording a Service's load balancer Event no longer waits for its write
  (#2542). While a cluster's API server could not be reached, kubectl took up to about 20 seconds
  to give up on each Event, and the Service watch and the load balancer loop waited for it, so
  the Events recorded meanwhile carried late times. Events are now queued as client-go's recorder
  queues them and written in order on their recorder's own queue, retried as before. A compat
  test now cuts the host off a cluster's API server and checks that the Events made during the
  outage are written once it answers, in order, each once, with the times they were made.
- AlloyDB: when one `postgres.log` file is far behind on a slow or busy host, the newer files, which
  hold the latest lines, are still read in the same 5-second pass (#2659). Each pass now reads a
  chunk of every file behind in turn, newest file first, instead of giving the oldest file its share
  first, where one slow read could take the whole pass. Lines are still sent to Cloud Logging in the
  order the server wrote them.
- AlloyDB AI: the node/mlintegration counts (model calls, errors, prediction function calls,
  auto embeddings' `incremental_bulk_embedding_call_count` and `refresh_bulk_embedding_call_count`,
  proxy model rows and token savings, redirections to the LLM) now include the calls made before
  Cloud Monitoring's first AlloyDB sample, a minute after the instance starts. That sample had
  taken the model gateway's counts as a baseline, so on an instance whose primary started quickly
  the first `ai.initialize_embeddings` and `ai.refresh_embeddings` calls were never counted.
  pgAudit's `node/database/logging/audit/processed_bytes_count` and `processed_entries_count`
  likewise now include the records processed before that first sample (#2697).
- AlloyDB query insights: a new instance's first minute of queries now appears in its insights
  metrics (the aggregate, per-query and per-tag latencies, execution, IO and lock time, rows and
  blocks, and the instance's wait events). The collector's first reading of a server had been
  taken as a baseline, so everything it counted before the next sample was never published.
  CloudBurrow's own set-up statements are still left out (#2723).
- Memorystore for Redis Cluster: over JSON, a user-registered Private Service Connect connection to
  the cluster's internal service attachment no longer carries a `port`. Google sets
  `PscConnection.port` only on Primary/Reader or Discovery endpoint connections, and the discovery
  connections keep the discovery endpoint's port. The second maintenance release's self-service
  move is now run with a client for every `redis_version` line, and
  `stateInfo.updateInfo.targetNodeType` and the user connections' ports are read back with Google's
  REST client (#2458).
- `cloudburrow prefetch` now stores the images a resource asks for, so `up --offline` can make
  them: every Cloud SQL for PostgreSQL and MySQL databaseVersion and maintenance release (with the
  managed connection pooler and XtraBackup), Kubernetes Engine's previous version (its kind node
  image and the kubeadm images of both versions) and, when asked, Model Garden's engines and an
  NVIDIA GPU node's device plugin and CUDA builds. Dataflow's Beam job server and SDK harnesses
  and Dataform's compiler image are stored too, and loaded into Docker when a job or a compilation
  first runs one. `--on-demand=GROUP,...` chooses them (`postgres`, `mysql`, `gke`, `dataflow`,
  `dataform`, `compute`, `dataproc`, `modelgarden`, `gpu`, or `all`, `default`, `none`); the
  default is every group but `dataproc`, `modelgarden` and `gpu`, for the enabled services.
  Compute Engine's public images are stored built, as a VM boots from them. `prefetch
  --dataflow-templates=MODULE,...|all` builds Google-provided Dataflow templates into the state
  directory; offline, a launch of one not built is refused at once, naming the flag.
  The opt-in `buildpacks` group stores Google's builders, their run images and the buildpacks
  lifecycle, now pinned by digest (the run image is copied into the build's registry, whose
  network namespace the build's containers share), the build registry, and the language
  runtimes the builder installs during a build (see the buildpacks entry under Developer tools). The `dataproc` group also stores Dataproc's
  downloads and the node, kernel, Jupyter and Ranger images it builds. An optional image that
  cannot be had is reported and left out instead of failing the prefetch. `up` imports none of them as it starts: a node
  image goes into the nodes just before the resource that runs it is applied (or, for any other
  pull, into the node whose containerd asks for it, as it asks), and the previous version's
  node image into Docker when a cluster or node is made at that version. Before, a non-default
  Cloud SQL version or a cluster at the previous version pulled from its registry, and offline
  never started (#2696).
- Releases: v0.16.0 was tagged but never published, because its darwin/amd64 build ran past its
  15-minute limit. A tag with no published release is now released again by the next scheduled
  run, before anything newer, and the release builds the embedded Linux storage server and logging
  agent once instead of in each of the four CLI builds (#2625). The runtime image
  `ghcr.io/cloudburrow/litert-lm` is now labelled Apache-2.0, its licence, instead of MIT;
  NOTICE says which licences its Debian base carries, and that the Spanner emulator's licence
  bundle also holds the texts of build-only tools, none of whose code it links. CHANGELOG.md now
  has a section for each release from 0.8.0 to 0.16.0.
- Console: the list filter's property menu is a listbox again, as Google Cloud console's is. Its
  options are reached with the arrow keys while it is open and are never Tab stops, and the menu
  closes as soon as focus leaves the filter box. Tab from the box had moved into the menu, which
  then closed under the option it had focused: focus was left on a hidden option, or dropped to
  the top of the page (main run 47796761772, the Alerting summary's keyboard audit). Escape in the
  menu now puts focus back in the box without opening the menu again, and ArrowDown opens it. The
  search bar's suggestions are no longer Tab stops either.
- `cloudburrow stop --name <name>` and `delete --name <name>` without the `--state-dir` the
  instance's `up` was started with now find that `up` and stop it with the cluster. They stopped
  only the kind cluster and reported success, leaving the detached `up` running (logging
  connection errors, and making the next `up` refuse with "instance is already running"). Each
  running `up` records its state directory in `~/.cloudburrow/.running/<name>.json`; given
  another `--state-dir` than the running `up`'s, or with an `up` from an older CloudBurrow
  running elsewhere, they refuse, naming its state directory, and stop nothing (#2576).
- `cloudburrow stop` or `delete` of one instance no longer removes a shared image another
  instance on the machine still uses, such as the on-premises sites' routers'
  `cloudburrow-onprem:<hash>`, which carries the label of the instance that built it first: each
  instance that builds or reuses a shared image (storage, BigQuery, Spanner, Compute Engine VM,
  on-premises router, Filestore, AlloyDB and Cloud SQL extension, Dataflow and Dataproc images)
  references it with the tag `cloudburrow.local/ref/<instance>:<image ID>`, and stop and delete
  remove an image only when no other instance references it, and never one the running instance
  that built it may use. A running instance whose cached image is gone builds it again, rather
  than failing every new on-premises site with "Unable to find image" until a restart (#2597).
- CI: a stalled download no longer hangs a job silently until its time limit. Main's run
  47796761772 lost a compat part that way: an API call in `.github/scripts/fetch-artifact.sh`
  retried but had no time limit, and printed nothing for 8 minutes until the job's 15 were gone.
  Every network call in CI's scripts, composite actions and workflow steps now has a bound on a
  stall and on its whole time, retries a bounded number of times, prints its progress every 30 s,
  and on giving up fails with an `::error` naming what it was fetching and why. A compat part's
  setup gives up 10 minutes in, leaving time for "Check the time setup left" to name the slow
  downloads. `test/repo/networkbounds_test.go` fails on an unbounded `curl`, `gh`, `docker pull`
  or `git fetch` in those files (docs/ci.md, "Bounded network calls").
- Cloud Run Cloud Storage volumes: Cloud Storage FUSE's traces now go to the instance's Cloud
  Trace, in the workload's project, as on Google Cloud they go to Cloud Trace
  (`trace-sampling-ratio` mount option) (#2620). gcsfuse sets up Google's Cloud Trace exporter
  every time it starts, even when it samples nothing. Since pods can reach the metadata server at
  169.254.169.254 (#2641), the exporter finds a project, so every mount's pod looked up
  `cloudtrace.googleapis.com` and dialed it on port 443. Cloud Trace now serves a relay at
  Google's names (`cloudtrace.googleapis.com`, `telemetry.googleapis.com`), published to the
  cluster at port 443. A mount's pod resolves those names to the relay, trusts only the relay's CA
  (kept in the instance's directory and limited to those names), and is given the workload's
  project. The pod no longer looks up or dials Google. Without Cloud Trace, gcsfuse's exporter
  writes to its own log, and a mount option can no longer name Google's exporter.
  A mount's pod made by an older version, which an instance keeps across a stop, is replaced when
  the instance starts, and when a workload that mounts the bucket is written. Its pod now carries
  a spec version (`cloudburrow.dev/gcsfuse-spec`). After a stop, the start's pass waits for the
  kind node's Kubernetes API to answer again, rather than giving up on its first refused list
  and leaving the older pod running. The pass runs in the background and never delays an
  instance's readiness. At start, Cloud Trace's relay may not be
  published yet: the older pod is stopped at once, and its replacement waits for the relay (up to
  3 minutes), so that it exports to the relay from its start rather than to its log. The old pod is deleted (gcsfuse writes what it
  holds to the bucket as it stops), its dead mount is unmounted from the kind node, and a pod of
  the current spec mounts the bucket at the same node directory. The workloads' pods that mount
  it are then started again by their controllers on the new mount. This also fixes a mount made
  again under the name of an earlier removed pod, whose dead mount the kubelet refused
  (`CreateContainerError`).
- The metadata server answers `instance/hostname`, a Compute Engine instance's internal DNS name
  (`cloudburrow-local.us-central1-a.c.PROJECT.internal`). OpenTelemetry's GCP resource detector
  reads it, and without it failed the whole resource. Cloud Storage FUSE then turned its tracing
  off (`error detecting resource: ... "instance/hostname" not defined`), so none of its spans were
  exported anywhere (#2620).
- Releases build with Go 1.27.5, which fixes GO-2026-7052, -7051, -7049, -7039, -7038 and -7037
  (`net/http`, HTTP/2, `mime/multipart`, `encoding/json`), and CloudBurrow now uses
  `golang.org/x/net` v0.64.0 (GO-2026-7052, -7051) and `github.com/beevik/etree` v1.7.1, the SAML
  exchange's XML tree (GO-2026-6817). Builds with Go 1.26 should use 1.26.12 or later (#2620).
- Memorystore for Redis Cluster: changing a cluster's node type without its shard or replica count
  (`UpdateCluster` with `node_type`, or `gcloud redis clusters update --node-type`) now replaces
  the nodes, as Google's "About scaling instance capacity" describes vertical scaling: like a
  maintenance operation, with no loss of availability. The update's operation replaces every node
  shard by shard, starting each new node of the new size before removing an old one. Until every
  node runs the new size the cluster is `UPDATING`, with `stateInfo.updateInfo.targetNodeType`.
  Before, the running nodes were given the new `maxmemory` and the operation finished at once. A
  change to `REDIS_SHARED_CORE_NANO` is now refused, as Google refuses scaling a cluster down to
  that node type (#2713).
- Memorystore for Valkey: changing an instance's node type without its shard or replica count
  (`UpdateInstance` with `node_type`, or `gcloud memorystore instances update --node-type`) now
  replaces the nodes, in `CLUSTER` and `CLUSTER_DISABLED` mode, as a Redis cluster's does: shard by
  shard, replicas first, each new node of the new size started before an old one is removed, the
  keys readable and the discovery (or primary and reader) endpoint unchanged throughout. Until
  every node runs the new size the instance is `UPDATING`, with
  `state_info.update_info.target_node_type`. Before, the running nodes were given the new
  `maxmemory` and the operation finished at once. Google's documented refusals are now enforced: a
  change to `SHARED_CORE_NANO`, a smaller node type that cannot hold the data (naming a recommended
  node type), and a `maxclients` engine config above the node type's max client connections (also
  at create) (#2750).
- Memorystore for Redis Cluster and Memorystore for Valkey: each node type now has the defaults
  and limits of Google's node specification. A node's `maxmemory` is its node type's default
  writable keyspace (for example 5.2 GB of a 6.5 GB `standard-small` node; it was the whole 6.5
  GB), and `maxclients` and `maxmemory-clients` default to the node type's (16,000 and 7% for
  `standard-small`; they were Valkey's 10,000 and 0). A node type change moves the settings the
  user has not set to the new node type's defaults, as Google's does. `maxmemory` is now a config
  of both (up to the node type's total capacity), `maxclients` is limited to the node type's
  maximum and `maxmemory-clients` to a percentage, at create, on a configs update and on a node
  type change. A Redis cluster now refuses what a Valkey instance does: a node type that cannot
  hold the data (`FAILED_PRECONDITION`, naming a recommended node type) or does not accept the
  configs (`INVALID_ARGUMENT`); and both refuse a scale-down while a key is 128 MB or more.
  Removing `maxclients` from a Redis cluster's `redis_configs` no longer fails (#2751).
- Memorystore for Redis Cluster and Memorystore for Valkey (`CLUSTER` mode): the discovery endpoint
  now keeps its address and port for the cluster's whole life, as Google's does ("remains unchanged
  throughout the lifecycle of the cluster instance, even during maintenance"). It used to be the
  first primary's own address, so it moved whenever the nodes were replaced (a maintenance event,
  a node type or maintenance version change, a failover). A client started on the old address,
  such as a one-shard cluster with no replica, lost the cluster. It is now a listener of the
  cluster's own that passes each connection to a node serving at that moment. `CLUSTER SLOTS` and
  `CLUSTER SHARDS` through it name the current nodes, so a cluster client opened before the
  replacement still works after it. The PSC connection and the Valkey discovery connection share
  the same address. The port is kept with the cluster and bound again after CloudBurrow restarts
  (#2746).
- AlloyDB: the server log lines an instance wrote just before an update restarted it (such as a
  database flag change) or it was stopped now reach `postgres.log`, its pgAudit entries and Query
  insights. Once the instance served again, the collector read its server as a new one,
  so lines it had not read yet were lost when their minute's log file was not written after the
  restart, and the lines in a file written after it were sent to Cloud Logging twice. The
  collector now carries on from where it stopped reading. It also no longer guesses which
  auto_explain logs Query insights' plans when the server does not answer that question in time.
  A wrong guess left the user's own auto_explain plans out of `postgres.log`.
- The offline image cache (`cloudburrow prefetch`, `up`, `up --offline`) is now kept per
  architecture (#2641). Before, it was keyed by image reference alone. A cache prefetched where
  Docker was arm64 was reused as-is on an amd64 host, and the reverse: a state directory copied
  between machines, or a bring-your-own-cloud host of the other architecture. `up` then loaded
  images that could not run there. Images are now stored under `cache/images/linux-<arch>/`, and
  each archive is checked for that platform before it is stored. An image Docker holds for
  another platform is pulled again for the right one. `up --offline` refuses an image the cache
  holds only for another architecture and names that architecture. An existing cache is migrated
  in place the first time `prefetch`, `up` or `doctor` runs: each archive is moved under the
  platform its image config names, and nothing is re-downloaded for that platform. An archive
  of another architecture is kept for a Docker of that architecture and is not used here.
- `cloudburrow delete` now removes the node's `/var` volume of an instance that was moved between
  compute hosts and back (#2641). A move recreates the node with a copy of that volume, mounted
  by name, and kind's delete (`docker rm -v`) removes only a node's anonymous volumes. So each
  such instance left 3 to 7 GB of images, logs and cluster state on the Docker it last ran on.
  `stop` keeps the volume as before, with the stopped node.
- Moving an instance between compute hosts no longer briefly shows its helper containers as nodes
  of the instance's kind cluster (#2641). The tar and compression helpers run from the committed
  node image, which keeps the node's kind labels, so `kind get nodes` listed them while they ran,
  and so did the move's own listing of the instance's nodes. They now run with those labels empty.

## [0.16.0] - 2026-12-09

### Compute and networking

- Compute Engine: a regional EXTERNAL backend service (a regional external passthrough Network
  Load Balancer's) takes a network edge security policy (`CLOUD_ARMOR_NETWORK`) as Google's does,
  and refuses a backend (`CLOUD_ARMOR`) one; other backend services still take `CLOUD_ARMOR` only.
  Inserting or patching an INTERNAL or INTERNAL_SELF_MANAGED backend service with a security
  policy is now refused, as `setSecurityPolicy` already was; the check had read the request,
  which carries no scheme, and let it through (#2623).
- Compute Engine: a security policy takes at most 8 user-defined fields, Cloud Armor's documented
  limit; a ninth is refused with 400 (#2623).
- Compute Engine: disk types report Google's default sizes and descriptions (pd-standard 500 GB,
  pd-extreme 1000 GB, the rest 100 GB; "Standard Persistent Disk" and so on, where each said
  100 GB and its own name). A disk made without a size takes its type's default, so a pd-extreme
  disk without `sizeGb` is no longer refused under its 500 GB minimum (#2623).

### Agent Platform

- Agent Platform v1beta1: every TensorBoard, Feature Store and RAG Engine method, the prediction
  methods (raw, direct, streaming, Explain, EmbedContent), `ComputeTokens` and `UpdateSchedule` are
  tested through the official v1beta1 Go clients; the API surface audit lists no v1beta1 method as
  missing (part of #2623).

### Developer tools

- README.md has an API support matrix, and `docs/surface/` a page for each service listing every
  method of Google's surface as tested (by an official Google SDK test that runs on CI), 501 (with
  why), licence-gated or missing. Both are generated by `go run ./tools/surface`, and CI fails when
  they are stale. A method whose only tests never run on CI is no longer counted as tested; methods
  of opt-ins whose licence only you may accept (SQL Server's Database Migration conversion
  workspaces) are listed as licence-gated (#2623).
- Every 501 answered by Compute Engine, GKE Hub, workload identity pools and Cloud SQL Admin now
  names the method it refuses (such as `compute.instances.getScreenshot`), as the other APIs'
  already did (#2623).
- Agent Platform v1beta1: `PredictionService.ChatCompletions` on a Model Garden llama.cpp endpoint
  is tested with the official Go SDK, and the v1beta1 Feature Store, Tensorboard, RAG Engine and
  `EmbedContent` tests now run on CI (#2623).
- Each release archive now carries `LICENSES-cli.txt`: the licence and notice texts of every Go
  module the CLI links and of the third-party code it embeds from `third_party/` (#2625). A
  release build fails if one of them has no licence file, or a GPL, LGPL, AGPL or SSPL licence.
  NOTICE now also names the embedded WebAssembly decoders, the copied MP3, H.264 and JPEG
  decoders, the Spanner emulator build and two more MPL-2.0 modules.

### Fixed

- AlloyDB Query insights: a query's Times called is every call the server has counted
  (`pg_stat_statements`), as Google's is the query's aggregated calls. The Queries table counted
  only the executions the collector had read from the server's log, which it reads every five
  seconds, so a query run moments before the page opened could read 1 call of 3, and calls made
  before the collector started reading the server were left out. The page now reads the log up
  to the moment it opens, and the calls the log has not given carry over to the query's row.
- Filestore v1beta1: an operation a v1beta1 call starts now names v1beta1's types (its response a
  `google.cloud.filestore.v1beta1` message, its metadata's `apiVersion` `v1beta1`); it named v1's
  (#2623).
- Agent Platform: `UpdateEndpointLongRunning` changes only `client_connection_config`, as Google
  documents; a request changing any other field is INVALID_ARGUMENT. It overwrote the display name,
  description, labels and traffic split and ignored the timeout. `UpdateEndpoint` refuses
  `client_connection_config`; `inference_timeout` must be more than 0 and at most 3600 s; and a
  prediction relayed to a Model Registry endpoint is cut off with DEADLINE_EXCEEDED after the
  endpoint's `inference_timeout` (#2623).
- BigQuery Data Transfer Service: `EnrollDataSources` and `UnenrollDataSources` with no data source
  are INVALID_ARGUMENT ("It is required to provide at least one data source id"); they were
  accepted (#2623).
- Agent Platform v1beta1: an operation a v1beta1 TensorBoard, Feature Store or RAG Engine call
  starts (creating a TensorBoard, a feature group, a corpus, an import...) now answers v1beta1's
  messages, when it returns and when it is read again; it answered v1's, and the official v1beta1
  clients' `Wait` failed with "mismatched message type" (#2623).
- Agent Platform: a prediction relayed to an endpoint whose `client_connection_config` sets no
  `inference_timeout` is cut off after Google's documented default of 600 seconds, not the
  instance's own 2 minutes, including when the caller's deadline is longer; DirectRawPredict too
  (#2623).
- Network Security: an organization's address groups are created and listed only under an
  organization Resource Manager holds; any other is PERMISSION_DENIED ("... (or it may not
  exist)"), as Google answers. Any organization was accepted (#2623).

## [0.15.0] - 2026-12-07

### Compute and networking

- GKE: a cluster's Services take GKE's managed range 34.118.224.0/20 by default, or the size or
  range given, or the subnet's named secondary range, and the pods the given pod range (#2546). A
  range in use by another cluster cannot be taken or removed.
- Cloud Router BGP sessions to an on-premises or HA VPN peer no longer stay down for minutes
  when both ends retry in step. gobgpd v3.37.0 closed every connection it accepted during its
  5-second idle hold, so two peers could keep missing each other. A patch to the bundled gobgpd
  (third_party/gobgp) now accepts such a connection (#2610).
- External IPv6 subnets are split in halves as Google does (#2557): VM interfaces and GKE nodes' and
  pods' /96s come from the first /65, external passthrough load balancers' and forwarding rules'
  from the second, and a /96 given from the wrong half is refused. Internal (ULA) ranges have no
  halves, and their first and last /96 are reserved.
- Internal IPv6 load balancing (#2542): an internal IPv6 forwarding rule's ephemeral /96 is recorded
  as an address IN_USE by the rule, `ipv6EndpointType` is enforced, and GKE's internal load
  balancer holds its IPv6 address before making its rules, as ingress-gce does.
- Encrypted (CMEK and CSEK) Compute Engine disks always release their dm-crypt mappings and loop
  devices when a VM or its node goes away, so a stale mapping can no longer be mounted in place of
  a disk (#2536).

### Databases

- Cloud SQL point-in-time recovery logs (#2550): an Enterprise Plus instance (created, cloned or
  restored) stores its transaction log in Cloud Storage from the start
  (`transactionalLogStorageState` CLOUD_STORAGE). Upgrading an Enterprise instance to Enterprise
  Plus switches a log on disk to Cloud Storage automatically, and a downgrade keeps it there. The
  console's Edit offers Upgrade edition. Switching an instance that already stores its log in
  Cloud Storage is refused, as on Google.
- Cloud SQL for PostgreSQL's `google_ml_integration` is Cloud SQL's documented 1.4.x surface
  (#2429): `embedding`, `ml_predict_row`, model management and secrets, versions 1.4.2 and 1.4.3
  (default), and the extension can be created without the `enableGoogleMlIntegration` flag.
- AlloyDB public IP (#2548): authorized external networks are checked on create and update and
  enforced on direct connections to the public IP, outbound public IP gives an instance its
  outbound addresses, and the console's Use my IP fills in your address.
- AlloyDB Studio and Cloud SQL Studio retry a connection that drops before it reaches the database,
  so a single dropped connection no longer fails the database list.

### Data and analytics

- Managed Service for Apache Kafka: the Kafka Connect worker image's plugins are now downloaded
  by CloudBurrow, retried on a failed or wrong download, checked against their pinned sha256 and
  cached in the state directory, and `cloudburrow prefetch` fetches them for offline use. A
  failure names the jar, URL, HTTP status and both digests.
- Dataform: a request the console cancelled no longer leaves a git lock file in a workspace, which
  broke every later push, pull and ahead/behind count there. Reading ahead/behind no longer
  rewrites the workspace's git config.
- Maven downloads in the Ranger and Dataflow Flex Template builds stop after a stalled read
  instead of waiting 30 minutes, and CloudBurrow's own downloads send a `cloudburrow`
  User-Agent, which Maven Central throttles less.

### Developer tools

- `kubectl port-forward` through CloudBurrow's in-process tunnel keeps carrying the pod's answer
  after the client half-closes its side (#2537).

### Fixed

- Filestore: an instance is READY only once its clients can reach it from their VPC addresses.
  The rules that carry a VM's or a Kubernetes Engine pod's NFS traffic to the instance's server,
  and the server's routes back, were loaded a few seconds after READY, and a connection made in
  between kept the wrong translation for as long as it lasted: it arrived from the node's address,
  which the export's `ip_ranges` refuse, or never arrived.

## [0.14.0] - 2026-12-06

### Databases

- Spanner's statistics tables, in both dialects: `SPANNER_SYS.QUERY_STATS_*`, `READ_STATS_*`,
  `TXN_STATS_*` and `LOCK_STATS_*` (TOP and TOTAL, a minute, 10 minutes and an hour), filled by every
  query, DML statement, batch, read and read-write transaction the instance runs, with Google's
  columns, intervals, retention, TOP rows and fingerprints, and `SPANNER_SYS.DISTRIBUTION_PERCENTILE`
  and `SPANNER_SYS.DISTRIBUTION_AGG`. The console's Query insights tab draws them: the CPU graphs, the
  TopN queries and tags table, each query's Query Details page and its sampled plans in the query
  plan visualizer (#2388). Round 2: the patched emulator makes a read-write transaction wait for a
  conflicting lock as Spanner's wound-wait does (patch 0008) instead of aborting it, and the waits fill
  `LOCK_STATS_*` and a read's `AVG_LOCKING_DELAY_SECONDS`; `AVG_QUERY_PLAN_CREATION_TIME_SECS` is
  measured; `DISTRIBUTION_PERCENTILE(DISTRIBUTION_AGG(...))` works in one SELECT; the console's
  Query insights is the instance's, with its Databases list, time ranges and the index advisor's
  Recommendation, and Lock insights is local (#2388). Round 3: the patched emulator locks rows and
  key ranges, so read-write transactions on different rows no longer wait for each other (patch
  0009, with GoogleSQL patch 0002 passing a DML statement's WHERE to its scan); a DML statement's
  `AVG_BYTES_WRITTEN` is measured; `TXN_STATS_*` have Google's isolation columns; the percentile of an
  aggregate works inside expressions, with unnamed columns, DISTINCT, WITH and UNION; the console
  gains Transaction insights and Transaction details, Lock insights' View transactions and a custom
  time range (#2388).

### Data and analytics

- Dataflow: Google's Kafka templates read a Managed Service for Apache Kafka cluster connected to the
  job's network, at its bootstrap address, with `kafkaReadAuthenticationMode=APPLICATION_DEFAULT_CREDENTIALS`
  (#2266 round 6).

## [0.13.0] - 2026-12-04

### Compute and networking

- Terraform for Compute Engine networking and load balancing (#1578): firewalls, routes, VPC
  peering, Cloud Router with its interfaces, BGP peers and Cloud NAT, and the global and regional
  load balancers' health checks, backend buckets, URL maps, target proxies, SSL certificates and
  policies, Cloud Armor policies and rules, network endpoint groups, target pools and unmanaged
  instance groups now apply, plan clean, update, import and destroy with hashicorp/google 8.12.0.
  Fixed along the way: a router peer added without MD5 keys no longer fails, URL map and forwarding
  rule links to backend services and buckets come back in Google's form, NAT addresses come back as
  full URLs, and regional TCP proxies, regional Cloud Armor policies and regional internet NEGs no
  longer show a change on every plan.
- Cloud DNS rounds 3 to 5 (part of #2350): DNSSEC on public zones with `dnsKeys`, routing
  policies (weighted round robin, geolocation, failover with health checks) and ALIAS records,
  managed reverse lookup zones and VMs' PTRs, IAM on managed zones, DNS64, outbound endpoints and the
  v1 locations, and private zones from Cloud Run jobs; Cloud SQL's automated Private Service Connect
  records, Certificate Manager DNS authorizations checked in public zones, the Cloud SQL connectors'
  DNS-name mode, internal load balancers as forwarding targets and global internal DNS names, in
  the API, gcloud, Terraform and the console. Round 5: Google's cross-project bind permissions
  under `--iam-enforcement=on` (Shared VPC and peering across projects), inbound forwarding entry
  points answering the network's VMs, DNS64 from an IPv6-only VM, and Cloud DNS record sets and
  response policies in Cloud Asset Inventory.
- Service Directory rounds 2 and 3 (part of #2357): load balancers' and Private Service Connect
  endpoints' `serviceDirectoryRegistrations`, the console's namespace fields, forwarding rules'
  Service Directory and Cloud DNS IAM checks under `--iam-enforcement=on`, and gRPC Locations
  answered by Service Directory or Network Security by the call's host.
- GKE rounds 2 and 3 (part of #2365): the automatic GKE firewall rules, private clusters with a
  private control plane on the VPC (peering or Private Service Connect, authorized networks, global
  access), Autopilot nodes on the VPC, node firewall logging, and GKE nodes in `instances.list`.

### Databases

- Spanner fine-grained access control is enforced in both dialects (#2343): a session's database
  role (the Go client's `DatabaseRole`, go-sql-spanner's `database_role`, gcloud's
  `--database-role`) is checked on every query, DML statement, read, mutation, batch and partition,
  with column-level privileges, role inheritance, `public`, invoker's and definer's rights views,
  change stream read functions, sequences, named schemas, `spanner_sys_reader` and the row-filtered
  `INFORMATION_SCHEMA` role views; IAM checks `spanner.databases.useRoleBasedAccess` and
  `spanner.databaseRoles.use` (with conditions on a database role) under `--iam-enforcement=on`;
  Spanner Studio has Change database role. Needs the patched emulator release
  `1.5.58-cb.87fe3706d951` (patch 0006).
- Spanner geo-partitioning's limits (part of #2346): `read_lease_regions` on placements, `ALTER
  PLACEMENT` refused, 50 placements a database, no named schemas, multi-region instance partitions
  of at least one node and one per base configuration, partitions in use kept, no incremental
  backups or backup copies of a geo-partitioned database, and the placement-table transaction rules
  (an `INSERT` or `DELETE` alone in its transaction, `WHERE` on primary keys in read-write
  transactions). The console's Instance partitions tab shows each partition's placement rows.
- Spanner geo-partitioning, round 3 (part of #2346): the automatically-managed root placement table
  (`auto_managed_root_placement_table_name`, both dialects) and remote indexes interleaved in it,
  placement keys that can't be added or dropped, placement tables dropped only once empty and past
  the version retention period, backups listing their instance partitions (which can't be deleted
  while a backup uses them), restores that keep `read_lease_regions` and need the backup's instance
  partitions, and the placement-table `WHERE` rule in transactions a read began. Needs the patched
  emulator `1.5.58-cb.287c815268f4` (patch 0007).
- Spanner's statistics tables, in both dialects: `SPANNER_SYS.QUERY_STATS_*`, `READ_STATS_*`,
  `TXN_STATS_*` and `LOCK_STATS_*` (TOP and TOTAL, a minute, 10 minutes and an hour), filled by every
  query, DML statement, batch, read and read-write transaction the instance runs, with Google's
  columns, intervals, retention, TOP rows and fingerprints, and `SPANNER_SYS.DISTRIBUTION_PERCENTILE`
  and `SPANNER_SYS.DISTRIBUTION_AGG`. The console's Query insights tab draws them: the CPU graphs, the
  TopN queries and tags table, each query's Query Details page and its sampled plans in the query
  plan visualizer (#2388). Round 2: the patched emulator makes a read-write transaction wait for a
  conflicting lock as Spanner's wound-wait does (patch 0008) instead of aborting it, and the waits fill
  `LOCK_STATS_*` and a read's `AVG_LOCKING_DELAY_SECONDS`; `AVG_QUERY_PLAN_CREATION_TIME_SECS` is
  measured; `DISTRIBUTION_PERCENTILE(DISTRIBUTION_AGG(...))` works in one SELECT; the console's
  Query insights is the instance's, with its Databases list, time ranges and the index advisor's
  Recommendation, and Lock insights is local (#2388).
- Spanner Studio's query plan visualizer gains the rest of Google's tools: Run selected, connectors as
  thick as the rows they pass (the count on hover), a zoom control, the execution plan mini-map,
  machine groups in the Query execution timeline that highlight their part of the plan, and
  `PROTO:` to view a plan saved with Download JSON again. Spanner's query modes are verified through
  Google's `database/sql` driver (go-sql-spanner) too (part of #2029).
- AlloyDB transparent query forwarding (#2354), advanced query insights and Active queries
  (#2353), and replication, version and connection metrics in insights (part of #2261). An IAM
  user's sessions are never forwarded, the managed connection pooler's included; v1beta's
  `track_client_address` records client addresses; the dashboard's Time range reaches 30 days, or a
  custom range.
- Cloud SQL read pools round 2 (part of #2345): `CREATE_READ_POOL` and automatic
  `REPAIR_READ_POOL` operations, replicas and pools maintained before their primary, and the
  autoscaler's audit log entry, with Terraform and console tests.
- Database Migration Service round 5 (part of #2257): homogeneous SQL Server migrations from backup
  files, an end-user licence opt-in (CloudBurrow never accepts Microsoft's licence itself).
- AlloyDB extensions round 4 (part of #2317, #2311): `vector` 0.8.5.google-1 with
  `evaluate_query_recall`, ScaNN inline and adaptive filtered search and `scann.enable_pca`,
  `vector_assist` on PostgreSQL 17 and 18; only the extensions on Google's page are available,
  `shared_preload_libraries` is system-managed, and every server preloads `pg_prewarm`.

### Data and analytics

- More Google-provided Dataflow templates (#2256 round 5): the classic templates CSV Files to
  BigQuery, Cloud Storage Text to BigQuery and to Pub/Sub (Stream), Pub/Sub to Pub/Sub, Pub/Sub to
  Avro, Datastore and Firestore to and from Text Files, their Bulk Delete, BigQuery to Datastore
  (hidden), Bigtable to and from Avro and SequenceFile, Bigtable to Parquet and JSON, and the Spanner
  and Bigtable vector embeddings exports; and the YAML templates Pub/Sub to Spanner, Bigtable,
  BigQuery (subscription and topic) and Pub/Sub, Cloud Storage Text and CSV to BigQuery, Word Count,
  Pub/Sub to Iceberg and Iceberg to Bigtable (a Hadoop catalog in Cloud Storage). Beam YAML's
  Iceberg transforms run; a YAML field of Python type Any no longer fails the job at a grouping, and
  Java clients that keep their own trust store (Cloud Storage's Hadoop connector) reach the instance
  from a job.
- Google's CDC Data Generator Dataflow template (`Cdc_Data_Generator`), which keeps inserting
  generated rows into a Spanner database or Cloud SQL for MySQL databases (its MySQL sink options
  are a JSON array of shards; part of #2256).
- Managed Service for Apache Kafka rounds 3 and 4 (part of #2358): customer-managed encryption keys,
  mTLS with CA pools and principal mapping, the BigQuery Sink, three Connect workers, the Debezium
  Cloud SQL for PostgreSQL Source (socket factory, IAM database authentication as the service
  agent) and the generic PostgreSQL Source, public clusters and broker disk size.
- Cloud Asset Inventory round 3 (part of #2366): the remaining sources, update and delete history,
  and feeds.

### Agent Platform

- Agent Platform Pipelines run Google Cloud Pipeline Components' Endpoint, Model, Dataset and
  Dataproc Serverless components on the instance's own services, and `VertexNotificationEmailOp`
  mails the local mail sink (part of #2362).

### Developer tools

- Every port an instance picks for itself comes from its range (#2376): `--port-range`, or the
  `--port-base` block (base to base+999 by default), through one allocator, `internal/portrange`;
  tunnels, the kind API server and Docker helper ports included, released when their resource is
  deleted, `--alloydb-connector` to place the AlloyDB connector's port, and a Port range card in the
  console.
- Nightly CI (#2256, #2276): Dataflow template builds run in stages of six minutes with Maven
  fetching 16 at a time, the dataflow shard in 40 parts, per-job budgets in
  `scripts/ci-job-budgets.tsv`, and `TestDataprocClusters` split in five tests of a cluster each.

### Fixed

- Dataflow: a streaming pipeline's write to Spanner (Beam's SpannerIO) now writes on the local
  runner; it wrote nothing, its mutations waiting forever for the database's schema (#2396). The
  Google-provided template Kafka to Spanner (`Kafka_To_Spanner_Yaml`) is now offered: it writes a
  Kafka topic's JSON messages, from a broker on a Compute Engine VM of the job's network, to a
  Spanner table.
- The first launch of a Google-provided Dataflow template builds its DataflowTemplates module about
  a quarter faster: Maven fetches the module's libraries 16 at a time rather than one after
  another (`googlecloud-to-googlecloud`'s cold build took 593 s rather than 823 s; part of #2256).
- A streaming Dataflow job's keyed stateful step with a side input whose output no other step reads
  (a write's last step) now runs: the local Flink runner left it out of the job, so it received
  nothing (`Cdc_Data_Generator` wrote nothing). And `Redistribute.arbitrarily()` and
  `Redistribute.byKey()` no longer keep state for every element, which grew a streaming job's
  checkpoints without end (part of #2256).

## [0.12.0] - 2026-12-03

### Compute and networking

- Compute Engine firewall policies (part of #2359): hierarchical, global and regional network
  firewall policies with their rules and associations, enforced on VMs' traffic with the VPC
  firewall rules in Google's order, in the API, gcloud, Terraform and the console.
- GKE nodes and pods run on their cluster's VPC network under its firewall rules and firewall
  policies (part of #2365).
- Stateful managed instance groups (part of #2319): `statefulPolicy`, per-instance configs (`list`,
  `update`, `patch`, `deletePerInstanceConfigs`) and `createInstances`, zonal and regional; a
  recreated VM keeps its preserved disks and addresses.
- A managed instance group's standby pool VM that is still being made is no longer counted among its
  running VMs, and the pool's lifecycle shows in the console (#2314).
- Cloud DNS (part of #2350): managed zones, record sets and changes served by a local DNS server
  that VMs and GKE pods resolve private zones through, in the API, gcloud, Terraform and the
  console.
- Cloud DNS round 2 (part of #2350): forwarding and peering zones, DNS server policies (inbound
  forwarding, alternative name servers, query logging) and response policies with their rules, in
  the API, gcloud, Terraform and the console's DNS server policies and Response policies tabs; VMs,
  GKE pods and Cloud Run services resolve in the VPC's order, and a private forwarding target is
  reached at its own address.
- Service Directory (part of #2357): v1 and v1beta1 namespaces, services and endpoints with IAM
  policies and ResolveService, Cloud DNS Service Directory zones, gcloud, Terraform and the console.
- Dataflow jobs' workers run on the job's VPC network (`network`, `subnetwork`), reached through the
  job's gateway under the network's firewall rules (part of #2266).
- App Hub discovers Cloud Load Balancing's resources (part of #2363).
- Bring your own cloud (part of #2209): the least-privilege AWS IAM policy and Azure custom role
  CloudBurrow needs ship with it.

### Databases

- Spanner for PostgreSQL databases: roles (`CREATE ROLE`, `DROP ROLE`, `GRANT`, `REVOKE`) and
  placements (`CREATE PLACEMENT ... WITH (...)`, `DROP PLACEMENT`, `PLACEMENT KEY` columns), on
  the patched emulator release `1.5.58-cb.b9016d8b27b1` (#2343, #2346).
- Cloud SQL (part of #1524): `settings.connectorEnforcement` `REQUIRED`, REGIONAL read replicas and
  their failover, switchover with a REGIONAL primary, cross-project read replicas and
  point-in-time restore, IAM groups' database roles, and a replica of a replica of the server
  `cloudburrow up` runs; `geminiConfig` is ignored, as all its fields are output only. The console
  offers Allow only Cloud SQL connectors and a replica's Zonal availability.
- Memorystore (part of #1524): token auth turned on by `UpdateCluster` and `UpdateInstance`, with
  the console's Edit auth mode; Memorystore for Valkey migrates into a CLUSTER_DISABLED instance
  with in-transit encryption, and a source that asks for AUTH fails at once. Memorystore for Redis
  Cluster lists its automatic Private Service Connect connection in `cluster_endpoints` under
  `psc_auto_connection` (part of #1578).
- Backup and DR (part of #1524): management servers and `serviceConfig.initialize` (Google's
  default vault and backup plans), from the API, gcloud, Terraform and the console's Overview.
- Spanner `PROFILE` reports a seeking scan's `Seek Count` and the query's `optimizer_version`
  (gcloud's OPTIMIZER_VERSION column, Spanner Studio's "Query optimizer version"); the
  `optimizer_version` query option takes Google's values and refuses others with
  `INVALID_ARGUMENT` in every mode (part of #2029).
- Spanner's query optimizer controls, in both dialects: the `OPTIMIZER_VERSION` and
  `OPTIMIZER_STATISTICS_PACKAGE` statement hints, the `optimizer_version` and
  `optimizer_statistics_package` database options (in `DATABASE_OPTIONS` and the DDL), Google's
  rows in `SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS`, and statistics packages (`ANALYZE`,
  `INFORMATION_SCHEMA.SPANNER_STATISTICS`, `ALTER STATISTICS ... SET OPTIONS (allow_gc = ...)`),
  with the hint, query option and database option taking precedence in that order (#2369).
- Cloud SQL for SQL Server (part of #1916): Cloud SQL Studio and `executeSql`, striped and encrypted
  BAK imports and exports, and TDE certificates. Microsoft's EULA is accepted by you at
  provisioning.
- Cloud SQL read pools (part of #1524, #2345): `READ_POOL_INSTANCE` with node counts, nodes and
  autoscaling, Private Service Connect, managed connection pooling and switchover; the connectors'
  and the Auth Proxy's Private Service Connect option and PSC names for read pool nodes and the
  write endpoint (part of #2348).
- Database Migration Service (part of #2257): IAM authentication, Private Service Connect, REGIONAL
  profiles, `generateSshScript`, failback, MySQL PHYSICAL migrations from a Percona XtraBackup
  backup, and promoting or restarting some databases into Cloud SQL.
- AlloyDB extensions (part of #2311, #2315, #2317): PostgreSQL 14's btree_gist, pageinspect and
  pg_stat_statements; plv8 and rdkit; alloydb_scann, google_columnar_engine, google_db_advisor,
  bigquery_fdw, google_plan_management, parameterized secure views and external_search_fdw.
- AlloyDB oracle_fdw as an end-user opt-in: built only once you accept Oracle Instant Client's terms
  (part of #2316).
- AlloyDB transparent query forwarding (part of #2354), advanced query insights and Active queries
  (part of #2353), and replication, version and connection metrics in insights (part of #2261).
- Spanner Studio's Explorer: search, indexes and keys, placements, named schemas' sequences, change
  streams and models, Models and Roles (part of #2304, #2342); saved queries are the project's and
  managed from every database Studio (part of #2347).
- Memorystore user-registered Private Service Connect connections, with Terraform tests (part of
  #1578).

### Data and analytics

- Dataform remote branches (#2299): `git_remote_settings.default_branch` is optional, as Google's is
  (`effective_default_branch` is it or `main`); a `remote_branch` git cannot name is refused
  `INVALID_ARGUMENT` on pull, push and ahead/behind. In the console, Edit Git connection's Default remote
  branch name offers the remote's branches (and Another branch), a connected repository's workspace
  reads Pull from and Push to its branch, and they are shown as Google's are: Pull only while the
  workspace is behind its branch, Push only while it has commits to push, neither when it is in sync
  ("Workspace is up to date"); Push is disabled with uncommitted changes, Pull with uncommitted
  changes or unpushed commits.
- More Google-provided Dataflow templates (part of #2266): `Sourcedb_to_Spanner_Flex` (Cloud SQL
  for MySQL and PostgreSQL into Spanner, with its Avro files) and `Avro_to_Spanner_Data_Validator`
  (its validation tables in BigQuery); `Spanner_to_SourceDb` (reverse replication through a Spanner
  change stream into Cloud SQL for MySQL); `Bigtable_Change_Streams_to_HBase` (an HBase on a Compute
  Engine VM); and `Managed_IO_to_Managed_IO` with its BIGQUERY source and sink (its KAFKA and ICEBERG
  connectors are not on the classpath of the template's module at the release built, so they fail
  the launch as they would on an image built from it). Flex Template launches pass the environment's
  `machineType`, `numWorkers`, `workerZone` and `workerRegion` to the template (the migration
  templates refuse fewer than 4 vCPUs, as Google's do). The Kafka templates' TLS and SASL_SCRAM_512
  authentication run, their passwords read from Secret Manager at its Google host; SASL_PLAIN, and
  Pub/Sub to Redis's `sslEnabled` against a Memorystore instance's own CA, fail as on Google (the
  templates trust the JVM's default CAs only).
- Dataflow's MongoDB templates (`MongoDB_to_BigQuery`, `MongoDB_to_BigQuery_CDC`,
  `BigQuery_to_MongoDB`, `Cloud_PubSub_to_MongoDB` and `_Xlang`, `Mongodb_To_Mongodb`) run against
  Firestore with MongoDB compatibility, which a job reaches at Google's
  `UID.LOCATION.firestore.goog:443` host over TLS; ClickHouse's templates (`BigQuery_to_ClickHouse`,
  `PubSub_to_ClickHouse`) write to a ClickHouse on the job's network; Pub/Sub to Redis's
  `STREAMS_SINK` and `LOGGING_SINK` are tested. Firestore with MongoDB compatibility answers
  `collStats` and the `$sample` stage (part of #2266).
- Google's streaming Dataflow templates with Python UDFs: Pub/Sub to BigQuery, Pub/Sub Proto to
  BigQuery and Cloud Storage Text to BigQuery (Stream) (`PubSub_to_BigQuery_Xlang`,
  `PubSub_Proto_to_BigQuery_Xlang`, `Stream_GCS_Text_to_BigQuery_Xlang`) (part of #2256).
- Google's Elasticsearch Dataflow templates (Cloud Storage, BigQuery and Pub/Sub to Elasticsearch,
  each also with a Python UDF), against Elasticsearch on a Compute Engine VM of the job's network,
  and the templates Google hides from its console: Kafka to BigQuery, Kafka to Cloud Storage,
  Pub/Sub to Kafka, JDBC to Pub/Sub Auto and Pub/Sub CDC to BigQuery, launched at their paths.
  Firestore to Firestore copies from and to the `(default)` database: its Datastore `__kind__`
  query answers the Firestore collections and the Datastore kinds both. BigQuery's front now
  takes a POST with `X-HTTP-Method-Override` as the method it names, as Google does: a Java
  client's `tables.patch` that added columns changed only the table's metadata, and inserts of
  the new columns failed (part of #2256).
- Google's Firestore to Firestore Dataflow template (`Cloud_Firestore_to_Firestore`), and the
  templates Google stages but hides from its console: Firestore (Datastore mode) to BigQuery, with
  a JavaScript or a Python UDF, and Pub/Sub to BigQuery Auto. The Datastore API now answers a
  Native mode database's `__kind__` query with its collection IDs, as Google's does, and refuses
  its other calls as before (part of #2256).
- BigQuery partition decorators: every documented form, and writes to a partition by name (part of
  #1458).
- BigQuery differential privacy queries over two privacy policy views (part of #1589).
- BigQuery TimesFM 3.0, multivariate `AI.FORECAST` and TabFM `AI.EVALUATE` as an end-user opt-in
  (part of #2295).
- Dataflow templates: Firestore to Firestore, the hidden templates and the streaming cross-language
  provided templates (part of #2256).
- Managed Service for Apache Kafka (part of #2358): clusters, topics, consumer groups and a local
  broker, with the console.
- Managed Service for Apache Kafka round 2 (part of #2358): Kafka ACLs enforced by the brokers,
  Managed Kafka Connect clusters and connectors (MirrorMaker 2, Pub/Sub source and sink, Cloud
  Storage sink) on real workers, the cluster sizing rule, service-account-key SASL/PLAIN, sessions
  that end with their access token, and operations kept across a restart.
- Cloud Asset Inventory (part of #2361): list, history, search, export and feeds over the instance's
  resources and IAM policies, with gcloud, Terraform and the console's Overview, Resource and IAM
  Policy tabs.
- Cloud Asset Inventory round 2 (#2366): sources for 23 more products, `QueryAssets` on BigQuery,
  `BatchGetEffectiveIamPolicies`, `AnalyzeMove`, `AnalyzeOrgPolicies`,
  `AnalyzeOrgPolicyGovernedContainers` and `AnalyzeOrgPolicyGovernedAssets`, `cloudasset.*`
  permissions enforced, and the console's tabs for them.
- Dataproc secondary workers run as `CLUSTER-sw-N`, a group of their own (part of #2351), and every
  node keeps its address and name while stopped, HA masters included (#2296).

### Agent Platform

- BigQuery's `model => 'TimesFM 3.0'`, multivariate `AI.FORECAST` (`target_cols`,
  `past_covariate_cols`, `future_covariate_cols`) and `AI.EVALUATE`'s TabFM form (`label_col`,
  `n_ensembles`), as an end-user opt-in: their models' TimesFM and TabFM Non-Commercial Licenses
  forbid production and commercial use, so the instance downloads `google/timesfm-3.0-pytorch` or
  `google/tabfm-1.1.0-pytorch` (pinned by revision and hash) and serves these forms only after you
  accept the licence with `cloudburrow up --accept-timesfm-noncommercial-terms` /
  `--accept-tabfm-noncommercial-terms`, their `CLOUDBURROW_ACCEPT_*_NONCOMMERCIAL_TERMS=Y`, or the
  checkbox in BigQuery Studio's Query settings; the acceptance is recorded with its time and shown by
  `cloudburrow status`. Until then they answer 501 naming the licence and the opt-in (#2295).
- Agent Platform Vector Search (part of #2360): indexes, index endpoints, deployments, upserts,
  imports and queries.
- Agent Platform Vector Search private endpoints and customer-managed keys (#2364): index
  endpoints on a VPC network or Private Service Connect, queried from the network's VMs, indexes
  sealed with a Cloud KMS key, and the SDK's `find_neighbors` on public endpoints.
- Agent Platform Pipelines run Google Cloud Pipeline Components' Dataflow components on the
  instance's Dataflow (part of #2362).

### Developer tools

- Pub/Sub push subscriptions send OIDC tokens and unwrap payloads, checking the service agent and
  the account at delivery (part of #2341).
- The console's Cloud Storage bucket Requester pays and Edit website configuration (part of #1868).

### Fixed

- BigQuery: a table made with no schema (`tables.insert` without `schema`, `bq mk --table` with
  none, or a Terraform `google_bigquery_table` without `schema`) can be deleted again (#2368).
  `tables.delete`, `DROP TABLE` and `datasets.delete` with its contents answered "no such table",
  and its queries "Table not found", although `tables.get` and `tables.list` showed it. It is now a
  table of no columns, as on BigQuery: it lists no rows, `COUNT(*)` is 0, and `tables.patch` or
  `tables.update` gives it a schema later.
- A Dataflow job's Java SDK harnesses no longer share one set of pipeline options in the job's
  worker pool: the harness of a stage that ended shut down the executor the others' I/O used
  (`RejectedExecutionException` in BigQueryIO's streaming inserts;
  `Avro_to_Spanner_Data_Validator` failed; part of #2266).
- A BigQuery query job's dry run gives the result's schema (`statistics.query.schema`), which Beam's
  BigQueryIO reads before a query's pipeline runs (part of #2266).
- A streaming Dataflow job whose input is bounded no longer drops the last batch of a
  `GroupIntoBatches` in the global window when it ends: the runner expires the global window, running
  the DoFn's `@OnWindowExpiration` (`Mongodb_To_Mongodb` wrote nothing; part of #2266).
- `cloudburrow gcloud-setup` writes an authorized_user credential, so gcloud's IAP tunnel makes no
  Regional Access Boundary lookup (#2303).
- Spanner `PLAN` and `PROFILE`: a `USING` join seeks on its keys like the `ON` form, and a `USING`
  column after RIGHT and FULL joins is the merged one (#2340).

## [0.11.0] - 2026-12-01

### Agent Platform

- Model Garden deploys Google's TimesFM 2.5 (`google/timesfm-2.5-200m-pytorch`) on a local
  `timesfm` runtime that answers as Model Garden's TimesFM container does, and AlloyDB AI's
  `ai.forecast` forecasts with it: point forecasts, prediction intervals and timestamps (#2288).
- BigQuery `AI.FORECAST`, `AI.DETECT_ANOMALIES` and `AI.EVALUATE` run on the instance's own TimesFM
  2.5, started on the cluster at the first call, with no endpoint to deploy; from the client
  libraries, `bq` and BigQuery Studio's query editor (#2293).
- Model Garden deploys TimesFM by its publisher model names (`publishers/google/models/timesfm`,
  `timesfm2`) from the API and the console's **Deploy on Agent Platform** pane, serving TimesFM 2.0
  and 1.0 from Google's PyTorch checkpoints, and every TimesFM endpoint takes the container's `freq`,
  timestamps and covariates (#2292).

### Developer tools

- `cloudburrow terraform --intercept-hardcoded` also serves the list data sources
  `google_storage_buckets`, `google_projects` and `google_folders` locally, whose URLs
  hashicorp/google hard-codes at `storage.googleapis.com` and `cloudresourcemanager.googleapis.com`;
  only those list paths are sent on, from the Storage and Resource Manager ports. Without the flag
  they stay refused (#1578).
- `google_iam_testable_permissions` is no longer refused when the module's lock pins hashicorp/google
  (and google-beta) 8.11.0 or later, which build its URL from `iam_beta_custom_endpoint`; through
  8.10.0 it posts to a literal `iam.googleapis.com`, which the wrapper still refuses unless
  `--intercept-hardcoded` serves it from the Resource Manager port. Its lists are empty for now:
  the instance serves no permission's launch stage, which the provider filters on (#1578).

### Fixed

- The signed macOS binary no longer dies on its first Speech transcription, AMR decode, noise
  suppression or OCR: v0.10.0 was signed with the hardened runtime and no entitlements, so the
  kernel killed it (`SIGKILL (Code Signature Invalid)`) as soon as wazero ran the compiled
  WebAssembly. The darwin CLI is now signed with
  `com.apple.security.cs.allow-unsigned-executable-memory`
  ([docs/release-signing.md](docs/release-signing.md#entitlements)), and the release runs every
  embedded WebAssembly module on the signed binary before notarizing it.

## [0.10.0] - 2026-11-30

### Compute and networking

- Compute Engine's VM images build more reliably: apt's and curl's fetches from the distribution
  archives and Google's package repository time out and retry on every error, and a build that still
  fails runs again, up to three times. `go run ./tools/vmimages` builds them ahead of an instance and
  saves them (`-save`); an instance started with `CLOUDBURROW_VM_IMAGES` set to a directory of those
  `<family>.tar` files loads one instead of building it.
- Managed instance group standby pools (#2283): `targetStoppedSize` and `targetSuspendedSize` set
  directly fill a pool of stopped and suspended VMs after `standbyPolicy.initialDelaySec`, and
  `standbyPolicy.mode` SCALE_OUT_POOL resumes and starts them when the group (or its autoscaler)
  scales out, then replenishes the pool, in the API, gcloud, Terraform and the console's Edit
  standby pool.
- Managed instance groups repair failed VMs as Google does: a VM stopped or deleted outside the
  group is made again by its name, and `instanceLifecyclePolicy` (`defaultActionOnFailure`,
  `onFailedHealthCheck`, `forceUpdateOnRepair`) turns repairs and autohealing off or applies the
  latest template on repair, in the API, gcloud, Terraform and the console (#2220, #2225).
- A regional managed instance group with `instanceLifecyclePolicy.onRepair.allowChangingZone` YES
  repairs a VM its zone cannot make again in another of its zones, by the same name, in the API,
  gcloud, Terraform and the console (#2275).
- Managed instance groups' `stopInstances` and `suspendInstances` move VMs from `targetSize` to
  `targetStoppedSize` and `targetSuspendedSize`, and `startInstances` and `resumeInstances` move
  them back, as Google's v1 API documents; only running VMs can be stopped or suspended (#2275).

### Databases

- AlloyDB Omni clusters keep Omni's own preloaded libraries and get System insights and Query
  insights, as PostgreSQL clusters do (#2207).

### Data and analytics

- Google's Spanner change streams Dataflow templates (to Cloud Storage, BigQuery and Pub/Sub) and
  Text Files on Cloud Storage to BigQuery with a Python UDF (`GCS_Text_to_BigQuery_Xlang`); a
  streaming Dataflow job whose reads have all ended finishes, and BigQuery's insertAll takes
  `"AUTO"` for a TIMESTAMP as the insert time (part of #2256).

### Developer tools

- `cloudburrow node` runs Node with its auth library's hard-coded token exchange at
  `oauth2.googleapis.com` answered by the instance, through a per-process intercept (a loopback
  proxy and an ephemeral CA only that process trusts) that refuses every other request off the
  machine; a Node process started outside it still sends the request (#2040).
- `cloudburrow terraform --intercept-hardcoded` also answers hashicorp/google's hard-coded
  `https://openidconnect.googleapis.com/v1/userinfo`, from the metadata server's new OpenID
  Connect userinfo endpoint, so a plan under `TF_LOG=DEBUG` and the `google_client_openid_userinfo`
  data source send nothing off the machine. Without the flag the wrapper refuses that data source
  and warns that `TF_LOG` at `DEBUG` or `TRACE` sends the call to Google (#2279).

### Fixed

- The console's Cloud Run Create service no longer gives up with "did not answer within 70s" while
  the revision is still pulling its image (seen on a remote compute host, #2259): a deploy waits
  for its revision as long as the Cloud Run adapter does (`readyTimeout`, 5 minutes by default,
  plus 30 s). The page's own deadline on a mutation is now the server's budget for that service
  plus 10 s, so the longer budgets of Cloud Run instances, worker pools and functions apply in
  the browser too.
- Cloud Storage: a multipart upload whose body is gzipped (`Content-Encoding: gzip`, as Google's
  Java client sends `Storage.create` of a byte array) is decoded instead of being refused with "The
  multipart body has no metadata part" (#2256).
- Dataflow: the first launch of a Google-provided template, which waits for its Maven build (about
  15 minutes), no longer fails `gcloud dataflow flex-template run` with ALREADY_EXISTS (#2254).
  gcloud gives up on a request after 300 seconds and sends it again; the abandoned request made
  the job, so the retry was refused for its name. A request whose caller is gone now makes no job,
  and the build carries on for the retry instead of starting over.

## [0.9.0] - 2026-11-28

### Databases

- Spanner `PLAN` and `PROFILE` now plan quantified path patterns of several edges, path modes on
  part of a path, graph element and path functions, properties defined by expressions, and SQL
  lambdas, subscripts, `WINDOW` clauses and `TABLESAMPLE` of a subquery (part of #2029).
- Cloud SQL IAM group authentication: `CLOUD_IAM_GROUP` users on PostgreSQL and MySQL 8.0+, whose
  Cloud Identity group members sign in with their own tokens and get their accounts and roles
  from the groups (part of #1524).
- The AlloyDB console follows Google's more closely: the Clusters list in Google's columns, the
  Data protection tab's backup and recovery policies, database version upgrades, changing a user's
  password, System insights and Query insights from AlloyDB's metrics in Cloud Monitoring, the
  maintenance window, the database flags picker and backup labels (#2251).
- AlloyDB insights from the servers' own telemetry: query latency distributions, wait events,
  lock time, sampled query plans and tags in Query insights, the servers' logs in Cloud Logging
  with System insights' Log errors card, and node metrics (#2253).
- Database Migration Service: connection profiles, one-time and continuous migration jobs from
  MySQL and PostgreSQL to Cloud SQL and AlloyDB, private connectivity, and its console pages with
  Migrate on the Cloud SQL and AlloyDB pages (#2252); existing destination instances and
  clusters, MySQL sources without GTIDs, verified SSL, SSH tunnels, object selection and MySQL dump
  flags (part of #2257).

### Data and analytics

- More Google-provided Dataflow templates: Spanner import and export, Text Files to Spanner,
  BigQuery to TFRecords, Parquet and Bigtable, JDBC to BigQuery and Pub/Sub, Pub/Sub to JDBC and
  Avro, File Format Conversion, MySQL and PostgreSQL to BigQuery, Streaming Data Generator and more
  Pub/Sub and Cloud Storage Flex Templates; job workers reach Cloud SQL private IPs on the job's
  network, and the BigQuery Storage API v1beta1 is served (part of #2215).
- Google's Dataflow YAML template (`gcloud dataflow yaml run`) runs with no network access off the
  instance (#2255).

### Developer tools

- `cloudburrow terraform` points the Certificate Manager, Network Security, Network Services,
  Identity-Aware Proxy, Serverless VPC Access and Dataproc resources at the instance instead of
  refusing them (part of #1578).

### Fixed

- A resource page's Logs tab no longer drops a click on its own buttons (Cloud Tasks' Enable logs)
  made just as its entries finish loading: the button stays in place while the entries are drawn
  under it, so the prompt opens.
- Cloud NAT flow logs (`compute.googleapis.com/nat_flows`) and dynamic port allocation's port usage
  work on Linux hosts whose kernel has no `/proc/net/nf_conntrack`, Ubuntu's among them: the NAT
  gateway now lists its connections over netlink with `conntrack`, which VM images now carry.
- A Basic tier Memorystore for Redis instance with RDB persistence keeps data written just before a
  maintenance restart: the old server now stops and writes its last snapshot before the next one
  starts, instead of the next one sometimes loading the previous snapshot.
- Upgrading from an earlier release: a client that signed in to Cloud SQL for PostgreSQL's
  `cloudburrow` user without a password is now refused, because the server checks passwords from
  v0.8.0 on (#2208). Your data is kept, and so is any password a user already had; the
  passwordless user takes the instance's `PGPASSWORD`, so run `eval "$(cloudburrow env)"` again.
  The nightly upgrade test signs in with that password and checks that a wrong or missing one is
  refused (#2271). See [docs/install.md](docs/install.md#upgrading).
- VM guest images and other locally built images install packages from pinned Debian and Ubuntu
  snapshots, so a mirror's outage or update no longer breaks a build (#2258).
- Dataflow streaming jobs that are drained write their last windows, `GroupIntoBatches` no longer
  drops its last batch, and `cloudburrow stop` stops running Dataflow jobs at once (part of #2215).
- A console resource page, such as a Backup and DR data source's, shows its heading only once the
  resource has loaded, as Google's console does; while it loads the page shows the breadcrumb and
  a loading indicator, so a page still loading no longer looks like the loaded one.

## [0.8.0] - 2026-11-26

### Compute and networking

- Bring your own cloud, part of #2209: run an instance's compute on a VM in your own AWS account or
  Azure subscription, created, resized, started, stopped and deleted from the console's Compute
  capacity page or `cloudburrow cloud`, with the console and APIs staying on this machine;
  `cloudburrow up --compute ssh://user@host` puts the instance's Docker on any Linux host, and
  `cloudburrow cloud move` moves a running instance between machines and clouds.
- Compute Engine regional disks with force-attach and asynchronous replication, disk consistency
  groups, customer-managed and customer-supplied encryption keys, `disks.update`, snapshot and
  instance schedules, and workload policies on managed instance groups (#2206).
- Managed instance group autohealing driven by health checks (part of #2225), retries of VM
  creations that fail with `listErrors` (part of #2220), and load balancer connection draining
  with the `DRAINING` health state (#2226).

### Databases

- Cloud SQL and AlloyDB check passwords on every sign-in and refuse a wrong one, as Google does;
  Cloud SQL Studio and AlloyDB Studio sign in with a password or IAM database authentication, and
  `gcloud sql connect` and the Cloud SQL Auth Proxy are tested end to end (#2208).
- AlloyDB Omni as an opt-in engine for AlloyDB clusters, run only once you accept Google's AlloyDB
  Omni terms at provisioning (first part of #2207).
- Backup and DR protects AlloyDB clusters and Filestore instances (part of #1524).
- Filestore multishare instances (v1beta1) for GKE's `enterprise-multishare-rwx`, encryption at
  rest with a customer-managed key, enforced performance limits and export `ip_ranges` (#2194).
- Spanner query plans for `PLAN` and `PROFILE`, including Spanner Graph's documented statements,
  with Spanner Studio's Run options and Query execution timeline (part of #2029).

### Data and analytics

- BigQuery stateful continuous queries, exporting to Pub/Sub, Bigtable and Spanner (#2193).
- Dataflow jobs, classic and Flex Templates, Google-provided templates, snapshots and the Jobs
  console with its Job graph, running Apache Beam pipelines (Python, Java, Go and Beam YAML) on a
  local runner (part of #2215). Beam YAML pipelines run from the Beam SDK (`apache_beam.yaml.main`);
  Google's YAML template (`Yaml_Template`) is not served yet (#2255).
- Real JupyterLab in Vertex AI Workbench instances, Colab Enterprise runtimes and Dataproc
  Component Gateway, with Google's JupyterLab plugins (#2198).

### Agent Platform

- Agent Platform Pipelines run nested DAGs, `ParallelFor`, conditions, exit handlers, importers and
  caching (#2205), Google Cloud Pipeline Components and `template_uri` (#2210), with the run's
  runtime graph and Pipeline run analysis in the console.
- Agent Platform hyperparameter tuning jobs, managed datasets and batch predictions, and BigQuery ML
  `EXPORT MODEL` of TRANSFORM models to SavedModels that import back (#2210).
- Agent Platform Model Monitoring (v1 and v2), Neural Architecture Search and data labeling, with a
  local mail sink for email notifications (the console's Mail page) and console clocks to advance
  scheduled runs (#2214).

### Developer tools

- Cloud Build repositories (2nd gen): connections, linked repositories and their triggers, against
  the instance's own git server (#2197).

### Fixed

- A VM's internal load balancer and Private Service Connect addresses stay reachable after the
  guest's VPC agent restarts or one of its relays exits; the agent now restarts relays that are no
  longer running.
- A GKE node pool upgrade or rollback no longer fails on a new node with a truncated image
  archive: the images carried to it are exported and imported directly, checked as a whole tar
  and compared by checksum before import.
- Official Spanner, Bigtable and Cloud Storage gRPC clients made by CloudBurrow no longer export
  their built-in metrics to Google; `cloudburrow env` sets `SPANNER_DISABLE_BUILTIN_METRICS=true`.
- An Agent Platform model whose container image is a short Docker Hub name, by tag or by digest
  (`python@sha256:…`), now deploys to endpoints and runs batch predictions; it was looked for
  as a locally built image and never started.
- A Compute Engine VM answers SSH as soon as it boots, even while its guest agent waits for the
  metadata server, so a managed instance group no longer gives up on a VM that booted slowly (#2250).
- A managed instance group recreating a VM whose creation fails keeps the VM's name and lists it
  RECREATING with its last attempt, instead of sometimes dropping it or making one of a new name.
- A Kubernetes Engine node's pods are reachable as soon as the node joins its pool, so a workload
  keeps serving while a surge upgrade drains the old node.

## [0.7.0] - 2026-11-25

Released by the schedule from `b42906d73`. These entries were written after the release, from the
landings since v0.6.0 (#2199 to #2246) and the issues they closed. Only a row of
[docs/compatibility.md](docs/compatibility.md) marked Verified is a support claim.

### New services

- **AlloyDB for PostgreSQL**: clusters, primary instances and read pools, backups and point-in-time
  restore, users and IAM sign-in, the Auth Proxy and connectors (#2191).
- **Filestore**: instances served over NFS and mounted by GKE and Compute Engine VMs (#2192).
- **Dataform**: BigQuery Studio files, source control and saved query versions (#2105).
- **Serverless for Apache Spark**: Dataproc batches and interactive sessions, and BigQuery Studio
  Spark notebooks (#2156).

### Compute Engine and networking

- **Load balancing**: forwarding rules, backend services, instance groups and service attachments
  (#2153), then UDP, Cloud Armor, Cloud CDN, IAP, Certificate Manager, gRPC proxies and the load
  balancer edit page (#2160).
- **Metadata server**: a VM's metadata server answers its own instance metadata (#2177); an HTTPS
  endpoint with vTPM-backed identity, guest-attribute limits and access-scope checks (#2179).
- **Shielded VM** settings in the console: create, details, and edit while stopped (#2181).
- **VPC firewall**: egress rules and UDP for VMs' relayed connections, and Firewall Rules Logging
  (#2180).
- Image import from VMDK, VHD and VHDX disks; Google's Ops Agent in every VM image (#2139).

### Data and analytics

- **BigQuery continuous queries** and the Reservation API's CONTINUOUS assignments, first part.
  Stream-to-stream JOINs and window aggregations follow in v0.8 (#2193).
- **Dataproc**: high-availability clusters with a YARN ResourceManager on every master (#2189).
- **Colab Enterprise and Dataform**: pipeline schedules, service-account impersonation, Workbench
  and permission checks (#2173).

### Cloud SQL

- Managed connection pooling for MySQL (#2141), and connection pooling metrics in Cloud Monitoring
  (#2163).
- More of what was refused before is now served, including Backup and DR for AlloyDB and Filestore
  (part of #1524).

### Kubernetes Engine

- The ClusterManager methods that returned 501: IP rotation, network policy, legacy ABAC,
  GetJSONWebKeys, upgrade info and autoscaling. Cluster logging now runs on every node, as on GKE
  (#2100).

### Console

- BigQuery Studio, Compute Engine, VPC networking and Cloud SQL pages brought closer to Google's
  console (#2094, #2139, #2140, #2141).

### Terraform

- Endpoint overrides for every served API and more provider resources tested (part of #1578).

### Install script

- On Apple Silicon, `install.sh` also installs the Apple GPU (Metal) runner (#2201).

## [0.6.0] - 2026-11-24

Released by the schedule from `54131a7a6`. These entries were written after the release, from the
landings since v0.5.0 (#2085 to #2196), the issues they closed, and the v0.6.0 docs. Only a row of
[docs/compatibility.md](docs/compatibility.md) marked Verified is a support claim.

### Added

- **Apple GPU (Metal) for local AI** (#2155, #2159). On macOS with Apple silicon, Model Garden's
  GGUF and MLX deployments run llama.cpp (`llama-server`) or mlx-lm on the Mac's GPU as a
  supervised host process, which the cluster reaches through a selector-less Service, so
  `:predict`, `:rawPredict`, `:streamRawPredict` and `chat/completions` work unchanged.
  Measured on an M4 Max with Qwen2.5-0.5B-Instruct Q4_K_M: 243 tokens/s on the GPU against 8.5 on
  CPU in the cluster, and 234–245 tokens/s for MLX 4-bit. Gemini generation on Gemma (LiteRT-LM)
  runs a macOS build of `cloudburrow_generate` on LiteRT-LM's GPU backend: Gemma 4 E2B decodes at
  150 tokens/s against 32 on CPU. The darwin/arm64 archive and Homebrew ship that runner.
  `cloudburrow up --local-ai-accelerator metal|cpu` (`localAI.accelerator`, `metal` by default on
  Apple silicon) chooses where a deployment with no `machine_spec` runs. A `machine_spec` with
  `NVIDIA_L4`, or any NVIDIA type, is the Apple GPU (`local-metal`), and the console's deploy form
  offers "Apple GPU (Metal), local". Embeddings, vLLM, TEI, the PyTorch and ONNX runtimes and
  custom containers stay on CPU, and NVIDIA is untested
  ([prediction.md](docs/prediction.md#apple-gpu-metal)).
- Model Garden browses all of Hugging Face and deploys any public Hub model on the instance's
  cluster, with vLLM, Text Embeddings Inference, the PyTorch inference server, llama.cpp, mlx-lm or
  ONNX Runtime (#2148). The console's Marketplace serves Docker Hub and deploys to the cluster
  (#2149).
- Agent Platform generation serves `candidateCount`, `responseLogprobs`/`logprobs`, `thinkingConfig`
  and context caching (`cachedContents`), with Agent Studio controls for each (#2107, #2121,
  #2122). multimodalembedding@001's `:predict` request and `EmbedContent` audio, video, PDF and
  `file_data` run on EmbeddingGemma 2 (#1651).
- Document AI custom processors (Build, Train, Evaluate, v1beta3 datasets), Speech adaptation and
  the v1 Adaptation service (#2106, #2124). chirp_3 speaker diarization in the `-tags onnx` build
  (#2131), and recognition features gated by the model's supported languages (#2127).
- New APIs: Cloud Trace with OTLP ingestion and Trace Explorer (#2118, `--port-trace`), the
  Observability API (#2117), App Hub (#2110, `--port-apphub`), Dataform v1 and v1beta1 (#2105,
  `--port-dataform`), Parameter Manager with templates and request quotas (#2054, #2063, #2090,
  `--port-parametermanager`), Cloud Billing and Budgets (#2109), Firebase Rules (#2048, #2050,
  `--port-firebaserules`), Network Connectivity service connection policies (#2141) and the Cloud
  KMS Inventory API (#2053).
- IAM: policies enforced on served APIs, with Policy Troubleshooter and Policy Analyzer (#1879).
  Workforce Identity Federation with SAML exchange and SCIM (#2056, #2065, #2067, #2068),
  principal access boundary policies (IAM v3, #2057), every Cloud Identity method (#2103), Cloud
  Asset Inventory's IAM policy analysis (#2112), and Cloud Quotas on folders and organizations
  (#2102).
- BigQuery: ML imports TensorFlow SavedModels (#1775), and remote models cover the remaining Cloud
  AI services, all run locally (#1799). Also data clean rooms and query templates (#2101), object
  tables, Iceberg types, the default connection, CDC watermarks and stored procedures for Apache
  Spark (#2104), table functions with `TABLE` parameters (#2120), and BigQuery Studio and Dataform
  in the console (#2094, #2105, partial).
- Databases: Spanner query plans for `PLAN` and `PROFILE` (#2029, partial). Bigtable `PROTO`
  columns, Firestore with MongoDB compatibility database roles and Memorystore CMEK files (#2113),
  and Memorystore for Valkey migration and replication in `CLUSTER` mode (#1577).
- Kubernetes Engine upgrades clusters and node pools, with rollback and maintenance-window pause
  (#2069, #2076), and more `ClusterManager` methods (#2100, partial). Backup and DR backs up and
  restores Compute Engine VMs and disks (#2075).
- Cloud Build fires triggers on pull requests from local repositories (#2077), fetches git source
  dependencies (#2074) and lists private-pool machine types per region (#2073). Artifact Registry
  serves the OCI referrers API, registry token auth and schema 1 manifests (#2111). Artifact
  Analysis records language package licences (#2072).
- Cloud Logging filters take `:`, `OR` and `NOT` (#2026, #2028). Also the `_Required` bucket and
  sink, trace scopes and custom indexes (#2108), and log scopes (#2020). Cloud Monitoring serves
  uptime checks and groups (#2146).
- Console parity with the Google Cloud console for Cloud Storage, Firestore, Pub/Sub, Cloud Tasks,
  Cloud Scheduler, Secret Manager, Cloud KMS, Cloud Run, Cloud Run functions, Cloud Build,
  Artifact Registry, Secure Source Manager, Kubernetes Engine, Backup and DR, Cloud Logging,
  Monitoring, Memorystore, Eventarc Advanced, Certificate Authority Service, API Keys, Document AI
  and Speech-to-Text (#1843 to #1863 and their follow-ups, #2093 to #2099, #2142 to #2146).
- `cloudburrow gc` lists, and with `--yes` removes, the Docker images and volumes past builds left
  behind, and `stop` removes the images it built for the instance (#2152).

### Changed

- Licence: CloudBurrow is now licensed under the MIT License. v0.1.0–v0.5.0 were first published
  under Apache 2.0, and their CloudBurrow code is now available under MIT too. Third-party code keeps its own licence (NOTICE, dependencies.json), and
  [CONTRIBUTING.md](CONTRIBUTING.md) takes contributions under MIT with a Developer Certificate of
  Origin sign-off.
- Terraform: the pinned `google` provider is 8.12.0 (#1578).

### Fixed

- BigQuery: a time-travel window change could keep history older than the window (#2187), and a
  stale clock read could set the engine's clock back (#2183). go-googlesql handles could be freed
  before the call that read them, which hung queries (#2134, #2136). An Iceberg INSERT whose write
  failed could answer 200 (#2161).
- Cloud SQL: a clone of a blue-green-switched MySQL 5.7 instance started on the wrong server
  (#2182), and MySQL replicas did not get the users made before them (#2183, #2184).
- Kubernetes Engine: resuming a cancelled blue-green upgrade drained the blue nodes again (#2126),
  and a node pool could be marked ERROR before its node registered (#2132).
- Cloud Logging: one write's entries could be listed out of order (#2116), and `TailLogEntries`
  ended OK, not with the context's status (#2133). Cloud Run: `GetService` reports `reconciling`
  until the new revision is observed (#2138).
- Cloud Quotas refuses a second preference for the same quota and dimensions (#2184). `env` wrote
  an unnamed variable for Cloud Billing, which is now `CLOUDBURROW_BILLING_ENDPOINT` (#2151). Cloud
  Storage's `anywhereCaches.pause` is gone from the JSON API, as on Google (#1791).

## [0.5.0] - 2026-11-21

Released by the schedule. Its notes were generated from the landings; these are the entries
recorded under **Unreleased** between v0.4.0 and v0.5.0.

### Added

- Artifact Registry accuracy (#1897): cleanup policies run in the background about daily
  (`--artifact-registry-cleanup-interval`), with Delete and Keep conditions, keep most recent
  versions and dry runs written to Cloud Logging as BatchDeleteVersions Data Access audit
  entries; a repository's `kms_key_name` encrypts its content through the instance's Cloud KMS,
  and pulls and pushes fail while the key version is disabled or destroyed; virtual `DOCKER`
  repositories read their upstreams by priority; `GO` repositories are a Go module proxy with
  `goModules:create` uploads, and `KFP` repositories serve the Kubeflow Pipelines template
  protocol. Remote repositories over public or custom upstreams stay refused by design: the
  instance makes no calls off the machine.
- Container Analysis and Artifact Registry vulnerability scanning (#1912): the Grafeas v1 API
  (notes, occurrences, batch creates, `ListNoteOccurrences`, IAM) and Container Analysis's
  `GetVulnerabilityOccurrencesSummary` on the Run port (JSON under `/containeranalysis/`, which
  `gcloud-setup` writes as the `containeranalysis` override). With the project's Container
  Scanning API enabled (`containerscanning.googleapis.com`, disabled by default as on Google), each
  image pushed to a `DOCKER` repository is scanned on this machine by Google's OSV-Scanner
  against a pinned snapshot of the OSV database, both downloaded by
  `cloudburrow prefetch --vulnerability-scanning` and checked by SHA-256; the results are
  `DISCOVERY`, `PACKAGE` and `VULNERABILITY` occurrences in Artifact Analysis's shape, with
  continuous analysis (inactive after 30 days unpulled, archived after 90). A repository's
  `vulnerability_scanning_config` is served, and the console's Create repository Vulnerability
  scanning option and an image's Vulnerabilities tab are on.

### Fixed

- **BigQuery: `CREATE VECTOR INDEX` works as a project's first statement** (#2045): on a fresh
  instance, an index on a table of 10 MB or more failed "dataset _cloudburrow_query_results is not
  found" until a query had run, as its tables are kept in that hidden dataset, which was made only
  for a query result or a scratch table. The front now makes it before any statement that names
  it (the ML vocabulary functions had the same gap); `datasets.list` still leaves it out.

## [0.4.0] - 2026-11-19

Released by the schedule. Its notes were generated from the landings; these are the entries
recorded under **Unreleased** between v0.3.0 and v0.4.0.

### Added

- Model Garden deploys Hugging Face models locally (#1840): `ModelGardenService.Deploy` (gRPC and
  REST) creates an Endpoint and a Model and serves the model with the engine Model Garden picks,
  vLLM's CPU build for text generation and Text Embeddings Inference's for embeddings; the
  endpoint answers `:predict`, `:rawPredict`, `:streamRawPredict` and v1beta1 `chat/completions`
  in the shapes Google documents, and `UndeployModel`, `DeleteEndpoint` and `DeleteModel` free it.
  The console's Deploy on a downloaded model opens the new Endpoints page, with progress through
  to Ready and a test panel.
- Scheduled releases (#1898): `.github/workflows/scheduled-release.yml` releases the newest commit
  on main whose own push run of CI passed in full, compat shards included, every one to two days:
  never within 24 hours of the last release, and always once 48 hours have passed and a newer
  fully green commit exists. A minor bump when a `feat/` branch landed since the last tag, else a
  patch. The notes are generated from the landings and kept in the annotated tag; nothing is
  committed to main. `release.yml` is callable with the tag, and every release, a hand-pushed tag
  included, now needs main's full push run (`scripts/require-ci-green.sh --main-push`), not only a
  pull request's `ci-green`. [docs/ci.md](docs/ci.md#releasing) says how to dry-run, force, choose
  the version or pause.
- BigQuery jobs outlive their request (#1819): `jobs.query` and `jobs.getQueryResults` wait at
  most `timeoutMs` (10 s by default) and then answer `jobComplete: false` with the job's
  reference; `jobs.insert` answers a job still running `RUNNING`, `jobs.get` reports it so, and
  `jobs.list` and `INFORMATION_SCHEMA.JOBS` list it; `jobs.cancel` ends a running job, which then
  fails with reason `stopped`. Every kind of job runs this way, `CREATE MODEL`, loads, copies and
  extracts included. bigquery-emulator patch 0101 gives a `jobs.query`'s job the ID the front
  answered with.
- BigQuery `AI.SEARCH`, `VECTOR_SEARCH` and autonomous embedding generation (#1778): a column
  `GENERATED ALWAYS AS (AI.EMBED(...)) STORED OPTIONS (asynchronous = TRUE)` is filled in the
  background by the local embedding model, `AI.SEARCH` searches it, and `VECTOR_SEARCH` runs
  brute force (exact) over `ARRAY<FLOAT64>` or generated columns. `CREATE VECTOR INDEX`, `HYBRID`
  mode, `rerank` and `lexical_search_columns` are 501.
- BigQuery `AI.AGG` takes its instruction as a named or positional query parameter (#1810), as
  its reference allows; it failed 400 before.
- BigQuery copy jobs take `destinationEncryptionConfiguration` (#1762), on the ingestion-time
  partition path too; a key of another region, or one that differs from a kept destination's,
  fails the job.
- Cloud Identity groups (#1812, #1780, #1817): groups and memberships, `groups.search`, the member
  searches, the membership graph, role changes and a MEMBER role's expiry, with Google's
  documented group and membership rules. `group:` and `domain:` members are evaluated wherever a
  policy is, in BigQuery, Memorystore, Firestore with MongoDB compatibility and IAM Credentials;
  `gcloud identity groups` works through `gcloud-setup`; the console's IAM & Admin > Groups
  searches groups, changes roles and shows transitive members and the membership graph. BigQuery
  also evaluates `resource.matchTag` conditions, keeps job creators across restarts, and reads
  custom roles in table and routine policies (#1780).
- BigQuery ML over Cloud AI remote models, all run locally (#1799): `ML.TRANSCRIBE`
  (`CLOUD_AI_SPEECH_TO_TEXT_V2`) on whisper.cpp compiled to WebAssembly, `ML.TRANSLATE`
  (`CLOUD_AI_TRANSLATE_V3`) with MediaPipe's Language Detector and the local Gemma model,
  `ML.UNDERSTAND_TEXT` (`CLOUD_AI_NATURAL_LANGUAGE_V1`, `ANALYZE_SYNTAX` 501) on the local Gemma
  model, and Vision's `IMAGE_PROPERTIES`, text boxes, `LABEL_DETECTION`, `OBJECT_LOCALIZATION`
  and `FACE_DETECTION` on Google's MediaPipe models. Models are downloaded once into
  `<state-dir>/models` and checked against pinned SHA-256s.

### Fixed

- **Release pins follow the latest release** (#1901): scheduled releases are tagged every one to
  two days without a commit to `main`, so the README, SECURITY.md, docs/install.md, docs/ci.md,
  the install script's usage and action.yml no longer name a numbered release. They link
  `releases/latest`, use the action's `version: latest`, or show the `vX.Y.Z` placeholder, and
  `TestDocsPinTheLatestRelease` fails on any pin that names a number.
- BigQuery query parameters keep their declared type (#1814, #1816): `SELECT ? AS a` with a
  STRING no longer fails, and a NULL, an `ARRAY` or a `STRUCT` parameter, and a BYTES, NUMERIC,
  DATE, DATETIME or other typed scalar alone in the select list, has its declared type.
  googlesqlite patches 0097 and 0099, bigquery-emulator patches 0098 and 0100.
- Embedding: Opus audio in videos is decoded by github.com/darui3018823/opus (BSD-2-Clause, pure Go
  without unsafe) instead of github.com/kazzmir/opus-go, whose transpiled decoder was
  memory-unsafe when a goroutine stack moved (#1811, #1808); `make test-race` no longer turns
  checkptr off for it.
- Console: Bigtable data clients use the classic data plane, so a console read no longer waits out
  a cold session pool and fails "no sessions available" (#1820).
- Console: the Spanner, Bigtable and Storage clients the console builds no longer reach Google
  (Spanner's built-in metrics export and metadata-server probes, and the other clients' defaults);
  `TestNoGoogleEgress` checks a whole instance's binary for any non-loopback dial (#1825).

## [0.3.0] - 2026-11-18

A fix release for v0.2.0, with one new BigQuery function. The generated coverage is unchanged:
**1,133 of 1,227 methods Verified** through official clients, across thirty API surfaces
([docs/coverage](docs/coverage/README.md)). Only a row of
[docs/compatibility.md](docs/compatibility.md) marked Verified is a support claim.

### Fixed

#### Cloud Run

- **CPU scaling works on small hosts.** A container with a CPU limit now also requests 10m of CPU
  (or its limit, when that is smaller), instead of reserving the whole limit. In v0.2.0 each 1-CPU
  instance reserved a full core of the one kind node, so on a 4-CPU machine an automatically
  scaled service or worker pool could not grow past its first instance. The limit itself is
  unchanged (#1789, #1800, #1802).
- `gcloud beta run services update` with `--scaling-cpu-target` and
  `--scaling-concurrency-target` works: the `run.googleapis.com/launch-stage` annotation that
  gcloud beta sends is now accepted as the service's launch stage, where v0.2.0 answered 501. A
  value that is not a launch stage is `INVALID_ARGUMENT` (#1802).

#### BigQuery and Datastore

- **Two tunnels no longer share one kubectl port.** In v0.2.0, a port could be handed to the
  BigQuery and Datastore tunnels at once, so BigQuery answered 404 and Datastore failed with "frame
  too large". A tunnel is now never given a port already handed out, a kubectl that cannot listen
  fails its launch, and a guarded tunnel whose port is taken moves to a new one.
- **Object tables' signed URLs name the real Cloud Storage port.** With `--port-storage 0`, the
  signed URLs of `EXTERNAL_OBJECT_TRANSFORM(..., ['SIGNED_URL'])` named `http://127.0.0.1:0`, the
  configured port, instead of the port the storage tunnel bound, so no client could fetch them
  (#1786).
- **`CREATE MODEL ... OPTIONS (MODEL_TYPE='TENSORFLOW')` no longer times out on first use.** The
  TensorFlow converter's image was built by the first `CREATE MODEL` and killed with it when the
  client's deadline passed, so a client that waits less than a cold build (a minute or more) never
  imported a model. The build now runs once, under its own 30-minute limit, and is never cancelled
  by a request waiting for it; nor is the `CREATE MODEL` job, which still finishes when its client
  gives up. `cloudburrow prefetch --tensorflow-converter` builds the 2.3 GB image ahead of time,
  for instances that will run offline (#1775). Its compat tests now give the statements after a
  cold build a deadline of their own: `ML.PREDICT` of the converted model was never slow, but on a
  CI runner it was sent with a deadline the build had already used up.

#### Console

- **The console no longer contacts Google** (#1825). Its Spanner data clients exported built-in
  metrics to Cloud Monitoring (`monitoring.googleapis.com`) and probed the metadata server
  (`169.254.169.254`, `metadata.google.internal`) to find their location; its Bigtable clients'
  Direct Access check asked the metadata server too; and the client metrics of CloudBurrow's own
  Cloud Storage clients, turned on by `GCP_STORAGE_GO_ENABLE_OTEL_METRICS`, exported to Cloud
  Monitoring. Each is now off, whatever
  the environment, and an integration test fails on any dial or name lookup that leaves the host.
- **Bigtable pages no longer hang for 15 s** (#1820). The console's Bigtable reads could wait out
  their deadline with "no sessions available" beside an idle session, a lost wake-up in the Go
  client's session pool. The console's Bigtable clients now use the classic data plane, which
  opens no session.

#### CLI

- **`cloudburrow prefetch` no longer caches a truncated image** (#1805). Node images are exported
  to a file on the node and copied out with `docker cp`, where v0.2.0 read `docker exec`'s output
  stream, which sometimes ended early and failed `up --offline` with "unexpected EOF". A copy
  shorter than its header says still fails and is never cached.

#### Every gRPC server

- **`Stop` waits for every call's handler** (#1804). This is v0.2.0's Resource Manager fix (#1803)
  applied to every server that serves gRPC through HTTP: the shared gRPC port, Secret Manager,
  Vertex AI, Cloud Storage, and the call fronts of Firestore, Datastore, Spanner and Pub/Sub. A
  call's trace span and request record are no longer cut off at shutdown, and Pub/Sub's front
  flushes its state only after the calls it cut off have finished.

### Added

#### BigQuery

- **`AI.AGG`**, the aggregate generative AI function (#1777): one answer per `GROUP BY` group, as
  a STRING or an `output_schema` STRUCT, with `DISTINCT`, `connection_id`, `endpoint` and
  `max_error_ratio`. It runs on the instance's local Vertex AI endpoint, never Google, aggregating
  in batches that fit the local model's 4,096-token context. `OVER`, ObjectRef input and
  instructions that are not literals are 501.

#### Upgrades and docs

- **The upgrade test starts from v0.2.0** (#1807): the nightly test downloads v0.2.0's published
  archive, checks it against the release's checksums, and upgrades it to this release, and can
  still start from v0.1.0. State that v0.2.0 wrote, in the state directory and in a `state save`
  archive, is read back in every CI run. [docs/install.md](docs/install.md#upgrading) names both
  releases in the upgrade promise.
- **Docs name the current release** (#1806): install links, examples, the action's `version:`
  line and the CLI flag table point at the newest release, and a test fails when a page pins a
  release older than this changelog's newest heading.
- **"What survives a restart"** in docs/install.md (#1801) replaces "What is not persisted". A
  service is marked Yes only when a stop/up restart probe in CI proves it, and a test keeps the
  table and the probes in step.
- **Signing and Gatekeeper** (#605): docs/install.md says v0.2.0's macOS binaries are signed and
  notarized, and how to check one with `spctl -a -t open --context context:primary-signature`.
  `spctl -a -t exec` rejects any bare CLI as "not an app", so release.yml's check after
  notarization now uses the same command.

## [0.2.0] - 2026-11-18

The second release. The generated coverage now tracks thirty API surfaces, up from nine in
v0.1.0, and counts **1,133 of 1,227 methods Verified** through official clients, up from 97 of
191 ([docs/coverage](docs/coverage/README.md)). New since v0.1.0: Cloud Run's v1 (Knative) API,
jobs and worker pools; Cloud Build, Artifact Registry, Secure Source Manager and Developer Connect;
Cloud Functions v1 and v2; the Cloud SQL Admin API and Backup and DR; the Memorystore for Redis,
Redis Cluster and Valkey admin APIs; IAM custom roles, predefined roles and service accounts;
Service Usage; Firestore's Admin API and Firestore with MongoDB compatibility; Bigtable's instance
admin API and SQL; the BigQuery Storage and Connection APIs, and BigQuery ML; and Resource Manager
folders, organizations, tags and liens. CloudBurrow now builds its own Cloud Storage server and
its own BigQuery emulator, and BigQuery serves every Resource Manager project. Local AI embeds
text, images, audio, video and PDFs with EmbeddingGemma 2, OCR included, and serves Vertex AI's
`PredictionService` over gRPC. IAM gains roles, service accounts and Conditions; policies are
stored and still not enforced, with five named exceptions under **Changed**. The console has a
Cloud Shell-style terminal and a screen for every service. Releases are smoke-tested before they
become latest, and macOS signing and notarization are ready once the maintainer adds the Apple
secrets. Only a row of [docs/compatibility.md](docs/compatibility.md) marked Verified is a support
claim; [docs/gaps.md](docs/gaps.md) lists what is still open.

### Added

#### Cloud Storage

- **CloudBurrow's own Cloud Storage server**, built to the API, is now the only Cloud Storage
  backend (#485, #519). It serves buckets and objects over JSON, every upload type including
  resumable and XML multipart, ranged reads, every precondition, listing with prefixes, offsets,
  globs and pages, compose, copy, rewrite and move, the batch endpoint, versioning, soft delete and
  restore, retention policies, locks and holds, lifecycle rules, CORS, HMAC keys, notifications to
  Pub/Sub, the XML API, and signed URLs that fail closed (#489–#509, #1258). It runs as a locally
  built image in one Deployment, with reset, seed, state snapshots, persistence by `--mode`, events,
  metrics and faults, and console pages (#510–#514, #518).
- The gRPC API, `google.storage.v2`, on the same port, sharing one store with JSON (#1321, #1345,
  #1443), including appendable objects and customer-supplied encryption keys.
- Hierarchical namespace folders, managed folders and their updates, bucket long-running
  operations, relocation, Anywhere Cache and rapid caches, `objects.bulkRestore`, object contexts,
  and Storage Intelligence configurations (#828, #1203, #1279, #1280, #1444, #1505, #1519, #1532,
  #1700).
- Bucket and object ACLs, and bucket and managed-folder IAM policies, are stored and returned, never
  enforced (#504, #847, #1233).
- `softDeletePolicy.hardDeletePause`, held to Google's rules (#1702, #1715).
- Signed URLs verify against the instance's ADC key, `storage.signingCerts` and the certificates of
  IAM service accounts (#577, #1787).
- Verified through the official Python and Node.js clients, `gcloud storage`, `gsutil` and
  Terraform, and compared against Google's `storage-testbench` by a nightly oracle (#497,
  #515–#517, #589).

#### Pub/Sub

- **Subscription expiration** (#873, #891): a front in the Pub/Sub pod deletes a subscription idle
  for its `expirationPolicy.ttl` (31 days by default), counts calls and open streaming pulls as
  activity, applies expiration updates that Google's emulator refuses, and works over gRPC and
  REST alike (#908). Exactly-once delivery is verified, and is refused with a push endpoint, as on
  Google (#880).
- Pub/Sub in `state save` and `state load`: schemas with their revisions, topics, subscriptions
  with every setting, and snapshots, but not messages (#880). Seed files take schemas, a topic's
  `schemaSettings`, and a subscription's expiration, retention and exactly-once settings (#890,
  #899).
- Topic and subscription label updates checked against Google's rules, `DetachSubscription`,
  `UpdateSnapshot` and Protocol Buffer schema validation (#949, #962, #1406, #1446).
- IAM policies on topics, subscriptions, snapshots and schemas, stored and not enforced (#1367).
- The front recreates every topic, subscription, schema and snapshot after the emulator restarts,
  so no client sees an empty emulator. Messages that were not yet acknowledged are still lost
  (#1608).
- Pub/Sub calls are recorded in `/metrics`, the request log and traces, as the in-process
  services' calls are (#1266).

#### Cloud Tasks

- `UpdateQueue` over gRPC and REST, `RunTask`, `BatchCreateTasks`, `BatchDeleteTasks`, and CMEK
  configuration, stored only (#692, #1215).
- Rate limits are enforced: `max_dispatches_per_second` and `max_concurrent_dispatches`, with
  queues dispatched concurrently and `dispatch_deadline` honoured per attempt (#579, #716).
  `max_burst_size` is CloudBurrow's own choice, because Google does not document it.
- `oidcToken` and `oauthToken` on HTTP tasks, minted locally and signed with the instance's key
  (#1243).
- Queue-level `http_target`, `stackdriver_logging_config`, `ListQueues` filters, and App Engine
  targets delivered to the server named by `--appengine-url` (#1222, #1255, #1256, #1282, #1447,
  #1506).

#### Cloud Run

- **Jobs, executions and tasks** run as Kubernetes batch Jobs (#582, #1223), and **worker pools and
  instances** (#1299, #1300, #1348, #1387).
- **Scaling**: service-level `scaling` (automatic and manual, including manual zero instances),
  revision `cpuUtilization` and `concurrencyUtilization`, and worker-pool automatic scaling over
  REST, which CloudBurrow drives on the pods' CPU utilization; the console edits service scaling
  (#1788, #1789, #1790, #1800, #1802).
- Traffic splits, tags and pinned revisions, mapped to Knative (#1224).
- The service account, Secret Manager and in-memory volumes, Cloud SQL volumes through the Auth
  Proxy, NFS volumes, Cloud Storage FUSE volumes from the instance's own storage, the `h2c` port
  name and `K_SERVICE`, `K_CONFIGURATION` and `K_REVISION` (#1297, #1346, #1388, #1448, #1474,
  #1475, #1476).
- IAM policies on services, jobs and worker pools, stored and not enforced (#1216).
- The v1 (Knative-shaped) Admin API that `gcloud run` uses, including jobs, executions, domain
  mappings, instances and worker pools (#1293, #1349, #1379, #1420, #1533, #1546).
- `gcloud run deploy --source` and `Builds.SubmitBuild`, and a REST surface for Cloud Run v2 that
  gcloud and Terraform reach (#591, #1268, #1347).
- Container logs in Cloud Logging, with `logUri`, and operations with `ListOperations` filters
  and `WaitOperation` (#1229, #1263, #1298, #1333).
- Two projects can each have a service, job or worker pool with the same ID (#1399, #1400).

#### Cloud Build, Artifact Registry, Secure Source Manager and Developer Connect

- **Cloud Build**: builds with docker build, push and pack steps; steps of any image when
  `--cloudbuild-host-steps` is set; `secretEnv`, `script`, `allowFailure` and `allowExitCodes`;
  `RetryBuild`, approvals and dynamic substitutions; manual, webhook and Pub/Sub triggers; private
  worker pools, stored; logs written to the default logs bucket (#1382, #1407, #1422, #1430,
  #1449).
- **Artifact Registry**: a Docker registry that clients push to and pull from, with no
  authentication; Maven, npm, Python, Apt and Yum repositories; packages, versions, tags, files,
  rules, remote repositories over another repository, project configuration and Locations; and
  repository IAM, stored and not enforced (#1383, #1439, #1531, #1539, #1546, #1578).
- **Secure Source Manager** instances and repositories, git over HTTP, and push triggers into Cloud
  Build (#1521, #1527); **Developer Connect** connections and git repository links (#1546).

#### Cloud Functions

- The Cloud Functions v2 API (2nd gen, HTTP functions) and the v1 API (1st gen), with `gcloud
  functions` and Terraform (#1377, #1428).
- v2 `eventTrigger` for Pub/Sub and Cloud Storage events, delivered locally (#1414); secrets, KMS
  keys, worker pools and binary authorization on functions (#1464).
- Functions in Node.js, Python, Java, Ruby, PHP and .NET, built with Google's buildpacks (#1303,
  #1319).

#### BigQuery

- **CloudBurrow builds its own BigQuery emulator** (#1061): goccy/bigquery-emulator v0.8.1, built
  from pinned sources with patches to its SQL engine (`third_party/bigquery-emulator`) and embedded
  in the CLI. A validating front in the emulator's pod holds IDs, schemas, rows and statements to
  BigQuery's rules, and answers 501 for what the emulator cannot run (#861, #901, #902).
- **Every Resource Manager project is a BigQuery project** (#1764, #1767, #1781): datasets, tables
  and jobs per project, queries, DML, loads, copies, clones and snapshots across projects, and
  `projects.list` from Resource Manager. A name without a project is resolved in the job's project
  (#1784).
- DDL: `ALTER TABLE` (add, rename and drop columns, `SET DATA TYPE`, defaults, keys, options),
  views with column lists, materialized views, `CREATE TABLE … LIKE`, `COPY` and `CLONE`, snapshot
  tables, partitioning and clustering, column defaults, `und:ci` collation, and table, column and
  schema `OPTIONS` (#1227, #1239, #1272, #1322, #1334, #1340, #1390, #1415, #1438, #1456, #1508).
- Scripting: `IF`, `LOOP`, `WHILE`, `REPEAT`, `FOR`, `CASE`, `BEGIN … EXCEPTION`, `RAISE`,
  `ASSERT`, `EXECUTE IMMEDIATE`, stored procedures, multi-statement transactions, and child jobs
  (#1037, #1201, #1217, #1253, #1353, #1459).
- `INFORMATION_SCHEMA`: dataset views and region-qualified views, including `JOBS`,
  `JOBS_BY_FOLDER` and `JOBS_BY_ORGANIZATION` (#1274, #1275, #1286, #1328, #1329, #1351, #1355,
  #1392).
- Time travel with `FOR SYSTEM_TIME AS OF`, dataset and table undelete, and change history through
  `APPENDS` and `CHANGES` (#1276, #1418, #1460).
- Loads: Avro, ORC and nested or repeated Parquet; CSV and JSON options, bad-record reporting and
  load statistics; autodetect, `columnNameCharacterMap`, hive partitioning, manifest file sets and
  GeoJSON; and loads from the instance's Cloud Storage (#919, #944, #952, #960, #966, #988, #1004,
  #1324, #1326, #1339, #1457, #1547, #1713).
- Extract jobs to the instance's Cloud Storage as CSV or newline-delimited JSON, with GZIP (#939,
  #957), and copy jobs that keep partitioning and clustering (#987, #1759).
- The Storage Read API (Arrow and Avro) and the Storage Write API (proto and Arrow rows, every
  stream type, missing values, RANGE and INTERVAL columns) (#1095, #1098, #1102, #1327, #1391,
  #1424).
- Routines (`routines.*`), table functions, models (`models.*`), `datasets.patch`, `update` and
  `undelete`, `projects.getServiceAccount` and row access policies (#1047, #1177, #1205, #1218,
  #1238).
- Table and routine IAM policies, stored, with Terraform's `google_bigquery_table_iam_*`
  (#1231, #1236). The per-project checks for minted tokens are under **Changed**.
- `privacy_policy` (aggregation threshold, join restriction and differential privacy), BigQuery
  tables for Apache Iceberg, and object tables over Cloud Storage with signed URLs (#1426, #1427,
  #1455, #1482, #1783, #1786).
- **BigQuery ML**: `CREATE MODEL` with linear and logistic regression, k-means, PCA, matrix
  factorization, boosted trees, random forests, DNNs, autoencoders, and ARIMA_PLUS with custom
  holidays, trained locally; imported ONNX, TensorFlow Lite and TensorFlow SavedModel models; and
  remote models over the local Vertex AI endpoint (`ML.GENERATE_TEXT`, `ML.GENERATE_EMBEDDING`)
  (#1465, #1481, #1518, #1548, #1562, #1600, #1711, #1760, #1765, #1775, #1776). compatibility.md
  lists the model types and functions served.
- **AI functions** on the local Vertex AI endpoint, never Google: `AI.GENERATE` with
  `output_schema`, `AI.GENERATE_BOOL`, `_INT`, `_DOUBLE` and `_TABLE` through constrained decoding,
  and `AI.GENERATE_EMBEDDING`, `AI.EMBED`, `AI.SIMILARITY`, `AI.CLASSIFY`, `AI.IF` and `AI.SCORE`
  (#1771, #1772, #1779). Remote models honour `max_output_tokens` and the sampling options
  (#1797).
- Remote models over Cloud AI services: `REMOTE_SERVICE_TYPE = 'CLOUD_AI_VISION_V1'` with
  `ML.ANNOTATE_IMAGE` text detection over an object table, read locally with Tesseract; other
  service types are 501 (#1773).
- Image functions over object tables: `ML.DECODE_IMAGE`, `ML.RESIZE_IMAGE`,
  `ML.CONVERT_COLOR_SPACE`, `ML.CONVERT_IMAGE_TYPE`, and `ML.PREDICT` of an imported TensorFlow
  Lite or TensorFlow image model over them (#1798).
- The BigQuery Connection API over REST and gRPC, with connection IAM. A deleted service account
  in a connection's policy reads as `deleted:` and is dropped on purge, as in other services'
  policies (#1755, #1770, #1795).
- Query parameters of every top-level type, `STRUCT` and `RANGE` parameters, DML row counts and
  statement types, and the `bq` CLI's `mk`, `insert`, `query` and `rm` (#696, #1008, #1082, #1108,
  #1111).

#### Firestore and Datastore

- The Firestore Admin API: databases, indexes, field overrides, backup schedules, backups, restore
  and clone, exports and imports, and user credentials (#1331, #1500).
- **Firestore with MongoDB compatibility** (#1703, #1738): CloudBurrow's own MongoDB wire-protocol
  server on `--port-firestore-mongodb`, authenticated with the Admin API's user credentials or
  with an access token the instance minted. It serves CRUD, aggregation, indexes, transactions,
  `explain` and text search over the database's Firestore documents.
- Firestore pipelines, `PartitionQuery`, and Datastore `RunAggregationQuery` and `explain_options`
  (#1405, #1500, #1613).
- Firestore keeps its documents across a pod restart and an emulator crash in persistent mode
  (#1615).
- Every Firestore and Datastore method coverage had marked Unknown is now verified through the
  official SDK (#1197).

#### Bigtable and Spanner

- Bigtable's instance admin API over gRPC and REST: instances, clusters, app profiles, logical
  views, memory layers, and IAM, stored (#1331, #1440, #1499).
- Bigtable authorized views, snapshots, backups, schema bundles, `UndeleteTable` and change streams
  (#1499, #1511, #1523).
- **Bigtable SQL** through `ExecuteQuery`, including the documented functions and geography
  functions (#1499, #1511, #1704, #1720, #1728, #1735).
- Spanner: the 55 methods coverage had marked Unknown, backups and backup schedules, instance
  configurations and partitions, database roles, and IAM, stored (#1199, #1486, #1498).
- Terraform `google_bigtable_*`, `google_spanner_*` and `google_firestore_*` resources (#1331,
  #1440, #1461).

#### Cloud SQL and Backup and DR

- **The Cloud SQL Admin API** (`sqladmin` v1 and v1beta4) on `--port-sqladmin`, over real
  PostgreSQL and MySQL servers (#1301): instances, databases and users; backups; read replicas,
  cascading and cross-region; high availability and failover; point-in-time recovery; import and
  export; SSL and server certificates; and the connector path that the Cloud SQL connectors and
  Auth Proxy use (#1330, #1380, #1408, #1425).
- PostgreSQL 9.6 to 18 and MySQL 8.0 and 8.4, major version upgrades, clones to
  binary log coordinates, parallel imports and exports, external primaries and their syncs, DR
  replicas and switchover, blue-green deployments, CMEK and disk shrink (#1381, #1421, #1501,
  #1524, #1535, #1538, #1570, #1614, #1769).
- **The Backup and DR Service API** for Cloud SQL (`--services backupdr`): backup vaults, plans,
  associations, data sources and restores, with gcloud and Terraform (#1433, #1462, #1536).
- Terraform's `google_sql_*` resources (#1301, #1304, #1330).

#### Memorystore

- **The Memorystore for Redis admin API** (`google.cloud.redis.v1`, gRPC and REST) over real Valkey
  servers, one Deployment per instance (#1302): create, update, delete, export and import, RDB
  persistence, the Standard HA tier with read replicas and failover, upgrades, maintenance, CMEK
  and in-transit encryption (#1384, #1385, #1386, #1412, #1413, #1463, #1768).
- **Memorystore for Redis Cluster and Memorystore for Valkey**: clusters and instances, token and
  IAM auth, ACL policies, backups, migration, cross-instance replication, Valkey 7.2 and 9.0, and
  CMEK (#1519, #1549, #1557, #1563, #1578, #1614).
- `gcloud redis`, `gcloud memorystore`, Terraform and console screens for all three.

#### Secret Manager

- User-managed replica locations, `expire_time` and `ttl`, rotation schedules, `topics`
  notifications to Pub/Sub, `version_destroy_ttl`, and list filters (#857, #1225, #1228, #1259,
  #1278).
- Regional secrets and customer-managed encryption keys, including CMEK-protected versions mounted
  into Cloud Run (#1453, #1489, #1519).

#### Cloud KMS

- Asymmetric signing and decryption, MAC, raw symmetric and key encapsulation (ML-KEM) keys,
  `GenerateRandomBytes`, key deletion and retired resources, and import jobs (#1212).
  `EC_SIGN_SECP256K1_SHA256` signing (#1719).
- Automatic rotation (`rotation_period`, `next_rotation_time`), editable in the console (#816).
- EXTERNAL and EXTERNAL_VPC keys, EKM connections, Autokey, single-tenant HSM management, key
  access justifications and trusted key wrapping, without any real HSM or external key manager
  (#1452, #1469, #1506, #1521). `Locations` is served too (#1291).
- `gcloud kms` and `cloudburrow terraform` for key rings, keys, versions and IAM policies, which are
  stored and not enforced (#425–#431).

#### Cloud Scheduler

- `UpdateJob`, a REST surface, `Locations`, OIDC and OAuth tokens minted locally, App Engine
  targets, and Terraform's `google_cloud_scheduler_job` (#591, #795, #1237, #1243, #1304, #1447).
- State save, seeding, faults, tracing, the request log and metrics, as the other services have
  (#600).

#### Cloud Logging

- Log-based metrics, sinks, exclusions, log buckets and views, links, settings and CMEK settings
  (#1226, #1264, #1292, #1311).
- Sinks deliver to Cloud Storage, Pub/Sub, BigQuery and another project, and intercepting sinks
  (#1404, #1451, #1521).
- Folder, organization and billing-account parents, Log Analytics linked datasets that BigQuery
  can query, `CopyLogEntries`, `TailLogEntries`, saved queries, log scopes and log view IAM
  (#1215, #1394, #1395, #1403, #1410, #1423, #1435, #1519).
- `gcloud logging` and Terraform's `google_logging_*` resources (#1246, #1332, #1403).

#### Resource Manager, IAM and Service Usage

- **Folders and the local organization**, `MoveProject`, tag keys, values, bindings and holds, and
  liens, over v1, v2 and v3, with Terraform (#1294, #1295, #1350).
- Project, folder and organization IAM policies, stored and not enforced, with IAM Conditions
  stored and validated as Google documents them (#1368, #1742, #1745), and org policies on
  projects, folders and the organization (#1296, #1534).
- `UndeleteProject`, v1 `projects.update`, and `POST /admin/purge` (#1216, #1265, #1537).
- **IAM**: custom roles, Google's 2,423 predefined roles, `queryGrantableRoles` and
  `queryTestablePermissions`; service accounts and their keys; `LintPolicy`,
  `QueryAuditableServices` and the deprecated `SignBlob` and `SignJwt`; and the certificate URLs
  of service accounts, with gcloud, Terraform and console pages (#1743, #1746, #1747, #1750,
  #1751).
- IAM Credentials: `generateIdToken`, `signJwt` and `signBlob`, beside `generateAccessToken`
  (#1747).
- **Service Usage** (`serviceusage.googleapis.com`) on `--port-serviceusage`, for `gcloud services`
  and Terraform's `google_project_service`. Disabling an API is recorded and not enforced (#1352,
  #1530).

#### Vertex AI and local AI

- **Embeddings**: a community ONNX conversion of EmbeddingGemma for text (#41), and one of
  EmbeddingGemma 2 for text, images, audio, video and PDFs, including `document_ocr` on scanned
  pages with Tesseract OCR (#1454, #1651, #1721–#1724, #1729, #1731–#1734, #1736, #1739). Both are
  labelled as community conversions, not Google artifacts.
- **`PredictionService` over gRPC**, for `cloud.google.com/go/aiplatform`: `Predict`, `RawPredict`,
  `GenerateContent`, `StreamGenerateContent`, `EmbedContent`, `Explain` with Sampled Shapley, and
  the streaming and direct predict methods, raw ones relayed to a container's `grpcPorts` (#1193,
  #1244, #1257, #1284, #1285, #1454, #1475, #1477).
- Local generation honours `temperature`, `topP`, `topK`, `seed`, `maxOutputTokens` and
  `stopSequences` on a newer LiteRT-LM, and `responseSchema` through constrained decoding; the
  console playground offers them (#1779, #1797).
- The local-AI runtime image is published with each release, `ghcr.io/cloudburrow/litert-lm:<tag>`,
  and a release CLI uses it by digest, so local generation no longer needs a checkout (#602).
- Console: model download, load and unload, an embedding view, and custom prediction requests from
  the playground (#869, #1305, #1306, #1396).

#### Console

- **A terminal in the top bar, like Cloud Shell** (#781, #834): a shell in a pod in the instance's
  cluster, never on this machine, from the pinned Cloud SDK image, with the instance's gcloud
  configuration and no credential. It has tabs, keeps its sessions across a reload, shows progress
  during the first image pull, and refuses any other origin (#824, #826).
- A screen for every service, and every feature reachable from it, checked by three parity audits
  (#782, #1552, #1591): edits, create options and IAM Permissions tabs across services (#784–#802,
  #852–#854, #1242); BigQuery, Firestore, Datastore, Bigtable, Spanner, Cloud SQL and Memorystore
  screens (#698, #868, #993–#999, #1207, #1343, #1358); fault injection, state save and load,
  reset, seed, and a Connect and About panel (#800–#802).
- Tested in headless Chrome in CI, at several viewport sizes and against a WCAG 2.1 AA audit (#594,
  #700, #1604).

#### CLI, tools and SDKs

- `--port-base` runs instances side by side, and `--cloudsql-connector` moves the Cloud SQL
  connector listener (#584, #1364).
- `cloudburrow seed` and `events`, `env --format kubernetes`, and endpoints injected into Cloud Run
  revisions; the metadata server and CLI-hosted APIs resolve from pods (#575, #576, #586, #707).
- `cloudburrow prefetch` and `up --offline` for air-gapped use (#604); see "Offline and air-gapped
  use" in [docs/install.md](docs/install.md#offline-and-air-gapped-use).
- Clusters are stamped with the CLI, node-image and Knative versions, and `up` reconciles them
  (#601). State written by v0.1.0, in the state directory and in a `state save` archive, loads in
  this release, Cloud Storage included; a nightly test upgrades a real v0.1.0 instance (#1605,
  #1606, #1714).
- `gcloud-setup` writes the overrides for every API the instance serves, and `cloudburrow
  terraform` sets the matching custom endpoints. Terraform is verified for the resources
  compatibility.md lists, and OpenTofu for the modules its tests apply (#682, #719, #1304, #1578).
- `--emulator-heap-mib` and `--bigquery-heap-mib` bound the emulators' memory (#1603, #1618).
- The Python suite covers the opt-in emulators, Cloud KMS, BigQuery and impersonation, and a new
  Node.js suite covers Storage, Pub/Sub, Cloud Tasks, Secret Manager and Firestore (#589, #592).

#### Releases

- A release is built only from a commit whose `ci-green` check passed, is published as a
  prerelease, and is marked latest and pushed to the Homebrew tap only after it smoke-installs on
  each platform's native runner (#596, #603, #680, #689).
  [docs/install.md](docs/install.md#a-release-failed-its-smoke-test) says how to withdraw a
  release.
- The macOS binaries are signed with a Developer ID certificate and notarized once the maintainer
  adds the Apple secrets. Until then, releases are unsigned and the release notes say so (#605).
  [docs/install.md](docs/install.md#gatekeeper) explains how to check a binary.
- Release notes come from this changelog, and [SECURITY.md](SECURITY.md) says how to report a
  vulnerability (#603).

### Changed

#### BigQuery

- **BigQuery serves every ACTIVE Resource Manager project, and only those** (#1764). v0.1.0 served
  one project. A project that Resource Manager does not have is now 404 "project … is not found",
  a project in `DELETE_REQUESTED` is 403, and `projects.list` lists Resource Manager's projects.
  Create a project in Resource Manager, or seed one, before using it in BigQuery.
- **A name without a project now resolves in the job's project** (#1784): `dataset.table`, views,
  functions, procedures and models, and the default dataset's `projectId`. Before, the first
  project to create an object of that name won.
- **A request with an access token the instance minted is checked against that account's roles**
  (#1767, #1774): `bigquery.jobs.create` on the job's project, and data, dataset, table, routine,
  model and job permissions, with inherited roles, IAM Conditions and authorized views. Refusals are
  403 `accessDenied`. Requests with no bearer token, or with the ADC fixture's token, are served
  as before.
- **Remote models need their connection's permissions** (#1765): `CREATE MODEL … REMOTE WITH
  CONNECTION` and every query of a remote model need `bigquery.connections.use` on the connection
  (403 otherwise), and need the connection's service account to hold `roles/aiplatform.user` on the
  model's project (400 otherwise). `WITH CONNECTION DEFAULT` uses the project's default
  connection, and creates it when the caller holds `bigquery.connections.create`. Remote models
  are new in this release (#1760); this changes how they answered before #1765.
- A `TIMESTAMP` literal with no time zone, and casts between dates, datetimes and timestamps, now
  use UTC as BigQuery does, not the emulator's America/Los_Angeles (#1188, #1189).
- `tables.get` and every job report times in milliseconds, not seconds (#971, #1310). A retried
  `jobs.insert` of an existing job ID is 409 duplicate, not 400 (#1622). An unknown table or
  dataset in a query is 404 `notFound`, not `jobInternalError` (#1582), and a failed query gives
  the same error through `jobs.query` and `jobs.insert` (#1581).
- Query results go to a hidden `_cloudburrow_query_results` dataset and expire after 24 hours or
  past 200 results, as BigQuery's anonymous datasets do. `jobs.getQueryResults` of an expired
  result is 404 (#1017, #1059, #1086).
- The emulator listens only on loopback in its pod, so pods reach it through the front's checks
  (#1114). Enabling BigQuery needs a CLI with the embedded emulator and storage server; a CLI built
  with a plain `go build` refuses `up` with BigQuery, and `doctor` reports it (#902, #1061). The CLI
  is about 86 MB larger.

#### IAM, projects and credentials

- **IAM policies are still not enforced, with five exceptions**, each recorded in
  [ADR-0006](docs/adr/0006-iam-policy-surface.md): BigQuery's per-project checks of minted tokens
  (above, #1767, #1774); BigQuery remote models' connection permissions (above, #1765);
  Memorystore for Redis Cluster and Valkey IAM auth (#1614); Firestore with MongoDB
  compatibility's token sign-in and command permissions (#1738); and IAM Credentials
  (`generateAccessToken`, `generateIdToken`, `signBlob`, `signJwt`, and the IAM API's deprecated
  `SignBlob` and `SignJwt`) on service accounts the IAM API created (#1747, #1751). All but the
  remote-model check accept only an access token this instance minted, for a principal holding the
  documented role. Calls as the instance's own account are checked no more than in v0.1.0.
- **One project number everywhere** (#1211, #1544): the metadata server's `numeric-project-id`,
  zone and machine type now carry the project's own number rather than `000000000000`, and
  Resource Manager v3 names a project `projects/{number}`, as Google does. A project recreated
  under a purged ID gets a new number.
- **Deleting a project keeps it in `DELETE_REQUESTED` for 30 days**, as on Google, instead of
  removing it at once. Its ID cannot be reused until it is purged, and the purge drops the
  project's state in every service (#1216, #1537, #1540–#1543, #1550).
- Cloud Tasks and Cloud Scheduler accept `oidcToken` and `oauthToken` and send a locally minted
  token, where v0.1.0 refused them (#1243).

#### Cloud Run

- Service accounts and Secret Manager, in-memory, Cloud SQL, NFS and Cloud Storage volumes are now
  mapped (#1297, #1346, #1448, #1474). VPC access, encryption keys, binary authorization,
  `executionEnvironment` and `sessionAffinity`, which v0.1.0 refused, are stored and returned but
  have no effect (#1346).
- A revision that fails at startup is reported after 240 s rather than Knative's 600 s (#568).

#### Other services

- Secret Manager refuses the create fields it would otherwise drop, compares request etags, and
  verifies and returns payload CRC32C (#580). Each version is now a Kubernetes Secret of its own,
  so `AddSecretVersion` no longer fails past about 900 versions (#1596).
- Cloud Tasks keeps `dispatch_deadline`, honours `max_retry_duration`, and refuses the fields it
  would drop (#578).
- A Pub/Sub instance needs a CLI with the embedded Linux binaries (`make build` or a release),
  because its front runs from the storage image (#873).
- Google's Java emulators (Pub/Sub, Firestore and Datastore) run with a 1 GiB heap by default, and
  the BigQuery emulator with a 512 MiB `GOMEMLIMIT`. A Pub/Sub emulator whose heap fills exits and
  restarts (#1603, #1618).
- `--mode ephemeral` also applies to Cloud KMS and Secret Manager state (#481, #483).
- REST error bodies carry Google's `status` field and `details` (#1470).

#### CLI

- `cloudburrow reset` resets a running instance through its admin API (#586).
- `up` creates the managed namespace whenever the cluster is up (#571), waits until Cloud SQL
  accepts a login and the cluster's DNS answers before it reports ready, and starts independent
  phases at the same time. A warm start takes about 29 s on macOS/arm64 (#1262, #1588, #1610,
  #1781).
- `stop`, `env` and `status` find an instance by its PID and start time, not by process name
  (#820). `env` and `status` report only the services and ports the named instance runs (#630,
  #652, #863).
- A CLI built without the embedded Cloud Storage server is refused before `up` creates a cluster,
  and `doctor` reports what is embedded (#686). `doctor` names the container engine and warns on
  unsupported ones (#712).
- CI builds the embedded BigQuery emulator once per workflow run, or restores it from a cache
  (#1087). `make bigquery-binaries BQENGINE_FLAGS=-prebuilt` checks binaries built elsewhere.

### Fixed

#### BigQuery

- Requests no longer slow down with every job: the emulator read every job it had run, with its
  results, on every request (#1086, #1103, #1133, #1661).
- The SQL engine no longer panics past 2 GiB of memory, and no longer grows by a whole builtin
  catalog at each DDL statement. An engine that does fail is restarted at once, and the front
  forgets the jobs it lost (#989, #1016, #1017, #1057, #1091).
- Table functions, nested RECORDs, NaN and ±Infinity values, non-UTF-8 BYTES, `-0`, INTERVAL signs
  and comparisons, NULL arguments, GEOGRAPHY text and `TO_JSON_STRING` now give BigQuery's answers
  (#900, #1047, #1066, #1075–#1077, #1109, #1116, #1119–#1121, #1126–#1128).
- CSV loads no longer drop the first row as a header, failed jobs no longer read back as
  succeeded, `IF NOT EXISTS` of an existing table does nothing, and a failed script keeps the
  statements before the failing one, as BigQuery does (#931, #932, #934, #935, #955).
- A table ID used in two datasets reads the right table in `tabledata.list`, queries and the
  Storage Read API (#1015, #1032, #1046).
- A `jobs.insert` with no `jobReference` no longer answers 500, and `jobs.list` honours its
  paging and filters (#972, #973).
- Storage Read API reads of REPEATED columns no longer crash the emulator, and Avro reads work in
  a project whose ID has a hyphen (#1095, #1098).

#### Pub/Sub

- `/admin/reset` deletes schemas too (#889).
- Updated expiration policies survive a restart of the front, REST answers over 4 MiB pass
  through, and `GetSubscription` no longer counts as activity (#898, #926, #1039).
- The emulator's memory no longer rises for the length of a long run (#1603, #1619).

#### Cloud Run and Cloud Tasks

- A task deleted during its dispatch attempt is no longer recreated by the attempt (#656).
- Console actions on Cloud Run no longer dial a fixed port when the Run port is OS-assigned
  (#646).

#### Other services

- Bigtable answers `UNIMPLEMENTED` for the 15 RPCs that crashed its emulator pod (#1206), and its
  pod no longer reaches `dl.google.com` on every start (#611).
- Cloud KMS and Secret Manager no longer hold their lock across one Kubernetes read per record, so
  requests no longer time out on a large instance (#1232).
- Cloud SQL in ephemeral mode keeps a created instance's data across a server restart (#1740).
- Resource Manager's `Stop` waits for every call's handler, so a call's trace span is no longer
  cut short (#1803).
- `up` over a cluster made before the builtin Cloud Storage server removes the old server instead
  of crash-looping (#780).
- The console loads back an archive that its own **Save state** wrote, over the upload limit
  (#1250), and long monospace text no longer pushes a 320 px page sideways (#1637).

#### CLI, networking and releases

- Port forwarding replaces a dead tunnel on evidence rather than on one client's failure, retries a
  launch that does not take, and notices a pod that restarted its containers (#526, #566, #572).
- **The setup-cloudburrow action works with the CLI it installs** (#679): it passes only the flags
  that CLI has, finds its own files outside composite actions, and is self-tested against the
  newest release. [docs/ci.md](docs/ci.md#which-cli-versions-an-action-ref-supports) has the table.
- **Both Linux release archives are statically linked** (#714): every release CLI is built with
  `CGO_ENABLED=0`, and the release checks it. HTTP targets under `.localhost` are dialled on
  `127.0.0.1` without a DNS lookup.
- With Cloud Run, `up` checks that the kind gateway can be bound, and otherwise names the engine
  and the workaround (#712). See [docs/install.md](docs/install.md#container-engines).

### Security

- Every `/admin` route needs the instance's admin token, because a cluster workload on Docker
  Desktop can reach the host's loopback ports (#553).
- Every HTTP listener refuses a `Host` that is not an IP address, `localhost`, a `.localhost`
  name or one of the instance's own names, answering 421. This is the DNS-rebinding defence, and
  it covers the tunnels to the HTTP emulators and the fronts in their pods (#676, #725, #1587).
- **Every listener now checks `Origin`** (#1586): a browser request from an origin that is not
  loopback, the listener's own, or one named with `--cors-allow-origin` is 403 with no CORS
  headers. A cross-site form post could otherwise create resources. The Pub/Sub and Firestore
  emulators' permissive CORS is blocked at the tunnel. Cloud Storage's JSON API, which allowed any
  origin as Google's does, follows the same rule (#677). A request with no `Origin`, as the SDKs and
  `curl` send, is unaffected.
- A discovered `cloudburrow.json` can no longer set `allowRemote` or a non-loopback
  `bindAddress`, and a directory's config file and hooks run only once that directory is trusted
  (#598).
- `up` tightens an existing instance directory to mode 0700, and log redaction now covers quoted
  JSON tokens, bare bearer tokens and PEM key bodies (#1586). [docs/security.md](docs/security.md)
  describes the model and each check.
- The terminal's WebSocket is refused to any other origin, host or remote peer (#781).
- Releases build with Go 1.27.4, and dependencies with known reachable vulnerabilities were updated
  (#264, #1175, #1178).

### Removed

- The community Cloud Storage emulator v0.1.0 ran, replaced by CloudBurrow's own server (#519).
- Google's product icons in the console, replaced by CloudBurrow's own marks (#684).
- About 59 MB of committed build output; `make build` and releases build the embedded servers
  (#585).
- Java from the support matrix's planned languages: no Java suite is planned (#718).

## [0.1.0] - 2026-09-25

The first release: a local Google Cloud emulator that runs in a local Kubernetes cluster and is
driven through the official Google Cloud SDKs. What is and is not supported is recorded per
operation in [docs/compatibility.md](docs/compatibility.md) and summarised in
[docs/status.md](docs/status.md).

### Added

- **A CLI and an owned local Kubernetes cluster**: `up`, `status`, `stop`, `reset`, `delete`,
  `env`, `doctor`, `logs`, `wait`, `up --detach`, `status --format json`, `diagnose`,
  `gcloud-setup` and `gcloud-teardown`, and `cloudburrow terraform` (#53, #54, #89, #293, #305,
  #325, #326, #327, #331).
- **Services started by default**: Cloud Storage, with notifications to Pub/Sub (#95); Pub/Sub,
  on Google's emulator; Cloud Tasks with HTTP dispatch and retry (#66, #67, #322); Cloud Run v2
  backed by Knative Serving, including revisions and updates (#68, #299, #300); and Secret
  Manager over gRPC and JSON, backed by Kubernetes Secrets (#93, #94).
- **Opt-in services** with `--services`: Firestore, Datastore, Bigtable and Spanner on Google's
  emulators (#75, #371); BigQuery on a community emulator (#323); Cloud SQL for PostgreSQL and
  MySQL data planes (#122, #297, #311); Memorystore on Valkey (#296); Cloud Scheduler (#302);
  Cloud Logging write and read (#304); and Cloud KMS with symmetric keys, Encrypt and Decrypt,
  the version lifecycle and REST transcoding (#385–#424). Cloud KMS is not a security boundary.
- Resource Manager v1 and v3 projects (#298, #301), local credentials and a GCE metadata server
  (#92), and IAM Credentials token generation from the local signer (#303).
- IAM policies stored, never enforced, on Secret Manager secrets and Cloud Tasks queues
  (ADR-0006, #308, #365, #366).
- **Vertex AI on local runtimes**: a `generateContent` subset verified through the official
  `genai` SDK (#105, #106) and custom prediction containers (#90).
- **A local web console** laid out after the Google Cloud console, with detail pages, actions
  where the backend supports them, SQL and query editors, Kubernetes views, metrics, a Logs
  Explorer and a request log (#97 onward).
- An admin API for reset, seed and event inspection (#70, #317, #319, #320, #334), state save
  and load (#338, #340), lifecycle hooks (#333), fault injection (#306), request logging
  (#314), request metrics (#341) and OpenTelemetry traces (#313, #379).
- The setup-cloudburrow GitHub Action (#330), `env --format terraform` and
  `--format docker-compose` (#332).
- SDK compatibility suites for Go and Python (#56, #335), and per-service API coverage generated
  from the proto surface (#337).
- Release packaging: archives for macOS and Linux on arm64 and amd64 with build attestations,
  one `checksums.txt`, a Homebrew formula and an installer that refuses an archive it cannot
  verify (#71, #324).

[Unreleased]: https://github.com/cloudburrow/cloudburrow/compare/v1.0.0...HEAD
[1.0.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.15.0...v1.0.0
[0.16.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/cloudburrow/cloudburrow/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/cloudburrow/cloudburrow/releases/tag/v0.1.0
