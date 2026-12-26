package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/localtls"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/unserved"
)

// `cloudburrow gcloud-setup` and `gcloud-teardown` (#305): a gcloud
// configuration of this instance's own, so gcloud reaches CloudBurrow in any
// shell that selects it, rather than only in one that evaluated `env`.
//
// The configuration is written as the file gcloud keeps it in —
// <config dir>/configurations/config_cloudburrow-<name> — rather than through
// `gcloud config`, so setup needs no gcloud and cannot touch anything else:
// not active_config, not the default configuration, not any other. It is
// selected per shell with CLOUDSDK_ACTIVE_CONFIG_NAME, which setup prints and
// teardown unsets. The file carries a marker, and teardown removes only a
// file that has it.

const gcloudMarker = "# Written by `cloudburrow gcloud-setup`; `cloudburrow gcloud-teardown` removes it."

// resourceManagerService keys Resource Manager, which is always served and
// so is not one of the services --services selects.
const resourceManagerService config.Service = "resourcemanager"

// serviceUsageService keys Service Usage, always served beside it (#1352).
const serviceUsageService config.Service = "serviceusage"

// gcloudEndpoint is one row of gcloudVerified.
type gcloudEndpoint = struct {
	service  config.Service
	property string
	path     string
	// always is set for an endpoint served whatever --services selects.
	always bool
	// regional is set for an API some of whose gcloud commands call
	// {location}-{host}, deriving the host from this override. On a
	// loopback bind the host is then {property}.localhost, so the prefixed
	// name still resolves to loopback (RFC 6761), where {location}-127.0.0.1
	// resolves to nothing.
	regional bool
}

