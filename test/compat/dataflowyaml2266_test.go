//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowYAMLRunPythonProviderPackages (#2266): a Beam YAML
// pipeline run with Google's Yaml_Template whose transform is a Python
// provider's (`providers: - type: python, config: {packages: [...]},
// transforms: {Ripen: cbfruit.Ripen}`), from a package of the instance's
// Python index that requires another (cbpeel). The launcher expands it in
// the provider's own environment, which stages its own requirements.txt
// beside the main environment's: Beam 2.78.0's Dataflow runner staged both
// under one name, so the provider's workers installed the main
// environment's requirements and could not import cbfruit; the launcher
// has Beam's own fix (#40699), which stages the second as
// requirements-SHA256.txt. Both are run: with `gcloud dataflow yaml run`
// and an inline pipeline, and with the Go client's LaunchFlexTemplate and a
// pipeline file in Cloud Storage. Each job is DONE and every line was made
// by both packages.
func TestGcloudDataflowYAMLRunPythonProviderPackages(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvRun)
	project := h.Project()
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-yamlprov-%s", project, suffix)
	sc := storageClient(t, h)
	dataflowBucket(t, ctx, sc, project, bucket)

	ver := "1.0." + suffix
	peel, peelWheel := pyWheelDeps(t, "cbpeel", ver, map[string]string{"cbpeel/__init__.py": "def peel(w):\n    return 'peeled ' + w\n"})
	fruit, fruitWheel := pyWheelDeps(t, "cbfruit", ver, map[string]string{"cbfruit/__init__.py": `import apache_beam as beam
from apache_beam.typehints.row_type import RowTypeConstraint
import cbpeel


class Ripen(beam.PTransform):
    def __init__(self, suffix):
        super().__init__()
        self._suffix = suffix

    def expand(self, pcoll):
        suffix = self._suffix
        return pcoll | beam.Map(lambda row: beam.Row(line=cbpeel.peel(row.name) + suffix)).with_output_types(
            RowTypeConstraint.from_fields([("line", str)]))
`}, "cbpeel=="+ver)
	seedProvidedIndex(t, h, [4]string{"cbpeel", ver, peel, string(peelWheel)}, [4]string{"cbfruit", ver, fruit, string(fruitWheel)})

	pipeline := func(out string) string {
		return fmt.Sprintf(`pipeline:
  type: chain
  transforms:
    - type: Create
      config:
        elements:
          - {name: kiwi}
          - {name: fig}
    - type: Ripen
      config:
        suffix: "!"
    - type: WriteToText
      config:
        path: %s
providers:
  - type: python
    config:
      packages:
        - cbfruit==%s
    transforms:
      Ripen: cbfruit.Ripen
`, out, ver)
	}
	check := func(id, prefix string) {
		t.Helper()
		if j := waitYAMLJob(t, ctx, c, project, id); j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
			t.Fatalf("the YAML template's job is %s:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, id))
		}
		got := readOutputs(t, ctx, sc, bucket, prefix)
		for _, want := range []string{"peeled kiwi!", "peeled fig!"} {
			if !strings.Contains(got, want) {
				t.Errorf("the job's output under %s lacks %q:\n%s", prefix, want, got)
			}
		}
	}

	gcRun := gcloudDataflow(t, h, project)
	out, err := gcRun("dataflow", "yaml", "run", "yaml-prov-"+suffix, "--region=us-central1",
		"--yaml-pipeline="+pipeline("gs://"+bucket+"/out/gcloud"), "--temp-location=gs://"+bucket+"/tmp", "--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow yaml run: %v\n%s", err, out)
	}
	check(strings.TrimSpace(out), "out/gcloud")

	put := bucketWriter(t, ctx, sc, bucket)
	put("pipelines/provider.yaml", pipeline("gs://"+bucket+"/out/client"))
	resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: "yaml-prov-client-" + suffix,
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/Yaml_Template"},
			Parameters:  map[string]string{"yaml_pipeline_file": "gs://" + bucket + "/pipelines/provider.yaml"},
			Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://" + bucket + "/tmp"}}})
	if err != nil {
		t.Fatalf("LaunchFlexTemplate(Yaml_Template): %v", err)
	}
	check(resp.GetJob().GetId(), "out/client")
}
