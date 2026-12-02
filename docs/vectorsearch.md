# Agent Platform Vector Search

CloudBurrow serves Agent Platform Vector Search (#2360) on the local Agent
Platform endpoint: the endpoint Cloud Run starts (`--services` including
`run`) or that a local model starts. The v1 API covers indexes, index
endpoints, deployed indexes and their queries:

- **IndexService**: `CreateIndex`, `GetIndex`, `ListIndexes`, `UpdateIndex`,
  `DeleteIndex`, `UpsertDatapoints` and `RemoveDatapoints`.
- **IndexEndpointService**: `CreateIndexEndpoint`, `GetIndexEndpoint`,
  `ListIndexEndpoints`, `UpdateIndexEndpoint`, `DeleteIndexEndpoint`,
  `DeployIndex`, `UndeployIndex` and `MutateDeployedIndex`.
- **MatchService**: `FindNeighbors` and `ReadIndexDatapoints`, in both v1 and
  v1beta1. The Python SDK queries through v1beta1.

Everything is served over gRPC and over REST (`/v1/...` and `/v1beta1/...`),
including the operations. The console shows it at **Agent Platform → Deploy
and use → Vector Search**, on two tabs: Indexes and Index endpoints.

The state is kept in `vertexai/vectorsearch.json` in the instance's state
directory. It holds the indexes, their datapoints and the endpoints, so all
three survive a restart.

## Search is exact

Every query is an exact nearest-neighbour search. All datapoints that pass the
query's filters are scored with the index's distance measure, and the best
ones are returned; ties are broken by datapoint ID.

This applies to tree-AH indexes as well as brute-force ones. Google's tree-AH
is approximate, so its recall is below 1. CloudBurrow's recall is always 1:
an application that is correct against Google is also correct here, but a
test cannot reproduce the specific neighbours Google's approximation would
miss. A tree-AH index's `leafNodeEmbeddingCount`, `leafNodesToSearchPercent`
and `fractionLeafNodesToSearchOverride` are validated and stored but do not
change the answer. No ANN library is used, so none is vendored.

**Distance measures**

| Measure | `distance` returned | Order |
|---|---|---|
| `SQUARED_L2_DISTANCE` | squared Euclidean distance | smallest first |
| `L1_DISTANCE` | Manhattan distance | smallest first |
| `DOT_PRODUCT_DISTANCE` (the default) | the dot product | largest first |
| `COSINE_DISTANCE` | the cosine similarity | largest first |

With `featureNormType: UNIT_L2_NORM`, vectors are normalised as they are
stored and as they are queried.

UNVERIFIED (re-read 2026-12-01): Google documents the order but not the value
`distance` carries for the dot product and cosine measures. CloudBurrow
returns the similarity itself.

**Filtering** follows "Filter vector matches"
(`vector-search/filtering`):

- *Namespaces.* Restricts in different namespaces are ANDed; tokens within
  one namespace are ORed. A deny token excludes the datapoint, and so does a
  datapoint's own deny token when the query names it. A query namespace with
  no tokens matches everything; a datapoint without the namespace does not
  match.
- *Numeric restricts.* `LESS`, `LESS_EQUAL`, `EQUAL`, `GREATER_EQUAL`,
  `GREATER` and `NOT_EQUAL` compare only values of the same type.
- *Crowding.* `perCrowdingAttributeNeighborCount` keeps at most N neighbours
  per crowding attribute. Datapoints with no crowding tag share the empty
  attribute.

**Sparse and hybrid vectors.** A sparse embedding is scored by dot product. A
hybrid query, with both a dense and a sparse vector, ranks the two lists and
merges them with reciprocal rank fusion (`rrf.alpha`): 1 uses the dense list
only, 0 the sparse list only.

UNVERIFIED (re-read 2026-12-01): two choices here are CloudBurrow's own,
because Google documents neither. When `rrf` is unset, alpha is 1. The fusion
constant is 60, the usual RRF value.

## Building an index

**Batch import.** `contentsDeltaUri` names a Cloud Storage folder of this
instance, so `--services` must include `storage`; without it, the create is
`FAILED_PRECONDITION`. Files are read as "Input data format and structure"
describes:

- *File types.* `.json` (JSON Lines), `.csv` and `.avro` files directly in
  the folder are read. Any other extension, or any subdirectory except
  `delete`, is `INVALID_ARGUMENT`. Gzip is not read.
- *Limits.* At most 5,000 files.
- *Deletes.* Files in `delete/` list the IDs to remove, one per line. An ID
  that is both upserted and deleted is an error.
- *Statistics.* The operation's
  `nearestNeighborSearchOperationMetadata.contentValidationStats` counts the
  valid and invalid records in each file, with up to 50 partial errors and
  the `RecordError` type of each.

`UpdateIndex` with a new `contentsDeltaUri` adds, replaces and deletes. With
`isCompleteOverwrite`, the folder's datapoints replace every existing one.
`index_sync_time` on each deployment advances when the import completes.

UNVERIFIED (re-read 2026-12-01): an import whose files contain invalid
records still succeeds, as long as at least one record is valid, and reports
the invalid ones in its statistics. An import with no valid record fails.

**Stream updates.** A `STREAM_UPDATE` index takes `UpsertDatapoints` (with
the `all_restricts` mask, which replaces restricts alone) and
`RemoveDatapoints`. Deployed indexes see the change at once.

**Refusals**

- A batch update of a streaming index is `INVALID_ARGUMENT`.
- Upserts and removals on a batch index are `FAILED_PRECONDITION`.
- An update that changes the contents and other fields together is
  `INVALID_ARGUMENT`.
- Changing an index's config is `INVALID_ARGUMENT`.
- Deleting an index that is deployed is `FAILED_PRECONDITION`.

**Config validation** follows the metadata schema:

- `dimensions` and `algorithmConfig` are required. `algorithmConfig` is
  `treeAhConfig` or `bruteForceConfig`, not both.
- `approximateNeighborsCount` is required for tree-AH.
- `leafNodesToSearchPercent` must be in 1–100.
- The measure, the norm and the `shardSize` (`SHARD_SIZE_SMALL`, `MEDIUM` or
  `LARGE`) are checked against their enums.

A JSON `null` (Terraform sends one for a block it leaves out) counts as
unset.

## Index endpoints

A public endpoint (`publicEndpointEnabled: true`) gets a
`publicEndpointDomainName` in Google's form:
`<number>.<region>-<projectNumber>.vdb.vertexai.goog`.

Nothing resolves that name on this machine. **Its queries are answered at the
instance's Agent Platform endpoint**, which serves `FindNeighbors` and
`ReadIndexDatapoints` for every endpoint.

**Deploying.** `DeployIndex` and `UndeployIndex` are long-running operations:

- *Deployed index ID.* It must start with a letter and use only letters,
  numbers and underscores, up to 128 characters. It must be unique in the
  project.
- *Limits.* An endpoint holds at most 20 deployed indexes. The index must be
  in the endpoint's region.
- *Resources.* Automatic resources default to 2 replicas minimum, with the
  maximum equal to the minimum. `deploymentGroup` defaults to `default`.
- *Deleting.* Deleting an endpoint that still has a deployed index is
  `FAILED_PRECONDITION`.

`MutateDeployedIndex` changes a deployment's resources and access logging.

## Not built (UNIMPLEMENTED, 501; #2364)

- **VPC and PSC endpoints.** An endpoint on a VPC network (`network`), or one
  with Private Service Connect (`privateServiceConnectConfig`), is not
  served: no peered network or PSC endpoint reaches this machine. For the
  same reason, a deployment's `reservedIpRanges`, a `deploymentGroup` other
  than `default`, and `pscAutomationConfigs` are refused.
- **Customer-managed encryption keys.** An index's `encryptionSpec` is
  refused.

## Clients

All four are tested (`test/compat/vectorsearch2360_test.go`):

- *Go.* The official clients: `IndexClient`, `IndexEndpointClient` and
  `MatchClient` (v1), and `MatchClient` (v1beta1).
- *gcloud.* `gcloud ai indexes` (`create`, `list`, `describe`, `update`,
  `upsert-datapoints`, `remove-datapoints`, `delete`) and `gcloud ai
  index-endpoints` (`create --public-endpoint-enabled`, `deploy-index`,
  `describe`, `list`, `undeploy-index`, `delete`).
- *Terraform.* `google_vertex_ai_index`, `google_vertex_ai_index_endpoint`
  and `google_vertex_ai_index_endpoint_deployed_index` (hashicorp/google
  8.12.0).
- *Python.* `aiplatform.MatchingEngineIndex` (`create_tree_ah_index`,
  `create_brute_force_index`, `upsert_datapoints`, `remove_datapoints`,
  `update_embeddings`) and `MatchingEngineIndexEndpoint` (`create`,
  `deploy_index`, `undeploy_index`, `delete`).

The SDK's own `MatchingEngineIndexEndpoint.find_neighbors` and
`read_index_datapoints` on a public endpoint send their request to
`publicEndpointDomainName`, which nothing local resolves. Query through
`aiplatform_v1beta1.MatchServiceClient` with `api_endpoint` set to the
instance instead; it is the same client the SDK uses internally.

**Console.** The Indexes tab has:

- Create new index;
- an index's page;
- Deploy to endpoint;
- Update, for a batch index;
- Upsert datapoints and Remove datapoints, for a streaming index (at most 20
  IDs at a time, as in Google's console);
- Delete.

The Index endpoints tab has:

- Create new endpoint;
- an endpoint's page, with its deployed indexes and public domain;
- Query and Read datapoints. These send `FindNeighbors` and
  `ReadIndexDatapoints`; Google's console has no such forms, so they are
  CloudBurrow's;
- Undeploy and Delete.

UNVERIFIED (re-read 2026-12-01): Google's documentation does not give the
lists' columns or the pages' field and tab names. `TestVectorSearchThroughThePages`
drives these pages.

## IAM

With `--iam-enforcement=on`, the methods check the permissions their
reference pages name:

- `aiplatform.indexes.*` for indexes. `UpsertDatapoints` and
  `RemoveDatapoints` check `aiplatform.indexes.update`.
- `aiplatform.indexEndpoints.*` for endpoints.
- `aiplatform.indexEndpoints.queryVectors` for `FindNeighbors` and
  `ReadIndexDatapoints`.

UNVERIFIED (re-read 2026-12-01): `MutateDeployedIndex` checks
`aiplatform.indexEndpoints.deploy`.