// gcloudVerified are the services whose gcloud use docs/compatibility.md
// marks Verified; no other endpoint is written, so gcloud never believes a
// service is local that has not been shown to work.
var gcloudVerified = []gcloudEndpoint{
	{config.ServiceStorage, "storage", "/storage/v1/", false, false},
	{config.ServicePubSub, "pubsub", "/", false, false},
	// Cloud KMS (#426): gcloud's apitools client appends v1/ itself, and
	// TestGcloudKMS drives keyrings, keys and versions through it.
	{config.ServiceKMS, "cloudkms", "/", false, false},
	// The Cloud KMS Inventory API (#2053), on the Cloud KMS port; gcloud
	// kms inventory appends v1/. TestGcloudKMSInventory drives list-keys,
	// get-protected-resources-summary and search-protected-resources.
	{config.ServiceKMS, "kmsinventory", "/", false, false},
	// Secret Manager and Cloud Tasks (#590): JSON on the gRPC port, v1/ and
	// v2/ appended by gcloud. TestGcloudSecrets drives secrets and versions;
	// TestGcloudTasks drives queues and, since tasks are transcoded (#591),
	// tasks.
	{config.ServiceSecrets, "secretmanager", "/", false, false},
	{config.ServiceTasks, "cloudtasks", "/", false, false},
	// Cloud Scheduler and Cloud Logging (#591): JSON on the gRPC port
	// through the shared transcoder, v1/ and v2/ appended by gcloud.
	// TestGcloudScheduler drives jobs (with --location: gcloud otherwise
	// looks for an App Engine app); TestGcloudLogging writes, reads, lists
	// and deletes logs.
	{config.ServiceScheduler, "cloudscheduler", "/", false, false},
	{config.ServiceLogging, "logging", "/", false, false},
	// The Observability API (#2020): gcloud observability scopes describe
	// and update call v1, which gcloud appends, served on the Logging port
	// beside the log scopes a scope's logScope names. TestGcloudObservabilityScopes
	// drives them.
	{config.ServiceLogging, "observability", "/", false, false},
	// Resource Manager (#682): gcloud's projects commands call the v1 REST
	// API, served since #301 on the Resource Manager port beside v3.
	// TestGcloudProjectsThroughGcloudSetup drives list, create, describe and
	// delete through this override alone. Tag bindings and effective tags
	// given --location call {location}-cloudresourcemanager (#1350), which
	// TestGcloudRegionalTagBindings drives.
	{resourceManagerService, "cloudresourcemanager", "/", true, true},
	// IAM custom roles (#1743): gcloud iam roles calls iam.googleapis.com
	// v1, served on the Resource Manager port. TestGcloudIAMCustomRoles
	// drives create, describe, list, update, delete and undelete.
	{resourceManagerService, "iam", "/", true, false},
	// Cloud Identity groups (#1812): gcloud identity groups calls
	// cloudidentity.googleapis.com v1, served on the Resource Manager port.
	// TestGcloudIdentityGroups drives groups create, describe, list,
	// delete and memberships add, list and delete.
	{resourceManagerService, "cloudidentity", "/", true, false},
	// Policy Troubleshooter (#1879): gcloud policy-troubleshoot iam calls
	// v2alpha1 iam:troubleshoot, served on the Resource Manager port.
	// TestGcloudPolicyTroubleshoot drives a denied and a granted check.
	{resourceManagerService, "policytroubleshooter", "/", true, false},
	// Cloud Asset Inventory's IAM policy analysis (#2112).
	{resourceManagerService, "cloudasset", "/", true, false},
	// The Organization Policy API v2 (#1890): gcloud org-policies calls
	// orgpolicy.googleapis.com v2, served on the Resource Manager port.
	// TestGcloudOrgPolicies drives set-policy, describe (--effective),
	// list and delete.
	{resourceManagerService, "orgpolicy", "/", true, false},
	// The Cloud Quotas API (#2030): gcloud quotas info, preferences and
	// adjuster settings call v1 on the Resource Manager port.
	// TestGcloudQuotas drives info list and describe and preferences
	// create, describe, list and update.
	{resourceManagerService, "cloudquotas", "/", true, false},
	// Cloud Billing (#2109): gcloud billing accounts and projects call
	// cloudbilling v1 on the Resource Manager port. TestGcloudBilling
	// drives accounts list, describe and get-iam-policy, and projects
	// link, describe, list and unlink. gcloud billing budgets calls
	// billingbudgets, which gcloud 593.0.0 has no override for
	// (unserved.GcloudUnoverridable), so no configuration points it here.
	{resourceManagerService, "cloudbilling", "/", true, false},
	// Service Usage (#1352): gcloud services list, enable and disable call
	// v1, which gcloud appends. TestGcloudServices drives them.
	{serviceUsageService, "serviceusage", "/", true, false},
	// The API Keys API (#1915): gcloud services api-keys calls v2, which
	// gcloud appends. TestGcloudServicesAPIKeys drives create, list,
	// describe, get-key-string, update, lookup, delete and undelete.
	{apiKeysService, "apikeys", "/", true, false},
	// The Cloud Storage companion APIs (#1957), served with Cloud Storage:
	// gcloud transfer, gcloud storage batch-operations and gcloud storage
	// insights call v1, which gcloud appends. TestGcloudTransferJobs,
	// TestGcloudStorageBatchOperations and
	// TestGcloudStorageInsightsInventoryReports drive them.
	// The property is `transfer`, not `storagetransfer`: gcloud aliases the
	// API (api_lib/util/apis_util.py), and every gcloud transfer command but
	// `authorize` asks for the client as `transfer`. A `storagetransfer`
	// line is no property, so gcloud ignored it and called Google (#1975).
	{storageTransferService, "transfer", "/", false, false},
	{storageBatchService, "storagebatchoperations", "/", false, false},
	{storageInsightsService, "storageinsights", "/", false, false},
	// Cloud Run (#1293): gcloud run calls the v1 (Knative) API, served on
	// the Run port beside v2. A command given --region calls
	// {region}-{host}, which gcloud derives from this override, so on
	// loopback the host is run.localhost. TestGcloudRunServicesList drives
	// services list, describe and revisions list.
	{config.ServiceRun, "run", "/", false, true},
	// Artifact Registry and Cloud Build (#1347), served on the Run port
	// for `gcloud run deploy --source`, which creates the
	// cloud-run-source-deploy repository and polls the build's Cloud
	// Build operation, and for `gcloud builds submit`.
	// TestGcloudRunDeploySource and TestGcloudBuildsSubmit drive them.
	{config.ServiceRun, "artifactregistry", "/", false, false},
	{config.ServiceRun, "cloudbuild", "/", false, false},
	// Container Analysis (#1912), on the Run port under
	// /containeranalysis/, as its v1 paths are beside Artifact Registry's
	// and Cloud Run v1's; gcloud appends v1/. `gcloud artifacts docker
	// images list --show-occurrences` and `describe
	// --show-package-vulnerability` read it: TestGcloudArtifactsVulnerabilityScanning.
	{config.ServiceRun, "containeranalysis", "/containeranalysis/", false, false},
	// Cloud Functions v2 (#1377), on the Run port; gcloud functions appends
	// v2/. TestGcloudFunctions drives deploy --gen2, describe, list and
	// delete, gated as the Functions tests are.
	{config.ServiceRun, "cloudfunctions", "/", false, false},
	// Secure Source Manager (#1521, #1527), on the Run port under
	// /securesourcemanager/, since its v1 paths are Artifact Registry's;
	// gcloud source-manager appends v1/. TestGcloudSourceManager drives
	// instances and repos create, describe, list, update and delete.
	{config.ServiceRun, "securesourcemanager", "/securesourcemanager/", false, false},
	// Developer Connect (#1546), on the Run port under /developerconnect/
	// beside it; gcloud developer-connect appends v1/.
	// TestGcloudDeveloperConnect drives connections create
	// --secure-source-manager-instance-config, describe, list and delete,
	// and git-repository-links create, describe, list and delete.
	{config.ServiceRun, "developerconnect", "/developerconnect/", false, false},
	// Eventarc (#1877), on the Run port under /eventarc/, since its v1
	// trigger paths are Cloud Build's; gcloud eventarc appends v1/.
	// TestGcloudEventarcTriggers drives triggers create, describe, list,
	// update and delete, and providers list.
	{config.ServiceRun, "eventarc", "/eventarc/", false, false},
	// The Eventarc Publishing API (#1947), under /eventarcpublishing/:
	// gcloud eventarc message-buses publish and channels publish.
	{config.ServiceRun, "eventarcpublishing", "/eventarcpublishing/", false, false},
	// The Cloud SQL Admin API (#1301): gcloud sql appends sql/v1beta4/.
	// TestGcloudSQL drives instances list and describe, and databases and
	// users create, list and delete, with either Cloud SQL service.
	{sqlAdminEndpoint, "sql", "/", false, false},
	// Memorystore for Redis (#1302): the admin API's JSON on its port;
	// gcloud redis appends v1/. TestGcloudRedis creates, describes, lists,
	// updates and deletes an instance, given --region.
	{memorystoreAdminEndpoint, "redis", "/", false, false},
	// Memorystore for Valkey (#1519): memorystore.googleapis.com's JSON on
	// the same port, under /memorystore/ as its paths are redis's; gcloud
	// memorystore appends v1/. TestGcloudMemorystoreValkey creates,
	// describes, lists, updates and deletes an instance.
	{memorystoreAdminEndpoint, "memorystore", "/memorystore/", false, false},
	// The Backup and DR Service (#1433): gcloud backup-dr appends v1/.
	// TestGcloudBackupDR drives vaults, plans, associations, data sources
	// and backups.
	{config.ServiceBackupDR, "backupdr", "/", false, false},
	// Certificate Authority Service (#1834): gcloud privateca appends v1/.
	// TestGcloudPrivateCA drives pools, roots, subordinates, templates,
	// certificates and CRLs.
	{config.ServicePrivateCA, "privateca", "/", false, false},
	// The Kubernetes Engine API (#1913): gcloud container appends v1/.
	// TestGcloudContainerClusters drives clusters create, list, describe,
	// get-credentials and delete.
	{config.ServiceGKE, "container", "/", false, false},
	// The GKE Hub (fleet) API (#2357), on the Kubernetes Engine port under
	// /gkehub/: gcloud container fleet appends v1/, v1beta/ or v1alpha/.
	// TestGcloudFleetServiceDirectory drives memberships and the
	// service-directory feature.
	{config.ServiceGKE, "gkehub", "/gkehub/", false, false},
	// Cloud Monitoring (#1964): gcloud monitoring appends v3/ (policies,
	// channels, uptime, snoozes) and v1/ (dashboards) to the one JSON port.
	// TestGcloudMonitoring drives dashboards, channels and policies.
	{config.ServiceMonitoring, "monitoring", "/", false, false},
	// The Compute Engine API's VPC networking (#1936): gcloud compute
	// takes the override with its version, and sends its calls in
	// batches to /batch/compute/v1 beside it. TestGcloudComputeNetworks
	// drives networks, subnets, firewall-rules and addresses.
	{config.ServiceCompute, "compute", "/compute/v1/", false, false},
	// Cloud DNS (#2350), on the Compute port: gcloud dns takes the
	// override with its version. TestGcloudDNS drives managed-zones,
	// record-sets and record-sets transaction.
	{config.ServiceCompute, "dns", "/dns/v1/", false, false},
	// Service Directory (#2357), at its own port since round 4, as Google
	// serves it at a host of its own: gcloud service-directory appends v1/
	// (or v1beta1/ for its beta commands). TestGcloudServiceDirectory
	// drives namespaces, services, endpoints and locations. The Compute
	// port's /servicedirectory/ answers it too.
	{serviceDirectoryEndpoint, "servicedirectory", "/", false, false},
	// The Network Connectivity API (#2400), on the Compute port: gcloud
	// network-connectivity appends v1/. TestGcloudNetworkConnectivity2400
	// drives hubs, spokes, internal ranges and policy-based routes.
	{config.ServiceCompute, "networkconnectivity", "/", false, false},
	// Workflows (#1986): gcloud workflows calls both APIs on one port and
	// appends v1/. TestGcloudWorkflows drives deploy, run, executions
	// describe and list.
	{config.ServiceWorkflows, "workflows", "/", false, false},
	{config.ServiceWorkflows, "workflowexecutions", "/", false, false},
	// Parameter Manager (#2054): gcloud parametermanager appends v1/, for
	// global and regional parameters alike. TestGcloudParameterManager
	// drives parameters, versions and render.
	{config.ServiceParameterManager, "parametermanager", "/", false, false},
	// App Hub (#2110): gcloud apphub appends v1/. TestGcloudAppHub drives
	// service projects, applications, discovered services and services.
	{config.ServiceAppHub, "apphub", "/", false, false},
	// Dataproc (#2162): gcloud dataproc appends v1/ for clusters, jobs,
	// workflow templates, autoscaling policies, batches and sessions.
	// TestGcloudDataproc drives clusters, jobs and workflow templates.
	{config.ServiceDataproc, "dataproc", "/", false, false},
	// AlloyDB for PostgreSQL (#2191): gcloud alloydb appends v1/ (beta
	// v1beta, alpha v1alpha). TestGcloudAlloyDB drives clusters,
	// instances, users and backups.
	{config.ServiceAlloyDB, "alloydb", "/", false, false},
	// Filestore (#2192): gcloud filestore appends v1/. TestGcloudFilestore
	// drives instances, snapshots, backups, revert and restore.
	{config.ServiceFilestore, "file", "/", false, false},
	// Dataflow (#2215): gcloud dataflow appends v1b3/. TestGcloudDataflow
	// drives jobs list, describe, show, cancel and drain, and templates.
	{config.ServiceDataflow, "dataflow", "/", false, false},
	// Database Migration Service (#2252): gcloud database-migration
	// appends v1/. TestGcloudDataMigration drives connection profiles and
	// a migration job from verify to promote.
	{config.ServiceDataMigration, "datamigration", "/", false, false},
	// Managed Service for Apache Kafka (#2358): gcloud managed-kafka
	// appends v1/. TestGcloudManagedKafka drives clusters, topics and
	// consumer groups.
	{config.ServiceManagedKafka, "managedkafka", "/", false, false},
	// Datastream (#3040): gcloud datastream appends v1/, the override
	// `cloudburrow env` exports (CLOUDSDK_API_ENDPOINT_OVERRIDES_DATASTREAM).
	{config.ServiceDatastream, "datastream", "/", false, false},
	// Cloud Workstations (#3374): gcloud workstations appends v1/ (beta
	// and alpha v1beta). TestGcloudWorkstations drives clusters,
	// configurations, workstations, start, stop, start-tcp-tunnel and ssh.
	{config.ServiceWorkstations, "workstations", "/", false, false},
	// Bigtable's admin REST API (#1440), on the Bigtable port beside gRPC;
	// gcloud bigtable appends v2/. TestGcloudBigtableAppProfiles creates,
	// lists, updates and deletes app profiles.
	{config.ServiceBigtable, "bigtableadmin", "/", false, false},
	// Spanner's admin REST API (#1461), on the Spanner front's REST port;
	// gcloud spanner appends v1/. TestGcloudSpannerInstances lists,
	// describes and updates an instance.
	{spannerRESTEndpoint, "spanner", "/", false, false},
	// The Firestore Admin API (#1461), on the Firestore port, which the
	// front in its pod serves beside the emulator's documents API; gcloud
	// firestore appends v1/. TestGcloudFirestoreBackupSchedules lists
	// databases and drives backup schedules.
	{config.ServiceFirestore, "firestore", "/", false, false},
	// The Datastore Admin API (#1884), on the Datastore port, which the
	// front in its pod serves beside the emulator's data API; gcloud
	// datastore appends v1/. TestGcloudDatastoreExportImport drives export
	// and import.
	{config.ServiceDatastore, "datastore", "/", false, false},
	// Vertex AI's Model Registry and Endpoints (#1940), on the local AI
	// endpoint, served with Cloud Run; gcloud ai appends v1/, and keeps an
	// override whose host does not start with "aiplatform" as it is, for
	// every --region. TestGcloudAIModelsAndEndpoints uploads, deploys,
	// predicts, undeploys and deletes.
	{localAIEndpoint, "aiplatform", "/", false, false},
}

