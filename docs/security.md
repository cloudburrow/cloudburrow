# Local security model

Every CloudBurrow service API needs a credential the instance issued (#3413): a call without one,
or with a token the instance did not mint, is Google's 401 `UNAUTHENTICATED`, on every port and
whatever `--iam-enforcement` says; what Google serves anonymously (`allUsers` reads, signed URLs,
an unauthenticated Cloud Run invoke, Firebase client calls under Security Rules, health, token and
certificate endpoints) stays open ([credentials.md](credentials.md)). It stores IAM policies
without enforcing them unless `--iam-enforcement=on`, apart from the local checks
[ADR-0006](adr/0006-iam-policy-surface.md) lists; its credentials authorise nothing at Google, and
its Secret Manager and Cloud KMS are not secret stores ([status.md](status.md)). What it does
defend is the developer's machine: the instance's state, the admin API that wipes it, and the
console's terminal, which is a shell. This page describes who can reach CloudBurrow's ports, what
stops them, and which tests fail if a defence is removed. The decisions behind it are in
[ADR-0004](adr/0004-local-access-and-no-authentication.md). How to report a vulnerability is in
[SECURITY.md](../SECURITY.md).

## Who can reach a CloudBurrow port

| Who | How | What stops them |
|---|---|---|
| Another machine | the network | every listener binds `127.0.0.1`; `--allow-remote` is needed to bind anything else, and `up` warns when it is set |
| A web page, by DNS rebinding | `attacker.example` re-resolves to `127.0.0.1`, so the page is a same-origin peer | the **Host check**: every HTTP listener answers only to an IP literal, `localhost`, `*.localhost` and the names CloudBurrow publishes (421 otherwise) |
| A web page on another site | `fetch("http://127.0.0.1:…", {mode: "no-cors"})` or a form POST | the **Origin check**: a request whose `Origin` is not loopback, the listener's own or allowed is refused (403, no CORS headers) |
| A pod in the cluster | `cloudburrow-host`, `host.docker.internal`, and a Service's own name, such as `bigquery.<namespace>.svc.cluster.local` | it reaches the service APIs by design (#575), never the control port; the admin API needs the instance's token. The fronts in the emulators' pods check Host and Origin as the host's listeners do, and answer to their own Service's names (#1587) |
| Another local user | the loopback ports, and the state directory | the admin token, and an owner-only instance directory |

## The checks, one by one

Each row names the test that fails if the protection is taken away. The review that measured
them on a running instance is #1586.

| Check | Found (2026-10-17) | Protection | Test |
|---|---|---|---|
| **Bind addresses** | every listener of `up`, its kubectl tunnels and the kind node's published ports are on `127.0.0.1` (`lsof -nP -iTCP -sTCP:LISTEN`) | loopback by default; `--allow-remote` opt-in | `cmd/cloudburrow` `up_test.go` refuses `--bind-address 0.0.0.0` without `--allow-remote`, and `storageserver_test.go` a non-loopback `--listen` |
| **DNS rebinding** | Service Usage, Cloud SQL Admin and Backup and DR, three in-process REST APIs, answered `Host: attacker.example` | **fixed**: they are behind `hostguard.Wrap` like every other listener | `test/repo` `TestEveryHTTPListenerIsGuarded` fails for any `http.Server` not wrapped or listed with a reason; `internal/console` and `internal/metadata` rebinding tests |
| **CSRF** | a cross-site `text/plain` POST created a Cloud Tasks queue and a KMS key ring; the console API and the admin API refused it | **fixed**: `hostguard.Wrap` checks `Origin` on every listener it guards (below) | `internal/hostguard` `TestWrapRefusesCrossSiteRequests` |
| **Fronts in the pods** (#1587) | the BigQuery, Bigtable, Pub/Sub and call fronts (Spanner, Firestore, Datastore) serve their Service's port in the emulator's pod with no Host or Origin check of their own, trusting the host's tunnel; but pods reach them by the Service's name, kubectl's own listener reaches them past the tunnel guard, and Bigtable's and Spanner's gRPC tunnels are raw although the Bigtable front serves REST and a reset over HTTP/1.1 there | **fixed**: each front's listener is behind `hostguard.WrapService`, which also answers to the names pods dial its Service by (`bigquery`, `bigquery.<namespace>.svc`, `bigquery.<namespace>.svc.cluster.local`) and to no other Service's. Measured through a raw `kubectl port-forward` to the BigQuery Service: `Host: evil.example` 421, `Origin: https://evil.example` 403, a `text/plain` POST 403; `Host: bigquery.cloudburrow.svc.cluster.local` and `127.0.0.1` 200 | `internal/bigqueryfront` `TestRunGuardsHostAndOrigin`, `internal/bigtablefront` and `internal/pubsubfront` `TestFrontRefusesForeignHostAndOrigin`, `internal/callfront` `TestServerRefusesForeignHostAndOrigin`, `internal/hostguard` `TestWrapServiceAnswersToItsServiceName`; `test/repo` `TestEveryHTTPListenerIsGuarded` no longer lists them |
| **CORS** | the Pub/Sub and Firestore emulators behind the tunnels echoed any `Origin` with `Access-Control-Allow-Credentials: true`, so any page could read and write them | **fixed**: the tunnel guard refuses a foreign `Origin`, preflight included, before the emulator sees it | `internal/netfwd` `TestGuardRefusesAForeignOrigin` |
| **Admin API** | every `/admin` route needs `Authorization: Bearer <token>`; no cookie or query parameter is accepted, so a page cannot send it | per-instance token (#553), and the Origin check | `internal/admin` `TestAdminRoutesRequireTheToken` |
| **Metadata server** | `Metadata-Flavor: Google` is required, as on GCE, except on `/token`, `/certs` and IAM Credentials, which Google's clients call without it | the header, and the Origin check, which also covers `/token` | `internal/metadata` `TestFlavorHeaderIsRequired`, `TestMetadataRefusesCrossSitePages` |
| **Console terminal** | the WebSocket upgrade must carry `Origin` naming exactly the console, from a loopback peer | as found | `internal/console` `TestTerminalUpgradeIsRefusedToAnyOtherOriginOrHost` |
| **File permissions** | the instance directory, `admin-token`, `credentials.json`, `credentials-key.pem`, `kubeconfig`, `up.json` and `up.log` were owner-only; an instance directory that already existed with a looser mode stayed that way | **fixed**: `up` tightens the instance directory to `0700` | `cmd/cloudburrow` `TestTheInstanceDirectoryIsMadeOwnerOnly`; `internal/metadata` credentials mode test |
| **Logs and `diagnose`** | no admin token, access token or key in `up.log` or a bundle; the redaction missed a quoted JSON value (`"admin_token": "…"`), a bare `Bearer …` and the body of a PEM key (it cut only the `BEGIN` line) | **fixed** in `console.Redact`, which the console's log views and every `diagnose` file go through | `internal/console` `TestCredentialsAreRedactedBeforeStorage` |

## The Origin check

`internal/hostguard` (`crosssite.go`) serves a request carrying `Origin` only when the origin is:

- **loopback**: `http://` or `https://` at `127.0.0.0/8`, `[::1]`, `localhost` or a name under
  `.localhost`, on any port. A page served from this machine is code the developer chose to run,
  such as a web app under development using the Firestore or Pub/Sub emulator;
- **the listener's own**, the scheme and `Host` the request came to, which the Host check has
  already vouched for: the console's own page, also under `--allow-remote`;
- **allowed** with `up --cors-allow-origin` (config `storage.corsAllowOrigins`). The flag first
  opened Cloud Storage (#677); it now admits the origin on every listener.

A request with no `Origin` is served: the SDKs, `gcloud`, Terraform and `curl` send none, and a
browser sends one on every cross-origin request except a GET or HEAD it makes without CORS (an
image, a script, a link), whose answer the page cannot read. An unsafe method with no `Origin`
but with `Sec-Fetch-Site: cross-site` or `same-site` is refused too. Cleartext HTTP/2, which is
how gRPC arrives and which no browser can send, is not checked, as for the Host check.

The builtin Cloud Storage server checks `Origin` itself, because its CORS answers depend on it
(#677), so it is wrapped with `hostguard.WrapHost`. The console API adds its own stricter check:
`Sec-Fetch-Site` must be `same-origin`, `none` or absent, and `Origin` must be the console's own, so
another loopback page cannot drive it either.

## Nothing reaches Google

Everything runs locally: a tool pointed at an instance must never send a call to a real Google
API, even for an API the instance does not serve (#1975). A tool configuration that leaves an
endpoint unset falls back to that API's `googleapis.com` default, so every configuration
CloudBurrow writes sets **every** endpoint setting the pinned tool has: the served ones at the
instance, every other one at a local refusal, `/_cloudburrow/unserved/<setting>/` on the Resource
Manager port, which every instance serves. It answers any request with `400 FAILED_PRECONDITION`
(no tool retries it) and the message "CloudBurrow refused this request locally: <setting> is not
served by this instance ... nothing was sent to Google".

| Configuration | What it sets |
|---|---|
| `cloudburrow terraform` | All 185 `*_custom_endpoint` arguments of hashicorp/google 8.12.0 and all 199 of google-beta 8.12.0: the local ones and the refusals the provider reads no variable for in the provider block, every other refusal as its `GOOGLE_*_CUSTOM_ENDPOINT` variable for the run. A module that uses `google-beta` gets a `google-beta` block too (before #1975 it got none, so its resources went to Google). The unserved-resource guard (`unpointedResources`) still refuses, before Terraform runs, the families and data sources the provider sends to a fixed Google host whatever the endpoints say. |
| `cloudburrow env --format terraform` | The same, as variables. Four arguments read no variable (`billing_`, `cloud_resource_manager_`, `core_billing_`, and google-beta's `runtimeconfig_custom_endpoint`), so with plain `terraform` and this format they keep their Google default; use `cloudburrow terraform`. |
| `cloudburrow gcloud-setup` | All 202 `api_endpoint_overrides` properties of gcloud 593.0.0, and `auth/token_host` at the instance's token endpoint (gcloud's default is `oauth2.googleapis.com`). `core/check_gce_metadata = false` and `metrics/environment`, so gcloud never looks up `metadata.google.internal` (#2038, [below](#no-google-name-is-resolved-2038)). |
| `cloudburrow env` (shell, plain, json) and the GitHub action | All 202 as `CLOUDSDK_API_ENDPOINT_OVERRIDES_*`: the served ones at the instance, the rest at the refusal (#1977; before, only the served ones, so gcloud sent the rest to Google). Every format also sets `CLOUDSDK_AUTH_TOKEN_HOST` and `CLOUDSDK_AUTH_MTLS_TOKEN_HOST` at the instance's token endpoint (#2034; before, gcloud refreshed an `auth/credential_file_override` at `oauth2.googleapis.com`, whatever the file's `token_uri`), and the metadata variables of [No Google name is resolved](#no-google-name-is-resolved-2038) (#2038). The action exports `env --format plain`, and hooks get the same variables. Pod env (`--format kubernetes`, the console terminal's pod) and docker-compose do not carry the refusals, and the console's Connect page names them in one line instead of listing them. |
| The compat harness | `gcloudRestrictConfig` replaces an override the harness does not vouch for with the refusal; it used to drop it, leaving gcloud at Google behind only the egress block. Every gcloud, gsutil, bq, Terraform and OpenTofu run is in the tools container, on an internal Docker network with no route out, where any attempt off the loopback is logged as an escape and fails the test (#2174, test/compat/README.md). No proxy variable is part of that block: the harness sets none for a tool and the shim passes none the run inherited, so every attempt meets the network and is counted; CI installs none of the tools on the runner. The official Python and Node.js suites (`make compat-python`, `make compat-node`) run the same way, in their box (`test/tools/sdkbox`), never on the host, where only their in-process guards stood and Python's gRPC, from C, was out of their sight; any attempt off the loopback fails the run, and CI sets up no Python or Node.js on the runner for them (#2174, test/compat/README.md). The harness's own Go test binaries (`compat.test`, `browser.test`, test/e2e's and test/k8s's), which build Google's Go clients in process on the host, run in CI in `test/tools/gocage`'s cage: a cgroup whose sockets iptables lets reach only the loopback and the private ranges, every DNS query answered 198.18.0.1 and every other attempt logged by the sink, refused and counted against the run, so a client that missed `requireLocal` or its endpoint option is still stopped (#2389). `TestGoClientsBlockedAtTheNetworkLayer2389` proves it in the storage shard with clients that have no endpoint at all. On macOS, which has no per-process filter, the binaries still run with the configuration checks only; the cage says so on every run. The instance's kind nodes, and the workloads the tests deploy on them (Cloud Run, Functions, Kubernetes Engine pods and the rest, some with Google clients), are behind a network-layer block of their own in CI (`test/tools/kindblock`, #2390): in each node's network namespace only the loopback, the private ranges and the host's gateway pass; every other connection and every DNS query but the cluster's goes to a sink on the node that logs and refuses it, and an attempt at a Google host fails the job. No proxy; the nodes' images are prefetched outside the block, those a test asks for (other Cloud SQL, Memorystore and Managed Kafka versions) imported from the run's `node-images` artifacts when a node asks, and the sink answers a name under the node's own search domains NXDOMAIN so a pod's search walk reaches the cluster's DNS name. Inside the Go clients' cage, a test's `docker build` is relayed to the docker outside it (builds only, never a push), and nothing in the cage gains a route out. The product leaves its workloads' egress as it was: the block is the harness's opt-in. |

The inventories are snapshots of the pinned versions (`internal/unserved`, regenerated by
`scripts/endpoint-inventory.sh`). `TestEndpointInventoriesMatchThePins` (test/repo) fails when a
pin in `dependencies.json` moves without them, and the compat test
`TestPinnedToolsGainNoUnmappedEndpoint` reads the real provider schema and gcloud's
`api_endpoint_overrides` section and fails when either has a setting the inventory lacks.
`TestTerraformRefusesAnUnservedResourceLocally` and `TestGcloudRefusesAnUnservedAPILocally` apply
a `google_dns_managed_zone` and run `gcloud dns managed-zones list` (Cloud DNS, which no instance
serves; Workflows until #1986) with egress to Google blocked, and see the refusal.
`TestEnvRefusesAnUnservedGcloudAPILocally` runs `gcloud dns managed-zones list` in a shell
that only ran `eval "$(cloudburrow env)"` (a fresh gcloud configuration, with only the credential
`env` exports),
behind a proxy that fails the test on any request off the machine, and sees the refusal.

What no configuration can redirect, and so only an egress block (a proxy or firewall) stops:

- **gcloud APIs with no override.** gcloud 593.0.0 has clients for 21 APIs that have no
  `api_endpoint_overrides` property (`admin`, `agenticapplications`, `artifactscanguard`,
  `bigquerydatatransfer`, `billingbudgets`, `blockchainnodeengine`,
  `blockchainvalidatormanager`, `connectors`, `dataform`, `dialogflow`, `dlp`,
  `essentialcontacts`, `gsuiteaddons`, `hstprof`, `microservices`, `serviceconsumermanagement`,
  `servicenetworking`, `telemetrymanagement`, `translate`, `videointelligence`, `websecurityscanner`): gcloud resolves
  their endpoint with no property to read. `gcloud-setup` names them in the file and on stderr.
- **`gcloud transfer authorize`** asks for the client by its real name, `storagetransfer`, not
  the alias `transfer` the property is named for (`surface/transfer/authorize.py`), so it calls
  `storagetransfer.googleapis.com` whatever `transfer` says. Every other `gcloud transfer`
  command asks for `transfer` and honours it. There is no `storagetransfer` property: a
  configuration that writes one is ignored.
- **Speech-to-Text v2's gcloud commands** (`gcloud alpha ml speech recognizers` and
  `gcloud alpha ml speech locations`, #1945) replace the `speech` override, for each call, with
  `https://LOCATION-speech.googleapis.com/`, built from the generated client's `BASE_URL`
  (`api_lib/ml/speech/client.py`), so they call Google whatever the configuration says. No
  test runs them. The API they call is served locally: use the official client libraries
  (`cloud.google.com/go/speech/apiv2` and the others) with the local AI endpoint, or the
  console's Speech-to-Text pages. The v1 commands (`gcloud ml speech recognize`) honour the
  override, which `gcloud-setup` points at the local refusal (v1's JSON surface is not served;
  its gRPC is).
- **A newer tool than the pin.** A provider or gcloud release newer than the inventory may have
  endpoint settings it does not name, which stay at their default. Older providers ignore the
  variables they do not have.
- **Client libraries.** `cloudburrow env` exports `*_EMULATOR_HOST` for the emulators and
  `CLOUDBURROW_*_ENDPOINT` names that no library reads; a library with no endpoint variable of
  its own takes its endpoint only from client options (`option.WithEndpoint`), so for any API
  the code does not configure it calls Google. The environment alone cannot redirect it: the one
  catch-all the libraries read, `GOOGLE_CLOUD_UNIVERSE_DOMAIN`, breaks served clients in one
  library or another whichever way it is set (measured below), so `env` does not export it.
- **Python's Regional Access Boundary lookup with google-auth 2.55.0 to 2.62.2** (#1981). Those
  releases start a background lookup at
  `iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/<email>/allowedLocations` for every
  service-account credential in the default universe, the ADC fixture included, even for a client
  pointed at the instance, and no variable turns it off. google-auth 2.63.0 (2026-11-20) made the
  lookup opt-in, and `env` exports the switch as off, so with 2.63.0 or later nothing is looked up
  ([below](#the-auth-libraries-regional-access-boundary-lookup-1981)). Upgrade google-auth, or
  only an egress block stops those versions.
- **gcloud with a real account under `env`.** `env` exports `CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE`
  (#3413), gcloud-setup's `authorized_user` credential, so gcloud sends that credential and not
  your account's, and refreshes it only at the exported `CLOUDSDK_AUTH_TOKEN_HOST`, the instance
  (#2034). Before #3413 `env` exported `CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true` (#2040) and gcloud
  sent none. Unsetting the override brings back your own account for a command, and with it the
  lookup below (docs/credentials.md).
- **Hard-coded Google URLs in the provider**, which `unpointedResources` refuses by resource
  type and `--intercept-hardcoded` serves locally (#1578). One is not a resource: under `TF_LOG`
  at `DEBUG` or `TRACE` hashicorp/google asks `https://openidconnect.googleapis.com/v1/userinfo`
  for the identity it logs. Only `--intercept-hardcoded` keeps that request local, served by the
  metadata server's OpenID Connect userinfo (#2279); without the flag it goes to Google.
- **Node's token exchange at `oauth2.googleapis.com`** for a service account key or an
  `authorized_user` file, a program's own `getAccessToken()` (#2040): served locally only under
  `cloudburrow node`; a Node process started any other way still sends it
  ([below](#no-google-name-is-resolved-2038)).

### No Google name is resolved (#2038)

Before #2038 every gcloud command run under `cloudburrow env` looked up `metadata.google.internal`
through the developer's resolver, with `core/check_gce_metadata` off too. Nothing answered off GCE,
but the name left the machine. From each library's source:

| Tool | What looks the metadata server up | What `env` sets |
|---|---|---|
| gcloud 593.0.0 | Every request's User-Agent calls `metrics.GetMetricsEnvironment`, which asks `gce_cache.GetOnGCE` unless `metrics/environment` is set, whatever `core/check_gce_metadata` says. The probe, and every other metadata read (`gcloud auth revoke`, `gcloud storage diagnose`, the GCE credential provider), goes to `gce_read.GOOGLE_GCE_METADATA_URI`, built from `GCE_METADATA_ROOT` (default `metadata.google.internal`); gcloud never reads `GCE_METADATA_HOST` there. `GCE_METADATA_IP` only exempts the IP from the proxy (`requests.py`). | `CLOUDSDK_METRICS_ENVIRONMENT=cloudburrow`, `CLOUDSDK_CORE_CHECK_GCE_METADATA=false`, `GCE_METADATA_ROOT` at the instance's metadata port; also `CLOUDSDK_CORE_DISABLE_USAGE_REPORTING=true` and `CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK=true`, as gcloud-setup's file does, so gcloud sends no statistics and asks for no update. |
| Python `google-auth` 2.63.1 (2.62.2 before #1981) | `compute_engine._metadata`: `GCE_METADATA_HOST`, else `GCE_METADATA_ROOT`, else `metadata.google.internal`; `ping` (`is_on_gce`) goes to `GCE_METADATA_IP`, default `169.254.169.254`. | `GCE_METADATA_HOST` (already), and `GCE_METADATA_IP` at the instance. |
| Go `cloud.google.com/go/compute/metadata` 0.10.0 (used by `golang.org/x/oauth2/google` and `cloud.google.com/go/auth`) | `OnGCE` returns true at once when `GCE_METADATA_HOST` is set; otherwise it races `169.254.169.254` with a lookup of `metadata.google.internal.`. Reads go to `GCE_METADATA_HOST`. | `GCE_METADATA_HOST` (already). |
| Node `gcp-metadata` 9.2.3 (under `google-auth-library` 11.3.4) | The base URL is `GCE_METADATA_IP`, else `GCE_METADATA_HOST`, else `169.254.169.254`; `isAvailable` also races `metadata.google.internal.` unless either variable is set. | `GCE_METADATA_HOST` (already) and `GCE_METADATA_IP`, both the instance. |
| Java `google-auth-library-oauth2-http` 1.58.0 | `ComputeEngineCredentials.getMetadataServerUrl`: `GCE_METADATA_HOST`, else `http://metadata.google.internal`. | `GCE_METADATA_HOST` (already). |

`gcloud-setup` writes a configuration file, which cannot set `GCE_METADATA_ROOT`: it sets
`core/check_gce_metadata = false` and `metrics/environment`, which stop the per-request probe and
the credential provider. `gcloud auth revoke` and `gcloud storage diagnose` still read the metadata
server under it alone; `eval "$(cloudburrow env)"` covers them.

`TestEnvResolvesNoGoogleName` measures it at the network layer, in the container of
`TestServedClientsSendNothingOffTheMachine` (an internal Docker network; every DNS query goes to a
resolver that logs the name and answers an address routed nowhere, every connection off the
machine to a sink that logs and closes it; a relay forwards only the instance's ports the
variables name). It runs gcloud 593.0.0 (`version`, `config list`, `auth list`, `storage ls`
without an account and with credentials disabled, `pubsub topics list`) under the variables of
`cloudburrow env --format plain` alone and under gcloud-setup's configuration alone, and the Go,
Python, Node and Java auth libraries (Application Default Credentials from the fixture, and
Compute Engine credentials and project from the metadata server). A control lookup of
`control.googleapis.com` must be logged, and gcloud under the variables before #2038 must be seen
looking up `metadata.google.internal`; any other lookup of a Google name, or any connection off
the machine, fails it. Measured on 2026-11-20 with nothing looked up, gcloud with the fixture as
its credential included. The test skipped two cases by name; both are fixed, and neither skips
now:

- **gcloud with the fixture as `auth/credential_file_override`** no longer looks anything up
  (#2040). With credentials on, gcloud 593.0.0's bundled google-auth starts the Regional Access
  Boundary lookup at `iamcredentials.googleapis.com` before each request, as Python's does
  (#1981). No property moves that host: `_regional_access_boundary_utils._get_domain` builds it
  from the constant `googleapis.com`, and `api_endpoint_overrides/iamcredentials`, which `env`
  already exports, reaches only `google.auth.iam`'s `generateAccessToken`, `signBlob` and
  `generateIdToken` URLs (`iam_endpoint.py`). So the fixture is never gcloud's credential: `env`
  exports `CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE` naming gcloud-setup's `authorized_user` credential
  (#3413; before it, `CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true`, and CloudBurrow served the
  unauthenticated request, which every API now refuses), for which no lookup starts (below).
  **A command that needs credentials on** (`gcloud compute start-iap-tunnel`, `gcloud compute ssh
  --tunnel-through-iap`, #2303) makes no lookup either: gcloud-setup's `auth/credential_file_override`
  is not the fixture but an `authorized_user` credential of its own (`gcloud-credentials.json` in
  the instance directory). gcloud 593.0.0's google-auth (2.62.0) reads no switch that turns the
  lookup off: it skips it only for a credential outside the `googleapis.com` universe, a request to
  a `*.rep.googleapis.com` host, or a boundary gcloud seeded from its token cache. A user
  credential (`google.oauth2.credentials.Credentials`) never looks up
  (`_is_regional_access_boundary_lookup_required` is `False`), as `gcloud auth login`'s does not.
  gcloud refreshes it at `auth/token_host`, the instance, whose token endpoint answers its refresh
  token, derived from the instance key, with a token for the instance's own account, the one the
  fixture names. So the tunnel's caller is still `serviceAccount:cloudburrow-local@PROJECT.iam.gserviceaccount.com`.
  A universe of its own would also skip the lookup, but would change gcloud's behaviour elsewhere
  (a self-signed JWT instead of a refresh, commands refused outside the default universe).
  `TestGcloudStartIAPTunnel` runs the tunnel and `compute ssh --tunnel-through-iap` in the compat
  tools container on its internal network and fails on any escape: none is logged. Turning
  credentials on with a `service_account` file of your own still starts the lookup.
- **Node's `getAccessToken()` for the fixture** (`google-auth-library` 11.3.4, a program's own
  call): gtoken posts the signed JWT to its hard-coded `https://oauth2.googleapis.com/token`
  (`build/src/gtoken/getToken.js`; the assertion's `aud` is the same constant in `jwsSign.js`).
  For a `service_account` file `JWT.fromJSON` reads no `token_uri`, `refreshTokenNoCache` always
  calls gtoken whatever the universe, and neither google-auth-library nor gaxios 8.3.3 reads a
  variable that moves it (gaxios reads only `NO_PROXY`). The only types whose token URL Node reads
  from the file are `external_account`, `external_account_authorized_user` and
  `gdch_service_account`, and each has no `client_email` with a private key, so
  `GoogleAuth.sign`, Storage signed URLs and Firebase custom tokens would go to IAM `signBlob` at
  `iamcredentials.${universe}` instead: a new Google call on a commoner path. The fixture stays a
  `service_account` file. Since #2040, **`cloudburrow node`** runs Node behind a per-process
  intercept (`HTTPS_PROXY` at a loopback proxy, `NODE_USE_ENV_PROXY=1`, and an ephemeral CA
  name-constrained to `oauth2.googleapis.com` in `NODE_EXTRA_CA_CERTS`, trusted by that process
  alone and removed when it exits) that answers the exchange from the instance's token endpoint and
  refuses and counts every other request off the machine (docs/credentials.md). The test runs the
  probe as `cloudburrow node` and passes with nothing looked up; its control, the same probe run as
  plain `node`, must still be seen looking up `oauth2.googleapis.com`. **A Node process started
  outside `cloudburrow node` still sends the request**: nothing system-wide changes (no hosts
  file, no resolver, no trust store), so there only an egress block stops it. Served clients are
  unaffected either way: google-gax sets `useJWTAccessWithScope`, a self-signed JWT with no
  exchange, which the test's Node probe uses.

The instance's metadata server now answers `instance/service-accounts/<account>/?recursive=true`
with the account's JSON, as GCE does: Python's `compute_engine.Credentials` reads it before every
refresh, and failed on the plain listing before.

### Outbound dispatchers (#2015)

Every request CloudBurrow itself sends to a URL a user stored goes through one guard,
`internal/egress`. A `*.googleapis.com` URL (`www.googleapis.com/storage/...` included, and a
regional host such as `us-central1-run.googleapis.com` when only `run` is served) is sent to this
instance's own endpoint of the API it names, the endpoints `gcloud-setup` writes, when the
instance serves it, and is refused locally when it does not. Every other Google host is refused:
`*.google.com`, `*.googleusercontent.com`, `*.run.app`, `*.cloudfunctions.net`, `*.appspot.com`,
`*.sourcemanager.dev`, `metadata.google.internal`, `*.gcr.io`, `*.pkg.dev` and the metadata
server's `169.254.169.254`. The decision is made on the URL in the client's `RoundTrip`, before
any DNS lookup, proxy or dial, and again on every redirect, so a local URL that redirects to
Google is refused too. A URL off the machine that is not Google's stays the user's choice, as on
GCP, unless the dispatcher is stricter. Until a cause showed up in code (Cloud Scheduler sent
`j.HTTP.URI` with an ordinary client from #302 until #2011) no request is known to have left;
none is proven not to have.

| Dispatcher | Before #2015, for a `*.googleapis.com` target | Now |
|---|---|---|
| Cloud Scheduler HTTP jobs | Sent to Google (until #2011's `localapis.go`) | Mapped or refused; redirects guarded |
| Cloud Tasks HTTP targets | **Sent to Google** | Mapped or refused (the attempt fails and is retried) |
| Pub/Sub push (the front's relay, in the pod) | **Sent to Google** | Refused: the pod serves no API |
| Eventarc trigger `http_endpoint`, pipeline HTTP destinations | **Sent to Google** | Mapped or refused |
| Workflows `http.*` steps and connectors | Mapped or refused; other hosts refused | The same, through the guard; redirects guarded |
| Secure Source Manager hooks | Refused by host; a redirect was followed | Refused, redirects included |
| Monitoring webhooks, uptime checks | Not sent (local hosts only), but the metadata server's link-local address passed | Not sent; `169.254.169.254` refused |
| Cloud Storage notification channels | Refused after DNS resolution (non-local address) | Refused on the name, before any lookup; `169.254.169.254` refused |

Fixed local targets need no guard: Eventarc to Cloud Run and functions (the ingress), Eventarc
GKE destinations (the local cluster's API server), BigQuery remote models (the local Vertex AI),
Cloud Build's Pub/Sub events and logging sinks (local services), and Storage Transfer's URL-list
source, refused outright. Code a user runs in a Cloud Run service, a function or a build is not a
dispatcher: only its client configuration or an egress block keeps it local.

Each dispatcher's test (`TestHTTPJobsSendNothingToGoogle`, `TestHTTPTargetsSendNothingToGoogle`,
`TestPushesSendNothingToGoogle`, `TestEventarcHTTPDestinationsSendNothingToGoogle`,
`TestSourceManagerHooksSendNothingToGoogle`, `TestWebhooksAndUptimeChecksSendNothingToGoogle`,
`TestChannelMessagesSendNothingToGoogle`, `TestHTTPStepsSendNothingToGoogle`) puts the
loopback-only sink of `internal/egress/egresstest` beneath the dispatcher's own client: it counts
and refuses every dial to an address that is not loopback, resolves no name, and must count a
control dial to `192.0.2.1` first. Each aims the dispatcher at a served API (delivered to a local
server standing in for it), an unserved API, another Google host and a local URL redirecting to
`storage.googleapis.com`, and requires zero attempts off the machine.

### `GOOGLE_CLOUD_UNIVERSE_DOMAIN` as a catch-all (measured, not adopted, #1977)

Every official library reads `GOOGLE_CLOUD_UNIVERSE_DOMAIN` and builds its default endpoint as
`<service>.<universe>`, so a universe that resolves to loopback (`unserved.localhost`) would send
every unconfigured client to `127.0.0.1:443`, which refuses the connection, instead of Google.
Measured on 2026-11-19 with KMS (gRPC and REST), Secret Manager (gRPC) and, in Go, Workflows
(`google.golang.org/api`): an unconfigured client, and a served one pointed at a local server with
the ADC fixture as its credential, behind a proxy that records and refuses every CONNECT. Java was
not measured: no Google Java client library is installed or pinned here.

| Library | Unset (today) | Variable set, fixture unchanged | Variable set, and `universe_domain` in the fixture |
|---|---|---|---|
| Go: `cloud.google.com/go/kms` 1.35.0, `secretmanager` 1.22.0, `google.golang.org/api` 0.314.0, `auth` 0.24.1 | Unconfigured: `cloudkms.`, `secretmanager.`, `workflows.googleapis.com`. Served: works. | Unconfigured: gRPC dials `<service>.<universe>`; REST fails locally, "the configured universe domain ... does not match the universe domain found in the credentials (googleapis.com)". **Served with the fixture: fails with the same mismatch** (only `option.WithoutAuthentication` clients work). | Unconfigured: `<service>.<universe>`, never Google. Served: works. |
| Python: `google-cloud-kms` 3.19.0, `google-cloud-secret-manager` 2.32.0, `google-auth` 2.62.2, `google-api-core` 2.44.0 | Unconfigured: `cloudkms.`, `secretmanager.googleapis.com`. Served: works, **and calls `iamcredentials.googleapis.com`** (2.62.2's lookup, [below](#the-auth-libraries-regional-access-boundary-lookup-1981); none with 2.63.0 or later under `env`). | Unconfigured: `<service>.<universe>`. Served: works, still calls `iamcredentials.googleapis.com` (2.62.2). | Unconfigured: `<service>.<universe>`. Served: works, and nothing at all leaves the machine. |
| Node: `@google-cloud/kms` 6.3.0, `@google-cloud/secret-manager` 8.0.0, `google-gax` 6.17.0, `google-auth-library` 11.3.4 | Unconfigured: `cloudkms.`, `secretmanager.googleapis.com`. Served: works. | Unconfigured: `<service>.<universe>`. Served: works. | **Every client fails**, served ones included: gax compares the credentials' universe with its own option, which ignores the variable, "The configured universe domain (googleapis.com) does not match the universe domain found in the credentials", thrown unhandled from `createStub`. |

So no setting keeps every served client working: the variable alone breaks Go clients that send
the fixture, and the variable with the fixture breaks every Node client. `env` exports neither.
Node's REST transport (gaxios on Node 26's `fetch`) also ignores `HTTPS_PROXY`, so an egress proxy
is no catch-all for it either; Go, Python and Node's gRPC transport honour it.

### The auth libraries' Regional Access Boundary lookup (#1981)

Google's auth libraries can look up a credential's Regional Access Boundary, the locations it may
be used from, at `https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/<email>/allowedLocations`,
and send it as `x-allowed-locations`. The URL is built from the constant `googleapis.com`
(`_regional_access_boundary_utils._get_domain` in Python; only `GOOGLE_API_USE_CLIENT_CERTIFICATE`
changes it, to `iamcredentials.mtls.googleapis.com`), so no endpoint setting, override or
`token_uri` moves it, and CloudBurrow cannot serve it without intercepting the name. Whether a
library looks up is a switch it reads from the environment, which `cloudburrow env` exports as off:

| Library | When it looks up | What `env` exports |
|---|---|---|
| Python `google-auth` 2.63.0 and later (2.63.1 measured) | Only when `GOOGLE_SDK_EXPERIMENTAL_PYTHON_REGIONAL_ACCESS_BOUNDARY_LOOKUP_ENABLED` is truthy (`y`, `yes`, `t`, `true`, `on`, `1`; `is_regional_access_boundary_lookup_enabled`) | `GOOGLE_SDK_EXPERIMENTAL_PYTHON_REGIONAL_ACCESS_BOUNDARY_LOOKUP_ENABLED=false` |
| Python `google-auth` 2.55.0 to 2.62.2 | **Always**, for a service account (and external accounts) in the default universe, in a background thread after each refresh; no variable is read | Nothing works: upgrade to 2.63.0 or later |
| Python `google-auth` up to 2.54.0 | Only when `GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED` is `true` or `1` | `GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED=false` |
| Go `cloud.google.com/go/auth` 0.24.1 | Only when `GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED` is `true` or `1` (`internal/regionalaccessboundary.IsEnabled`) | The same variable, `false` |
| Node `google-auth-library` 11.3.4, Java `google-auth-library-oauth2-http` 1.58.0 | Never: neither has the lookup | — |

Both variables are exported as `false`, not left unset, so a truthy value elsewhere in the
developer's environment cannot turn a lookup on; each is the libraries' default, so nothing else
changes. gcloud's bundled google-auth (2.62.0 in Cloud SDK 593.0.0, so in the "always" row) is not
a concern under `env`, which disables gcloud's credentials (below), nor under `gcloud-setup` with
credentials turned back on for a tunnel, whose credential is an `authorized_user` that never looks
up (#2303).

Measured at the network layer, not through a proxy: `TestServedClientsSendNothingOffTheMachine` runs
a served Cloud KMS client in Go, Node and Python, over gRPC and REST, pointed at the instance with
the fixture as `GOOGLE_APPLICATION_CREDENTIALS`, in a container on an internal Docker network (no
route out) whose nat table sends every TCP connection, UDP datagram and DNS query bound off the
machine to a sink that logs it and answers nothing real. It passes the two variables as
`cloudburrow env --format plain` prints them, and fails if either is not `false`. Each client must
make no attempt off the machine. Two controls run the same Python and Go clients with the one
switch set to `true`, and must each see lookups of `iamcredentials.googleapis.com`, stopped in the
container, and nothing else, so a zero is not the count missing the lookup and the exported value
is what keeps it local. Measured on 2026-11-28 with google-auth 2.63.1: Python, Go and Node made no
attempt; with the switch on, Python made 10 lookups from one gRPC and one REST call, and Go 2.

Before google-auth 2.63.0 nothing CloudBurrow could export stopped it (measured on 2026-11-20 with
2.62.2, the same way):

| Fixture | Go | Node | Python 2.62.2 |
|---|---|---|---|
| Today's `service_account` | Works, no attempt | Works, no attempt | Works, and 5 DNS queries and 5 connections to `iamcredentials.googleapis.com:443` from one gRPC and one REST call |
| `universe_domain` in the fixture (no variable) | **Fails**: "the configured universe domain (googleapis.com) does not match ... (cloudburrow.localhost)" | **Fails**: the same, thrown unhandled from `createStub` | Works, no attempt |
| `authorized_user`, `token_uri` at the instance | **Fails**, and refreshes at `oauth2.googleapis.com` | REST **refreshes at `oauth2.googleapis.com`** (google-auth-library reads no `token_uri` for this type) | **Refreshes at `oauth2.googleapis.com`** |

- 2.62.2 skips the lookup only for a credential whose universe is not `googleapis.com`, for a
  request to a `*.rep.googleapis.com` host, or for a boundary seeded in code
  (`_set_regional_access_boundary`, which gcloud uses).
- A universe in the fixture is read by every library alike: `""`, `null` or `0` mean the default
  to Python (`universe_domain or DEFAULT`) as they do to Node (`json.universe_domain || ...`), so
  there is no value only Python sees, and `GOOGLE_CLOUD_UNIVERSE_DOMAIN` with it fixes Go but not
  Node (the table above).
- Another credential type loses the private key, so signing (signed URLs, ID tokens, custom
  tokens) falls back to IAM `signBlob` at `iamcredentials.googleapis.com`, besides the refreshes
  above; `external_account` (a local `token_url`) has the same loss.

So the fixture stays a `service_account` file in the default universe. A program that must keep an
older google-auth can move the credential to another universe itself, as the second row does
(google-api-core's universe validation is off, so the client still works):
`google.auth.default()[0].with_universe_domain("cloudburrow.localhost")`, passed as
`credentials=`.

## Unconfined containers: opt-in (#2162)

The Dataproc DOCKER optional component gives each cluster node a Docker daemon. CloudBurrow runs
it rootless (the official `docker:*-dind-rootless` image, never `--privileged`), but rootless
Docker-in-Docker still needs `--security-opt seccomp=unconfined`, `apparmor=unconfined` and
`systempaths=unconfined` (the `/proc` and `/sys` masks lifted) and `/dev/net/tun`. Those options
take away layers that keep a container from the kernel of the machine it runs on, so a job that
escapes its nested container has fewer barriers left between it and this machine.

So it is off by default, as the user decided (2026-11-23):

- Only an instance started with `cloudburrow up --allow-unconfined-containers` (or
  `CLOUDBURROW_ALLOW_UNCONFINED_CONTAINERS=true`, or `"allowUnconfinedContainers": true` in a
  config file named with `--config`) runs such containers. A `./cloudburrow.json` discovered in the
  working directory cannot turn it on.
- The choice is recorded in the instance's runtime file and shown by `cloudburrow status`
  (`containers:` line; `allow_unconfined_containers` in `--format json`), and `up` prints a
  warning in its banner when it is on.
- Without it, `CreateCluster` (and a workflow template's managed cluster) with the DOCKER
  component, and `StartCluster` of a stopped DOCKER cluster, answer `FAILED_PRECONDITION` (HTTP 400,
  status `FAILED_PRECONDITION`), whose message says how to opt in. The CLI does not even give the
  Spark runner the dind image.

## What remains

- **Any page served from a loopback origin is trusted.** Another local dev server, or anything
  the developer serves on `localhost`, can call every service API and, where an emulator sends
  CORS headers, read the answers. That is the intended boundary: code the developer chose to run
  locally. The console API and the admin API are not open to it.
- **The upstream emulators' CORS headers are passed through for an allowed origin**, including
  the Pub/Sub and Firestore emulators' `Access-Control-Allow-Credentials: true`. CloudBurrow sets
  no cookies, so the header grants nothing, and the Firebase web SDK may depend on it.
- **Another local user** can reach the loopback ports as a browser page cannot: the service APIs
  need a credential the instance issued (#3413, ADR-0004 as amended), and that user cannot read one:
  the ADC key, gcloud's credential and the metadata key sit in the owner-only instance directory,
  and the metadata server mints no token to a program on the host (#3388). What Google serves
  anonymously (`allUsers` reads, signed URLs, unauthenticated invokes) is open to them too. The
  admin API's token and the owner-only instance directory keep that user from wiping, exporting or
  faulting the instance, and from reading its keys. The state root (`~/.cloudburrow`) may stay `0755`; it lists instance names only.
- **The gaps ADR-0004 records**: kubectl's own listener behind a guarded tunnel (where a front
  serves the port, BigQuery's, Bigtable's, Pub/Sub's, Spanner's, Firestore's and Datastore's, the
  front's own check now covers it, #1587), multicast DNS on
  the local network for an allowlisted `.local` name, and a pod that writes a loopback `Host` by
  hand to get past the Cloud Build host-steps check.
