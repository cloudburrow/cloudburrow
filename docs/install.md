# Installing CloudBurrow

> **Current release: [the latest](https://github.com/cloudburrow/cloudburrow/releases/latest).**
> A new release goes out every one to two days ([docs/ci.md](ci.md#releasing)).
> Install it with Homebrew or the install script below, or [build from source](#build-and-run).

## Install a release

Every release has one archive per platform (darwin and linux, arm64 and amd64), a
`checksums.txt` listing them all, and a **GitHub build attestation** for each archive and for the
checksum list. The attestation proves an archive was built by this repository's release workflow.
A checksum served beside the archive proves only that the two agree.

**Only a commit main's full CI run has passed is released.** The release workflow's first job,
`require-ci-green`, looks up the tagged commit's own push run of CI on `main` and stops the release
before anything is built unless that run passed in full, the compatibility shards and the
integration suite included (#1898). A pull request's `ci-green` is not enough: pull-request CI runs
the fast jobs only. If the run is still in progress, the job waits for it, checking once a minute
for up to two hours; a commit with no such run, or none that passed, fails at once with an error
naming the SHA. Releases are made every one to two days from the newest such commit
([Releasing](ci.md#releasing)).

**A release is latest only once it has passed its smoke test.** The workflow publishes it as a
prerelease, then its `smoke` job installs it the way a user would on Linux and macOS (the
installer with `--version`, verifying the checksum and attestation, then `version`, `doctor`, and
on macOS the Homebrew formula with `brew test` and `brew audit --strict`). Only when smoke passes
on every OS does `promote` mark it a full release and latest, and only then does `tap` push the
formula to `cloudburrow/homebrew-tap`. Until then the install script without `--version`, and the
action's default `version: latest`, still install the previous release: both follow GitHub's
`/releases/latest`, which skips prereleases. `test/install/release_gate_test.go` fails if any of
these edges is removed.

### A release failed its smoke test

The release is left a prerelease, nothing is marked latest, and the tap is not updated. Read the
failed `smoke` job's log for the step that failed, then:

1. **Withdraw the release.** Either keep it a prerelease and say so at the top of its notes
   (`gh release edit vX.Y.Z -R cloudburrow/cloudburrow --notes-file <file>`), or delete it:
   `gh release delete vX.Y.Z -R cloudburrow/cloudburrow --yes`. Keep the tag either way (leave
   out `--cleanup-tag`): a version once published is never reused. If it was marked latest by
   hand, mark the previous release latest again: `gh release edit vPREVIOUS -R cloudburrow/cloudburrow --latest`.
2. **Revert the tap, if it was updated** (only if the formula was pushed by hand, or the release
   was promoted by hand). In a clone of `cloudburrow/homebrew-tap`, `git revert` the commit named
   `cloudburrow vX.Y.Z` and push, so `brew upgrade` goes back to the previous formula.
3. **Cut a patch.** Fix the cause on `main`, add a `## [X.Y.Z+1]` section to CHANGELOG.md that
   names what was wrong with vX.Y.Z, and tag `vX.Y.Z+1`. The new release goes through the same
   gate.

**Homebrew** (macOS and Linux):

```sh
brew install cloudburrow/tap/cloudburrow
cloudburrow version
```

**Install script.** It detects your OS and architecture, verifies the SHA-256 against
`checksums.txt`, and verifies the attestation too when the GitHub CLI (`gh`) is installed. It
installs to `~/.local/bin`, or to `<dir>/bin` with `--prefix <dir>`. **It refuses to install an
archive whose checksum does not match, or that has no entry in `checksums.txt`.** On a Mac with
Apple silicon it also installs the archive's Apple GPU (Metal) runner for Gemma generation to
`~/.local/libexec/cloudburrow/litert-lm` (`<dir>/libexec/cloudburrow/litert-lm`), the layout
Homebrew uses and where the CLI looks by default, so no variable is needed.

```sh
curl -fsSL https://raw.githubusercontent.com/cloudburrow/cloudburrow/main/scripts/install.sh | sh
# a specific release (any tag on the releases page), elsewhere:
curl -fsSL https://raw.githubusercontent.com/cloudburrow/cloudburrow/main/scripts/install.sh | sh -s -- --version vX.Y.Z --prefix /usr/local
```

**Verify a download by hand:**

```sh
sha256sum -c checksums.txt --ignore-missing        # shasum -a 256 -c on macOS
gh attestation verify cloudburrow_vX.Y.Z_darwin_arm64.tar.gz --repo cloudburrow/cloudburrow
```

On macOS, see [Gatekeeper](#gatekeeper) for whether a release's binaries are signed and
notarized, and what to do with one that is not.

## Gatekeeper

**What is signed.** The release workflow signs both macOS binaries (darwin arm64 and amd64)
with a Developer ID Application certificate, with the hardened runtime and a secure timestamp,
and has Apple notarize them, when the Apple signing secrets (listed below) are set. **From
v0.2.0 on, the macOS binaries of this repository's releases are signed and notarized**, as
`Developer ID Application: Wael El Ghazzawi (J4TZ73L264)`. v0.1.0's were not, and a release built
without the secrets is not either; each release's notes say which it is. Only the archives
published by this repository's release workflow are ever signed: a binary you build from source,
or one from a fork's release, is not. The Linux binaries are not signed by Apple's tools; verify
them with the checksum and the attestation.

Signing happens before `checksums.txt`, the Homebrew formula and the build attestations are
computed, so all three describe the signed archives, and `gh attestation verify` covers them as
it covers every other archive.

**How to check a release binary**, after extracting the archive:

```sh
codesign -dv --verbose=2 cloudburrow   # Authority=Developer ID Application: ... (J4TZ73L264), flags=0x10000(runtime), a Timestamp= line
spctl -a -vv -t open --context context:primary-signature cloudburrow   # accepted, source=Notarized Developer ID
gh attestation verify cloudburrow_vX.Y.Z_darwin_arm64.tar.gz --repo cloudburrow/cloudburrow
```

A command-line binary cannot carry a stapled notarization ticket (stapling works only on app
bundles, disk images and installer packages), so the release staples nothing. The first time a
downloaded binary runs, Gatekeeper looks its ticket up online, and `spctl` does the same, so
the first run needs a network connection.

`spctl -a -t exec`, the form for apps, does not apply to a bare command-line binary: on the
signed v0.2.0 binary it answers `rejected (the code is valid but does not seem to be an app)`,
which is not a signing failure. Use the `-t open --context context:primary-signature` form above.
Checked on 2026-11-18 on macOS (darwin/arm64) against v0.2.0's darwin/arm64 archive, downloaded
from the release: `codesign` printed the Developer ID authority, team
J4TZ73L264, the `runtime` flag and a timestamp, and `spctl` printed `accepted` and
`source=Notarized Developer ID`.

**Gatekeeper on a signed release.** Gatekeeper accepts a notarized binary (the `spctl` verdict
above), so a signed release needs neither `xattr` nor the Privacy & Security override. If macOS
blocks one anyway, do not override it: check it with the commands above, and treat a binary that
fails them as tampered with.

**An unsigned binary** (v0.1.0, a release built without the secrets, a fork's release, or your
own `make build`) is not blocked when you build it yourself: a binary compiled on your Mac carries
no quarantine attribute. A downloaded unsigned archive does, and macOS refuses to run it. Verify
it first, with the checksum and `gh attestation verify` above, and only then remove the
quarantine attribute from that one file:

```sh
xattr -d com.apple.quarantine cloudburrow
```

This switches off Gatekeeper's check for that binary, which is exactly the check a tampered
download would be caught by. Do it only for a file you have verified, never as a habit for
anything that fails to open, and prefer the install script or Homebrew, which verify before
installing and download with `curl`, which sets no quarantine attribute.

**For the maintainer.** Signing turns on when all five Apple secrets are set
(`MACOS_CERTIFICATE_P12_BASE64`, `MACOS_CERTIFICATE_PASSWORD`, `NOTARY_KEY_P8_BASE64`,
`NOTARY_KEY_ID`, `NOTARY_ISSUER_ID`). The job fails, rather than silently shipping unsigned
binaries, if only some are. With none set, it passes with a notice and the release publishes
unsigned archives. How to create the certificate and the API key and add them is in
[Release signing setup](release-signing.md). A manual dispatch of the release workflow signs and
notarizes too, without publishing, so signing can be checked before a tag. It is held to the same
CI gate, so dispatch it on a commit CI has passed.

## How the CLI is linked

**All four release CLIs are built with `CGO_ENABLED=0`**: darwin arm64 and amd64, linux arm64
and amd64. The release workflow sets it on the CLI's `go build` and then fails the release unless
`go version -m` on each archive's binary records `CGO_ENABLED=0`
(`TestReleaseCLIBuildSetsCGOEnabled`, `TestReleaseChecksTheCLIsCGOSetting` and
`TestCGOCheckRefusesACgoCLI` in `test/install/release_cgo_test.go`). Check a binary yourself with:

```sh
go version -m cloudburrow | grep CGO_ENABLED     # build	CGO_ENABLED=0
```

Before #714 the setting was left to Go's default, so the linux/amd64 archive, the one native
build on the amd64 runner, was linked against the runner's glibc and the other three were not.

**Linux: no libc requirement.** The Linux binaries are statically linked (`ldd` reports "not a
dynamic executable"), so they need no particular glibc version. Running them on a musl
distribution such as Alpine has not been tested. A CLI you build yourself with `make build` or
`go build` uses Go's default, which on Linux with a C compiler is `CGO_ENABLED=1`.

**Linux: name resolution.** A `CGO_ENABLED=0` binary uses Go's own resolver: `/etc/hosts`, then
the nameservers in `/etc/resolv.conf`. It does not consult `nsswitch.conf` modules such as
`nss-myhostname` or `nss-resolve`. For `*.cloudburrow.localhost` that means the answer is
whatever the nameserver says. Measured with Go 1.27.1 in the `golang:1.27` image (Debian 13,
glibc, no `systemd-resolved`):

| Resolver in that container | `foo.cloudburrow.localhost` |
|---|---|
| `CGO_ENABLED=0`, nameserver `1.1.1.1` | ❌ `no such host`, after asking `1.1.1.1` |
| `CGO_ENABLED=0`, no network | ❌ the query fails; nothing answers locally |
| `CGO_ENABLED=1` forced onto glibc (`GODEBUG=netdns=cgo`), nameserver `1.1.1.1` | ❌ `no such host` |
| `CGO_ENABLED=0`, Docker Desktop's nameserver | ✅ `127.0.0.1`, because that nameserver answers `.localhost` itself |

So linking with cgo would not have made these names resolve there either; see
[networking.md](networking.md#dns-what-resolves-cloudburrowlocalhost) for the full matrix. On
**macOS** a `CGO_ENABLED=0` binary still asks the system resolver: the same program, built for
darwin/arm64, resolved `foo.cloudburrow.localhost` to `::1` and `127.0.0.1`. The darwin archives
were cross-compiled with `CGO_ENABLED=0` before #714 too, so nothing changed for them.

**What the CLI itself resolves.** The CLI dispatches Cloud Tasks and Cloud Scheduler HTTP
targets from its own process, and a target such as
`http://hello.default.cloudburrow.localhost:9080/` is an ordinary thing to write. For those
requests the CLI dials any name under `.localhost` on `127.0.0.1` without asking a resolver, as
RFC 6761 says, and sends the `Host` header unchanged so the gateway routes by it
(`TestTransportDialsLocalhostNamesOnLoopback` in `internal/localhost`, which also passes in that
container with nameserver `1.1.1.1`). Bare `localhost` and every other name are resolved
normally. Your own programs, `curl` and SDK clients are not affected by this; for them use the
`Host`-header fallback in [networking.md](networking.md#the-fallback-that-always-works).

## Prerequisites

| Tool | Why | Check |
|---|---|---|
| **Docker** | Runs the cluster nodes | `docker info` |
| **kind** v0.33.0 | Creates the cluster | `kind version` |
| **kubectl** | Cluster operations | `kubectl version --client` |
| **Go** | Building from source | `go version` |

Releases are built for macOS and Linux, each on `arm64` and `amd64`. The cluster and SDK suites
run on Linux/amd64 in CI on every merge. On macOS/arm64 (Docker Desktop) they last ran on
2026-09-27, with `make verify-local`: 378 passed and one failed, a stopped Cloud Run instance
that did not come back up, since fixed ([local-verification.md](local-verification.md#2026-09-27-macosarm64-docker-desktop)).
On linux/arm64 a cluster and a Storage and Pub/Sub SDK subset run nightly, green since their first
run on 2026-09-27; nothing has run on darwin/amd64 yet. From the next release, each tag's `smoke` job installs
every archive on a native runner (`ubuntu-latest`, `ubuntu-24.04-arm`, `macos-latest`,
`macos-15-intel`) and runs `version`, `doctor` and the Homebrew formula. Per archive:
[Shipped platforms](status.md#shipped-platforms). Every container engine is listed in
[Container engines](#container-engines).

**Windows is unsupported outside WSL2, and untested inside it.** The CLI does not compile for
Windows (`GOOS=windows go build ./cmd/cloudburrow` fails in `internal/hooks`, `internal/doctor`
and `internal/localai`), and no release has a Windows archive. Under WSL2 the Linux release is
what would run; nobody has verified that it does.

**Resource budget, measured:** the full stack — cluster, Knative, both storage endpoints,
Pub/Sub, 20+ pods — uses about **1.5 GiB** of memory and requests roughly **2.1 CPU**. Knative's
own guidance for a local install is 3 CPU / 3 GB, which this is consistent with. Give Docker
at least 4 CPU and 6 GB.

**Cloud Workstations need their machine type's resources** (#3374). With `--services
workstations`, each running workstation reserves its configuration's machine type in full: an
`e2-standard-4` (the default) takes 4 CPUs (pinned cores) and 16 GB from Docker, beside the
stack's own, and an `e2-standard-8` 8 CPUs and 32 GB. A start the host cannot supply fails as
Google's does when a zone has no capacity (`ZONE_RESOURCE_POOL_EXHAUSTED`); it never runs with
less. The default image, Google's predefined Code OSS, is about 9 GB (linux/amd64; an Apple
silicon Mac runs it through Docker's Rosetta emulation), pulled once and imported into the
instance's nodes, so give Docker the disk for two copies.

`cloudburrow doctor` checks all of this for you — see [Before the first run](#before-the-first-run).

## Container engines

CloudBurrow runs kind through the `docker` CLI, so any daemon that CLI talks to can create the
cluster. What differs between engines is the path from Cloud Run pods back to the CLI-hosted
services (#575): `up` uses `host.docker.internal` when it resolves inside the kind node, and
otherwise binds a relay on the kind network's gateway, which works only where that gateway is an
address on this machine ([networking.md](networking.md#reaching-your-machine-from-a-pod)). Only
the rows marked supported have been run; each names the test or the dated measurement behind it.

| Engine | Status | Evidence, or why not |
|---|---|---|
| Docker Desktop, macOS | **supported** | Measured 2026-09-26 on Docker Desktop 4.92.0, macOS, arm64: a pod in the kind cluster reached the CLI's loopback ports through `host.docker.internal` (#553). Its `docker info`, captured 2026-09-27 (Docker Engine 29.8.0 inside Docker Desktop), is classified by `TestDoctorClassifiesTheEngineFromDockerInfo`. |
| Docker Engine, rootful, Linux | **supported** | `TestAPodReachesTheCLIHostedServices`, in CI's `official SDK compatibility (run)` shard on `ubuntu-latest`: a pod reads a secret and creates a task through the gateway relay. |
| Docker Desktop, Linux | unverified | Never run. It forwards `host.docker.internal` as on macOS, so the relay is not needed; its daemon runs in a VM, so doctor measures disk on the home volume holding the VM disk, not `/var/lib/docker`. |
| Docker Desktop, Windows | unsupported | The CLI does not build for Windows; the Linux release under WSL2 is untested ([Prerequisites](#prerequisites)). |
| colima | unverified | Never run. The daemon is in a VM: pods reach the CLI only if `host.docker.internal` resolves in the kind node, since the kind gateway is a VM address. |
| OrbStack | unverified | Never run. Same as colima. |
| Rancher Desktop | unverified | Never run. Same as colima: its daemon runs in a lima VM. |
| Podman | unsupported | Never run. With Cloud Run enabled the relay's gateway is inside the podman machine or a rootless network namespace, not on this machine. |
| Rootless Docker | unsupported | Never run. The kind gateway is inside rootlesskit's network namespace, not on this machine. |

`cloudburrow doctor` reports the engine it finds as `docker engine`, classified from `docker info`
(`OperatingSystem`, `Name`, `rootless` in `SecurityOptions`, and Podman's `BuildahVersion`). It
warns on every engine that is not supported, and never blocks on one: an unverified engine may
well work. Without Cloud Run nothing is published to pods, so the engine's network does not
matter; start with `--services` without `run` on an engine where the relay cannot work.

When `host.docker.internal` does not resolve and the kind gateway cannot be bound here, `up`
refuses before it binds or applies anything, naming the engine and the workaround, instead of a
bare listen error (`TestClusterHostGatewayNotOnThisHostNamesTheEngine`).

## Build from source

Needs the Go toolchain in the [Prerequisites](#prerequisites) table above; nothing else in these instructions does.

## Build and run

```sh
git clone https://github.com/cloudburrow/cloudburrow.git
cd cloudburrow
make build

./bin/cloudburrow up
```

`make build` embeds CloudBurrow's patched Spanner emulator (#2029): it fetches the build
[`third_party/spanner-emulator/prebuilt.json`](../third_party/spanner-emulator/prebuilt.json) pins
for the Docker server's architecture from this repository's GitHub release, checks its SHA-256, and
writes it to `internal/spannerimage/bin/spanner-emulator-<version>-linux-<arch>.tar.gz`
(`make spanner-emulator`, [`scripts/spanner-emulator-ensure.sh`](../scripts/spanner-emulator-ensure.sh),
#2392). The download needs [`gh`](https://cli.github.com/) signed in to GitHub, `jq` and `tar`; the
archive is about 50 MB and is fetched once. When it cannot be fetched, `make build` fails and prints
the command to run:

```sh
sh scripts/spanner-emulator-fetch.sh -arch arm64 -repo cloudburrow/cloudburrow   # or -arch amd64
```

`make build SPANNER_EMULATOR=optional` builds without it on purpose: that CLI's `up` runs Google's
stock emulator image and says so (see [The Spanner emulator is stock](#the-spanner-emulator-is-stock)).
`SPANNER_ARCH=amd64` fetches another architecture's build. In GitHub Actions the default is
`optional`, since the workflows put the archive in place themselves or run without it.

### The Spanner emulator is stock

Google's stock Spanner emulator returns a GQL `RETURN ... ORDER BY` out of order, refuses
`PROPERTY_EXISTS`, `COUNT` of a group variable and `ANY CHEAPEST`, and has none of CloudBurrow's
other emulator patches (PostgreSQL placements and roles, placement routing, graphs in named
schemas), so those fail with the emulator's own errors. A CLI runs it only when it embeds no
patched build for the node's architecture: a plain `go build` or `go install`, or `make build
SPANNER_EMULATOR=optional`. It is never silent (#2392):

- `up` warns, naming the missing archive and the fetch command, in its output and again after its
  startup summary; `up --detach` prints the warning on the terminal that waited for it.
- `cloudburrow status` lists the emulator builds under `emulators`: `spanner  STOCK (Google's
  gcr.io/cloud-spanner-emulator/emulator@sha256:…)`, with why and the fetch command, or `patched
  1.5.58-cb.<hash>`. `status --format json` has the same in `emulators` (`"build": "stock"` or
  `"patched"`).
- The console's Instance page (`/instance`) has an **Emulator builds** card that says the same.
- `cloudburrow doctor`'s `embedded spanner` row warns (it does not block).

To fix it, run the fetch command above in the checkout, rebuild, and restart the instance
(`cloudburrow stop`, then `up`), or install a release, which always embeds both architectures.

## Before the first run

```sh
./bin/cloudburrow doctor
```

It changes nothing and exits non-zero only when something will actually stop `up`:

```
  ok      docker                   /usr/local/bin/docker
  ok      kind                     /opt/homebrew/bin/kind (v0.33.0)
  ok      kubectl                  /usr/local/bin/kubectl
  ok      docker daemon            29.8.0 (Docker Desktop)
  ok      docker engine            Docker Desktop (in a VM)
  ok      docker memory            39.1 GiB
  ok      docker cpus              16
  ok      disk space               24.2 GiB free on /Users/wael (the host volume backing
                                   the Docker Desktop VM disk, not the VM filesystem)
  ok      port control             127.0.0.1:9000 is free
  ...
All checks passed.
```

It takes the same flags as `up`, so the ports it checks are the ports `up` would bind: the control,
metadata, console, Resource Manager and ingress ports always, each enabled service's, and the local
generation endpoint's when a model is configured. `up` runs the same port check before it creates a
cluster, and refuses with this report when one is taken.

Its `embedded storage` row says which Linux builds of the Cloud Storage server this CLI embeds and
whether one is for the node's architecture (the Docker daemon's). A CLI from a plain `go build` or
`go install` embeds none, so with Cloud Storage enabled the row fails, and `up` refuses the same way
before it creates a cluster (#686). `make build` and releases embed both `linux/amd64` and
`linux/arm64`. Its `embedded bigquery` row says the same of the BigQuery emulator, which CloudBurrow
builds from goccy/bigquery-emulator's source with patches (#1061,
[third_party/bigquery-emulator](../third_party/bigquery-emulator/PROVENANCE.md)): with BigQuery
enabled and no build for the node, the row fails and `up` refuses before it creates a cluster; `make
build` (or `make bigquery-binaries` before `go build`) and releases embed both architectures. The
two emulator builds make a CLI about 86 MB larger (compressed; 44.1 MB for linux/amd64 and 41.7 MB
for linux/arm64, dependencies.json `bigqueryEmulator.measured`). Its `embedded spanner` row says
whether the CLI embeds CloudBurrow's patched Spanner emulator for the node (#2392); without one it
warns rather than fails, because `up` then runs Google's stock emulator, and names the fetch command
([The Spanner emulator is stock](#the-spanner-emulator-is-stock)).

| Level | Meaning |
|---|---|
| `ok` | Passed. |
| `warn` | Will probably work. An untested kind release, or disk below the 20 GiB margin. |
| `FAIL` | `up` will not succeed. Missing binary, stopped daemon, too little memory or CPU, taken port, no embedded storage server or BigQuery emulator for the node. **Exit code 1.** |
| `unknown` | Could not be measured. Deliberately not `ok` — an unanswerable question is not a passing answer. Does not block. |

Only `FAIL` blocks. Each non-`ok` line is followed by what to do about it.

**Disk space on macOS** is measured on the host volume backing the Docker VM
disk, not inside the VM — the VM's own filesystem is not visible from the host. The line
says which one it measured rather than presenting an unlabelled number.

CloudBurrow **never prunes Docker on your behalf**, so a low-disk warning tells you to free
space rather than doing it for you.

It also reports, one line each, whether the hosts a first `up` downloads from answer —
`reach registry docker.io`, `reach registry gcr.io`, `reach registry ghcr.io` and
`reach github.com`, each `reachable`, `unreachable` (a warning, with the error) or `unknown` — and
an `offline cache` line saying whether `cloudburrow prefetch` has stored everything `up` needs.
None of these blocks: a complete cache makes the network unnecessary.

First start pulls the Kubernetes node image and installs Knative, so expect a few minutes.
Later starts reuse the cluster. Without network access, see
[Offline and air-gapped use](#offline-and-air-gapped-use).

`up` prints everything you need:

```
cloudburrow "cloudburrow"
  control:    http://127.0.0.1:9000  (health: /healthz, readiness: /readyz)
  admin:      http://127.0.0.1:9000/admin/{reset,seed,events,state,faults}  (loopback only; Authorization: Bearer from ~/.cloudburrow/cloudburrow/admin-token)
  cluster:    cloudburrow (kind, Kubernetes v1.36.4)
  kubeconfig: ~/.cloudburrow/cloudburrow/kubeconfig

  endpoints:
    pubsub   host 127.0.0.1:9002   in-cluster pubsub.cloudburrow.svc.cluster.local:8085
    storage  host 127.0.0.1:9001   in-cluster storage.cloudburrow.svc.cluster.local:4443

  configure official SDKs on this machine:
    export PUBSUB_EMULATOR_HOST=127.0.0.1:9002
    export STORAGE_EMULATOR_HOST=http://127.0.0.1:9001
```

## Connecting your application

**Cloud Storage and Pub/Sub** are redirected by environment variable:

```sh
export STORAGE_EMULATOR_HOST=http://127.0.0.1:9001   # the scheme matters, see below
export PUBSUB_EMULATOR_HOST=127.0.0.1:9002           # no scheme
```

**Cloud Tasks and Cloud Run have no emulator environment variable** in any official client.
They need an explicit endpoint in code:

```go
c, err := cloudtasks.NewClient(ctx,
    option.WithEndpoint("127.0.0.1:9003"),
    option.WithoutAuthentication(),
    option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
    withToken) // withToken: the instance's token on each call, credentials.md#go-clients (#3413)
```

That is a real limitation of redirecting Google SDKs locally, not something CloudBurrow can
work around.

### Pointing gcloud, Terraform and the SDKs at it

```sh
eval "$(./bin/cloudburrow env)"
```

Without this, Google's libraries find your **real** credentials and reach the network. See
[credentials.md](credentials.md). Services no client library reads a variable for, such as
Cloud Tasks, Secret Manager and Cloud Run v2, get a `CLOUDBURROW_*_ENDPOINT` to build a client
from (`CLOUDBURROW_TASKS_ENDPOINT`, `CLOUDBURROW_RUN_ENDPOINT` and the others); see
[credentials.md](credentials.md#cloud-run-v2-from-code).

### Cloud Run service URLs

A deployed service is served through the cluster ingress, published on `127.0.0.1:9080`:

```sh
curl http://hello.default.cloudburrow.localhost:9080/
```

The port is fixed when the cluster is created (`--port-ingress`), and `up` says so when a
cluster predates it. See [networking.md](networking.md), including which resolvers actually
resolve `*.cloudburrow.localhost` — **Go binaries built with `CGO_ENABLED=0` do not**.

### Two addresses, and they are not interchangeable

Code on **your machine** uses `127.0.0.1:<port>`. Code running **inside the cluster** must use
the in-cluster address — a pod's loopback is the pod itself. `up` prints both.

Cloud Storage is one server for both: in the cluster it is `storage.<namespace>.svc.cluster.local:4443`,
and it builds each response's links from the address the client used (#514).

### The storage scheme

`STORAGE_EMULATOR_HOST` must include `http://`. The Go client prepends a scheme when it is
absent, but the Python client uses the value verbatim — so the form with a scheme is the one
that works for both.

## Optional emulators

Firestore, Datastore, Bigtable and Spanner are available and **off by default**:

```sh
cloudburrow up --services storage,pubsub,firestore,spanner
```

Each is a Google-published emulator with an official environment variable, printed by `up`:

```
export FIRESTORE_EMULATOR_HOST=127.0.0.1:...
export DATASTORE_EMULATOR_HOST=127.0.0.1:...
export BIGTABLE_EMULATOR_HOST=127.0.0.1:...
export SPANNER_EMULATOR_HOST=127.0.0.1:...
```

**Bigtable and Spanner are in-memory**: nothing they hold survives a restart, whatever `--mode`
says. **Datastore and Firestore keep their data in persistent mode**, on a volume; in ephemeral
mode they start empty too. See [What survives a restart](#what-survives-a-restart) and
[compatibility.md](compatibility.md#optional-services).

Bigtable, like the others, starts from its pinned image with no network access (#611).

## Commands

| Command | Effect |
|---|---|
| `cloudburrow doctor` | Check workstation prerequisites, changing nothing |
| `cloudburrow diagnose -o bundle.tar.gz` | Collect a redacted diagnostics bundle to attach to a bug report; `-offline` leaves out the registry and GitHub reachability probes |
| `cloudburrow env` | Print the environment that points Google tooling at this instance |
| `cloudburrow up` | Create the environment and run in the foreground; `--detach` returns once it is ready; `--offline` uses only the cache |
| `cloudburrow wait` | Wait for an instance to be ready (exit 0 ready, 1 failed, 2 timed out) |
| `cloudburrow prefetch` | Store what `up` downloads in the state directory, for [offline use](#offline-and-air-gapped-use) |
| `cloudburrow trust` | Trust this directory's `./cloudburrow.json` and hooks, which `up` otherwise refuses ([configuration.md](configuration.md#trust)) |
| `cloudburrow status` | Report the instance, its endpoints and per-service persistence |
| `cloudburrow logs` | Print emulator, component and Cloud Run logs (`--service`, `--follow`) |
| `cloudburrow gcloud-setup` / `gcloud-teardown` | Write, or remove, a gcloud configuration for this instance ([credentials.md](credentials.md)) |
| `cloudburrow terraform -- <args>` | Run terraform (or `--binary tofu`) with the google provider pointed at this instance |
| `cloudburrow node -- <args>` | Run node (or `--binary npm`, `npx`...) with its hard-coded token exchange at `oauth2.googleapis.com` answered by this instance and every other request off the machine refused, for that process alone ([credentials.md](credentials.md#nodes-hard-coded-token-exchange-cloudburrow-node-2040)) |
| `cloudburrow state save\|load <file>` | Save the running instance's state to a file, or load it back |
| `cloudburrow stop` | Stop the cluster, **preserving** state |
| `cloudburrow reset` | Destroy managed state, **keeping** the cluster (through the running `up` when there is one) |
| `cloudburrow seed <file>` | Create the resources in a seed document in the running `up` |
| `cloudburrow events` | Print the running `up`'s recent admin events |
| `cloudburrow console` | Open the running `up`'s console in your browser, signed in: the console is served only to a browser signed in to the instance; `--no-browser` prints the one-time link ([credentials.md](credentials.md#the-console-needs-a-signed-in-browser-3392)) |
| `cloudburrow signin` | Sign your browser in to the running `up`'s OAuth consent screen, which an app's sign-in needs before Allow issues a code ([credentials.md](credentials.md#oauth-consent-needs-a-signed-in-browser-3399)) |
| `cloudburrow delete` | Destroy the cluster |
| `cloudburrow onprem` | List, create (`apply -f site.json`), show and delete the on-premises sites Cloud VPN tunnels reach, each a router and hosts on this machine ([compute.md](compute.md#on-premises-sites)) |
| `cloudburrow cloud` | Run the compute on a VM in your own AWS or Azure account: `connect`, `create`, `status`, `scale`, `start`, `stop`, `delete`, `resources`, `disconnect` ([byoc.md](byoc.md)) |
| `cloudburrow gc` | List, and with `--yes` remove, the Docker images and volumes past CloudBurrow builds left ([configuration.md](configuration.md#docker-images-and-volumes)) |
| `cloudburrow storage-server` | Run the builtin Cloud Storage server alone, without a cluster |
| `cloudburrow version` | Print version information (`--short` for the version alone) |

`cloudburrow help` lists them, and `cloudburrow <command> --help` gives each one's flags.

These are distinct and none implies another.

## Running two environments

Give each a name, and every instance after the first its own block of ports with `--port-base`:

```sh
cloudburrow up --detach                              # the default instance, ports 9000-9090
cloudburrow up --detach --name beta --port-base 9100 # control 9100, ingress 9180, console 9190
eval "$(cloudburrow env --name beta --port-base 9100)"
```

The name gives each its own cluster, namespace, kubeconfig and state; `--port-base` moves every
fixed port, the ingress and console included. Pass both to every command for that instance. If a
port is still taken, `up` names each one before creating a cluster. See
[Running two instances](configuration.md#running-two-instances).

## What survives a restart

What `cloudburrow stop` then `cloudburrow up` (the same `--name` and `--state-dir`) keeps. Every
**Yes** below is a restart probe CI runs in its shard (`PROBE_TESTS` in
`scripts/compat-shards.sh`): the shard's suite leaves the state, CI stops the instance, brings it
up again in persistent mode (the default) and wants the state back, then brings it up with
`--mode ephemeral` and wants it gone. **In `--mode ephemeral` nothing survives**, for every
service.

| Service | Survives `stop`/`up` in persistent mode? | Restart probe |
|---|---|---|
| Cloud Storage | **Yes**: a bucket, a versioned object, an unfinished resumable upload, a notification configuration and a managed folder with its IAM policy | `TestStorageAcrossRestart` |
| Cloud Tasks | **Yes**: a paused queue, still paused, and its task | `TestTasksAcrossRestart` |
| Secret Manager | **Yes**: a secret and its latest version | `TestSecretManagerAcrossRestart` |
| Cloud Scheduler | **Yes**: an enabled and a paused job, with schedule, time zone, target and state | `TestSchedulerAcrossRestart` |
| Cloud KMS | **Yes**: a key, its versions' states (enabled, disabled, scheduled for destruction) and a ciphertext it decrypts | `TestKMSAcrossRestart` |
| Datastore | **Yes**: an entity | `TestDatastoreAcrossRestart` |
| Firestore | **Yes**: documents in the default database and in a named one, which the Admin API still lists | `TestFirestoreAcrossRestart` |
| Workflows | **Yes**: workflows and their revisions, executions with their step entries, and a running execution, which carries on where it was (here one waiting on a callback, the same endpoint after the restart) | `TestWorkflowsAcrossRestart` |
| Memorystore | **Yes**: a key on the default server; a created Redis instance, READY at its own address with the same AUTH string, with its key with RDB persistence and **empty** without (#1911); Redis clusters and Valkey instances with persistence keep their keys, and come back **empty** without it, as on Google | `TestMemorystoreAcrossRestart`, `TestMemorystoreCreatedAcrossRestart`, `TestMemorystoreRDBAcrossRestart`, `TestMemorystoreClustersAcrossRestart` |
| Cloud SQL for PostgreSQL | **Yes**: a table's row | `TestCloudSQLAcrossRestart` |
| Cloud SQL for MySQL | **Yes**: a table's row | `TestCloudSQLMySQLAcrossRestart` |
| Kubernetes Engine's logs | **Yes**: a cluster keeps running, and its in-cluster logging agent ships every line a pod writes while the CLI is stopped once it is back, each once (the entries shipped before the stop are held in Cloud Logging's memory, so they are not) | `TestGKELogsAcrossRestart` |
| Compute Engine's encrypted disks | **Yes**: a running VM with a Cloud KMS disk and a customer-supplied one is restarted with both open again, as after a host event, and its guest reads what it wrote; a VM whose key is not at hand (a Cloud KMS key version disabled or scheduled for destruction, or a customer-supplied key with automatic restart off) is `TERMINATED` and starts once the key is back | `TestComputeReopenAcrossRestart2572` |
| Compute Engine's running VMs | **Yes**: a running VM without encrypted disks keeps its external IP and is reached again over SSH at its new SSH address, through the console's SSH button, and on its port 80 through a forwarding rule, with no host event | `TestComputeTunnelsAcrossRestart2679` |
| **Pub/Sub** | **No**, as `cloudburrow status` says: Google's emulator loses its state on restart even when given `--data-dir`, which we measured | none |
| **Spanner** | **No**: the emulator is in memory, and a restart of it loses a row | none; `TestSpannerStateDoesNotSurviveARestart` restarts the emulator alone |
| **BigQuery** | **No**: the emulator keeps its data in memory, and a restart of it loses a dataset | none; `TestBigQueryEmulatorRestartsPromptly` restarts the emulator alone |
| **Bigtable** | **No**: the emulator is in memory, as Google documents, and is given no volume | none |
| **Cloud Logging** | **Entries, no**: they are held in memory. Its log-based metrics, sinks and exclusions are written to `<state-dir>/<name>/logging` in persistent mode, but no test restarts an instance and reads it back | none |
| Cloud Run | **Yes**, for a worker pool: its instance runs again after the restart, its Cloud Storage volume mounted, and carries on from what it wrote (#2687, which also checks that no pod the restarted node starts reaches for Google's metadata server). Services are Knative objects in the cluster, which `stop` keeps, but no restart probe deploys one | `TestMetadataRedirectAcrossRestart2687` |
| Backup and DR, Resource Manager's projects, the Cloud SQL Admin API's created instances and backups | **Not measured**: written to the state directory in persistent mode, but no restart probe reads them back | none |

A restart of one emulator's container alone, which Kubernetes does when it crashes, is a
different case: several services' fronts keep what their emulator cannot and give it back, such
as Pub/Sub's topics, subscriptions, schemas and snapshots
(`TestPubSubDefinitionsSurviveAnEmulatorRestart`; messages not yet acknowledged are lost), and
Logging remakes a linked dataset BigQuery lost (`TestLoggingLinkedDatasetAcrossRestarts`). That
is not a `stop`/`up`, and the table does not count it.

`cloudburrow status` reports each service's persistence; it names Pub/Sub, Spanner, BigQuery,
Bigtable and Cloud Logging as not kept, whatever `--mode` says.

## Safety

- **Every service API needs a credential the instance issued** (#3413): a call without one, or
  with a token the instance did not mint, is Google's 401, whatever `--iam-enforcement` says.
  `eval "$(cloudburrow env)"` gives client libraries and gcloud the instance's credentials; your
  own Google credentials are never read. What Google serves anonymously (`allUsers` reads, signed
  URLs, unauthenticated invokes, health and token endpoints) stays open
  ([credentials.md](credentials.md)).
- **Loopback by default.** `--allow-remote` (or `CLOUDBURROW_ALLOW_REMOTE=true`) is required to
  bind anything else, and exposes the emulator's anonymous paths, every port's parsing, plus a
  cluster to whoever can reach it. A config file cannot confirm it, and a `./cloudburrow.json` in the working directory cannot
  name a non-loopback address.
- **A repository's config and hooks need your trust.** `up` refuses a discovered
  `./cloudburrow.json` or `.cloudburrow/hooks` scripts until you have read them and run
  `cloudburrow trust` (or `up --trust`); a change asks again. Hooks get a minimal environment, not
  your shell's. See [Trust](configuration.md#trust).
- **Your kubecontext is never changed.** CloudBurrow writes its own kubeconfig.
- **Only its own clusters are touched**, identified by the `cloudburrow` name prefix and
  `cloudburrow.dev/owned` labels.

## Offline and air-gapped use

A first `up` downloads: the kind node image from Docker Hub, each enabled backend's image from
its registry (gcr.io, ghcr.io, Docker Hub), Knative's release YAMLs from GitHub and the images
those YAMLs name from gcr.io and Docker Hub. Later starts reuse the cluster and download nothing,
but a `delete` and `up`, or a new machine, downloads it all again. `cloudburrow prefetch` stores
all of it in the state directory, and `up --offline` then needs none of those hosts (#604).

1. On a machine that can reach the network, with **the same `cloudburrow` binary** and the same
   `--services` you will run offline:

   ```sh
   cloudburrow prefetch --services storage,pubsub,tasks,run,secretmanager,bigtable
   ```

   It prints every artifact it stored and its size. Run it again at any time; what is already
   stored is kept.

2. Copy the state directory (`~/.cloudburrow`, or your `--state-dir`) to the offline machine.
   Only its `cache/` directory is needed; it is shared by every instance in that state directory.

3. On the offline machine, which needs Docker, kind and kubectl as always:

   ```sh
   cloudburrow up --offline --services storage,pubsub,tasks,run,secretmanager,bigtable
   ```

   `up --offline` checks the cache before it creates anything, and when an artifact is missing it
   refuses, naming it and where it was expected. `cloudburrow doctor` reports the same, as an
   `offline cache` line.

**After an upgrade, prefetch again (#3369).** The cache holds the images the release that
prefetched it pins, and a new release often pins some of them at another tag or digest (the
storage server's image it builds, the kind node image, a backend's). So an offline instance must
run `cloudburrow prefetch` again with the new release, with the same flags as before, before its
next `up --offline` (where the machine cannot reach the network, run it on one that can and copy
the state directory over again, as in steps 1 and 2). What is already stored at the new pins is
kept. Until then `up --offline` refuses, and when the cache holds the missing image's repository at
another tag, the refusal and `doctor`'s `offline cache` line name that tag and say that another
CloudBurrow version prefetched it.

Without `--offline`, `up` still prefers what is cached and downloads only what is not.

The nodes pull through a mirror the instance runs on the machine (#2754). Each kind node's
containerd, the instance's cluster's and every Kubernetes Engine cluster's, sends its pulls from
Docker Hub, registry.k8s.io, ghcr.io, gcr.io (gke.gcr.io too), quay.io, mcr.microsoft.com and nvcr.io there
(`/etc/containerd/certs.d/<registry>/hosts.toml`), and the mirror answers from the cache's image
archives, read in place. So an image a resource asks for later, such as a Cloud SQL version's
server stored with `prefetch --on-demand`, comes from the cache, and one prefetched while the
instance runs is found on its first pull. With `--offline`, or `--local-image-pulls` (which an
egress-blocked test harness sets), the mirror is the nodes' only registry: a pull of an image the
cache lacks fails at once, and the instance's log names it `UNPREFETCHED` with the `prefetch` to
run. Without either, a miss goes on to the registry. An image published for one platform only
(MySQL 5.7's and 5.6's servers, XtraBackup 2.4: linux/amd64) is kept under that platform's
directory on any host, and the mirror serves it there by its pinned digest, the way a node asks
for it; a tag is answered only from the archives of the nodes' own platform (#2696).

The cache's images are kept per architecture, under `cache/images/linux-<arch>/`, for the
architecture of the Docker that `prefetch` ran against (#2641). One state directory can hold the
images for both amd64 and arm64. `up` uses only those for its own Docker's architecture, and
`up --offline` refuses an image the cache holds only for another architecture, naming it. So
prefetch against a Docker of the offline machine's architecture. A cache written before this
change is migrated in place: each archive is moved under the platform its image names.

For an instance whose compute is a remote host ([docs/remote-compute.md](remote-compute.md)),
`prefetch` with the same `--compute` runs against the host's Docker. It stores the images for
the host's architecture here, and leaves the kind node image and the images the CLI builds loaded
on the host, so the host pulls nothing during `up` (#2641).

BigQuery ML's imported TensorFlow models (`CREATE MODEL ... OPTIONS (MODEL_TYPE='TENSORFLOW')`)
are converted by an image of Google's TensorFlow (2.3 GB). The first such `CREATE MODEL` builds it
into the host's Docker, which needs the network, so the first import can take as long as the
build (a minute or more). `prefetch` builds it only when asked, with `--tensorflow-converter`, on
the machine that will run the instance: the image stays in that machine's Docker and is not copied
with the cache.

What `prefetch` stores in `<state dir>/cache`, and how:

- **Images `up` gives Docker** — the kind node image, the builtin Cloud Storage server's image,
  which this CLI builds from the storage server it embeds on a digest-pinned distroless base, and
  with BigQuery the emulator's image, which it builds the same way from the emulator it embeds
  (#1061) — are saved with `docker save`. `up` loads them with `docker load` when Docker does not have them.
- **Images the cluster runs** — each backend's, and Knative's — are pulled by a throwaway kind node
  (`cloudburrow-prefetch-<random>`, deleted afterwards) and exported by its containerd, the runtime
  that imports them at `up`. Docker is not used for these: `docker save` wrote the Spanner
  emulator's image with no layers and exited 0 (Docker 29.8.0, measured), so every archive is also
  checked against its own manifest before it is kept. `up` imports each into the node before
  anything that runs it is applied.
- **Knative's YAMLs** are kept only when they match the sha256 CloudBurrow pins, and are checked
  against it again every time `up` applies them.
- **The console terminal's image** (#781), Google's Cloud SDK image with kubectl, is stored like
  the cluster's other images, and it is **large: 1033 MB compressed, 3836 MB unpacked** (its
  linux/arm64 layer sizes and `docker image inspect`, dependencies.json
  `consoleTerminal.cloudSdkImage.measured`). It is **optional** (#824): `up --offline` starts
  without it and the terminal drawer then says the image cannot be pulled. When it is cached,
  `up` imports it into the node **in the background** once the instance is ready, rather than
  before anything starts, and a terminal opened meanwhile waits for the import instead of pulling.
  Without the cache the cluster pulls it from gcr.io the first time the terminal is opened; the
  drawer shows the pull under way, with the time since the kubelet started it, and waits for as
  long as the pull runs (at about 1 MB/s inside a kind node that is a quarter of an hour).
  `up` does not pull it in the background when it is not cached: that would cost every `up` the
  download whether or not the terminal is opened. Tested by
  `TestTheTerminalImageIsPrefetchedAndOptional`, `TestOfflinePlanIncludesTheTerminalImage` and
  `TestTerminalWaitsForTheBackgroundImport`.

- **Images a resource runs** (#2695). With `managedkafka`, Apache Kafka's image (the pinned
  `apache/kafka`) that every cluster's brokers run: `up` imports it into the node before anything
  starts, as a backend's, and the first Managed Kafka Connect cluster, whose workers' image is
  built on the host from it and from the connector plugins prefetch also stores, loads it into
  Docker from the cache when Docker lacks it. With `memorystore`, the server image of every Redis
  and Valkey version and of each line's previous maintenance release: optional, imported in the
  background once the instance is ready, or first by the server that runs one.

- **Images a resource asks for** (#2696), in groups that `--on-demand=GROUP,...` chooses. Each
  is optional: `up --offline` starts without it, and `up` imports none of them as it starts. A
  node image goes into the instance's nodes just before the resource that runs it is applied (a
  Cloud SQL instance of that version, its pooler, a Model Garden deployment), so its pods never
  ask a registry. Any other pull of a cached image, such as a Kubernetes Engine node's kube-proxy,
  is imported into the node asked to pull it as it is asked: the pod waits in `ImagePullBackOff`
  for a few seconds, then starts. A Docker image is loaded when what runs it is made.

  | Group | Stored by default | With | What |
  |---|---|---|---|
  | `postgres` | yes | `cloudsql`, `alloydb` or `datamigration` | every PostgreSQL databaseVersion and maintenance release but the default's, and the managed connection pooler (PgBouncer); about 2 GB |
  | `mysql` | yes | `cloudsql-mysql` or `datamigration` | every MySQL databaseVersion but the default's, and XtraBackup 2.4 and 8.0 for the physical sync; about 1.5 GB. MySQL 5.7's and 5.6's servers and XtraBackup 2.4 are published for linux/amd64 only: the cache keeps them under `images/linux-amd64/` on any host, and an arm64 node runs them through Docker Desktop's x86-64 emulation (Rosetta or QEMU), as it does when it pulls them |
  | `gke` | yes | `gke` | the previous Kubernetes version's kind node image (loaded into Docker when a cluster, a pool or a node is made at that version) and kubeadm's kube-proxy, CoreDNS and pause of both versions; under 1 GB |
  | `dataflow` | yes | `dataflow` | Docker's: Beam's Flink job server and its Python, Java (11, 17, 21) and Go SDK harnesses, loaded when a job first runs one; about 5 GB |
  | `dataform` | yes | `dataform` | Docker's: the Node.js image Dataform core compiles a repository in, loaded on the first compilation |
  | `compute` | yes | `compute` | Docker's: each public image's VM container (Debian 12, Ubuntu 24.04, Rocky Linux 9), which prefetch builds from the pinned base with packages from the distribution's mirrors, as `up` otherwise does on the first VM; loaded when a VM first boots from it |
  | `buildpacks` | no | `run` | Docker's: Google's buildpacks builders (general and PHP functions), their run images and the lifecycle, all pinned by digest, and the registry a source build publishes to; loaded when a source build first runs, so it pulls no image. It also stores the language runtimes Google's builder installs during a build, at the version it picks when the source names none: Node.js 22, Python 3.13, PHP 8.4, Ruby 3.4, Java 21 (Canonical's OpenJDK), the .NET 8 SDK and the ASP.NET Core 8 runtime (8.0.0, which a `net8.0` project's build installs exactly, and the newest 8.0), nginx and Google's pid1 (which a PHP app's build installs to serve it), and Go 1.27, which prefetch builds into a runtime image from Docker's official golang image, pinned (about 2.5 GB in all). It also builds a download mirror image (`cloudburrow-buildpacks-mirror`, nginx pinned by digest, about 30 MB) holding the files Ruby and PHP builds fetch from fixed URLs, each pinned by sha256: RubyGems 3.3.15, Bundler 2.6.9 and Rack 3.2.8 from rubygems.org, Composer 2.2.24 and its installer, and the PHP Functions Framework's 7 locked packages; offline, a Ruby or PHP build runs it beside the build, resolves those hosts to it and trusts a CA made for that build alone. These are linux/amd64 images, as the builder is, and the cache keeps them under `images/linux-amd64/` on any host. Offline, a build installs its runtime from its own registry (the builder's `GOOGLE_TPC_HOSTNAME` setting) and resolves no outside name. A source that pins another runtime version, or whose build downloads dependencies (npm, PyPI, Maven, Go modules, NuGet), still needs the network: vendor them |
  | `dataproc` | no | `dataproc` | Docker's: every runtime's and image version's Spark image, the optional components' (Hive, Trino, Flink, ZooKeeper, Solr, Zeppelin, the DOCKER component's daemon) and Ranger's MySQL; the images Dataproc builds (each image version's node and Jupyter images, each runtime's kernel image, the Ranger Admin image), built; and its downloads, into the state directory (the BigQuery and Cloud Storage connectors, Spark Connect servers, the image versions' Python builds, Apache Pig, IPython, every table format's jars); over 10 GB compressed, about 70 GB of disk while it is stored. `--dataproc-versions=2.2,...` stores only those runtime and image versions' Spark images, built images and downloads, with every optional component's (#2759); under `up --offline` a batch, session or cluster of a version the cache lacks fails with `FAILED_PRECONDITION` and a message naming what is missing (#2913) |
  | `modelgarden` | no | always | Model Garden's engines for the nodes' architecture: Text Embeddings Inference, llama.cpp's server, vLLM's CPU build, and the Python image the PyTorch runtimes start from; several GB (the model weights are not stored: a deployment still downloads them) |
  | `gpu` | no | always | for a node with NVIDIA GPUs (bring your own cloud): NVIDIA's device plugin and the engines' CUDA builds (Text Embeddings Inference's on amd64 only); tens of GB |

  `--on-demand=all` stores every group, `--on-demand=default,modelgarden` adds one to the
  default, and `--on-demand=none` stores none. Prefetch says which groups of the enabled services
  it left out. An on-demand image it cannot store (a registry's rate limit, or no build for the
  platform) is left out, named on one line (`not storing the on-demand <image>: <why>`), and the
  rest of the plan is still stored; a later prefetch tries it again.

  Google-provided Dataflow templates are built with Maven from DataflowTemplates' sources (GitHub)
  and libraries (Maven Central) on a template's first launch. `prefetch
  --dataflow-templates=MODULE,...` (or `all`) builds them ahead into the state directory, so they
  launch offline; `up --offline` refuses a template that is not built, naming the flag, rather
  than wait on downloads. For the YAML templates' modules (`python`, Yaml_Template's, and `yaml`)
  it also builds their launchers and stages every Beam expansion service a pipeline's Java
  transforms may need, from Maven Central.

  An on-demand image prefetch cannot get (a registry's rate limit) is reported and left out
  rather than failing the prefetch; a node image the throwaway node cannot pull is pulled by
  Docker, which may be signed in, and stored from its archive. Run prefetch again to fill gaps.

  Each image prefetch pulls or builds into Docker is removed from Docker, by its image ID, once its
  archive is in the cache (#2759), so the machine holds it once rather than unpacked in Docker's
  image store as well: `up` loads it from the cache when it needs it (the node and storage images as
  it starts, an on-demand one when a resource asks). An image whose ID Docker held before prefetch
  started is never removed, even when a pull comes back to it, and nor is one a container uses or
  that another name points at. The instance's reference tag a build made during the prefetch
  (`cloudburrow.local/ref/<name>:<image ID>`) is removed with its image, that exact tag only, when
  it was not there before the prefetch and the image has no other name. `--keep-images` keeps them all, as does a prefetch for a remote
  compute host (`--compute`), whose Docker is meant to hold them.

  The BuildKit cache Dataproc's image builds make (some 10 GB) is removed when they end, however
  they end (#2913): only the records that were not in Docker's build cache when they started and
  that descend from the images they build from (the Spark images, the Ranger Admin image's Maven
  base, the node images they build) or from their own Dockerfile steps, the new unnamed layers below
  those (BuildKit names no "pulled from" record for a base Docker's image store already holds) unless
  another build stands on them too, the files their `ADD`s fetched, and their own
  `cloudburrow-ranger-*` cache mounts, each by `docker buildx prune --all --force --filter id=<record
  ID>`. No other build's cache is touched. A few small records nothing ties to those builds (each
  build's context, under 100 MB in all) stay until Docker trims its build cache.

  An image `up` loads into Docker from the cache is recorded by its ID in the instance directory
  (`loaded-images.json`), with whether Docker held that ID before the load (#2913). `stop` and
  `delete` remove those IDs that Docker did not hold before, never an image by its name, and keep
  one a container uses, another instance references, another running instance's nodes hold, or
  that was tagged since the load; a kept one stays recorded for the next `stop` or `delete`. The
  IDs Docker held are written before each load, so after an `up` that died mid-load a later
  `delete` still removes only what that load added.
  `TestEveryOnDemandImageIsPrefetched2695` and `TestEveryRuntimeImagePinIsPrefetchedOrListed2695`
  keep the list.

  Each group was run from a cache `prefetch` wrote, by `up --offline` behind
  `scripts/kind-egress-block.sh` started without its own image cache, and the block's check then
  had no `GOOGLE` or `UNPREFETCHED` line. These compat tests passed there
  (`TestEveryOnDemandGroupHasAnOfflineRun2696` keeps the table whole):

  | Group | Run offline by |
  |---|---|
  | `postgres` | `TestCloudSQLDatabaseVersions` (`POSTGRES_9_6`, `10`, `14`, `16`, `18`) |
  | `mysql` | `TestCloudSQLDatabaseVersions` (`MYSQL_8_0`), `TestCloudSQLMySQL56` (5.6, and the upgrade to 5.7), `TestCloudSQLExternalMySQLPhysical` (XtraBackup 8.0), `TestCloudSQLExternalMySQL57Physical` and `TestCloudSQLPhysicalBackupsMySQL57_2667` (XtraBackup 2.4) |
  | `gke` | `TestGKEUpgradeMasterThenNodePool` |
  | `dataflow` | `TestPythonDataflowWordCount`, `TestDataflowProvidedWordCount` and `TestDataflowProvidedGCSTextToBigQuery` (classic templates `prefetch --dataflow-templates=v1` built), `TestGcloudDataflowYAMLRun` (Yaml_Template, `=python`), `TestDataflowProvidedGCSToBigQueryYaml` and `TestDataflowProvidedPubSubToPubSubYaml` (the YAML templates, `=yaml`; with `run`, whose registry the launchers are published to) |
  | `dataform` | `TestDataformCompileAndInvoke` |
  | `compute` | `TestComputeVMFromEachPublicImage2759` |
  | `buildpacks` | `TestFunctionsSubmitBuildRuntimes2696` (Go, Node.js, Python), `TestFunctionsSubmitBuildRuntimesMore2759` (Java, Ruby, PHP, .NET), `TestFunctionsSubmitBuildPHPFunction2775` |
  | `dataproc` | not yet: #2759 (the group needs about 140 GB free to run) |
  | `modelgarden` | not yet: #2760 |
  | `gpu` | not yet: #2760 (needs a node with NVIDIA GPUs) |

- **Vulnerability scanning** (#1912), only with `--vulnerability-scanning` (which needs `run`):
  Google's OSV-Scanner v2.7.1 for this machine (about 56 MB, from its GitHub release) and the OSV
  database snapshot it scans against (`osv-scanner/`), each checked against the SHA-256 in
  dependencies.json (`scanning`). The whole snapshot is **about 1.19 GB**: Ubuntu 820 MB, npm
  222 MB, Debian 82 MB, PyPI 38 MB, Go 13 MB, Maven 10.5 MB, Alpine 9.3 MB;
  `--vulnerability-scanning=Alpine,Go` fetches only the ecosystems named. Without it an image push
  to a repository with scanning on records a `DISCOVERY` occurrence `FINISHED_FAILED`, saying the
  scanner is not prefetched. The scanner runs with `--offline`, so a scan makes no calls off the
  machine.

  **Where it comes from (#1917).** The snapshot is pinned to object generations of OSV's bucket,
  which keeps old generations for only about a week. So each CloudBurrow release carries its own
  copy as release assets: the four scanner binaries (`osv-scanner-v2.7.1-<os>_<arch>`) and the
  pinned archives of Alpine, Debian, Go, Maven, npm and PyPI (`osv-db-<ecosystem>-<sha256
  prefix>.zip`), with `osv-mirror-SHA256SUMS` and `osv-mirror-NOTICE.txt`. Prefetch tries, in
  order, this CLI's own release, the latest release (the same names hold the same bytes, so it
  serves whenever its pins are this CLI's), then upstream (OSV-Scanner's GitHub release, OSV's
  bucket). Every file is checked against the SHA-256 pinned in this CLI whichever source serves it,
  so the mirror is trusted no more than upstream. `CLOUDBURROW_OSV_MIRROR` replaces the two
  release sources with your own comma-separated download bases (a copy of a release's
  `osv-*` assets on an internal server, for example), or `none` for upstream only.

  **Ubuntu is not mirrored.** Its archive alone is 820 MB, more than twice the six mirrored
  ecosystems together (about 375 MB); mirroring it would make every release (one every one to
  two days) about 1.4 GB of assets instead of about 600 MB. Ubuntu comes from OSV's bucket only:
  `--vulnerability-scanning` with no list fetches it while OSV still serves its pinned generation
  and otherwise goes on without it, with a warning; `--vulnerability-scanning=Ubuntu` fails
  instead. A CloudBurrow less than about a week
  old always gets it.

Every image is the reference CloudBurrow pins by digest, or the one a checksummed Knative YAML
names, with one exception: Kourier's YAML names its Envoy gateway by tag,
`docker.io/envoyproxy/envoy:v1.37-latest`. Prefetch stores what that tag resolved to when it ran,
and `prefetch` marks the line.

Sizes, **measured** by `cloudburrow prefetch` on linux/arm64 (Docker Desktop 29.8.0 on macOS),
the size of each archive in the cache. linux/amd64 sizes were not measured and will differ.

| Artifact | Needed for | Size |
|---|---|---|
| `kindest/node:v1.36.4@sha256:099e0493…` | every instance | 335.4 MiB |
| `dev.local/cloudburrow-storage:<hash>` (built by this CLI) | Cloud Storage; BigQuery, whose front runs from it (#902) | 7.1 MiB |
| `gcr.io/google.com/cloudsdktool/google-cloud-cli@sha256:3294e8a5…` | Pub/Sub, Firestore, Datastore, Bigtable | 350.7 MiB |
| `serving-crds.yaml`, `serving-core.yaml` (Knative Serving `knative-v1.23.0`) | Cloud Run | 0.4 MiB, 0.5 MiB |
| `kourier.yaml` (net-kourier `knative-v1.23.0`) | Cloud Run | 24.8 KiB |
| Knative `queue`, `activator`, `autoscaler`, `controller`, `webhook` images | Cloud Run | 10.5, 18.2, 18.4, 20.9, 18.1 MiB |
| Knative `kourier` image | Cloud Run | 20.2 MiB |
| `docker.io/envoyproxy/envoy:v1.37-latest` (by tag; see above) | Cloud Run | 61.9 MiB |
| `gcr.io/cloud-spanner-emulator/emulator@sha256:c6f3402f…` | Spanner | 57.9 MiB |
| `postgres:17-alpine@sha256:b0f9560a…` | Cloud SQL (PostgreSQL) | 109.7 MiB |
| `mysql:8.4@sha256:0744ee5e…` | Cloud SQL for MySQL | 222.9 MiB |
| `dev.local/cloudburrow-bigquery:<hash>` (built by this CLI, #1061) | BigQuery | not measured as an archive; the linux/arm64 image is 263 MB (`docker images`) |
| `valkey/valkey:8.1-alpine@sha256:081c2f5c…` | Memorystore | 17.1 MiB |
| `gcr.io/google.com/cloudsdktool/google-cloud-cli@sha256:2b156513…` | the console terminal (optional) | 984.8 MiB (measured by `prefetch --services memorystore`, 2026-10-17) |

The default services plus Bigtable are 13 artifacts, **862.3 MiB**; every service is 18,
1356.3 MiB. Those totals were measured before the terminal image was added to the cache, and
leave it out; the every-service total also counts the 86.3 MiB archive of upstream's BigQuery
image, which since #1061 is not pulled, in place of the image this CLI builds. Cloud Tasks, Secret Manager, Cloud KMS, Cloud Scheduler, Cloud Logging and Resource
Manager run in the CLI and need nothing.

What this is tested to do, and what it is not:

- **Tested:** `TestPrefetchThenUpOfflineWithNoEgress` (build tag `integration`, run with
  `CLOUDBURROW_TEST_OFFLINE=1`; CI runs it nightly and on demand in
  `.github/workflows/offline.yml`, and the run fails if it does not pass) prefetches, creates the
  cluster, cuts the node's outbound network with iptables inside the node, and
  `up --offline --detach` for the default services plus Bigtable reaches ready with no image
  pulled by the kubelet. Unit tests prove `up --offline` refuses before creating anything when an artifact is
  missing, and that with a complete cache it runs no `docker pull`, no pull inside the node, and
  no download.
- **Tested on amd64, nightly:** offline.yml's `functions` job prefetches storage and Cloud Run
  with `--on-demand=buildpacks`, starts `up --offline` behind the kind egress block, and builds,
  deploys and calls a Go, a Node.js and a Python source on amd64 nodes
  (`TestFunctionsSubmitBuildRuntimes2696`). The run fails on any attempt to reach Google from the
  nodes, on any image a node asks for that the cache lacks, and on any Docker pull from off the
  machine after `up` starts (#2759). A Node.js app with a `start` script is started by Google's
  buildpack with `npm run start`, as on Google Cloud, and npm's update check then looks up
  registry.npmjs.org; offline that lookup fails, harmlessly. The nightly job's Node.js source has
  no start script, so the buildpack runs `node index.js`.
- **Not tested:** a machine with no network at all. The test cuts the node's network, not the
  Docker daemon's or the CLI's; that those make no request is shown by the unit tests, not by a
  network that refuses them. A Docker network created with `--internal` could not be used: kind's
  node entrypoint needs the network's gateway and the node exits at start (kind v0.33.0).
- **Docker's containerd image store** is what this was measured with (Docker Desktop 29.8.0).
  Docker's classic image store was not tested. If a loaded image cannot then be found by its
  pinned reference, `up` stops and says so rather than pulling it.
- **Not covered:** the local AI runtime image (`--local-ai-model`), and your own Cloud Run
  images. The buildpacks builder that `gcloud run deploy --source` uses, and the runtimes it
  installs, are prefetch's opt-in `buildpacks` group. An image a Cloud Run service
  names must already be in the cluster, as it must be without `--offline`.
- **Architecture:** prefetch stores the images for its own Docker daemon's architecture. Prefetch
  on a machine of the same architecture as the offline one.

## Upgrading

**The upgrade promise (#1605, #1807, #2624, #3368).** State written by the two releases before
this one loads in it: for the release after `v1.0.4`, state written by `v1.0.4` and `v1.0.3`. The
Upgrade test workflow checks the latest release and the two before it, today `v1.0.4`, `v1.0.3`
and `v1.0.2`. What is checked: a persistent instance's state
directory and cluster, brought up again by the new `cloudburrow up` with the same `--name` and
`--state-dir`, and a `cloudburrow state save` archive, loaded with the new `cloudburrow state
load`. What that release kept is read back as it was written, with these exceptions:

- **What the older release never kept.** In `v1.0.4`, `v1.0.3`, `v1.0.2`, `v1.0.1`, `v1.0.0` and every
  release since `v0.2.0`, Pub/Sub, Spanner, BigQuery, Bigtable and Cloud Logging's entries are not kept across a
  `stop` (see [What survives a restart](#what-survives-a-restart)): those emulators hold their
  data in memory, so a `stop` loses it in the older release itself, and there is nothing of it to
  upgrade. Pub/Sub's topics and subscriptions are in a `state save` archive and come back from it;
  Spanner's, BigQuery's and Bigtable's data is not in one either. In `v0.1.0`, Firestore was not
  kept. Cloud Run services are Knative objects in the cluster, which `up` keeps; the upgrade test
  deploys one and wants the same revision serving afterwards (#3388), and one with a Cloud Storage
  volume that must still read and write its bucket (#3443). Eventarc and Cloud Build triggers are
  not kept across a `stop` by any release; the subscription a trigger left in an archive serves the
  trigger of the same name again once the archive is loaded. AlloyDB clusters with their rows, Kubernetes Engine clusters with their workloads
  and Compute Engine VMs with their boot disks are seeded and read back (#2624).
- **Cloud Storage on the volume, from before the builtin server (#519)** is migrated by `up`
  (#1606, below): `v0.1.0` kept its buckets in the layout of the server it ran then, which the
  builtin server cannot read. Every bucket keeps its location and storage class and every object
  its bytes, with whatever else that server still reports for it. `v0.1.0`'s own server forgets
  an object's content type and custom metadata once its cluster has been stopped (seen with
  `v0.1.0` alone), and never kept bucket labels, so after a `stop` there are none to migrate. A
  `state save` archive taken while the older instance still runs keeps the objects' metadata.
  `v0.2.0` runs the builtin server, whose volume this release reads as it is, metadata included.
- **Cloud SQL for PostgreSQL's password (#2208, #2271).** Before `v0.8.0` the server `up` runs
  trusted every sign-in, and its `cloudburrow` user had no password. From `v0.8.0` the server
  checks every TCP sign-in by password, as Cloud SQL does, so on the first `up` of the new release
  a user with no password takes the password generated for the instance, which `cloudburrow env`
  exports as `PGPASSWORD`. Your databases, tables and rows are kept, and so is any password a user
  already had, such as one `users.insert` or `users.update` set. Only a client that signs in
  without a password stops working. Run `eval "$(cloudburrow env)"` again, or pass `PGPASSWORD`,
  and it signs in again.
- **What an archive never held.** The archive captures what the older release's `state save`
  listed as captured (the 1.0 releases and every release since `v0.2.0`: Cloud Storage, Cloud
  Tasks, Cloud Scheduler, Secret Manager, projects, Pub/Sub's resources without their messages,
  and Cloud SQL for PostgreSQL; `v0.1.0`: Cloud Storage, Cloud Tasks, Secret Manager, projects and
  Cloud SQL for PostgreSQL); its manifest names the rest and why.

Checked against real instances by `test/upgrade` (`go test -tags upgrade ./test/upgrade/`, which
builds `v1.0.4`, or takes its published binary from `CLOUDBURROW_UPGRADE_OLD_BIN`, seeds every
service through the official clients, stops it, and reads everything back with this release, from
the state directory and from the archive; `CLOUDBURROW_UPGRADE_OLDER=v1.0.1` runs it from
`v1.0.1`, and `v1.0.0`, `v0.15.0`, `v0.14.0`, `v0.2.0` and `v0.1.0` are still listed;
`CLOUDBURROW_UPGRADE_PART=infra` runs its Kubernetes Engine and Compute Engine part), nightly in CI
by the Upgrade test workflow, once from each of `v1.0.4`, `v1.0.3` and `v1.0.2` per part
([CI](ci.md#the-upgrade-test)), for every release's own commit before it is tagged (below), and in every CI run by
`TestStateDirFromV020Loads`, `TestStateArchiveFromV020Loads`, `TestStateDirFromV010Loads`,
`TestStateArchiveFromV010Loads` and `TestEarlierStorageSpoolLoads` against what each release
wrote, kept in `cmd/cloudburrow/testdata/state-v0.2.0` and `state-v0.1.0`. A release that changes a
stored layout reads the earlier one, through a state format migration (below); after each release
`test/upgrade`'s `OlderRelease` and `CIReleases` move forward to it.

The promise covers the two releases before each release: upgrading across more goes through each
release in between, or through `state save` and `state load`.

An instance started with `up --offline` must run `cloudburrow prefetch` again with the new
release, with the same flags as before, before its first `up --offline` after the upgrade: the new
release pins some images at other tags, which the old cache does not hold (#3369; see
[Offline and air-gapped use](#offline-and-air-gapped-use)).

Every release's notes state this policy under "Upgrading": the two published releases before it,
which it upgrades from, the state format it writes, and that a newer format is refused.
`scripts/upgrade-policy.sh` renders that section from the tag's own tree and the repository's
published releases, so it cannot drift from what the release does, and refuses, failing the
release before its tag is pushed and before anything is built (#3378), while either of those two
releases is missing from `test/upgrade`'s `CIReleases`, the releases the Upgrade test workflow
upgrades from (#3368: `v1.0.0` to `v1.0.3` shipped with `CIReleases` still naming `v0.16.0`,
`v0.15.0` and `v0.14.0`).

**A release is made only once the Upgrade test passed for its commit (#3373).** `v1.0.1`, `v1.0.2`
and `v1.0.3` shipped while the nightly Upgrade test was failing, so the promise in their notes was
never checked. Now the release workflow runs the Upgrade test on the exact commit it releases, from
the newest published release and every release in `CIReleases` (so from both releases the notes
promise), every part, and tags and publishes nothing unless every job passed; forcing a release
does not skip it, and a dry run runs it too. A tag pushed by hand is released only when such a run
has passed on its commit ([CI](ci.md#releasing)). The one release with nothing to upgrade from
would be one with no published release before it.

### The state format, and downgrading

**Every state directory records its format (#2624).** `up` writes `state-format.json` in the
instance's state directory (`<state-dir>/<name>`): the format of the directory's layout, the
release that last brought it up, and every migration applied to it. The format changes only when a
release stores something in a way an earlier release cannot read; most releases keep it. `up`
reads the record before it creates or changes anything, and:

| The state directory | What `up` does |
|---|---|
| Is new, or holds no state yet | Records it in this release's format |
| Has no record and holds state: written by `v0.15.0` or earlier (format 0) | **Migrates** it: says `migrating from state format 0 ... to state format 1`, applies each step and records it. From format 0 nothing is rewritten: the layout is read as it is, and the migrations of older layouts run in the services that own them, as below |
| Is in an older format this release migrates | **Migrates** it, one step at a time, rewriting the record after each step, so an interrupted migration resumes where it stopped on the next `up` |
| Is in a format older than any this release migrates | **Refuses**, naming the formats it migrates: bring the directory up once with a release in between, or `state save` it with the older release and `state load` it into a new instance |
| Is in a newer format, written by a newer release | **Refuses**: `downgrading is not supported`, naming the release that wrote it |
| Has a record `up` cannot read | **Refuses** rather than guess at the format |

The record is written only after `up`'s preflight checks (ports, embedded images, the offline
cache) pass, so an `up` refused by one of them leaves the directory as it found it. `up --detach`
makes the same checks in the terminal before it starts the background process.

**Downgrading is not supported.** Run a release at least as new as the one that last brought the
state up. A release that reads the same format can still run it (two releases that differ in no
stored layout), and one that reads only an older format refuses it with the message above.
**`v0.15.0` and earlier cannot tell:** they predate the record, and bring up a directory a newer
release migrated without checking it. Within format 1 that works, but it is not tested and not
promised. To go back to an older release, keep a `cloudburrow state save` archive taken before the
upgrade and load it into a new instance of the older release (another `--name` or `--state-dir`),
which leaves the newer instance as it is. (`cloudburrow delete` destroys the instance's cluster,
and with it the state its volumes hold.)

Install the new release as you installed the first, then run `cloudburrow up` as usual. Every
cluster is stamped with the versions it was built from: a ConfigMap `cloudburrow-stamp` in
`kube-system` records the CLI that last ran `up`, the node image the cluster was created with and
the Knative release last applied. `up` compares them with the new release's pins:

| What changed in the release | What `up` does to an existing cluster |
|---|---|
| The backends (Pub/Sub, storage, the optional emulators) | Re-applies them, as on every `up` |
| The Knative release, and Cloud Run is enabled | Applies the new Serving and Kourier manifests in place, verified by their pinned hashes, then records the new release |
| The node image (the Kubernetes version) | **Refuses to start**, naming both images |

**A node image cannot change in place.** When the pinned one differs from the cluster's, `up`
exits non-zero and says so. Either recreate the cluster, which **destroys it and every piece of
state in it**:

```sh
cloudburrow delete
cloudburrow up
```

or keep the old cluster for now by pinning its image, `--node-image` or `cluster.nodeImage`, to the
one the message names. The same image with and without its digest counts as the same, so a
cluster created before the pin carried a digest is not refused.

**Knative is only upgraded, never downgraded.** A cluster with a newer Knative than the CLI pins,
because an older release ran `up` against it, is refused rather than overwritten; run the newer
release, or `cloudburrow delete`. Knative itself supports upgrading one minor release at a time; a
release that pins a Knative more than one minor ahead of your cluster's may fail to apply, and
then `cloudburrow delete` is the way through.

**A cluster from before the stamp** is handled rather than refused: its node image is read from the
node container, its Knative is treated as unrecorded and the pinned manifests are applied in place,
and both are then stamped. If the node image cannot be read, `up` says it is unknown and goes on.

`cloudburrow status` prints what the cluster is stamped with and what the next `up` will do about a
difference; `status --format json` has it under `cluster.versions`, beside `cluster.pinned`, and a
diagnose bundle carries it in `kubernetes/versions.json`.

**A cluster from before the builtin storage server** (#519, #780). Before #519 a cluster ran a
second Cloud Storage Deployment, `storage-internal`, on the same `storage-data` volume as `storage`.
This release does not manage it, so `up` removes what an earlier release installed and this one no
longer runs: the `storage-internal` Deployment, once its labels show CloudBurrow made it for this
instance (`cloudburrow.dev/owned=true`, `cloudburrow.dev/instance=<name>`), and its Service. `up`
names each one as it goes (`removing deployment storage-internal: ...`) and waits for its pod to stop
before the storage server starts. Left running, it wrote root-owned files into the storage server's
store until the server could not open its own metadata log.

In persistent mode the volume may still hold buckets the earlier server wrote, each a directory
beside a `<bucket>.bucketMetadata` file. **`up` migrates them (#1606).** Before it replaces the
earlier server, while that server still runs on the volume, `up` reads every bucket and object
through its JSON API into `storage-before-519/` in the instance directory, and moves the earlier
server's files aside on the volume, into `earlier-storage-519/`, where they stay until `cloudburrow
delete`. Once the storage server is ready, `up` loads them into it, with the notification
configurations the earlier release kept in `<instance>/storage-notify`, checking each object's
CRC32C, and removes the copy in the instance directory. `up` says so as it goes
(`storage: migrating the buckets of ...`). An `up` interrupted after the copy loads it on the next.

The storage server itself still **refuses to start over** buckets in the earlier layout, naming
them, as it did before the migration; `up` then fails with the server's message in its output.
That happens only when the earlier server's files reach the volume some other way. Either:

- start with empty storage, which **deletes the cluster and every piece of state in it**, those
  buckets included:

  ```sh
  cloudburrow delete
  cloudburrow up
  ```

- or keep the objects: with the release that wrote them, `cloudburrow state save <file>`; then
  `cloudburrow delete`, `cloudburrow up` and `cloudburrow state load <file>`. `delete` also
  removes the volumes of Datastore, Cloud SQL and Memorystore, which the archives of `v0.1.0` and
  `v0.2.0` do not hold except PostgreSQL's databases: dump those first with their own tools. An archive
  from before the builtin server holds its buckets, objects with their metadata, and notification
  configurations as that release wrote them, and this release loads that layout (#1605). Or copy
  them out with a Cloud Storage client and back in.

If the storage server's data directory holds a file or directory it cannot write, it stops at start
and names the path, its owner and mode, and the user it runs as (uid 65532), rather than failing on
the first write and restarting forever. On an upgraded cluster that is what the earlier server left;
`cloudburrow delete` and `cloudburrow up` start clean.

**What accumulates across upgrades.** `up` builds the in-cluster storage image on your Docker
daemon, tagged with a hash of the CLI binary, so every new release (or `make build`) adds a
`dev.local/cloudburrow-storage:<hash>` tag and leaves the old one. They are CloudBurrow's own and
safe to remove when no instance is running: `up` rebuilds the one it needs.

```sh
docker images 'dev.local/cloudburrow-storage' --format '{{.Repository}}:{{.Tag}} {{.CreatedSince}}'
docker images 'dev.local/cloudburrow-storage' -q | xargs -r docker rmi
```

## Uninstalling

Each step removes something the one before leaves behind. Pass each instance the same `--name`
and `--state-dir` it was started with.

1. **Every instance.** Each is a directory under the state directory (`~/.cloudburrow` by
   default) and a kind cluster named `cloudburrow-<name>`:

   ```sh
   ls ~/.cloudburrow                                  # one directory per instance name
   kind get clusters | grep '^cloudburrow-'           # one cluster per instance
   cloudburrow delete --name <name>                   # for each; add --state-dir if you used one
   ```

   `delete` stops the instance, deletes its cluster and removes its state directory.

2. **gcloud configurations**, for each instance you ran `gcloud-setup` for:

   ```sh
   eval "$(cloudburrow gcloud-teardown --name <name>)"
   ```

   or remove the files it wrote, `configurations/config_cloudburrow-*` under gcloud's configuration
   directory (`gcloud info --format='value(config.paths.global_config_dir)'`). Your default
   configuration was never changed.

3. **The binary**, the way you installed it:

   ```sh
   brew uninstall cloudburrow && brew untap cloudburrow/tap   # Homebrew
   rm "$HOME/.local/bin/cloudburrow"                          # install.sh, or <prefix>/bin with --prefix
   rm -r "$HOME/.local/libexec/cloudburrow"                   # install.sh on Apple silicon: the GPU runner
   ```

4. **Host-side state**, including any directory you passed as `--state-dir`. It also holds the
   offline cache `cloudburrow prefetch` wrote (`<state-dir>/cache`):

   ```sh
   rm -rf ~/.cloudburrow
   ```

5. **Images CloudBurrow built or pulled** onto your Docker daemon. `up` builds one
   `dev.local/cloudburrow-storage` tag per CLI build, and `prefetch` and `up --offline` load the
   pinned kind node image. The local AI runtime is `cloudburrow/litert-lm:local` from
   `make litert-lm`, or `ghcr.io/cloudburrow/litert-lm` from a release:

   ```sh
   docker images 'dev.local/cloudburrow-*' -q | xargs -r docker rmi
   docker images 'cloudburrow/litert-lm' -q | xargs -r docker rmi
   docker images 'ghcr.io/cloudburrow/litert-lm' -q | xargs -r docker rmi
   ```

   Remove the `kindest/node` image only if nothing else on the machine uses kind.