// localAIEndpoint keys the local AI endpoint's row (#1940): served when
// the endpoint is (localAIServed).
const localAIEndpoint config.Service = "aiplatform"

// spannerRESTEndpoint keys the Spanner admin REST row (#1461): Spanner's
// second port, served when Spanner is.
const spannerRESTEndpoint config.Service = "spanner-rest"

// serviceDirectoryEndpoint keys Service Directory's own port (#2357
// round 4), served when Compute Engine is.
const serviceDirectoryEndpoint config.Service = "servicedirectory"

// gcloudFamilies is the gcloud-setup help's list of what it writes, from
// gcloudVerified, so the help names every override (#708).
func gcloudFamilies() string {
	names := make([]string, len(gcloudVerified))
	for i, v := range gcloudVerified {
		names[i] = v.property
	}
	return strings.Join(names, ", ")
}

func gcloudConfigName(cfg config.Config) string { return "cloudburrow-" + cfg.Name }

// gcloudConfigDir is where gcloud keeps its configurations.
func gcloudConfigDir() (string, error) {
	if d := os.Getenv("CLOUDSDK_CONFIG"); d != "" {
		return d, nil
	}
	if runtime.GOOS == "windows" {
		if d := os.Getenv("APPDATA"); d != "" {
			return filepath.Join(d, "gcloud"), nil
		}
		return "", errors.New("APPDATA is not set; set CLOUDSDK_CONFIG to gcloud's configuration directory")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "gcloud"), nil
}

