# ADR-0004: No authentication, loopback by default, admin separated

- Status: Accepted; "perform no authentication" superseded for service APIs by #3413 (amendment below)
- Date: 2026-09-20
- Issue: #1

## Context

CloudBurrow must accept requests from official Google SDKs without real credentials. Those
clients normally attach OAuth bearer tokens and, in emulator mode, disable authentication
entirely — the Go Pub/Sub client's emulator hook sets `WithoutAuthentication` along with
insecure transport.

We could implement a fake credential system that issues and validates local tokens. It would
look reassuring and would be actively harmful: developers would write tests that appear to
verify authorization, and those tests would pass against semantics we invented. A passing
IAM test that proves nothing is worse than no IAM test, because it is believed.

Meanwhile the process holds a writable data directory and, when Cloud Run is enabled, can
create containers via the Docker socket. That is a serious liability if it is reachable
beyond the local machine.

## Decision

**Perform no authentication or authorization.** *(Superseded for every service API by #3413,
below.)* `Authorization` headers are ignored if
present (except where an amendment below says otherwise: a secret's payload, #3385). CloudBurrow never validates a signature, never contacts Google, and never reads
application default credentials. Signed URLs, when implemented, are accepted on shape alone
without signature verification, and the compatibility matrix records that explicitly.

**Bind `127.0.0.1` by default.** Non-loopback binding requires an explicit flag and emits a
startup warning naming the exposure.

**Admin endpoints are loopback-only always**, on the dedicated control port, refused on
service ports regardless of the bind setting.

*Amended by #553:* a loopback bind does not keep cluster workloads out on Docker Desktop, where
a pod reaches the host's loopback through `host.docker.internal` (measured). The admin API
therefore also requires a per-instance token, minted by `up` and kept owner-only in the state
directory, sent as `Authorization: Bearer`. Health, readiness and metrics stay open. This is the
one exception to "no authentication", and it protects only the endpoints that destroy, reveal
or fault state; the service APIs stay unauthenticated as before.

*Amended by #575:* the container-network relaxation above now has one mechanism. When Cloud Run
is enabled, the CLI-hosted **service APIs** and the metadata server are published to pods under
`cloudburrow-host.<namespace>.svc.cluster.local`, a selector-less Service. Its EndpointSlice points
at the host as the cluster sees it. On Docker Desktop that is `host.docker.internal`, which already
reaches loopback, and nothing more is bound. On Docker Engine it is the kind network's gateway, and a
relay listens on that one address for each published service. The control/admin port is never
published, and `up` announces the publication at startup. Without Cloud Run, nothing is published.

*Amended by #676:* a loopback bind does not keep out the developer's own browser. With **DNS
rebinding**, `attacker.example` first resolves to the attacker's server and then to `127.0.0.1`.
The attacker's page then reaches a CloudBurrow port as a same-origin peer: the browser sends
`Host: attacker.example:9090` with a matching `Origin` and `Sec-Fetch-Site: same-origin`, so an
origin check alone lets it read and change everything. The attacker cannot change the name in
`Host`, so **every HTTP listener checks it against an allowlist** (`internal/hostguard`): the
console, the control port, the metadata server, local AI, every service API port and the
builtin storage server. Any other name is refused with 421 Misdirected Request, and the response
names the rejected host. The allowlist is:

- **any IP address literal**. Rebinding needs a DNS name the attacker controls. A browser sends an
  address only when the page was loaded from that address, so the origin really is that address.
  This covers `127.0.0.1` and `[::1]`, a bind address chosen with `--allow-remote`, the kind
  network gateway where the Linux relay listens, and the pod and cluster IPs that probes use;
- **`localhost` and names under `.localhost`**, which browsers resolve to loopback themselves
  (RFC 6761). This covers `<bucket>.storage.localhost`;
- **names CloudBurrow publishes that nobody can register**: `host.docker.internal`, and
  `cloudburrow-host` as the bare name, as `<ns>.svc` and as `<ns>.svc.cluster.local`. The form
  `cloudburrow-host.<ns>` is left out, because a namespace can share its name with a public
  top-level domain;
- **on the builtin storage server**, its `--host` names, the bucket names under them, and the
  short forms of its Service name; on the metadata server, `metadata.google.internal`.

Cleartext HTTP/2 is not checked. Browsers speak HTTP/2 only over TLS, and every listener is
plaintext, so such a request never comes from a browser. That is how gRPC clients arrive, and
their `:authority` is whatever name they dialed. JSON requests, and gRPC-Web, arrive over
HTTP/1.1 and are checked. The tunnels to upstream emulators are covered by the amendment below.
An attacker on the local network who answers multicast DNS for a `.local` name on the allowlist,
such as `cloudburrow-host.<ns>.svc.cluster.local`, is not covered; that is a known gap, open only
to someone already on the same network segment.

*Amended by #725:* the port-forward tunnels to the upstream emulators copied bytes, so their HTTP
APIs had no Host check. What each tunnelled port carries was measured against the pinned images,
with `curl` sending `Host: attacker.example` over HTTP/1.1 and a prior-knowledge HTTP/2 request:

| Tunnel | Port | HTTP/1.1 (REST) | Cleartext HTTP/2 (gRPC) | Guarded |
|---|---|---|---|---|
| Pub/Sub | 8085 | served, 200 for `attacker.example` | served | **yes** |
| Firestore | 8080 | served, 200 for `attacker.example` | served | **yes** |
| Datastore | 8081 | served, 200 for `attacker.example` | served | **yes** |
| BigQuery REST | 9050 | served, 200 for `attacker.example` | not served | **yes** |
| Spanner | 9010 | not answered: the reply is HTTP/2 framing, which curl rejects | served | no |
| Bigtable | 8086 | not answered, as for Spanner | served | no |
| BigQuery Storage Read | 9060 | not answered, as for Spanner | served | no |
| Cloud SQL (PostgreSQL, MySQL), Memorystore | 5432, 3306, 6379 | database wire protocol, not HTTP | n/a | no |
| Storage | 4443 | the builtin server checks Host itself (#676) | n/a | in-process |

A **guarded** tunnel is an HTTP proxy in `internal/netfwd` (`guard.go`). kubectl listens on a
loopback port that nothing publishes, and the proxy listens on the published address in front of
it. It speaks HTTP/1.1 and prior-knowledge h2c on the one port, as the emulators do. It checks
every HTTP/1.1 request's `Host`, and the `:authority` of any h2c request that is not gRPC,
against the same allowlist, and refuses anything else with 421 naming the host, before a byte
reaches the emulator. Each request goes upstream in the protocol it arrived in,
with its `Host` unchanged. Streams are flushed as they arrive and trailers are passed through, so
bidirectional gRPC (Pub/Sub `StreamingPull`, Firestore `Listen`) works as it does on a raw
tunnel. A Trailers-Only error stays one frame. The unit tests in `internal/netfwd/guard_test.go`
cover this with a real gRPC server behind the proxy.

gRPC is not checked, as on the listeners CloudBurrow serves itself: browsers speak HTTP/2 only
over TLS, so no page can send it, and a gRPC client's `:authority` is whatever name it dialed, so
checking it would add SDK-compatibility risk and no defence against rebinding.

**Left raw, and why.** Spanner's tunnelled port, Bigtable and the BigQuery Storage Read port
speak only gRPC. They do not answer HTTP/1.1, and browsers do not speak cleartext HTTP/2,
so a page has nothing to send them. A proxy there would add a failure mode and remove no
exposure. Spanner's REST gateway (9020) is not tunnelled at all. The Cloud SQL and Memorystore
ports carry the PostgreSQL, MySQL and RESP wire protocols. A browser can open a TCP connection to
them only by sending an HTTP request, and it cannot read a reply that is not HTTP. Those
servers answer an HTTP request with a protocol error or by closing the connection. Valkey, like
Redis, closes a connection on a `POST` or `Host:` line and logs it as a possible attack. None of
these was measured for #725; they are the servers' documented behaviour.

**Known gap.** kubectl's own listener behind a guarded tunnel is still a plain tunnel on
`127.0.0.1`. Its port is chosen by the OS, is not printed or configured anywhere, and changes on
every `up`, but a page that found it could rebind to it. Closing that would mean replacing
`kubectl port-forward` with streams the CLI opens itself, so that no listener sits behind the
proxy.

*Amended by #677:* the Host check stops a rebound page, not an ordinary cross-site one. A page on
`https://evil.example` that calls `fetch("http://127.0.0.1:9001/storage/v1/b?project=p")` sends
`Host: 127.0.0.1:9001`, which passes. The builtin Cloud Storage server implemented Google's CORS
faithfully (#502): its JSON API allows **any** origin, echoing it, answers DELETE, PATCH and PUT
preflights, and sent `Access-Control-Allow-Credentials: true`. Google can do that because every
call needs an OAuth token that a foreign page does not have. CloudBurrow ignores `Authorization`,
so any page the developer had open could list, read, overwrite and delete every bucket, and read
the answers. The browser's `Origin` is what marks such a request, and a page cannot forge it.

Two options were weighed: keep Google's behaviour and state that any visited page can read and
write local Cloud Storage, or check the origin. **The origin is checked.** The storage server,
on every surface (JSON, uploads, downloads, batch, XML and its own `/_cloudburrow` endpoints),
serves a request that carries an `Origin` only when it is:

- **loopback**: `http://` or `https://` at a loopback address (`127.0.0.1`, any `127.x`, `[::1]`),
  `localhost` or a name under `.localhost`, on any port. Such a page is served from this machine,
  and a local web app under development is the case CORS support exists for;
- **the server's own origin**, the scheme and the `Host` the request came to, which the Host check
  has already vouched for: a page the server itself served;
- **on the allowlist** given by `up --cors-allow-origin` (repeatable or comma-separated;
  `CLOUDBURROW_CORS_ALLOW_ORIGIN`; config `storage.corsAllowOrigins`), passed to the in-cluster
  server as `--cors-allow-origin` in its Deployment's arguments and taken by `cloudburrow
  storage-server` too. Each entry is one exact origin; wildcards and paths are refused. A
  discovered `./cloudburrow.json` cannot set it (#598), since that would let a cloned repository
  open the emulator to a site of its choosing.

Any other origin, `null` included, gets **403 with no CORS headers**: a preflight is refused, so
the browser never sends the request it was for, and a simple request, which the browser sends
without asking, is refused before it runs, so it cannot write either. A request with no `Origin`
is not a browser's cross-origin call (the SDKs, `gcloud`, Terraform and `curl` send none) and is
not checked. Once an origin passes, Google's semantics apply unchanged: the XML API follows the
bucket's `cors` rules, the JSON API allows the origin whatever they say, and a resumable session
URI answers with the origin that started it. The bucket's rules are not an allowlist of their own:
a rule for `*` would otherwise open the server to every site.

`Access-Control-Allow-Credentials` is **dropped**. It was never observed from Google: the storage
oracle is storage-testbench and records no CORS behaviour, and the harness never calls Google.
CloudBurrow reads no cookies, so nothing depended on it. The echoed `Access-Control-Allow-Headers`
stays, still marked UNVERIFIED (docs re-read 2026-10-17: <https://docs.cloud.google.com/storage/docs/cross-origin>) in the compatibility matrix, because a browser upload with a JSON
body needs it.

**What remains.** A page served from a loopback origin, which includes any other local dev server
and anything the developer serves on `localhost`, can use Cloud Storage fully. So can an origin the
developer allows. That is the intended trust boundary: code the developer chose to run locally.
The other service APIs CloudBurrow serves itself send no CORS headers, so a browser lets no
foreign page read their answers; a simple request a page can still send to them blind is not
covered by #677, and the upstream emulators behind the tunnels were not examined for it.

*Amended by #1595:* Google's cross-origin page now documents `Access-Control-Allow-Credentials:
true` on the JSON API's approved simple requests, and with 404 on an `OPTIONS` that names no
`Access-Control-Request-Method` (read 2026-10-17). The builtin storage server sends it so, to an
origin that has passed the check above only; it reads no cookies, so the header grants nothing.

*Amended by #1586:* the simple request #677 left open is closed. A review on a running instance
found a cross-site `text/plain` POST creating a Cloud Tasks queue and a KMS key ring, the Pub/Sub
and Firestore emulators echoing any `Origin` with `Access-Control-Allow-Credentials`, so any page
could read and write them, and three in-process REST APIs (Service Usage, Cloud SQL Admin,
Backup and DR) with no Host check. `hostguard.Wrap` now checks `Origin` as well as `Host` on every
listener it guards, the tunnel guard does the same in front of the upstream emulators, and the
three APIs are wrapped. A request with an `Origin` is served only from a loopback origin, the
listener's own, or one named with `--cors-allow-origin`, which therefore applies to every
listener, not only Cloud Storage. The model and its tests are in [security.md](../security.md).

*Amended by #1382 (decided 2026-10-16):* **Cloud Build steps get the host's Docker socket.** A
build step that is not a docker build, docker push or pack step runs as Google's build worker
runs it: a container on the host's Docker, with `/var/run/docker.sock` mounted, on the
`cloudbuild` network. Docker build, push and pack steps are run by the local builder and are
unchanged. A container holding the Docker socket can start any other container with any of the
host's files mounted, so a build step is as good as a shell on the developer's machine. Two
rules follow, and both are enforced by `CreateBuild` and `RetryBuild` before anything runs:

- **Opt-in.** Such steps run only when `up` was given `--cloudbuild-host-steps`
  (`CLOUDBURROW_CLOUDBUILD_HOST_STEPS`, or `cloudbuildHostSteps` in a config file the developer
  named; a discovered `./cloudburrow.json` cannot set it, as with `storage.corsAllowOrigins`).
  Off, the default, a build with one is refused `FAILED_PRECONDITION`, naming the flag and the
  socket. The build history in the console says whether the steps are on, and why.
- **Loopback only.** With the flag on, a build with such a step is accepted only from the host's
  loopback: the connection must come from a loopback address *and* be addressed to a loopback
  name (`127.0.0.0/8`, `[::1]`, `localhost`, `*.localhost`). A pod's request, which names
  `cloudburrow-host`, `host.docker.internal`, the kind gateway or the Service's cluster IP, is
  refused `FAILED_PRECONDITION` with the reason, as is one from another machine under
  `--allow-remote`. The SDK, gcloud through the harness, Terraform and the console's Retry all
  dial loopback and pass. The pods' Cloud Run port is the same listener as the host's, so the
  service APIs stay published to pods (#575); only these builds are held back.

The address alone cannot tell a pod from the host: Docker Desktop delivers a pod's connection to
`host.docker.internal` from the host's loopback (#553), and the Linux relay forwards from
loopback too. The name dialed is what marks it, the same signal `sqladmin`'s `fromPod` uses for
the Cloud SQL connector (#1346). **Known gap:** a program in a pod that dials the host and writes
a loopback `Host` or `:authority` by hand is not caught. That takes code written to get around
the check, not an application calling Cloud Build as it would on Google, and it is why the steps
stay off unless the developer turns them on.

*Amendments recorded 2026-11-18*, when the README and status.md were found still repeating the
first paragraph of this decision. Two things it says no longer hold, and both were decided in
their own tickets:

- **Signed URLs are verified** (#509, #577), failing closed: a bad signature, an unknown key
  or an expired URL is 403, never 200. They verify against the HMAC keys and public keys this
  instance holds, so a URL signed here proves nothing about Google, and one signed for Google
  fails here.
- **Some calls check a token this instance minted**, never one from Google, and never a
  signature of Google's: IAM Credentials on a service account the IAM API created (an
  unrecognised bearer is 401), Memorystore's IAM auth, Firestore with MongoDB
  compatibility's token sign-ins, BigQuery's per-project IAM of a minted token's caller
  (#1767; a BigQuery request without one is served as before), and Cloud SQL's IAM database
  sign-ins (#1944, below). Each also reads the project's
  stored policy; those, with BigQuery remote models' connection permissions (#1765), are the
  exceptions [ADR-0006](0006-iam-policy-surface.md) lists. Every other service API still
  ignores `Authorization` and serves any caller.

*Amended by #1944 (decided 2026-11-19):* **Cloud SQL IAM database authentication checks a token
this instance minted.** Until now an IAM user type, the `cloudsql.iam_authentication` flag, an
`access_token` in `generateEphemeralCert` and `executeSql` with `autoIamAuthn` were 501, because no
Cloud SQL sign-in here checked a Google identity. That kept applications that sign in with
`WithIAMAuthN`, the Auth Proxy's `--auto-iam-authn` or a token as the password from running at all
locally, which is the opposite of what this emulator is for: the code path Google documents could
not be exercised, only replaced. The concern of the original decision still holds: a check against
semantics we invented would let a test pass that proves nothing. That is why the check is the one
Memorystore's IAM auth (#1614) and Firestore with MongoDB compatibility (#1738) already make, which
invents nothing:

- the token must be one **this instance minted** and still live, found by its **SHA-256** in the
  instance's log of minted tokens (`internal/metadata`'s `issued.go`). It is never sent to or
  checked with Google, and a token Google issued fails here, as one minted here would fail at
  Google;
- its account must be the IAM user's own principal, named as Google names its database user, and
  hold `cloudsql.instances.login` on the instance (`roles/cloudsql.instanceUser`), evaluated by the
  instance's policy evaluator from the project's stored policy, as ADR-0006 does for the checks it
  lists, whether or not `--iam-enforcement` is on;
- the instance's IAM flag must be on, as Google requires.

The check is made where the connectors and the Auth Proxy arrive, the connector listener
(`sqladmin`'s `iamwire.go`), which then signs in to the server as the IAM user with a password of
the user's own, derived from a key kept owner-only in the state directory and never shown.
PostgreSQL's `pg_hba.conf` requires that password of the IAM groups ahead of its trust line, and
MySQL checks every account's password, so an IAM user cannot be signed in to through the server's
own port whatever is sent. Built-in users are unchanged: PostgreSQL still trusts every other
connection. The same holds for `executeSql` with `autoIamAuthn`, which checks the request's bearer
token the same way. What this proves, and what it does not: an application's IAM sign-in path runs
end to end and a principal without the role is refused, as on Google; it says nothing about
Google's token issuance or about a token Google would accept. IAM groups (`CLOUD_IAM_GROUP`) stay
501.

**Amendment (#3385, 2026-12-23): a secret's payload needs a credential.** Secret Manager's
payloads were readable by any process that could reach the port, `curl` without a token included,
and were kept as plain Kubernetes Secrets in the cluster's etcd. Google answers every call without
credentials 401; CloudBurrow keeps serving its APIs without one, but the methods that return a
secret's payload, Secret Manager's `AccessSecretVersion` (gRPC and `GET …:access`, global and
regional) and Parameter Manager's `RenderParameterVersion` (which renders secret payloads into a
parameter), are now served only to a caller presenting a bearer credential this instance issued:

- an access token it minted and that is still live (its token endpoint's, its metadata server's, IAM
  Credentials'), found by SHA-256 in `issued-tokens.json`;
- a self-signed JWT, which Google accepts in place of an access token and the official gRPC clients
  send for a `service_account` ADC file, signed by a key this instance holds (the ADC fixture's or a
  key its IAM API created) for that key's own account, and not expired.

No credential is Google's `UNAUTHENTICATED` (401) with `ErrorInfo` reason `CREDENTIALS_MISSING`; a
credential the instance did not issue, an expired one, an identity token or the string `owner` is
`UNAUTHENTICATED` "Request had invalid authentication credentials." There is **no switch** that
turns this off, as there is none on Google. It is authentication only: which accounts may read
which secret is still IAM's, enforced only under `--iam-enforcement=on` (ADR-0006). The console
reads payloads in process and is unaffected; Cloud Run's `secretKeyRef` and secret volumes are
resolved by the instance and unaffected; a pod calling the API sends the token its metadata server
gives it, its own account's (#3388), as on Google; `cloudburrow terraform` signs in with the fixture when a module reads a
payload; `gcloud-setup`'s configuration now sends gcloud's credential (credentials were disabled
before).

What this does not protect against, stated so nobody believes otherwise: the metadata server
still mints a token to any caller that can reach it (any local process, any pod), as a GCE metadata
server does to anything on the VM, and the token, the ADC key file and gcloud's credential sit in
the state directory and the gcloud configuration directory, readable by any process running as the
same macOS user, exactly like `~/.config/gcloud`. The guard stops a caller that holds nothing: a
browser page's `fetch`, a stray `curl`, a process of another user that cannot reach the metadata
server's token.

**Amendment (#3388, 2026-12-23): the metadata server mints no token to this machine.** Until
then the metadata server minted the instance owner's access token for any caller that sent
`Metadata-Flavor: Google`: any local process, any other macOS user over loopback, and any pod
through `cloudburrow-host`, and with it a caller read every secret's payload. On Google the
metadata server answers only on its VM, or to the pods of its node, and names that VM's or that
pod's service account. CloudBurrow now matches that, with a per-instance secret as the boundary
(a peer's uid cannot be used: Docker Desktop delivers every pod's and container's connection
from 127.0.0.1, indistinguishable from a local process's):

- **The metadata key.** Each instance has `metadata-key` in its state directory (32 random bytes,
  `0600`, made at the first `up`, beside the ADC fixture's key, which already lets its reader sign as
  the instance's account). Nothing outside the state directory can derive what it keys.
- **A caller on this machine** (any local process, another user's, a container, a pod dialling
  `cloudburrow-host` directly) is still served the metadata values, the project, the email and the
  rest, but a token or identity token request is `403` naming application default credentials.
  Applications on this machine authenticate as Google's guidance for a developer machine says,
  with ADC: `cloudburrow env` sets `GOOGLE_APPLICATION_CREDENTIALS` to the fixture, whose
  assertion the instance's token endpoint exchanges; `gcloud-setup`, Terraform and the console
  already authenticate without the metadata server. IAM Credentials for the owner's own account
  (`generateAccessToken`, `signJwt`, … of the fixture's account or `-`) now needs the owner's own
  credential as its bearer (401 without one, 403 for another account's), or it would mint the
  owner's token to anyone.
- **A pod** reaches `169.254.169.254` / `metadata.google.internal` through a relay on its node (a
  small Perl program under systemd in each kind node, in place of the address translation it had),
  which begins each connection with a PROXY protocol v2 header carrying the pod's address and the
  node's relay token, an HMAC of the cluster's name under the metadata key, kept in a root-only
  file on the node, never in a pod. A connection whose header does not verify is closed. The pod is
  answered as its own account: a Cloud Run revision's service account (the pod's address looked up
  in the instance's cluster), and for any other pod, the project's Compute Engine default service
  account, as a GKE node's pods without Workload Identity are; never the instance's.
- **A workload's account host** (`cloudburrow-sa-<label>`, #1388) is now an HMAC of the email
  under the metadata key, so only a workload the instance gave it to holds it. The labels of earlier
  releases, an unkeyed hash anyone could compute, are no longer answered as a host. A revision that
  carries one is not changed (a revision is immutable, here as on Cloud Run): `up` points its alias
  Service at `metadata.google.internal`, the node relay also listens on the metadata port, and the
  old label is answered only for a pod the relay names whose spec carries it. An upgrade needs no
  redeploy, and makes no new revision.

- **A Vertex AI Workbench instance's metadata server** (internal/nbruntime, #3398) is one per
  running instance, on the host's loopback, reached by its notebook through the instance's relay
  container. It follows the same design: the relay begins each connection with a PROXY protocol v2
  header (the notebook's address on the instance's `--internal` network, and a token made at the
  instance's start and given to the relay container alone), and every other connection is closed
  unanswered. It names and mints the instance's service account (or the Compute Engine default
  one), as on a Workbench VM, and never the instance owner's account. A Colab Enterprise runtime
  with end-user credentials has one of the same design (#3413), naming and minting its runtime
  user alone. It has one only when the owner's own credential (or, with IAM enforcement on, the
  runtime user) assigned or started it. The owner's credentials reach a notebook's code in one case
  alone, the one Google has: the console user's own notebooks. These are a runtime whose user is the
  instance's local user (the owner), assigned and started by the owner's credential, and BigQuery
  Studio's console notebooks. Code reaches either only from the console session or from a template
  the owner made. Executions run as their service account or execution user. Dataform notebook
  actions run as their service account or the Dataform service agent.

What this does not protect against: a process running as the same macOS user can read the state
directory, the metadata key and the ADC key with it, as it can read `~/.config/gcloud`; a pod given
the node's network or privileges (`hostNetwork`, `privileged`) can read its node's relay token; a
workload's container can pass its account host on to another. The boundary is the macOS user, as
for every other credential on the machine.

**Secrets are encrypted at rest in etcd (#3385).** Every `up` configures the kube-apiserver with
an `EncryptionConfiguration` whose first provider is `secretbox` (XSalsa20-Poly1305), keyed by
`etcd-encryption-key` in the instance's state directory (32 random bytes, `0600`, made at the first
`up`), and then rewrites every Secret etcd still holds in plain form (an existing cluster's, from an
earlier release), so each stored value carries the `k8s:enc:secretbox:v1:` prefix. The key is
handed to the node on stdin, never on a command line, and the configuration file on the node is
`0600`. This guards against reading etcd's files or a copied node, not against anyone who can use
the cluster's API, which serves Secrets decrypted, as Kubernetes does.

*Amended by #3399 (decided 2026-12-23):* **OAuth consent needs the user's signed-in browser.**
Google Auth Platform's authorization endpoint, on the metadata server, showed its consent screen
to any caller, and the screen's per-request token was in the page, so any local process (or pod,
or other account on the machine) could fetch the page, post Allow and exchange the code for a
token, with no user involved. Google shows the consent screen only to the browser signed in to
the user's account. The endpoint now requires a sign-in session: an HttpOnly cookie set only by a
one-time link that `cloudburrow signin` mints through the admin API, so only the holder of the
admin token can sign a browser in. The consent screen is shown only to a signed-in browser; Allow
is accepted only from the session that was shown it, as that page's own form submission (`Origin`
naming the page, fetch metadata when sent), and anything else is 403 `access_denied`. This is the
second exception to "no authentication", and like the admin token it puts the boundary at the
state directory: a process running as the developer that reads it can sign in, as it can read
the ADC key and `~/.config/gcloud`.

*Amended by #3392 (decided 2026-12-23):* **The console needs the user's signed-in browser.** The
console answered credential material (a secret's payload, a service account key, an API key's
string, a Redis AUTH string, an HMAC secret, a Firestore user's password) to any local caller that
was not a cross-site browser, because `sameOriginOnly` refuses only requests a browser marks as
another site's; `curl` sends no such marks. Google serves its console only to a signed-in browser.
The console now does the same for every page and every `/api/` call, not only the credential ones
(as Google does, and so the terminal and every other page's data are covered too): it needs the
instance's browser session, the one #3399 introduced for the consent screen, from one store, so
one sign-in serves both. Only the holder of the admin token can sign a browser in, through a
one-time link that `up` prints and `cloudburrow console` opens; without the session a page is a
sign-in page naming the command and `/api/` is 401. The boundary is the state directory again, as
for the admin token; cookies are per host, not per port, so a web server on the same loopback host
name that the browser visits receives the cookie, which the console and the documentation say.

**Never load application default credentials.** The compatibility harness (issue #10)
additionally refuses non-local endpoints, so a misconfigured test cannot reach real GCP.

*Amended by #3413 (the maintainer's decision, 2026-12-24), superseding "perform no
authentication" for service APIs:* **every service API call needs a credential the instance
issued**, as every Google API needs one, and a call without one, or with one the instance did not
issue, is Google's 401 `UNAUTHENTICATED` (`CREDENTIALS_MISSING` naming the service and method when
there is none; "Request had invalid authentication credentials" otherwise; the older `errors[]`
envelope, `required` or `authError`, on Compute Engine, BigQuery and Cloud Storage), with
`WWW-Authenticate: Bearer realm="https://accounts.google.com/"`. There is no flag to turn it off.
A credential the instance issued is an access token its token endpoint or metadata server minted
(`up`'s own account, a service account's, a pod's or VM's account through the metadata server)
or a JWT self-signed by a key the instance holds (`metadata.Credentials.BearerAccount`, #3385).

One check, `internal/apiauth`, sits in front of every port: HTTP middleware inside the Host and
Origin checks, and gRPC interceptors. On the host the instance's credentials are the verifier; the
fronts in the cluster (Cloud Storage, Pub/Sub, Bigtable, BigQuery, and the call front of Spanner,
Firestore and Datastore) ask the host's `credentials:check` on the Resource Manager port and keep
its answer briefly. The upstream emulators listen on their pod's loopback alone (#1114), so a
front is the only way in. `--iam-enforcement` stays the authorization layer on top: with it off, an
authenticated caller is served as before.

What stays without a credential is what Google serves without one: health, readiness and metrics;
the token endpoint, STS, OAuth and the metadata server's own paths (#3388); public keys and
certificates; CORS preflights; the questions the fronts ask the host (which carry the credential
they judge); signed URLs and POST policies; the anonymous caller (`allUsers`) where a policy grants
it: a public object or website bucket, a public Artifact Registry repository, and an
unauthenticated Cloud Run or Functions invoke; a Firebase client SDK's documents call, which
Security Rules govern. The wire protocols (Cloud SQL, AlloyDB, Memorystore, Firestore with
MongoDB compatibility, Managed Kafka) authenticate as Google's do.

The instance's own callers present the instance's credential: the console's in-process clients,
controllers and executors the owner's token (#3402), minted again at half its life; a front's calls
of other services its pod's token from the metadata server, as a service agent's on Google. Neither
is ever sent to a URL a user chose (a task's or a push subscription's endpoint, a workflow's
`http` step). Clients outside the instance use `cloudburrow env` (its credentials file) or gcloud as
`cloudburrow gcloud-setup` configures it. The official SDKs' emulator modes
(`*_EMULATOR_HOST`) send no credential, so an application using one must attach the instance's
token itself (docs/credentials.md).

The console's terminal acts as the console's user (#3413), as Cloud Shell acts as the signed-in
user ("grants your environment temporary credentials", "This authorization lasts the lifetime of
your Cloud Shell session": https://docs.cloud.google.com/shell/docs/auth). The terminal is opened
only from the signed-in console session, the owner's, so each shell gets a credential of its own
when it opens: an `authorized_user` whose refresh token the instance makes for that shell alone,
written over `kubectl exec`'s stdin to a 0600 file in a 0700 directory in the pod, with a gcloud
configuration of the shell's own beside it, named only by that shell's
`GOOGLE_APPLICATION_CREDENTIALS` and `CLOUDSDK_CONFIG`. The
instance's token endpoint, reached through `cloudburrow-host`, exchanges it for the owner's access
tokens of 10 minutes, refreshed by gcloud and the client libraries as a long session goes on; the
refresh token lasts at most 12 hours. When the shell closes, the instance drops the refresh token,
revokes every access token minted with it, and removes the file. Nothing of it is in the pod's
environment, its spec or a Secret, and the pod's metadata server still mints only the pod's own
account, never the owner's (#3388): a process in the pod that is not the shell has that account,
not the user's.

## Consequences

**CloudBurrow cannot test authorization, and must say so.** Anything depending on IAM, ACLs,
service-account identity, or signed-URL verification has to be tested elsewhere. This is a
real capability gap, stated in the non-goals rather than papered over.

**Container execution widens exposure beyond loopback by necessity.** Containers cannot reach
the host's loopback interface as the host, so enabling Cloud Run requires binding an address
reachable from the container network. This is the one case where the default posture is
relaxed without a user flag, so it is announced at startup when it happens.

**Admin separation is what makes the relaxation tolerable.** Reset and seed destroy data. By
keeping them on a loopback-only control port, an application container — the least trusted
thing in the system, and the most likely to be running third-party code — can reach the
service APIs it needs and cannot reach the endpoint that wipes state.

**The non-loopback flag is genuinely dangerous** and documented as such: an unauthenticated
service with a writable data directory and Docker access, reachable from a shared network, is
a straightforward path to code execution on the developer's machine.
