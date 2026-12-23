// Command coverage generates per-service API coverage from the proto surface
// (#288).
//
// Every RPC of the services CloudBurrow serves is listed from the Go proto
// descriptors, not from a hand-written table, and classified:
//
//   - Verified: a compat test annotated `// covers: <Service>/<Method>`
//     exercises it through an official SDK.
//   - Unimplemented: the registry says so, and servers_test.go proves the
//     in-process server returns codes.Unimplemented for it.
//   - Implemented: the registry says CloudBurrow implements it, and no
//     official-SDK test proves it yet.
//   - Not served: the service is not registered on any port.
//   - Unknown: an upstream emulator's method no annotated test covers.
//
// Firestore, Datastore, Bigtable and Spanner are the opt-in emulators, which
// are upstream-backed like Pub/Sub (#717).
//
// Storage's JSON API has no proto the Go client exposes, so its methods come
// from the discovery document's method table the server itself is built
// from (internal/service/storage), which also says which are built (#520).
//
// BigQuery's REST API has no proto either. Its methods are the official
// generated client's (google.golang.org/api/bigquery/v2), read from its
// Service by reflection, so a method Google adds appears as Unknown. The
// emulator behind the validating front is upstream-backed, so a BigQuery
// method is Verified only by an annotated official-client test (#993).
//
//	go run ./tools/coverage          # write docs/coverage
//	go run ./tools/coverage -check   # fail if docs/coverage is stale or an annotation is wrong
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	rpccode "google.golang.org/genproto/googleapis/rpc/code"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	_ "github.com/cloudburrow/cloudburrow/internal/service/filestore/filestorev1beta1pb"
	gcs "github.com/cloudburrow/cloudburrow/internal/service/storage"
	bqv2 "google.golang.org/api/bigquery/v2"
	bqconnection "google.golang.org/api/bigqueryconnection/v1"
	bqreservation "google.golang.org/api/bigqueryreservation/v1"
	crmv1 "google.golang.org/api/cloudresourcemanager/v1"
	dnsv1 "google.golang.org/api/dns/v1"
	gkehubv1 "google.golang.org/api/gkehub/v1"
	observabilityv1 "google.golang.org/api/observability/v1"
	runv1 "google.golang.org/api/run/v1"
	sitev1 "google.golang.org/api/siteverification/v1"

	apikeyssvc "github.com/cloudburrow/cloudburrow/internal/service/apikeys"
	computesvc "github.com/cloudburrow/cloudburrow/internal/service/compute"
	firebaserulessvc "github.com/cloudburrow/cloudburrow/internal/service/firebaserules"
	loggingsvc "github.com/cloudburrow/cloudburrow/internal/service/logging"
	rmsvc "github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	serviceusagesvc "github.com/cloudburrow/cloudburrow/internal/service/serviceusage"
	siteverificationsvc "github.com/cloudburrow/cloudburrow/internal/service/siteverification"
	sqladminsvc "github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	storagejobssvc "github.com/cloudburrow/cloudburrow/internal/service/storagejobs"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	_ "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	_ "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	_ "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	_ "cloud.google.com/go/apphub/apiv1/apphubpb"
	_ "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	_ "cloud.google.com/go/asset/apiv1/assetpb"
	_ "cloud.google.com/go/bigquery/analyticshub/apiv1/analyticshubpb"
	_ "cloud.google.com/go/bigquery/datatransfer/apiv1/datatransferpb"
	_ "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	_ "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	_ "cloud.google.com/go/billing/apiv1/billingpb"
	_ "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	_ "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	_ "cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	_ "cloud.google.com/go/cloudbuild/apiv2/cloudbuildpb"
	_ "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	_ "cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	_ "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	_ "cloud.google.com/go/container/apiv1/containerpb"
	_ "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	_ "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1/configmanagementpb"
	_ "cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	_ "cloud.google.com/go/dataform/apiv1/dataformpb"
	_ "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	_ "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	_ "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	_ "cloud.google.com/go/datastore/admin/apiv1/adminpb"
	_ "cloud.google.com/go/datastore/apiv1/datastorepb"
	_ "cloud.google.com/go/datastream/apiv1/datastreampb"
	_ "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	_ "cloud.google.com/go/dlp/apiv2/dlppb"
	_ "cloud.google.com/go/documentai/apiv1/documentaipb"
	_ "cloud.google.com/go/documentai/apiv1beta3/documentaipb"
	_ "cloud.google.com/go/eventarc/apiv1/eventarcpb"
	_ "cloud.google.com/go/eventarc/publishing/apiv1/publishingpb"
	_ "cloud.google.com/go/filestore/apiv1/filestorepb"
	_ "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	_ "cloud.google.com/go/firestore/apiv1/firestorepb"
	_ "cloud.google.com/go/functions/apiv1/functionspb"
	_ "cloud.google.com/go/functions/apiv2/functionspb"
	_ "cloud.google.com/go/iam/admin/apiv1/adminpb"
	_ "cloud.google.com/go/iam/apiv1/iampb"
	_ "cloud.google.com/go/iam/apiv2/iampb"
	_ "cloud.google.com/go/iam/apiv3/iampb"
	_ "cloud.google.com/go/iap/apiv1/iappb"
	_ "cloud.google.com/go/kms/apiv1/kmspb"
	_ "cloud.google.com/go/kms/inventory/apiv1/inventorypb"
	_ "cloud.google.com/go/logging/apiv2/loggingpb"
	_ "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	_ "cloud.google.com/go/managedkafka/schemaregistry/apiv1/schemaregistrypb"
	_ "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	_ "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	_ "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	_ "cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	_ "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	_ "cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
	_ "cloud.google.com/go/networkservices/apiv1/networkservicespb"
	_ "cloud.google.com/go/notebooks/apiv2/notebookspb"
	_ "cloud.google.com/go/parametermanager/apiv1/parametermanagerpb"
	_ "cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	_ "cloud.google.com/go/redis/apiv1/redispb"
	_ "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	_ "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	_ "cloud.google.com/go/run/apiv2/runpb"
	_ "cloud.google.com/go/scheduler/apiv1/schedulerpb"
	_ "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	_ "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	_ "cloud.google.com/go/security/privateca/apiv1/privatecapb"
	_ "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	_ "cloud.google.com/go/servicedirectory/apiv1beta1/servicedirectorypb"
	_ "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	_ "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	_ "cloud.google.com/go/spanner/apiv1/spannerpb"
	_ "cloud.google.com/go/speech/apiv1/speechpb"
	_ "cloud.google.com/go/speech/apiv2/speechpb"
	_ "cloud.google.com/go/trace/apiv1/tracepb"
	_ "cloud.google.com/go/trace/apiv2/tracepb"
	_ "cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	_ "cloud.google.com/go/workflows/apiv1/workflowspb"
	_ "cloud.google.com/go/workflows/executions/apiv1/executionspb"
	_ "cloud.google.com/go/workstations/apiv1/workstationspb"
	_ "google.golang.org/genproto/googleapis/cloud/location"
	_ "google.golang.org/genproto/googleapis/devtools/containeranalysis/v1"
	_ "google.golang.org/genproto/googleapis/grafeas/v1"

	// The Redis Cluster v1beta1 descriptor, which no Go package publishes
	// (#2414).
	_ "github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// area is one generated page.
type area struct {
	Key, Title string
	// Own is true for services CloudBurrow implements: every method must
	// have a registry entry. Upstream-backed ones are classified by
	// annotations alone.
	Own bool
	// Services are fully qualified proto service names, or, with Package,
	// every service in that package.
	Services []string
	Package  string
	// Methods, for an area with no proto (Storage's JSON API).
	Methods []string
	// Extra are methods beside its Services' that an area serves under
	// another name, such as a mixin another area lists.
	Extra []string
}