func gcloudConfigPath(cfg config.Config) (string, error) {
	dir, err := gcloudConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "configurations", "config_"+gcloudConfigName(cfg)), nil
}

// gcloudPorts are the ports of the endpoints gcloudVerified names.
func gcloudPorts(cfg config.Config) map[config.Service]int {
	return map[config.Service]int{config.ServiceStorage: cfg.Endpoints.Storage, config.ServicePubSub: cfg.Endpoints.PubSub,
		config.ServiceKMS: cfg.Endpoints.KMS, config.ServiceSecrets: cfg.Endpoints.Secrets, config.ServiceTasks: cfg.Endpoints.Tasks,
		config.ServiceScheduler: cfg.Endpoints.Scheduler, config.ServiceLogging: cfg.Endpoints.Logging,
		resourceManagerService: cfg.Endpoints.ResourceManager, config.ServiceRun: cfg.Endpoints.Run,
		sqlAdminEndpoint: cfg.Endpoints.SQLAdmin, memorystoreAdminEndpoint: cfg.Endpoints.MemorystoreAdmin,
		serviceUsageService: cfg.Endpoints.ServiceUsage, config.ServiceBackupDR: cfg.Endpoints.BackupDR,
		apiKeysService:         cfg.Endpoints.APIKeys,
		config.ServiceBigtable: cfg.Endpoints.Bigtable, spannerRESTEndpoint: cfg.Endpoints.SpannerREST,
		config.ServiceFirestore: cfg.Endpoints.Firestore, config.ServicePrivateCA: cfg.Endpoints.PrivateCA, config.ServiceDatastore: cfg.Endpoints.Datastore,
		config.ServiceGKE: cfg.Endpoints.GKE, config.ServiceMonitoring: cfg.Endpoints.Monitoring, config.ServiceCompute: cfg.Endpoints.Compute,
		serviceDirectoryEndpoint: cfg.Endpoints.ServiceDirectory,
		config.ServiceWorkflows:  cfg.Endpoints.Workflows, config.ServiceParameterManager: cfg.Endpoints.ParameterManager,
		config.ServiceAppHub: cfg.Endpoints.AppHub, config.ServiceDataproc: cfg.Endpoints.Dataproc, config.ServiceAlloyDB: cfg.Endpoints.AlloyDB, config.ServiceFilestore: cfg.Endpoints.Filestore, config.ServiceDataflow: cfg.Endpoints.Dataflow, config.ServiceDataMigration: cfg.Endpoints.DataMigration, config.ServiceDatastream: cfg.Endpoints.Datastream, config.ServiceWorkstations: cfg.Endpoints.Workstations, config.ServiceManagedKafka: cfg.Endpoints.ManagedKafka, localAIEndpoint: cfg.Endpoints.LocalAI, storageTransferService: cfg.Endpoints.StorageTransfer,
		storageBatchService: cfg.Endpoints.StorageBatchOperations, storageInsightsService: cfg.Endpoints.StorageInsights}
}

