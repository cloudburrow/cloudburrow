# Cloud Asset Inventory

CloudBurrow serves Cloud Asset Inventory v1 (`cloudasset.googleapis.com`) in the CLI process. #2112 built the IAM policy analysis and saved queries. #2361 built the inventory: listing, history, search, export and feeds. #2366 added the sources of every other served product, `queryAssets`, `effectiveIamPolicies:batchGet`, `analyzeMove`, the three organization policy analyses, enforcement of the `cloudasset.*` permissions and the console's Assets, Feeds, Export, Query, Effective policies and Move analysis tabs. Google publishes no emulator, so it is built to Google's reference. The inventory is read from the instance's own products, not seeded: a bucket you create through Cloud Storage's API is an asset the next time you ask.

It is on the Resource Manager port (`--port-resourcemanager`, default `9007`), JSON only, whatever `--services` selects. `eval "$(cloudburrow env)"` exports `CLOUDBURROW_RESOURCEMANAGER_ENDPOINT`. Use the official client's REST transport:

```go
c, err := asset.NewRESTClient(ctx,
	option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_RESOURCEMANAGER_ENDPOINT"))) // application default credentials: the fixture after cloudburrow env (#3413)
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
| Kubernetes Engine | `Cluster`, `NodePool`, and each cluster's Kubernetes objects (below) |
| Cloud Run | `Service`, `Revision` (Knative v1 representation, as Google's), `Job` |
| Cloud KMS | `KeyRing`, `CryptoKey`, `CryptoKeyVersion`, `ImportJob`, `EkmConnection` |

Round 2 sources (#2366) read each product through its own REST API at the instance's address for it, so `resource.data` is exactly what that API answers:

| Product | Asset types |
|---|---|
| Secret Manager | `Secret`, `SecretVersion` |
| Cloud Tasks | `Queue` |
| Cloud Scheduler | `Job` |
| Cloud Logging | `LogBucket`, `LogView`, `LogSink`, `LogMetric` |
| Spanner | `Instance`, `Database`, `Backup` |
| Bigtable | `Instance`, `Cluster`, `Table`, `Backup`, `AppProfile` (names under `//bigtable.googleapis.com`, as Google's) |
| Firestore | `Database` |
| Memorystore | `redis.googleapis.com/Instance` and `Cluster`, `memorystore.googleapis.com/Instance` |
| Dataflow | `Job` |
| Dataproc | `Cluster`, `Job`, `AutoscalingPolicy`, `WorkflowTemplate`, `Batch` |
| AlloyDB | `Cluster`, `Instance`, `Backup` |
| Filestore | `Instance`, `Snapshot`, `Backup` |
| Artifact Registry | `Repository`, `DockerImage` |
| Cloud Functions | `Function` (v2) |
| Workflows | `Workflow` |
| Eventarc | `Trigger`, `Channel` |
| Certificate Authority Service | `CaPool`, `CertificateAuthority`, `Certificate`, `CertificateTemplate` |
| App Hub | `Application`, `Service`, `Workload`, `ServiceProjectAttachment` |
| Parameter Manager | `Parameter`, `ParameterVersion` |
| Cloud Build | `BuildTrigger` |
| Cloud Monitoring | `AlertPolicy` |
| Database Migration | `ConnectionProfile`, `MigrationJob` |
| Secure Source Manager | `Instance`, `Repository` |
| Cloud Run | `Execution` (beside round 1's) |
| Cloud KMS | `KeyHandle` (beside round 1's) |
| BigQuery | `Model`, `RowAccessPolicy` (beside round 1's) |

Round 3 sources (#2366):

| Product | Asset types |
|---|---|
| IAM | `ServiceAccountKey`, `WorkloadIdentityPool`, `WorkloadIdentityPoolProvider` (beside round 1's) |
| Resource Manager | `TagBinding`, `Lien` (beside round 1's) |
| Cloud Run | `DomainMapping` (Knative v1 representation) |
| Cloud Logging | `Link`, `SavedQuery`, `RecentQuery`, `Settings` (beside round 2's) |
| Cloud DNS | `ManagedZone`, `Policy` |
| Service Directory | `Namespace`, `Service`, `Endpoint` |
| Compute Engine | `FirewallPolicy`: a project's global and regional network firewall policies, and a folder's or the organization's hierarchical ones |
| Backup and DR | `BackupVault`, `DataSource`, `Backup`, `BackupPlan`, `BackupPlanRevision`, `BackupPlanAssociation`, `DataSourceReference` |
| Developer Connect | `Connection`, `GitRepositoryLink`, `InsightsConfig` |
| Dataform | `Repository`, `Workspace`, `ReleaseConfig`, `WorkflowConfig`, `CompilationResult`, `WorkflowInvocation` (v1beta1), `Folder`, `TeamFolder` (v1) |
| Managed Service for Apache Kafka | `Cluster`, `ConnectCluster` |
| Vertex AI | `BatchPredictionJob`, `CachedContent`, `CustomJob`, `DataLabelingJob`, `Dataset`, `DeploymentResourcePool`, `Endpoint`, `FeatureGroup`, `FeatureOnlineStore`, `Featurestore`, `HyperparameterTuningJob`, `Index`, `IndexEndpoint`, `MetadataStore`, `Model`, `ModelDeploymentMonitoringJob`, `NasJob`, `NotebookExecutionJob`, `NotebookRuntime`, `NotebookRuntimeTemplate`, `PipelineJob`, `ReasoningEngine`, `SpecialistPool`, `Tensorboard`, `TrainingPipeline`, `TuningJob` |

Round 4 sources (#2366):

| Product | Asset types |
|---|---|
| IAM | `WorkforcePool`, `WorkforcePoolProvider`, `WorkforcePoolProviderKey`: an organization's, named `//iam.googleapis.com/locations/global/workforcePools/POOL` (beside round 3's) |
| Cloud DNS | `ResourceRecordSet`, `ResponsePolicy`, `ResponsePolicyRule` (beside round 3's) |
| Backup and DR | `ManagementServer` (beside round 3's) |

Round 5 sources (#2366, names read 2026-12-02 from Google's resource name format page):

| Product | Asset types |
|---|---|
| Certificate Manager | `Certificate`, `CertificateMap`, `CertificateMapEntry`, `DnsAuthorization`, `CertificateIssuanceConfig`, `TrustConfig` |
| Network Security | `AddressGroup` (by project number), `AuthorizationPolicy`, `AuthzPolicy`, `ClientTlsPolicy`, `ServerTlsPolicy`, `TlsInspectionPolicy`, `GatewaySecurityPolicy`, `GatewaySecurityPolicyRule`, `UrlList` |
| Network Services | `Gateway`, `AuthzExtension`, `EndpointPolicy` |
| Serverless VPC Access | `Connector` (by project number) |
| BigQuery sharing (Analytics Hub) | `DataExchange`, `Listing` |
| BigQuery Data Transfer Service | `TransferConfig` (by project number) |
| API Keys | `Key`: named by project ID, though the API names it by number |
| Service Usage | `Service`: each enabled service, by project number |
| Cloud Monitoring | `NotificationChannel`, `Snooze`, `UptimeCheckConfig`, `Dashboard` (by project number) |
| Cloud Build | `WorkerPool` (by project number), and 2nd-gen `Connection` and `Repository` |
| Cloud Run | `WorkerPool` |
| Eventarc | `MessageBus`, `Pipeline`, `Enrollment`, `GoogleApiSource`, `ChannelConnection` |
| Artifact Registry | `Rule` (by project number), `MavenArtifact`, `NpmPackage`, `PythonPackage` |

Every one of them is in `listAssets`, `searchAllResources`, `queryAssets`, export, feeds and history, with its IAM policy where the product has one.

Round 6 sources (#2366, names read 2026-12-02 from Google's resource name format page):

| Product | Asset types |
|---|---|
| Spanner | `InstanceConfig` (the project's own, user-managed configurations only), `InstancePartition` |
| Cloud SQL | `Backup` (a project-level backup, `//cloudsql.googleapis.com/projects/PROJECT_ID/backups/B`) |
| Document AI | `Processor`, `ProcessorVersion` (by project number) |
| Vertex AI Workbench | `notebooks.googleapis.com/Instance` |
| Cloud Build | `Build` (by project number; every location's, from `projects/P/builds`) |
| Storage Transfer Service | `TransferJob` (`projects/PROJECT_NUMBER/transferJobs/J`; a deleted job is left out) |
| Eventarc | `GoogleChannelConfig` (a location's, once it has been set) |
| Network Security | `AddressGroup` of an organization (`organizations/O/locations/L/addressGroups/N`), an asset of the organization |
| GKE Hub | `Membership` (a cluster registered to the fleet), `Feature` |
| Network Connectivity | `Hub`, `Spoke`, `InternalRange`, `PolicyBasedRoute`: their methods answer 501, so the source lists nothing until they are served |

Google keeps Cloud Build's `Build` out of the search APIs, and so does CloudBurrow.

Dataform has no list method for folders or team folders, so their source reads a location's team folders with `teamFolders:search` and its folders through `:queryUserRootContents`, each team folder's `:queryContents` and each folder's `:queryFolderContents`, at any depth. Bigtable's instances and clusters are paged by page token alone (their list methods have no page size), and Dataproc's collections are listed region by region (Dataproc has no `-` region).

Names follow Google's resource name format. Where it names the project by number, so does CloudBurrow: every Cloud Logging type, Cloud Tasks' `Queue`, Service Directory's `Namespace`, Vertex AI's types, and IAM's workload identity pools and providers. Round 2 named Logging's and Cloud Tasks' assets by project ID; round 3 corrected them. Cloud DNS's `ManagedZone` and `Policy` are named by their numeric ID (`projects/ID/managedZones/NUMBER`); its `ResourceRecordSet` is `projects/NUMBER/locations/global/managedZones/ZONE_ID/rrsets/NAME/TYPE` and its `ResponsePolicy` `projects/NUMBER/locations/global/responsePolicies/NAME`, with rules under it (UNVERIFIED, re-read 2026-12-02: Google's page lists these types without their name formats). A hierarchical firewall policy is `//compute.googleapis.com/locations/global/firewallPolicies/ID`, an asset of its folder or organization.

Google's supported asset types page keeps some types out of some APIs, and so does CloudBurrow:
- `Lien`: not in `listAssets`, export (`exportAssets`, `queryAssets`) or feeds. `batchGetAssetsHistory` and the console's change history still have it.
- `TagBinding`, Managed Kafka's `ConnectCluster` and Cloud Build's `Build`: not in `searchAllResources` or `searchAllIamPolicies`.

Vector Search (`vectorsearch.googleapis.com`) has no Cloud Asset Inventory types: its indexes are Vertex AI's `Index` and `IndexEndpoint`. Vertex AI types whose products CloudBurrow does not serve (feature stores, Tensorboard, specialist pools, deployment resource pools, reasoning engines, tuning jobs) and Developer Connect's `InsightsConfig` (UNIMPLEMENTED) have sources that list nothing, as nothing can make one; Vertex AI's `DataLabelingJob` is FAILED_PRECONDITION, as Google has shut data labeling down.

A collection under a location is listed at `locations/-` where the API accepts it, else at each location its `ListLocations` answers, else at each of Google's regions and `global`. BigQuery sharing refuses `locations/-` and has no `ListLocations`, so it is listed at `us`, `eu` and each of Google's regions; the Data Transfer Service answers `locations/-` with nothing, so it is listed at each location its `ListLocations` answers. The sources read their products eight at a time, each for at most 30 seconds.

Relationships: `COMPUTE_INSTANCE_USE_DISK` and `COMPUTE_DISK_USED_BY_INSTANCE`, `PUBSUB_TOPIC_TO_SUBSCRIPTION` and `PUBSUB_SUBSCRIPTION_TO_TOPIC`, and `GKE_CLUSTER_TO_NODE_POOL` and `GKE_NODE_POOL_TO_CLUSTER`. A product that is not running contributes nothing. The asset types still without a source are listed in [gaps.md](gaps.md#cloud-asset-inventory).

## History and feeds

CloudBurrow takes a snapshot of the inventory at each read and, while feeds exist, every 10 seconds (`CLOUDBURROW_ASSET_FEED_INTERVAL`). It compares each snapshot with the last one and writes every change to a journal in the instance's state. History is Google's 35 days of changes:
- `batchGetAssetsHistory` reads it.
- `listAssets` reads it at a past `readTime`.
- The console's change history reads it.

A change that happens and is undone between two snapshots is not seen. Google sees every change.

Updates and deletions are recorded from every source (#2366):
- An update is a change of the asset's content, compared by hash.
- A deletion is recorded when a snapshot that covers the asset's type no longer has it. A request filtered to some asset types covers only those types.
- A source that fails to read its product (an error, a 5xx answer or its 30 seconds running out) covers none of its types, so its assets are not marked deleted.

A feed publishes to a Pub/Sub topic of the instance:
- The first message is a welcome string, as Google documents.
- After that, each change of a matching asset is published as a `TemporalAsset` JSON message with `priorAsset`, `priorAssetState` and `window`.
- A change matches by `assetNames`, `assetTypes` (RE2) and an optional CEL `condition` over `temporal_asset`.
- Feeds live on a project, folder or organization, at most 200 per parent.
- A condition is at most 3,000 characters, as Google documents; a longer one is INVALID_ARGUMENT.
- A RELATIONSHIP feed publishes one message for each relationship of a matching asset that starts (`priorAssetState` `DOES_NOT_EXIST`) or ends (`deleted`, `priorAssetState` `PRESENT`), each with its `relatedAsset`, and the condition is applied to each (UNVERIFIED, re-read 2026-12-02: Google does not document whether a relationship feed message carries one relationship or the asset's whole set).

## Kubernetes objects

Each running Kubernetes Engine cluster's Kubernetes objects are assets too (#2395), under the asset types Google's supported asset types page lists for Google Kubernetes Engine and the names its resource name format page gives them (read 2026-12-02):
- `k8s.io/`: `Namespace`, `Node`, `Pod`, `Service`, `ServiceAccount`, `Secret`, `Endpoints`, `PersistentVolume`, `PersistentVolumeClaim`, `PodTemplate`, `ReplicationController`, `ResourceQuota`.
- `apps.k8s.io/` `DaemonSet`, `Deployment`, `ReplicaSet`, `StatefulSet`; `batch.k8s.io/` `Job`, `CronJob`; `autoscaling.k8s.io/HorizontalPodAutoscaler`; `policy.k8s.io/PodDisruptionBudget`.
- `rbac.authorization.k8s.io/` `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding`; `networking.k8s.io/` `Ingress`, `NetworkPolicy`; `extensions.k8s.io/Ingress`; `storage.k8s.io/StorageClass`; `admissionregistration.k8s.io/` `MutatingWebhookConfiguration`, `ValidatingWebhookConfiguration`.
- `gateway.networking.k8s.io/` `Gateway`, `GatewayClass`, `HTTPRoute`, `ReferenceGrant`, for a cluster that serves the Gateway API's CRDs.

A name is the cluster's followed by `k8s/` and the object's path: `//container.googleapis.com/projects/P/locations/L/clusters/C/k8s/namespaces/NS/apps/deployments/D`, `.../k8s/nodes/N`, `.../k8s/rbac.authorization.k8s.io/clusterroles/R`. `resource.data` is the object the cluster's Kubernetes API returns, `version` its API version, `discoveryName` Kubernetes' OpenAPI name (`io.k8s.api.apps.v1.Deployment`) and `discoveryDocumentUri` Kubernetes' OpenAPI document, as Google's own example record shows them; a namespaced object's parent is its namespace, any other's the cluster.

The source reads a cluster through its own endpoint and client certificate (`masterAuth`), never a kubeconfig on the machine. It never lists a cluster per request: the first request that wants a type starts a watch of that type alone in that cluster, and every request after reads the watch's cache. A cluster's watches stop when it is deleted or has not been read for ten minutes; a cluster that is reconciling keeps its last objects, and one whose objects cannot be read yet fails the listing rather than being recorded as deleted in the history.

Choices Google does not document (UNVERIFIED, re-read 2026-12-02: <https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types>, resource-name-format and Google Security Operations' <https://docs.cloud.google.com/chronicle/docs/ingestion/cloud/context-parsers/gcp-kubernetes-context>):
- `resource.location` is the cluster's location (Google's example record shows none).
- `managedFields` are left out of `data`, and a `Secret`'s `data`, `stringData` and `kubectl.kubernetes.io/last-applied-configuration` annotation too.
- `extensions.k8s.io/Ingress` is each `networking.k8s.io/v1` Ingress again, named `.../extensions/ingresses/I`, since Kubernetes no longer serves the extensions API and Google's `K8S_NAMESPACE_TO_EXTENSIONS_INGRESS` names the type. `extensions.k8s.io/DaemonSet`, whose name format is zonal only, is not reported.
- The Gateway API's `discoveryName` is its OpenAPI name, `io.k8s.networking.gateway.v1.Gateway`.

`k8s.io/Secret` is never found by `searchAllResources`, as Google notes ("Not available in the analysis and search APIs").

## Relationships

The RELATIONSHIP content type (`listAssets`, `exportAssets`, `batchGetAssetsHistory`, feeds) and the search's `relationships` field are read from the instance's real state (#2361):
- Compute Engine: an instance's disks, its instance groups, managed instance groups and target pools; a disk's image or snapshot; the load balancing chain of forwarding rules, target proxies, URL maps, backend services, backend buckets, network endpoint groups and SSL certificates, each way; target instances, target pools and their backup pools, and Classic VPN's gateways and tunnels.
- A Cloud Storage bucket and the backend buckets that serve it, each way.
- Pub/Sub: a topic's subscriptions and a subscription's topic.
- Kubernetes Engine: a cluster's node pools and a node pool's cluster.
- Kubernetes objects (#2395): a cluster's namespaces, nodes, cluster roles and cluster role bindings, each way (`GKE_CLUSTER_TO_K8S_*`, `NAMESPACE_TO_CLUSTER`, `NODE_TO_CLUSTER`, `K8S_AUTHORIZATION_RBAC_CLUSTER_ROLE*_TO_GKE_CLUSTER`); a namespace's Services, Ingresses, Roles and RoleBindings, each way; and a node pool's node and its Compute Engine instance, each way (`NODE_TO_COMPUTE_INSTANCE`, `COMPUTE_INSTANCE_TO_K8S_NODE`). A Kubernetes Engine node's instance (`projects/P/zones/Z/instances/NODE`, on its cluster's network) is a `compute.googleapis.com/Instance` asset.
- Bigtable: an instance's clusters, tables and app profiles, each way.

The catalogue is Google's 96 relationship types. The rules for `relationshipTypes` are the proto's: each type given must be a relationship of the requested asset types, and each requested asset type must be the source of one of them; with none given, every requested asset type must have relationships. A type of the catalogue whose product is not served (App Engine, GKE Hub memberships, Anthos connected clusters) is accepted and lists nothing.

## Search

`searchAllResources` and `searchAllIamPolicies` take Google's query language: `field:value` (word or prefix with `*`), `field=value` (exact), quoted phrases, `(a OR b)` value groups, `AND`, `OR`, `NOT` and `-`, `field:*` (exists), and `createTime`/`updateTime` compared to a date, a date-time or seconds since the epoch. Free text matches every searchable field.
- Resources: the search's fields and Google's `readMask` (its default fields, named fields, or `*` for every field, `versionedResources` among them; `attachedResources` is empty, as no source reads Google's attached resources such as OS inventory). `orderBy` takes `name`, `assetType`, `project`, `displayName`, `description`, `location`, `createTime`, `updateTime`, `state`, `parentFullResourceName` and `parentAssetType`, each `DESC` or not; any other field is INVALID_ARGUMENT.
- Tags: `tags` and the deprecated `tagKeys`, `tagValues` and `tagValueIds` are the resource's own tag bindings; `effectiveTags` adds those it inherits, grouped by the resource each is attached to, nearest first. The `tagKeys`, `tagValues`, `tagValueIds`, `effectiveTagKeys`, `effectiveTagValues` and `effectiveTagValueIds` query fields match them.
- Relationships: the search carries the ten relationship types Google lists for it (`INSTANCE_TO_INSTANCEGROUP`, `COMPUTE_INSTANCE_IS_IN_TARGET_POOL` and the App Engine, managed instance group and Kubernetes ones), returned when `readMask` names `relationships` and matched by `relationships:TYPE` and `relationships.TYPE:value` (UNVERIFIED, re-read 2026-12-02: Google's field reference names the field and its examples, not the full list).
- IAM policies: `policy`, `policy.role.permissions`, `roles`, `memberTypes`, `resource` and free text; `NOT` and `policy=` are INVALID_ARGUMENT, as Google documents. `orderBy` takes `resource`, `assetType` and `project`.
- A page token holds the request's other parameters; a token given with a different query, asset types, order or read mask is INVALID_ARGUMENT (UNVERIFIED, re-read 2026-12-02: Google documents that they must be identical, not the error's wording). The page size may change between pages.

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
- `batchGetAssetsHistory`: at most 100 names, a project or organization parent.
- `readTime`: 35 days back at most.

## Query

`queryAssets` (`POST {parent}:queryAssets`) runs GoogleSQL on the instance's BigQuery, which must be among `--services` (FAILED_PRECONDITION otherwise). The statement names Google's tables:
- `STANDARD_METADATA`: every asset's name, type, resource metadata, IAM policy, ancestors and update time;
- `IAM_POLICY`: the assets with an allow policy;
- one table per asset type, its name the type with `.` and `/` as `_` (`compute_googleapis_com_Instance`), with `resource.data` as records.

Only the tables the statement names are loaded, into a hidden dataset of the scope's first project that is deleted after the query. Limits as Google documents them: a SELECT (or WITH) only; `readTime` up to 35 days back and a `readTimeWindow` of at most 7 days; 1,000 rows a page by default and at most; a 64-character `jobReference` that pages the result for 24 hours; an `outputConfig.bigqueryDestination` table written with `WRITE_EMPTY` (the default), `WRITE_TRUNCATE` or `WRITE_APPEND`. The response is always `done`. The column set of each table follows Google's export schema (UNVERIFIED, re-read 2026-12-01: Google does not publish the query tables' schema).

## Analysis

- `effectiveIamPolicies:batchGet`: at most 20 full resource names; each resource's allow policies from itself up to the scope, nearest first.
- `analyzeMove`: a project to a folder or organization. FULL gives the blockers and the warnings, BASIC the blockers alone, grouped by service: Resource Manager's blockers (a move to its current parent, and, with IAM enforcement on, `resourcemanager.projects.move` missing on the project, its parent or the destination), and warnings for every inherited IAM binding the project gains or loses and every organization policy whose effective value changes. Google does not publish its catalogue of blockers and warnings (UNVERIFIED, re-read 2026-12-01).
- `analyzeOrgPolicies`, `analyzeOrgPolicyGovernedContainers`, `analyzeOrgPolicyGovernedAssets`: an organization scope and one Google-defined or custom constraint; each container's consolidated policy and its policy bundle; Google's filter fields, in snake or camel case; page size 20 (policies) or 100 (the governed methods) by default, 200 at most. The constraint's default appears last in the bundle, with no attached resource (UNVERIFIED, re-read 2026-12-01). Governed assets are the asset types each canned constraint's product owns, `IAM_POLICY` for `iam.allowedPolicyMemberDomains`, and every located resource for `gcp.resourceLocations`; a constraint whose assets are not mapped is INVALID_ARGUMENT (UNVERIFIED, re-read 2026-12-01: Google lists the supported constraints but not each one's asset types).

## IAM enforcement

With `--iam-enforcement=on` every method needs its `cloudasset.*` permissions on the parent, as Google's access-control page lists them: `cloudasset.assets.list*` and `export*` by content type, `searchAllResources`, `searchAllIamPolicies`, `queryResource` (`queryIamPolicy` when `IAM_POLICY` is queried), `analyzeIamPolicy`, `analyzeMove`, `analyzeOrgPolicy` with the searches it reads, and `cloudasset.feeds.*` and `cloudasset.savedqueries.*`; a feed's create and update also need the export permission of its content type. A denial is PERMISSION_DENIED in Google's wording (UNVERIFIED, re-read 2026-12-01).

## Not served

These content types return 501 with the reason, from every method that takes them and as `queryAssets` tables:
- `ACCESS_POLICY`: Access Context Manager is not served.
- `OS_INVENTORY`: VM Manager's OS inventory is not served.

## Console

IAM & Admin > **Asset Inventory** has Google's three tabs:
- **Overview**: the scope's resources counted by type and by location.
- **Resource**: Google's query syntax, a resource-type filter, a sort order (`orderBy`), and a resource's details with its tags, effective tags, relationships and change history (#2361). A cluster's Kubernetes objects are found and shown there like any other resource (#2395).
- **IAM Policy**: the scope's allow-policy bindings, searched by principal, role or permission.

and, since #2366:
- **Assets**: `listAssets` by content type, asset types and read time, and an asset's JSON.
- **Feeds**: create, view, edit and delete feeds, with their relationship types (#2361).
- **Export**: to a Cloud Storage object or prefix, or a BigQuery table, followed to the end.
- **Query**: `queryAssets`, paged by its job reference or saved to a BigQuery table.
- **Effective policies**: `effectiveIamPolicies:batchGet`.
- **Move analysis**: `analyzeMove` of the toolbar's project.

IAM & Admin > **Policy Analyzer** has an **Organization policies** tab (the three organization policy analyses) and an **Edit** on each saved query (`GetSavedQuery`, `UpdateSavedQuery`).

A scope field changes the project to a folder or the organization.
