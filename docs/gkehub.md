# GKE Hub API (fleets, `gkehub.googleapis.com`)

CloudBurrow serves the part of the GKE Hub API that Service Directory for GKE needs (#2357
round 5). That part is a fleet's memberships and its `servicedirectory` feature. It is JSON only,
served with `--services gke` on the Kubernetes Engine port under `/gkehub/`, at `v1`, `v1beta`,
`v1alpha` and (memberships only) `v1beta1`. Records are kept in the instance directory's
`gkehub.json` in persistent mode.

- gcloud: `cloudburrow gcloud-setup` writes the `gkehub` override, so `gcloud container fleet
  memberships list` and `gcloud alpha container fleet service-directory enable`, `describe` and
  `disable` reach it.
- Terraform: `cloudburrow terraform` sets `gke_hub2_custom_endpoint`, which
  `google_gke_hub_feature` uses. `gke_hub_custom_endpoint` (`google_gke_hub_membership`) stays
  refused, because a membership is made through Kubernetes Engine here (below).
- Go: use `google.golang.org/api/gkehub/v1` with `option.WithEndpoint("http://<gke>/gkehub/")`.

Per-method status is generated in [coverage/gkehub.md](coverage/gkehub.md).

## Memberships

A membership is a cluster's fleet registration. Create a cluster with `fleet.project` (gcloud
`--fleet-project`, the console's **Register to the fleet of this project**, Terraform's
`google_container_cluster` `fleet` block), or set it later with `desiredFleet`. The cluster then
becomes a membership of that project's fleet:

- It is named after the cluster, in the cluster's region:
  `projects/FLEET/locations/REGION/memberships/CLUSTER`.
- `Cluster.fleet.membership` is
  `//gkehub.googleapis.com/projects/NUMBER/locations/REGION/memberships/CLUSTER`.
- Its `endpoint.gkeCluster.resourceLink` is the cluster's `//container.googleapis.com/` name.
- Its `state.code` is `READY`.

These rules apply to fleet registration:

- Only `membershipType` `LIGHTWEIGHT` or unspecified is accepted.
- A second cluster under the same membership name is refused with `ALREADY_EXISTS`.
- A cluster in one fleet cannot move to another (`FAILED_PRECONDITION`): clear it with
  `desiredFleet{project: ""}` first.
- `desiredFleet` must be the only change of its update.

Memberships are listed and read through the GKE Hub API. Its `create`, `patch`, `delete` and
`generateConnectManifest` answer 501, naming `Cluster.fleet`: clusters outside this instance
cannot be attached.

## Features

Only the `servicedirectory` feature is served, at `locations/global`.

- `create` (with `featureId`), `get`, `list`, `patch` (labels) and `delete` return an operation
  that is already done.
- A second `create` gives `ALREADY_EXISTS`.
- A `spec`, `membershipSpecs`, `fleetDefaultMemberConfig` or `scopeSpecs` gives
  `INVALID_ARGUMENT`, as the feature takes none.
- Any other feature that gcloud knows gives 501, and an unknown ID gives `INVALID_ARGUMENT`.

`membershipStates` reports each member's outcome:

- `OK`.
- `WARNING`: the description names what was left out, such as a policy not named `default` or a
  name Service Directory cannot hold.
- `ERROR`: the cluster could not be read.

In the console, Kubernetes Engine's **Feature Manager** (`/kubernetes/features`) enables, labels and disables the feature, and its page lists the fleet's members with their states.

What the feature does is described in
[servicedirectory.md](servicedirectory.md#service-directory-for-gke).

## IAM

With `up --iam-enforcement=on`, each call checks its `gkehub.*` permission from the roles
catalogue (`roles/gkehub.admin`, `editor` and `viewer`):

- `gkehub.locations.list` and `get`;
- `gkehub.features.list`, `create`, `get`, `update` and `delete`;
- `gkehub.memberships.list` and `get`;
- `gkehub.operations.list` and `get`.

The denial's wording is UNVERIFIED (re-read 2026-12-02: no Google page quotes it).

## Not served

These answer 501 and are listed in [gaps.md](gaps.md#service-directory):

- every other feature;
- the IAM methods of features, memberships and scopes;
- scopes, fleets, namespaces, RBAC role bindings, membership bindings, rollouts and rollout
  sequences;
- an organization's fleets;
- operation `cancel` and `delete`, since every operation is done when it is returned;
- the gRPC transport.