// gcloudOverrideOn is whether an endpoint of gcloudVerified is served.
func gcloudOverrideOn(cfg config.Config, v gcloudEndpoint) bool {
	on := v.always || serviceEnabled(cfg, v.service) || (v.service == sqlAdminEndpoint && sqlAdminEnabled(cfg)) ||
		(v.service == memorystoreAdminEndpoint && serviceEnabled(cfg, config.ServiceMemorystore))
	if v.service == spannerRESTEndpoint {
		on = serviceEnabled(cfg, config.ServiceSpanner)
	}
	if v.service == config.ServiceBackupDR {
		on = backupDREnabled(cfg)
	}
	if v.service == config.ServicePrivateCA {
		on = privateCAEnabled(cfg)
	}
	if v.service == config.ServiceMonitoring {
		on = monitoringEnabled(cfg)
	}
	if v.service == config.ServiceWorkflows {
		on = workflowsEnabled(cfg)
	}
	if v.service == config.ServiceParameterManager {
		on = parameterManagerEnabled(cfg)
	}
	if v.service == config.ServiceAppHub {
		on = appHubEnabled(cfg)
	}
	if v.service == config.ServiceDataproc {
		on = dataprocEnabled(cfg)
	}
	if v.service == config.ServiceAlloyDB {
		on = alloyDBEnabled(cfg)
	}
	if v.service == config.ServiceFilestore {
		on = filestoreEnabled(cfg)
	}
	if v.service == config.ServiceDataflow {
		on = dataflowEnabled(cfg)
	}
	if v.service == config.ServiceDataMigration {
		on = dataMigrationEnabled(cfg)
	}
	if v.service == config.ServiceManagedKafka {
		on = managedKafkaEnabled(cfg)
	}
	if v.service == config.ServiceDatastream {
		on = datastreamEnabled(cfg)
	}
	if v.service == config.ServiceWorkstations {
		on = workstationsEnabled(cfg)
	}
	if v.service == localAIEndpoint {
		// Served whenever the endpoint is, as Terraform's row is: with
		// Cloud Run for deployed models, and with a local model or
		// embeddings for TensorBoard, Feature Store and RAG Engine (#2402).
		on = localAIServed(cfg)
	}
	// Service Directory's own port, served with Compute Engine.
	if v.service == serviceDirectoryEndpoint {
		on = computeEnabled(cfg)
	}
	if v.service == storageTransferService || v.service == storageBatchService || v.service == storageInsightsService {
		on = storageJobsEnabled(cfg)
	}
	return on
}

