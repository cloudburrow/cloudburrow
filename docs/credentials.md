# Credentials and the local metadata server

> **CloudBurrow authenticates nothing.** Every adapter serves every caller. What follows
> exists so that tools which *insist* on having credentials — `gcloud`, Terraform, the Google
> SDKs — can be run offline against a local instance. A token minted here is accepted because
> CloudBurrow accepts everything, not because it was verified.

## `cloudburrow env`

```sh
eval "$(cloudburrow env)"
```

prints, and exports, everything a Google client needs to reach a **running** instance. It takes
the flags `up` was started with, so it names the same instance, and it prints the ports that
instance bound. For the default instance and services, with each line's comment cut:

```
export CLOUDBURROW_DOMAIN="cloudburrow.localhost"
export CLOUDBURROW_INGRESS="http://127.0.0.1:9080"
export CLOUDBURROW_RESOURCEMANAGER_ENDPOINT="127.0.0.1:9007"
export CLOUDBURROW_RUN_ENDPOINT="127.0.0.1:9004"
export CLOUDBURROW_SECRETMANAGER_ENDPOINT="127.0.0.1:9006"
export CLOUDBURROW_SERVICEUSAGE_ENDPOINT="127.0.0.1:9023"
export CLOUDBURROW_TASKS_ENDPOINT="127.0.0.1:9003"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDRESOURCEMANAGER="http://127.0.0.1:9007/"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDTASKS="http://127.0.0.1:9003/"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_IAMCREDENTIALS="http://127.0.0.1:9005/"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_PUBSUB="http://127.0.0.1:9002/"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_SECRETMANAGER="http://127.0.0.1:9006/"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_SERVICEUSAGE="http://127.0.0.1:9023/"
export CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE="http://127.0.0.1:9001/storage/v1/"
export CLOUDSDK_AUTH_DISABLE_CREDENTIALS="true"
export CLOUDSDK_AUTH_MTLS_TOKEN_HOST="http://127.0.0.1:9005/token"
export CLOUDSDK_AUTH_TOKEN_HOST="http://127.0.0.1:9005/token"
export CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK="true"
export CLOUDSDK_CORE_CHECK_GCE_METADATA="false"
export CLOUDSDK_CORE_DISABLE_USAGE_REPORTING="true"
export CLOUDSDK_CORE_PROJECT="cloudburrow"
export CLOUDSDK_METRICS_ENVIRONMENT="cloudburrow"
export GCE_METADATA_HOST="127.0.0.1:9005"
export GCE_METADATA_IP="127.0.0.1:9005"
export GCE_METADATA_ROOT="127.0.0.1:9005"
export GOOGLE_APPLICATION_CREDENTIALS="/Users/you/.cloudburrow/cloudburrow/credentials.json"
export GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED="false"
export GOOGLE_CLOUD_PROJECT="cloudburrow"
export GOOGLE_SDK_EXPERIMENTAL_PYTHON_REGIONAL_ACCESS_BOUNDARY_LOOKUP_ENABLED="false"
export PUBSUB_EMULATOR_HOST="127.0.0.1:9002"
export STORAGE_EMULATOR_HOST="http://127.0.0.1:9001"
export STORAGE_EMULATOR_HOST_GRPC="127.0.0.1:9001"
```

The credentials path is absolute, since a quoted `~` is not expanded. Each line ends with a
comment naming what reads it, and an opt-in service adds its own lines.

**An instance that is not running has no endpoints, so `env` fails.** It exits 1, prints nothing on
stdout, and creates no state for that name, so `eval "$(cloudburrow env --name typo)"` exports
nothing. Before #630 it printed the configured ports, which are the defaults unless something
moved them, so a mistyped or stopped name pointed clients at whichever instance held 9000-9090.
To generate files before `up`, pass `--offline`: it prints the ports the configuration names and
writes the credentials fixture `up` will reuse.

**It exports the services the running instance serves**, whatever `--services` you pass to `env`
itself: `up` records its services in the instance's runtime file. A service the instance does not
serve gets no variable, Storage and Pub/Sub included, so its client fails against Google with the
fixture credentials instead of reaching another instance's default ports (#652).

`--format json` and `--format plain` are available for scripting. It takes the same
configuration flags as `up`, so it reports the endpoints of the instance you actually
started.

### Why this matters more than convenience

Google's libraries find credentials automatically. **If you do not export the fixture, they
find your real ones.** Measured, on a machine with an ordinary `gcloud auth login`:

```
$ go run ./adcprobe                    # no GOOGLE_APPLICATION_CREDENTIALS
project from ADC:
token type=Bearer value=ya29.a0AdMD6... valid=true      # ← a real Google token

$ GOOGLE_APPLICATION_CREDENTIALS=<fixture> go run ./adcprobe
project from ADC: p86
token type=Bearer value=cbl_e7fcxxEo... valid=true      # ← local, no egress
```

The first run **reached Google over the network** to refresh a real token. Running
`cloudburrow env` is what keeps a local development loop local.

## The credentials fixture

`credentials.json` is written into the instance state directory on first `up`, beside the
kubeconfig. It is an ordinary `service_account` ADC file, with one difference: **every URL in
it points at CloudBurrow.**

```json
{
  "type": "service_account",
  "project_id": "cloudburrow",
  "client_email": "cloudburrow-local@cloudburrow.iam.gserviceaccount.com",
  "token_uri": "http://127.0.0.1:9005/token",
  "auth_provider_x509_cert_url": "http://127.0.0.1:9005/certs",
  "private_key": "-----BEGIN PRIVATE KEY-----...",
  "_cloudburrow": "Generated by CloudBurrow for local development. This key authorises
     nothing: it is accepted only by a local CloudBurrow instance, which performs no
     authentication at all."
}
```

A Google client reads it, signs a JWT assertion with the key, and POSTs that assertion to
`token_uri` — which is CloudBurrow. It gets a `cbl_…` token back. Nothing leaves the machine.

The RSA key is **generated once and persisted** (`credentials-key.pem`, mode `0600`). A key
that changed on every `up` would invalidate any client that had already read the file, and
the resulting "invalid signature" points nowhere useful.

The `_cloudburrow` field is not part of the format. It is there so that anyone who opens the
file — or finds it in a repository by accident — sees immediately that it grants nothing.

## The metadata server

A GCE metadata server on `127.0.0.1:9005` (`--port-metadata`), for clients that look for one
rather than for an ADC file.

