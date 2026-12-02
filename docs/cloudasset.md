# Cloud Asset Inventory

CloudBurrow serves Cloud Asset Inventory v1 (`cloudasset.googleapis.com`) in the CLI process. #2112 built the IAM policy analysis and saved queries. #2361 built the inventory: listing, history, search, export and feeds. Google publishes no emulator, so it is built to Google's reference. The inventory is read from the instance's own products, not seeded: a bucket you create through Cloud Storage's API is an asset the next time you ask.

It is on the Resource Manager port (`--port-resourcemanager`, default `9007`), JSON only, whatever `--services` selects. `eval "$(cloudburrow env)"` exports `CLOUDBURROW_RESOURCEMANAGER_ENDPOINT`. Use the official client's REST transport:

```go
c, err := asset.NewRESTClient(ctx,
	option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_RESOURCEMANAGER_ENDPOINT")),
	option.WithoutAuthentication())
```

`cloudburrow gcloud-setup` writes the `cloudasset` override, so `gcloud asset` works unchanged. `cloudburrow terraform` sets `cloud_asset_custom_endpoint` for the feed resources. The provider hard-codes the URL of the `google_cloud_asset_search_all_resources` data source, so that data source needs `--intercept-hardcoded`.

## Where assets come from

The inventory has a registry of sources, one per product. Each source reads its product's current state through the product's own server, in process or in the cluster. It returns Google's asset name, asset type and `discoveryName`, plus the resource's v1 representation as `data`, its location, its stored allow policy and its relationships. Resource Manager provides the hierarchy: the organization, folders and projects, with their IAM and organization policies.

Round 1 sources:

| Product | Asset types |
|---|---|
| Resource Manager | `Organization`, `Folder`, `Project`, tag keys and values |
| Compute Engine | `Instance`, `Disk` and every other collection CloudBurrow serves (networks, subnetworks, firewalls, routes, routers, addresses, forwarding rules, load-balancing resources, snapshots, images, instance templates and groups, VPN and interconnect resources) |
| Cloud Storage | `Bucket` |
| Pub/Sub | `Topic`, `Subscription`, `Snapshot`, `Schema` |
| BigQuery | `Dataset`, `Table`, `Routine` (the BigQuery engine's one project) |
| IAM | `ServiceAccount`, `Role` |
| Cloud SQL | `Instance`, `BackupRun` |
| Kubernetes Engine | `Cluster`, `NodePool` |
| Cloud Run | `Service`, `Revision` (Knative v1 representation, as Google's), `Job` |
| Cloud KMS | `KeyRing`, `CryptoKey`, `CryptoKeyVersion`, `ImportJob`, `EkmConnection` |

Relationships: `COMPUTE_INSTANCE_USE_DISK` and `COMPUTE_DISK_USED_BY_INSTANCE`, `PUBSUB_TOPIC_TO_SUBSCRIPTION` and `PUBSUB_SUBSCRIPTION_TO_TOPIC`, and `GKE_CLUSTER_TO_NODE_POOL` and `GKE_NODE_POOL_TO_CLUSTER`. A product that is not running contributes nothing. Every other asset type is listed in [gaps.md](gaps.md#cloud-asset-inventory), tracked by #2366.

## History and feeds

CloudBurrow takes a snapshot of the inventory at each read and, while feeds exist, every 10 seconds (`CLOUDBURROW_ASSET_FEED_INTERVAL`). It compares each snapshot with the last one and writes every change to a journal in the instance's state. History is Google's 35 days of changes:
- `batchGetAssetsHistory` reads it.
- `listAssets` reads it at a past `readTime`.
- The console's change history reads it.

A change that happens and is undone between two snapshots is not seen. Google sees every change.

A feed publishes to a Pub/Sub topic of the instance:
- The first message is a welcome string, as Google documents.
- After that, each change of a matching asset is published as a `TemporalAsset` JSON message with `priorAsset`, `priorAssetState` and `window`.
- A change matches by `assetNames`, `assetTypes` (RE2) and an optional CEL `condition` over `temporal_asset`.
- Feeds live on a project, folder or organization, at most 200 per parent.

## Export

`exportAssets` is a long-running operation. It writes either of these:
- Newline-delimited JSON `Asset`s to a Cloud Storage object of the instance, or to new objects under a `uriPrefix`.
- A BigQuery table of the instance. It supports `force`, `separateTablesPerAssetType` (one table per type, with `resource.data` as columns) and `partitionSpec`.

The destination is checked as Google documents:
- The bucket or dataset must exist.
- The bucket must have no retention policy.
- A `uriPrefix` must not yet hold objects.
- An existing table needs `force`.

## Limits

- `listAssets`: page size 100 by default, 1,000 at most.
- `searchAllResources` and `searchAllIamPolicies`: page size 100 by default, 500 at most.
- A page size above the maximum is clamped, as on Google.
- `batchGetAssetsHistory`: at most 100 names, project parent only.
- `readTime`: 35 days back at most.

## Not served

These methods return 501 with the reason:
- `queryAssets`
- `effectiveIamPolicies:batchGet`
- `analyzeMove`
- the three `analyzeOrgPolicy*` methods

These content types also return 501:
- `ACCESS_POLICY`: Access Context Manager is not served.
- `OS_INVENTORY`: VM Manager is not served.

IAM enforcement does not check `cloudasset.*` permissions.

## Console

IAM & Admin > **Asset Inventory** has Google's three tabs:
- **Overview**: the scope's resources counted by type and by location.
- **Resource**: Google's query syntax, a resource-type filter, and a resource's details with its change history.
- **IAM Policy**: the scope's allow-policy bindings, searched by principal, role or permission.

A scope field changes the project to a folder or the organization.
