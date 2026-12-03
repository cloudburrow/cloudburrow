package dataflow

import (
	"context"
	"testing"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// heldLauncher is a Flex Template's launcher that runs until it is
// cancelled, as a program still building its pipeline does.
type heldLauncher struct {
	started chan struct{}
	ended   chan error
}

func (l heldLauncher) Launch(ctx context.Context, _ FlexLaunch) error {
	close(l.started)
	<-ctx.Done()
	l.ended <- ctx.Err()
	return ctx.Err()
}

// TestResetStopsAFlexLauncher (#2401): a project's reset stops a Flex
// Template's launcher still running, before it submits its pipeline as a
// new job of the reset project.
func TestResetStopsAFlexLauncher(t *testing.T) {
	spec := `{"image": "us-central1-docker.pkg.dev/p/r/flex:1", "sdkInfo": {"language": "PYTHON"}, "metadata": {"name": "words"}}`
	l := heldLauncher{started: make(chan struct{}), ended: make(chan error, 1)}
	s := newTestServer(t, Options{Storage: memStorage{"gs://b/flex.json": spec}, Launcher: l})
	if _, err := s.LaunchFlexTemplate(context.Background(), &dataflowpb.LaunchFlexTemplateRequest{ProjectId: "p", Location: DefaultLocation,
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: "flex",
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://b/flex.json"},
			Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://b/tmp"}}}); err != nil {
		t.Fatal(err)
	}
	<-l.started
	if err := s.Reset("p"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.ended:
	default:
		t.Fatal("Reset returned with the Flex Template's launcher still running")
	}
}