var areas = []area{
	{Key: "tasks", Title: "Cloud Tasks", Own: true, Services: []string{"google.cloud.tasks.v2.CloudTasks"}},
	{Key: "secretmanager", Title: "Secret Manager", Own: true, Services: []string{"google.cloud.secretmanager.v1.SecretManagerService"}},
	{Key: "run", Title: "Cloud Run v2", Own: true, Package: "google.cloud.run.v2"},
	// Served on the Run port for `gcloud run deploy --source` (#1347): the
	// repository calls and the builds SubmitBuild runs.
	{Key: "artifactregistry", Title: "Artifact Registry", Own: true, Services: []string{"google.devtools.artifactregistry.v1.ArtifactRegistry"}},
	{Key: "cloudbuild", Title: "Cloud Build", Own: true, Services: []string{"google.devtools.cloudbuild.v1.CloudBuild"}},
	// Cloud Build repositories, 2nd gen (#2197), on the Run port:
	// connections to this instance's git server and linked repositories.
	{Key: "cloudbuildv2", Title: "Cloud Build repositories (2nd gen)", Own: true, Services: []string{"google.devtools.cloudbuild.v2.RepositoryManager"}},
	// Secure Source Manager (#1521), on the Run port: a repository is a git
	// host whose pushes run Cloud Build triggers.
	{Key: "securesourcemanager", Title: "Secure Source Manager", Own: true, Services: []string{"google.cloud.securesourcemanager.v1.SecureSourceManager"}},
	{Key: "developerconnect", Title: "Developer Connect", Own: true, Services: []string{"google.cloud.developerconnect.v1.DeveloperConnect"}},
	// Eventarc (#1877), on the Run port: triggers delivering Pub/Sub and
	// Cloud Storage events to Cloud Run as CloudEvents.
	// Eventarc Advanced and the Publishing API (#1947): buses, pipelines,
	// enrollments, Google API sources and channels, with events delivered.
	{Key: "eventarc", Title: "Eventarc", Own: true, Services: []string{"google.cloud.eventarc.v1.Eventarc", "google.cloud.eventarc.publishing.v1.Publisher"}},
	// Container Analysis (#1912), on the Run port: Grafeas's notes and
	// occurrences, which Artifact Registry's vulnerability scanning writes.
	{Key: "containeranalysis", Title: "Container Analysis", Own: true, Services: []string{"grafeas.v1.Grafeas", "google.devtools.containeranalysis.v1.ContainerAnalysis"}},
	// Cloud Functions v2 (#1377), on the Run port: a function is a
	// SubmitBuild buildpacks build and a Cloud Run service. Its IAM and
	// Locations mixins are KMS's keys, which are global.
	{Key: "functions", Title: "Cloud Functions v2", Own: true, Services: []string{"google.cloud.functions.v2.FunctionService"}},
	{Key: "functionsv1", Title: "Cloud Functions v1", Own: true, Services: []string{"google.cloud.functions.v1.CloudFunctionsService"}},
	// The v1 (Knative-shaped) API gcloud run calls (#1293): no proto, so
	// its methods are the official generated client's. It is CloudBurrow's
	// own, served by the Run adapter's V1Handler, whose method table is its
	// registry (#1533).
	{Key: "runv1", Title: "Cloud Run v1 (Knative API)", Own: true, Methods: discoveryMethods("run", reflect.TypeOf(runv1.APIService{}))},
	// google.iam.v1.IAMPolicy is the mixin cloudkms.googleapis.com serves
	// (#428). Mixin keys are global, so only one area may list it.
	// google.cloud.location.Locations too (#1291); Cloud Scheduler lists it
	// as well, and both serve it, so the one registry status is true of both.
	// EkmService, Autokey, AutokeyAdmin and HsmManagement since #1452.
	{Key: "kms", Title: "Cloud KMS", Own: true, Services: []string{"google.cloud.kms.v1.KeyManagementService", "google.cloud.kms.v1.EkmService",
		"google.cloud.kms.v1.Autokey", "google.cloud.kms.v1.AutokeyAdmin", "google.cloud.kms.v1.HsmManagement", "google.iam.v1.IAMPolicy", "google.cloud.location.Locations",
		// The Cloud KMS Inventory API (#2053), on the Cloud KMS port.
		"google.cloud.kms.inventory.v1.KeyDashboardService", "google.cloud.kms.inventory.v1.KeyTrackingService"},
		// DeleteKeyRing (#1595) is documented in the REST reference, but
		// googleapis' service.proto has no RPC for it yet; it is served
		// at the name Google's would have.
		Extra: []string{"google.cloud.kms.v1.KeyManagementService/DeleteKeyRing"}},
	// IAM (#1743, #1747), on the Resource Manager port: custom roles,
	// QueryTestablePermissions, service accounts, their keys and IAM
	// policies; SignBlob and SignJwt (deprecated for IAM Credentials'),
	// grantable roles, auditable services and lint are UNIMPLEMENTED.
	// The Organization Policy API v2 (#1890) is on the same port.
	{Key: "iam", Title: "IAM (custom roles, service accounts, deny policies, principal access boundary policies, organization policies)", Own: true, Services: []string{"google.iam.admin.v1.IAM", "google.iam.v2.Policies",
		"google.iam.v3.PrincipalAccessBoundaryPolicies", "google.iam.v3.PolicyBindings", "google.cloud.orgpolicy.v2.OrgPolicy"}},
	// Liens (#1295) have no gRPC service: they are on resourcemanagerv1.
	{Key: "resourcemanager", Title: "Resource Manager v3 (Projects, Folders, Organizations, Tags)", Own: true, Services: []string{"google.cloud.resourcemanager.v3.Projects",
		"google.cloud.resourcemanager.v3.Folders", "google.cloud.resourcemanager.v3.Organizations", "google.cloud.resourcemanager.v3.TagKeys",
		"google.cloud.resourcemanager.v3.TagValues", "google.cloud.resourcemanager.v3.TagBindings", "google.cloud.resourcemanager.v3.TagHolds"},
		// Folder capabilities (#1519) are v3 REST only: the Go v3 proto
		// has no Capability, so they are named by their discovery IDs.
		Extra: []string{"cloudresourcemanager.folders.capabilities.get", "cloudresourcemanager.folders.capabilities.patch"}},
	// Resource Manager's JSON-only surface: v1 REST, which gcloud projects
	// and Terraform's google_project and google_project_organization_policy
	// call (#301, #1296), and liens (#1295), which have no gRPC service. A
	// lien's v3 REST method has the same discovery ID as v1's
	// (cloudresourcemanager.liens.create) and is served by the same handler
	// on both paths, so v3's liens are these rows too. No proto, so the
	// methods are the official generated client's, and a method is Verified
	// only by an annotated official-client test, as runv1's are.
	{Key: "resourcemanagerv1", Title: "Resource Manager v1 REST (projects, org policies; liens on v1 and v3)",
		Methods: discoveryMethods("cloudresourcemanager", reflect.TypeOf(crmv1.Service{}))},
	// google.cloud.location.Locations is the mixin cloudscheduler.googleapis.com
	// serves (#1237); Cloud KMS serves it too (#1291).
	{Key: "scheduler", Title: "Cloud Scheduler", Own: true, Services: []string{"google.cloud.scheduler.v1.CloudScheduler", "google.cloud.location.Locations"}},
	// MetricsServiceV2 and ConfigServiceV2 since #1226: metrics, and project
	// sinks and exclusions, are served; buckets and views since #1264, the
	// Async bucket calls, links and settings since #1292, and CopyLogEntries since #1394.
	{Key: "logging", Title: "Cloud Logging", Own: true, Services: []string{"google.logging.v2.LoggingServiceV2", "google.logging.v2.MetricsServiceV2", "google.logging.v2.ConfigServiceV2"}},
	// The local AI endpoint's PredictionService (#1193).
	// Model Garden's Hugging Face deployments on the same port (#1840):
	// Deploy, and the Endpoint and Model it creates. Document AI's
	// processors and Speech-to-Text v2's recognizers (#1799) on the same
	// port.
	{Key: "vertexai", Title: "Vertex AI PredictionService", Own: true, Services: []string{"google.cloud.aiplatform.v1.PredictionService",
		"google.cloud.aiplatform.v1.ModelGardenService", "google.cloud.aiplatform.v1.EndpointService", "google.cloud.aiplatform.v1.ModelService",
		"google.cloud.documentai.v1.DocumentProcessorService", "google.cloud.speech.v2.Speech",
		// countTokens and computeTokens (#1937).
		"google.cloud.aiplatform.v1.LlmUtilityService",
		// Context caching (#2107).
		"google.cloud.aiplatform.v1.GenAiCacheService",
		// Colab Enterprise's runtime templates and runtimes (#2105), and
		// its schedules of notebook executions.
		"google.cloud.aiplatform.v1.NotebookService", "google.cloud.aiplatform.v1.ScheduleService",
		// Vertex AI Pipelines' pipeline jobs (#2173).
		"google.cloud.aiplatform.v1.PipelineService",
		// Custom training and batch prediction jobs (#2210).
		"google.cloud.aiplatform.v1.JobService",
		// Vertex ML Metadata (#2205).
		"google.cloud.aiplatform.v1.MetadataService",
		// Managed datasets (#2210).
		"google.cloud.aiplatform.v1.DatasetService",
		// Vector Search (#2360).
		"google.cloud.aiplatform.v1.IndexService", "google.cloud.aiplatform.v1.IndexEndpointService", "google.cloud.aiplatform.v1.MatchService",
		// TensorBoard, Feature Store and RAG Engine (#2402).
		"google.cloud.aiplatform.v1.TensorboardService", "google.cloud.aiplatform.v1.FeatureRegistryService",
		"google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService", "google.cloud.aiplatform.v1.FeatureOnlineStoreService",
		"google.cloud.aiplatform.v1.VertexRagDataService", "google.cloud.aiplatform.v1.VertexRagService"},
		// The runtime templates' IAM policies (#2105): the IAMPolicy mixin,
		// whose keys the kms area holds, so named by their discovery IDs.
		Extra: []string{"aiplatform.projects.locations.notebookRuntimeTemplates.getIamPolicy",
			"aiplatform.projects.locations.notebookRuntimeTemplates.setIamPolicy",
			"aiplatform.projects.locations.notebookRuntimeTemplates.testIamPermissions"}},
	// Vertex AI Workbench instances (#2173), notebooks.googleapis.com v2 on
	// the same port.
	{Key: "workbench", Title: "Vertex AI Workbench", Own: true, Services: []string{"google.cloud.notebooks.v2.NotebookService"}},
	// v1beta1's PredictionService, for ChatCompletions on those endpoints
	// (#1840) and v1's methods bridged (#1937): a page of its own, since
	// its method names repeat v1's.
	// Speech-to-Text v1 on the same port (#1930): a page of its own, since
	// its method names repeat v2's.
	// Document AI's datasets, v1beta3's DocumentService (#2106), on the
	// same port: a page of its own, since it is another API version.
	{Key: "documentaiv1beta3", Title: "Document AI v1beta3 datasets", Own: true, Services: []string{"google.cloud.documentai.v1beta3.DocumentService"}},
	{Key: "speechv1", Title: "Speech-to-Text v1", Own: true, Services: []string{"google.cloud.speech.v1.Speech", "google.cloud.speech.v1.Adaptation"}},
	{Key: "vertexaiv1beta1", Title: "Vertex AI PredictionService v1beta1", Own: true, Services: []string{"google.cloud.aiplatform.v1beta1.PredictionService",
		"google.cloud.aiplatform.v1beta1.LlmUtilityService", "google.cloud.aiplatform.v1beta1.GenAiCacheService",
		// Model Monitoring v2 and its schedules of runs (#2214).
		"google.cloud.aiplatform.v1beta1.ModelMonitoringService", "google.cloud.aiplatform.v1beta1.ScheduleService",
		// Vector Search's queries, as the Python SDK sends them (#2360).
		"google.cloud.aiplatform.v1beta1.MatchService",
		// TensorBoard, Feature Store and RAG Engine, v1's methods bridged
		// as gcloud's beta track and the v1beta1 clients call them (#2402).
		"google.cloud.aiplatform.v1beta1.TensorboardService", "google.cloud.aiplatform.v1beta1.FeatureRegistryService",
		"google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService", "google.cloud.aiplatform.v1beta1.FeatureOnlineStoreService",
		"google.cloud.aiplatform.v1beta1.VertexRagDataService", "google.cloud.aiplatform.v1beta1.VertexRagService"}},
	// The Memorystore for Redis admin API (#1302), over the one Valkey
	// server --services memorystore runs, and Memorystore for Redis
	// Cluster and Memorystore for Valkey (#1519) on the same port.
	{Key: "memorystore", Title: "Memorystore for Redis", Own: true, Services: []string{"google.cloud.redis.v1.CloudRedis", "google.cloud.redis.cluster.v1.CloudRedisCluster", "google.cloud.memorystore.v1.Memorystore"}},
	// Redis Cluster's v1beta1 API, v1's renamed (#2414): a page of its
	// own, its methods' names being v1's.
	{Key: "redisclusterv1beta1", Title: "Memorystore for Redis Cluster v1beta1", Own: true, Services: []string{"google.cloud.redis.cluster.v1beta1.CloudRedisCluster"}},
	// The Redis instances v1beta1 API (#2433), v1's served under
	// Google's published v1beta1 proto: a page of its own.
	{Key: "redisv1beta1", Title: "Memorystore for Redis v1beta1", Own: true, Services: []string{"google.cloud.redis.v1beta1.CloudRedis"}},
	// Memorystore for Valkey's v1beta API (#2467), v1's served under
	// Google's published v1beta proto: a page of its own.
	{Key: "memorystorev1beta", Title: "Memorystore for Valkey v1beta", Own: true, Services: []string{"google.cloud.memorystore.v1beta.Memorystore"}},
	// Pub/Sub's IAM (#1367) is the google.iam.v1.IAMPolicy mixin, which the
	// kms area lists (mixin keys are global), served by the Pub/Sub front
	// over gRPC and REST: its rows are named by the REST methods' discovery
	// IDs, one per resource kind.
	{Key: "pubsub", Title: "Pub/Sub", Services: []string{"google.pubsub.v1.Publisher", "google.pubsub.v1.Subscriber", "google.pubsub.v1.SchemaService"},
		Extra: pubsubIAMMethods()},
	{Key: "storage", Title: "Cloud Storage (JSON API)", Own: true, Methods: storageMethods()},
	// The gRPC API (#1321), served from the JSON API's handlers. Its proto
	// is registered under CloudBurrow's own name, since the CLI links the Go
	// client's copy too, so its methods come from the server's service
	// descriptor, under the name clients call.
	// Storage Control's IntelligenceConfig methods (#1519) are on the same
	// port; its Anywhere Cache methods are named by the JSON API's rows.
	{Key: "storagegrpc", Title: "Cloud Storage (gRPC API v2)", Own: true, Methods: append(gcs.GRPCMethods(), gcs.ControlGRPCMethods()...)},
	// The opt-in emulators (#717) are Google's, like Pub/Sub's: a method is
	// Verified only by an annotated official-client test, and Unknown
	// otherwise. Bigtable's instance admin service (#1331) is the Bigtable
	// front's own (internal/bigtablefront), classified by annotations too.
	{Key: "firestore", Title: "Firestore", Services: []string{"google.firestore.v1.Firestore"}},
	// The Firestore Admin API (#1331) is CloudBurrow's own, served by the
	// Firestore pod's call front (internal/firestoreadmin): the emulator
	// serves the documents API alone.
	{Key: "firestoreadmin", Title: "Firestore Admin API", Own: true, Services: []string{"google.firestore.admin.v1.FirestoreAdmin"}},
	{Key: "datastore", Title: "Datastore", Services: []string{"google.datastore.v1.Datastore"}},
	// The Datastore Admin API (#1884) is CloudBurrow's own, served by the
	// Datastore pod's call front (internal/callfront): exports, imports
	// and indexes, which the emulator does not serve.
	{Key: "datastoreadmin", Title: "Datastore Admin API", Own: true, Services: []string{"google.datastore.admin.v1.DatastoreAdmin"}},
	{Key: "bigtable", Title: "Bigtable", Services: []string{"google.bigtable.v2.Bigtable", "google.bigtable.admin.v2.BigtableTableAdmin", "google.bigtable.admin.v2.BigtableInstanceAdmin"}},
	{Key: "spanner", Title: "Spanner", Services: []string{"google.spanner.v1.Spanner", "google.spanner.admin.database.v1.DatabaseAdmin", "google.spanner.admin.instance.v1.InstanceAdmin"}},
	// BigQuery (#993): the community emulator behind CloudBurrow's
	// validating front, classified by annotations alone, as the other
	// opt-in emulators are.
	{Key: "bigquery", Title: "BigQuery (REST API v2)", Methods: bigqueryMethods()},
	// The Cloud SQL Admin API (#1301): CloudBurrow's own, over the
	// PostgreSQL and MySQL servers it runs. Its methods are the discovery
	// document's, which the server's own table is (internal/service/sqladmin).
	{Key: "sqladmin", Title: "Cloud SQL Admin API (v1)", Own: true, Methods: sqladminMethods()},
	// The Service Usage API (#1352): CloudBurrow's own, JSON only, as
	// Terraform and gcloud call it. No proto, so its methods are the
	// official generated client's.
	{Key: "serviceusage", Title: "Service Usage API (v1)", Own: true,
		Methods: serviceusageMethods()},
	// The API Keys API (#1915): CloudBurrow's own, JSON only, as gcloud and
	// Terraform call it. Its methods are the official generated client's
	// (google.golang.org/api/apikeys/v2), from the server's own table.
	{Key: "apikeys", Title: "API Keys API (v2)", Own: true, Methods: apikeysMethods()},
	// The Firebase Rules API (#2048): CloudBurrow's own, JSON only, over
	// the Firestore emulator. Its methods are the official generated
	// client's (google.golang.org/api/firebaserules/v1).
	{Key: "firebaserules", Title: "Firebase Rules API (v1)", Own: true, Methods: firebaserulessvc.Methods},
	// The Compute Engine API's VPC networking (#1936), by discovery ID
	// (google.golang.org/api/compute/v1), from the server's own table:
	// the resources it serves, every one of their methods.
	{Key: "compute", Title: "Compute Engine API (v1): VPC networking", Own: true, Methods: computeMethods()},
	// The Network Connectivity API (#2141), on the Compute Engine port:
	// service connection policies, maps, classes and tokens; the hub,
	// policy-based routing, internal range and data transfer services
	// answer UNIMPLEMENTED. Its Locations and Operations mixins are other
	// areas' rows.
	{Key: "networkconnectivity", Title: "Network Connectivity API (v1)", Own: true, Services: []string{
		"google.cloud.networkconnectivity.v1.CrossNetworkAutomationService", "google.cloud.networkconnectivity.v1.HubService",
		"google.cloud.networkconnectivity.v1.PolicyBasedRoutingService", "google.cloud.networkconnectivity.v1.InternalRangeService",
		"google.cloud.networkconnectivity.v1.DataTransferService"}},
	// The Cloud Storage companion APIs (#1957): CloudBurrow's own, JSON
	// only. Their methods are the official discovery documents' (Storage
	// Insights: its REST mapping), from the server's own table.
	{Key: "storagejobs", Title: "Cloud Storage companion APIs (Batch Operations, Insights, Transfer v1)", Own: true,
		Methods: storageJobsMethods()},
	// The Backup and DR Service (#1433): CloudBurrow's own, JSON only, for
	// Cloud SQL. Its methods are the official generated client's
	// (google.golang.org/api/backupdr/v1).
	{Key: "backupdr", Title: "Backup and DR Service API (v1)", Own: true, Methods: backupdrMethods()},
	// Cloud Identity's groups (#1812): CloudBurrow's own, JSON only, on
	// Resource Manager's port. Its methods are the official generated
	// client's (google.golang.org/api/cloudidentity/v1).
	{Key: "cloudidentity", Title: "Cloud Identity API (v1)", Own: true, Methods: cloudidentityMethods()},
	// Cloud Asset Inventory (#2112, #2361): CloudBurrow's own, JSON only,
	// on Resource Manager's port; its unserved methods' 501s are checked
	// over HTTP by TestCloudAssetUnservedAre501 (cmd/cloudburrow).
	{Key: "cloudasset", Title: "Cloud Asset Inventory API (v1)", Own: true, Services: []string{"google.cloud.asset.v1.AssetService"}},
	// The Cloud Quotas API (#2030): CloudBurrow's own, gRPC and JSON on
	// Resource Manager's port.
	{Key: "cloudquotas", Title: "Cloud Quotas API (v1)", Own: true, Services: []string{"google.api.cloudquotas.v1.CloudQuotas",
		"google.api.cloudquotas.v1.QuotaAdjusterSettingsManager"}},
	// Dataplex Universal Catalog's API v1 (#3041): CloudBurrow's own, gRPC
	// and JSON on Resource Manager's port.
	{Key: "dataplex", Title: "Dataplex Universal Catalog API (v1)", Own: true, Services: []string{"google.cloud.dataplex.v1.DataplexService",
		"google.cloud.dataplex.v1.MetadataService", "google.cloud.dataplex.v1.CatalogService", "google.cloud.dataplex.v1.DataScanService",
		"google.cloud.dataplex.v1.DataTaxonomyService", "google.cloud.dataplex.v1.BusinessGlossaryService",
		"google.cloud.dataplex.v1.DataProductService", "google.cloud.dataplex.v1.CmekService"}},
	// Cloud Billing and the Budget API (#2109): CloudBurrow's own, gRPC and
	// JSON on Resource Manager's port.
	{Key: "billing", Title: "Cloud Billing API and Budget API (v1)", Own: true, Services: []string{"google.cloud.billing.v1.CloudBilling",
		"google.cloud.billing.v1.CloudCatalog", "google.cloud.billing.budgets.v1.BudgetService"}},
	// Sensitive Data Protection's DLP API (#2571): CloudBurrow's own, gRPC
	// and JSON on Resource Manager's port.
	{Key: "dlp", Title: "Sensitive Data Protection (DLP API v2)", Own: true, Services: []string{"google.privacy.dlp.v2.DlpService"}},
	// The Site Verification API (#2030): CloudBurrow's own, JSON only, on
	// Resource Manager's port. Its methods are the official generated
	// client's (google.golang.org/api/siteverification/v1).
	{Key: "siteverification", Title: "Site Verification API (v1)", Own: true, Methods: discoveryMethods("siteVerification", reflect.TypeOf(sitev1.Service{}))},
	// The Observability API (#2020, #2108, #2117): CloudBurrow's own, JSON
	// only, on the Logging port. Its methods are the official generated
	// client's (google.golang.org/api/observability/v1).
	{Key: "observability", Title: "Observability API (v1)", Own: true, Methods: discoveryMethods("observability", reflect.TypeOf(observabilityv1.Service{}))},
	// Cloud DNS (#2350): CloudBurrow's own, JSON only, on the Compute
	// Engine port under /dns/v1/. Its methods are the official generated
	// client's (google.golang.org/api/dns/v1).
	{Key: "dns", Title: "Cloud DNS API (v1)", Own: true, Methods: discoveryMethods("dns", reflect.TypeOf(dnsv1.Service{}))},
	// The GKE Hub API (#2357 round 5): CloudBurrow's own, JSON only, on the
	// Kubernetes Engine port under /gkehub/: memberships from clusters'
	// fleet registrations and the servicedirectory feature. Its methods are
	// the official generated client's (google.golang.org/api/gkehub/v1).
	{Key: "gkehub", Title: "GKE Hub API (v1)", Own: true, Methods: discoveryMethods("gkehub", reflect.TypeOf(gkehubv1.Service{}))},
	// Workload Identity Federation (#1941): the IAM API's workload
	// identity pools, JSON only, on Resource Manager's port, and the
	// Security Token Service's token method on the metadata port. Its
	// methods are the official generated clients'
	// (google.golang.org/api/iam/v1 and sts/v1).
	{Key: "workloadidentity", Title: "Workload Identity Federation (IAM v1 pools, STS v1)", Own: true, Methods: workloadIdentityMethods()},
	// Certificate Authority Service (#1834): CloudBurrow's own, gRPC and
	// JSON on one port. Its Locations, Operations and IAMPolicy mixins are
	// the rows the scheduler and kms areas list (mixin keys are global).
	{Key: "privateca", Title: "Certificate Authority Service (v1)", Own: true, Services: []string{"google.cloud.security.privateca.v1.CertificateAuthorityService"}},
	// Workflows and Workflow Executions (#1986): CloudBurrow's own, with
	// an interpreter of the workflow syntax.
	// Parameter Manager (#2054): CloudBurrow's own, gRPC and JSON on one
	// port; its Locations mixin is another area's row.
	{Key: "parametermanager", Title: "Parameter Manager (v1)", Own: true, Services: []string{"google.cloud.parametermanager.v1.ParameterManager"}},
	// Dataform (#2105): CloudBurrow's own, gRPC and JSON on one port;
	// Dataform core compiles, BigQuery runs the invocations.
	{Key: "dataform", Title: "Dataform (v1)", Own: true, Services: []string{"google.cloud.dataform.v1.Dataform"}},
	// Dataform v1beta1 (#2105), on the same port over the v1 server; a page
	// of its own, since its service has v1's name.
	{Key: "dataformv1beta1", Title: "Dataform (v1beta1)", Own: true, Services: []string{"google.cloud.dataform.v1beta1.Dataform"}},
	// Serverless for Apache Spark (#2156): the Dataproc API's batch,
	// session and session template controllers, and Dataproc on Compute
	// Engine's (#2162) clusters, node groups, jobs, workflow templates and
	// autoscaling policies, CloudBurrow's own.
	{Key: "dataproc", Title: "Dataproc (v1): clusters, jobs, workflow templates, autoscaling policies and Serverless for Apache Spark", Own: true, Services: []string{
		"google.cloud.dataproc.v1.ClusterController", "google.cloud.dataproc.v1.JobController", "google.cloud.dataproc.v1.WorkflowTemplateService",
		"google.cloud.dataproc.v1.AutoscalingPolicyService", "google.cloud.dataproc.v1.NodeGroupController",
		"google.cloud.dataproc.v1.BatchController", "google.cloud.dataproc.v1.SessionController", "google.cloud.dataproc.v1.SessionTemplateController"}},
	// Dataflow (#2215): CloudBurrow's own, gRPC and JSON on one port; jobs
	// run on Apache Beam's Flink runner (internal/beamrun).
	{Key: "dataflow", Title: "Dataflow (v1b3): jobs, messages, metrics, snapshots and templates", Own: true, Services: []string{
		"google.dataflow.v1beta3.JobsV1Beta3", "google.dataflow.v1beta3.MessagesV1Beta3", "google.dataflow.v1beta3.MetricsV1Beta3",
		"google.dataflow.v1beta3.SnapshotsV1Beta3", "google.dataflow.v1beta3.TemplatesService", "google.dataflow.v1beta3.FlexTemplatesService"}},
	// Database Migration Service (#2252): CloudBurrow's own, gRPC and JSON
	// on one port; its Locations, Operations and IAM mixins are other
	// areas' rows.
	{Key: "datamigration", Title: "Database Migration Service (v1)", Own: true, Services: []string{"google.cloud.clouddms.v1.DataMigrationService"}},
	// Datastream (#3040): CloudBurrow's own, gRPC and JSON on one port;
	// its Locations and Operations mixins are other areas' rows.
	{Key: "datastream", Title: "Datastream (v1)", Own: true, Services: []string{"google.cloud.datastream.v1.Datastream"}},
	// Cloud Workstations (#3374): CloudBurrow's own, gRPC and JSON (and the
	// workstations' hosts) on one port; its Locations, Operations and IAM
	// mixins are other areas' rows.
	{Key: "workstations", Title: "Cloud Workstations (v1)", Own: true, Services: []string{"google.cloud.workstations.v1.Workstations"}},
	// Managed Service for Apache Kafka (#2358): CloudBurrow's own, gRPC and
	// JSON on one port; Connect and ACLs refused until round 2.
	{Key: "managedkafka", Title: "Managed Service for Apache Kafka (v1)", Own: true, Services: []string{"google.cloud.managedkafka.v1.ManagedKafka", "google.cloud.managedkafka.v1.ManagedKafkaConnect",
		"google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry"}},
	// App Hub (#2110): CloudBurrow's own, gRPC and JSON on one port; its
	// Locations, Operations and IAM mixins are other areas' rows.
	{Key: "apphub", Title: "App Hub (v1)", Own: true, Services: []string{"google.cloud.apphub.v1.AppHub"}},
	// AlloyDB for PostgreSQL (#2191): CloudBurrow's own, gRPC and JSON on
	// one port; v1beta and v1alpha are bridged onto v1, and its Locations
	// and Operations mixins are other areas' rows.
	{Key: "alloydb", Title: "AlloyDB for PostgreSQL (v1)", Own: true, Services: []string{"google.cloud.alloydb.v1.AlloyDBAdmin"}},
	// Filestore (#2192): CloudBurrow's own, gRPC and JSON on one port; its
	// Locations and Operations mixins are other areas' rows.
	{Key: "filestore", Title: "Filestore (v1)", Own: true, Services: []string{"google.cloud.filestore.v1.CloudFilestoreManager"}},
	// Filestore v1beta1 (#2194): multishare instances and their shares,
	// on the same port; the rest is v1's.
	{Key: "filestorev1beta1", Title: "Filestore (v1beta1)", Own: true, Services: []string{"google.cloud.filestore.v1beta1.CloudFilestoreManager"}},
	// Cloud Trace (#2118): CloudBurrow's own, v1 and v2 gRPC and JSON on
	// one port, beside OTLP's ingestion (not a googleapis service).
	{Key: "trace", Title: "Cloud Trace API (v1 and v2)", Own: true,
		Services: []string{"google.devtools.cloudtrace.v1.TraceService", "google.devtools.cloudtrace.v2.TraceService"}},
	// Serverless VPC Access (#2140): CloudBurrow's own, JSON on the Compute
	// Engine port; its Locations and Operations mixins are other areas'
	// rows.
	{Key: "vpcaccess", Title: "Serverless VPC Access (v1)", Own: true, Services: []string{"google.cloud.vpcaccess.v1.VpcAccessService"}},
	// Certificate Manager and Identity-Aware Proxy (#2160): CloudBurrow's
	// own, JSON on the Compute Engine port; Certificate Manager's Locations
	// and Operations mixins are other areas' rows.
	{Key: "certificatemanager", Title: "Certificate Manager (v1)", Own: true, Services: []string{"google.cloud.certificatemanager.v1.CertificateManager"}},
	// Network Security (#2160): CloudBurrow's own, JSON on the Compute
	// Engine port, gRPC and JSON; the parts Cloud Load Balancing, Cloud
	// Armor and Secure Web Proxy read (TLS policies, authorization
	// policies, backend authentication configs, address groups, gateway
	// security policies). Its Locations and Operations mixins are other
	// areas' rows.
	{Key: "networksecurity", Title: "Network Security (v1)", Own: true, Services: []string{"google.cloud.networksecurity.v1.NetworkSecurity",
		"google.cloud.networksecurity.v1.AddressGroupService", "google.cloud.networksecurity.v1.OrganizationAddressGroupService"}},
	// Network Services (#2160): CloudBurrow's own, JSON on the Compute
	// Engine port; Secure Web Proxy's gateways and Service Extensions'
	// authorization extensions. Its Locations and Operations mixins are
	// other areas' rows.
	{Key: "networkservices", Title: "Network Services (v1)", Own: true,
		Services: []string{"google.cloud.networkservices.v1.NetworkServices", "google.cloud.networkservices.v1.DepService"}},
	// Service Directory (#2357): CloudBurrow's own, gRPC and JSON on the
	// Compute Engine port, v1 and v1beta1 over the same records; its
	// Locations mixin is another area's row.
	{Key: "servicedirectory", Title: "Service Directory (v1)", Own: true, Services: []string{
		"google.cloud.servicedirectory.v1.RegistrationService", "google.cloud.servicedirectory.v1.LookupService"}},
	{Key: "servicedirectoryv1beta1", Title: "Service Directory (v1beta1)", Own: true, Services: []string{
		"google.cloud.servicedirectory.v1beta1.RegistrationService", "google.cloud.servicedirectory.v1beta1.LookupService"}},
	{Key: "iap", Title: "Identity-Aware Proxy (v1)", Own: true,
		Services: []string{"google.cloud.iap.v1.IdentityAwareProxyAdminService", "google.cloud.iap.v1.IdentityAwareProxyOAuthService"}},
	{Key: "workflows", Title: "Workflows and Workflow Executions (v1)", Own: true,
		Services: []string{"google.cloud.workflows.v1.Workflows", "google.cloud.workflows.executions.v1.Executions"}},
	// The Kubernetes Engine API (#1913): CloudBurrow's own, gRPC and JSON
	// on one port, each cluster a kind cluster of its own.
	{Key: "gke", Title: "Kubernetes Engine API (v1)", Own: true, Services: []string{"google.container.v1.ClusterManager"}},
	// BigQuery sharing, formerly Analytics Hub (#1960): CloudBurrow's own,
	// gRPC and JSON on one port; its subscriptions make linked datasets in
	// the instance's BigQuery.
	{Key: "analyticshub", Title: "BigQuery sharing (Analytics Hub) API (v1)", Own: true, Services: []string{"google.cloud.bigquery.analyticshub.v1.AnalyticsHubService"}},
	// The Data Lineage API (#2783): CloudBurrow's own, gRPC and JSON on
	// one port beside BigQuery; Dataform's invocations send it their
	// OpenLineage events.
	{Key: "datalineage", Title: "Data Lineage API (v1)", Own: true, Services: []string{"google.cloud.datacatalog.lineage.v1.Lineage",
		"google.cloud.datacatalog.lineage.configmanagement.v1.ConfigManagementService"}},
	// Cloud Monitoring (#1939, #1964): CloudBurrow's own, gRPC and JSON on
	// one port, with the Dashboards API v1 beside v3. The Query service
	// (MQL) is not registered and answers UNIMPLEMENTED.
	{Key: "monitoring", Title: "Cloud Monitoring API (v3) and Dashboards API (v1)", Own: true, Services: []string{"google.monitoring.v3.MetricService",
		"google.monitoring.v3.AlertPolicyService", "google.monitoring.v3.NotificationChannelService", "google.monitoring.v3.UptimeCheckService",
		"google.monitoring.v3.GroupService", "google.monitoring.v3.ServiceMonitoringService", "google.monitoring.v3.SnoozeService",
		"google.monitoring.v3.QueryService", "google.monitoring.dashboard.v1.DashboardsService"}},
	// The BigQuery Data Transfer Service (#1948): CloudBurrow's own, gRPC
	// and JSON on one port. Its Locations mixin is the row other areas list.
	{Key: "datatransfer", Title: "BigQuery Data Transfer Service (v1)", Own: true, Services: []string{"google.cloud.bigquery.datatransfer.v1.DataTransferService"}},
}

