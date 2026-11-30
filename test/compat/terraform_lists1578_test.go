//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/iterator"
)

// covers: storage.buckets.list, cloudresourcemanager.projects.list, google.cloud.resourcemanager.v3.Folders/ListFolders
//
// TestTerraformListDataSourcesIntercepted (#1578): google_storage_buckets,
// google_projects and google_folders, which hashicorp/google 8.12.0 lists
// at literal URLs (https://storage.googleapis.com/storage/v1/b,
// https://cloudresourcemanager.googleapis.com/v1/projects and /v3/folders)
// whatever its custom endpoints say, are served locally under `cloudburrow
// terraform --intercept-hardcoded`: over two buckets, a folder with two
// child folders and a project in it, all made by the same module, each data
// source lists what the official client lists (the storage client's
// Buckets with the prefix, the v1 client's projects.list with the filter,
// the v3 client's ListFolders), the intercept says it served both hosts,
// the tools container's egress block logs no escape, and the plan is clean
// after. Without the flag the wrapper refuses all three
// (TestTerraformRefusesHardCodedDataSources).
func TestTerraformListDataSourcesIntercepted(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvStorage) // the storage shard, which serves Resource Manager too
	h.Endpoint(EnvResourceManager)
	fc, _, _ := foldersClients(t, h)
	v1 := rmV1(t, h)
	sc := storageClient(t, h)

	folder := folderLabel(h, "tflists-")
	project := v1ID(h, "tflists-")
	prefix := strings.ToLower(strings.ReplaceAll(v1ID(h, "tfl-"), "_", "-"))
	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	m.write(fmt.Sprintf(`
resource "google_folder" "f" {
  display_name        = %[1]q
  parent              = %[2]q
  deletion_protection = false
}
resource "google_folder" "child" {
  for_each            = toset(["a", "b"])
  display_name        = "child-${each.key}"
  parent              = google_folder.f.name
  deletion_protection = false
}
resource "google_project" "p" {
  project_id      = %[3]q
  name            = "lists"
  folder_id       = google_folder.f.folder_id
  deletion_policy = "DELETE"
}
resource "google_storage_bucket" "b" {
  for_each      = toset(["one", "two"])
  project       = %[4]q
  name          = "%[5]s-${each.key}"
  location      = "US"
  force_destroy = true
}
data "google_folders" "c" {
  parent_id  = google_folder.f.name
  depends_on = [google_folder.child]
}
data "google_projects" "p" {
  filter     = "parent.type:folder parent.id:${google_folder.f.folder_id}"
  depends_on = [google_project.p]
}
data "google_storage_buckets" "b" {
  project    = %[4]q
  prefix     = %[5]q
  depends_on = [google_storage_bucket.b]
}
output "lists" {
  value = {
    folders  = sort([for f in data.google_folders.c.folders : f.display_name])
    projects = sort([for p in data.google_projects.p.projects : p.project_id])
    buckets  = sort([for b in data.google_storage_buckets.b.buckets : b.name])
    filter   = data.google_projects.p.filter
    parent   = google_folder.f.name
  }
}
`, folder, localOrg, project, h.Project(), prefix))
	m.must("init", "-input=false", "-no-color")
	escapes := toolEscapes(t)
	out, err := m.tf("apply", "-auto-approve", "-input=false", "-no-color")
	if strings.Contains(out, "ignores SSL_CERT_FILE") {
		t.Skipf("the provider cannot trust the intercept's CA on this OS:\n%s", lastLines(out, 5))
	}
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, lastLines(out, 30))
	}
	if got := escapes(); len(got) != 0 {
		t.Errorf("the list data sources with --intercept-hardcoded tried to leave the machine: %v", got)
	}
	for _, host := range []string{"storage.googleapis.com", "cloudresourcemanager.googleapis.com"} {
		if !interceptServedHost(out, host) {
			t.Errorf("the data sources' calls to %s did not go through the intercept:\n%s", host, lastLines(out, 30))
		}
	}
	var got struct {
		Folders  []string `json:"folders"`
		Projects []string `json:"projects"`
		Buckets  []string `json:"buckets"`
		Filter   string   `json:"filter"`
		Parent   string   `json:"parent"`
	}
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "lists")), &got); err != nil {
		t.Fatalf("output lists: %v", err)
	}

	f, err := fc.GetFolder(h.Context(), &rmpb.GetFolderRequest{Name: got.Parent})
	if err != nil || f.GetDisplayName() != folder {
		t.Fatalf("GetFolder(%s) = %v, %v; want %s", got.Parent, f, err, folder)
	}
	var wantFolders []string
	it := fc.ListFolders(h.Context(), &rmpb.ListFoldersRequest{Parent: got.Parent})
	for {
		c, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListFolders(%s): %v", got.Parent, err)
		}
		wantFolders = append(wantFolders, c.GetDisplayName())
	}
	slices.Sort(wantFolders)
	if len(wantFolders) != 2 || !slices.Equal(got.Folders, wantFolders) {
		t.Errorf("google_folders = %v; the official client lists %v (want child-a and child-b)", got.Folders, wantFolders)
	}

	list, err := v1.Projects.List().Filter(got.Filter).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 projects.list(%q): %v", got.Filter, err)
	}
	var wantProjects []string
	for _, p := range list.Projects {
		wantProjects = append(wantProjects, p.ProjectId)
	}
	slices.Sort(wantProjects)
	if !slices.Equal(wantProjects, []string{project}) || !slices.Equal(got.Projects, wantProjects) {
		t.Errorf("google_projects = %v; the official client lists %v (want %s)", got.Projects, wantProjects, project)
	}

	var wantBuckets []string
	bit := sc.Buckets(h.Context(), h.Project())
	bit.Prefix = prefix
	for {
		b, err := bit.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("Buckets(%s, prefix %s): %v", h.Project(), prefix, err)
		}
		wantBuckets = append(wantBuckets, b.Name)
	}
	slices.Sort(wantBuckets)
	if !slices.Equal(wantBuckets, []string{prefix + "-one", prefix + "-two"}) || !slices.Equal(got.Buckets, wantBuckets) {
		t.Errorf("google_storage_buckets = %v; the official client lists %v", got.Buckets, wantBuckets)
	}
	m.planClean()
}

