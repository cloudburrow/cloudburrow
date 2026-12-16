package beamrun

import (
	"strings"
	"testing"
)

// #2569: a job's containers resolve Agent Platform's global host and the
// regional hosts of its region and of the locations its options' resource
// names name (Bigtable_Change_Streams_to_Vector_Search's vectorSearchIndex)
// to the relay, which answers them with the instance's Agent Platform
// endpoint, in plain text as Secret Manager's (no ;host, ;tls or ;pkg).
func TestAgentPlatformHostsOfAJob2569(t *testing.T) {
	live := map[string]string{"localai": "h:7", "storage": "h:1"}
	agentPlatformHosts(live, Job{Region: "us-central1", Options: map[string]any{
		"options": map[string]any{"vectorSearchIndex": "projects/123/locations/europe-west4/indexes/456",
			"experiments": []any{"use_runner_v2"}, "other": "projects/p/locations/us-east1/buckets/b, projects/p/locations/global/x/y"}}})
	want := "aiplatform.googleapis.com,europe-west4-aiplatform.googleapis.com,storage.googleapis.com," +
		"us-central1-aiplatform.googleapis.com,us-east1-aiplatform.googleapis.com"
	if got := strings.Join(jobGoogleHosts(live), ","); got != want {
		t.Errorf("jobGoogleHosts = %s\nwant %s", got, want)
	}
	for _, h := range []string{"aiplatform.googleapis.com", "europe-west4-aiplatform.googleapis.com", "us-central1-aiplatform.googleapis.com"} {
		if got := googleHostTarget(live, h); got != "h:7" {
			t.Errorf("googleHostTarget(%s) = %q, want the instance's Agent Platform endpoint", h, got)
		}
		if googleHTTPHosts[h] {
			t.Errorf("%s's requests' Host is rewritten; gRPC keeps its authority", h)
		}
	}

	// Without Agent Platform on the instance, nothing is routed.
	none := map[string]string{"storage": "h:1"}
	agentPlatformHosts(none, Job{Region: "us-central1", Options: map[string]any{"vectorSearchIndex": "projects/1/locations/us-east1/indexes/2"}})
	if got := strings.Join(jobGoogleHosts(none), ","); got != "storage.googleapis.com" {
		t.Errorf("jobGoogleHosts without Agent Platform = %s", got)
	}
}