// workloadIdentityMethods is every workload identity pool method of the
// IAM v1 discovery document, and sts.token, from the server's own table.
func workloadIdentityMethods() []string {
	var out []string
	for id := range rmsvc.WorkloadIdentityMethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// cloudidentityMethods is every method of the cloudidentity v1 discovery
// document, from the server's own table.
func cloudidentityMethods() []string {
	var out []string
	for id := range rmsvc.CloudIdentityMethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// backupdrStatuses is every method of the backupdr v1 discovery document,
// true for the ones internal/service/backupdr serves. backups.restore
// restores a Compute Engine VM's or disk's backup since #2075 (a Cloud SQL
// backup is restored by Cloud SQL). Patches,
// plan revisions, the fetch and reference views and operations.cancel and
// delete are served since #1462, resourceBackupConfigs.list (Cloud SQL
// instances) since #1501, resourceBackupConfigs.fetch (a project's, a
// folder's and the organization's), trials and msComplianceMetadata since
// #1536, management servers and serviceConfig.initialize since #1524; the
// appliance's data source methods answer 501 naming why they cannot be
// built (reasons.json says why).
var backupdrStatuses = map[string]bool{
	"backupdr.folders.locations.resourceBackupConfigs.fetch":                            true,
	"backupdr.organizations.locations.resourceBackupConfigs.fetch":                      true,
	"backupdr.projects.locations.backupPlanAssociations.create":                         true,
	"backupdr.projects.locations.backupPlanAssociations.delete":                         true,
	"backupdr.projects.locations.backupPlanAssociations.fetchForResourceType":           true,
	"backupdr.projects.locations.backupPlanAssociations.get":                            true,
	"backupdr.projects.locations.backupPlanAssociations.list":                           true,
	"backupdr.projects.locations.backupPlanAssociations.patch":                          true,
	"backupdr.projects.locations.backupPlanAssociations.triggerBackup":                  true,
	"backupdr.projects.locations.backupPlans.create":                                    true,
	"backupdr.projects.locations.backupPlans.delete":                                    true,
	"backupdr.projects.locations.backupPlans.get":                                       true,
	"backupdr.projects.locations.backupPlans.list":                                      true,
	"backupdr.projects.locations.backupPlans.patch":                                     true,
	"backupdr.projects.locations.backupPlans.revisions.get":                             true,
	"backupdr.projects.locations.backupPlans.revisions.list":                            true,
	"backupdr.projects.locations.backupVaults.create":                                   true,
	"backupdr.projects.locations.backupVaults.dataSources.abandonBackup":                false,
	"backupdr.projects.locations.backupVaults.dataSources.backups.delete":               true,
	"backupdr.projects.locations.backupVaults.dataSources.backups.fetchForResourceType": true,
	"backupdr.projects.locations.backupVaults.dataSources.backups.get":                  true,
	"backupdr.projects.locations.backupVaults.dataSources.backups.list":                 true,
	"backupdr.projects.locations.backupVaults.dataSources.backups.patch":                true,
	"backupdr.projects.locations.backupVaults.dataSources.backups.restore":              true,
	"backupdr.projects.locations.backupVaults.dataSources.fetchAccessToken":             false,
	"backupdr.projects.locations.backupVaults.dataSources.finalizeBackup":               false,
	"backupdr.projects.locations.backupVaults.dataSources.get":                          true,
	"backupdr.projects.locations.backupVaults.dataSources.initiateBackup":               false,
	"backupdr.projects.locations.backupVaults.dataSources.list":                         true,
	"backupdr.projects.locations.backupVaults.dataSources.patch":                        true,
	"backupdr.projects.locations.backupVaults.dataSources.remove":                       false,
	"backupdr.projects.locations.backupVaults.dataSources.setInternalStatus":            false,
	"backupdr.projects.locations.backupVaults.delete":                                   true,
	"backupdr.projects.locations.backupVaults.fetchUsable":                              true,
	"backupdr.projects.locations.backupVaults.get":                                      true,
	"backupdr.projects.locations.backupVaults.list":                                     true,
	"backupdr.projects.locations.backupVaults.patch":                                    true,
	"backupdr.projects.locations.backupVaults.testIamPermissions":                       true,
	"backupdr.projects.locations.dataSourceReferences.fetchForResourceType":             true,
	"backupdr.projects.locations.dataSourceReferences.get":                              true,
	"backupdr.projects.locations.dataSourceReferences.list":                             true,
	"backupdr.projects.locations.get":                                                   true,
	"backupdr.projects.locations.getTrial":                                              true,
	"backupdr.projects.locations.list":                                                  true,
	"backupdr.projects.locations.managementServers.create":                              true,
	"backupdr.projects.locations.managementServers.delete":                              true,
	"backupdr.projects.locations.managementServers.get":                                 true,
	"backupdr.projects.locations.managementServers.getIamPolicy":                        true,
	"backupdr.projects.locations.managementServers.list":                                true,
	"backupdr.projects.locations.managementServers.msComplianceMetadata":                true,
	"backupdr.projects.locations.managementServers.setIamPolicy":                        true,
	"backupdr.projects.locations.managementServers.testIamPermissions":                  true,
	"backupdr.projects.locations.operations.cancel":                                     true,
	"backupdr.projects.locations.operations.delete":                                     true,
	"backupdr.projects.locations.operations.get":                                        true,
	"backupdr.projects.locations.operations.list":                                       true,
	"backupdr.projects.locations.resourceBackupConfigs.fetch":                           true,
	"backupdr.projects.locations.resourceBackupConfigs.list":                            true,
	"backupdr.projects.locations.serviceConfig.initialize":                              true,
	"backupdr.projects.locations.trial.end":                                             true,
	"backupdr.projects.locations.trial.subscribe":                                       true,
}

// backupdrMethods is backupdrStatuses' methods, sorted.
func backupdrMethods() []string {
	var out []string
	for id := range backupdrStatuses {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// pubsubIAMMethods are Pub/Sub's IAM methods, as discovery IDs:
// pubsub.projects.topics.getIamPolicy and so on.
func pubsubIAMMethods() []string {
	var out []string
	for _, kind := range []string{"schemas", "snapshots", "subscriptions", "topics"} {
		for _, m := range []string{"getIamPolicy", "setIamPolicy", "testIamPermissions"} {
			out = append(out, "pubsub.projects."+kind+"."+m)
		}
	}
	return out
}

// serviceusageMethods is every method of the serviceusage v1 discovery
// document, from the server's own table (internal/service/serviceusage).
func serviceusageMethods() []string {
	var out []string
	for id := range serviceusagesvc.MethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// storageJobsMethods is every method of the three companion APIs, from the
// server's own table (internal/service/storagejobs).
func storageJobsMethods() []string {
	var out []string
	for id := range storagejobssvc.MethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// apikeysMethods is every method of the apikeys v2 discovery document, from
// the server's own table (internal/service/apikeys).
func apikeysMethods() []string {
	var out []string
	for id := range apikeyssvc.MethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// computeMethods is every method of the Compute Engine resources served,
// from the server's own table (internal/service/compute).
func computeMethods() []string {
	var out []string
	for id := range computesvc.MethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// sqladminMethods is every method of the sqladmin v1 discovery document.
func sqladminMethods() []string {
	var out []string
	for id := range sqladminsvc.MethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// bigqueryMethods is every method of the official generated BigQuery client,
// as its discovery ID: bigquery.<resource>.<method>, such as
// bigquery.jobs.insert. Each resource is a *XService field of bqv2.Service,
// and each of its exported methods is one API method.
func bigqueryMethods() []string {
	lower := func(s string) string { return strings.ToLower(s[:1]) + s[1:] }
	var out []string
	svc := reflect.TypeOf(bqv2.Service{})
	for i := 0; i < svc.NumField(); i++ {
		f := svc.Field(i)
		if !f.IsExported() || f.Type.Kind() != reflect.Pointer || !strings.HasSuffix(f.Type.Elem().Name(), "Service") {
			continue
		}
		for j := 0; j < f.Type.NumMethod(); j++ {
			out = append(out, "bigquery."+lower(f.Name)+"."+lower(f.Type.Method(j).Name))
		}
	}
	// The BigQuery Connection API (#1755), served on the BigQuery
	// front's port, by its discovery IDs.
	out = append(out, discoveryMethods("bigqueryconnection", reflect.TypeOf(bqconnection.Service{}))...)
	// The BigQuery Reservation API (#2193), on the same port.
	out = append(out, discoveryMethods("bigqueryreservation", reflect.TypeOf(bqreservation.Service{}))...)
	sort.Strings(out)
	return out
}

// discoveryMethods is every method of a generated google.golang.org/api
// client, as its discovery ID: <api>.<resource>[.<resource>...].<method>,
// such as run.namespaces.services.list. Resources nest as *XService fields.
func discoveryMethods(api string, svc reflect.Type) []string {
	lower := func(s string) string { return strings.ToLower(s[:1]) + s[1:] }
	var out []string
	var walk func(prefix string, t reflect.Type)
	walk = func(prefix string, t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() || f.Type.Kind() != reflect.Pointer || !strings.HasSuffix(f.Type.Elem().Name(), "Service") {
				continue
			}
			p := prefix + "." + lower(f.Name)
			for j := 0; j < f.Type.NumMethod(); j++ {
				out = append(out, p+"."+lower(f.Type.Method(j).Name))
			}
			walk(p, f.Type.Elem())
		}
	}
	walk(api, svc)
	sort.Strings(out)
	return out
}

// storageMethods is every JSON API method of the discovery document.
func storageMethods() []string {
	var out []string
	for id := range gcs.MethodStatuses() {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Registry statuses.
const (
	regImplemented   = "implemented"
	regUnimplemented = "unimplemented"
	regNotServed     = "not-served"
)

// Row is one method's classification.
type Row struct {
	Method string   `json:"method"`
	Status string   `json:"status"`
	Tests  []string `json:"tests,omitempty"` // file.go:line FuncName
	Note   string   `json:"note,omitempty"`
	// Unverified are the error codes a test asserts for this method that
	// Google does not document: implemented as the most plausible code,
	// and labelled until a recorded observation pins them.
	Unverified []Unverified `json:"unverified,omitempty"`
}

// Unverified is one `// unverified:` claim: a code asserted, not known.
type Unverified struct {
	Code string `json:"code"`
	Case string `json:"case"`
	Test string `json:"test"` // path:line FuncName
}

// Page is one area's rows.
type Page struct {
	Key, Title string
	Rows       []Row
}

func main() {
	check := flag.Bool("check", false, "fail instead of writing when docs/coverage is stale")
	root := flag.String("root", ".", "repository root")
	flag.Parse()
	pages, err := build(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "coverage:", err)
		os.Exit(1)
	}
	files := render(pages)
	stale := 0
	for name, want := range files {
		path := filepath.Join(*root, "docs", "coverage", name)
		if *check {
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
				fmt.Fprintf(os.Stderr, "coverage: %s is stale; run `go run ./tools/coverage` and commit it\n", path)
				stale++
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "coverage:", err)
			os.Exit(1)
		}
		if err := os.WriteFile(path, want, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "coverage:", err)
			os.Exit(1)
		}
	}
	if stale > 0 {
		os.Exit(1)
	}
}

// methodsOf lists an area's methods, as Service/Method.
func methodsOf(a area) ([]string, error) {
	if a.Methods != nil {
		return append([]string(nil), a.Methods...), nil
	}
	var sds []protoreflect.ServiceDescriptor
	for _, name := range a.Services {
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		sds = append(sds, d.(protoreflect.ServiceDescriptor))
	}
	if a.Package != "" {
		protoregistry.GlobalFiles.RangeFilesByPackage(protoreflect.FullName(a.Package), func(f protoreflect.FileDescriptor) bool {
			for i := 0; i < f.Services().Len(); i++ {
				sds = append(sds, f.Services().Get(i))
			}
			return true
		})
	}
	out := append([]string(nil), a.Extra...)
	for _, sd := range sds {
		for i := 0; i < sd.Methods().Len(); i++ {
			out = append(out, string(sd.FullName())+"/"+string(sd.Methods().Get(i).Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

// annotation is one `// covers:` claim.
type annotation struct {
	method, test string
	refused      bool // "(unimplemented)": the test proves it is refused
}

var coversLine = regexp.MustCompile(`^//\s*covers:\s*(.+)$`)

// unverifiedLine is `// unverified: <Service>/<Method> <CODE>: <case>` for a
// gRPC method, or `// unverified: <method-id> <HTTP status>: <case>` for a
// Cloud Storage JSON API method (storage.buckets.delete 409: ...), whose
// errors are HTTP statuses, not gRPC codes (#490).
var unverifiedLine = regexp.MustCompile(`^//\s*unverified:\s*(.*)$`)
var unverifiedBody = regexp.MustCompile(`^(\S+/\S+)\s+([A-Z_]+):\s*(\S.*)$`)
var unverifiedHTTPBody = regexp.MustCompile(`^(storage\.[A-Za-z.]+)\s+([0-9]{3}):\s*(\S.*)$`)

// unverifiedAnn is one parsed `// unverified:` line.
type unverifiedAnn struct {
	method string
	Unverified
}

// unverifiedAnnotations reads every `// unverified:` line in the compat
// tests and in the in-process tests under internal/service, where a case
// that needs a fake clock can only be reached. Like covers:, each must be in
// a Test function's doc comment and name a real gRPC code.
func unverifiedAnnotations(root string) ([]unverifiedAnn, error) {
	files, err := filepath.Glob(filepath.Join(root, "test", "compat", "*_test.go"))
	if err != nil {
		return nil, err
	}
	_ = filepath.WalkDir(filepath.Join(root, "internal", "service"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, "_test.go") {
			files = append(files, p)
		}
		return nil
	})
	var out []unverifiedAnn
	var problems []string
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		rel = filepath.ToSlash(rel)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		attached := map[*ast.Comment]bool{}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Doc == nil {
				continue
			}
			for _, c := range fn.Doc.List {
				m := unverifiedLine.FindStringSubmatch(c.Text)
				if m == nil {
					continue
				}
				attached[c] = true
				at := fset.Position(c.Pos())
				if !strings.HasPrefix(fn.Name.Name, "Test") {
					problems = append(problems, fmt.Sprintf("%s: unverified: on %s, which is not a test", at, fn.Name.Name))
					continue
				}
				body := strings.TrimSpace(m[1])
				b := unverifiedBody.FindStringSubmatch(body)
				switch {
				case b != nil:
					if _, ok := rpccode.Code_value[b[2]]; !ok {
						problems = append(problems, fmt.Sprintf("%s: unverified: %q is not a gRPC code name", at, b[2]))
						continue
					}
				case unverifiedHTTPBody.MatchString(body):
					b = unverifiedHTTPBody.FindStringSubmatch(body)
					if n, _ := strconv.Atoi(b[2]); http.StatusText(n) == "" {
						problems = append(problems, fmt.Sprintf("%s: unverified: %s is not an HTTP status", at, b[2]))
						continue
					}
				default:
					problems = append(problems, fmt.Sprintf("%s: unverified: must be \"<Service>/<Method> <CODE>: <case>\" or \"storage.<resource>.<method> <HTTP status>: <case>\"", at))
					continue
				}
				pos := fset.Position(fn.Pos())
				out = append(out, unverifiedAnn{method: b[1], Unverified: Unverified{
					Code: b[2], Case: b[3], Test: fmt.Sprintf("%s:%d %s", rel, pos.Line, fn.Name.Name)}})
			}
		}
		for _, g := range file.Comments {
			for _, c := range g.List {
				if unverifiedLine.MatchString(c.Text) && !attached[c] {
					problems = append(problems, fmt.Sprintf("%s: unverified: outside a test function's doc comment", fset.Position(c.Pos())))
				}
			}
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("bad annotations:\n  %s", strings.Join(problems, "\n  "))
	}
	return out, nil
}

// annotations reads every `// covers:` line in test/compat. Each must be in
// the doc comment of a Test function: one anywhere else is an error, since
// it would claim coverage for no test at all.
func annotations(root string) ([]annotation, error) {
	files, err := filepath.Glob(filepath.Join(root, "test", "compat", "*_test.go"))
	if err != nil {
		return nil, err
	}
	var out []annotation
	var problems []string
	for _, f := range files {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		attached := map[*ast.Comment]bool{}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Doc == nil {
				continue
			}
			for _, c := range fn.Doc.List {
				m := coversLine.FindStringSubmatch(c.Text)
				if m == nil {
					continue
				}
				attached[c] = true
				if !strings.HasPrefix(fn.Name.Name, "Test") {
					problems = append(problems, fmt.Sprintf("%s: covers: on %s, which is not a test", fset.Position(c.Pos()), fn.Name.Name))
					continue
				}
				pos := fset.Position(fn.Pos())
				ref := fmt.Sprintf("test/compat/%s:%d %s", filepath.Base(f), pos.Line, fn.Name.Name)
				for _, item := range strings.Split(m[1], ",") {
					item = strings.TrimSpace(item)
					refused := strings.HasSuffix(item, "(unimplemented)")
					item = strings.TrimSpace(strings.TrimSuffix(item, "(unimplemented)"))
					out = append(out, annotation{method: item, test: ref, refused: refused})
				}
			}
		}
		for _, g := range file.Comments {
			for _, c := range g.List {
				if coversLine.MatchString(c.Text) && !attached[c] {
					problems = append(problems, fmt.Sprintf("%s: covers: outside a test function's doc comment", fset.Position(c.Pos())))
				}
			}
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("bad annotations:\n  %s", strings.Join(problems, "\n  "))
	}
	return out, nil
}

func loadRegistry(root string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(root, "tools", "coverage", "registry.json"))
	if err != nil {
		return nil, err
	}
	var r map[string]string
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("registry.json: %w", err)
	}
	// Storage's registry is the server's own method table, so a method moves
	// to implemented in the same change that builds it.
	for id, isBuilt := range gcs.MethodStatuses() {
		if isBuilt {
			r[id] = regImplemented
		} else {
			r[id] = regUnimplemented
		}
	}
	// The Cloud SQL Admin API's too (#1301), and Service Usage's (#1352).
	// And Cloud Run v1's (#1533).
	for _, statuses := range []map[string]bool{sqladminsvc.MethodStatuses(), serviceusagesvc.MethodStatuses(), apikeyssvc.MethodStatuses(), firebaserulessvc.MethodStatuses(), computesvc.MethodStatuses(), storagejobssvc.MethodStatuses(), backupdrStatuses, runadapter.V1MethodStatuses(),
		rmsvc.CloudIdentityMethodStatuses(), rmsvc.WorkloadIdentityMethodStatuses(), siteverificationsvc.MethodStatuses(), loggingsvc.ObservabilityMethodStatuses()} {
		for id, isBuilt := range statuses {
			if isBuilt {
				r[id] = regImplemented
			} else {
				r[id] = regUnimplemented
			}
		}
	}
	return r, nil
}

// loadReasons reads tools/coverage/reasons.json: why a method CloudBurrow
// refuses (Unimplemented), or serves with no official-SDK test that can
// reach it (Implemented), stays so (#1530). The coverage page shows it, so
// a gap names its cause. A reason on any other row is an error.
func loadReasons(root string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(root, "tools", "coverage", "reasons.json"))
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var r map[string]string
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("reasons.json: %w", err)
	}
	return r, nil
}

func build(root string) ([]Page, error) {
	reg, err := loadRegistry(root)
	if err != nil {
		return nil, err
	}
	reasons, err := loadReasons(root)
	if err != nil {
		return nil, err
	}
	anns, err := annotations(root)
	if err != nil {
		return nil, err
	}
	byMethod := map[string][]annotation{}
	for _, a := range anns {
		byMethod[a.method] = append(byMethod[a.method], a)
	}
	unv, err := unverifiedAnnotations(root)
	if err != nil {
		return nil, err
	}
	unverifiedBy := map[string][]Unverified{}
	for _, u := range unv {
		unverifiedBy[u.method] = append(unverifiedBy[u.method], u.Unverified)
	}

	var problems []string
	known := map[string]bool{}
	var pages []Page
	for _, a := range areas {
		methods, err := methodsOf(a)
		if err != nil {
			return nil, err
		}
		p := Page{Key: a.Key, Title: a.Title}
		for _, m := range methods {
			known[m] = true
			row := Row{Method: m}
			var tests []string
			refusedOnly := true
			for _, an := range byMethod[m] {
				tests = append(tests, an.test)
				refusedOnly = refusedOnly && an.refused
			}
			sort.Strings(tests)
			row.Tests = tests
			row.Unverified = unverifiedBy[m]
			sort.Slice(row.Unverified, func(i, j int) bool {
				a, b := row.Unverified[i], row.Unverified[j]
				return a.Code+a.Case+a.Test < b.Code+b.Case+b.Test
			})
			status, inReg := reg[m]
			switch {
			case a.Own && !inReg:
				problems = append(problems, fmt.Sprintf("%s has no registry entry: classify it in tools/coverage/registry.json", m))
			case !a.Own && inReg:
				problems = append(problems, fmt.Sprintf("%s is upstream-backed: only an annotated compat test can classify it", m))
			}
			switch {
			case status == regNotServed:
				row.Status, row.Note = "Not served", "the service is not registered on any port"
			case status == regUnimplemented:
				row.Status, row.Note = "Unimplemented", "returns UNIMPLEMENTED (in-process check)"
				for _, an := range byMethod[m] {
					if !an.refused {
						problems = append(problems, fmt.Sprintf("%s: %s claims to cover %s, which is unimplemented; mark it (unimplemented)", an.test, an.test, m))
					}
				}
			case len(tests) > 0 && refusedOnly:
				row.Status, row.Note = "Refused", "an official-SDK test proves it is refused"
				if a.Own {
					// Only an upstream emulator refuses what the registry
					// cannot speak for; CloudBurrow's own refusals are
					// registry entries, checked in-process.
					problems = append(problems, fmt.Sprintf("%s marks %s (unimplemented), but the registry says implemented", tests[0], m))
				}
			case len(tests) > 0:
				row.Status = "Verified"
				for _, an := range byMethod[m] {
					if an.refused {
						problems = append(problems, fmt.Sprintf("%s marks %s (unimplemented), but the registry says implemented", an.test, m))
					}
				}
			case status == regImplemented:
				row.Status, row.Note = "Implemented", "no official-SDK test proves it yet"
			default:
				row.Status = "Unknown"
			}
			if why, ok := reasons[m]; ok {
				switch row.Status {
				case "Unimplemented":
					row.Note = "returns UNIMPLEMENTED (in-process check): " + why
				case "Implemented":
					row.Note = "no official-SDK test can reach it: " + why
				default:
					problems = append(problems, fmt.Sprintf("reasons.json gives %s a reason, but it is %s: only an Unimplemented or Implemented method has one", m, row.Status))
				}
			}
			p.Rows = append(p.Rows, row)
		}
		pages = append(pages, p)
	}
	for m := range reasons {
		if !known[m] {
			problems = append(problems, fmt.Sprintf("reasons.json entry %s names no method in the proto surface", m))
		}
	}
	for m := range reg {
		if !known[m] {
			problems = append(problems, fmt.Sprintf("registry entry %s names no method in the proto surface", m))
		}
	}
	for m, as := range byMethod {
		if !known[m] {
			problems = append(problems, fmt.Sprintf("%s covers %s, which is not a method of any listed service", as[0].test, m))
		}
	}
	for m, us := range unverifiedBy {
		if !known[m] {
			problems = append(problems, fmt.Sprintf("%s: unverified: %s is not a method of any listed service", us[0].Test, m))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("%d problem(s):\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
	return pages, nil
}

var statusOrder = []string{"Verified", "Refused", "Unimplemented", "Implemented", "Not served", "Unknown"}

func unverifiedCount(p Page) int {
	n := 0
	for _, r := range p.Rows {
		n += len(r.Unverified)
	}
	return n
}

func counts(p Page) map[string]int {
	c := map[string]int{}
	for _, r := range p.Rows {
		c[r.Status]++
	}
	return c
}

func render(pages []Page) map[string][]byte {
	out := map[string][]byte{}
	var readme bytes.Buffer
	readme.WriteString("# API coverage\n\n")
	readme.WriteString("Generated by `go run ./tools/coverage` from the Go proto descriptors, a checked-in registry\n" +
		"(`tools/coverage/registry.json`) and `// covers:` annotations on `test/compat` tests. CI runs\n" +
		"`go run ./tools/coverage -check` and fails when this is stale or an annotation is wrong, and\n" +
		"`tools/coverage/servers_test.go` proves every Unimplemented method returns `codes.Unimplemented`.\n" +
		"Where a method stays Unimplemented, or Implemented with no official-SDK test that can reach it,\n" +
		"`tools/coverage/reasons.json` says why, and its row shows the reason.\n" +
		"Do not edit these files by hand.\n\n")
	readme.WriteString("| Service | RPCs | " + strings.Join(statusOrder, " | ") + " | Unverified codes |\n|---|---|" + strings.Repeat("---|", len(statusOrder)+1) + "\n")
	for _, p := range pages {
		c := counts(p)
		fmt.Fprintf(&readme, "| [%s](%s.md) | %d |", p.Title, p.Key, len(p.Rows))
		for _, s := range statusOrder {
			fmt.Fprintf(&readme, " %d |", c[s])
		}
		fmt.Fprintf(&readme, " %d |\n", unverifiedCount(p))

		var b bytes.Buffer
		fmt.Fprintf(&b, "# %s\n\n", p.Title)
		b.WriteString("Generated by `go run ./tools/coverage`; see [the summary](README.md) for what each status means.\n\n")
		var parts []string
		for _, s := range statusOrder {
			if c[s] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", c[s], strings.ToLower(s)))
			}
		}
		fmt.Fprintf(&b, "%d methods: %s.\n\n", len(p.Rows), strings.Join(parts, ", "))
		b.WriteString("| Method | Status | Evidence |\n|---|---|---|\n")
		for _, r := range p.Rows {
			var ev []string
			for _, t := range r.Tests {
				fileLine, fn, _ := strings.Cut(t, " ")
				file, line, _ := strings.Cut(fileLine, ":")
				ev = append(ev, fmt.Sprintf("[`%s`](../../%s#L%s)", fn, file, line))
			}
			if r.Note != "" {
				ev = append(ev, r.Note)
			}
			// The call is verified; the code it answers with is not.
			if n := len(r.Unverified); n > 0 && r.Status == "Verified" {
				ev = append(ev, fmt.Sprintf("%d error code(s) UNVERIFIED", n))
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n", r.Method, r.Status, strings.Join(ev, "; "))
		}
		if unverifiedCount(p) > 0 {
			b.WriteString("\n## Unverified error codes\n\n" +
				"Codes these tests assert that Google does not document. Each is the most plausible code, and\n" +
				"stays UNVERIFIED until a recorded observation pins it (see test/compat/README.md).\n\n" +
				"| Method | Code | Case | Test |\n|---|---|---|---|\n")
			for _, r := range p.Rows {
				for _, u := range r.Unverified {
					fileLine, fn, _ := strings.Cut(u.Test, " ")
					file, line, _ := strings.Cut(fileLine, ":")
					fmt.Fprintf(&b, "| `%s` | `%s` | %s | [`%s`](../../%s#L%s) |\n", r.Method, u.Code, u.Case, fn, file, line)
				}
			}
		}
		out[p.Key+".md"] = b.Bytes()
	}
	readme.WriteString("\n**Statuses.** *Verified*: an official-SDK compat test, linked, exercises it. *Refused*: a compat\n" +
		"test proves the upstream emulator refuses it. *Unimplemented*: CloudBurrow returns `UNIMPLEMENTED`, proven\n" +
		"in-process. *Implemented*: served, with no official-SDK test yet. *Not served*: not registered on any port.\n" +
		"*Unknown*: an upstream-backed method no test covers, so nothing is claimed. *Unverified codes*: error codes a\n" +
		"test asserts that Google does not document (`// unverified:`), listed on each service's page.\n")
	out["README.md"] = readme.Bytes()

	type jsonPage struct {
		Key, Title string
		Counts     map[string]int `json:"counts"`
		Rows       []Row          `json:"rows"`
	}
	var js []jsonPage
	for _, p := range pages {
		js = append(js, jsonPage{p.Key, p.Title, counts(p), p.Rows})
	}
	b, _ := json.MarshalIndent(js, "", "  ")
	out["coverage.json"] = append(b, '\n')
	return out
}