// gcloudOverrideURL is the api_endpoint_overrides value of a served row
// of gcloudVerified, as gcloud-setup writes it and `env` exports it
// (#3297); false when this instance does not serve it.
func gcloudOverrideURL(cfg config.Config, ports map[config.Service]int, v gcloudEndpoint) (string, bool) {
	port := ports[v.service]
	if !gcloudOverrideOn(cfg, v) || port == 0 {
		return "", false
	}
	addr := net.JoinHostPort(cfg.BindAddress, strconv.Itoa(port))
	if ip := net.ParseIP(cfg.BindAddress); v.regional && ip != nil && ip.IsLoopback() {
		addr = net.JoinHostPort(v.property+".localhost", strconv.Itoa(port))
	}
	return "http://" + addr + v.path, true
}

// gcloudConfiguration renders the configuration file.
func gcloudConfiguration(cfg config.Config, credPath string) string {
	ports := gcloudPorts(cfg)
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n# Instance %q.\n", gcloudMarker, cfg.Name)
	// should_prompt_to_enable_api is off because gcloud would otherwise ask
	// Service Usage whether an API is enabled before commands such as `run
	// deploy` (#1297), and offer to enable it. Service Usage is served since
	// #1352, but a disable there is recorded, not enforced, so the prompt
	// would only stand between a command and an API that answers anyway.
	//
	// check_gce_metadata is off, and metrics/environment named, so gcloud
	// never asks metadata.google.internal (#2038): every request's
	// User-Agent asks gce_cache whether gcloud runs on GCE unless the
	// environment is named (metrics.py), and that probe resolves
	// GCE_METADATA_ROOT, which a configuration file cannot set.
	fmt.Fprintf(&b, "[core]\nproject = %s\ndisable_usage_reporting = true\nshould_prompt_to_enable_api = false\ncheck_gce_metadata = false\n", cfg.DefaultProject())
	// gcloud's git credential helper answers for Google's hosts and these:
	// the Run port's, where Secure Source Manager serves git (#3435).
	if h := gitCredentialHosts(cfg); h != "" {
		fmt.Fprintf(&b, "credentialed_hosted_repo_domains = %s\n", h)
	}
	b.WriteString("\n[metrics]\nenvironment = cloudburrow\n")
	b.WriteString("\n[api_endpoint_overrides]\n")
	written := map[string]bool{}
	for _, v := range gcloudVerified {
		if u, ok := gcloudOverrideURL(cfg, ports, v); ok {
			fmt.Fprintf(&b, "%s = %s\n", v.property, u)
			written[v.property] = true
		}
	}
	// IAM Credentials is the metadata server's (#303), as `env` exports
	// it: with credentials on (#3385), --impersonate-service-account asks
	// it, here, rather than the refusal below.
	if cfg.Endpoints.Metadata > 0 && !written["iamcredentials"] {
		fmt.Fprintf(&b, "iamcredentials = http://%s/\n", net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.Metadata)))
		written["iamcredentials"] = true
	}
	// The local-only guard (#1975): every other override the pinned gcloud
	// has points at this instance's refusal, so a command for an API it
	// does not serve fails here, naming the API, instead of calling
	// googleapis.com. gcloud reads no override for the APIs below, which
	// no configuration can redirect.
	b.WriteString("# Not served by this instance: refused locally (#1975).\n")
	base := refusalBase(cfg)
	for _, p := range unserved.GcloudOverrides() {
		if !written[p] {
			fmt.Fprintf(&b, "%s = %s\n", p, unserved.URL(base, p))
		}
	}
	fmt.Fprintf(&b, "# gcloud %s has no override for %s, and `%s` call Google's hosts\n"+
		"# whatever the overrides say: those commands reach Google unless egress is blocked (docs/security.md).\n",
		unserved.GcloudVersion, strings.Join(unserved.GcloudUnoverridable, ", "), strings.Join(unserved.GcloudHardcodedCommands(), "`, `"))
	// gcloud sends a credential (#3385): Secret Manager serves a payload
	// only to a credential this instance issued, as Google serves one only
	// to an authenticated caller. The credential is gcloud's own, an
	// authorized_user that gcloud refreshes at this instance's token
	// endpoint, for the instance's account, never at oauth2.googleapis.com,
	// gcloud's default token_host (#1975). It is not the service_account
	// fixture: with a service account loaded, gcloud 593.0.0's google-auth
	// looks up its Regional Access Boundary at iamcredentials.googleapis.com,
	// which nothing redirects or turns off (#2303,
	// metadata.WriteGcloudCredential). Before #3385 credentials were
	// disabled and gcloud sent none, which every other API still accepts.
	fmt.Fprintf(&b, "\n[auth]\ndisable_credentials = false\ncredential_file_override = %s\ntoken_host = %s\nmtls_token_host = %s\n",
		credPath, tokenURI(cfg), tokenURI(cfg))
	b.WriteString("\n[component_manager]\ndisable_update_check = true\n")
	return b.String()
}