// covers: google.iam.admin.v1.IAM/QueryTestablePermissions
//
// TestTerraformIAMTestablePermissions (#1578): hashicorp/google 8.11.0 and
// later build google_iam_testable_permissions' URL from
// iam_beta_custom_endpoint (8.10.0 and before post to a literal
// https://iam.googleapis.com/v1/), so with the pinned 8.12.0 in the lock
// the plain wrapper no longer refuses it and the provider reaches the
// Resource Manager port: for a project the module makes, the default (GA,
// SUPPORTED) and a TESTING read over ALPHA, BETA and GA each list exactly
// what the official IAM admin client's QueryTestablePermissions lists with
// the provider's own filter, and the tools container's egress block logs no
// escape (a call to Google would fail the apply). The instance does not
// know a permission's launch stage, which Google publishes for none
// (docs/gaps.md, #1743), so it sends none; the provider keeps only
// permissions with a stage, so today both lists are empty, where Google's
// are not. The comparison holds whatever stages the server learns. An older provider stays refused unless --intercept-hardcoded
// serves the literal host (cmd/cloudburrow's TestTestablePermissionsPointable
// and TestTerraformInterceptServesTheListHosts).
func TestTerraformIAMTestablePermissions(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvStorage) // in the storage shard alone, beside the other wrapper tests
	ac := iamAdmin(t, h)
	project := v1ID(h, "tftestable-")
	resource := "//cloudresourcemanager.googleapis.com/projects/" + project

	m := newTFModule(t)
	m.write(fmt.Sprintf(`
resource "google_project" "p" {
  project_id      = %[2]q
  name            = "testable permissions"
  org_id          = %[3]q
  deletion_policy = "DELETE"
}
data "google_iam_testable_permissions" "ga" {
  full_resource_name = "//cloudresourcemanager.googleapis.com/${google_project.p.id}"
}
data "google_iam_testable_permissions" "testing" {
  full_resource_name   = "//cloudresourcemanager.googleapis.com/${google_project.p.id}"
  stages               = ["ALPHA", "BETA", "GA"]
  custom_support_level = "TESTING"
}
output "ga"      { value = [for p in data.google_iam_testable_permissions.ga.permissions : p.name] }
output "testing" { value = [for p in data.google_iam_testable_permissions.testing.permissions : p.name] }
`, resource, project, strings.TrimPrefix(localOrg, "organizations/")))
	m.must("init", "-input=false", "-no-color")
	escapes := toolEscapes(t)
	m.apply()
	if got := escapes(); len(got) != 0 {
		t.Errorf("google_iam_testable_permissions tried to leave the machine: %v", got)
	}

	var all []*adminpb.Permission
	for token := ""; ; {
		res, err := ac.QueryTestablePermissions(h.Context(), &adminpb.QueryTestablePermissionsRequest{FullResourceName: resource, PageSize: 500, PageToken: token})
		if err != nil {
			t.Fatalf("QueryTestablePermissions(%s): %v", resource, err)
		}
		all = append(all, res.GetPermissions()...)
		if token = res.GetNextPageToken(); token == "" {
			break
		}
	}
	if len(all) == 0 {
		t.Fatalf("the official client lists no testable permission on %s", resource)
	}
	// The provider's filter (flattenTestablePermissionsList): SUPPORTED
	// keeps an unset level too; any other level must match; the stage must
	// be one of those asked for.
	want := func(level adminpb.Permission_CustomRolesSupportLevel, stages ...string) []string {
		var out []string
		for _, p := range all {
			// The JSON the provider reads leaves out a zero enum, so a
			// permission whose stage is ALPHA (or unset) has no stage there
			// and the provider drops it.
			if p.GetCustomRolesSupportLevel() == level && p.GetStage() != adminpb.Permission_ALPHA && slices.Contains(stages, p.GetStage().String()) {
				out = append(out, p.GetName())
			}
		}
		return out
	}
	for _, c := range []struct {
		output string
		want   []string
	}{
		{"ga", want(adminpb.Permission_SUPPORTED, "GA")},
		{"testing", want(adminpb.Permission_TESTING, "ALPHA", "BETA", "GA")},
	} {
		var got []string
		if err := json.Unmarshal([]byte(m.stdout("output", "-json", c.output)), &got); err != nil {
			t.Fatalf("output %s: %v", c.output, err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("google_iam_testable_permissions.%s lists %d permissions; the official client %d (first difference %s)", c.output, len(got), len(c.want), firstDiff(got, c.want))
		}
	}
	m.planClean()
}

// firstDiff names the first index where a and b differ.
func firstDiff(a, b []string) string {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return fmt.Sprintf("at %d: %q vs %q", i, a[i], b[i])
		}
	}
	return fmt.Sprintf("lengths %d vs %d", len(a), len(b))
}