| Path | Answer |
|---|---|
| `/` | `computeMetadata/` — the probe a client uses to decide it is "on GCE" |
| `/computeMetadata/v1/project/project-id` | the instance's project |
| `/computeMetadata/v1/instance/zone` | `projects/<n>/zones/us-central1-a`, fully qualified |
| `.../service-accounts/` | `default/` and the account's email |
| `.../service-accounts/default/token` | to a pod or a workload (below): `{"access_token":"cbl_…","expires_in":3600,"token_type":"Bearer"}`; to a program on this machine, `403` (#3388) |
| `.../service-accounts/default/identity?audience=…` | to a pod or a workload: an RS256 JWT; to a program on this machine, `403` |
| `.../service-accounts/default/email`, `/aliases`, `/scopes` | as Google returns them |
| `/certs` | the JWKS for the instance's signing key |

Point clients at it with `GCE_METADATA_HOST`.

**It mints no token to a program on this machine (#3388).** On Google the metadata server answers
only on its VM, or to the pods of its node. Here its port is reachable by every local process, by
every other user of the Mac, and by every pod and container through Docker, so a token or identity
token request from any of them is `403` ("…use application default credentials…"); the other
values (project, email, zone, scopes, `/certs`) are still served. A program on your machine
authenticates as Google's guidance for a development machine says, with application default
credentials: after `eval "$(cloudburrow env)"`, `GOOGLE_APPLICATION_CREDENTIALS` names the fixture,
whose signed assertion the instance's token endpoint exchanges for a token. gcloud through
`gcloud-setup`, `cloudburrow terraform` and the console never used the metadata server.

**A pod is told its own account**, through its node. `up` runs a small relay on every node of the
instance's clusters (a Perl program under systemd, `cloudburrow-metadata-relay`), listening at
`169.254.169.254:80`, which `metadata.google.internal` resolves to, so a client library finds it
with no setting, as on GKE. The relay begins each connection with a PROXY protocol v2 header
carrying the pod's address and the node's token, an HMAC of the cluster's name under the
instance's metadata key; the token sits in a root-only file on the node (`/etc/cloudburrow/
metadata-relay.token`), never in a pod. A header that does not verify has its connection closed.
The server answers the pod as a Cloud Run revision's service account when the pod is one (found by
its address in the instance's cluster), and otherwise as the project's Compute Engine default
service account `{number}-compute@developer.gserviceaccount.com`, as a GKE node's pods without
Workload Identity are. **Never as the instance's account.** `cloudburrow env --format kubernetes`
now sets `GCE_METADATA_HOST=metadata.google.internal`.

**A Vertex AI Workbench instance's notebook is told its instance's account** (#3398), as on a
Workbench VM: the account in `gce_setup.service_accounts`, or the project's Compute Engine default
service account when none is set. Each running instance has a metadata server of its own (on the
host's loopback, an OS-assigned port), which its notebook reaches at `GCE_METADATA_HOST`
(`host.docker.internal:8082`) through the instance's relay container, the notebook's one peer on
its `--internal` Docker network. As the node relays above do, the relay begins each connection with
a PROXY protocol v2 header carrying the notebook's address on that network and a token made at the
instance's start and given to the relay container alone (by name, never on a command line, never
to the notebook's container). The server closes every other connection unanswered: a program on
this machine, a pod, or another container that reached the relay over Docker's default bridge gets
nothing from it, not even the project. It never mints the CloudBurrow instance's own account's
token, even for an instance whose service account has that email (`403`). A Colab Enterprise
runtime has no metadata server; an execution's runtime is given its run identity's token alone
(`CB_ACCESS_TOKEN`, #2173).

**The metadata key.** `metadata-key` in the state directory (32 random bytes, hex, `0600`, made at
the first `up`) keys the node tokens and the account host labels below. It sits beside the ADC
fixture's private key, which already lets its reader act as the instance's account, so the boundary
is the macOS user, as for `~/.config/gcloud`: **a process running as you can read both**, and with
them sign in as the instance's account. A pod given its node's network or privileges
(`hostNetwork`, `privileged`) can read its node's token.

**A Cloud Run workload is told its own account** (#1388), as on Cloud Run: its template's
`serviceAccount`, or the project's Compute Engine default account
`{number}-compute@developer.gserviceaccount.com` when none is set. Its injected
`GCE_METADATA_HOST` names `cloudburrow-sa-<label>.<namespace>.svc.cluster.local`, an
ExternalName alias of `cloudburrow-host` that the Cloud Run adapter creates per account, and the
server answers `email`, the token, the listing and the identity token's `email` claim as the
account that name stands for. The label is an HMAC of the email under the metadata key (#3388), so
only a workload the instance gave it to holds it; a Cloud Build step, a Managed Kafka Connect worker
and a Dataflow job get one the same way. A caller under any other name, including the host and
`cloudburrow-host` itself, is told the instance's `cloudburrow-local@…` email and is minted nothing.

**Workloads deployed by an earlier release keep working, with nothing to do.** A revision deployed
before #3388 carries the old label, an unkeyed hash of the email that anyone could compute, which is
no longer answered as a host. The revision is not changed: on every `up`, its alias Service is
pointed at `metadata.google.internal` instead of `cloudburrow-host`, and the node relay also listens
on the metadata port, so the revision's pods reach the server through their node's relay, which
names the pod. The server answers the old label only on that path, for a pod whose spec carries it,
never as a request's host. The revision keeps its name and its traffic, and is told its account and
minted its token as before.

**`Metadata-Flavor: Google` is required**, and set on every response including refusals.
Google's server requires it so that a web page cannot read tokens from `169.254.169.254` with
a plain cross-origin request. CloudBurrow enforces it too: a local server that accepted what a
real one rejects would teach code to work here and fail in production.

**The owner's account ID is kept (#3402).** The instance's own account is
`cloudburrow-local@PROJECT.iam.gserviceaccount.com`, so the IAM API keeps the ID `cloudburrow-local`
in every project: `gcloud iam service-accounts create cloudburrow-local` (or the API, Terraform, the
console) is answered `ALREADY_EXISTS`, as Google answers a taken ID. Owner rights belong to how a
token was minted, never to the email it names: the ADC fixture's assertion (signed with the
instance's key), gcloud-setup's refresh token, IAM Credentials called by the owner, and the
instance's own services mint owner tokens; any other token for an email with that ID names nobody.
The metadata server, a Workbench instance's metadata server and IAM Credentials mint nothing for an
account with that ID, and its keys are refused at the token endpoint and as self-signed JWTs. State
from a release before #3402 may hold such an account: it stays listed, readable and deletable, gets
no credentials, and `up` names it in a warning (`cloudburrow up: warning: the service account(s) …`)
and revokes the access tokens the earlier release minted for its email. Delete it and give its
workloads an account of their own.

## Service-account impersonation (IAM Credentials)

The metadata server also serves the IAM Credentials methods that impersonation calls (#303):
`generateAccessToken`, `generateIdToken`, `signBlob` and `signJwt` under
`/v1/projects/-/serviceAccounts/{account}:{method}`.

**On a service account of the IAM API, the call is checked as Google checks it (#1747).** Create
the account first (`gcloud iam service-accounts create`, Terraform's `google_service_account`, or
the IAM client at the Resource Manager endpoint), and grant the caller
`roles/iam.serviceAccountTokenCreator` on it or on its project. The caller is the account the
request's bearer token was minted for: the ADC fixture's account
(`cloudburrow-local@PROJECT.iam.gserviceaccount.com`) when the source credential is the fixture.
Without the grant, or for an account that does not exist, the answer is Google's 403; an account
may not mint a token for itself; a disabled account is refused. The token is minted for the target
account, so the services that check roles (Memorystore's IAM auth, Firestore with MongoDB
compatibility) check the target's. `signBlob` and `signJwt` sign with the account's
system-managed key, whose certificate `gcloud iam service-accounts keys get-public-key` (or
`GetServiceAccountKey`) returns; a signed URL made with it is accepted by no Google service.

A key file from `keys create` names this instance's token endpoint, so a client that loads it
signs in locally, as that account; a disabled or deleted key is refused (`invalid_grant`).

The instance's own account (`-`, or the fixture's email) is not an IAM service account: **no
role is checked** for it, and `signBlob` as it is UNIMPLEMENTED, but the call must carry the
account's own credential as its bearer (#3388), a token minted for it or the fixture's self-signed
JWT, as the official clients send from the fixture: without one it is 401, with another account's
403. Otherwise it would mint the instance's token to anyone who asked.

Everything here is local. The access tokens are opaque local tokens. The ID tokens carry the
requested audience and the account's email, are signed with this instance's key, and verify against
this instance's `/certs` and never against Google's.

- **gcloud** reads `CLOUDSDK_API_ENDPOINT_OVERRIDES_IAMCREDENTIALS`, which `cloudburrow env`
  exports, but `--impersonate-service-account` also needs a source credential, and neither
  configuration gives gcloud one that works out of the box (see below).
- **Python's `google-auth`** takes `iam_endpoint_override` on `impersonated_credentials.Credentials`.
- **Go's `google.golang.org/api/impersonate`** has the endpoint compiled in and takes no
  override. Give it an HTTP client whose transport sends `iamcredentials.googleapis.com` to the
  metadata address:

```go
type toLocal struct{ host string }

func (t toLocal) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "iamcredentials.googleapis.com" {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = "http", t.host, t.host
	}
	return http.DefaultTransport.RoundTrip(r)
}

// The source credential: the ADC fixture, whose account is granted
// roles/iam.serviceAccountTokenCreator on worker@.
src, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
// ...
ts, err := impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
	TargetPrincipal: "worker@my-project.iam.gserviceaccount.com",
	Scopes:          []string{"https://www.googleapis.com/auth/cloud-platform"},
}, option.WithHTTPClient(&http.Client{Transport: &oauth2.Transport{Source: src.TokenSource,
	Base: toLocal{os.Getenv("GCE_METADATA_HOST")}}}))
