package main

import (
	"testing"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestPipelineGraphLinksDataflowJob (#2362): a task whose gcp_resources
// output names a Dataflow job (GCPC's DataflowPythonJobOp,
// DataflowFlexTemplateJobOp, WaitGcpResourcesOp) shows it in its Node
// info, linked to the job's page.
func TestPipelineGraphLinksDataflowJob(t *testing.T) {
	res := `{"resources": [{"resourceType": "DataflowJob", "resourceUri": "https://dataflow.googleapis.com/v1b3/projects/p1/locations/us-central1/jobs/2026-12-01_10_00_00-123"}]}`
	meta, _ := structpb.NewStruct(map[string]any{"output:gcp_resources": res})
	j := &aiplatformpb.PipelineJob{Name: "projects/p1/locations/us-central1/pipelineJobs/run1",
		JobDetail: &aiplatformpb.PipelineJobDetail{TaskDetails: []*aiplatformpb.PipelineTaskDetail{
			{TaskId: 1, TaskName: "root"},
			{TaskId: 2, ParentTaskId: 1, TaskName: "python-job", TaskUniqueName: "dataflow-python", State: aiplatformpb.PipelineTaskDetail_SUCCEEDED,
				Execution: &aiplatformpb.Execution{Name: "projects/p1/locations/us-central1/metadataStores/default/executions/e1", Metadata: meta}},
		}}}
	g := pipelineGraph(j, nil, "p1")
	found := false
	for _, n := range g.Nodes {
		for _, grp := range n.Info {
			for _, p := range grp.Properties {
				if p.Label == "Dataflow job" {
					found = true
					if p.Value != "2026-12-01_10_00_00-123" || p.Link != "/dataflow/jobs/us-central1%2F2026-12-01_10_00_00-123?project=p1" {
						t.Errorf("the Dataflow job property = %+v", p)
					}
				}
			}
		}
	}
	if !found {
		t.Errorf("python-job's Node info has no Dataflow job: %+v", g.Nodes)
	}
	if got := gcpDataflowJobs(`{"resources": [{"resourceType": "CustomJob", "resourceUri": "https://dataflow.googleapis.com/v1b3/projects/p/locations/l/jobs/j"}]}`); len(got) != 0 {
		t.Errorf("a CustomJob resource = %v", got)
	}
}
