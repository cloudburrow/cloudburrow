# Configuration

CloudBurrow resolves configuration from four sources. Precedence, highest first:

```
flags  >  environment  >  config file  >  defaults
```

A flag only participates when it is actually present on the command line, so an unset flag
never overwrites an environment variable with its zero value.

The config file is located by the same rule: `--config`, then `CLOUDBURROW_CONFIG`, then
`./cloudburrow.json` when it exists. A file named explicitly but missing is an error; the
conventional `./cloudburrow.json` is skipped silently when absent. Unknown keys are rejected
rather than ignored, because a silently dropped typo sends you debugging the wrong thing.

**A config file cannot expose the emulator.** `allowRemote: true` in any config file is refused:
only `--allow-remote` or `CLOUDBURROW_ALLOW_REMOTE=true` confirm a non-loopback bind. A
`./cloudburrow.json` that `up` found in the working directory cannot set a non-loopback
`bindAddress` either; pass `--bind-address` (or `CLOUDBURROW_BIND_ADDRESS`). A file you name with
`--config` or `CLOUDBURROW_CONFIG` may set one, but it still needs the flag or variable to confirm
it. A cloned repository's file therefore cannot put the emulator on your network
([Exposure](#exposure)). For the same reason a discovered file cannot set
`storage.corsAllowOrigins`, which lets other web sites call Cloud Storage from your browser
([Browser access to Cloud Storage](#browser-access-to-cloud-storage)).

**A discovered `./cloudburrow.json` must be trusted before `up` uses it**, as must hooks you did
not name; see [Trust](#trust). A file named with `--config` or `CLOUDBURROW_CONFIG` is your own
choice and needs no trust record.

Configuration is fully validated **before a cluster is created or a port is bound**, and
**all problems are reported at once** rather than one per restart.

## Prerequisites

| Tool | Why | Notes |
|---|---|---|
| Docker | Runs the cluster nodes | Docker Desktop (macOS) or Docker Engine (Linux). Checked only when a command needs it. |
| kind | Creates the cluster | v0.33.0 is the tested version. |
| kubectl | Talks to the cluster | Used for readiness, version and namespace operations. |

`arm64` and `amd64` are both supported; the pinned `kindest/node` image publishes both.

**Node privileges are not pod privileges.** The kind node runs as a privileged container —
that is how kind works, and it is unavoidable. It says nothing about your workloads:
application pods get no host mounts, no Docker socket and no privileged mode by default.

## Commands

| Command | Meaning |
|---|---|
| `env` | Print the environment that points Google tooling at this instance. **Fails, printing nothing, when the instance is not running**; `--offline` prints the configured endpoints instead ([`cloudburrow env`](credentials.md#cloudburrow-env)). **Changes nothing** beyond writing the credentials fixture. |
| `doctor` | Check workstation prerequisites. **Changes nothing.** Exits non-zero only on problems that will stop `up`. |
| `diagnose` | Write a redacted bundle for a bug report (`-o bundle.tar.gz`): version, configuration, doctor, readiness, status, the cluster's stamped and pinned versions, pods, events, recent logs and admin events, with `manifest.json` recording every step that failed or was skipped. It never reads the kubeconfig's contents, Kubernetes Secrets, the ADC key, Secret Manager payloads or Cloud KMS key material, and pod env values are removed. Works against a stopped instance with configuration and doctor output only. |
| `up` | Create the environment if absent, install components, wait for readiness, report endpoints. Runs in the foreground; `--detach` runs it in the background. |
| `trust` | Trust this directory's `./cloudburrow.json` and the hooks you did not name, as they are now; `up --trust` does the same and starts. See [Trust](#trust). |
| `wait` | Wait until a running instance is ready. **Changes nothing.** |
| `logs` | Print emulator, component and Cloud Run workload logs. **Changes nothing.** |
| `state save <file>` / `state load <file>` | Save the running instance's Cloud Storage, Cloud Tasks, Cloud Scheduler, Secret Manager, project and Cloud SQL (PostgreSQL) state to an archive, or replace it with one. See [compatibility.md](compatibility.md#state-snapshots) for what is captured. **The archive holds secret values.** |
| `status` | Report the configured instance, its endpoints, per-service persistence, and the emulator builds it runs (patched, or Google's stock Spanner emulator, #2392). `--format json` for a script (below). |
| `stop` | End the running `up`, if any, then stop the cluster **without destroying it.** State a backend persists survives. The images CloudBurrow built into the host's Docker for the instance are removed ([Docker images and volumes](#docker-images-and-volumes)). |
| `reset` | Destroy CloudBurrow-managed state, **keeping the cluster.** Cancels work before deleting state. With an `up` running it goes through the [admin API](#admin-api) (`--service`, `--project`, `--reseed`), so pods and port-forwards stay up; with none running it deletes the managed namespace. |
| `seed <file>` | Create the resources in a [seed document](#admin-api) in the running `up`. `--if-not-exists` skips resources that exist. |
| `events` | Print the running `up`'s recent [admin events](#admin-api), newest first (`--service`, `--kind`, `--since 10m`, `--limit`, `--format json`). **Changes nothing.** |
| `delete` | Destroy the cluster CloudBurrow created. |
| `cloud` | Run the instance's compute on a VM in your own AWS account or Azure subscription: `cloud connect aws\|azure`, `disconnect`, `create`, `status`, `scale`, `start`, `stop`, `delete`, `resources`. **Creates billed resources in your cloud account** (it shows the price first). See [Bring your own cloud](#bring-your-own-cloud) and [byoc.md](byoc.md). |
| `gc` | List the Docker images and volumes past CloudBurrow builds left behind; `--yes` removes them. See [Docker images and volumes](#docker-images-and-volumes). |
| `storage-server` | Run CloudBurrow's own Cloud Storage server alone (`--listen`, default `127.0.0.1:4443`; `--host` for virtual-hosted XML; `--allow-remote` for a non-loopback address; `--credentials DIR` to be its own credential issuer, below). It is built to Google's spec (#485) and is what `up` runs in the cluster (#514, #519): every JSON API method from Google's discovery document is routed, and each one not built answers **501 `notImplemented`** naming it; XML requests answer an XML `<Error>`. It is the Cloud Storage `up` serves; methods it has not built answer 501, and [compatibility.md](compatibility.md) lists which are Verified. |

### Running in the background

`up` hosts Cloud Tasks, Secret Manager, the metadata server and every port-forward in its own
process, so it keeps running. `up --detach` starts it in the background, in a session of its own
so it outlives the shell, and **returns only once `/readyz` answers 200**. Output goes to `up.log`
in the instance directory. On failure, or when `--detach-timeout` (default `10m`) passes, it
prints the tail of that log. A half-started process is terminated rather than left behind. For an
instance that is already running, `up --detach` does nothing, and still exits 0 only once the
instance is ready. A foreground `up` for a running instance is refused.

Each running `up` records its pid and control address in `up.json` in the instance directory,
which serves as its pidfile. `stop` sends that process SIGTERM, waits for its bounded drain, and
removes the file, then stops the cluster. Before signalling, it checks that the pid is still a
CloudBurrow process, so a stale file cannot lead it to signal a pid the system has since reused.

Each running `up` also records its state directory in a per-user registry,
`~/.cloudburrow/.running/<name>.json`, whatever `--state-dir` it was given (#2576). So `stop
--name <name>` and `delete --name <name>` find an instance's `up` without its `--state-dir`: they
say `instance <name> runs with state directory <dir>` and act on that directory. When
`--state-dir` (or `CLOUDBURROW_STATE_DIR`, or a config file's `stateDir`) names another directory
than the running `up`'s, they refuse, naming the `up`'s, and stop nothing; so they do for an `up`
of the instance that a CloudBurrow before #2576 started with another state directory, which they
find by its command line. Neither ever stops the cluster under an `up` it did not stop.

`wait [--timeout 5m]` polls `/readyz`. It finds the control port in `up.json`, so an OS-assigned
one works, and prints the per-component breakdown. `up --detach` exits with the same codes:

| Exit | Meaning |
|---|---|
| `0` | Ready: every component started. |
| `1` | Failed: a component failed, or the process exited during startup. |
| `2` | Timed out while starting; the components not yet ready are named. (`2` is also a usage error, as for every command.) |

```sh
cloudburrow up --detach --services storage,pubsub
eval "$(cloudburrow env)"
go test ./...
cloudburrow stop
```

### Logs

`cloudburrow logs` prints what the instance's pods and its own in-process services have logged:

```sh
cloudburrow logs                                  # everything of this instance's, in time order
cloudburrow logs --service pubsub --tail 20
cloudburrow logs --service run --resource hello --follow
cloudburrow logs --service tasks --since 10m      # an in-process service: its lines of up.log
cloudburrow logs --format json                    # one object per line
```

- **Emulators and components:** pods in the managed namespace labelled `cloudburrow.dev/owned`,
  every container by name.
- **Cloud Run services:** only Knative services labelled as this instance's, found by their
  Cloud Run name.
- **The services `up` serves itself** (Cloud Tasks, Secret Manager, Cloud KMS, Cloud Scheduler,
  Cloud Logging, Resource Manager and the metadata server) log to `up.log` in the instance
  directory. It's timestamped, written by a detached `up` and teed by a foreground one, so
  `--since` applies to it as well. `--service kms` (and the others) shows that service's request
  lines, `<service>.<Method> => <CODE>`; failed calls are logged at `info`, every call at
  `--log-level debug`. The metadata server writes no request lines, so `--service metadata`, like
  `--service cloudburrow`, shows the whole of `up.log`.
- **Cloud Run** is both: `--service run` shows the adapter's request lines from `up.log` and every
  one of this instance's Cloud Run services' pods; `--resource` narrows it to one service's pods.

**It reads only this instance's cluster:** every kubectl call passes the instance's own
`--kubeconfig`, and `KUBECONFIG` is removed from kubectl's environment, so no other context can be
reached. Credentials in a line are redacted as the console redacts them. It exits non-zero, saying
so, when the instance is not running. `--follow` streams until interrupted and exits 130.
### Status for scripts

`cloudburrow status --format json` prints one versioned object with:
- the instance, project, mode and bind address;
- the control, console and ingress URLs;
- the cluster's state and, when it is running, the versions it is stamped with
  (`cluster.versions`: CLI, node image, Knative; `stamped` is false for a cluster from before the
  stamp) beside this CLI's pins (`cluster.pinned`); see [Upgrading](install.md#upgrading);
- **each enabled service**: its host endpoint (the bound one when running), the environment
  variable that points a client at it, its persistence, whether it is ready, and if not, the
  components it is waiting for;
- the per-component readiness from `/readyz`;
- `allow_unconfined_containers`: whether the instance was started with
  `--allow-unconfined-containers` (#2162);
- `emulators`, for a running instance (#2392): the build of each emulator CloudBurrow builds an
  image for, `"build": "patched"` with its `version` and `image`, or `"build": "stock"` when the CLI
  embeds no patched Spanner emulator and its pod runs Google's image, with the missing `archive`,
  the `fetch` command, the `reason` and what `breaks`. The human `status` prints the same under
  `emulators`, and, with no instance running, what `up` would run with this CLI
  ([install.md](install.md#the-spanner-emulator-is-stock)).

`schema_version` changes when a field is removed, renamed or changes meaning. A new optional
field, such as `hooks`, is added without changing it. It is `2` since the cluster's versions were
added (#601). Golden files in `cmd/cloudburrow/testdata`
pin the shape.

```sh
cloudburrow status --format json | jq -r '.services[] | select(.id=="storage") | .endpoint'
```

Unlike the human form, which prints the same as before and always exits 0, the JSON form exits
with the state:

| Exit | `state` | Meaning |
|---|---|---|
| `0` | `ready` | The instance is running and every component is ready. |
| `2` | — | Usage error. |
| `3` | `not_running` | No `up` is running for this instance. |
| `4` | `starting` or `failed` | An `up` is running, but not every component is ready. |

**These three are distinct and none implies another.** `stop` is not `delete`, and `reset`
does not remove the cluster. Only `reset` and `delete` destroy anything.

With an `up` running, `reset` is `POST /admin/reset` on it (#586): each service clears its own
state through its own API, and the cluster, its pods and the port-forwards are untouched, so
the instance keeps serving. `--service`, `--project` and `--reseed` scope it as the
[admin API](#admin-api) describes; they need a running `up`, and without one are refused
rather than widened into a full wipe.

With no `up` running, `reset` deletes the managed namespace only. It refuses any namespace that
does not carry `cloudburrow.dev/owned=true`, and refuses `default`, `kube-system`, `kube-public`
and `kube-node-lease` outright — so it can never remove something CloudBurrow did not create.

`up` is idempotent. Against a running cluster it does nothing but refresh the kubeconfig;
against a stopped one it **starts** rather than recreates, so volumes and workloads survive.

## Endpoints and SDK configuration

Every backend has **two addresses, and they are not interchangeable**:

| Caller | Address form |
|---|---|
| A client on your machine | `127.0.0.1:<port>` |
| A workload inside the cluster | `<service>.<namespace>.svc.cluster.local:<port>` |

A pod's loopback is the pod itself, so handing a workload the host address produces a
connection that cannot be made. `cloudburrow up` prints both forms for every service.

**Of the default services, only Cloud Storage and Pub/Sub have an emulator variable:**

| Service | Variable | Value |
|---|---|---|
| Cloud Storage | `STORAGE_EMULATOR_HOST` | `http://127.0.0.1:<port>` — **with the scheme** |
| Pub/Sub | `PUBSUB_EMULATOR_HOST` | `127.0.0.1:<port>` — bare host:port |
| Cloud Tasks | **none exists** | explicit endpoint in client options |
| Cloud Run | **none exists** | explicit endpoint in client options |
| Secret Manager | **none exists** | explicit endpoint in client options |

The opt-in Firestore, Datastore, Bigtable and Spanner emulators have their own
(`FIRESTORE_EMULATOR_HOST`, `DATASTORE_EMULATOR_HOST`, `BIGTABLE_EMULATOR_HOST`,
`SPANNER_EMULATOR_HOST`), exported by `cloudburrow env` when the service is enabled.

With Spanner enabled, `cloudburrow env` also exports `SPANNER_DISABLE_BUILTIN_METRICS=true`.
Every official Spanner client (Go, Java, Python, Node) otherwise exports built-in metrics to
Google's Cloud Monitoring (`monitoring.googleapis.com`) once a minute, whatever endpoint it
dials, unless it reads `SPANNER_EMULATOR_HOST`; a client given an endpoint of its own does
not. The Bigtable clients have no such variable: `BIGTABLE_EMULATOR_HOST` turns their metrics
off in Go, Java and Python. Node's `@google-cloud/bigtable` (7.5.1) exports whether it is set
or not: pass `metricsEnabled: false` to `new Bigtable()`. A Go client given an endpoint
directly needs `bigtable.ClientConfig{MetricsProvider: bigtable.NoopMetricsProvider{}}`, and a
Go Cloud Storage gRPC client `storage.WithDisabledClientMetrics()` unless it reads
`STORAGE_EMULATOR_HOST_GRPC`.

The storage value carries a scheme because the official clients disagree: Python uses the
value verbatim and requires one, while Go prepends `http://` when it is absent. The form with
a scheme satisfies both.

Cloud Tasks, Cloud Run and Secret Manager have no emulator variable in any official client. That is a real
ergonomic limit of redirecting Google SDKs locally, not something CloudBurrow can paper over.

### Other output formats

`cloudburrow env --format <format>`:

| Format | For |
|---|---|
| `shell` (default) | `eval "$(cloudburrow env)"` |
| `plain` | `KEY=value` lines: **the `docker run --env-file` format**, and dotenv loaders that take the same |
| `json` | A script, with `jq` |
| `terraform` | `eval "$(cloudburrow env --format terraform)"` before `terraform`. It exports the google provider's own variables: `GOOGLE_PROJECT`, `GOOGLE_CREDENTIALS` naming the instance's credentials fixture (the provider exchanges it at the instance's token endpoint), `unset GOOGLE_OAUTH_ACCESS_TOKEN` (before #3413 it exported the literal `owner`, which every API now refuses), and `GOOGLE_*_CUSTOM_ENDPOINT` **only for services whose Terraform support is Verified** in compatibility.md. The same table drives `cloudburrow terraform`, and other enabled services are named in a comment. |
| `docker-compose` | An `environment:` map to paste under a service, with loopback addresses rewritten to `host.docker.internal`. `GOOGLE_APPLICATION_CREDENTIALS` is left out because it names a host path. |
| `kubernetes` | A container's `env:` list of **in-cluster** addresses, for a pod in the instance's cluster; see below. |

#### `--format kubernetes`

An `env:` list to paste under a container in a Kubernetes manifest — a list rather than a
ConfigMap, so it needs no second object to apply and keep in step. It holds, for every service
**the running instance** recorded as bound (not whatever this invocation's `--services` says):

| Variable | Value |
|---|---|
| `STORAGE_EMULATOR_HOST` | `http://storage.<namespace>.svc.cluster.local:<port>` |
| `PUBSUB_EMULATOR_HOST`, `FIRESTORE_`, `DATASTORE_`, `BIGTABLE_`, `SPANNER_EMULATOR_HOST` | `<service>.<namespace>.svc.cluster.local:<port>` |
| `CLOUDBURROW_BIGQUERY_ENDPOINT`, `CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT` | the BigQuery emulator's Service, whose REST port is the validating front in the emulator's pod (#902) |
| `CLOUDBURROW_TASKS_ENDPOINT`, `_SECRETMANAGER_`, `_KMS_`, `_SCHEDULER_`, `_LOGGING_`, `_RESOURCEMANAGER_ENDPOINT` | `cloudburrow-host.<namespace>.svc.cluster.local:<port>`, when Cloud Run is enabled ([networking.md](networking.md#reaching-your-machine-from-a-pod)) |
| `GCE_METADATA_HOST` | the metadata server at `cloudburrow-host`, likewise |
| `GOOGLE_CLOUD_PROJECT` | the instance's project |

A service with no address a pod can use is left out rather than given a host address: a
CLI-hosted service without Cloud Run, Cloud SQL, Memorystore. **No credential is included**:
`GOOGLE_APPLICATION_CREDENTIALS` names a host path, and a pod asks the metadata server for a
token instead.

It needs a running instance, and **`--offline` is refused** for this format: the CLI-hosted
services' in-cluster addresses are what a running `up` published, which configuration cannot
know.

**Cloud Run services deployed through CloudBurrow are given these already** (#576), in every
revision and job task, with `GOOGLE_CLOUD_PROJECT` set to the service's own project. A variable
the service sets itself wins over an injected one of the same name. The Cloud Run API —
`GetService`, `ListServices`, `GetRevision`, and jobs and executions — reports **only the
service's own** variables, as Cloud Run keeps its platform variables (`K_SERVICE`, `PORT`) out of
the resource. So a Terraform plan sees no drift, and a read-modify-write client never sends an
injected value back to freeze it. To see what a revision was given, read the Knative Service:
`kubectl --kubeconfig <state>/<name>/kubeconfig -n default get ksvc <service> -o yaml` shows the
variables in the container's `env` and the record in the template annotation
`cloudburrow.dev/injected-env`.

**Whether a container can reach those addresses depends on the engine.** CloudBurrow binds
loopback by default.
- **Docker Desktop** (macOS, Windows): `host.docker.internal` reaches the host's loopback, so the
  compose map works as printed.
- **Linux:** `host.docker.internal` needs `extra_hosts: ["host.docker.internal:host-gateway"]`, and
  even then it reaches the host's bridge address, not its loopback. Either run the container with
  `network_mode: host` and use `plain` unchanged, or bind CloudBurrow to an address the bridge
  reaches, with the exposure warnings that apply ([Exposure](#exposure)).

With host networking, `plain` works as an `--env-file` as it stands. The compat suite proves it on
Linux (`TestAContainerListsBucketsFromPlainEnvFile`). To check by hand on Docker Desktop, where host
networking does not reach the host's loopback, use the compose map's rewritten addresses:

```sh
cloudburrow env --format plain | sed 's#127.0.0.1#host.docker.internal#g' > cb.env
docker run --rm --env-file cb.env -e TOKEN="$(gcloud auth print-access-token)" --entrypoint sh curlimages/curl -c \
  'curl -fsS -H "Authorization: Bearer $TOKEN" "$STORAGE_EMULATOR_HOST/storage/v1/b?project=$GOOGLE_CLOUD_PROJECT"'
```

## Lifecycle hooks

Scripts in the hooks directory run on the host when the instance becomes ready and before it stops:

```
.cloudburrow/hooks/          # --hooks-dir, CLOUDBURROW_HOOKS_DIR, config "hooksDir"
  ready.d/
    10-buckets.sh            # run once every component has started
    20-topics.sh
  shutdown.d/
    10-export.sh             # run before anything is stopped
```

- **When.** `ready.d` runs on **every `up`**, once every component has started, so a script must
  be safe to run again. `/readyz` turns green only once the ready hooks have finished, so `wait`
  and `up --detach` return after them. `shutdown.d` runs when `up` is stopping, whether by `stop`,
  Ctrl-C or SIGTERM. It runs before anything is stopped, while storage, Pub/Sub and the cluster
  still answer.
- **What.** Every executable file in the stage directory, in lexical order of its name. A file
  that is not executable is listed as skipped, not run. A missing directory runs nothing.
- **Environment.** A minimal environment, not `up`'s own: of `up`'s environment only `PATH`,
  `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `LC_*`, `TMPDIR`, `TERM` and `TZ`, plus the
  variables named by `--hook-env` (`CLOUDBURROW_HOOK_ENV`, config `hookEnv`; comma-separated, for
  example `--hook-env RUNNER_TEMP,KUBECONFIG`). Nothing else your shell holds, such as tokens or
  cloud credentials, reaches a hook. On top of that, every variable `cloudburrow env` prints for
  this instance, with the ports it actually bound, so `STORAGE_EMULATOR_HOST`,
  `PUBSUB_EMULATOR_HOST`, `GOOGLE_CLOUD_PROJECT` and `GOOGLE_APPLICATION_CREDENTIALS` point at
  this instance whatever the shell or `--hook-env` had. The working directory is the stage
  directory.
- **Credentials.** Every API needs a credential the instance issued (#3413), and a hook gets the
  same ones `env` exports. Client libraries use `GOOGLE_APPLICATION_CREDENTIALS`. gcloud uses
  `CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE`, and bq uses it with `BIGQUERYRC`, so they work in a
  hook unchanged. A hook that calls the REST API with curl must send a token itself. With gcloud
  installed, use `-H "Authorization: Bearer $(gcloud auth print-access-token)"`. Without it,
  refresh the gcloud credential at the instance's token endpoint, as gcloud does:

  ```sh
  refresh=$(sed -n 's/.*"refresh_token": *"\([^"]*\)".*/\1/p' "$CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE")
  token=$(curl -fsS "$CLOUDSDK_AUTH_TOKEN_HOST" --data-urlencode grant_type=refresh_token \
    --data-urlencode "refresh_token=$refresh" | sed -n 's/.*"access_token": *"\([^"]*\)".*/\1/p')
  curl -fsS -H "Authorization: Bearer $token" "$STORAGE_EMULATOR_HOST/storage/v1/b?project=$GOOGLE_CLOUD_PROJECT"
  ```

  A request with no token is answered 401, as Google answers it.
- **Trust.** Hooks in a directory you named, with `--hooks-dir`, `CLOUDBURROW_HOOKS_DIR` or
  `hooksDir` in a file you named with `--config`, run as given. The default `.cloudburrow/hooks`,
  or a `hooksDir` from a discovered `./cloudburrow.json`, comes with the checkout, so `up`
  refuses to start until you have trusted its scripts; see [Trust](#trust).
- **Failure.** Each script has a time limit (`--hook-timeout`, default `5m`). A script that exits
  non-zero is reported with its name and exit status. One that runs past its limit is killed,
  together with anything it started, and reported. **Either way, the remaining scripts still
  run**, and the instance stays up.
- **Output.** Each line is prefixed with `[ready.d/<name>]` in `up`'s output, and so in `up.log`
  and `cloudburrow logs --service cloudburrow`. The outcomes are listed by `cloudburrow status`,
  in the `hooks` field of `status --format json`, and as the `init` readiness component.
- **Where they run.** On the host, as you, never in the cluster. A hook gets no cluster
  credentials or Docker socket it did not already have.

## Trust

`up` acts on two things a directory can carry without your naming them: `./cloudburrow.json`,
which chooses images, paths and ports, and the scripts in `.cloudburrow/hooks` (or the `hooksDir`
that file sets), which run on your machine as you. Running `up` in a cloned repository is then
the same as running its `make`: you would be running its code. So the first `up` in such a
directory lists them and exits non-zero, before a cluster, port or file is created:

```
cloudburrow: not trusted: /src/app has files `up` would act on that you have not trusted:
  config  /src/app/cloudburrow.json
  hook    /src/app/.cloudburrow/hooks/ready.d/10-buckets.sh
```

Read them, then run `cloudburrow trust` (or `cloudburrow up --trust`, which also starts). The
record is a SHA-256 of the files' paths, executable bits and contents, kept per directory in
`trust.json` in the state directory (`~/.cloudburrow`, or the one `--state-dir` or
`CLOUDBURROW_STATE_DIR` names; never one the discovered file chose, which would let a repository
vouch for itself). Editing a script, adding one, making a file executable or changing the config
file asks again. Only scripts that would run count: a file that is not executable is not listed.

What you name yourself needs no record: a config file given with `--config` or
`CLOUDBURROW_CONFIG`, and hooks given with `--hooks-dir`, `CLOUDBURROW_HOOKS_DIR` or `hooksDir` in
such a file. That is how CI passes its fixtures (`--hooks-dir test/compat/testdata/hooks`). The
check runs when `up` starts; a script edited while the instance is running is not checked again
until the next `up`.

## Cluster ingress

`--port-ingress` (default `9080`, `CLOUDBURROW_PORT_INGRESS`) publishes the Knative gateway
on the host, so a browser can open a Cloud Run service URL without a `Host` header or a
port-forward. Unlike the SDK endpoints, which are port-forwards, this is a real published
port on the cluster node — **and it is fixed when the cluster is created.**

Changing it requires `cloudburrow delete` then `cloudburrow up`. `up` reports an
unpublished gateway explicitly rather than leaving a port that refuses connections.

`--port-ingress 0` publishes nothing: kind cannot be asked to choose a host port and report
it back, so an OS-assigned ingress port is not offered.

Services are named `<service>.<namespace>.cloudburrow.localhost`. See
[networking.md](networking.md) for what resolves that, and for the `Host`-header path that
always works.

## Secret Manager

`--port-secrets` (default `9006`, `CLOUDBURROW_PORT_SECRETS`) serves Secret Manager v1 over
**gRPC and JSON on the same port**, as Google's own endpoint does. It is in the default
service set; `--services` can exclude it.

Payloads are stored as **Kubernetes Secrets in the workload namespace**, which is what lets a
Cloud Run revision reference one with `valueFrom.secretKeyRef`. They cannot live in the
managed namespace: a `secretKeyRef` cannot cross namespaces. `cloudburrow reset` removes them
through the running `up`'s Secret Manager, or, with none running, by ownership label rather
than by namespace.

**It is not a secret store.** Every call needs a credential the instance issued (#3413), but any
process running as you can read the instance's credentials, so anything written there is readable
by it. It exists so an application whose code
fetches configuration from Secret Manager can run locally. See
[compatibility.md](compatibility.md#secret-manager--googlecloudsecretmanagerv1).

## Cloud KMS

`--port-kms` (default `9018`, `CLOUDBURROW_PORT_KMS`, `endpoints.kms` in the config file)
serves Cloud KMS v1 over gRPC, and Encrypt and Decrypt over JSON too, on the same port. It is opt-in: `--services kms`.
`cloudburrow env` exports `CLOUDBURROW_KMS_ENDPOINT` for `option.WithEndpoint`.

Key rings, keys, versions and their key material are stored as **Kubernetes Secrets labelled
`cloudburrow.dev/service=kms` in the managed namespace**. `cloudburrow reset` deletes the keys,
through the running `up` or, with none running, with that namespace: ciphertext encrypted before
a reset cannot be decrypted after it. `up` prints which store is in use.

**It is not a key management system.** Key material is kept in those Secrets, encrypted only at
rest in the cluster's etcd (#3385), so anyone who can read them through the cluster, or reach the endpoint, can use or read every key. There is no HSM,
no external key manager, and IAM is not enforced. It exists so an application that encrypts
with Cloud KMS can run locally. Never use it to protect real data. See
[compatibility.md](compatibility.md#cloud-kms--googlecloudkmsv1).

## Opt-in emulators and their variables

`--port-firestore` (default `9010`), `--port-datastore` (`9011`), `--port-bigtable` (`9012`) and
`--port-spanner` (`9013`, and `--port-spanner-rest` `9022` for its REST API), `--port-firestore-mongodb` (`9026`, Firestore with MongoDB compatibility), `--port-bigquery` (`9014`), `--port-bigquery-storage` (`9015`) and
`--port-memorystore` (`9016`), `--port-cloudsql-mysql` (`9017`) and `--port-cloudsql` (`9019`) —
with `CLOUDBURROW_PORT_FIRESTORE` and so on, and config keys `endpoints.firestore` etc. — are the
host ports of the opt-in emulators. They are fixed so that
`cloudburrow env`, a separate process, can export each enabled emulator's `*_EMULATOR_HOST` with
the address `up` binds. Set one to `0` for an OS-assigned port, and `env` will leave that variable
out and say so on stderr: an empty or guessed value would send the client to real Google.

**Memorystore** (`--services memorystore`) is exported as `REDIS_HOST` and `REDIS_PORT`, the
variables Redis clients read by convention; no Google library reads them, because an application
reaches Memorystore with an ordinary Redis client. See [memorystore.md](memorystore.md).

**Cloud SQL for MySQL** (`--services cloudsql-mysql`) is exported as `MYSQL_HOST`,
`MYSQL_PORT`, `MYSQL_USER`, `MYSQL_PASSWORD` and `MYSQL_DATABASE`, with the instance's generated
password. See [cloudsql.md](cloudsql.md#7-cloud-sql-for-mysql).

**Cloud SQL for PostgreSQL** (`--services cloudsql`) is exported as `PGHOST`, `PGPORT`, `PGUSER`,
`PGDATABASE` and `PGSSLMODE=disable`, the variables libpq, `psql` and the drivers modelled on it
read, and as one connection string, `CLOUDBURROW_CLOUDSQL_URL`. There is no `PGPASSWORD`: the
server trusts every connection. See [cloudsql.md](cloudsql.md#2-what-you-get).

**Resource Manager v3** is always served, on `--port-resourcemanager` (default `9007`). `env`
exports `CLOUDBURROW_RESOURCEMANAGER_ENDPOINT`, to pass to `option.WithEndpoint`, and
`CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDRESOURCEMANAGER`. Only the v3 Projects API is served; see
[compatibility.md](compatibility.md#resource-manager--googlecloudresourcemanagerv3-projects-folders-organizations-tags-liens).

**BigQuery has no emulator variable in any official client library**, so `env` exports
CloudBurrow's own: `CLOUDBURROW_BIGQUERY_ENDPOINT` for REST and
`CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT` for the gRPC Storage Read API.

For `bq`, `env` and `gcloud-setup` export `BIGQUERYRC`, the path of a flags file in the instance
directory, `bigqueryrc`, holding `--api` (this instance's BigQuery) and `--project_id` (#3441).
Plain `bq ls`, `bq mk`, `bq query` and the rest then reach this instance with no flags. bq
authenticates with the gcloud credential `env` exports (`CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE`)
or `gcloud-setup` writes, refreshed at this instance's token endpoint, so the file holds no token.
When BigQuery is not served, `--api` names the instance's local refusal, so bq fails on this
machine and never calls Google. The flags file is needed because bq's gcloud wrapper reads no
gcloud property, `CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY` among them, while gcloud has no
account selected. Without the file, bq would send the gcloud credential's token to
`bigquery.googleapis.com`. A flag on bq's command line still wins over the file. `BIGQUERYRC`
replaces `~/.bigqueryrc` while it is set. `env --format docker-compose` leaves it out, as it
leaves out the other host paths.

`gcloud-setup` also prints `export` lines for `GCE_METADATA_ROOT`, `GCE_METADATA_HOST` and
`GCE_METADATA_IP`, with the values `env` exports, taken from the same function. bq's launcher
(`bin/bootstrapping/bq.py`) calls `gce.Metadata()` to check whether the account is a Compute
Engine service account. That asks the metadata server at `GCE_METADATA_ROOT`, which defaults to
`metadata.google.internal`, and ignores `core/check_gce_metadata`. gcloud's own commands skip the
check because the configuration sets `metrics/environment`, but bq's launcher does not. No gcloud
configuration can set these variables, so apply the lines with `eval "$(cloudburrow gcloud-setup
…)"`. If you only activate the configuration (for example with `gcloud config configurations
activate`) and skip the lines, bq looks up `metadata.google.internal` and calls
`bigquery.googleapis.com` with the instance's token. No configuration setting can stop it, and
`gcloud-setup` says so on stderr. `gcloud-teardown` unsets each variable only while it still has
the value `gcloud-setup` exported, which `gcloud-setup` records in `gcloud-setup.env` in the
instance directory.

`env` also exports `CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY`, which the client libraries ignore
and bq reads only with `--nouse_google_auth --oauth_access_token=…`
([compatibility.md](compatibility.md#bigquery-is-a-community-emulator)).

Application code passes the endpoint explicitly, **with the instance's project**, since the
emulator serves no other:

```go
client, err := bigquery.NewClient(ctx, os.Getenv("GOOGLE_CLOUD_PROJECT"),
    option.WithEndpoint(os.Getenv("CLOUDBURROW_BIGQUERY_ENDPOINT"))) // application default credentials: the fixture after cloudburrow env (#3413)
```

## Bring your own cloud

The console's **Settings and utilities > Compute** (`/settings/compute`) and **Compute capacity**
(`/compute-capacity`), and `cloudburrow cloud`, connect an AWS account or Azure subscription and
create, resize, start, stop and delete the VM that runs an instance's compute there (#2209). The
user guide, with what it costs, what it creates, how to delete and the security model, is
[byoc.md](byoc.md).

| What | Where |
|---|---|
| Connections and VMs (no secrets) | `<state dir>/byoc/byoc.json`, owner-only, shared by the console and the CLI |
| Credentials and SSH keys | the OS keychain, service `CloudBurrow`, account `<state dir>/connection/<id>` and `<state dir>/machine/<instance>`; removed by Disconnect and Delete |
| Instance | `--name` (the default instance otherwise): its VM's resources are tagged `cloudburrow-instance=<name>` |
| Admin token | every Compute page and API call needs it, as the Instance page's do |

`cloud create` flags: `--connection` (when several are connected), `--region` (default: the
closest), `--size small|medium|large|gpu` (default small), `--auto-stop 60m` (default 1 hour; `0`
for never), `--disk-gib`, `--connect ssm|ssh` (AWS defaults to Session Manager, nothing inbound;
`ssh` opens TCP 22 to your address only, Azure's only mode), and `--yes` to skip the price
confirmation. `cloud scale --size`, `cloud set --auto-stop 30m` (after create; a stopped VM gets
it at its next start), `cloud allow-my-ip` (move the SSH rule to your current address),
`cloud delete` and `cloud status --format json` work on the instance's VM. `cloud policy aws|azure
[--connection ID] [--subscription ID] [--out FILE]` prints the least-privilege IAM policy or Azure
custom role for an administrator to apply ([byoc.md](byoc.md#1-connect-a-cloud)).

## Console

`--port-console` (default `9090`, `CLOUDBURROW_PORT_CONSOLE`) serves the web console, and
`up` prints the URL. The assets are embedded in the binary, so it works with no network.

It creates, edits and deletes as well as reads, and it is a **view**: every resource it shows is read through the
same surfaces an SDK client uses, so nothing it displays can disagree with what a client
sees. The API refuses cross-site and cross-origin requests — loopback is reachable from any
page the browser has open, so binding loopback is not by itself protection.

**Logs Explorer** streams live over Server-Sent Events. Credentials are redacted **before an
entry is stored**, messages are truncated at 2 KiB and the buffer holds 2000 entries in
memory — nothing is persisted.

Only the `default` and managed namespaces are followed. The Kubernetes control plane,
kourier and Knative's own components were measured at **90% of the buffer**, pushing out the
lines that explain a developer's failure; the Events screen and `kubectl logs` still reach
them.

See [console-parity.md](console-parity.md) for the parity checklist.

## Storage notifications

Object mutations are published to Pub/Sub by the storage server itself (#506): it serves the
`notificationConfigs` API on the same port as the rest of the Storage API, and writes each
event to an outbox in the same transaction as the mutation, then publishes it to the cluster's
Pub/Sub emulator after commit, retrying a failed publish. In persistent mode configurations
and undelivered events survive a restart.

See [compatibility.md](compatibility.md#cloud-storage--notifications-to-pubsub) for what is
and is not delivered.

## Storage signed URLs

HMAC-signed URLs verify against the HMAC keys the Storage API creates. RSA-signed URLs (V2 and
`GOOG4-RSA-SHA256`, the only V4 scheme the official Go client produces) verify against a public
key registered for the signing service account; a URL for any other account is 403 (#509).

`up` registers the ADC fixture's own key (#577), so a URL signed with the credentials
`cloudburrow env` exports verifies with no setup:

```go
url, _ := storage.SignedURL(bucket, object, &storage.SignedURLOptions{
    GoogleAccessID: fixture.ClientEmail, PrivateKey: []byte(fixture.PrivateKey), ...})
```

To verify URLs signed by another service account, name its certificate or public key (PEM) in
the configuration file; relative paths are resolved against the directory `up` runs in, and a
file that is not a PEM certificate or RSA public key fails `up` before anything is created:

```json
{"storage": {"signingCerts": {"signer@my-project.iam.gserviceaccount.com": "certs/signer.pem"}}}
```

The keys are public, so they are passed to the storage Deployment in its arguments
(`--signing-key`), not mounted. `cloudburrow storage-server` takes the same as
`--signing-cert email=path.pem`.

`cloudburrow storage-server --credentials DIR` makes the server alone its own credential issuer
(#3386), since it has no instance to ask: DIR keeps a key and gets an ADC fixture,
`DIR/credentials.json`, whose `token_uri` is the server's own (`/_cloudburrow/token`). Point a
client's `GOOGLE_APPLICATION_CREDENTIALS` at that file and every method accepts its tokens, as each
needs a credential (#3413; before it, only the methods that answer a secret, such as
`hmacKeys.create`). Without `--credentials`, and without `--resourcemanager`, every call is refused
(401). Under
`up` the host is the issuer and `--credentials` is refused.

## Browser access to Cloud Storage

Before #3413 the builtin Cloud Storage server checked no credentials, so a web page that could call
it from your browser could list, read, overwrite and delete every bucket. It now refuses a call
without a credential the instance issued, apart from what `allUsers` may read and signed URLs, and
it still answers a browser request, one carrying an `Origin` header, only when that origin is:

- **loopback**: `http://` or `https://` at `127.0.0.1` (any `127.x` address), `[::1]`,
  `localhost` or a name under `.localhost`, on any port. A web app you run locally, such as
  `http://localhost:5173`, works with no setting;
- **the server's own origin** (a page it served itself);
- **named with `--cors-allow-origin`** (`CLOUDBURROW_CORS_ALLOW_ORIGIN`, config
  `storage.corsAllowOrigins`), for a dev server on another name, such as
  `--cors-allow-origin https://app.test:8443`. Each value is one exact origin; wildcards and paths
  are refused.

Any other origin gets **403 with no CORS headers**, a preflight included, so the browser neither
sends the request nor lets the page read the answer. Once an origin passes, the bucket's own
`cors` configuration applies exactly as on Google: the XML API follows its rules, and the JSON
API allows the origin whatever they say. A request with no `Origin`, which is how the SDKs,
`gcloud`, Terraform and `curl` call, is never checked. `cloudburrow storage-server` takes the same
`--cors-allow-origin`. The threat model is in
[ADR-0004](adr/0004-local-access-and-no-authentication.md) (#677).

Every other listener, the service APIs, the tunnels to the upstream emulators, the metadata
server, the control port and the console, applies the same origin rule to browser requests
(#1586): a loopback origin, the listener's own, or one named with `--cors-allow-origin`. Any other
gets 403 before the request runs, so a page on another site can neither read nor change local
state. See [security.md](security.md).

## Credentials and metadata

`--port-metadata` (default `9005`, `CLOUDBURROW_PORT_METADATA`) serves a local GCE metadata
server, and `up` writes an ADC fixture into the instance directory.

**Neither authenticates anything.** They exist so that `gcloud`, Terraform and the Google
SDKs — which insist on having credentials — can run offline. `eval "$(cloudburrow env)"`
exports them. See [credentials.md](credentials.md), which also records why exporting them
matters: without the fixture, Google's libraries find your **real** credentials and reach
the network.

## Local images

Knative resolves image tags to digests **by contacting the registry**, so an image built
locally and loaded into the cluster fails with `failed to resolve image to digest: 401
Unauthorized`. Knative skips that resolution for `dev.local/`, `ko.local/` and `kind.local/`.

CloudBurrow therefore rewrites a bare local reference to `dev.local/<name>:<tag>`, loads it
with `kind load docker-image`, and sets `imagePullPolicy: Never` — a locally loaded image
must never be pulled, because no registry can serve it. References that name a real registry
are left alone.

Before loading, it checks that the image **exists locally**, carries an **explicit tag or
digest**, and **matches the node architecture**. An `amd64` image on `arm64` nodes is
reported as an architecture mismatch with the `--platform` flag to fix it, rather than
surfacing later as an opaque `ImagePullBackOff`.

This happens on every path that deploys a container (#3297): Cloud Run v2's `CreateService` and
`UpdateService` (and v1's, which `gcloud run deploy --image` uses), `RunJob`, and worker pools and
instances. The image is tagged `dev.local/<name>:<tag>` in the host's Docker and loaded before the
workload is applied, so its pods never wait in `ErrImageNeverPull`. An image the host does not have
but every node already has under the `dev.local/` name is used as it is. When the load fails, a
service's create or update operation fails, as Cloud Run's deployment of an image it cannot fetch
does, with `FAILED_PRECONDITION` and the reason (`Image 'myapp:v1' not found. ...`, or the
architecture mismatch), and nothing is applied: a failed update leaves the serving revision as it
was. v1 and `RunJob` refuse the request with the same error. `up.log` records each load and failure.

## Docker images and volumes

`up` builds images into the host's Docker: the builtin Cloud Storage server's and the BigQuery
emulator's, Compute Engine VM images, Cloud Run source builds and Cloud Build outputs
(`dev.local/<image URI>`, such as `dev.local/us-central1-docker.pkg.dev/...`), and Dataproc
custom containers (`cloudburrow.local/spark-container:...`). Before #2152 nothing removed them,
and every `up` built a new 113 MB storage image.

- **Content-addressed.** The storage and BigQuery images are tagged with the hash of the
  embedded binary and the pinned base (`dev.local/cloudburrow-storage:<16 hex>`). The storage
  server is built reproducibly (`-buildvcs=false`, an empty build ID, no build date), so the
  same sources give the same tag whatever the commit, worktree or time, and `up` reuses an
  image that exists without rebuilding it. Identical builds in two worktrees share one image.
- **Labelled.** Every image CloudBurrow builds or loads for an instance carries
  `io.cloudburrow.instance=<name>`, as does every volume it creates, the anonymous volume of a
  buildpacks build's throwaway registry included (Cloud Build's workspace volumes keep their
  `cloudburrow.instance=<name>`). `docker image ls --filter label=io.cloudburrow.instance=<name>`
  lists an instance's images. A `cloud move`'s images carry `io.cloudburrow.move-instance=<name>`
  instead (the containers made from them must not read as the instance's workloads), and stop,
  delete and gc treat them as the instance's too.
- **Referenced by every instance that uses it.** A content-addressed image is shared: the
  label names only the instance that built it first, and every other instance that wants the
  same content reuses it. So each instance that builds or reuses one (the storage, BigQuery and
  Spanner images, Compute Engine VM images, the on-premises sites' routers'
  `cloudburrow-onprem:<hash>`, Filestore's NFS server, the AlloyDB and Cloud SQL extension
  images, Dataflow's launcher and Flex Template images, and Dataproc's node, kernel, Jupyter,
  Ranger and custom container images) also tags it
  `cloudburrow.local/ref/<instance>:<image ID>` (#2597). `docker image ls cloudburrow.local/ref/<name>`
  lists what an instance uses. A running instance checks each cached image is still there when
  it needs it, and builds one that is gone again rather than failing with "Unable to find
  image".
- **Removed on `stop` and `delete`.** Once the cluster is stopped or deleted, the instance's
  references are untagged and its images and volumes removed: those labelled for it, and the
  shared ones it referenced that no running instance built. The cluster's nodes keep what was
  loaded into them, and the next `up` rebuilds the rest. An image stays while another instance
  references it, while any container uses it, while another running instance's nodes hold it
  (a shared storage image), or while the running instance that built it may use it; the last
  instance's own `stop` removes it later. Removal is never forced, and nothing without
  CloudBurrow's labels or repositories is removed. What could not be removed is printed, and
  `stop` and `delete` still succeed.
- **Loaded from the offline cache: recorded by ID.** An image `up` loads into Docker from the
  [offline cache](install.md#offline-and-air-gapped-use) is the cached archive's and carries no
  label, so `up` records its ID in the instance directory (`loaded-images.json`), with whether
  Docker held that ID before the load (#2913). `stop` and `delete` remove exactly the recorded IDs
  Docker did not hold before, by ID, under the same rules (never one a container uses, another
  instance references or another running instance's nodes hold), and keep one tagged since the
  load. What they keep stays recorded for the next `stop` or `delete`.
- **`cloudburrow gc`** lists what older builds left: images with no instance label under
  CloudBurrow's own repositories (`dev.local/cloudburrow-*`, `cloudburrow.local/*`,
  `cloudburrow-vm-*`, and `dev.local/` followed by an Artifact Registry
  (`*-docker.pkg.dev`) or Container Registry (`[region.]gcr.io`) host), images labelled
  `cloudburrow.dev/owned=true`, and images and volumes labelled for an instance whose cluster no
  longer exists. `cloudburrow gc --yes` removes them. It skips any image a container uses
  (running or not), a running instance's nodes hold, or an instance whose cluster exists
  references, every image with any other tag (your own
  `dev.local/myapp:1` among them), and untagged images without a CloudBurrow label.

Not removed: images pulled rather than built (the kind node image, the distroless base, Cloud
Build step images such as `gcr.io/cloud-builders/docker`, backend images), which carry no
CloudBurrow label and may be yours; and the machine-wide BigQuery ML TensorFlow converter and
video decoder images, which `prefetch` builds for offline use and every instance shares.

## Ownership and safety

- CloudBurrow only ever acts on clusters named `cloudburrow` or `cloudburrow-<name>`. The
  prefix is enforced in the constructor *and* re-checked on the destructive path.
- It writes and uses an **explicit kubeconfig** and **never changes your current
  kubecontext**. `kubectl` behaves identically before and after.
- A failed `up` cleans up the partial cluster it created, and nothing else.
- `delete` removes only its own kubeconfig file.
- `stop`, `delete` and `gc` remove only Docker images and volumes carrying CloudBurrow's labels
  or repositories, never forced, and never one a container uses
  ([Docker images and volumes](#docker-images-and-volumes)).

## Settings

| Flag | Environment | File key | Default | Meaning |
|---|---|---|---|---|
| `--config` | `CLOUDBURROW_CONFIG` | — | `./cloudburrow.json` when it exists | Path to a JSON config file. A file named here or by the variable must exist; the discovered one is skipped when absent. See [Trust](#trust). |
| `--name` | `CLOUDBURROW_NAME` | `name` | `cloudburrow` | Instance name. Scopes the cluster, namespace and every owned resource. |
| `--project` | `CLOUDBURROW_PROJECT` | `project` | derived from `--name` | Default project ID: what the console opens on, the ADC fixture and metadata server report, and `env` exports. Must be a valid project ID. See [the default project](#the-default-project). |
| `--bind-address` | `CLOUDBURROW_BIND_ADDRESS` | `bindAddress` | `127.0.0.1` | IP literal host endpoints are published on. Hostnames are rejected. A discovered `./cloudburrow.json` may set only a loopback address. |
| `--allow-remote` | `CLOUDBURROW_ALLOW_REMOTE` | — | `false` | Required to bind a non-loopback address. **Flag or environment only**: a config file setting `allowRemote` to true is refused. See [Exposure](#exposure). |
| `--artifact-registry-cleanup-interval` | `CLOUDBURROW_ARTIFACT_REGISTRY_CLEANUP_INTERVAL` | `artifactRegistryCleanupInterval` | `24h` | How often Artifact Registry's cleanup policies run (#1897). Google runs them in a background job "within approximately one day"; a shorter interval lets a test see a policy act. |
| `--local-image-pulls` | `CLOUDBURROW_LOCAL_IMAGE_PULLS` | `localImagePulls` | `false` | Makes the instance's image mirror (#2754) the kind nodes' only registry. Every node's containerd sends its pulls from Docker Hub, registry.k8s.io, ghcr.io, gcr.io, quay.io and mcr.microsoft.com to the mirror, which answers from the offline cache `cloudburrow prefetch` filled. On, a pull of an image the cache lacks fails at once and the instance logs it `UNPREFETCHED`; off, the mirror is tried first and a miss goes on to the registry. `up --offline` implies it. CI sets it behind its egress block, so no node asks a registry outside the machine. See [install.md](install.md#offline-and-air-gapped-use). |
| `--allow-unconfined-containers` | `CLOUDBURROW_ALLOW_UNCONFINED_CONTAINERS` | `allowUnconfinedContainers` | `false` | Lets the Dataproc DOCKER optional component run (#2162): each node's rootless Docker daemon runs with seccomp, AppArmor and the `/proc` and `/sys` masks unconfined, which weakens the isolation between those containers and this machine, so it is off by default; `up` warns when it is on and `status` shows it. Off, a cluster with DOCKER is refused `FAILED_PRECONDITION` naming this flag. A discovered `./cloudburrow.json` cannot set it. See [security.md](security.md#unconfined-containers-opt-in-2162). |
| `--cloudbuild-host-steps` | `CLOUDBURROW_CLOUDBUILD_HOST_STEPS` | `cloudbuildHostSteps` | `false` | Lets Cloud Build's `CreateBuild` and `RetryBuild` run a step that is not a docker build, docker push or pack step (#1382). Such a step runs as a container on the host's Docker **with the host's Docker socket mounted**, which gives it control of the host, so it is off by default, and even when on it runs only for builds submitted from this machine's loopback, never from a pod through `cloudburrow-host`. Off, a build with one is refused `FAILED_PRECONDITION` naming this flag. A discovered `./cloudburrow.json` cannot set it. See [functions-and-builds.md](functions-and-builds.md) and [ADR-0004](adr/0004-local-access-and-no-authentication.md). |
| `--appengine-url` | `CLOUDBURROW_APPENGINE_URL` | `appEngineUrl` | none | Base URL (`http://` or `https://`) of a local HTTP server standing in for the App Engine app, such as `http://localhost:8080` (#1506). Cloud Tasks (`appEngineHttpRequest`) and Cloud Scheduler (`appEngineHttpTarget`) deliver an App Engine target's request there, at its `relative_uri`, with the `Host` its `AppEngineRouting` computes (`service.project.appspot.com`, ...) and the headers Google documents (`X-AppEngine-QueueName`, `X-AppEngine-TaskName`, ..., `X-CloudScheduler`). There is no App Engine runtime: whatever serves that URL is the app, for every service and version. Unset, every App Engine attempt fails HTTP 404 (`NOT_FOUND`), as for an app that does not exist. |
| `--compute` | `CLOUDBURROW_COMPUTE` | `compute` | empty (this machine's Docker) | Where the instance's Docker runs (#2209): empty for this machine's, or `ssh://[user@]host[:port]` for a remote Linux host. Its kind cluster and every container CloudBurrow starts run there, reached over one supervised SSH connection with CloudBurrow's own key (made under `<state-dir>/<name>/remote/`, mode `0600`, and installed once with your ssh agent and config); the CLI, console, metadata server and every endpoint stay here, the host's published ports are forwarded back to this machine's loopback, and workloads reach this machine's listeners through reverse forwards. `up` records the host in the instance directory (`compute-host.json`), so `status`, `stop`, `reset`, `delete` and `doctor` reach it without the flag; another host than the recorded one is refused until `delete`. A discovered `./cloudburrow.json` cannot set it. The host needs Docker usable by the account, cgroup v2 and sshd's `GatewayPorts clientspecified`; `doctor` checks each. See [remote-compute.md](remote-compute.md). |
| `--cloudsql-connector` | `CLOUDBURROW_CLOUDSQL_CONNECTOR` | `cloudsqlConnector` | `<bind address>:3307` | `host:port` the Cloud SQL connectors' TLS listener binds (#1364); `connect.get` reports its host as the instance's address. The connectors dial that address at port `3307`, a constant in each, so `--port-base` does not move it. A second instance with `cloudsql` or `cloudsql-mysql` takes another loopback address on Linux (`127.0.0.2:3307`), or on macOS another port, which the application's dialer must redirect to. Loopback only, unless `--allow-remote`. See [cloudsql.md](cloudsql.md#running-two-instances-with-the-connectors). |
| `--alloydb-connector` | `CLOUDBURROW_ALLOYDB_CONNECTOR` | `alloydbConnector` | `<bind address>:5433`; with `--port-base`, `<bind address>:<port base + 85>` when free, else a port of the range; with `--port-range`, a port of it | `host:port` the AlloyDB connectors' TLS listener (the server-side proxy) binds (#2376, #2386); `GetConnectionInfo` reports its host as the address of an instance without one of its own. The connectors (and the AlloyDB Auth Proxy) dial port `5433`, a constant in each. Unset, an instance at the default layout listens on `5433`, or on a free port when another program holds it; one with `--port-base` alone takes the base + 85, its place in the layout, so two instances do not collide, or another port of its range when that is taken; one with `--port-range` takes a port of the range; each takes the same port again after a restart while it is free. Whenever the port is not `5433`, the application's dialer redirects the connectors' dial (`WithDialFunc`) to `CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT`, which `cloudburrow env` exports. A second instance on Linux takes `127.0.0.2:5433`, which needs no redirect. Loopback only, unless `--allow-remote`. See [alloydb.md](alloydb.md#connecting). |
| `--port-base` | `CLOUDBURROW_PORT_BASE` | `portBase` | `0` (the defaults, from `9000`) | Moves every fixed default port so the layout starts here: control at the base, each `900x`/`901x` port the same distance above it, ingress at base+80, console at base+90. A port set explicitly by flag, environment or `endpoints.*` is not moved; an OS-assigned one (`0`, and Local AI's by default) stays OS-assigned. `1024`–`65445`; keep the block below the OS's ephemeral port range (Linux `32768`, macOS `49152`), which `doctor` and `up` warn about. See [Running two instances](#running-two-instances). |
| `--port-range` | `CLOUDBURROW_PORT_RANGE` | `portRange` | with `--port-base`, base to base+999, leaving out the layouts of instances 100, 200, ... 900 ports above; without, unset | `LO-HI`: the range every port the instance chooses for itself comes from (#2376) — each `--port-*` set to `0`, the local mail sink, the Local AI endpoint, the tunnels' `kubectl port-forward` ports, the helpers' published container ports (Dataproc's relays, Model Garden's engines, Workbench's relay, the build registry), the relays and in-process listeners of VMs, load balancers and Cloud DNS, the AlloyDB connectors' listener, and the kind nodes' API servers (the instance's, and each Kubernetes Engine cluster's) — never one of the instance's fixed ports, and never one already handed out. Every fixed port must lie in it, or validation names the endpoint. Unset and without `--port-base` these are the OS's choice, as before. When the range has no free port left, the listener that needed one fails with `no free port left in the instance's port range`; widen it. See [Confining an instance to a port range](#confining-an-instance-to-a-port-range). |
| `--port-control` | `CLOUDBURROW_PORT_CONTROL` | `endpoints.control` | `9000` | Health, readiness and admin. Always loopback. |
| `--port-storage` | `CLOUDBURROW_PORT_STORAGE` | `endpoints.storage` | `9001` | Cloud Storage host endpoint. |
| `--port-pubsub` | `CLOUDBURROW_PORT_PUBSUB` | `endpoints.pubsub` | `9002` | Pub/Sub host endpoint. |
| `--port-tasks` | `CLOUDBURROW_PORT_TASKS` | `endpoints.tasks` | `9003` | Cloud Tasks host endpoint. |
| `--port-run` | `CLOUDBURROW_PORT_RUN` | `endpoints.run` | `9004` | Cloud Run host endpoint. |
| `--port-metadata` | `CLOUDBURROW_PORT_METADATA` | `endpoints.metadata` | `9005` | The local GCE metadata server. See [Credentials and metadata](#credentials-and-metadata). |
| `--port-secrets` | `CLOUDBURROW_PORT_SECRETS` | `endpoints.secrets` | `9006` | Secret Manager host endpoint. See [Secret Manager](#secret-manager). |
| `--port-resourcemanager` | `CLOUDBURROW_PORT_RESOURCEMANAGER` | `endpoints.resourceManager` | `9007` | Resource Manager v3 Projects API host endpoint. |
| `--port-scheduler` | `CLOUDBURROW_PORT_SCHEDULER` | `endpoints.scheduler` | `9008` | Cloud Scheduler host endpoint (`--services scheduler`). |
| `--port-logging` | `CLOUDBURROW_PORT_LOGGING` | `endpoints.logging` | `9009` | Cloud Logging host endpoint (`--services logging`). |
| `--port-firestore` | `CLOUDBURROW_PORT_FIRESTORE` | `endpoints.firestore` | `9010` | Firestore emulator host endpoint (`--services firestore`). |
| `--port-datastore` | `CLOUDBURROW_PORT_DATASTORE` | `endpoints.datastore` | `9011` | Datastore emulator host endpoint (`--services datastore`). |
| `--port-bigtable` | `CLOUDBURROW_PORT_BIGTABLE` | `endpoints.bigtable` | `9012` | Bigtable emulator host endpoint (`--services bigtable`). |
| `--port-spanner` | `CLOUDBURROW_PORT_SPANNER` | `endpoints.spanner` | `9013` | Spanner emulator host endpoint (`--services spanner`). |
| `--port-firestore-mongodb` | `CLOUDBURROW_PORT_FIRESTORE_MONGODB` | `endpoints.firestoreMongoDB` | `9026` | Firestore with MongoDB compatibility host endpoint (`--services firestore`, #1703): the MongoDB wire protocol of the Enterprise edition databases, exported as `CLOUDBURROW_FIRESTORE_MONGODB_ENDPOINT` (host:port). MongoDB drivers take it in the connection string the console's database page shows, `mongodb://USER:PASSWORD@HOST:PORT/DATABASE_ID?loadBalanced=true&authMechanism=SCRAM-SHA-256&tls=true&tlsCAFile=CA_FILE&retryWrites=false`, TLS only as on Google (#1738), `CA_FILE` being the instance's CA that `cloudburrow env` exports as `CLOUDBURROW_FIRESTORE_MONGODB_CA_FILE`. Served by the call front in Firestore's pod. Moves with `--port-base`: base+26, after the ONNX runner's base+25. A configuration written before it that sets another port to base+26 now fails validation with a `duplicates endpoints.…` error naming both endpoints; move that port. |
| `--port-spanner-rest` | `CLOUDBURROW_PORT_SPANNER_REST` | `endpoints.spannerREST` | `9022` | Spanner emulator REST API host endpoint (`--services spanner`), exported as `CLOUDBURROW_SPANNER_REST_ENDPOINT`. The client libraries use `--port-spanner`'s gRPC; this is the port `cloudburrow terraform` gives the provider as `spanner_custom_endpoint` (#1331). Served by the call front in the emulator's pod, so its calls are in the same request log. Moves with `--port-base`. |
| `--port-bigquery` | `CLOUDBURROW_PORT_BIGQUERY` | `endpoints.bigquery` | `9014` | BigQuery emulator REST host endpoint (`--services bigquery`). |
| `--port-bigquery-storage` | `CLOUDBURROW_PORT_BIGQUERY_STORAGE` | `endpoints.bigqueryStorage` | `9015` | BigQuery Storage Read API gRPC host endpoint (`--services bigquery`). |
| `--port-memorystore` | `CLOUDBURROW_PORT_MEMORYSTORE` | `endpoints.memorystore` | `9016` | Memorystore (Valkey, RESP) host endpoint (`--services memorystore`). |
| `--port-memorystore-admin` | `CLOUDBURROW_PORT_MEMORYSTORE_ADMIN` | `endpoints.memorystoreAdmin` | `9021` | Memorystore for Redis admin API (`google.cloud.redis.v1`, gRPC and JSON) over that server (`--services memorystore`, #1302); exported as `CLOUDBURROW_MEMORYSTORE_ENDPOINT`. |
| `--port-cloudsql-mysql` | `CLOUDBURROW_PORT_CLOUDSQL_MYSQL` | `endpoints.cloudsqlMySQL` | `9017` | Cloud SQL for MySQL host endpoint (`--services cloudsql-mysql`). |
| `--port-kms` | `CLOUDBURROW_PORT_KMS` | `endpoints.kms` | `9018` | Cloud KMS host endpoint (`--services kms`). See [Cloud KMS](#cloud-kms). |
| `--port-cloudsql` | `CLOUDBURROW_PORT_CLOUDSQL` | `endpoints.cloudsql` | `9019` | Cloud SQL for PostgreSQL host endpoint (`--services cloudsql`). `0` = OS-assigned: `env` then exports `PGPORT` only from a running instance. Moves with `--port-base`. See [cloudsql.md](cloudsql.md). |
| `--port-sqladmin` | `CLOUDBURROW_PORT_SQLADMIN` | `endpoints.sqladmin` | `9020` | The Cloud SQL Admin API (`sqladmin` v1 and v1beta4, #1301), bound when `cloudsql` or `cloudsql-mysql` is enabled. Moves with `--port-base`. See [cloudsql.md](cloudsql.md). |
| `--port-serviceusage` | `CLOUDBURROW_PORT_SERVICEUSAGE` | `endpoints.serviceUsage` | `9023` | The Service Usage API v1 (`serviceusage.googleapis.com`, #1352): which APIs each project has enabled. Always bound, exported as `CLOUDBURROW_SERVICEUSAGE_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_SERVICEUSAGE`; `cloudburrow terraform` gives it to the provider as `service_usage_custom_endpoint`. Moves with `--port-base`. See [serviceusage.md](serviceusage.md). |
| `--port-apikeys` | `CLOUDBURROW_PORT_APIKEYS` | `endpoints.apiKeys` | `9029` | The API Keys API v2 (`apikeys.googleapis.com`, #1915): each project's API keys and their restrictions. Always bound, exported as `CLOUDBURROW_APIKEYS_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_APIKEYS`; `cloudburrow terraform` gives it to the provider as `apikeys_custom_endpoint`. Moves with `--port-base`. See [apikeys.md](apikeys.md). |
| `--port-backupdr` | `CLOUDBURROW_PORT_BACKUPDR` | `endpoints.backupdr` | `9024` | The Backup and DR Service API v1 (`backupdr.googleapis.com`, #1433) for Cloud SQL, bound when `backupdr` is enabled. Exported as `CLOUDBURROW_BACKUPDR_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_BACKUPDR`; `cloudburrow terraform` gives it to the provider as `backup_dr_custom_endpoint`. Moves with `--port-base`. See [backupdr.md](backupdr.md). |
| `--port-privateca` | `CLOUDBURROW_PORT_PRIVATECA` | `endpoints.privateca` | `9028` | Certificate Authority Service v1 (`privateca.googleapis.com`, #1834), gRPC and JSON on one port, bound when `privateca` is enabled. Exported as `CLOUDBURROW_PRIVATECA_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_PRIVATECA`; `cloudburrow terraform` gives it to the provider as `privateca_custom_endpoint`. Moves with `--port-base`. See [privateca.md](privateca.md). |
| `--port-gke` | `CLOUDBURROW_PORT_GKE` | `endpoints.gke` | `9030` | The Kubernetes Engine API v1 (`container.googleapis.com`, #1913), gRPC and JSON on one port, bound when `gke` is enabled. Exported as `CLOUDBURROW_GKE_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER`; `cloudburrow terraform` gives it to the provider as `container_custom_endpoint`, and as `compute_custom_endpoint` for its node pools' instance group managers (every other Compute Engine call there is 501). Moves with `--port-base`. See [gke.md](gke.md). |
| `--port-datatransfer` | `CLOUDBURROW_PORT_DATATRANSFER` | `endpoints.dataTransfer` | `9034` | The BigQuery Data Transfer Service v1 (`bigquerydatatransfer.googleapis.com`, #1948): scheduled queries and dataset copies, gRPC and JSON on one port, bound when `bigquery` is enabled. Exported as `CLOUDBURROW_DATATRANSFER_ENDPOINT`; `cloudburrow terraform` gives it to the provider as `bigquery_data_transfer_custom_endpoint`. Moves with `--port-base`. See [bigquery-datatransfer.md](bigquery-datatransfer.md). |
| `--port-firebaserules` | `CLOUDBURROW_PORT_FIREBASERULES` | `endpoints.firebaseRules` | `9043` | The Firebase Rules API v1 (`firebaserules.googleapis.com`, #2048): rulesets, releases and `projects.test`, JSON, bound when `firestore` is enabled, over the Firestore emulator's rules evaluation. Exported as `CLOUDBURROW_FIREBASERULES_ENDPOINT`; `cloudburrow terraform` gives it to the provider as `firebaserules_custom_endpoint`. Moves with `--port-base`. |
| `--port-analyticshub` | `CLOUDBURROW_PORT_ANALYTICSHUB` | `endpoints.analyticsHub` | `9042` | BigQuery sharing, formerly Analytics Hub (`analyticshub.googleapis.com` v1, #1960): data exchanges, listings and subscriptions, gRPC and JSON on one port, bound when `bigquery` is enabled; a subscription makes a linked dataset in the instance's BigQuery. Exported as `CLOUDBURROW_ANALYTICSHUB_ENDPOINT`; `cloudburrow terraform` gives it to the provider as `bigquery_analytics_hub_custom_endpoint`. gcloud has no command for it. Moves with `--port-base`. See [bigquery-analytics-hub.md](bigquery-analytics-hub.md). |
| `--port-datalineage` | `CLOUDBURROW_PORT_DATALINEAGE` | `endpoints.dataLineage` | `9081` | The Data Lineage API (`datalineage.googleapis.com` v1, #2783): processes, runs, lineage events, OpenLineage run events, link search and the Config Management service, gRPC and JSON on one port, bound when `bigquery` is enabled; Dataform invocations with lineage enabled send it their OpenLineage events. Exported as `CLOUDBURROW_DATALINEAGE_ENDPOINT`; gcloud's `api_endpoint_overrides/datalineage` and Terraform's `data_lineage_custom_endpoint` are not set yet. Moves with `--port-base`. See [datalineage.md](datalineage.md). |
| `--port-monitoring` | `CLOUDBURROW_PORT_MONITORING` | `endpoints.monitoring` | `9033` | The Cloud Monitoring API v3 (`monitoring.googleapis.com`, #1939), gRPC and JSON on one port, bound when `monitoring` is enabled. Exported as `CLOUDBURROW_MONITORING_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_MONITORING`; `cloudburrow terraform` gives it to the provider as `monitoring_custom_endpoint`. Moves with `--port-base`. See [monitoring.md](monitoring.md). |
| `--port-trace` | `CLOUDBURROW_PORT_TRACE` | `endpoints.trace` | `9052` | Cloud Trace (`cloudtrace.googleapis.com` v1 and v2, #2118), gRPC and JSON on one port, and the Telemetry API's OTLP trace ingestion (`telemetry.googleapis.com`: OTLP/gRPC and `POST /v1/traces`) on the same port, bound when `trace` is enabled. Exported as `CLOUDBURROW_TRACE_ENDPOINT`, `CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDTRACE` and `CLOUDBURROW_TELEMETRY_ENDPOINT`. Moves with `--port-base`. See [trace.md](trace.md). |
| `--port-compute` | `CLOUDBURROW_PORT_COMPUTE` | `endpoints.compute` | `9031` | The Compute Engine API v1's VPC networking (`compute.googleapis.com`, #1936): networks, subnetworks, firewall rules, routes, addresses, operations, regions and zones, JSON under `/compute/v1/`, bound when `compute` is enabled. Exported as `CLOUDBURROW_COMPUTE_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE`; `cloudburrow terraform` gives it to the provider as `compute_custom_endpoint`. Moves with `--port-base`. See [compute.md](compute.md). |
| `--port-storagebatchoperations` | `CLOUDBURROW_PORT_STORAGEBATCHOPERATIONS` | `endpoints.storageBatchOperations` | `9035` | The Storage Batch Operations API v1 (`storagebatchoperations.googleapis.com`, #1957), JSON, bound when `storage` is enabled: jobs that delete, rewrite metadata, rewrite to a KMS key or set holds over the instance's objects. Exported as `CLOUDBURROW_STORAGEBATCHOPERATIONS_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGEBATCHOPERATIONS`. Moves with `--port-base`. See [storage-companions.md](storage-companions.md). |
| `--port-storageinsights` | `CLOUDBURROW_PORT_STORAGEINSIGHTS` | `endpoints.storageInsights` | `9036` | The Storage Insights API v1 (`storageinsights.googleapis.com`, #1957), JSON, bound when `storage` is enabled: inventory report configurations writing CSV or Parquet reports into a bucket. Exported as `CLOUDBURROW_STORAGEINSIGHTS_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGEINSIGHTS`; `cloudburrow terraform` gives it to the provider as `storage_insights_custom_endpoint`. Moves with `--port-base`. See [storage-companions.md](storage-companions.md). |
| `--port-storagetransfer` | `CLOUDBURROW_PORT_STORAGETRANSFER` | `endpoints.storageTransfer` | `9037` | The Storage Transfer Service API v1 (`storagetransfer.googleapis.com`, #1957), JSON, bound when `storage` is enabled: transfer jobs between the instance's buckets and local POSIX paths. Exported as `CLOUDBURROW_STORAGETRANSFER_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_TRANSFER` (gcloud's property is `transfer`, #1975); `cloudburrow terraform` gives it to the provider as `storage_transfer_custom_endpoint`. Moves with `--port-base`. See [storage-companions.md](storage-companions.md). |
| `--port-workflows` | `CLOUDBURROW_PORT_WORKFLOWS` | `endpoints.workflows` | `9038` | Workflows and Workflow Executions v1 (`workflows.googleapis.com` and `workflowexecutions.googleapis.com`, #1986): gRPC and JSON on one port, with the executions' callback endpoints, bound when `workflows` is enabled. Exported as `CLOUDBURROW_WORKFLOWS_ENDPOINT`, `CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWS` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWEXECUTIONS`; `cloudburrow terraform` gives it to the provider as `workflows_custom_endpoint`. Moves with `--port-base`. See [workflows.md](workflows.md). |
| `--port-dataform` | `CLOUDBURROW_PORT_DATAFORM` | `endpoints.dataform` | `9058` | Dataform v1 (`dataform.googleapis.com`, #2105): gRPC and JSON on one port, bound when `dataform` is enabled. Exported as `CLOUDBURROW_DATAFORM_ENDPOINT`; `cloudburrow terraform` gives it to the provider as `dataform_custom_endpoint`. Moves with `--port-base`. See [dataform.md](dataform.md). |
| `--port-dataproc` | `CLOUDBURROW_PORT_DATAPROC` | `endpoints.dataproc` | `9066` | The Dataproc API's serverless surface (`dataproc.googleapis.com` v1, #2156): Serverless for Apache Spark's batches, interactive sessions and session templates, gRPC and JSON on one port, with the Spark Connect bridge to its sessions; bound when `dataproc` is enabled (with `bigquery`, whose Spark runner it runs on). Exported as `CLOUDBURROW_DATAPROC_ENDPOINT`. Moves with `--port-base`. See [dataproc.md](dataproc.md). |
| `--port-parametermanager` | `CLOUDBURROW_PORT_PARAMETERMANAGER` | `endpoints.parameterManager` | `9047` | Parameter Manager v1 (`parametermanager.googleapis.com`, #2054): gRPC and JSON on one port, global and regional parameters alike, bound when `parametermanager` is enabled. Exported as `CLOUDBURROW_PARAMETERMANAGER_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_PARAMETERMANAGER`; `cloudburrow terraform` gives it to the provider as `parameter_manager_custom_endpoint` and `parameter_manager_regional_custom_endpoint`. Moves with `--port-base`. See [parametermanager.md](parametermanager.md). |
| `--port-clouddns` | `CLOUDBURROW_PORT_CLOUDDNS` | `endpoints.cloudDNS` | `9077` | Cloud DNS's own DNS server (#2350), UDP and TCP, bound when `compute` is enabled: its public zones answered authoritatively (`dig @127.0.0.1 -p 9077 www.example.com`), and its private zones to the CoreDNS of the instance's cluster and of each Kubernetes Engine cluster, which forward the zones' names to it. The API, `dns.googleapis.com`, is on the Compute Engine port. Exported as `CLOUDBURROW_CLOUDDNS_SERVER`. Moves with `--port-base`. See [clouddns.md](clouddns.md). |
| `--port-servicedirectory` | `CLOUDBURROW_PORT_SERVICEDIRECTORY` | `endpoints.serviceDirectory` | `9079` | Service Directory (`servicedirectory.googleapis.com`, #2357), gRPC and JSON (`/v1/`, `/v1beta1/`), bound when `compute` is enabled, as Google serves it at a host of its own: gRPC Locations here are always Service Directory's. The Compute Engine port answers it too (JSON under `/servicedirectory/`, gRPC by its `servicedirectory.googleapis.com` authority). Exported as `CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT`; gcloud-setup's `servicedirectory` override and Terraform's `service_directory_custom_endpoint` point here. Moves with `--port-base`. See [servicedirectory.md](servicedirectory.md). |
| `--port-apphub` | `CLOUDBURROW_PORT_APPHUB` | `endpoints.appHub` | `9048` | App Hub v1 (`apphub.googleapis.com`, #2110): gRPC and JSON on one port, bound when `apphub` is enabled; it discovers the instance's Cloud Run services and jobs and Kubernetes Engine clusters. Exported as `CLOUDBURROW_APPHUB_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_APPHUB`; `cloudburrow terraform` gives it to the provider as `apphub_custom_endpoint`. Moves with `--port-base`. See [compatibility.md](compatibility.md#app-hub--googlecloudapphubv1). |
| `--port-alloydb` | `CLOUDBURROW_PORT_ALLOYDB` | `endpoints.alloydb` | `9063` | AlloyDB for PostgreSQL (`alloydb.googleapis.com` v1, v1beta and v1alpha, #2191): gRPC and JSON on one port, bound when `alloydb` is enabled. Each instance is a PostgreSQL server in the cluster; the AlloyDB connectors and Auth Proxy dial the server-side proxy on `<bind address>:5433`, a constant in each connector that `--port-base` does not move. Exported as `CLOUDBURROW_ALLOYDB_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_ALLOYDB`; `cloudburrow terraform` gives it to the provider as `alloydb_custom_endpoint`. Moves with `--port-base`. See [alloydb.md](alloydb.md). |
| `--port-filestore` | `CLOUDBURROW_PORT_FILESTORE` | `endpoints.filestore` | `9071` | Filestore v1 (`file.googleapis.com`, #2192): gRPC and JSON on one port, bound when `filestore` is enabled; each instance is an NFS server in Docker on the `kind` network, mounted from VMs and Kubernetes Engine pods at its address. Exported as `CLOUDBURROW_FILESTORE_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_FILE`. Moves with `--port-base`. See [compatibility.md](compatibility.md#filestore--googlecloudfilestorev1). |
| `--port-dataflow` | `CLOUDBURROW_PORT_DATAFLOW` | `endpoints.dataflow` | `9074` | Dataflow v1b3 (`dataflow.googleapis.com`, #2215): gRPC and JSON on one port, bound when `dataflow` is enabled; each job's Apache Beam pipeline runs on Apache Flink's Beam job server in Docker, on a network whose one route is the instance's Cloud Storage, Pub/Sub and BigQuery. Exported as `CLOUDBURROW_DATAFLOW_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_DATAFLOW`. Moves with `--port-base`. See [compatibility.md](compatibility.md#dataflow--googledataflowv1beta3). |
| `--port-datamigration` | `CLOUDBURROW_PORT_DATAMIGRATION` | `endpoints.dataMigration` | `9076` | Database Migration Service v1 (`datamigration.googleapis.com`, #2252): gRPC and JSON on one port, bound when `datamigration` is enabled with `cloudsql`, `cloudsql-mysql` or `alloydb`; its migration jobs copy a MySQL or PostgreSQL source the destination's server reaches into the instance's Cloud SQL or AlloyDB and replicate it. Exported as `CLOUDBURROW_DATAMIGRATION_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_DATAMIGRATION`. Moves with `--port-base`. See [compatibility.md](compatibility.md#database-migration-service--googlecloudclouddmsv1). |
| `--port-datastream` | `CLOUDBURROW_PORT_DATASTREAM` | `endpoints.datastream` | `9082` | Datastream v1 (`datastream.googleapis.com`, #3040): gRPC and JSON on one port, bound when `datastream` is enabled; its streams read MySQL's binary log or PostgreSQL's logical replication from the instance's Cloud SQL and AlloyDB, or any server the host reaches, and write Cloud Storage files or BigQuery tables. Exported as `CLOUDBURROW_DATASTREAM_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_DATASTREAM`. Moves with `--port-base`. See [compatibility.md](compatibility.md#datastream--googleclouddatastreamv1). |
| `--port-workstations` | `CLOUDBURROW_PORT_WORKSTATIONS` | `endpoints.workstations` | `9083` | Cloud Workstations v1 (`workstations.googleapis.com`, #3374): gRPC and JSON, and the workstations' hosts (`WORKSTATION.cluster-HASH.cloudworkstations.localhost:PORT`, TLS signed by the instance's workstations CA, or plain HTTP), on one port, bound when `workstations` is enabled; each running workstation is a pod of its configuration's image with its machine type's vCPUs and memory. Exported as `CLOUDBURROW_WORKSTATIONS_ENDPOINT`, `CLOUDBURROW_WORKSTATIONS_CA_FILE` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKSTATIONS`. Moves with `--port-base`. See [compatibility.md](compatibility.md#cloud-workstations--googlecloudworkstationsv1). |
| `--port-managedkafka` | `CLOUDBURROW_PORT_MANAGEDKAFKA` | `endpoints.managedKafka` | `9078` | Managed Service for Apache Kafka v1 (`managedkafka.googleapis.com`, #2358): gRPC and JSON on one port, bound when `managedkafka` is enabled. Exported as `CLOUDBURROW_MANAGEDKAFKA_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_MANAGEDKAFKA`. Moves with `--port-base`. See [managedkafka.md](managedkafka.md). |
| `--port-managedkafka-broker` | `CLOUDBURROW_PORT_MANAGEDKAFKA_BROKER` | `endpoints.managedKafkaBroker` | `9092` | The Managed Service for Apache Kafka clusters' SASL_SSL listener (#2358): every cluster's bootstrap and broker names, told apart by TLS server name; `9092` is the port of Google's bootstrap addresses. Exported as `CLOUDBURROW_MANAGEDKAFKA_BROKERS`, with the CA in `CLOUDBURROW_MANAGEDKAFKA_CA_FILE`. Moves with `--port-base`. See [managedkafka.md](managedkafka.md). |
| `--port-managedkafka-mtls` | `CLOUDBURROW_PORT_MANAGEDKAFKA_MTLS` | `endpoints.managedKafkaMTLS` | `9093` | The Managed Service for Apache Kafka clusters' mTLS listener (#2358 round 3): the same names, for clients that authenticate with a certificate of a cluster's trusted CA pools. Google's mTLS clients dial `9192`, which pods reach; on the host the default is `9093`, inside the port base's block of 100 (#2376). Exported as `CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS`. Moves with `--port-base`. See [managedkafka.md](managedkafka.md). |
| `--port-onnx` | `CLOUDBURROW_PORT_ONNX` | `endpoints.onnx` | `9025` | The ONNX runner (#1711): CloudBurrow's own API, not a Google one, which runs BigQuery ML's imported ONNX models (`CREATE MODEL … OPTIONS (MODEL_TYPE='ONNX')`) on ONNX Runtime for the BigQuery front. Bound only by the onnx build's CLI (`make build-onnx`, `bin/cloudburrow-onnx`, run with `ONNXRUNTIME_LIB`), with `bigquery` enabled, and published to the cluster as `cloudburrow-host:<port>`, as Resource Manager is; the default build binds nothing here. `env` exports nothing for it: no client library calls it. Moves with `--port-base`. See [compatibility.md](compatibility.md#bigquery-is-a-community-emulator) (BQML, imported ONNX models). |
| `--port-tfconvert` | `CLOUDBURROW_PORT_TFCONVERT` | `endpoints.tfconvert` | `9027` | The TensorFlow SavedModel converter (#1775): CloudBurrow's own API, not a Google one, which converts BigQuery ML's imported TensorFlow models (`CREATE MODEL … OPTIONS (MODEL_TYPE='TENSORFLOW')`) to TensorFlow Lite for the BigQuery front by running Google's `TFLiteConverter` in a local image built from `deploy/tfconvert` on Google's `tensorflow/tensorflow:2.20.0`, pinned by digest (run on the `--internal` Docker network `cloudburrow-tfconvert`, which has no route out; the first import builds it), and runs, as BigQuery does, the models TensorFlow Lite's builtins cannot take (Flex) and `ML.EXPLAIN_PREDICT` on TensorFlow itself, in long-lived predictor containers of the same image on the same network (at most two at a time, each stopped after 10 idle minutes and all when the instance stops). Bound with BigQuery enabled, on the bind address, and published to the cluster through `cloudburrow-host`. `-1` disables it, and every TENSORFLOW model is then 501. |
| `--port-spark` | `CLOUDBURROW_PORT_SPARK` | `endpoints.spark` | `9049` | The Spark procedure runner (#2104): CloudBurrow's own API, not a Google one, which runs BigQuery's stored procedures for Apache Spark (`CREATE PROCEDURE … WITH CONNECTION … OPTIONS (engine="SPARK") LANGUAGE PYTHON`, or `JAVA` or `SCALA`) for the BigQuery front with `spark-submit --master local[*]` in the pinned official `apache/spark` image of the procedure's runtime version (Spark 3.5 for 1.2, 2.2 and 2.3, 4.0 for 3.0, 4.2 for 4.0), or in its `container_image` read from the instance's Artifact Registry with that Spark and Java mounted into it, and Google's BigQuery connector for that Spark (fetched from Maven Central on the first CALL, checked by SHA-256, kept in `<state-dir>/models/spark`), on a Docker network created `--internal` whose one peer relays the instance's BigQuery REST and Storage API ports; the driver's output goes to Cloud Logging. Bound with BigQuery enabled, on the bind address, and published to the cluster through `cloudburrow-host`. `-1` disables it, and every Spark procedure is then 501. |
| `--port-ingress` | `CLOUDBURROW_PORT_INGRESS` | `endpoints.ingress` | `9080` | Host port of the cluster ingress gateway. **Fixed when the cluster is created**; `0` publishes nothing. See [Cluster ingress](#cluster-ingress). |
| `--port-console` | `CLOUDBURROW_PORT_CONSOLE` | `endpoints.console` | `9090` | The web console. See [Console](#console). |
| `--cluster-provider` | `CLOUDBURROW_CLUSTER_PROVIDER` | `cluster.provider` | `kind` | Only `kind` is supported (ADR-0005). |
| `--node-image` | `CLOUDBURROW_NODE_IMAGE` | `cluster.nodeImage` | `kindest/node:v1.36.4@sha256:099e…aed` | Pinned node image (the multi-arch index digest, #597), which fixes the Kubernetes version. **Must carry a tag or digest.** |
| `--namespace` | `CLOUDBURROW_NAMESPACE` | `cluster.namespace` | `cloudburrow` | Namespace for managed workloads. |
| `--kubeconfig` | `CLOUDBURROW_KUBECONFIG_PATH` | `cluster.kubeconfig` | `<state-dir>/<name>/kubeconfig` | Explicit kubeconfig path. **Never the developer's default file.** |
| `--mode` | `CLOUDBURROW_MODE` | `mode` | `persistent` | `ephemeral` or `persistent`. See below. |
| `--state-dir` | `CLOUDBURROW_STATE_DIR` | `stateDir` | `~/.cloudburrow` | Host-side artifacts only. Application state lives in the cluster. |
| `--services` | `CLOUDBURROW_SERVICES` | `services` | all | Comma-separated list. The defaults are `storage,pubsub,tasks,run,secretmanager`; the opt-in services are `firestore`, `datastore`, `bigtable`, `spanner`, `cloudsql`, `bigquery`, `memorystore`, `cloudsql-mysql`, `scheduler`, `logging` and `kms`. |
| `--emulator-heap-mib` | `CLOUDBURROW_EMULATOR_HEAP_MIB` | `emulatorHeapMiB` | `1024` | Maximum Java heap, in MiB, of Google's Java emulators (Pub/Sub, Firestore, Datastore), passed as `-Xmx` in `JAVA_TOOL_OPTIONS` (#1603). The Firestore front compacts its emulator's document versions before they fill it (#1969, [compatibility.md](compatibility.md)), so a larger heap means rarer compactions, each of which moves the database's `earliest_version_time` forward. The heap holds every Firestore document and Datastore entity: about 3.3 KB of Firestore's heap per 1 KB document, so 1024 MiB holds about 300,000 of them, and about 1.8 KB per 1 KB Datastore entity, with 2.3 times that while persistent Datastore writes its store to disk, so about 240,000 (#1611, measured; 512 MiB, the default before it, filled before 200,000 Firestore documents were in, and lost all of them). A full heap makes the emulator exit, and what that loses is in [compatibility.md](compatibility.md#optional-services): Firestore's documents since the front's last export, at most 30 seconds' writes (#1615). It also sizes each one's container: memory request half the heap plus 256 MiB, limit the heap plus 512 MiB (the gcloud wrapper and the JVM's memory beyond its heap); a container past its limit is restarted, losing that emulator's state. `0` bounds neither, and the JVM sizes its heap at a quarter of the cluster node's memory. `128`–`16384`, or `0`. Applied when `up` installs the emulators. See [soak.md](soak.md#results). |
| `--bigquery-heap-mib` | `CLOUDBURROW_BIGQUERY_HEAP_MIB` | `bigQueryHeapMiB` | `512` | `GOMEMLIMIT`, in MiB, of the BigQuery emulator, a Go process (#1618). With none, the Go runtime let its memory run to several times its live heap between collections: 6,300 queries took a standalone emulator to 2.3 GB, where under 300 MiB 4,500 held at 281 MB. The limit is soft: past it the emulator collects more often (and more slowly), and nothing fails. It also sets the container's memory request to half of it; there is no memory limit, which would restart the emulator and lose its tables. `0` sets neither. `128`–`16384`, or `0`. Applied when `up` installs the emulator. The fronts beside the emulators and the storage server have a `GOMEMLIMIT` of their own, 256 and 512 MiB, which this does not change. See [soak.md](soak.md#results). |
| `--shutdown-timeout` | `CLOUDBURROW_SHUTDOWN_TIMEOUT` | `shutdownTimeout` | `30s` | Bounded drain window on shutdown. |
| `--ready-timeout` | `CLOUDBURROW_READY_TIMEOUT` | `readyTimeout` | `5m` | Bounded wait for cluster components to become ready. |
| `--log-level` | `CLOUDBURROW_LOG_LEVEL` | `logLevel` | `info` | `trace`, `debug`, `info`, `warn`, `error`. See [Request logging](#request-logging). |
| `--iam-enforcement` | `CLOUDBURROW_IAM_ENFORCEMENT` | `iamEnforcement` | `off` | `off` or `on`. On, the methods [IAM enforcement](compatibility.md#iam-enforcement) maps check the caller's permission against the stored allow policies and refuse with Google's error (#1879). `status` and the console report it. |
| `--accept-mssql-eula` | `CLOUDBURROW_ACCEPT_MSSQL_EULA` | — | not accepted | Accepts Microsoft's [SQL Server End-User Licensing Agreement](https://go.microsoft.com/fwlink/?LinkId=746388) yourself, for every Cloud SQL for SQL Server instance this instance creates (#1916); the variable must be exactly `Y`. Microsoft's image starts only once it is accepted, and CloudBurrow never accepts it on your behalf, so a configuration file, which a repository can ship, cannot set it. Without it, a SQL Server instance is created only with the console's per-instance checkbox. Who accepted, when and how is recorded on each instance and shown by `status`. See [Cloud SQL for SQL Server](cloudsql.md#cloud-sql-for-sql-server). |
| `--accept-alloydb-omni-terms` | `CLOUDBURROW_ACCEPT_ALLOYDB_OMNI_TERMS` | `alloydb.acceptOmniTerms` | not accepted | Accepts Google's [AlloyDB Omni licence terms](https://cloud.google.com/terms/alloydb-omni-marketplace-terms) yourself, for every AlloyDB cluster of `POSTGRES_15`, `POSTGRES_16` or `POSTGRES_17` this instance creates, whose instances then run Google's AlloyDB Omni image instead of PostgreSQL (#2207); the variable must be exactly `Y`, and the key is read only from a file you name with `--config` or `CLOUDBURROW_CONFIG`, never from a discovered `./cloudburrow.json`. CloudBurrow never accepts the terms on your behalf. Who accepted, when and how is recorded with each cluster and shown by `cloudburrow status`. See [AlloyDB Omni](alloydb.md#the-engine-postgresql-or-alloydb-omni). |
| `--accept-timesfm-noncommercial-terms` | `CLOUDBURROW_ACCEPT_TIMESFM_NONCOMMERCIAL_TERMS` | — | not accepted | Accepts the [TimesFM Non-Commercial License v1.0](https://huggingface.co/google/timesfm-3.0-pytorch/blob/297aa8f81ab7e152fa70c00de64e2da596d50572/LICENSE) yourself, **which forbids production and commercial use**. Only then does the instance download `google/timesfm-3.0-pytorch`, pinned by revision and hash, and serve BigQuery's `model => 'TimesFM 3.0'` and multivariate `AI.FORECAST` (#2295); until then those forms answer 501 naming this opt-in. The variable must be exactly `Y`; there is no file key. The console's BigQuery Studio, Edit > Query settings, has a checkbox that accepts it too. CloudBurrow never accepts it on your behalf. Who accepted, when and how is recorded (`bigquery-model-terms.json` in the instance directory) and shown by `cloudburrow status`. See BigQuery's TimesFM 3.0, multivariate `AI.FORECAST` and TabFM `AI.EVALUATE` in [compatibility.md](compatibility.md). |
| `--accept-tabfm-noncommercial-terms` | `CLOUDBURROW_ACCEPT_TABFM_NONCOMMERCIAL_TERMS` | — | not accepted | Accepts the [TabFM Non-Commercial License v1.0](https://huggingface.co/google/tabfm-1.1.0-pytorch/blob/d7cfd3b8d184d7c8fed4210aeba9e1c967d45f2a/LICENSE) yourself, **which forbids production and commercial use**. Only then does the instance download the TabFM checkpoint (`google/tabfm-1.1.0-pytorch`, or 1.0.0 with `CLOUDBURROW_TABFM_VERSION`), pinned by revision and hash, and serve `AI.EVALUATE`'s TabFM form (`label_col`, `n_ensembles`) (#2295). As `--accept-timesfm-noncommercial-terms` otherwise. |
| `--tabfm-version` | `CLOUDBURROW_TABFM_VERSION` | — | `1.1.0` | The TabFM checkpoint `AI.EVALUATE`'s TabFM form runs on once its licence is accepted: `1.1.0` or `1.0.0`. |
| `--accept-oracle-instant-client-terms` | `CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS` | `alloydb.acceptOracleInstantClientTerms` | not accepted | Accepts Oracle's [licence terms for Oracle Instant Client](https://www.oracle.com/downloads/licenses/instant-client-lic.html) yourself, for every AlloyDB cluster this instance creates, whose PostgreSQL servers then run an image that downloads Instant Client (pinned by version and hash) and builds `oracle_fdw` 1.2 with it (#2316); the variable must be exactly `Y`, and the key is read only from a file you name with `--config` or `CLOUDBURROW_CONFIG`, never from a discovered `./cloudburrow.json`. CloudBurrow never accepts the terms on your behalf. Who accepted, when and how is recorded with each cluster and shown by `cloudburrow status`. See [oracle_fdw](alloydb.md#oracle_fdw-on-your-acceptance-of-oracle-instant-clients-terms-2316). |
| `--alloydb-key-check-interval` | `CLOUDBURROW_ALLOYDB_KEY_CHECK_INTERVAL` | `alloydb.keyCheckInterval` | `5m` | How often AlloyDB clusters' customer-managed keys are checked (#2313). Google checks "about every five minutes"; a shorter interval lets a test see a cluster stop and start again when its key version is disabled and enabled. |
| `--alloydb-volume-initial-mib` | `CLOUDBURROW_ALLOYDB_VOLUME_INITIAL_MIB` | `alloydb.volumeInitialMiB` | `10240` | The first size, in MiB, of the encrypted volume of an AlloyDB server whose cluster has a customer-managed key (#2313); at least 512. The volume grows on its own, online, doubling once less than 20% of it (or 256 MiB) is free, up to Google's default storage quota of 16 TiB a cluster, as AlloyDB's storage grows; a smaller first size lets a test see it grow. |
| `--hooks-dir` | `CLOUDBURROW_HOOKS_DIR` | `hooksDir` | `.cloudburrow/hooks` | Directory of `ready.d` and `shutdown.d` scripts. The default, or a `hooksDir` from a discovered file, needs [trust](#trust). See [Lifecycle hooks](#lifecycle-hooks). |
| `--hook-timeout` | `CLOUDBURROW_HOOK_TIMEOUT` | `hookTimeout` | `5m` | Time limit for each hook script; one that runs past it is killed. |
| `--cors-allow-origin` | `CLOUDBURROW_CORS_ALLOW_ORIGIN` | `storage.corsAllowOrigins` | none (loopback origins only) | A web origin, `scheme://host[:port]`, whose browser requests Cloud Storage, and every other listener, answer beyond loopback ones. Repeatable or comma-separated; the variable is comma-separated and the file key a list. A discovered `./cloudburrow.json` cannot set it. See [Browser access to Cloud Storage](#browser-access-to-cloud-storage). |
| `--hook-env` | `CLOUDBURROW_HOOK_ENV` | `hookEnv` | none | Comma-separated variables of `up`'s environment passed to hooks beyond the minimal set. |
| — | — | `requestQuotas` | Google's documented limits | Per-minute request quotas for every project, by quota metric: `{"parametermanager.googleapis.com/read_requests": 600}` (#2063). The metrics are an enabled service's, listed by `GET /admin/quotas`; any other is refused at `up`, and a negative limit by validation. `0` refuses every call charged to it. `/admin/quotas` changes them, also for one project, while the instance runs; a Cloud Quotas QuotaPreference (and the console's Edit quota, which sets one) is a project's limit over all of these (#2090). See [parametermanager.md](parametermanager.md#request-quotas). |
| `--seed-file` | `CLOUDBURROW_SEED_FILE` | `seedFile` | unset | Seed document (the `/admin/seed` body) applied every time `up` starts. See [Admin API](#admin-api). |
| `--local-ai-model` | — | `localAI.modelPath` | unset | Host path to a `.litertlm` model. Setting it enables the local generation endpoint; unset, nothing is bound. `up` fails at startup if the file does not exist (#602). See [generation.md](generation.md). |
| `--local-ai-model-id` | — | `localAI.modelId` | the catalogue ID for the artifact's filename | The model ID clients must request, and the one reported as the model that ran. |
| `--local-ai-image` | — | `localAI.image` | a release: `ghcr.io/cloudburrow/litert-lm@sha256:…`; a checkout build: `cloudburrow/litert-lm:local` | The runtime image. A release CLI defaults to the image **its own release published**, pinned by digest (the digest is in the release notes) and pulled once, the first time it is needed. A build from a checkout defaults to `cloudburrow/litert-lm:local`, which `make litert-lm` builds, is published nowhere and is never pulled, so `up` fails at startup if it is absent. Any other image is pulled once. See [generation.md](generation.md). |
| `--local-ai-alias` | — | `localAI.aliases` | none | Comma-separated model IDs answered by the configured model. An explicit substitution; nothing is aliased by default. |
| `--local-ai-embeddings` | — | `localAI.embeddings` | false | Serve text-embedding `:predict` for `embeddinggemma-300m-onnx-community`, a **community** ONNX int8 conversion (onnx-community) that is **not an official Google artifact**. Pinned files are fetched into `<state-dir>/models` on first `up`. Needs a build made with `-tags onnx`; otherwise every `:predict` is a 501. See [embeddings.md](embeddings.md). |
| `--local-ai-accelerator` | — | `localAI.accelerator` | `metal` on macOS on Apple silicon, else `cpu` | Where a Model Garden deployment with no `machine_spec` runs (#2155): `metal`, the Apple GPU, as a supervised host process (llama.cpp for GGUF, mlx-lm for MLX; other runtimes stay on CPU in the cluster), or `cpu`, the instance's cluster. Gemini generation (`--local-ai-model`) follows it (#2159): `metal` runs CloudBurrow's macOS `cloudburrow_generate` on LiteRT-LM's GPU backend as a host process (falling back to its CPU backend, with the reason logged, when the GPU delegate fails, and to the runtime image when no macOS runner is installed), `cpu` the runtime image's on CPU; see [generation.md](generation.md#on-the-apple-gpu-macos-on-apple-silicon-2159). A deploy's own `machine_spec.accelerator_type` decides for itself: a GPU type (`NVIDIA_L4`, the console's "Apple GPU (Metal), local") is the Apple GPU. `metal` is refused on any other machine. See [prediction.md](prediction.md#apple-gpu-metal). |
| `--model-garden-proxy` | — | `localAI.modelGardenProxy` | none | An `http://HOST:PORT` HTTPS proxy for the pods of Model Garden deployments on the instance's cluster, and no other pod: it is their `HTTPS_PROXY`, with the cluster's names and the private ranges in `NO_PROXY`. Those pods download their runtime (PyPI, PyTorch's CPU index) and the model's weights (Hugging Face) themselves, so a network that reaches the internet only through a proxy needs it. CI's egress block passes its relay here (`test/tools/kindblock`). |
| `--port-localai` | — | `endpoints.localAI` | `0` (OS-assigned) | Host port of the local generation endpoint. Requires `--local-ai-model`. |
| `--detach` | — | — | `false` | `up` only: run in the background and return once `/readyz` answers 200. See [Running in the background](#running-in-the-background). |
| `--detach-timeout` | — | — | `10m` | `up` only: how long `--detach` waits for readiness. |
| `--offline` | — | — | `false` | `up` only: use only the artifacts `cloudburrow prefetch` stored in the state directory, refusing before anything is created if one is missing. See [install.md](install.md#offline-and-air-gapped-use). |
| `--trust` | — | — | `false` | `up` only: trust this directory's `./cloudburrow.json` and hooks as they are now, then start. See [Trust](#trust). |

**Refused variables.** `CLOUDBURROW_STORAGE_BACKEND` (file key `storage.backend`) was removed:
CloudBurrow's own Cloud Storage server is the only backend (#519), so `up` refuses to start while
it is set. It has no flag.

The table is checked: `TestConfigurationDocCoversEveryFlagAndVariable` in `internal/config` and
`TestConfigurationDocCoversUpOwnFlags` in `cmd/cloudburrow` fail when a flag or `CLOUDBURROW_*`
variable has no row here.

### Request logging

`up` writes one line to stderr per request to an in-process API (Cloud Tasks, Cloud Run,
Secret Manager and Cloud KMS, #392; Cloud Scheduler, Cloud Logging and Resource Manager, #587), in
the form `<service>.<Method> => <code> (<message>)`. It's in `up.log` too, and
`cloudburrow logs --service <service>` shows one service's lines:

```
INFO  tasks.GetQueue => NOT_FOUND (queue projects/p/locations/l/queues/q not found)
DEBUG tasks.ListQueues => OK
```

- `info` (the default) logs only requests that fail.
- `debug` logs every request.
- `trace` also logs each request's gRPC metadata. The values of `authorization`,
  `proxy-authorization`, `metadata-flavor`, `cookie`, `x-goog-api-key` and
  `x-goog-iam-authorization-token` are replaced with `[REDACTED]`.
- Request and response bodies are never logged at any level, so a secret payload cannot
  reach the log.

The same level applies to CloudBurrow's own log lines. An invalid level is reported by
config loading together with every other invalid setting. Only unary gRPC calls have the
request line so far: JSON requests and streaming calls do not. Requests to upstream emulators (Storage, Pub/Sub and the opt-in
backends) appear in those emulators' own logs, which `cloudburrow logs` reads.

### Tracing

`up` exports OpenTelemetry traces **only when** `OTEL_EXPORTER_OTLP_ENDPOINT` or
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set (#313). With neither set no exporter is created
and nothing is dialled, which is tested. Spans go to that endpoint and nowhere else.

| Variable | Meaning |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | The collector, such as `http://127.0.0.1:4318`. Setting either turns tracing on. |
| `OTEL_EXPORTER_OTLP_PROTOCOL` / `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` | `http/protobuf` (the default) or `grpc`. Anything else stops `up` with an error. |
| `OTEL_EXPORTER_OTLP_HEADERS`, `…_TIMEOUT`, `…_INSECURE` and the rest | Read by the OpenTelemetry SDK's exporter, as it documents them. |

**Traced hops:**
- **Cloud Tasks, Cloud Run, Secret Manager, Cloud KMS (#393), Cloud Scheduler, Cloud Logging and
  Resource Manager (#600) gRPC calls**: one server span per call, named `<service>/<Method>`,
  continuing an incoming `traceparent`. `up` names these services on stderr when tracing is on.
- **Pub/Sub gRPC and REST calls (#1266)**: one server span per call the Pub/Sub front served,
  named `google.pubsub.v1.<Service>/<Method>` (the HTTP method for REST), at the time the front
  served it, continuing the `traceparent` the call arrived with. The CLI makes them from the
  front's call log, which it reads every two seconds, so they reach the collector that much late.
  The official publisher batches messages and sends `Publish` with a context of its own, so its
  `Publish` spans start a trace of their own.
- **Bigtable gRPC calls (#1267), and Spanner, Firestore and Datastore calls (#1288)**: the same,
  from the Bigtable front's call log and from the call front's in the Spanner, Firestore and
  Datastore pods, which sees every client's calls, a pod's as well as the host's.
- **Cloud Tasks dispatch:** a client span per attempt, a child of the `CreateTask` call's span,
  with `traceparent` injected into the HTTP request. A task whose own headers already set
  `traceparent` keeps it.

**Not traced:**
- the Secret Manager, Cloud Tasks, Cloud KMS and Resource Manager JSON APIs, and Cloud Scheduler
  jobs' deliveries to their targets;
- Storage, Cloud SQL, Memorystore and BigQuery, which no front of CloudBurrow's records;
- the metadata server, the console and the control API.

A trace that passes through one of these breaks at that hop.

**Any port may be set to `0`** to request an OS-assigned port. Several may be `0` at once —
they are not treated as duplicates.

### Confining an instance to a port range

Besides its fixed ports, an instance listens on ports it chooses itself: each `--port-*` set to `0`,
and its internal listeners — the local mail sink, a `kubectl port-forward` behind every tunnel, the
relays Dataproc, Workbench and Model Garden publish from Docker, the kind nodes' API servers (the
instance's and each Kubernetes Engine cluster's), the AlloyDB connectors' listener. With
`--port-base` they come from base to base+999 (#2376); `--port-range LO-HI` sets the range
explicitly, and is how an instance at the default layout is confined (`--port-range 9000-9999`).
One allocator in `up` hands every one of them out, so none collides with another or with a fixed
port, and a port goes back to the range when its listener closes or the resource that took it is
deleted: a Cloud SQL or Memorystore instance's tunnel, a Kubernetes Engine cluster's kind
configuration, a Model Garden deployment's engine or host server. A tunnel's host port is bound
once, by the proxy in front of `kubectl`, for the tunnel's whole life: `kubectl` listens on a port
of its own behind it, and a restart that finds that port taken moves to another one of the range,
so the host port clients were given is never free between restarts.

**Why base to base+999.** The layout's 55 fixed ports leave 45 spare in the base's own block of
100. Measured (#2376): an instance with 18 services enabled (the defaults and `firestore`,
`bigtable`, `spanner`, `cloudsql`, `bigquery`, `memorystore`, `scheduler`, `logging`, `kms`,
`monitoring`, `compute`, `alloydb`, `gke`) takes 20 ports of its range at start, before it creates
anything; with every service, a `kubectl` port for each tunnel, more. Each Cloud SQL or Memorystore
instance then takes 2 (its tunnel's kept host port and `kubectl`'s), a Kubernetes Engine cluster 2
(its API server's and the spare port a rotation moves to), a Model Garden deployment 1, a VM or load
balancer one per forwarded port. Two Memorystore instances and a Cloud SQL instance took that
instance from 20 to 26, and deleting them brought it back to 20, so the block of 100 ran out after
a dozen databases or caches. The nine blocks above it hold 45 spare ports each as well, and the
range leaves out of them exactly the ports an instance 100, 200, ... 900 ports higher puts its fixed
ports on, so instances side by side at the documented spacing never take each other's ports: 450
ports in all, enough for a couple of hundred databases, caches and clusters. Instances 100 apart
share the spare ports of the blocks they both cover, the higher one from its own base up and each
one's kept ports from the top of its range down; a port the other holds is skipped. GET
`/admin/ports` on the control port (with the admin token), and the console's **Instance > Port
range**, show the range, the ports handed out and how many are left. When none is left, the
listener that needed one fails with `no free port left in the instance's port range ... widen it
with --port-range`.

Outside the range stay only the ports a setting names: the Cloud SQL connectors' `3307`
(`--cloudsql-connector`), an explicit `--alloydb-connector`, and an explicit `--port-*`. Without
`--port-base` or `--port-range` the self-chosen ports are the OS's, as before, and the AlloyDB
connectors' listener binds `5433`. `TestEveryListenerIsInThePortRange` starts an instance with
`--port-base`, AlloyDB, Compute Engine, and every `--port-*` its help lists set to `0` (all but
`--port-resourcemanager`, whose `0` fails `up`, #2399), and fails on any listening socket of its
processes, or published port of its kind nodes, outside the range, both at start and once a
firewall rule and a TCP and a UDP forwarding rule exist; then it creates and deletes a Kubernetes
Engine cluster and fails unless the ports handed out are the same set after as before. Until round 3 of #2376, Compute Engine's API with
`--port-compute 0`, Managed Kafka's mTLS listener with `--port-managedkafka-mtls 0`, and the
cluster host's check that it can bind the kind gateway still took the OS's choice of port (in its
ephemeral range, such as `54066`). `TestEveryHostListenerTakesItsPortFromTheRange` (`test/repo`)
fails when code under `cmd/` or `internal/` binds a socket itself (`net.Listen`, `ListenPacket`,
`ListenConfig`, `ListenAndServe`, an `httptest` server) rather than through `internal/portrange`,
unless the file is listed with its reason: binaries that run in the instance's pods, addresses the
user names, and unix sockets. Since round 4 it has two companions. `TestNoLibraryListensOnAPortOfItsOwn`
reads every package the CLI links from outside `cmd/` and `internal/` and fails on one that binds
a socket unless it is listed with its reason; a listed library whose listener nothing reaches also
names the packages through which code would reach it, and a file that imports one fails. The one
library listener an instance does open is MSAL's redirect listener during a BYOC Azure sign-in,
which now takes a port of the range (`public.WithRedirectURI`) instead of the OS's.
`TestEveryForwardAndPublishTakesItsPortFromTheRange` fails on a `kubectl port-forward` started
anywhere but `k8s.Runner.PortForward`, which refuses a local port of `0` or none (kubectl would
take the OS's choice), and on a Docker `-p`/`--publish` value written out without a host port
(`127.0.0.1::8080`, `0:8080`, `8080`) or `--publish-all`, which leave the port to Docker.

Measured on a build of Landing 180 (#2376 round 3): an instance at `--port-base 27300` with every
service (`--services` with all 32) listened on 78 sockets at start, 90 with a Memorystore, Cloud
SQL, AlloyDB, Filestore and Spanner instance, a VM and a Managed Kafka cluster, and 88 after a stop
and a warm `up`, every one inside 27300–28299, as were the ports Docker published for its kind node.
Measured again for round 4 on `fix/2376-port-range-3`: at `--port-base 25400` with all 32 services
and every `--port-*` but `--port-resourcemanager` set to `0`, 77 sockets at start and 89 to 90 with
a VM, firewall rules, a target pool and forwarding rule, an Autopilot Kubernetes Engine cluster
(and a `LoadBalancer` Service in it), a Memorystore and a Cloud SQL instance and a Managed Kafka
cluster, all inside 25400–26399, sampled every 2 s; so were both kind clusters' published ports.

### Running two instances

A second instance needs its own name **and** its own ports. The name gives it its own cluster,
namespace, kubeconfig and state; it does not move a single port, so a second `up` at the defaults
collides with the first on every one of them. `--port-base` moves them all at once:

```sh
cloudburrow up --name beta --port-base 9100
eval "$(cloudburrow env --name beta --port-base 9100)"
```

`beta` then serves control on `9100`, Storage on `9101`, Pub/Sub on `9102` and so on, the ingress
on `9180` and the console on `9190`: the default layout moved by 100. Pass the same `--port-base`
(or set `CLOUDBURROW_PORT_BASE`, or `portBase` in the file) to every command for that instance, so
`env`, `status` and `doctor` compute the same addresses `up` binds. A multiple of 100 keeps each
instance's block clear of the next.

**Keep the block below the OS's ephemeral port range** (#1526): Linux's is `32768`–`60999`, macOS's
`49152`–`65535` (`/proc/sys/net/ipv4/ip_local_port_range`, `sysctl net.inet.ip.portrange`). The OS
takes a local port from it for every outgoing connection, and on Linux a port held that way cannot
be listened on, so a port free when `up` checks it can be gone when a tunnel binds it: at
`--port-base 40200` the Bigtable tunnel's `40212` was, and its `kubectl port-forward` failed with
`unable to listen on any of the requested ports`. `doctor` and `up` warn, naming each port in the
range; a base of at most `32677` on Linux (`49061` on macOS) keeps the whole layout, up to base+90,
clear of it, and one of at most `31768` (`48152`) keeps the port range, up to base+999, clear too. Every tunnel and in-process endpoint has its own offset from the base, so two never
share a port (`TestEveryForwardGetsADistinctHostPort`).

Before creating anything, `up` checks every fixed port it is about to bind — the always-on
surfaces, each enabled service, the console, and the ingress the cluster will publish — and, if any
is taken, fails naming each one with the flag that moves it. `doctor` checks the same set. An
explicit `--port-*` still wins over the base, and validation names the endpoint an explicit port
collides with.

**The Cloud SQL connector listener is not moved by `--port-base`** (#1364). The Cloud SQL
connectors dial port `3307`, so a second instance with `cloudsql` or `cloudsql-mysql` needs
`--cloudsql-connector`: `127.0.0.2:3307` on Linux, or another port on macOS, with a dialer in the
application. Without it the second instance still starts, and `connect.get` answers 503 naming the
instance that holds `127.0.0.1:3307`. See
[cloudsql.md](cloudsql.md#running-two-instances-with-the-connectors).

**The AlloyDB connector listener moves with `--port-base`** (#2386): from `5433`, the port the
AlloyDB connectors dial, to the base + 85, so a second instance's listener does not collide with
the first's. The application's dialer then redirects the connectors to it
(`CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT` from `cloudburrow env`); `--alloydb-connector` sets it
outright, for example `127.0.0.2:5433` on Linux, where no redirect is needed.

**The node image must be pinned.** An untagged reference resolves to a mutable `latest`, which
ADR-0005 forbids in anything reproducible, so validation rejects it.

## Persistence is per service, not global

`--mode persistent` provisions durable volumes **for backends that can use them**. It is not a
promise that everything survives:

| Service | Persistence |
|---|---|
| `storage` | Survives restart in persistent mode |
| `tasks` | Survives restart in persistent mode |
| `run` | Workload definitions live in the Kubernetes API |
| `pubsub` | **Never survives a restart** |
| `datastore` | Survives restart in persistent mode: the emulator's store is on a volume (#307) |
| `firestore` | Survives restart in persistent mode: the front exports the documents to a volume every 30 seconds while calls write, when `cloudburrow stop` starts (measured at 2.1 seconds for 100,000 documents of 1 KB) and when the pod stops, and imports them when the emulator starts, with the Admin API's databases and backups beside them; an emulator crash loses at most the last 30 seconds' writes, in ephemeral mode too, where the exports are on the pod's emptyDir and go with it (#1615) |
| `cloudsql`, `cloudsql-mysql` | The servers `up` runs survive restart in persistent mode, on a volume. An instance created through the Cloud SQL Admin API keeps its data on a volume of its own in either mode, across every restart of its server (a flag, tier or edition change, `instances.restart`, a failover) while it exists (#1740); in persistent mode it is there after `stop` and `up` too, and in ephemeral mode the next `up` removes it, with its volume. See [cloudsql.md](cloudsql.md) |

Pub/Sub is not an oversight. The [upstream audit](upstream-evaluation.md) measured Google's
emulator losing a topic across a restart *even when given `--data-dir`*. CloudBurrow cannot
inherit a guarantee its backend does not have, so the model refuses to express one and
`cloudburrow status` says so plainly.

## Exposure

Every service API needs a credential the instance issued (#3413,
[ADR-0004](adr/0004-local-access-and-no-authentication.md) as amended); CloudBurrow never reads
your own application default credentials. It is still not hardened for a network:
`--allow-remote` exposes what Google serves anonymously (`allUsers` reads, signed URLs,
unauthenticated Cloud Run and Functions invokes, health and token endpoints), every port's request
parsing, and the cluster it manages, to anyone who can reach the address. It is opt-in, warns loudly at startup, and
should not be used on a shared network. The control port stays on loopback regardless.

Only you can opt in: `--allow-remote` or `CLOUDBURROW_ALLOW_REMOTE=true`. A config file cannot,
and a `./cloudburrow.json` found in the working directory cannot even name a non-loopback
`bindAddress`, so running `up` in someone else's repository never exposes anything
([Configuration](#configuration)).

**Every HTTP listener checks `Host`** (#676), the defence against DNS rebinding, where a web page
on a domain that resolves to `127.0.0.1` would otherwise reach these ports through your browser.
A request is served when `Host` is an IP address, `localhost` or a name under `.localhost`,
`host.docker.internal`, or `cloudburrow-host.<namespace>.svc.cluster.local`; the builtin storage
server also answers its Service and virtual-hosted bucket names. Anything else gets **421** naming
the host. With `--allow-remote`, other machines must therefore address CloudBurrow by IP address,
not by a host name. gRPC is not checked, because a browser cannot send it. The tunnels to the
Pub/Sub, Firestore, Datastore and BigQuery emulators check `Host` the same way (#725).
[ADR-0004](adr/0004-local-access-and-no-authentication.md) has the reasoning.

**CloudBurrow never changes your global kubecontext.** It writes and uses an explicit
kubeconfig, and only ever acts on clusters and resources it created, identified by the
`cloudburrow.dev/owned` and `cloudburrow.dev/instance` labels.

## Admin API

The control port also serves the admin API. It is **loopback-only whatever the bind address**,
and is refused on service ports — reset destroys data, so an application pod can reach the
service APIs it needs and cannot reach the endpoint that wipes state.

**Every `/admin` route needs the instance's admin token** (#553): `up` mints one per instance
and keeps it owner-only in `<state-dir>/<name>/admin-token`, removed at `stop`. Send it as
`Authorization: Bearer <token>`; without it, or with a wrong one, the answer is 401 and nothing
is touched. `/healthz`, `/readyz` and `/metrics` stay open. The token exists because a loopback
bind is not the wall it looks like: on Docker Desktop a workload in the cluster reaches the
host's loopback through `host.docker.internal`, admin API included (measured on #553).
`cloudburrow reset`, `seed`, `events`, `state` and `diagnose` send it themselves, never
printing it, and it is never written into the runtime file or a diagnose bundle. The console's
**Fault injection** screen asks for it too, and adds none of its own (#800; see
[networking.md](networking.md#the-console-and-the-admin-token)).

| Endpoint | Purpose |
|---|---|
| `POST /admin/reset` | Destroy CloudBurrow-managed state, keeping the cluster |
| `POST /admin/seed` | Create resources from a seed document |
| `POST /admin/purge?project=` | Purge a project pending deletion now, in place of Google's 30 days (#1537): the project and what every service that can reset one project keeps under it go (Cloud Run, Firestore, Datastore, Bigtable, Spanner, BigQuery and Memorystore too since #1540), its ID is free, and its number is retired (#1544). 404 for a project that does not exist, 400 for one not deleted. The console's **Purge project now** on the project's page does the same |
| `GET /admin/events` | Recent events, newest first, filterable by `service`, `kind` and `since` |
| `GET /admin/instance` | What the other routes accept here: each component `reset` clears, in order, and whether it can be scoped to a project (`byProject`); the startup seed's components, which `reseed=true` re-applies (empty without `--seed-file`); the components a seed document may name; and the manifest an export would begin with. The console's Instance page offers exactly this (#801, `TestInstanceInfoSaysWhatResetSeedAndStateAccept`) |
| `GET /admin/quotas`, `PUT /admin/quotas`, `DELETE /admin/quotas?metric=&project=` | The per-minute request quotas the instance enforces (#2063; Parameter Manager's read, write and render requests): `GET` lists each metric, Google's default, the limit in force and the projects with one of their own; `PUT {"metric": "parametermanager.googleapis.com/read_requests", "project": "p", "limit": 3}` sets one for a project, or without `project` for every project, while the instance runs; `DELETE` restores the default (without `metric`, every metric's). The configuration file's `requestQuotas` sets them for every project at `up`; a granted Cloud Quotas QuotaPreference, which the console's Quotas & System Limits tab sets, is a project's limit over these (#2090). See [parametermanager.md](parametermanager.md#request-quotas). |
| `GET /admin/local-models`, `POST /admin/local-models/{id}/{action}` | The local AI models (#1396): each catalogued model's state, and `download` (with `{"confirmBytes": N}`, the exact pinned size; every file verified against its pinned SHA-256), `cancel`, `load`, `unload` and `delete`, through the same manager as the console's Local models page ([embeddings.md](embeddings.md)) |
| `GET /metrics` | Request counters and latency histograms for every service with a call observer: Cloud Tasks, Cloud Run, Secret Manager, Cloud KMS, Cloud Scheduler, Cloud Logging, Resource Manager, the builtin Cloud Storage server, Pub/Sub (#1266), Bigtable (#1267), and Spanner, Firestore and Datastore through the call fronts in their pods, a pod's calls as well as the host's (#1288), in the Prometheus text format: `cloudburrow_requests_total{service,method,code}`, `cloudburrow_request_duration_seconds`, and `cloudburrow_service_measured{service} 0` for each enabled service with none (the opt-in backends with no front, whose calls go over a port-forward and are not seen: Cloud SQL, Memorystore). The unmeasured set is derived from the observers `up` registers, and the console's `/monitoring` page reads the same one (#600) |

From the CLI, against the running `up` of the configured instance (`--name`):

```sh
cloudburrow seed seed.json                   # POST /admin/seed; --if-not-exists to repeat safely
cloudburrow reset                            # POST /admin/reset
cloudburrow reset --service pubsub --project dev-project
cloudburrow reset --reseed                   # reset, then re-apply up's --seed-file
cloudburrow events --service tasks --limit 20
cloudburrow events --since 10m --format json # one JSON object per line
```

Each exits 0 on success and 1 on a refusal or a failure, printing the API's error, and
per component for a partial reset. With no `up` running, `seed` and `events` exit 1, and
`reset` falls back to deleting the managed namespace ([above](#commands)).

The same with curl:

```sh
TOKEN="Authorization: Bearer $(cat ~/.cloudburrow/cloudburrow/admin-token)"
curl -H "$TOKEN" -X POST localhost:9000/admin/seed -d '{
  "components": {"tasks": {"queues": ["projects/dev-project/locations/us-central1/queues/work"]}}
}'
curl -H "$TOKEN" -X POST localhost:9000/admin/reset
curl -H "$TOKEN" -X POST "localhost:9000/admin/reset?service=pubsub&project=dev-project"
curl -H "$TOKEN" "localhost:9000/admin/events?service=tasks&limit=20"
```

**What is recorded.** Every API call on a port CloudBurrow serves itself — Cloud Tasks,
Secret Manager, the Cloud Run v2 adapter, Cloud KMS, Cloud Scheduler and Cloud Logging, over gRPC
and JSON — is an event with `kind`
`request`, the method as its `target`, and `detail` holding the resource it addressed, the
project, the canonical status code (`NOT_FOUND`, not gRPC's `NotFound`), `duration_ms` and the
transport. No payload and no query string is ever recorded: a Secret Manager value read
through the API does not reach the event log. Storage, Pub/Sub and the opt-in emulators are
**not** recorded, because their traffic goes over a raw port-forward to an upstream process.

`since` takes an RFC 3339 timestamp and returns only events strictly after it, so a caller
polling with the last `time` it saw gets each event once. The ring holds the most recent 1000
events.

**What a reset clears.** Cloud Tasks queues and tasks; every Cloud Storage bucket and object,
and the notification configurations on them; Pub/Sub subscriptions, snapshots, topics and schemas (#889); and
Secret Manager secrets with all their versions; and what the Spanner, Bigtable and Firestore
fronts keep, their backups, schedules, views and the rest, with Bigtable's instances and their
tables (#1514); Datastore entities, BigQuery datasets and Memorystore instances, for the default
and the registered projects (#1540). Cloud Run's workloads are left by a full reset and deleted
by a project's. And, each by `project=` too, which a project's purge uses (#1537): the Cloud
SQL Admin API's (component `sqladmin`, #1541) created instances, with their servers, standbys
and volumes and so their users and databases, its source representation instances, backups
(final ones too) and their dumps, client certificates and operations, where the servers `up`
runs stay, being every project's, and lose only the project's client certificates; Backup and
DR's (`backupdr`, #1542) vaults, data sources, backups with the backup runs that hold them,
plans, associations, trials and operations; and Artifact Registry's (`artifactregistry`,
#1543) repositories, with their images, packages, versions, tags, files, rules, attachments and
IAM policies, and projects' settings, VPC-SC configs and `projectConfig`s, on disk too; images
built under a repository's URL stay loaded in the cluster, as `DeleteRepository` leaves them.
Each is cleared through the service's own API or front,
so a reset is only what a client could have done one call at a time. Two services are
deliberately left out:

- **Pub/Sub's internal event topic** survives, because it carries storage notifications to
  their topics and deleting it would stop them silently until the next restart.
- **Pub/Sub state in a project CloudBurrow has never seen** survives a full reset. The emulator
  cannot list projects, so "every project" means the instance's default project plus the
  registered ones. Resetting that project by name with `project=` does reach it.

`service=` narrows a reset to the services named. It may be repeated or comma-separated.
Services always reset in registration order (tasks, storage, pubsub, secretmanager) whatever
order they are named in: storage goes before Pub/Sub so that notification configurations are
removed before the topics they point at. `project=` limits a reset to one project, for the
services that can honour it (`GET /admin/instance` names them as `byProject`); a project's
purge runs the same per-project resets. Since #1540 that includes Cloud Run (the project's
services, jobs, worker pools, instances and functions with their Eventarc triggers, through the
adapter's own deletes, and its Cloud Build state), Spanner, Bigtable and Firestore (each front's
`/cloudburrow/front-state/reset?project=`, which deletes the project's instances, tables or
documents in the emulator as well as the front's records), Datastore (every entity of the
project, in every namespace, through the Datastore API), BigQuery (the project's datasets with
their contents, and the front's undelete copies) and Memorystore (the project's instances and
their servers; the instance `up` runs stays). Since #1550 a purge also reaches what the
emulators cannot list by project, because the fronts keep what calls name: Firestore documents
in a database the Admin API never made (the call front shows the Admin API each call's
database), Bigtable tables under an instance the instance admin never made (the Bigtable front
keeps every instance a call names), and Datastore entities in a named database (the Datastore
call front keeps each named database a call's routing header names, as an entity of its own in
the emulator's `cloudburrow-datastore-named-databases` project, so the record lives exactly as
long as the data; the purge asks the front for them at `/cloudburrow/datastore/databases/forget`,
internal). A call over REST names its Datastore database only in its body, which the front does
not read; the official clients' gRPC calls name it in their routing header. An unknown service
name is refused with a 400, and resets nothing.

**Project numbers** (#1544). Each project's record keeps its number. A project created under
an ID never used before gets the number derived from the ID, as before; one created again under
a purged ID gets a new random one, and a purged project's number is never given out again. `up`
pushes the numbers that differ from the derived ones to the builtin storage server and (#1551)
the BigQuery front, at start and after every create and purge, over each one's tunnel
(`POST /_cloudburrow/project-numbers`, internal), so the buckets, ACL entities and service
agent, and BigQuery's `projects.getServiceAccount`, report them. The BigQuery front keeps them
in its state directory.

**Seeding.** One document can seed Cloud Tasks queues, Cloud Storage buckets and objects,
Pub/Sub schemas, topics and subscriptions, Secret Manager secrets with their versions, and Cloud
Scheduler jobs (#600). The schema is
[`seed.schema.json`](seed.schema.json). A component is seeded only on an instance that serves it,
and Cloud Scheduler is opt-in, so this one needs an `up` whose `--services` include `scheduler`
as well as `storage`, `pubsub` and `secretmanager`; on the default services it is refused with
`unknown component "scheduler"` and nothing is seeded. `$TOKEN` is the header from the curl
example above:

```sh
curl -H "$TOKEN" -X POST localhost:9000/admin/seed -d '{"components": {
  "storage": {"buckets": [{"name": "assets", "objects": [
    {"name": "config.json", "content": "{\"debug\": true}", "contentType": "application/json"},
    {"name": "logo.png", "contentBase64": "iVBORw0KGgo="}]}]},
  "pubsub": {"topics": [{"name": "projects/dev-project/topics/orders"}],
    "subscriptions": [{"name": "projects/dev-project/subscriptions/orders-sub",
      "topic": "projects/dev-project/topics/orders", "ackDeadlineSeconds": 30}]},
  "secretmanager": {"secrets": [{"name": "projects/dev-project/secrets/api-key",
    "versions": [{"data": "s3cret"}]}]},
  "scheduler": {"jobs": [{"name": "projects/dev-project/locations/us-central1/jobs/nightly",
    "schedule": "0 3 * * *", "timeZone": "Europe/London",
    "httpTarget": {"uri": "http://127.0.0.1:8080/nightly", "httpMethod": "POST", "body": "{}"}}]}
}}'
```

Each resource is created through the service's own API, so a seed can reach no state the
API would refuse, and a seeded upload triggers notifications as a client's does. A Scheduler
job takes the REST API's field names (`body` and `data` also have `bodyBase64` and
`dataBase64` forms), is checked by the same validation `CreateJob` applies, and is created
`ENABLED` with its next run computed from its schedule; output-only fields such as `state`
are not taken.

- **Every document is validated before anything is created.** An unknown component, an unknown
  field or a malformed value is a 400 that names the component and the field, and nothing is
  seeded.
- **Fields the emulator is not known to honour are refused by name**, never dropped: Pub/Sub
  `kmsKeyName`, `bigqueryConfig` and `cloudStorageConfig`. An `httpTarget` may set `oidcToken` or `oauthToken`
  (#1243), minted locally at each attempt as for a job created through the API. Bucket `labels`, `location` and `storageClass` are seeded and kept (#503).
- **App Engine targets** (#1447), as the API takes them. A Scheduler job may have an
  `appEngineHttpTarget` (`httpMethod`, `relativeUri`, `headers`, `body` or `bodyBase64`, and
  `appEngineRouting` with `service`, `version` and `instance`), checked by `CreateJob`'s validation: a
  `relativeUri` must begin with `/`, and a body is allowed only with POST or PUT. A Cloud Tasks queue may
  be an object instead of a name, `{"name": ..., "appEngineRoutingOverride": {"service": ..., "version":
  ..., "instance": ...}}`. A routing's `host` is output only, computed as Google computes it, and is
  refused. This instance has no App Engine, so every attempt of such a job, or of an App Engine task in
  such a queue, fails `NOT_FOUND` (HTTP 404) and is retried by its retry config
  (`TestAppEngineSeedIsReadBackByTheOfficialClients`).

  ```json
  "tasks": {"queues": ["projects/dev-project/locations/us-central1/queues/plain",
    {"name": "projects/dev-project/locations/us-central1/queues/routed",
     "appEngineRoutingOverride": {"service": "worker", "version": "v1"}}]},
  "scheduler": {"jobs": [{"name": "projects/dev-project/locations/us-central1/jobs/cron",
    "schedule": "0 * * * *",
    "appEngineHttpTarget": {"relativeUri": "/cron", "appEngineRouting": {"service": "worker"}}}]}
  ```
- **Pub/Sub schemas** (#890). `pubsub.schemas` declares schemas, each a `name`
  (`projects/{project}/schemas/{schema}`), a `type` and a `definition`, created with one revision
  before any topic. The type is `AVRO` or, since #1446, `PROTOCOL_BUFFER`: the emulator refuses
  Protocol Buffer schemas, and CloudBurrow's Pub/Sub front, which the seed goes through, serves
  them. Every definition is checked with the
  API's `ValidateSchema` before anything is seeded, and one it refuses is a 400 with its message. A
  topic's `schemaSettings` names a schema, from the same seed or one that exists, and an `encoding`,
  `JSON` or `BINARY`, both required; the emulator then refuses a message that does not conform.
  Revision IDs are not taken, since a seeded schema's revision ID is the API's to assign. A reset
  deletes a project's schemas with its topics (#889), so `reset?reseed=true` seeds them again.

  ```json
  "pubsub": {
    "schemas": [{"name": "projects/dev-project/schemas/order", "type": "AVRO",
      "definition": "{\"type\":\"record\",\"name\":\"Order\",\"fields\":[{\"name\":\"id\",\"type\":\"string\"}]}"}],
    "topics": [{"name": "projects/dev-project/topics/orders",
      "schemaSettings": {"schema": "projects/dev-project/schemas/order", "encoding": "JSON"}}]
  }
  ```
- **Pub/Sub subscription expiration and retention** (#899). A subscription takes
  `expirationPolicy` (`{"ttl": "86400s"}`, or `{}` for one that never expires; without it, Google's
  31-day default), `messageRetentionDuration` (600s to 2678400s, 10 minutes to 31 days, as
  `google/pubsub/v1/pubsub.proto` bounds it; without it, 7 days) and `retainAckedMessages`. A ttl
  Google refuses, under 1 day or under the message retention (7 days when none is given), is a 400
  before anything is seeded, by the same check CloudBurrow's Pub/Sub front applies to a create, and
  the ttl is then enforced by the front's clock like any other (`TestPubSubSeedExpirationAndRetention`).

  ```json
  "subscriptions": [{"name": "projects/dev-project/subscriptions/short-lived",
    "topic": "projects/dev-project/topics/orders",
    "expirationPolicy": {"ttl": "86400s"}, "messageRetentionDuration": "3600s",
    "retainAckedMessages": true}]
  ```
- **Re-seeding a resource that exists is a 409.** Set `ifNotExists: true` on a component to skip
  existing resources instead, which makes a seed safe to repeat; `?ifNotExists=true` on the
  request (`cloudburrow seed --if-not-exists`) sets it on every component. Objects are checked one by one.
  A secret that exists is skipped whole, versions included: versions have no names, so adding
  them again would duplicate them.
- Components are seeded in name order. A failure part-way through, such as a conflict, reports
  which components were already seeded.

**A seed file at startup.** `up --seed-file seed.json` (`CLOUDBURROW_SEED_FILE`, config
`seedFile`) applies a seed document, the same body `/admin/seed` takes, every time the instance
starts:

- **Validated before anything is created.** An unknown component, a component for a service that
  is not enabled, or a bad field makes `up` exit non-zero with the error, before a cluster exists
  or a credential is written. Nothing is seeded.
- **Applied once the services start and before the instance reports ready**, so `wait` and
  `up --detach` return with it in place, and ready.d hooks see it.
- **Idempotent.** Every component is applied with `ifNotExists`. A persistent instance restarted
  with the same file already has what the file declares, and that is not an error. A resource
  that has since been changed is left as it is.

`POST /admin/reset?reseed=true` resets, then re-applies the startup seed, so the instance holds
exactly what the file declares and nothing created since. With `service=`, only the named services
are reset and reseeded. It is refused, resetting nothing, when `up` had no seed file, or together
with `project=`, since a seed file is not scoped to one project.

**Reset attempts every component even when one fails** and
reports per-component results: a partial reset that claimed success would leave you debugging
state you believed was cleared.

## Health and readiness

The control port serves two endpoints:

- `GET /healthz` — process liveness. `200` whenever the process is serving.
- `GET /readyz` — actual initialisation. `200` only when every component started, `503`
  otherwise, with a per-component breakdown and the underlying cause.

A process that is alive but failed mandatory startup answers `200` on health and `503` on
readiness, so a caller can tell "alive but broken" from "not listening" — and never proceeds
against a half-initialised instance.

## The default project

Every instance serves one project by default. It is the project the console
opens on, the one the ADC fixture and the metadata server report, the one
`cloudburrow env` exports as `GOOGLE_CLOUD_PROJECT` and `CLOUDSDK_CORE_PROJECT`,
and the one the project registry is seeded with. `up` and `status` both print it.

It is the instance name **when the name is also a valid project ID** — 6–30
characters, lowercase letters, digits and hyphens, starting with a letter and not
ending with a hyphen. The default name, `cloudburrow`, qualifies, as does any
name that worked before this rule was written down.

A name that does not qualify is still a valid instance name — the instance-name
rule allows 1–32 characters and a leading digit — so the project is derived from
it, deterministically, by the smallest change that qualifies:

| Instance name | Default project | Why |
|---|---|---|
| `cloudburrow` | `cloudburrow` | Already a valid project ID |
| `demo` | `demo-local` | Shorter than 6 characters |
| `1box` | `cb-1box` | Starts with a digit |
| 31–32 characters | the first 30 | Longer than 30, with any trailing hyphen trimmed |

`--project` sets it explicitly, and wins over both. An invalid `--project` is
refused when the configuration loads rather than at the first API call.

**Why this exists.** The name used to be the project unconditionally. An instance
started with `--name demo` came up healthy, opened the console on project `demo`,
and then had every Cloud Run deploy and Cloud Tasks operation in that project
refused as a malformed resource name — with nothing pointing at the instance name
as the cause ([#255](https://github.com/cloudburrow/cloudburrow/issues/255)).