func runGcloudSetup(args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(config.Options{Args: args, Output: stderr})
	if err != nil {
		return err
	}
	if info, ok := running(cfg); ok {
		// The services the instance serves, as `env` and `terraform` take
		// them (#652): `--name x` alone would otherwise give the default
		// services, and an opt-in one such as Bigtable no override (#1440).
		cfg = withLivePorts(servedConfig(cfg, info, true), info.Endpoints)
	}
	creds, err := metadata.LoadOrCreate(cfg.InstanceDir(), cfg.DefaultProject(), tokenURI(cfg))
	if err != nil {
		return err
	}
	credPath, err := creds.WriteGcloudCredential(cfg.InstanceDir())
	if err != nil {
		return err
	}
	path, err := gcloudConfigPath(cfg)
	if err != nil {
		return err
	}
	if existing, err := os.ReadFile(path); err == nil && !strings.HasPrefix(string(existing), gcloudMarker) {
		return fmt.Errorf("%s exists and was not written by cloudburrow; it is left alone", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(gcloudConfiguration(cfg, credPath)), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "cloudburrow: wrote gcloud configuration %s (%s); your default configuration is unchanged\n",
		gcloudConfigName(cfg), path)
	fmt.Fprintf(stderr, "cloudburrow: every API this instance does not serve is refused locally; gcloud has no override for %s, "+
		"nor for `%s`, so those reach Google unless egress is blocked (docs/security.md)\n",
		strings.Join(unserved.GcloudUnoverridable, ", "), strings.Join(unserved.GcloudHardcodedCommands(), "`, `"))
	if hint := dockerRegistryHint(cfg); hint != "" {
		fmt.Fprintln(stderr, hint)
	}
	if hint := gitHint(cfg); hint != "" {
		fmt.Fprintln(stderr, hint)
	}
	// bq reads no gcloud property without an account, and with the
	// configuration's credential would go to bigquery.googleapis.com
	// (#3441): its flags file names this instance (bigqueryrc.go).
	rc, err := writeBigqueryRC(cfg, cfg.DefaultProject())
	if err != nil {
		return err
	}
	// And the metadata variables bq's launcher reads (gcloudSetupEnvNames):
	// a configuration cannot set them.
	exports := gcloudSetupEnv(cfg, rc)
	if err := writeGcloudSetupRecord(cfg, exports); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "cloudburrow: apply the export lines too (eval \"$(cloudburrow gcloud-setup ...)\"): "+
		"with the configuration alone, bq asks metadata.google.internal and calls bigquery.googleapis.com, "+
		"as no gcloud configuration can point bq at this instance (docs/configuration.md)\n")
	fmt.Fprintf(stdout, "export CLOUDSDK_ACTIVE_CONFIG_NAME=%s\n", gcloudConfigName(cfg))
	for _, v := range exports {
		fmt.Fprintf(stdout, "export %s=%s\n", v.Name, shellQuote(v.Value))
	}
	return nil
}

