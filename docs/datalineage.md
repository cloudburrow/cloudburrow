# Data Lineage API

CloudBurrow serves the Data Lineage API (`datalineage.googleapis.com` v1,
#2783) whenever BigQuery is enabled: `cloudburrow up --services bigquery`. It
listens on `--port-datalineage` (default `9081`), gRPC and JSON on one port,
with the Config Management service and the Operations mixin. Everything runs
locally; nothing is sent to Google.

## Clients

No client library reads an emulator variable for it, so pass the endpoint:

```go
addr := os.Getenv("CLOUDBURROW_DATALINEAGE_ENDPOINT") // from `cloudburrow env`
c, err := lineage.NewClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(),
	option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())), withToken) // withToken: the instance's token on each call, credentials.md#go-clients (#3413)
```

`lineage.NewRESTClient` works with `option.WithEndpoint("http://" + addr)`, and
so do `configmanagement.NewClient` and `NewRESTClient`
(`cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1`).
`cloudburrow env` does not set gcloud's `api_endpoint_overrides/datalineage`,
and `cloudburrow terraform` does not set the provider's
`data_lineage_custom_endpoint`, yet.

## What it does

- Processes, runs and lineage events, `SearchLinks`,
  `BatchSearchLinkProcesses` and `SearchLineageStreaming`, with Google's
  documented limits (100 links an event, fully qualified names of at most
  4,000 characters). Names answer with the project's number.
- `ProcessOpenLineageRunEvent` takes an OpenLineage RunEvent and records it as
  "OpenLineage integration" documents: a process per job, a run per `runId`,
  links from the inputs to the outputs, column-level links from the
  `columnLineage` facet.
- Dataform: an invocation of a repository whose `workflow_settings.yaml` sets
  `lineage: enabled: true` (or whose invocation config sets
  `lineage_emission_mode`) sends each action's OpenLineage events here, as
  Dataform's runner does on Google Cloud. A refused call stops the
  invocation's emissions and never fails the invocation.
- Console: a BigQuery table's **Lineage** tab, with the graph and the list
  views (3 levels upstream and downstream; a process's runs and details).
- `cloudburrow reset --project` clears a project's lineage.

## Not yet

BigQuery jobs do not record lineage on their own, `datalineage.*` IAM
permissions are not enforced, records are not expired after Google's 30 days,
the lineage explorer's filters and the detailed and column-level lists are not
built, and the OpenLineage `gcp_lineage` facet is not read (#3035, #3036,
#3037, #3038). See
[compatibility.md](compatibility.md#data-lineage-api--googleclouddatacataloglineagev1).