```

`TestImpersonatedTokenUsedWithACloudBurrowClient` does exactly this. It uses the token on an
official Storage client against CloudBurrow, through a transport that fails any request not
bound for loopback.

### gcloud `--impersonate-service-account`

gcloud impersonates by loading its own credential, the source, and trading it at the IAM
Credentials endpoint for the impersonated account's token. gcloud does **not** read
`GOOGLE_APPLICATION_CREDENTIALS` for its own calls.

**gcloud impersonation does not work locally in any configuration.** Measured in CI with Cloud
SDK 586.0.0 (#697) and 593.0.0 (#2034), in the compat tools container, whose internal Docker
network blocks and counts every request bound off the machine (#2174; behind a refusing proxy
before it):

| Configuration | Measured outcome |
|---|---|
| `cloudburrow env` as exported, with or without the fixture as `auth/credential_file_override` | **Ignored.** `env` exports `CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true` (#2040), as `gcloud-setup` writes `auth/disable_credentials`, so gcloud loads no credential and lists the buckets unauthenticated, locally. With a service account loaded, gcloud's bundled google-auth would look up its Regional Access Boundary at `iamcredentials.googleapis.com`, a host no property moves (docs/security.md). `TestGcloudImpersonationThroughEnv` ("as exported, fixture as credential_file_override"). |
| `cloudburrow env` with credentials turned back on (`CLOUDSDK_AUTH_DISABLE_CREDENTIALS=false`), in a gcloud configuration with no account | **Fails, locally.** There is no source credential: `You do not currently have an active account selected.` Nothing is sent. `TestGcloudImpersonationThroughEnv` ("credentials enabled, exported variables alone"). |
| `cloudburrow env` with credentials turned back on, plus the exported fixture as `auth/credential_file_override` | **Refused locally.** gcloud refreshes a `credential_file_override` at `auth/token_host`, never at the file's `token_uri`, and that property defaults to `oauth2.googleapis.com`. `cloudburrow env` exports `CLOUDSDK_AUTH_TOKEN_HOST` and `CLOUDSDK_AUTH_MTLS_TOKEN_HOST` at the instance's token endpoint (#2034), so gcloud refreshes the fixture there, then calls the exported IAM Credentials override, which refuses `generateAccessToken` with `PERMISSION_DENIED`, as under `gcloud-setup` below. Before #2034 the refresh went to `oauth2.googleapis.com`, and only a proxy or a network block kept it from Google. `TestGcloudImpersonationThroughEnv` ("credentials enabled, fixture as credential_file_override"). |
| `gcloud-setup` | **Ignored.** The configuration sets `auth/disable_credentials`, so gcloud loads no credential, prints no impersonation warning, and sends the request unauthenticated, which CloudBurrow serves. `TestGcloudImpersonationUnderGcloudSetup` ("as written"). Turning credentials back on with the exported override does not leave the machine: the configuration's `auth/token_host` is the instance's token endpoint (#1975), so gcloud refreshes its credential there (an `authorized_user` since #2303, answered for the fixture's account), then calls the exported IAM Credentials override, which refuses `generateAccessToken` with `PERMISSION_DENIED` because the fixture's account holds no `roles/iam.serviceAccountTokenCreator` on the impersonated one, as Google would. Measured with Cloud SDK 593.0.0 ("credentials enabled with the exported override"). |

So `CLOUDSDK_API_ENDPOINT_OVERRIDES_IAMCREDENTIALS`, which `cloudburrow env` exports and only gcloud
reads, does not make gcloud impersonation work locally: as exported gcloud loads no credential, with no source credential gcloud never gets that far, and with the fixture as one the override refuses the fixture's account. Use impersonation from code (above),
where the source credential is the fixture and every call stays on loopback.

## What these tokens are not

| | |
|---|---|
| **Access tokens** | Opaque `cbl_…` strings, as they are opaque on Google. Deliberately **not** JWTs: making one look verifiable invites someone to try to verify it. The instance keeps each one's SHA-256, with the account it was minted for and its expiry, in `issued-tokens.json` beside the key, so Memorystore's IAM auth can check a client's token (#1614), and Secret Manager can check the caller of a payload read (#3385, below). |
| **ID tokens** | Real RS256 JWTs, signed with the instance's own key and verifiable against `/certs`. They will **not** verify against Google's public certificates, because Google did not issue them. |
| **Validation** | None, except a secret's payload (#3385, below), the credential material listed below (#3386), a call that has the instance read a secret (#3393), IAM enforcement when it is on, and the IAM sign-in paths of Cloud SQL and Memorystore. Elsewhere CloudBurrow never checks a token, an assertion, a signature or an expiry. The token endpoint checks only that an assertion was *sent*, so a client silently sending none finds out. |
| **Authorization** | None by default: no scopes enforcement, and every caller can do everything. With `up --iam-enforcement=on` (#1879) the mapped methods check the account a minted token names against the stored allow policies ([compatibility.md](compatibility.md#iam-enforcement)); the ADC fixture's account and a request with no token are the project owner. |

## A secret's payload needs a credential (#3385)

Secret Manager's `AccessSecretVersion` (gRPC, and `GET …/versions/{v}:access` over JSON, global
and regional) and Parameter Manager's `RenderParameterVersion`, which renders secret payloads into a
parameter, are served only to a caller presenting a bearer credential this instance issued (in
`Authorization: Bearer`, or over JSON the `access_token` system parameter, as Google takes them): an
access token it minted that is still live (its token endpoint's, its metadata server's, IAM
Credentials'), or a self-signed JWT signed by a key it holds (the ADC fixture's, or a key its IAM
API created) for that key's own account. Every other method still serves any caller. There is no
setting that turns this off. Without a credential the answer is Google's 401:

```
$ curl -s http://127.0.0.1:9006/v1/projects/demo-local/secrets/db/versions/latest:access
{"error": {"code": 401, "message": "Request is missing required authentication credential. …",
 "status": "UNAUTHENTICATED", "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo",
 "reason": "CREDENTIALS_MISSING", "domain": "googleapis.com", …}]}}
