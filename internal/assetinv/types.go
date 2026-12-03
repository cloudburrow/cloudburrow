package assetinv

import (
	"fmt"
	"regexp"
	"strings"
)

// GoogleTypes are asset types Google's supported asset types page lists
// (read 2026-12-01) for the services CloudBurrow serves, whether or not a
// source reports them yet: an assetTypes regular expression is refused
// only when it matches none of these or of the registry's, as Google
// refuses one that matches no supported type. The types no source reports
// are in docs/gaps.md.
var GoogleTypes = []string{
	"alloydb.googleapis.com/Backup", "alloydb.googleapis.com/Cluster", "alloydb.googleapis.com/Instance",
	"apphub.googleapis.com/Application", "apphub.googleapis.com/Service", "apphub.googleapis.com/ServiceProjectAttachment",
	"apphub.googleapis.com/Workload",
	"admissionregistration.k8s.io/MutatingWebhookConfiguration", "admissionregistration.k8s.io/ValidatingWebhookConfiguration",
	"apps.k8s.io/DaemonSet", "apps.k8s.io/Deployment", "apps.k8s.io/ReplicaSet", "apps.k8s.io/StatefulSet",
	"autoscaling.k8s.io/HorizontalPodAutoscaler", "batch.k8s.io/CronJob", "batch.k8s.io/Job",
	"extensions.k8s.io/DaemonSet", "extensions.k8s.io/Ingress",
	"gateway.networking.k8s.io/Gateway", "gateway.networking.k8s.io/GatewayClass", "gateway.networking.k8s.io/HTTPRoute",
	"gateway.networking.k8s.io/ReferenceGrant",
	"artifactregistry.googleapis.com/DockerImage", "artifactregistry.googleapis.com/Repository",
	"bigquery.googleapis.com/Dataset", "bigquery.googleapis.com/Model", "bigquery.googleapis.com/Routine",
	"bigquery.googleapis.com/RowAccessPolicy", "bigquery.googleapis.com/Table",
	"bigtableadmin.googleapis.com/AppProfile", "bigtableadmin.googleapis.com/Backup", "bigtableadmin.googleapis.com/Cluster",
	"bigtableadmin.googleapis.com/Instance", "bigtableadmin.googleapis.com/Table",
	"cloudfunctions.googleapis.com/CloudFunction", "cloudfunctions.googleapis.com/Function",
	"cloudkms.googleapis.com/CryptoKey", "cloudkms.googleapis.com/CryptoKeyVersion", "cloudkms.googleapis.com/EkmConnection",
	"cloudkms.googleapis.com/ImportJob", "cloudkms.googleapis.com/KeyHandle", "cloudkms.googleapis.com/KeyRing",
	"cloudresourcemanager.googleapis.com/Folder", "cloudresourcemanager.googleapis.com/Lien",
	"cloudresourcemanager.googleapis.com/Organization", "cloudresourcemanager.googleapis.com/Project",
	"cloudresourcemanager.googleapis.com/TagBinding", "cloudresourcemanager.googleapis.com/TagKey",
	"cloudresourcemanager.googleapis.com/TagValue",
	"cloudscheduler.googleapis.com/Job",
	"cloudtasks.googleapis.com/Queue",
	"compute.googleapis.com/Address", "compute.googleapis.com/Autoscaler", "compute.googleapis.com/BackendBucket",
	"compute.googleapis.com/BackendService", "compute.googleapis.com/Disk", "compute.googleapis.com/ExternalVpnGateway",
	"compute.googleapis.com/Firewall", "compute.googleapis.com/FirewallPolicy", "compute.googleapis.com/ForwardingRule",
	"compute.googleapis.com/GlobalAddress", "compute.googleapis.com/GlobalForwardingRule", "compute.googleapis.com/HealthCheck",
	"compute.googleapis.com/HttpHealthCheck", "compute.googleapis.com/HttpsHealthCheck", "compute.googleapis.com/Image",
	"compute.googleapis.com/Instance", "compute.googleapis.com/InstanceGroup", "compute.googleapis.com/InstanceGroupManager",
	"compute.googleapis.com/InstanceTemplate", "compute.googleapis.com/InstantSnapshot", "compute.googleapis.com/Interconnect",
	"compute.googleapis.com/InterconnectAttachment", "compute.googleapis.com/MachineImage", "compute.googleapis.com/Network",
	"compute.googleapis.com/NetworkAttachment", "compute.googleapis.com/NetworkEndpointGroup", "compute.googleapis.com/NodeGroup",
	"compute.googleapis.com/NodeTemplate", "compute.googleapis.com/PacketMirroring", "compute.googleapis.com/Project",
	"compute.googleapis.com/RegionBackendService", "compute.googleapis.com/RegionDisk", "compute.googleapis.com/Reservation",
	"compute.googleapis.com/ResourcePolicy", "compute.googleapis.com/Route", "compute.googleapis.com/Router",
	"compute.googleapis.com/SecurityPolicy", "compute.googleapis.com/ServiceAttachment", "compute.googleapis.com/Snapshot",
	"compute.googleapis.com/SslCertificate", "compute.googleapis.com/SslPolicy", "compute.googleapis.com/StoragePool",
	"compute.googleapis.com/Subnetwork", "compute.googleapis.com/TargetGrpcProxy", "compute.googleapis.com/TargetHttpProxy",
	"compute.googleapis.com/TargetHttpsProxy", "compute.googleapis.com/TargetInstance", "compute.googleapis.com/TargetPool",
	"compute.googleapis.com/TargetSslProxy", "compute.googleapis.com/TargetTcpProxy", "compute.googleapis.com/TargetVpnGateway",
	"compute.googleapis.com/UrlMap", "compute.googleapis.com/VpnGateway", "compute.googleapis.com/VpnTunnel",
	"container.googleapis.com/Cluster", "container.googleapis.com/NodePool",
	"dataflow.googleapis.com/Job",
	"dataproc.googleapis.com/AutoscalingPolicy", "dataproc.googleapis.com/Batch", "dataproc.googleapis.com/Cluster",
	"dataproc.googleapis.com/Job", "dataproc.googleapis.com/WorkflowTemplate",
	"eventarc.googleapis.com/Channel", "eventarc.googleapis.com/Trigger",
	"file.googleapis.com/Backup", "file.googleapis.com/Instance", "file.googleapis.com/Snapshot",
	"firestore.googleapis.com/Database",
	"iam.googleapis.com/Role", "iam.googleapis.com/ServiceAccount", "iam.googleapis.com/ServiceAccountKey",
	"iam.googleapis.com/WorkforcePool", "iam.googleapis.com/WorkforcePoolProvider", "iam.googleapis.com/WorkloadIdentityPool",
	"iam.googleapis.com/WorkloadIdentityPoolProvider",
	"k8s.io/Endpoints", "k8s.io/Namespace", "k8s.io/Node", "k8s.io/PersistentVolume", "k8s.io/PersistentVolumeClaim",
	"k8s.io/Pod", "k8s.io/PodTemplate", "k8s.io/ReplicationController", "k8s.io/ResourceQuota", "k8s.io/Secret",
	"k8s.io/Service", "k8s.io/ServiceAccount",
	"logging.googleapis.com/LogBucket", "logging.googleapis.com/LogMetric", "logging.googleapis.com/LogSink",
	"logging.googleapis.com/LogView",
	"memorystore.googleapis.com/Instance",
	"networking.k8s.io/Ingress", "networking.k8s.io/NetworkPolicy",
	"orgpolicy.googleapis.com/Policy",
	"policy.k8s.io/PodDisruptionBudget",
	"parametermanager.googleapis.com/Parameter", "parametermanager.googleapis.com/ParameterVersion",
	"privateca.googleapis.com/CaPool", "privateca.googleapis.com/Certificate", "privateca.googleapis.com/CertificateAuthority",
	"privateca.googleapis.com/CertificateTemplate",
	"pubsub.googleapis.com/Schema", "pubsub.googleapis.com/Snapshot", "pubsub.googleapis.com/Subscription", "pubsub.googleapis.com/Topic",
	"rbac.authorization.k8s.io/ClusterRole", "rbac.authorization.k8s.io/ClusterRoleBinding",
	"rbac.authorization.k8s.io/Role", "rbac.authorization.k8s.io/RoleBinding",
	"storage.k8s.io/StorageClass",
	"redis.googleapis.com/Cluster", "redis.googleapis.com/Instance",
	"run.googleapis.com/DomainMapping", "run.googleapis.com/Execution", "run.googleapis.com/Job",
	"run.googleapis.com/Revision", "run.googleapis.com/Service",
	"secretmanager.googleapis.com/Secret", "secretmanager.googleapis.com/SecretVersion",
	"spanner.googleapis.com/Backup", "spanner.googleapis.com/Database", "spanner.googleapis.com/Instance",
	"sqladmin.googleapis.com/Backup", "sqladmin.googleapis.com/BackupRun", "sqladmin.googleapis.com/Instance",
	"storage.googleapis.com/Bucket",
	"workflows.googleapis.com/Workflow",
	"cloudbuild.googleapis.com/BuildTrigger",
	"monitoring.googleapis.com/AlertPolicy",
	"datamigration.googleapis.com/ConnectionProfile",
	"datamigration.googleapis.com/MigrationJob",
	"securesourcemanager.googleapis.com/Instance",
	"securesourcemanager.googleapis.com/Repository",
	// Round 3 (#2366), read 2026-12-02.
	"aiplatform.googleapis.com/BatchPredictionJob", "aiplatform.googleapis.com/CachedContent", "aiplatform.googleapis.com/CustomJob",
	"aiplatform.googleapis.com/DataLabelingJob", "aiplatform.googleapis.com/Dataset", "aiplatform.googleapis.com/DeploymentResourcePool",
	"aiplatform.googleapis.com/Endpoint", "aiplatform.googleapis.com/FeatureGroup", "aiplatform.googleapis.com/FeatureOnlineStore",
	"aiplatform.googleapis.com/Featurestore", "aiplatform.googleapis.com/HyperparameterTuningJob", "aiplatform.googleapis.com/Index",
	"aiplatform.googleapis.com/IndexEndpoint", "aiplatform.googleapis.com/MetadataStore", "aiplatform.googleapis.com/Model",
	"aiplatform.googleapis.com/ModelDeploymentMonitoringJob", "aiplatform.googleapis.com/NasJob",
	"aiplatform.googleapis.com/NotebookExecutionJob", "aiplatform.googleapis.com/NotebookRuntime",
	"aiplatform.googleapis.com/NotebookRuntimeTemplate", "aiplatform.googleapis.com/PipelineJob",
	"aiplatform.googleapis.com/ReasoningEngine", "aiplatform.googleapis.com/SpecialistPool", "aiplatform.googleapis.com/Tensorboard",
	"aiplatform.googleapis.com/TrainingPipeline", "aiplatform.googleapis.com/TuningJob",
	"backupdr.googleapis.com/Backup", "backupdr.googleapis.com/BackupPlan", "backupdr.googleapis.com/BackupPlanAssociation",
	"backupdr.googleapis.com/BackupPlanRevision", "backupdr.googleapis.com/BackupVault", "backupdr.googleapis.com/DataSource",
	"backupdr.googleapis.com/DataSourceReference", "backupdr.googleapis.com/ManagementServer",
	"dataform.googleapis.com/CompilationResult", "dataform.googleapis.com/Folder", "dataform.googleapis.com/ReleaseConfig",
	"dataform.googleapis.com/Repository", "dataform.googleapis.com/TeamFolder", "dataform.googleapis.com/WorkflowConfig",
	"dataform.googleapis.com/WorkflowInvocation", "dataform.googleapis.com/Workspace",
	"developerconnect.googleapis.com/Connection", "developerconnect.googleapis.com/GitRepositoryLink",
	"developerconnect.googleapis.com/InsightsConfig",
	"dns.googleapis.com/ManagedZone", "dns.googleapis.com/Policy", "dns.googleapis.com/ResourceRecordSet",
	"dns.googleapis.com/ResponsePolicy", "dns.googleapis.com/ResponsePolicyRule",
	"iam.googleapis.com/WorkloadIdentityPoolProviderKey", "iam.googleapis.com/WorkloadIdentityPoolNamespace",
	"iam.googleapis.com/WorkloadIdentityPoolManagedIdentity", "iam.googleapis.com/WorkforcePoolProviderKey",
	"iam.googleapis.com/OauthClient", "iam.googleapis.com/OauthClientCredential",
	"logging.googleapis.com/Link", "logging.googleapis.com/RecentQuery", "logging.googleapis.com/SavedQuery",
	"logging.googleapis.com/Settings",
	"managedkafka.googleapis.com/Cluster", "managedkafka.googleapis.com/ConnectCluster",
	"run.googleapis.com/WorkerPool",
	"servicedirectory.googleapis.com/Endpoint", "servicedirectory.googleapis.com/Namespace", "servicedirectory.googleapis.com/Service",
	// Round 5 (#2366), read 2026-12-02.
	"analyticshub.googleapis.com/DataExchange", "analyticshub.googleapis.com/Listing",
	"apikeys.googleapis.com/Key",
	"artifactregistry.googleapis.com/MavenArtifact", "artifactregistry.googleapis.com/NpmPackage",
	"artifactregistry.googleapis.com/PythonPackage", "artifactregistry.googleapis.com/Rule",
	"eventarc.googleapis.com/ChannelConnection", "eventarc.googleapis.com/Enrollment", "eventarc.googleapis.com/GoogleApiSource",
	"eventarc.googleapis.com/GoogleChannelConfig", "eventarc.googleapis.com/MessageBus", "eventarc.googleapis.com/Pipeline",
	"bigquerydatatransfer.googleapis.com/TransferConfig",
	"certificatemanager.googleapis.com/Certificate", "certificatemanager.googleapis.com/CertificateIssuanceConfig",
	"certificatemanager.googleapis.com/CertificateMap", "certificatemanager.googleapis.com/CertificateMapEntry",
	"certificatemanager.googleapis.com/DnsAuthorization", "certificatemanager.googleapis.com/TrustConfig",
	"cloudbuild.googleapis.com/Connection", "cloudbuild.googleapis.com/Repository", "cloudbuild.googleapis.com/WorkerPool",
	"monitoring.googleapis.com/Dashboard", "monitoring.googleapis.com/NotificationChannel", "monitoring.googleapis.com/Snooze",
	"monitoring.googleapis.com/UptimeCheckConfig",
	"networksecurity.googleapis.com/AddressGroup", "networksecurity.googleapis.com/AuthorizationPolicy",
	"networksecurity.googleapis.com/AuthzPolicy", "networksecurity.googleapis.com/ClientTlsPolicy",
	"networksecurity.googleapis.com/GatewaySecurityPolicy", "networksecurity.googleapis.com/GatewaySecurityPolicyRule",
	"networksecurity.googleapis.com/ServerTlsPolicy", "networksecurity.googleapis.com/TlsInspectionPolicy",
	"networksecurity.googleapis.com/UrlList",
	"networkservices.googleapis.com/AuthzExtension", "networkservices.googleapis.com/EndpointPolicy", "networkservices.googleapis.com/Gateway",
	"serviceusage.googleapis.com/Service",
	"vpcaccess.googleapis.com/Connector",
	// Round 6 (#2366), read 2026-12-02.
	"cloudbuild.googleapis.com/Build",
	"documentai.googleapis.com/HumanReviewConfig", "documentai.googleapis.com/LabelerPool",
	"documentai.googleapis.com/Processor", "documentai.googleapis.com/ProcessorVersion",
	"gkehub.googleapis.com/Feature", "gkehub.googleapis.com/Membership",
	"networkconnectivity.googleapis.com/Hub", "networkconnectivity.googleapis.com/InternalRange",
	"networkconnectivity.googleapis.com/PolicyBasedRoute", "networkconnectivity.googleapis.com/Spoke",
	"notebooks.googleapis.com/Instance",
	"spanner.googleapis.com/InstanceConfig", "spanner.googleapis.com/InstancePartition",
	"storagetransfer.googleapis.com/TransferJob",
}

