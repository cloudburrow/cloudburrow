package apiauth

import "strings"

// ServiceOf is the googleapis.com name of the API a gRPC method belongs
// to, which ErrorInfo names, for a port that serves several APIs. The
// names are the APIs' endpoints (each API's reference page names its
// service endpoint, read 2026-12-24); a package not listed is named by
// its product segment, google.cloud.X.vN as X.googleapis.com.
func ServiceOf(fullMethod string) string {
	pkg := strings.TrimPrefix(fullMethod, "/")
	if i := strings.LastIndex(pkg, "/"); i >= 0 {
		pkg = pkg[:i]
	}
	if i := strings.LastIndex(pkg, "."); i >= 0 {
		pkg = pkg[:i] // drop the service: google.cloud.tasks.v2
	}
	for p, s := range servicePackages {
		if pkg == p || strings.HasPrefix(pkg, p+".") {
			return s
		}
	}
	parts := strings.Split(pkg, ".")
	if len(parts) >= 3 && parts[0] == "google" {
		name := parts[1]
		if name == "cloud" || name == "devtools" {
			name = parts[2]
		}
		return name + ".googleapis.com"
	}
	return ""
}

// servicePackages are the packages whose API's name is not their product
// segment.
var servicePackages = map[string]string{
	"google.cloud.tasks":                 "cloudtasks.googleapis.com",
	"google.cloud.kms":                   "cloudkms.googleapis.com",
	"google.cloud.scheduler":             "cloudscheduler.googleapis.com",
	"google.cloud.functions":             "cloudfunctions.googleapis.com",
	"google.cloud.resourcemanager":       "cloudresourcemanager.googleapis.com",
	"google.cloud.orgpolicy":             "orgpolicy.googleapis.com",
	"google.cloud.redis":                 "redis.googleapis.com",
	"google.cloud.memorystore":           "memorystore.googleapis.com",
	"google.cloud.security.privateca":    "privateca.googleapis.com",
	"google.cloud.bigquery.storage":      "bigquerystorage.googleapis.com",
	"google.cloud.bigquery.datatransfer": "bigquerydatatransfer.googleapis.com",
	"google.cloud.bigquery.analyticshub": "analyticshub.googleapis.com",
	"google.cloud.datacatalog.lineage":   "datalineage.googleapis.com",
	"google.cloud.clouddms":              "datamigration.googleapis.com",
	"google.cloud.workflows.executions":  "workflowexecutions.googleapis.com",
	"google.cloud.secretmanager":         "secretmanager.googleapis.com",
	"google.cloud.aiplatform":            "aiplatform.googleapis.com",
	"google.devtools.cloudbuild":         "cloudbuild.googleapis.com",
	"google.devtools.cloudtrace":         "cloudtrace.googleapis.com",
	"google.devtools.artifactregistry":   "artifactregistry.googleapis.com",
	"google.iam.admin":                   "iam.googleapis.com",
	"google.iam.credentials":             "iamcredentials.googleapis.com",
	"google.iam.v2":                      "iam.googleapis.com",
	"google.iam.v3":                      "iam.googleapis.com",
	"google.container":                   "container.googleapis.com",
	"google.monitoring":                  "monitoring.googleapis.com",
	"google.logging":                     "logging.googleapis.com",
	"google.pubsub":                      "pubsub.googleapis.com",
	"google.spanner":                     "spanner.googleapis.com",
	"google.bigtable":                    "bigtable.googleapis.com",
	"google.datastore":                   "datastore.googleapis.com",
	"google.firestore":                   "firestore.googleapis.com",
	"google.storage":                     "storage.googleapis.com",
	"google.longrunning":                 "",
}