```

and a token the instance did not mint, an expired one, an identity token or `owner` is 401
"Request had invalid authentication credentials." (Google's texts; not in its reference documents,
so UNVERIFIED, docs re-read 2026-12-23: <https://docs.cloud.google.com/docs/authentication/troubleshoot-adc>.) What keeps working, unchanged for you:

- the official clients after `eval "$(cloudburrow env)"`: they send the ADC fixture's self-signed
  JWT or a token from the token endpoint;
- a Cloud Run service or job's `secretKeyRef` and secret volumes, which the instance resolves
  itself, and a pod calling the API, which sends the token its metadata server gives it, its own
  account's (#3388), as on Google (a pod that sends none is refused);
- the console, which reads payloads in process;
- `cloudburrow terraform`, which signs in with the fixture when a module reads a payload
  (`google_secret_manager_secret_version`, its `data` sources, a rendered parameter version);
- gcloud through `gcloud-setup`'s configuration, which now sends gcloud's own credential (below).
  `cloudburrow env` still exports `CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true`, so a gcloud that uses
  only `env`'s variables is refused `gcloud secrets versions access`; use `gcloud-setup`.

**What this does not protect against.** The metadata server no longer mints a token to a program on
this machine, and a pod gets only its own account's (#3388, above). The ADC key file, the metadata
key, the instance's signing key and gcloud's credential sit in the state directory and gcloud's configuration directory: **a process running as the same macOS user
can read them, and so the payloads**, exactly as it can read `~/.config/gcloud` and act as you on
Google. The guard stops a caller that holds nothing: a web page's `fetch`, a stray `curl`, a client
that was never given credentials.

**At rest.** A secret's versions are kept as Kubernetes Secrets in the cluster's etcd, which every
`up` now encrypts with `secretbox` under `etcd-encryption-key` in the state directory (32 random
bytes, `0600`). An instance from an earlier release has its Secrets rewritten encrypted on its next
`up`. Anyone who can use the cluster's API still reads them decrypted, as on any Kubernetes.

## Credential material needs a credential (#3386)

The same rule, the same check and the same 401 apply to every other method whose answer is itself a
credential. Each is served only to a caller presenting a bearer credential this instance issued, over
gRPC and JSON alike; there is no setting that turns it off, and the service's other methods still
serve any caller:

| API | Method | What it answers |
|---|---|---|
| IAM | `projects.serviceAccounts.keys.create` (`CreateServiceAccountKey`) | the key's `privateKeyData` |
| IAM | a workforce pool SCIM tenant's `tokens.create` | the token's `securityToken` |
| API Keys | `keys.create`, `operations.get` of a create, `keys.getKeyString` | the key string |
| Cloud Storage | `projects.hmacKeys.create` | the HMAC key's `secret` |
| Cloud SQL Admin | `sslCerts.insert` (v1 and v1beta4) | the client certificate's `certPrivateKey` |
| Memorystore for Redis | `instances.getAuthString` (v1 and v1beta1) | the AUTH string |
| Cloud Workstations | `workstations.generateAccessToken` | an access token to the workstation |
| Firestore | `userCreds.create`, `userCreds.resetPassword` | the user's `securePassword` |
| GKE | `clusters.get`, `clusters.list`, **only** when an answer carries a client key or password (a cluster made with `issueClientCertificate`) | the cluster's admin client key |

Cloud Storage and Firestore are served in the cluster; they ask the host whether it issued the
caller's credential (`/cloudburrow/v1/credentials:check` on the Resource Manager port), and refuse
when they cannot ask. The check runs ahead of IAM enforcement, so with `--iam-enforcement=on` a
tokenless caller is 401 here, not the owner.

What keeps working: the official clients after `eval "$(cloudburrow env)"`, gcloud through
`gcloud-setup`, `cloudburrow terraform` (which signs in when a module declares
`google_service_account_key`, `google_apikeys_key`, `google_storage_hmac_key`, `google_sql_ssl_cert`,
`google_redis_instance`, `google_container_cluster` or `google_firestore_user_creds`), and the
console. A client built with no credentials must send the metadata server's token for these calls.

Not changed, because nothing they answer is a secret: `keys.get` and `keys.list` (no private key),
Cloud SQL and AlloyDB users (passwords are input only and never answered), AlloyDB's
`generateClientCertificate` and Cloud SQL's `generateEphemeralCert` (the caller sends its public key),
and Cloud KMS, which never answers key material (`Decrypt`, `AsymmetricSign` and the others are
operations with the key, not the key).

**At rest.** A service account's private keys, API key strings and a Redis instance's AUTH string are
kept as JSON files of mode `0600` inside the instance's state directory (itself `0700`), not
encrypted; an HMAC key's secret is kept by the Storage server in the cluster; a Firestore user's
password is kept only as its SCRAM verifier; a workstation's tokens are kept in memory only. As with
the ADC key, **a process running as the same macOS user can read them**.

**The standalone Storage server.** `cloudburrow storage-server` run alone has no host to ask, so
`hmacKeys.create` refuses every caller unless it is started with `--credentials DIR`: it then keeps
its own key in DIR, writes the ADC fixture `DIR/credentials.json` whose `token_uri` is its own
`/_cloudburrow/token`, and accepts the tokens it issues for that fixture (and self-signed JWTs of its
key), checked in process. CI's builtin Cloud Storage job runs it that way
(`TestStandaloneServerIssuesItsOwnCredentials`, `TestStandaloneServerWithoutCredentialsRefusesEveryone`).

### Naming the instance's own account needs its credential

Cloud Tasks (`oidcToken`/`oauthToken`), Cloud Scheduler (the same), Workflows (`serviceAccount`),
Eventarc triggers, Cloud Functions (`serviceAccountEmail`), Cloud Run (`serviceAccount`) and Pub/Sub
push subscriptions (`pushConfig.oidcToken.serviceAccountEmail`) mint a token for the account a
configuration names and send it to the target it names. The instance's own account
(`cloudburrow-local@…`) is the owner: its ID token is the owner at Cloud Run's invoke check. On
Google, naming an account there needs `iam.serviceAccounts.actAs` on it, which a caller without
credentials never holds. So, **whatever `--iam-enforcement`**, a create or update that names the
instance's own account (its email, `projects/-/serviceAccounts/EMAIL`, or `-`) in any service
account field is refused `PERMISSION_DENIED` (`Permission 'iam.serviceAccounts.actAs' denied on
service account …`) unless the caller presents the instance's own token; a token minted for another
account does not count. An owner-named token is then only ever minted for a configuration the owner
made. Other accounts are unchanged (IAM enforcement checks `actAs` on them as before). The in-cluster
Pub/Sub front asks the host (`/cloudburrow/v1/credentials:actAs` on Resource Manager) about every
push account it attaches and attaches none when it cannot ask. The console sends the instance's
token, so it can still pick the instance's account.

Configurations made before this change, in kept state, are not rechecked: a task, job or subscription
that already names the owner keeps minting its tokens. #3402 additionally decides "owner" at the
invoke check by how a token was minted rather than by its email.

## Having the instance read a secret needs a credential (#3393)

#3385 stops a tokenless caller reading a payload itself. Several services read one for the caller:
a configuration names a secret, and the instance resolves it and puts the value into a container's
environment, a build step, a git remote or a database connection. On Google every one of those calls
is authenticated, and the service agent or the resource's service account reads the secret. So a
create, update or run whose request, or whose stored configuration, references a Secret Manager
secret is served only to a caller presenting a bearer credential this instance issued, with the same
check and the same 401 (`UNAUTHENTICATED`, `CREDENTIALS_MISSING` naming the service and method),
over gRPC and JSON alike. The same calls naming no secret still serve any caller.

| API | Methods | Secret reference |
|---|---|---|
| Cloud Run v2 | `services.create`/`patch`, `jobs.create`/`patch`/`run`, `workerPools.create`/`patch` | `secretKeyRef` env, `secret` volumes |
| Cloud Run v1 (Knative) | `services.create`/`replaceService`, `jobs.create`/`replaceJob`/`run` | `valueFrom.secretKeyRef`, `secret` volumes |
| Cloud Functions v2 and v1 | `functions.create`/`patch` | `secretEnvironmentVariables`, `secretVolumes` |
| Cloud Build | `builds.create`, `triggers.create`/`patch`/`run`, `builds.retry`/`approve` | `availableSecrets`, a step's `secretEnv` |
| Cloud Build (2nd gen) | `connections.create`/`patch` | token and webhook secret versions |
| Dataform v1 and v1beta1 | `repositories.create`/`patch`, and every method that reaches a repository's git remote or runs its compilation (fetch, pull, push, commit, compile, invoke) | `authenticationTokenSecretVersion`, `sshAuthenticationConfig`, `npmrcEnvironmentVariablesSecretVersion` |
| Datastream | `connectionProfiles.create`/`patch`/`discover`, `streams.create`/`patch`/`run`, `objects.startBackfillJob` | `secretManagerStoredPassword`, directly or through a stream's profiles |
| Managed Kafka Connect | `connectClusters.create`/`patch`, `connectors.create`/`patch` | `secretPaths` |
| Workflows | `workflows.create`/`patch`, `executions.create`, `triggerPubsubExecution` | source calling `googleapis.secretmanager.*` |
| Cloud SQL Admin | `instances.executeSql` (v1, v1beta4) | `passwordSecretVersion` |

An update, run or child call is checked against the stored resource as well as the request: running
a job, or patching a trigger to drop its secrets, needs the credential while the stored resource has
them. Behind the request check, the in-process readers those services share (Cloud Build's, Cloud
Build connections', Managed Kafka Connect's, executeSql's, Dataform's and Datastream's) refuse a read
made on behalf of an uncredentialed request.

What keeps working: the official clients after `eval "$(cloudburrow env)"`, gcloud through
`gcloud-setup`, `cloudburrow terraform` (which signs in when a module references a secret this way)
and the console, which sends the instance's token. A client built with no credentials must send the
metadata server's token for these calls. Resources created before this change, in kept state, are
not rechecked: a service, job or trigger that already names a secret keeps running, and so do the
reads the instance makes on its own (a revision's start, a scheduled backfill, a trigger from a
push).

Not covered yet: the Cloud SQL and AlloyDB model-endpoint integrations (`google_ml`), which read a
secret from SQL inside the database rather than through an API call (Google checks the service
agent's `secretmanager.secretAccessor` grant); a workload's own calls (a build step, a Run container
or a workflow step calling with a token the instance minted for its service account); and a
workflow source that builds Secret Manager's URL at run time. These are tracked as follow-up issues.

## OAuth consent needs a signed-in browser (#3399)

The metadata server serves Google Auth Platform's authorization endpoint
(`/o/oauth2/v2/auth` and `/o/oauth2/auth`) for the OAuth clients made on the
console's Google Auth Platform pages, and for IAP's and Developer Connect's
sign-ins. On Google, that endpoint shows its consent screen only to the user
signed in to `accounts.google.com` in their browser, and only that browser's
Allow issues an authorization code. Here it works the same way:

- A browser is signed in to the instance by a **one-time sign-in link**. Run
  `cloudburrow signin` (`--name` for another instance; `--no-browser` prints
  the link instead of opening it). The command mints the link through the
  admin API with the instance's admin token, which only you can read in the
  state directory. The link works once, within 5 minutes, and sets an
  HttpOnly session cookie (`CLOUDBURROW_SID_<instance>`, path `/o/oauth2/`,
  `SameSite=Lax`) that lasts 12 hours or until `up` ends.
- A browser that is not signed in gets a **Sign in** page with that command
  and nothing to submit. Once you run the command, the page continues to the
  consent screen by itself.
- The consent screen's **Allow** (and Cancel) is accepted only from the
  session that was shown the screen, as the page's own form submission:
  `Origin` must name the page, and `Sec-Fetch-Site`, `Sec-Fetch-Mode` and
  `Sec-Fetch-Dest`, when the browser sends them, must be `same-origin`,
  `navigate` and `document`. The per-request token on the form is bound to
  the session and used once. Anything else is refused with 403
  `access_denied` and issues no code.

So a process that only reaches the port (any local process, another account
on the machine, a pod through `cloudburrow-host`) or a web page gets the sign-in
page and no code. What this does not stop: a process running as you that reads
the admin token in the state directory can sign in, as it can already read the
ADC key file and `~/.config/gcloud`; that boundary is the same as for every
other credential in the state directory (ADR-0004).

The installed-app (loopback) flow of Google's auth libraries
(`google-auth-oauthlib`'s `InstalledAppFlow.run_local_server`,
`golang.org/x/oauth2` with a loopback redirect) works unchanged once your
browser is signed in: the library opens the authorization URL, you click
Allow, and the library receives the code on its loopback port. Automated
tests sign in through the admin API (`POST /admin/oauth/signin` with the
admin token answers `url`, `path` and `expiresIn`) and submit Allow as the
browser does; the browser tests click it.

## The console needs a signed-in browser (#3392)

Google's console is served only to a browser signed in to your Google account. The local console
is served only to a browser signed in to the instance, with the same browser session as the OAuth
consent screen above: a console sign-in also serves the consent screen when both are opened on the
same host name (`cloudburrow signin`'s cookie is scoped to the consent screen's paths alone):

- **Opening it.** `cloudburrow console` (`--name` for another instance; `--no-browser` prints the
  link instead of opening it) mints a one-time sign-in link through the admin API with the
  instance's admin token and opens it. `up` also prints one under the console's address. The link
  works once, within 5 minutes; it sets an HttpOnly cookie (`CLOUDBURROW_SID_<instance>`, path
  `/`, `SameSite=Lax`) that lasts 12 hours or until `up` ends, and the browser is sent on to the
  same page without the code in its address.
- **Without the session**, a page of the console is a **Sign in** page naming the command, with
  nothing to submit; it continues by itself once you run the command. Every `/api/` call is
  `401` with `X-CloudBurrow-Signin: required` (the page reloads onto the sign-in page when it gets
  one, for example after `up` restarted). Only the page's static scripts, styles and icons are
  served without it. The admin route `POST /admin/console/signin` (admin token required) mints
  the link for test harnesses.

So a local process that only reaches the console's port (`curl`, a script, another account on the
machine, a pod through `cloudburrow-host`) no longer gets credential material from it: the reveal
of a secret's payload (`POST /api/reveal/{service}`), a service account key's create, an API key's
string, the Memorystore page's Redis AUTH string, an HMAC key's create (its secret), a Firestore
user's password (create and reset), the Connect page, the terminal, or any other page's data. The
cross-site checks are unchanged and still apply to a signed-in browser.

**What this does not stop.** As with every other credential in the state directory (ADR-0004), a
process running as you that reads the admin token can mint a link, and one that reads `up`'s
output (a terminal, the `--detach` log) within 5 minutes can use the link printed there. Browsers
scope cookies by host name, not port: another web server on `127.0.0.1` that this browser visits
receives the cookie, as it would any other cookie for that host. Cloud Run services and
JupyterLab are served on host names of their own (`*.run.localhost`, `*.notebooks.localhost`) and
do not receive it.

## Host Docker credentials are never used

CloudBurrow never uses your Docker registry credentials (#3377). Every
`docker` and `kind` command it runs on your machine (pulls, saves, loads,
builds, pushes to the instance's own Artifact Registry, and kind's node-image
pull) goes through `internal/hostdocker`, which sets `DOCKER_CONFIG` to a
directory the instance owns, `<state-dir>/<instance>/docker-config`. Its
`config.json` has no credentials, no `credsStore` and no `credHelpers`: only
an empty placeholder `auths` entry (so the Docker CLI does not fall back to
the platform's default store, such as `docker-credential-osxkeychain` or
`docker-credential-desktop`), your `currentContext`, and your
`cliPluginsExtraDirs`. Its `contexts/` and `cli-plugins/` link to yours, so
Docker Desktop, colima and remote contexts, and buildx, work as before.
`DOCKER_AUTH_CONFIG` is removed from those commands' environment.

So entries that `gcloud auth configure-docker` (for `*-docker.pkg.dev` and
`gcr.io`), `docker-credential-ecr-login` or `docker-credential-acr` added to
your `~/.docker/config.json` are never executed, and nothing CloudBurrow
pulls is authenticated: every registry pull is anonymous. CloudBurrow does
not use the Docker Engine API directly, and its in-process image reads (from
the instance's own Artifact Registry) send no host credentials. A
test/repo test fails on any new direct `exec.Command("docker", ...)` or
`exec.Command("kind", ...)`.

## Verified with real tooling

**`gcloud storage`** — the bucket list came from CloudBurrow:

```
$ eval "$(cloudburrow env)"   # exports CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE and GCE_METADATA_HOST
$ export CLOUDSDK_AUTH_ACCESS_TOKEN=$(curl -sH 'Metadata-Flavor: Google' \
    "http://$GCE_METADATA_HOST/computeMetadata/v1/instance/service-accounts/default/token" | jq -r .access_token)
