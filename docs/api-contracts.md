# API contracts

The contract is the **published API definition**, never another emulator's observed
behaviour. A divergence from another emulator is not automatically our bug; a divergence from
an official client always is.

## Reuse applies to code generation too

Google publishes maintained, generated Go packages for these APIs. CloudBurrow **consumes
them** rather than running `protoc` itself.

That is the same reuse-first rule as everywhere else (ADR-0005), and it removes a whole
category of work: no generation pipeline, no pinned plugin versions, no generated code in the
tree to keep separate from handwritten code, and no regeneration step that could produce a
dirty diff. Pinning is handled by `go.mod` and `go.sum`, which `go mod verify` and CI already
check.

The trade-off is real and worth stating: we cannot regenerate against an arbitrary
`googleapis` revision without waiting for Google to publish it. For an emulator tracking
released APIs, that is the right side of the trade.

## Surfaces

| Service | Role | Source | Go package | REST surface |
|---|---|---|---|---|
| `google.cloud.tasks.v2` | **Implement** | googleapis @ pinned commit | `cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb` | Handwritten, from the proto's `google.api.http` annotations |
| `google.cloud.run.v2` | **Adapt** | googleapis @ pinned commit | `cloud.google.com/go/run/apiv2/runpb` | Handwritten; translated to Knative Serving resources |
| `google.pubsub.v1` | Upstream | Google Pub/Sub emulator 0.8.35 | `pubsub/v2/apiv1/pubsubpb` (tests only) | Not served by CloudBurrow |
| Cloud Storage JSON API v1 | **Implement** | the storage v1 discovery document (`internal/service/storage/storage-api.json`) | `cloud.google.com/go/storage` (tests only) | Handwritten, from the discovery document's method table (#485) |

**Pub/Sub needs no server surface.** It is served by the upstream emulator; generating a server
for it would imply CloudBurrow answers those calls, which it does not. Cloud Storage did too
until CloudBurrow built its own server (#485, #519).

Cloud Storage is deliberately the **JSON API v1**, not `google.storage.v2`: the JSON API is
what official clients use by default, and it is discovery-based rather than proto-defined. The
gRPC API is served too (#1321), from the JSON API's handlers; its proto is the Go client's copy,
vendored as `internal/service/storage/storagev2pb` (`tools/genstoragev2pb`).

## Pinning

`googleapis` publishes **no release tags**, so an explicit commit is pinned rather than a
branch — a branch would be exactly the mutable reference ADR-0005 forbids. The commit is
recorded in `dependencies.json` and as `apicontract.GoogleapisCommit`, and a test fails if it
is ever set to `master`, `main`, `HEAD` or `latest`, or is not a 40-character SHA.

Generated packages are pinned by `go.mod`/`go.sum`. `go mod verify` runs in CI.

## Drift detection

`internal/apicontract` holds compile-time references to **every type the Cloud Tasks
implementation and the Cloud Run adapter are built on**. If an upgrade removes or renames one,
the build fails there — loudly, at the contract boundary — instead of somewhere subtle at
runtime.

Tests additionally confirm the types are genuine protobuf messages that round-trip and carry
the expected descriptors (`google.cloud.tasks.v2.Task`, `google.cloud.run.v2.Service`), so a
hand-rolled struct that merely looked similar could not pass.

## Tracking upstream

`make deps-check` reports newer upstream releases. It answers **only** "what is the latest
version?" — never "is that version compatible?". Those are different claims, and conflating
them is how a lock set stops meaning anything.

The tool therefore **never edits `dependencies.json`**. A version enters the lock set through
a reviewed pull request that moves the pin, and that pull request's CI is what tests it. A
scheduled workflow runs the same check daily and writes the result to the job summary; it is
discovery only and runs no suite against a candidate.

Every component is reported with exactly one status: **candidate** (a newer GitHub release
exists), **current**, **skipped** with a reason, or **unreachable**. Only components sourced
from a `https://github.com/<owner>/<repo>` URL are discovered. The rest are skipped: those
that record a `skipDiscovery` reason show it, and any that do not are listed with depcheck's
own note naming the feed it cannot read (`TestNonGitHubComponentWithoutSkipDiscoveryIsReported`,
`TestEveryInventoryComponentIsReported`). The `gcr-tag-list` and `gcloud-component-snapshot`
feeds are not read, so every entry that declares one carries a `skipDiscovery` reason
(`TestUnreadFeedsDeclareSkipDiscovery`).

A component with `pinnedFiles` (updateFeed `google-package-index`: Google's guest agent, whose
`google-compute-engine-*-stable` repositories list only the newest version) is checked against
its repositories instead: each pinned file's URL must still answer, and each index (an apt
`Packages` file or a yum `repomd.xml`) must list the pinned version. A file no longer served is
a fifth status, **withdrawn**, which fails the run (exit 3, with a GitHub error annotation),
because a VM image build can no longer install that pin (#2254); an index that lists only another
version makes the component a candidate (`TestPinnedFiles*`).

Two behaviours worth knowing, both added after the first run produced false positives:

- **Versions compare without a leading `v`.** An inventory entry of `1.56.1` and a tag of
  `v1.56.1` are the same release; reporting that as an update trains a reader to ignore the
  output.
- **A component whose version does not track its source repository's tags must say so.**
  `kubernetesNodeImage` records a Kubernetes version, not the kind release that publishes it,
  so it carries an explicit `skipDiscovery` reason. A component is never silently excluded
  from the report.

**An unreachable upstream is reported and exits non-zero**, never treated as "no update
available" — silence would look like currency.

## Cloud Storage upload and download protocols

The JSON API's transfer protocols are not covered by proto annotations and need explicit
attention:

- **Resumable upload** — session URLs and chunk offsets. The default path for large objects
  in most clients. Verified for 8 MiB in 256 KiB chunks; **interruption and resume are not
  yet covered**.
- **Ranged download** — range requests and partial content. Verified byte-exact.
- **Advertised URLs** — the client *follows* the `mediaLink` the server returns, so the
  backend must advertise an address the caller can reach. See
  [the 2026-09-20 stand-up, §5.2](https://github.com/cloudburrow/cloudburrow/blob/15762298ef4e164275ce769e87d5823649aa0758/docs/local-verification.md#52-one-advertised-address-cannot-serve-both-host-and-cluster).
