package iameval

import (
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Method is one served method's permission check: the permission Google's
// reference documents for it, and the request field naming the resource it
// is checked on (the resource itself, or, for a list or a create, its
// parent).
type Method struct {
	Permission string
	// Field is the request's field holding the resource name, a dotted
	// path for a nested message ("secret.name").
	Field string
	// PermissionFor, when set, picks the permission by the resource
	// (the IAMPolicy mixin, whose permission is the resource's type's).
	PermissionFor func(resource string) string
	// ActAs are the request's fields (dotted paths) naming a service
	// account the call attaches to its resource: each one set needs
	// iam.serviceAccounts.actAs on that account (actas.go).
	ActAs []string
	// ActAsQuery are JSON query parameters naming such an account (an
	// email, or "serviceAccount:EMAIL"), for a field the gRPC request
	// lacks (a Logging sink's customWriterIdentity).
	ActAsQuery []string
	// IfSet, when set, is a request field (a dotted path) whose presence
	// needs IfSetPermission too, on the same resource (Cloud Run's RunJob
	// with overrides).
	IfSet, IfSetPermission string
	// Optional is a resource field a request may leave empty, and is then
	// not checked (a project created under no parent, IAM's ListRoles of
	// the predefined roles).
	Optional bool
	// Extra are further checks the method's resource implies, which
	// parentOf (the enforcer's ParentOf) may help name: a folder move's
	// current parent, a tag binding's tag value and resource (round 11).
	Extra func(resource string, parentOf func(string) string) []Check
	// Filter, when set, is the response's repeated field of resources
	// (each with a name): the call is not refused, and its answer keeps
	// only the resources the caller holds Permission on (a search).
	Filter string
	// Also are further checks on other resources the request names: each
	// field set needs its permission on the resource it names (Private
	// CA's CreateCertificate with a certificate template).
	Also []Also
	// ByValue, when set, replaces Permission when a request field has one
	// of its values (Dataplex's GetDataScan with view FULL needs
	// dataplex.datascans.getData instead of dataplex.datascans.get).
	ByValue *ByValue
}

// ByValue is a permission that depends on a request field's value: an
// enum's name or number, or a scalar as written, matched without regard
// to case. A JSON request's value is its query parameter (lowerCamel or
// as written) or its body's field.
type ByValue struct {
	Field      string
	Values     []string
	Permission string
}

func (b *ByValue) matches(v string) bool {
	if b == nil || v == "" {
		return false
	}
	for _, x := range b.Values {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// Also is a further check: Permission on the resource the request's Field
// (a dotted path) names, when it is set.
type Also struct {
	Field, Permission string
}

// Service is one API's table: its methods by gRPC full method, the
// collections whose resources keep their own policy, and how Google
// words a denial.
type Service struct {
	// Name is the service's host, "secretmanager.googleapis.com".
	Name string
	// Methods are keyed by gRPC full method
	// ("/google.cloud.secretmanager.v1.SecretManagerService/GetSecret").
	Methods map[string]Method
	// PolicyCollections are the collections whose resources have their
	// own IAM policy ("secrets"), parent first.
	PolicyCollections []string
	// Types are resource.type by a name's last collection.
	Types map[string]string
	// Deny is the error a denied call gets.
	Deny func(permission, resource string) error
	// DenyActAs, when set, is the error a call without
	// iam.serviceAccounts.actAs on account gets, in the service's own
	// words; nil is Deny's.
	DenyActAs func(account, resource string) error
}

// Type is resource.type for a resource name.
func (s *Service) Type(resource string) string {
	parts := strings.Split(resource, "/")
	if len(parts) == 2 && parts[0] == "projects" {
		return "cloudresourcemanager.googleapis.com/Project"
	}
	for i := len(parts) - 2; i >= 0; i -= 2 {
		if t, ok := s.Types[parts[i]]; ok {
			return t
		}
	}
	return ""
}

// PolicyResources are the resources, the deepest first, of name and its
// parents that keep their own policy in this service.
func (s *Service) PolicyResources(name string) []string {
	parts := strings.Split(name, "/")
	var out []string
	for i := len(parts) - 2; i >= 0; i -= 2 {
		for _, c := range s.PolicyCollections {
			if parts[i] == c && i+1 < len(parts) && parts[i+1] != "" && parts[i+1] != "-" {
				out = append(out, strings.Join(parts[:i+2], "/"))
			}
		}
	}
	return out
}

// Project is the project segment of a resource name, "" for none.
func Project(name string) string {
	parts := strings.Split(name, "/")
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "projects" {
			return parts[i+1]
		}
	}
	return ""
}

// grpcDenied is PERMISSION_DENIED with msg and, when withInfo, the
// ErrorInfo Google's newer APIs attach: reason IAM_PERMISSION_DENIED,
// domain iam.googleapis.com, the permission and resource in its metadata.
func grpcDenied(msg, permission, resource string, withInfo bool) error {
	st := status.New(codes.PermissionDenied, msg)
	if withInfo {
		if d, err := st.WithDetails(&errdetails.ErrorInfo{Reason: "IAM_PERMISSION_DENIED", Domain: "iam.googleapis.com",
			Metadata: map[string]string{"permission": permission, "resource": resource}}); err == nil {
			st = d
		}
	}
	return st.Err()
}

// Services are the APIs whose methods are enforced (#1879), by the gRPC
// service name the methods' full names begin with. A method not listed is
// not enforced: docs/compatibility.md's "IAM enforcement" lists what is.
var Services = map[string]*Service{
	"google.cloud.secretmanager.v1.SecretManagerService":        SecretManager,
	"google.cloud.kms.v1.KeyManagementService":                  KMS,
	"google.cloud.tasks.v2.CloudTasks":                          Tasks,
	"google.cloud.bigquery.analyticshub.v1.AnalyticsHubService": AnalyticsHub,
	"google.cloud.scheduler.v1.CloudScheduler":                  Scheduler,
	"google.cloud.workflows.v1.Workflows":                       Workflows,
	"google.cloud.workflows.executions.v1.Executions":           Workflows,
	"google.cloud.parametermanager.v1.ParameterManager":         ParameterManager,
	"google.cloud.apphub.v1.AppHub":                             AppHub,
	"google.cloud.clouddms.v1.DataMigrationService":             DataMigration,
	// Datastream (#3040).
	"google.cloud.datastream.v1.Datastream": Datastream,
	// Cloud Workstations (#3374).
	"google.cloud.workstations.v1.Workstations": Workstations,
	// Managed Service for Apache Kafka (#2358 round 6).
	"google.cloud.managedkafka.v1.ManagedKafka":                         ManagedKafka,
	"google.cloud.managedkafka.v1.ManagedKafkaConnect":                  ManagedKafka,
	"google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry": ManagedKafka,
	// Service Directory (#2357), on the Compute Engine port.
	"google.cloud.servicedirectory.v1.RegistrationService":      ServiceDirectory,
	"google.cloud.servicedirectory.v1.LookupService":            ServiceDirectory,
	"google.cloud.servicedirectory.v1beta1.RegistrationService": ServiceDirectory,
	"google.cloud.servicedirectory.v1beta1.LookupService":       ServiceDirectory,
}

// ForMethod is the service and method row of a gRPC full method on the
// service whose port it arrived at (the IAMPolicy mixin is shared by
// name), nil for an unenforced method.
func ForMethod(port *Service, fullMethod string) (*Service, *Method) {
	if port == nil {
		return nil, nil
	}
	if m, ok := port.Methods[fullMethod]; ok {
		return port, &m
	}
	return nil, nil
}

// SecretManager is Secret Manager's table: "Access control with IAM"
// (https://docs.cloud.google.com/secret-manager/docs/access-control, read
// 2026-11-19) and each method's reference. Google words a denial
// "Permission 'P' denied for resource 'R' (or it may not exist).", with
// ErrorInfo IAM_PERMISSION_DENIED.
var SecretManager = &Service{
	Name:              "secretmanager.googleapis.com",
	PolicyCollections: []string{"secrets"},
	Types: map[string]string{"secrets": "secretmanager.googleapis.com/Secret",
		"versions": "secretmanager.googleapis.com/SecretVersion"},
	Methods: sm(map[string][2]string{
		"ListSecrets":          {"secretmanager.secrets.list", "parent"},
		"CreateSecret":         {"secretmanager.secrets.create", "parent"},
		"GetSecret":            {"secretmanager.secrets.get", "name"},
		"UpdateSecret":         {"secretmanager.secrets.update", "secret.name"},
		"DeleteSecret":         {"secretmanager.secrets.delete", "name"},
		"AddSecretVersion":     {"secretmanager.versions.add", "parent"},
		"ListSecretVersions":   {"secretmanager.versions.list", "parent"},
		"GetSecretVersion":     {"secretmanager.versions.get", "name"},
		"AccessSecretVersion":  {"secretmanager.versions.access", "name"},
		"DisableSecretVersion": {"secretmanager.versions.disable", "name"},
		"EnableSecretVersion":  {"secretmanager.versions.enable", "name"},
		"DestroySecretVersion": {"secretmanager.versions.destroy", "name"},
		"GetIamPolicy":         {"secretmanager.secrets.getIamPolicy", "resource"},
		"SetIamPolicy":         {"secretmanager.secrets.setIamPolicy", "resource"},
	}, "/google.cloud.secretmanager.v1.SecretManagerService/"),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied for resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}

// KMS is Cloud KMS's table: "Permissions and roles"
// (https://docs.cloud.google.com/kms/docs/reference/permissions-and-roles,
// read 2026-11-19). Google words a denial "Permission 'P' denied on
// resource 'R' (or it may not exist).", with ErrorInfo
// IAM_PERMISSION_DENIED. A key's policy and its key ring's both apply to
// the key and its versions, an import job's and its key ring's to the job,
// and an EKM connection's own policy to it (#2112).
var KMS = &Service{
	Name:              "cloudkms.googleapis.com",
	PolicyCollections: []string{"keyRings", "cryptoKeys", "importJobs", "ekmConnections"},
	Types: map[string]string{"keyRings": "cloudkms.googleapis.com/KeyRing", "cryptoKeys": "cloudkms.googleapis.com/CryptoKey",
		"cryptoKeyVersions": "cloudkms.googleapis.com/CryptoKeyVersion", "importJobs": "cloudkms.googleapis.com/ImportJob",
		"ekmConnections": "cloudkms.googleapis.com/EkmConnection"},
	Methods: kmsMethods(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}

func kmsMethods() map[string]Method {
	m := sm(map[string][2]string{
		"ListKeyRings":                  {"cloudkms.keyRings.list", "parent"},
		"GetKeyRing":                    {"cloudkms.keyRings.get", "name"},
		"CreateKeyRing":                 {"cloudkms.keyRings.create", "parent"},
		"ListCryptoKeys":                {"cloudkms.cryptoKeys.list", "parent"},
		"GetCryptoKey":                  {"cloudkms.cryptoKeys.get", "name"},
		"CreateCryptoKey":               {"cloudkms.cryptoKeys.create", "parent"},
		"UpdateCryptoKey":               {"cloudkms.cryptoKeys.update", "crypto_key.name"},
		"UpdateCryptoKeyPrimaryVersion": {"cloudkms.cryptoKeys.update", "name"},
		"ListCryptoKeyVersions":         {"cloudkms.cryptoKeyVersions.list", "parent"},
		"GetCryptoKeyVersion":           {"cloudkms.cryptoKeyVersions.get", "name"},
		"CreateCryptoKeyVersion":        {"cloudkms.cryptoKeyVersions.create", "parent"},
		"UpdateCryptoKeyVersion":        {"cloudkms.cryptoKeyVersions.update", "crypto_key_version.name"},
		"DestroyCryptoKeyVersion":       {"cloudkms.cryptoKeyVersions.destroy", "name"},
		"RestoreCryptoKeyVersion":       {"cloudkms.cryptoKeyVersions.restore", "name"},
		"GetPublicKey":                  {"cloudkms.cryptoKeyVersions.viewPublicKey", "name"},
		"Encrypt":                       {"cloudkms.cryptoKeyVersions.useToEncrypt", "name"},
		"Decrypt":                       {"cloudkms.cryptoKeyVersions.useToDecrypt", "name"},
		"AsymmetricSign":                {"cloudkms.cryptoKeyVersions.useToSign", "name"},
		"AsymmetricDecrypt":             {"cloudkms.cryptoKeyVersions.useToDecrypt", "name"},
		"MacSign":                       {"cloudkms.cryptoKeyVersions.useToSign", "name"},
		"MacVerify":                     {"cloudkms.cryptoKeyVersions.useToVerify", "name"},
		"RawEncrypt":                    {"cloudkms.cryptoKeyVersions.useToEncrypt", "name"},
		"RawDecrypt":                    {"cloudkms.cryptoKeyVersions.useToDecrypt", "name"},
		"ListImportJobs":                {"cloudkms.importJobs.list", "parent"},
		"GetImportJob":                  {"cloudkms.importJobs.get", "name"},
		"CreateImportJob":               {"cloudkms.importJobs.create", "parent"},
		// The Importer role "Enables ImportCryptoKeyVersion" with
		// importJobs.useToImport and no cryptoKeyVersions.create; the
		// permission is held on the job (importing-a-key: "Grant the
		// importjobs.useToImport permission for a specific import job").
		"ImportCryptoKeyVersion": {"cloudkms.importJobs.useToImport", "import_job"},
		"Decapsulate":            {"cloudkms.cryptoKeyVersions.useToDecapsulate", "name"},
	}, "/google.cloud.kms.v1.KeyManagementService/")
	iam := func(verb string) func(string) string {
		return func(resource string) string {
			kind := "keyRings"
			switch {
			case strings.Contains(resource, "/importJobs/"):
				kind = "importJobs"
			case strings.Contains(resource, "/cryptoKeys/"):
				kind = "cryptoKeys"
			}
			return "cloudkms." + kind + "." + verb
		}
	}
	m["/google.iam.v1.IAMPolicy/GetIamPolicy"] = Method{Field: "resource", PermissionFor: iam("getIamPolicy")}
	m["/google.iam.v1.IAMPolicy/SetIamPolicy"] = Method{Field: "resource", PermissionFor: iam("setIamPolicy")}
	return m
}

// Tasks is Cloud Tasks's table: "Access control with IAM"
// (https://docs.cloud.google.com/tasks/docs/access-control, read
// 2026-11-19). Google words a denial 'The principal (user or service
// account) lacks IAM permission "P" for the resource "R" (or the resource
// may not exist).', with no ErrorInfo. A task inherits its queue's
// policy.
var Tasks = &Service{
	Name:              "cloudtasks.googleapis.com",
	PolicyCollections: []string{"queues"},
	Types:             map[string]string{"queues": "cloudtasks.googleapis.com/Queue", "tasks": "cloudtasks.googleapis.com/Task"},
	Methods: func() map[string]Method {
		m := sm(map[string][2]string{
			"ListQueues":   {"cloudtasks.queues.list", "parent"},
			"GetQueue":     {"cloudtasks.queues.get", "name"},
			"CreateQueue":  {"cloudtasks.queues.create", "parent"},
			"UpdateQueue":  {"cloudtasks.queues.update", "queue.name"},
			"DeleteQueue":  {"cloudtasks.queues.delete", "name"},
			"PurgeQueue":   {"cloudtasks.queues.purge", "name"},
			"PauseQueue":   {"cloudtasks.queues.pause", "name"},
			"ResumeQueue":  {"cloudtasks.queues.resume", "name"},
			"GetIamPolicy": {"cloudtasks.queues.getIamPolicy", "resource"},
			"SetIamPolicy": {"cloudtasks.queues.setIamPolicy", "resource"},
			"ListTasks":    {"cloudtasks.tasks.list", "parent"},
			"GetTask":      {"cloudtasks.tasks.get", "name"},
			"CreateTask":   {"cloudtasks.tasks.create", "parent"},
			"DeleteTask":   {"cloudtasks.tasks.delete", "name"},
			"RunTask":      {"cloudtasks.tasks.run", "name"},
		}, "/google.cloud.tasks.v2.CloudTasks/")
		// A task's OIDC or OAuth token: "The caller must have
		// iam.serviceAccounts.actAs permission for the service account"
		// (https://docs.cloud.google.com/tasks/docs/reference/rest/v2/OidcToken,
		// read 2026-11-20).
		row := m["/google.cloud.tasks.v2.CloudTasks/CreateTask"]
		row.ActAs = []string{"task.http_request.oauth_token.service_account_email", "task.http_request.oidc_token.service_account_email"}
		m["/google.cloud.tasks.v2.CloudTasks/CreateTask"] = row
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("The principal (user or service account) lacks IAM permission \"%s\" for the resource \"%s\" (or the resource may not exist).", permission, resource),
			permission, resource, false)
	},
}

// AnalyticsHub is BigQuery sharing's table (#1989): the permission each
// method's REST reference names
// (https://docs.cloud.google.com/bigquery/docs/reference/analytics-hub/rest,
// read 2026-11-20), and, where a reference names none (subscribe, revoke,
// ListSharedResourceSubscriptions, ListOrgDataExchanges), the one of
// "BigQuery sharing roles and permissions"
// (https://docs.cloud.google.com/iam/docs/roles-permissions/analyticshub)
// whose name is the method's: subscribe is analyticshub.listings.subscribe
// on the listing ("Analytics Hub Subscriber ... on the publisher's
// listing, exchange, or project",
// https://docs.cloud.google.com/bigquery/docs/analytics-hub-view-subscribe-listings),
// RevokeSubscription analyticshub.subscriptions.delete (UNVERIFIED, re-read 2026-11-20), and
// ListSharedResourceSubscriptions the listing's or exchange's
// viewSubscriptions. An exchange's policy applies to its listings
// ("A data exchange-level grant applies to all listings in that
// exchange"). SubscribeListing also needs bigquery.datasets.create on the
// subscriber's project, and ListOrgDataExchanges answers the exchanges the
// caller may list; the CLI checks those (cmd/cloudburrow/iamenforce.go).
// Google's wording of a denial is UNVERIFIED (re-read 2026-11-20): its newer APIs' "Permission
// 'P' denied on resource 'R' (or it may not exist).", with ErrorInfo
// IAM_PERMISSION_DENIED.
var AnalyticsHub = &Service{
	Name:              "analyticshub.googleapis.com",
	PolicyCollections: []string{"dataExchanges", "listings", "subscriptions"},
	Types: map[string]string{"dataExchanges": "analyticshub.googleapis.com/DataExchange",
		"listings": "analyticshub.googleapis.com/Listing", "subscriptions": "analyticshub.googleapis.com/Subscription"},
	Methods: analyticsHubMethods(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}

func analyticsHubMethods() map[string]Method {
	const prefix = "/google.cloud.bigquery.analyticshub.v1.AnalyticsHubService/"
	m := sm(map[string][2]string{
		"ListDataExchanges":   {"analyticshub.dataExchanges.list", "parent"},
		"GetDataExchange":     {"analyticshub.dataExchanges.get", "name"},
		"CreateDataExchange":  {"analyticshub.dataExchanges.create", "parent"},
		"UpdateDataExchange":  {"analyticshub.dataExchanges.update", "data_exchange.name"},
		"DeleteDataExchange":  {"analyticshub.dataExchanges.delete", "name"},
		"ListListings":        {"analyticshub.listings.list", "parent"},
		"GetListing":          {"analyticshub.listings.get", "name"},
		"CreateListing":       {"analyticshub.listings.create", "parent"},
		"UpdateListing":       {"analyticshub.listings.update", "listing.name"},
		"DeleteListing":       {"analyticshub.listings.delete", "name"},
		"SubscribeListing":    {"analyticshub.listings.subscribe", "name"},
		"GetSubscription":     {"analyticshub.subscriptions.get", "name"},
		"ListSubscriptions":   {"analyticshub.subscriptions.list", "parent"},
		"RefreshSubscription": {"analyticshub.subscriptions.update", "name"},
		"RevokeSubscription":  {"analyticshub.subscriptions.delete", "name"},
		"DeleteSubscription":  {"analyticshub.subscriptions.delete", "name"},
		// Data clean rooms and query templates (#2101): "Subscribe to a
		// clean room" needs analyticshub.dataExchanges.subscribe, and the
		// query template methods the analyticshub.queryTemplates.*
		// permission of their names ("Query templates", required
		// permissions, https://docs.cloud.google.com/bigquery/docs/query-templates, read 2026-11-21).
		"SubscribeDataExchange": {"analyticshub.dataExchanges.subscribe", "name"},
		"CreateQueryTemplate":   {"analyticshub.queryTemplates.create", "parent"},
		"GetQueryTemplate":      {"analyticshub.queryTemplates.get", "name"},
		"ListQueryTemplates":    {"analyticshub.queryTemplates.list", "parent"},
		"UpdateQueryTemplate":   {"analyticshub.queryTemplates.update", "query_template.name"},
		"DeleteQueryTemplate":   {"analyticshub.queryTemplates.delete", "name"},
		"SubmitQueryTemplate":   {"analyticshub.queryTemplates.submit", "name"},
		"ApproveQueryTemplate":  {"analyticshub.queryTemplates.approve", "name"},
	}, prefix)
	kind := func(resource string) string {
		switch {
		case strings.Contains(resource, "/listings/"):
			return "listings"
		case strings.Contains(resource, "/subscriptions/"):
			return "subscriptions"
		}
		return "dataExchanges"
	}
	verb := func(v string) func(string) string {
		return func(resource string) string { return "analyticshub." + kind(resource) + "." + v }
	}
	m[prefix+"GetIamPolicy"] = Method{Field: "resource", PermissionFor: verb("getIamPolicy")}
	m[prefix+"SetIamPolicy"] = Method{Field: "resource", PermissionFor: verb("setIamPolicy")}
	m[prefix+"ListSharedResourceSubscriptions"] = Method{Field: "resource", PermissionFor: verb("viewSubscriptions")}
	return m
}

// Scheduler is Cloud Scheduler's table: the permission each method's REST
// reference names
// (https://docs.cloud.google.com/scheduler/docs/reference/rest/v1/projects.locations.jobs,
// read 2026-11-20): create and list on the location, get, delete, pause,
// resume (cloudscheduler.jobs.enable) and run on the job; patch's
// reference names none, and cloudscheduler.jobs.update is the permission
// of its name in "Cloud Scheduler roles and permissions"
// (https://docs.cloud.google.com/iam/docs/roles-permissions/cloudscheduler),
// as are the Locations mixin's cloudscheduler.locations.get and list.
// "Cloud Scheduler doesn't support resource-level IAM policies"
// (https://docs.cloud.google.com/scheduler/docs/access-control), so only
// the project's, folders' and organization's policies apply. Google's
// wording of a denial is UNVERIFIED (docs re-read 2026-11-20:
// https://docs.cloud.google.com/scheduler/docs/access-control gives none):
// Cloud Tasks', 'The principal (user or service account) lacks IAM
// permission "P" for the resource "R" (or the resource may not exist).',
// with no ErrorInfo.
var Scheduler = &Service{
	Name:  "cloudscheduler.googleapis.com",
	Types: map[string]string{"jobs": "cloudscheduler.googleapis.com/Job", "locations": "cloudscheduler.googleapis.com/Location"},
	Methods: func() map[string]Method {
		m := sm(map[string][2]string{
			"ListJobs":  {"cloudscheduler.jobs.list", "parent"},
			"CreateJob": {"cloudscheduler.jobs.create", "parent"},
			"GetJob":    {"cloudscheduler.jobs.get", "name"},
			"UpdateJob": {"cloudscheduler.jobs.update", "job.name"},
			"DeleteJob": {"cloudscheduler.jobs.delete", "name"},
			"PauseJob":  {"cloudscheduler.jobs.pause", "name"},
			"ResumeJob": {"cloudscheduler.jobs.enable", "name"},
			"RunJob":    {"cloudscheduler.jobs.run", "name"},
		}, "/google.cloud.scheduler.v1.CloudScheduler/")
		// "The caller must have iam.serviceAccounts.actAs permission for
		// the service account" of a job's OIDC or OAuth token (the Job
		// reference, read 2026-11-20).
		for _, k := range []string{"CreateJob", "UpdateJob"} {
			row := m["/google.cloud.scheduler.v1.CloudScheduler/"+k]
			row.ActAs = []string{"job.http_target.oauth_token.service_account_email", "job.http_target.oidc_token.service_account_email"}
			m["/google.cloud.scheduler.v1.CloudScheduler/"+k] = row
		}
		for k, v := range sm(map[string][2]string{
			"GetLocation":   {"cloudscheduler.locations.get", "name"},
			"ListLocations": {"cloudscheduler.locations.list", "name"},
		}, "/google.cloud.location.Locations/") {
			m[k] = v
		}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("The principal (user or service account) lacks IAM permission \"%s\" for the resource \"%s\" (or the resource may not exist).", permission, resource),
			permission, resource, false)
	},
}

// Workflows is Workflows' and Workflow Executions' table, one port and one
// permission namespace (workflows.*): the permission each method's REST
// reference names (https://docs.cloud.google.com/workflows/docs/reference/rest
// and https://docs.cloud.google.com/workflows/docs/reference/executions/rest,
// read 2026-11-20); patch's names none, and workflows.workflows.update is
// the permission of its name in "Workflows access control"
// (https://docs.cloud.google.com/workflows/docs/access-control), as are the
// Locations' and Operations' mixins' workflows.locations.* and
// workflows.operations.get and list (DeleteOperation's has no permission
// there, so it is not checked). The JSON-only methods (step entries,
// callbacks, exportData, deleteExecutionHistory, triggerPubsubExecution)
// are WorkflowsJSON's. Its roles are granted on the project at the
// lowest, so only the project's, folders' and organization's policies
// apply. Google's wording of a denial is UNVERIFIED, re-read 2026-11-20:
// https://docs.cloud.google.com/workflows/docs/access-control gives none.
// Its newer APIs' "Permission 'P' denied on resource 'R' (or it may not
// exist).", with ErrorInfo IAM_PERMISSION_DENIED.
var Workflows = &Service{
	Name: "workflows.googleapis.com",
	Types: map[string]string{"workflows": "workflows.googleapis.com/Workflow",
		"executions": "workflowexecutions.googleapis.com/Execution"},
	Methods: func() map[string]Method {
		m := sm(map[string][2]string{
			"ListWorkflows":         {"workflows.workflows.list", "parent"},
			"GetWorkflow":           {"workflows.workflows.get", "name"},
			"CreateWorkflow":        {"workflows.workflows.create", "parent"},
			"DeleteWorkflow":        {"workflows.workflows.delete", "name"},
			"UpdateWorkflow":        {"workflows.workflows.update", "workflow.name"},
			"ListWorkflowRevisions": {"workflows.workflows.listRevision", "name"},
		}, "/google.cloud.workflows.v1.Workflows/")
		// "Ensure that all principals who deploy or update workflows have
		// permission to attach or act as the service account"
		// (https://docs.cloud.google.com/workflows/docs/authentication,
		// read 2026-11-20).
		for _, k := range []string{"CreateWorkflow", "UpdateWorkflow"} {
			row := m["/google.cloud.workflows.v1.Workflows/"+k]
			row.ActAs = []string{"workflow.service_account"}
			m["/google.cloud.workflows.v1.Workflows/"+k] = row
		}
		for prefix, rows := range map[string]map[string][2]string{
			"/google.cloud.workflows.executions.v1.Executions/": {
				"ListExecutions":  {"workflows.executions.list", "parent"},
				"CreateExecution": {"workflows.executions.create", "parent"},
				"GetExecution":    {"workflows.executions.get", "name"},
				"CancelExecution": {"workflows.executions.cancel", "name"},
			},
			"/google.cloud.location.Locations/": {
				"GetLocation":   {"workflows.locations.get", "name"},
				"ListLocations": {"workflows.locations.list", "name"},
			},
			"/google.longrunning.Operations/": {
				"GetOperation":   {"workflows.operations.get", "name"},
				"ListOperations": {"workflows.operations.list", "name"},
			},
		} {
			for k, v := range sm(rows, prefix) {
				m[k] = v
			}
		}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}

// WorkflowsJSON are the Workflow Executions methods the gRPC API has no
// methods for, served over JSON alone, by their path's pattern: the
// permission each one's REST reference names, on the resource the
// pattern's first group names (read 2026-11-20). A callback endpoint's
// request needs workflows.callbacks.send ("Workflows Invoker" holds it,
// https://docs.cloud.google.com/workflows/docs/access-control), checked
// on the execution, as the callback's own name is not a policy resource.
var WorkflowsJSON = []JSONMethod{
	{Method: "GET", Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/:]+)/stepEntries$`), Permission: "workflows.stepEntries.list"},
	{Method: "GET", Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/:]+/stepEntries/[^/]+)$`), Permission: "workflows.stepEntries.get"},
	{Method: "GET", Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/:]+)/callbacks$`), Permission: "workflows.callbacks.list"},
	{Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/:]+)/callbacks/[^/]+$`), Permission: "workflows.callbacks.send"},
	{Method: "GET", Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/:]+):exportData$`), Permission: "workflows.executions.get"},
	{Method: "POST", Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/:]+):deleteExecutionHistory$`), Permission: "workflows.executions.cancel"},
	{Method: "POST", Pattern: regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/:]+):triggerPubsubExecution$`), Permission: "workflows.executions.create"},
}

// JSONMethod is a method served over JSON alone, matched by its path.
type JSONMethod struct {
	// Method is the HTTP method, "" for any.
	Method string
	// Pattern matches the path; its first group is the resource.
	Pattern    *regexp.Regexp
	Permission string
}

// MatchJSON is the permission and resource of a request to one of
// methods, ok false for none.
func MatchJSON(methods []JSONMethod, httpMethod, path string) (permission, resource string, ok bool) {
	for _, m := range methods {
		if m.Method != "" && m.Method != httpMethod {
			continue
		}
		if g := m.Pattern.FindStringSubmatch(path); g != nil {
			return m.Permission, g[1], true
		}
	}
	return "", "", false
}

func sm(rows map[string][2]string, prefix string) map[string]Method {
	out := make(map[string]Method, len(rows))
	for name, r := range rows {
		out[prefix+name] = Method{Permission: r[0], Field: r[1]}
	}
	return out
}

// PermissionOf is the method's permission on resource.
func (m *Method) PermissionOf(resource string) string {
	if m.PermissionFor != nil {
		return m.PermissionFor(resource)
	}
	return m.Permission
}

// ServiceByHost is the table of a service host
// ("secretmanager.googleapis.com"), nil for none.
func ServiceByHost(host string) *Service {
	for _, s := range Services {
		if s.Name == host {
			return s
		}
	}
	return nil
}

// ParameterManager is Parameter Manager's table (#2054): "Access control
// with IAM" (https://docs.cloud.google.com/secret-manager/parameter-manager/docs/access-control,
// read 2026-11-20) names the roles; their permissions are the IAM roles
// catalogue's (parametermanager.parameters.* and
// parametermanager.parameterVersions.*). Roles are granted on the project
// only ("You can't grant IAM roles at a resource level for Parameter
// Manager"), so no collection keeps its own policy. The denial's wording is
// Secret Manager's (UNVERIFIED: Google's page gives none).
// Docs re-read 2026-11-20, still unanswered: https://docs.cloud.google.com/secret-manager/parameter-manager/docs/access-control
var ParameterManager = &Service{
	Name: "parametermanager.googleapis.com",
	Types: map[string]string{"parameters": "parametermanager.googleapis.com/Parameter",
		"versions": "parametermanager.googleapis.com/ParameterVersion", "templates": "parametermanager.googleapis.com/Template"},
	Methods: sm(map[string][2]string{
		"ListParameters":         {"parametermanager.parameters.list", "parent"},
		"GetParameter":           {"parametermanager.parameters.get", "name"},
		"CreateParameter":        {"parametermanager.parameters.create", "parent"},
		"UpdateParameter":        {"parametermanager.parameters.update", "parameter.name"},
		"DeleteParameter":        {"parametermanager.parameters.delete", "name"},
		"ListParameterVersions":  {"parametermanager.parameterVersions.list", "parent"},
		"GetParameterVersion":    {"parametermanager.parameterVersions.get", "name"},
		"CreateParameterVersion": {"parametermanager.parameterVersions.create", "parent"},
		"UpdateParameterVersion": {"parametermanager.parameterVersions.update", "parameter_version.name"},
		"DeleteParameterVersion": {"parametermanager.parameterVersions.delete", "name"},
		"RenderParameterVersion": {"parametermanager.parameterVersions.render", "name"},
		// Templates (#2063): "Render a parameter template version" names
		// parametermanager.templateversions.render on the template version,
		// and parameterversions.render on the parameter version, which the
		// server checks itself; the rest follow the roles catalogue.
		"ListTemplates":         {"parametermanager.templates.list", "parent"},
		"GetTemplate":           {"parametermanager.templates.get", "name"},
		"CreateTemplate":        {"parametermanager.templates.create", "parent"},
		"UpdateTemplate":        {"parametermanager.templates.update", "template.name"},
		"DeleteTemplate":        {"parametermanager.templates.delete", "name"},
		"ListTemplateVersions":  {"parametermanager.templateVersions.list", "parent"},
		"GetTemplateVersion":    {"parametermanager.templateVersions.get", "name"},
		"CreateTemplateVersion": {"parametermanager.templateVersions.create", "parent"},
		"UpdateTemplateVersion": {"parametermanager.templateVersions.update", "template_version.name"},
		"DeleteTemplateVersion": {"parametermanager.templateVersions.delete", "name"},
		"RenderTemplateVersion": {"parametermanager.templateVersions.render", "name"},
	}, "/google.cloud.parametermanager.v1.ParameterManager/"),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied for resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}