$ gcloud storage ls
gs://cb-e2e-21250000-bucket/
gs://cb-env-bucket/
```

**`gcloud pubsub`**:

```
$ gcloud pubsub topics create cb-env-topic
Created topic [projects/p86/topics/cb-env-topic].
$ gcloud pubsub topics list
name: projects/p86/topics/cb-env-topic
```

**Terraform.** `cloudburrow terraform` does this for you and is what the compat suite tests
(`TestTerraformAppliesAndDestroysThroughTheWrapper`). It writes the provider block below next to
the module, runs terraform with the arguments after `--`, and removes the file when terraform exits:

```sh
cloudburrow terraform -- init
cloudburrow terraform -- apply -auto-approve
cloudburrow terraform --binary tofu -- plan      # OpenTofu
```

When the module already declares `provider "google"`, the file is an override
(`cloudburrow_providers_override.tf`) that merges into it and clears `credentials`. Otherwise it
is a plain `cloudburrow_providers.tf`. Endpoints are set only for services whose Terraform support
is Verified in compatibility.md (Storage, Pub/Sub, Secret Manager, Cloud Tasks, Cloud KMS, Cloud
Run, Cloud Scheduler and Resource Manager), and any other enabled service, Cloud Logging among
them, is named in a warning. The file is removed however the run ends, Ctrl-C included, and a file of either name
that `cloudburrow terraform` did not write is never replaced. The files are already in
`terraform fmt`'s canonical form, and subcommands that load no provider (`fmt`, `version`, `get`,
`login`, `logout`, `metadata`, and terraform with no subcommand) run with no file written, so
`cloudburrow terraform -- fmt -check` reports only the module's own files.

**Terraform under IAM enforcement.** The provider block's `access_token = "owner"` is not a token
the instance minted, so on an instance started with `--iam-enforcement=on` every served API would
refuse it 401 `UNAUTHENTICATED`, as Google refuses a token it did not issue. There
`cloudburrow terraform` signs the provider in as a principal instead, taking the credentials in
the provider's own order of precedence:

1. `GOOGLE_OAUTH_ACCESS_TOKEN`: an access token this instance minted (IAM Credentials
   `generateAccessToken`, the metadata server, `gcloud auth print-access-token` with the
   `gcloud-setup` configuration), written as `access_token`.
2. `GOOGLE_CREDENTIALS`, `GOOGLE_CLOUD_KEYFILE_JSON`, `GCLOUD_KEYFILE_JSON`, then
   `GOOGLE_APPLICATION_CREDENTIALS`: a service account key file (a path, or the JSON itself,
   which is written to a file in the instance's state directory for the run and removed after),
   written as `credentials`. The provider signs a JWT with the key and exchanges it at the file's
   `token_uri` (the JWT-bearer grant; in the default universe it asks for no self-signed JWT), so
   the account is the key's, and its roles apply.
3. None of them: the instance's credentials fixture, the account `env` exports, which is the
   project owner, as without enforcement.

```sh
gcloud iam service-accounts keys create key.json --iam-account=deployer@PROJECT.iam.gserviceaccount.com
GOOGLE_CREDENTIALS=$PWD/key.json cloudburrow terraform -- apply -auto-approve
```

A call the account has no role for fails as on Google, `Error 403` naming the permission. So that
the provider never signs in at Google, the wrapper refuses to run with a key file whose `token_uri`
is not this instance's token endpoint (every key `keys create` makes here names it), an
`authorized_user` file (its refresh goes to `oauth2.googleapis.com`), an `external_account` or
`impersonated_service_account` file, and `impersonate_service_account` or
`GOOGLE_IMPERSONATE_SERVICE_ACCOUNT`: the provider mints an impersonated token at
`iamcredentials.googleapis.com`, at a URL no endpoint argument moves. Sign in with that account's
key or token instead. The module's own `credentials` or `access_token`, when it declares
`provider "google"`, is replaced by the override, as without enforcement. Firestore and Datastore
take the minted token too: their fronts check it, then pass the emulator `owner`.
`TestIAMEnforcementTerraform` (iam shard) applies a secret as the fixture's account, then as a
service account's key, refused 403 before its role and applied after.

**Hard-coded Google hosts: `--intercept-hardcoded` (opt-in, #1578).** When a plan's
`google_bigquery_table` schema drops a column, `hashicorp/google` (8.4.0 to 8.12.0 and its main
branch) lists the table's row access policies at a literal
`https://bigquery.googleapis.com/bigquery/v2/.../rowAccessPolicies`, to decide whether to replace
the table. No provider setting moves it: not `big_query_custom_endpoint`, not `universe_domain`
(it only rewrites the default base paths), not any `GOOGLE_*` variable, and the provider's HTTP
client rewrites no hosts. It ignores that call's error, so without help the plan goes ahead in
place, where Google's would replace a table with row access policies. The data sources
`google_cloud_run_locations` and `google_artifact_registry_locations` list at literal
`https://run.googleapis.com/v1/projects/{project}/locations` and
`https://artifactregistry.googleapis.com/v1/projects/{project}/locations` (8.4.0 to 8.12.0 and main,
re-read 2026-11-21), so without the flag the wrapper refuses a module declaring either. Under
`TF_LOG` at `DEBUG` or `TRACE` the provider also asks a literal
`https://openidconnect.googleapis.com/v1/userinfo` for the identity it logs (`GetCurrentUserEmail`,
`transport/config.go`, 8.12.0, read 2026-11-28; #2279), as the data source
`google_client_openid_userinfo` always does. Without the flag the wrapper refuses a module
declaring that data source, but the `TF_LOG` request goes to Google. The list data sources
`google_storage_buckets`, `google_projects` and `google_folders` list at literal
`https://storage.googleapis.com/storage/v1/b`, `https://cloudresourcemanager.googleapis.com/v1/projects`
and `.../v3/folders` (8.4.0 to 8.12.0 and main, re-read 2026-11-29), and
`google_iam_testable_permissions` posts to a literal
`https://iam.googleapis.com/v1/permissions:queryTestablePermissions` through 8.10.0 (from 8.11.0
it honours `iam_beta_custom_endpoint`, so the wrapper lets it through when the module's
`.terraform.lock.hcl` locks every `hashicorp/google` and `google-beta` at 8.11.0 or later). Without
the flag the wrapper refuses each; with it, the intercept serves exactly those list paths from the
Storage and Resource Manager ports (#1578). The data source `google_cloud_asset_search_all_resources`
reads a literal `https://cloudasset.googleapis.com/v1/{scope}:searchAllResources` (8.12.0, read
2026-12-01): without the flag the wrapper refuses a module declaring it; with it, the intercept
serves `/v1/...:searchAllResources` alone from the Resource Manager port, where Cloud Asset
Inventory is (#2361). With the flag, for every subcommand but `init`:

```sh
cloudburrow terraform --intercept-hardcoded -- plan
```

- the wrapper mints, in memory, an ephemeral CA (valid one day, name-constrained to the
  intercepted hosts the instance serves: `bigquery.googleapis.com` with BigQuery,
  `run.googleapis.com` and `artifactregistry.googleapis.com` with the Run port,
  `openidconnect.googleapis.com` with the metadata server) and a leaf for them. Only the CA **certificate** is written, to
  a `terraform-intercept-*` directory in the instance's state directory, removed when the run
  ends. Neither private key is written or printed, and nothing is installed in a keychain or
  system trust store.
- it starts an HTTPS proxy on loopback that accepts `CONNECT` to those hosts on 443 alone,
  terminates TLS there and sends each `/bigquery/v2/` request, path unchanged, to the instance's
  BigQuery front, each `run.googleapis.com/v1/projects/` request, path unchanged, to the Run port
  (Cloud Run v1's locations list), and each `artifactregistry.googleapis.com/v1/projects/` request
  to the Run port under `/artifactregistry` (Artifact Registry's own, as the Run port's plain
  `/v1/projects/{p}/locations` is Cloud Run's), and `openidconnect.googleapis.com/v1/userinfo`
  alone to the metadata server's OpenID Connect userinfo, which answers as Google's does: the
  token's account as `sub` (its unique ID), and `email` and `email_verified` when the token has
  the email scope; `owner`, the token the wrapper presents without IAM enforcement, is the
  instance's own account, and a token the instance did not mint is 401 `invalid_token`. Any other host, port, path or plain proxy request
  is refused 403: nothing is forwarded to the internet. The run ends with a line per host naming how
  many requests it served, and one naming what it refused. The two locations data sources are then
  no longer refused, nor is `google_client_openid_userinfo`, which asks the userinfo URL;
  `google_iam_testable_permissions` (IAM is not served) still is.
- only the Terraform process gets `HTTPS_PROXY`/`HTTP_PROXY` (that proxy), `NO_PROXY` reset to
  loopback, `SSL_CERT_FILE`/`SSL_CERT_DIR` (that CA alone) and
  `GODEBUG=x509sslcertoverrideplatform=1`.

Linux honours `SSL_CERT_FILE` with every Go. On macOS only a provider built with Go 1.27 or later
does; the released providers through 8.12.0 are built with Go 1.26, so there the wrapper warns, the
call fails its TLS check (still locally) and the plan behaves as without the flag.
`TestTerraformBigQueryTableDropColumnIntercepted` (emulators shard; one of its plans runs under
`TF_LOG=DEBUG` and the tools container logs no escape) and
`TestTerraformLocationsIntercepted` (run shard) cover it.

### Node's hard-coded token exchange: `cloudburrow node` (#2040)

`google-auth-library` for Node (11.3.4, the latest, and its main branch, re-read 2026-11-28)
exchanges a service account key's signed JWT at the constant `https://oauth2.googleapis.com/token`
(gtoken's `getToken`), whatever the key file's `token_uri` says. A program's own
`getAccessToken()` (or `getRequestHeaders()` without `useJWTAccessWithScope`) for the ADC fixture
therefore sends the fixture's assertion to Google: no variable, file field or universe setting
moves it, and gaxios reads only `NO_PROXY` and `HTTPS_PROXY`. An `authorized_user` file refreshes
there too. The served clients are not affected: google-gax uses a self-signed JWT, with no
exchange.

`cloudburrow node` runs Node with a per-process intercept, the same one `cloudburrow terraform
--intercept-hardcoded` uses:

```sh
eval "$(cloudburrow env)"
cloudburrow node app.js
cloudburrow node --binary npm -- test        # or npx, tsx: anything that starts node
```

- it mints, in memory, an ephemeral CA (valid one day, name-constrained to `oauth2.googleapis.com`)
  and a leaf for that host. Only the CA **certificate** is written, to a `node-intercept-*`
  directory in the instance's state directory, removed when the process ends. Neither private key
  is written or printed.
- it starts an HTTPS proxy on loopback that accepts `CONNECT oauth2.googleapis.com:443` alone,
  terminates TLS there, and sends `/token` and `/revoke`, path unchanged, to the instance's
  metadata server, the token endpoint the fixture's `token_uri` names (as served for every other
  client). Every other path, host (any other Google host, and the internet), port and plain proxy
  request is refused 403 and counted: nothing is forwarded off the machine. When Node exits, the
  wrapper prints how many requests it served and each refused target with its count.
- only that process, and the processes it starts, get `HTTPS_PROXY`/`HTTP_PROXY` (that proxy),
  `NO_PROXY` reset to loopback and the bind address (so the instance's own endpoints are reached
  directly), `NODE_USE_ENV_PROXY=1` (so Node's own `fetch`, which gaxios uses, and `http`/`https`
  honour the proxy) and `NODE_EXTRA_CA_CERTS` naming that CA alone. The caller's own values of
  those variables are dropped for the run.

Nothing system-wide changes: no hosts file or resolver entry, nothing in a keychain or system trust
store. The rest of the environment is the caller's, so run it under `eval "$(cloudburrow env)"` for
the fixture and the endpoints. Because every request off the machine is refused, a program that
also calls a non-Google host on the internet cannot do so under `cloudburrow node`.

What it does **not** cover: a Node process started any other way (a plain `node app.js`, an IDE's
runner, a container) still posts the assertion to `oauth2.googleapis.com`; only an egress block
stops it there (docs/security.md). Node older than 22.21 (or 23.x) ignores `NODE_USE_ENV_PROXY`, so
its request would not reach the intercept; the wrapper checks `node --version` first and warns.
A program that sets its own `ca` option or agent on a request bypasses the CA or the proxy.
`TestEnvResolvesNoGoogleName` (`node-token`, at the network layer in a container with no route
out) runs `getAccessToken()` for the fixture under `cloudburrow node` and sees the token issued
locally with no Google name looked up, and, as its control, the same program without it looking up
`oauth2.googleapis.com`; `TestNodeInterceptServesOnlyTheTokenEndpoint` pins the routing, the
refusals and the environment.

The original manual run, full create/read/destroy against the `hashicorp/google` provider:

```
$ terraform apply -auto-approve
google_pubsub_topic.tf: Creation complete after 0s [id=projects/p86/topics/cb-terraform-topic]
google_storage_bucket.tf: Creation complete after 0s [id=cb-terraform-bucket]
Apply complete! Resources: 2 added, 0 changed, 0 destroyed.

$ terraform destroy -auto-approve
Destroy complete! Resources: 2 destroyed.
```

with:

```hcl
provider "google" {
  project      = "p86"
  access_token = var.access_token
  storage_custom_endpoint = "http://127.0.0.1:8462/storage/v1/"
  pubsub_custom_endpoint  = "http://127.0.0.1:8463/v1/"
}
```

`terraform init` downloads the provider plugin once, which is a real network request. Every
operation after that is local.

### A gcloud configuration of its own: `gcloud-setup`

```sh
eval "$(cloudburrow gcloud-setup)"     # export CLOUDSDK_ACTIVE_CONFIG_NAME=cloudburrow-<name>
gcloud storage ls
gcloud pubsub topics list
eval "$(cloudburrow gcloud-teardown)"  # unset CLOUDSDK_ACTIVE_CONFIG_NAME
```

`gcloud-setup` (#305) writes a gcloud configuration named `cloudburrow-<name>` as a file in
gcloud's configuration directory (`CLOUDSDK_CONFIG`, or `~/.config/gcloud`). It sets
`core/project`, sets `auth/disable_credentials` to `false` and names a credential of gcloud's own
as `auth/credential_file_override`, which gcloud sends with every call, so `gcloud secrets versions
access` is served (#3385; before it, the configuration turned credentials off): an
`authorized_user` file, refreshed at the instance's token endpoint for the instance's account
(`iamcredentials` is overridden to the metadata server too, so `--impersonate-service-account`
stays local), since a service account would make gcloud's google-auth look up
its Regional Access Boundary at `iamcredentials.googleapis.com` (#2303, docs/security.md). It writes
`api_endpoint_overrides` **only** for the services whose gcloud use is Verified below.
Overrides written: `storage`, `pubsub`, `cloudkms`, `kmsinventory`, `secretmanager`, `cloudtasks`, `cloudscheduler`, `logging`, `observability`, `run`, `artifactregistry`, `cloudbuild`, `cloudfunctions`, `securesourcemanager`, `cloudresourcemanager`, `iam`, `cloudidentity`, `policytroubleshooter`, `cloudasset`, `orgpolicy`, `cloudquotas`, `cloudbilling`, `serviceusage`, `parametermanager`, `apphub`, `file`, `alloydb`, `apikeys`, `transfer`, `storagebatchoperations`, `storageinsights`, `sql`, `redis`, `memorystore`, `bigtableadmin`, `spanner`, `firestore`, `datastore`, `developerconnect`, `eventarc`, `eventarcpublishing`, `containeranalysis`, `privateca`, `container`, `gkehub`, `monitoring`, `compute`, `dns`, `servicedirectory`, `networkconnectivity`, `backupdr`, `workflows`, `workflowexecutions`, `dataproc`, `dataflow`, `datamigration`, `managedkafka`, `datastream`, `workstations` and `aiplatform` (`managedkafka` since #2358, Managed Service for Apache Kafka at its port, with `managedkafka`, driven by `TestGcloudManagedKafka`; `dataproc` since #2162, the Dataproc API at its port, with `dataproc`, driven by `TestGcloudDataproc`; `datamigration` since #2252, Database Migration Service at its port, driven by `TestGcloudDatabaseMigration`; `dataflow` since #2215, the Dataflow API at its port, with `dataflow`, driven by `TestGcloudDataflow`; `alloydb`, AlloyDB for PostgreSQL, with `alloydb`, #2191, driven by `TestGcloudAlloyDB`; `kmsinventory` since #2053, the Cloud KMS Inventory API at the Cloud KMS port, with `kms`, driven by `TestGcloudKMSInventory`; `workflows` and `workflowexecutions`, Workflows and Workflow Executions on one port, with `workflows`, #1986; `compute`, the Compute Engine API's VPC networking at `/compute/v1/` on its port, with `compute`, #1936; `dns`, Cloud DNS at `/dns/v1/` on the Compute port, with `compute`, #2350, driven by `TestGcloudDNS`; `servicedirectory`, Service Directory at its own port (`--port-servicedirectory`, default 9079, since #2357 round 4; gcloud appends `v1/`), with `compute`, #2357, driven by `TestGcloudServiceDirectory`; `networkconnectivity`, the Network Connectivity API at the Compute port's root (gcloud appends `v1/`), with `compute`, #2400, driven by `TestGcloudNetworkConnectivity2400`; `container`, the Kubernetes Engine API, with `gke`, #1913; `gkehub`, the GKE Hub API's memberships and `servicedirectory` feature at `/gkehub/` on the Kubernetes Engine port, with `gke`, #2357 round 5, driven by `TestGcloudFleetServiceDirectory2357`; `privateca`, Certificate Authority Service, with `privateca`, #1834; `monitoring`, Cloud Monitoring, with `monitoring`, #1964; `backupdr`, the Backup and DR Service, with `backupdr` and a Cloud SQL service, #1433)
(written whatever `--services` selects, since Resource Manager and Service Usage are always served; `sql` with either Cloud SQL service; `redis`, the Memorystore admin API, and `memorystore`, its Memorystore for Valkey JSON under `/memorystore/` (#1519), with `memorystore`; `bigtableadmin`, Bigtable's admin REST API on the Bigtable port, with `bigtable`, #1440; `spanner`, Spanner's admin REST port, with `spanner`, and `firestore`, the Firestore Admin API on the Firestore port, with `firestore`, #1461). `run` (#1293) is
`http://run.localhost:<port>/` on a loopback bind: gcloud run calls `{region}-{host}` for a
command given `--region`, and `us-central1-run.localhost` is still loopback. `cloudresourcemanager`
is `http://cloudresourcemanager.localhost:<port>/` on a loopback bind for the same reason (#1350):
`gcloud resource-manager tags bindings --location` calls `{location}-{host}`. The other overrides
need no such name: gcloud's regional endpoints (`{service}.{region}.rep.googleapis.com`) are not
used while an override is set. Through `run`, `gcloud run regions list`, the services'
IAM commands, `gcloud run jobs create`, `list`, `describe` and `delete`, and `gcloud beta run
domain-mappings list`, `describe` and `delete` are verified (#1349); `domain-mappings create`
refuses every domain as not verified, since no domain is verified without Search Console.
`artifactregistry` and `cloudbuild` (#1347) are the Run port too, which serves the Artifact
Registry repository calls and the Cloud Build builds and operations `gcloud run deploy --source`
and `gcloud builds submit` make. `cloudfunctions` (#1377) is the Run port as well, which serves
Cloud Functions v2 for `gcloud functions … --gen2`. `securesourcemanager` (#1527) is the Run port
under `/securesourcemanager/`, since Secure Source Manager's v1 paths are Artifact Registry's, for
`gcloud source-manager instances` and `repos`. `developerconnect` (#1546) is the Run port under
`/developerconnect/`, beside it, for `gcloud developer-connect connections` and their
`git-repository-links`. `eventarc` (#1877) is the Run port under `/eventarc/`, since Eventarc's v1
trigger paths are Cloud Build's, for `gcloud eventarc triggers` and `providers`; `eventarcpublishing`
(#1947) is the Run port under `/eventarcpublishing/`, for `gcloud eventarc message-buses publish` and `channels publish`.
`git-repository-links`. `containeranalysis` (#1912) is the Run port under `/containeranalysis/`,
as Container Analysis's v1 paths are beside Artifact Registry's, for
`gcloud artifacts docker images list --show-occurrences` and `describe --show-package-vulnerability`.
`gcloud tasks` covers queues (#590) and, since tasks are transcoded (#591), tasks;
`gcloud tasks run` is RunTask, which is not implemented, so it answers 501 (which gcloud retries)
rather than reaching Google. `gcloud scheduler` needs `--location`: without it gcloud looks for an
App Engine app, which is not served. `gcloud logging` writes, reads and lists logs; sinks,
exclusions, buckets and metrics are 501 (#591). The configuration is selected per shell by `CLOUDSDK_ACTIVE_CONFIG_NAME`, so a new
terminal is not pointed at CloudBurrow until it evaluates the export too. **Your default
configuration and `active_config` are never touched.** Teardown removes only a file carrying
CloudBurrow's marker, and running it twice is harmless. A same-named configuration you wrote
yourself is refused, never overwritten or deleted. `TestGcloudSetupConfiguration` runs the real
gcloud against the CI instance, and is skipped where gcloud is not installed.

`cloudburrow env` exports each override written here for a served service too, at the same address
(`CLOUDSDK_API_ENDPOINT_OVERRIDES_RUN="http://run.localhost:<port>/"` with `run`): gcloud reads the
variable over the configuration's property, and before #3297 `env` exported the local refusal for
`run` and the other families it did not name, so `gcloud run` answered that `run` was not served by
an instance serving it.

### `gcloud` ignores the emulator variables

**A finding worth knowing.** `STORAGE_EMULATOR_HOST` and `PUBSUB_EMULATOR_HOST` are read by
the Google *client libraries*, **not by `gcloud`**. With only those set, `gcloud` goes to the
real service:

```
$ PUBSUB_EMULATOR_HOST=127.0.0.1:8463 gcloud pubsub topics list
ERROR: (gcloud.pubsub.topics.list) UNAUTHENTICATED: Request had invalid authentication
credentials. ... service: pubsub.googleapis.com
```

That request left the machine. `gcloud` needs `CLOUDSDK_API_ENDPOINT_OVERRIDES_*`, which is
why `cloudburrow env` exports both sets rather than choosing one.

## Python clients for Cloud Tasks and Secret Manager

No Python client reads an emulator variable for Cloud Tasks or Secret Manager. Setting
`client_options={"api_endpoint": ...}` is **not enough**: the client still builds a TLS channel,
and CloudBurrow's gRPC ports are plaintext. Pass a transport built on an insecure channel to
`CLOUDBURROW_TASKS_ENDPOINT` or `CLOUDBURROW_SECRETMANAGER_ENDPOINT`, which `cloudburrow env`
exports:

```python
import os, grpc
from google.cloud import tasks_v2
from google.cloud.tasks_v2.services.cloud_tasks.transports import CloudTasksGrpcTransport

channel = grpc.insecure_channel(os.environ["CLOUDBURROW_TASKS_ENDPOINT"])
client = tasks_v2.CloudTasksClient(transport=CloudTasksGrpcTransport(channel=channel))
```

Secret Manager is the same, with `SecretManagerServiceGrpcTransport` from
`google.cloud.secretmanager_v1.services.secret_manager_service.transports`. The transport carries
the channel, so no credentials are sent; reading a payload needs one (#3385), so
`access_secret_version` passes `metadata=[("authorization", f"Bearer {token}")]` with the token
application default credentials give (`google.auth.default()`, the fixture; the metadata server
mints none to a program on your machine, #3388). The complete examples in
[examples/python.md](examples/python.md) are run by the Python suite.

## Cloud Run v2 from code

No client library reads an emulator variable for Cloud Run either. `cloudburrow env` exports
`CLOUDBURROW_RUN_ENDPOINT`, the adapter's bound address, so code that deploys or lists services
does not hard-code a port, and it follows `--port-base` and OS-assigned ports (#707). The port
serves gRPC and the v2 JSON API; the gRPC client needs a plaintext channel:

```go
c, err := run.NewServicesClient(ctx,
	option.WithEndpoint(os.Getenv("CLOUDBURROW_RUN_ENDPOINT")),
	option.WithoutAuthentication(),
	option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
```

`TestRunClientFromTheExportedEndpoint` builds its client this way. Revisions and job tasks get
the variable too, at the adapter's `cloudburrow-host` address, and so does
`env --format kubernetes`.

## Node.js clients

Each Node client finds the instance its own way, and only two of them read the variable
`cloudburrow env` exports as it is. With `GOOGLE_APPLICATION_CREDENTIALS` exported, application
default credentials resolve to the fixture rather than to your own login; the suite's guard
(`test/compat-node/guard.mjs`) refuses to run unless they do.

| Service | What the client needs | Credentials it sends |
|---|---|---|
| Pub/Sub | `PUBSUB_EMULATOR_HOST`, read by the client | none: a plaintext channel |
| Firestore | `FIRESTORE_EMULATOR_HOST`, read by the client | the emulator's `Bearer owner` token |
| Cloud Storage | `apiEndpoint` set to the value of `STORAGE_EMULATOR_HOST`, **with the variable unset** | none: `authClient: new PassThroughClient()` (`@google-cloud/storage` 9 authenticates a custom endpoint too) |
| Cloud Tasks | `apiEndpoint` and `port` from `CLOUDBURROW_TASKS_ENDPOINT`, and `sslCreds: grpc.credentials.createInsecure()` | none: a plaintext channel |
| Secret Manager | the same, from `CLOUDBURROW_SECRETMANAGER_ENDPOINT` | none on the channel; `accessSecretVersion` sends application default credentials' bearer (the fixture's self-signed JWT) as `otherArgs.headers.authorization` (#3385, [examples/node.md](examples/node.md)) |

**`@google-cloud/storage` cannot use `STORAGE_EMULATOR_HOST` as exported** (found in #589). It
uses the variable verbatim as the JSON API's base URL, so `POST /b` reaches the XML API and gets
501; it would need `/storage/v1` appended. It also uses the same value as the upload URL, which
must not have that path, so no single value works for both. Pass it as `apiEndpoint`, as the
client's own source advises, and take it out of the environment, where the client would still
read it. Since `@google-cloud/storage` 9 the client authenticates every request, custom endpoint
or not, and ignores `useAuthWithCustomEndpoint`
([googleapis/google-cloud-node#9873](https://github.com/googleapis/google-cloud-node/issues/9873)):
with application default credentials it would fetch a token from `oauth2.googleapis.com`. Give it
google-auth-library's `PassThroughClient`, which sends none:

```js
import { Storage } from '@google-cloud/storage';
import { PassThroughClient } from 'google-auth-library';

const apiEndpoint = process.env.STORAGE_EMULATOR_HOST;
delete process.env.STORAGE_EMULATOR_HOST;
const storage = new Storage({
  apiEndpoint,
  projectId: process.env.GOOGLE_CLOUD_PROJECT,
  authClient: new PassThroughClient(),
});
```

Setting `apiEndpoint` alone is not enough for Cloud Tasks and Secret Manager: the client still
builds a TLS channel, and CloudBurrow's gRPC ports are plaintext.

```js
import { CloudTasksClient } from '@google-cloud/tasks';
import { grpc } from 'google-gax';

const endpoint = new URL(`http://${process.env.CLOUDBURROW_TASKS_ENDPOINT}`);
const client = new CloudTasksClient({
  apiEndpoint: endpoint.hostname,
  port: Number(endpoint.port),
  sslCreds: grpc.credentials.createInsecure(),
});
```

The complete examples in [examples/node.md](examples/node.md) are run by the Node.js suite
(`test/compat-node/examples.test.mjs`), and
[compatibility.md](compatibility.md#nodejs-client-libraries) lists what is verified.

## Other languages

No Java, .NET, Ruby or PHP client is tested, and no Java suite is planned (#718). This page
documents no endpoint mechanism for them, and CloudBurrow makes no claim that they work.

## If you want to point a pod at this

The metadata server binds loopback. A pod reaches it with no setting at `metadata.google.internal`
(`169.254.169.254`), through its node's relay, and is minted its own account's token (#3388,
[above](#the-metadata-server)). When Cloud Run is enabled, `up` also publishes the port to pods as
`cloudburrow-host.cloudburrow.svc.cluster.local:<port>` (#575, see
[networking.md](networking.md#reaching-your-machine-from-a-pod)); there it serves the metadata
values but mints no token, since every process on your machine reaches it the same way.
