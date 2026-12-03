package vertexai

import (
	"testing"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/proto"
)

// TestUploadedModelToUpload (#1578): a succeeded pipeline's model_to_upload
// is the requested Model with only the uploaded model's name and version
// populated, as Google documents; the job's artifact_uri and the registry's
// own fields stay out, and the request is not changed.
func TestUploadedModelToUpload(t *testing.T) {
	requested := &aiplatformpb.Model{DisplayName: "m", Description: "d",
		ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: "img", PredictRoute: "/predict"}}
	before := proto.Clone(requested)
	got := uploadedModelToUpload(requested, &aiplatformpb.UploadModelResponse{Model: "projects/p/locations/us-central1/models/m1", ModelVersionId: "2"})
	want := &aiplatformpb.Model{Name: "projects/p/locations/us-central1/models/m1", VersionId: "2", DisplayName: "m", Description: "d",
		ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: "img", PredictRoute: "/predict"}}
	if !proto.Equal(got, want) {
		t.Errorf("model_to_upload = %v; want %v", got, want)
	}
	if !proto.Equal(requested, before) {
		t.Errorf("the request changed: %v", requested)
	}
}