// dockerRegistryHint tells a docker client where Artifact Registry's Docker
// registry is (#1383): the Run port, under {region}-docker.pkg.localhost,
// which resolves to loopback (RFC 6761) and so is an insecure registry
// docker accepts without configuration. The registry wants a credential
// (#3413), so the sign-in is Google's documented one with an access token.
// Nothing of docker's is written here: the login writes the user's own
// docker configuration, as `gcloud auth configure-docker` would, whose
// helper answers only for Google's hosts.
func dockerRegistryHint(cfg config.Config) string {
	if !serviceEnabled(cfg, config.ServiceRun) || cfg.Endpoints.Run == 0 {
		return ""
	}
	port := strconv.Itoa(cfg.Endpoints.Run)
	if ip := net.ParseIP(cfg.BindAddress); ip == nil || !ip.IsLoopback() {
		return fmt.Sprintf("cloudburrow: Artifact Registry's Docker registry is at %[1]s; push an image to a DOCKER repository "+
			"as %[1]s/PROJECT/REPOSITORY/IMAGE:TAG, signed in with: %[2]s", net.JoinHostPort(cfg.BindAddress, port),
			dockerSignIn(net.JoinHostPort(cfg.BindAddress, port)))
	}
	return fmt.Sprintf("cloudburrow: Artifact Registry's Docker registry is at REGION-docker.pkg.localhost:%s; push an image "+
		"to a DOCKER repository as, e.g., us-central1-docker.pkg.localhost:%s/PROJECT/REPOSITORY/IMAGE:TAG, signed in with: %s",
		port, port, dockerSignIn("us-central1-docker.pkg.localhost:"+port))
}

// gitHint tells a git user how git signs in to Secure Source Manager
// (gitSetup), "" when it is not served on this machine's loopback, the only
// addresses the port's certificates are for. Nothing of git's is written.
func gitHint(cfg config.Config) string {
	ip := net.ParseIP(cfg.BindAddress)
	if gitCredentialHosts(cfg) == "" || ip == nil || !(ip.IsLoopback() || ip.IsUnspecified()) {
		return ""
	}
	host := "127.0.0.1:" + strconv.Itoa(cfg.Endpoints.Run)
	return "cloudburrow: git signs in to Secure Source Manager with gcloud's credential helper, once you run:\n  " +
		strings.Join(gitSetup(host, filepath.Join(localTLSDir(cfg), localtls.CAFile)), "\n  ")
}

func runGcloudTeardown(args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(config.Options{Args: args, Output: stderr})
	if err != nil {
		return err
	}
	path, err := gcloudConfigPath(cfg)
	if err != nil {
		return err
	}
	existing, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fmt.Fprintf(stderr, "cloudburrow: gcloud configuration %s does not exist; nothing to remove\n", gcloudConfigName(cfg))
	case err != nil:
		return err
	case !strings.HasPrefix(string(existing), gcloudMarker):
		return fmt.Errorf("%s was not written by cloudburrow; it is left alone", path)
	default:
		if err := os.Remove(path); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "cloudburrow: removed gcloud configuration %s\n", gcloudConfigName(cfg))
	}
	fmt.Fprintln(stdout, "unset CLOUDSDK_ACTIVE_CONFIG_NAME")
	// Only what setup exported, and only while it still names this
	// instance: a value of the user's own, or another instance's, is kept.
	for _, v := range gcloudSetupRecorded(cfg) {
		fmt.Fprintf(stdout, "if [ \"${%s:-}\" = %s ]; then unset %s; fi\n", v.Name, shellQuote(v.Value), v.Name)
	}
	_ = os.Remove(filepath.Join(cfg.InstanceDir(), gcloudSetupRecordName))
	return nil
}
