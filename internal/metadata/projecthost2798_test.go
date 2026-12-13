package metadata

import (
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// A project's metadata host (#2798) answers with that project, as a Cloud
// Run instance's metadata server answers with its service's; any other
// name under metadata.google.internal, and a label that is not a project
// ID, are the instance's server, or refused.
func TestMetadataProjectHost2798(t *testing.T) {
	t.Parallel()
	c, _ := testCreds(t)
	srv := serve(t, c)
	get := func(host, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Host = host
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	host := ProjectHost("proj-metrics")
	if host != "cloudburrow-project-proj-metrics.metadata.google.internal" {
		t.Fatalf("ProjectHost = %q", host)
	}
	for path, want := range map[string]string{
		"/computeMetadata/v1/project/project-id":         "proj-metrics",
		"/computeMetadata/v1/project/numeric-project-id": strconv.FormatInt(resource.ProjectNumber("proj-metrics"), 10),
		"/computeMetadata/v1/instance/hostname":          InstanceHostname("proj-metrics"),
	} {
		if code, got := get(host, path); code != http.StatusOK || got != want {
			t.Errorf("%s at %s = %d %q, want %q", path, host, code, got, want)
		}
		if code, got := get(host+":80", path); code != http.StatusOK || got != want {
			t.Errorf("%s at %s:80 = %d %q, want %q", path, host, code, got, want)
		}
	}
	if code, got := get("metadata.google.internal", "/computeMetadata/v1/project/project-id"); code != http.StatusOK || got != "demo" {
		t.Errorf("project-id at metadata.google.internal = %d %q, want the instance's demo", code, got)
	}
	for _, bad := range []string{"cloudburrow-project-UPPER.metadata.google.internal", "cloudburrow-project-ab.metadata.google.internal",
		"cloudburrow-project-proj-metrics.attacker.example", "other-proj-metrics.metadata.google.internal"} {
		if code, got := get(bad, "/computeMetadata/v1/project/project-id"); code == http.StatusOK && got != "demo" {
			t.Errorf("project-id at %s = %d %q; want the instance's project or a refusal", bad, code, got)
		}
	}
	if ProjectHost("Not_A_Project") != "" || ProjectHost("") != "" {
		t.Error("ProjectHost named a host for a string that is not a project ID")
	}
}
