package vertexai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestInferenceTimeout2623: an endpoint's client_connection_config
// inference_timeout is at most one hour, changed by
// UpdateEndpointLongRunning alone (which changes nothing else), and bounds
// a prediction relayed to its deployed model; without one, Google's
// 600 s default does.
func TestInferenceTimeout2623(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{"predictions":[1]}`)
	}))
	defer backend.Close()
	s := NewServer(nil)
	s.SetEndpoints(nil, func() string { return strings.TrimPrefix(backend.URL, "http://") }, nil)
	s.SetRegistry(filepath.Join(t.TempDir(), "registry.json"), &fakeRunner{}, &fakeArtifacts{})
	joinRegistry(t, s)
	ctx := context.Background()
	ms, es, ps := &modelService{s: s}, &endpointService{s: s}, &predictionService{s: s}
	parent := "projects/p/locations/us-central1"
	timeout := func(d time.Duration) *aiplatformpb.ClientConnectionConfig {
		return &aiplatformpb.ClientConnectionConfig{InferenceTimeout: durationpb.New(d)}
	}

	for _, d := range []time.Duration{0, -time.Second, time.Hour + time.Second} {
		if _, err := es.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, Endpoint: &aiplatformpb.Endpoint{
			DisplayName: "e", ClientConnectionConfig: timeout(d)}}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("create with inference_timeout %v = %v, want INVALID_ARGUMENT", d, err)
		}
	}
	if _, err := es.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, EndpointId: "ep1", Endpoint: &aiplatformpb.Endpoint{
		DisplayName: "e", ClientConnectionConfig: timeout(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	ep := parent + "/endpoints/ep1"
	if d := s.registryInferenceTimeout("p", "us-central1", "ep1"); d != time.Hour {
		t.Errorf("ep1's relay timeout = %v, want its inference_timeout, 1h", d)
	}
	// With no inference_timeout, Google's documented default: "The default
	// timeout duration for inference requests is 600 seconds".
	if _, err := es.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, EndpointId: "ep0", Endpoint: &aiplatformpb.Endpoint{DisplayName: "e0"}}); err != nil {
		t.Fatal(err)
	}
	if d := s.registryInferenceTimeout("p", "us-central1", "ep0"); d != 600*time.Second {
		t.Errorf("the relay timeout of an endpoint with no inference_timeout = %v, want 600s", d)
	}
	if _, err := es.UpdateEndpoint(ctx, &aiplatformpb.UpdateEndpointRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep, ClientConnectionConfig: timeout(time.Second)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"client_connection_config"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateEndpoint of client_connection_config = %v, want INVALID_ARGUMENT", err)
	}
	if _, err := es.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep,
		DisplayName: "other", ClientConnectionConfig: timeout(time.Second)}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateEndpointLongRunning changing display_name = %v, want INVALID_ARGUMENT", err)
	}
	if _, err := es.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep,
		ClientConnectionConfig: timeout(2 * time.Hour)}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateEndpointLongRunning to two hours = %v, want INVALID_ARGUMENT", err)
	}
	op, err := es.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep,
		DisplayName: "e", ClientConnectionConfig: timeout(time.Second)}})
	if err != nil || !op.GetDone() {
		t.Fatalf("UpdateEndpointLongRunning = %v, %v", op, err)
	}
	got, _ := es.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: ep})
	if got.GetClientConnectionConfig().GetInferenceTimeout().AsDuration() != time.Second || got.GetDisplayName() != "e" {
		t.Fatalf("endpoint after the update = %v", got)
	}

	spec := &aiplatformpb.ModelContainerSpec{ImageUri: "dev.local/m:1", PredictRoute: "/predict", HealthRoute: "/health",
		Ports: []*aiplatformpb.Port{{ContainerPort: 9000}}}
	mop, err := ms.UploadModel(ctx, &aiplatformpb.UploadModelRequest{Parent: parent, ModelId: "m", Model: &aiplatformpb.Model{DisplayName: "m", ContainerSpec: spec}})
	if err != nil || !mop.GetDone() {
		t.Fatalf("UploadModel = %v, %v", mop, err)
	}
	dop, err := es.DeployModel(ctx, &aiplatformpb.DeployModelRequest{Endpoint: ep, DeployedModel: &aiplatformpb.DeployedModel{
		Id: "111", Model: parent + "/models/m", PredictionResources: &aiplatformpb.DeployedModel_DedicatedResources{DedicatedResources: &aiplatformpb.DedicatedResources{
			MachineSpec: &aiplatformpb.MachineSpec{MachineType: "n1-standard-2"}, MinReplicaCount: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	waitOp(t, s, dop.GetName())
	start := time.Now()
	_, err = ps.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: ep, Instances: []*structpb.Value{structpb.NewNumberValue(1)}})
	if status.Code(err) != codes.DeadlineExceeded || time.Since(start) > 2500*time.Millisecond {
		t.Fatalf("Predict past the 1 s inference timeout = %v after %v, want DEADLINE_EXCEEDED", err, time.Since(start))
	}
	if _, err := es.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep,
		ClientConnectionConfig: timeout(10 * time.Second)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: ep, Instances: []*structpb.Value{structpb.NewNumberValue(1)}}); err != nil {
		t.Fatalf("Predict within the 10 s inference timeout: %v", err)
	}
}
