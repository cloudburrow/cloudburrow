package metadata

import (
	"net/url"
	"os"
	"testing"

	gcpdetector "github.com/GoogleCloudPlatform/opentelemetry-operations-go/detectors/gcp"
)

// OpenTelemetry's GCP resource detector (Google's
// opentelemetry-operations-go/detectors/gcp, which the contrib detector
// gcsfuse sets up its tracing with wraps) finds a whole Compute Engine
// resource at the metadata server (#2620). Without instance/hostname it
// failed the resource, and Cloud Storage FUSE gave up its tracing: "error
// detecting resource: partial resource: metadata: GCE metadata
// "instance/hostname" not defined". Not parallel: GCE_METADATA_HOST is the
// process's, and the metadata client caches its first OnGCE answer.
func TestTheGCPResourceDetectorFindsAComputeEngineResource(t *testing.T) {
	c, _ := testCreds(t)
	srv := serve(t, c)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Only this server is asked: never 169.254.169.254 or Google's name.
	t.Setenv("GCE_METADATA_HOST", u.Host)
	// Off Kubernetes, as on a Compute Engine VM (a pod of the instance's
	// cluster is, and finds no cluster-name, so it is the same).
	if v, ok := os.LookupEnv("KUBERNETES_SERVICE_HOST"); ok {
		os.Unsetenv("KUBERNETES_SERVICE_HOST")
		t.Cleanup(func() { os.Setenv("KUBERNETES_SERVICE_HOST", v) })
	}
	d := gcpdetector.NewDetector()
	if p := d.CloudPlatform(); p != gcpdetector.GCE {
		t.Fatalf("CloudPlatform() = %v; want GCE", p)
	}
	for name, get := range map[string]func() (string, error){
		"ProjectID": d.ProjectID, "GCEHostType": d.GCEHostType, "GCEHostID": d.GCEHostID,
		"GCEHostName": d.GCEHostName, "GCEInstanceName": d.GCEInstanceName, "GCEInstanceHostname": d.GCEInstanceHostname,
	} {
		if v, err := get(); err != nil || v == "" {
			t.Errorf("%s() = %q, %v", name, v, err)
		}
	}
	if h, _ := d.GCEInstanceHostname(); h != InstanceHostname("demo") {
		t.Errorf("GCEInstanceHostname() = %q; want %q", h, InstanceHostname("demo"))
	}
	if zone, region, err := d.GCEAvailabilityZoneAndRegion(); err != nil || zone != DefaultZone || region != "us-central1" {
		t.Errorf("GCEAvailabilityZoneAndRegion() = %q, %q, %v", zone, region, err)
	}
}