// literalType is an asset type written out, not a pattern.
var literalType = regexp.MustCompile(`^[a-z0-9.-]+\.(googleapis\.com|k8s\.io)/[A-Za-z0-9]+$`)

// TypeFilter is a request's assetTypes: nil matches every type.
type TypeFilter struct {
	res []*regexp.Regexp
}

// Matches reports whether t is one of the filter's types.
func (f *TypeFilter) Matches(t string) bool {
	if f == nil || len(f.res) == 0 {
		return true
	}
	for _, re := range f.res {
		if re.MatchString(t) {
			return true
		}
	}
	return false
}

// Empty is whether the filter keeps every type.
func (f *TypeFilter) Empty() bool { return f == nil || len(f.res) == 0 }

// ForTypes is a filter of exact asset types and of every type of whole
// services ("pubsub.googleapis.com" keeps pubsub.googleapis.com/Topic and
// the rest); nil, every type, when both are empty.
func ForTypes(types, services []string) *TypeFilter {
	if len(types) == 0 && len(services) == 0 {
		return nil
	}
	f := &TypeFilter{}
	for _, t := range types {
		f.res = append(f.res, regexp.MustCompile("^"+regexp.QuoteMeta(t)+"$"))
	}
	for _, s := range services {
		f.res = append(f.res, regexp.MustCompile("^"+regexp.QuoteMeta(s)+"/.*$"))
	}
	return f
}

// Union is a filter keeping what any of fs keeps: nil, every type, when
// one of them keeps every type.
func Union(fs ...*TypeFilter) *TypeFilter {
	out := &TypeFilter{}
	for _, f := range fs {
		if f.Empty() {
			return nil
		}
		out.res = append(out.res, f.res...)
	}
	if len(out.res) == 0 {
		return nil
	}
	return out
}

// ParseTypes reads assetTypes: each an asset type or an RE2 regular
// expression matched against the whole type ("compute.googleapis.com.*",
// ".*Instance"); one that matches no supported type is refused, as
// Google refuses it.
func ParseTypes(types []string, known []string) (*TypeFilter, error) {
	f := &TypeFilter{}
	for _, t := range types {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		re, err := regexp.Compile("^(?:" + t + ")$")
		if err != nil {
			return nil, fmt.Errorf("Invalid asset type %q: it is not a valid regular expression: %v", t, err)
		}
		if !literalType.MatchString(t) {
			found := false
			for _, k := range append(append([]string(nil), known...), GoogleTypes...) {
				if re.MatchString(k) {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("Invalid asset type %q: it matches no supported asset type.", t)
			}
		}
		f.res = append(f.res, re)
	}
	return f, nil
}
