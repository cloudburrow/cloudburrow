package dataflow

import (
	"context"
	"testing"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestRunServiceAccount (#2266): a job's run carries its worker service
// account, which its workers run as on its network:
// environment.serviceAccountEmail, as the SDKs' DataflowRunners set it,
// else the serviceAccount (Java) or service_account_email (Python)
// pipeline option; "" (the default account) when neither is set.
func TestRunServiceAccount(t *testing.T) {
	runs := make(chan Run, 4)
	s := newTestServer(t, Options{Engine: &fakeEngine{runs: runs}})
	ctx := context.Background()
	env := job("env", false)
	env.Environment.ServiceAccountEmail = "env@p.iam.gserviceaccount.com"
	opt := job("opt", false)
	opt.Environment.SdkPipelineOptions, _ = structpb.NewStruct(map[string]any{"options": map[string]any{"pipelineUrl": "gs://b/p.pb",
		"service_account_email": "opt@p.iam.gserviceaccount.com"}})
	for _, c := range []struct {
		j    *dataflowpb.Job
		want string
	}{{env, "env@p.iam.gserviceaccount.com"}, {opt, "opt@p.iam.gserviceaccount.com"}, {job("none", false), ""}} {
		if _, err := s.CreateJob(ctx, &dataflowpb.CreateJobRequest{ProjectId: "p", Job: c.j}); err != nil {
			t.Fatal(err)
		}
		if r := <-runs; r.ServiceAccount != c.want {
			t.Errorf("%s's run has service account %q; want %q", c.j.Name, r.ServiceAccount, c.want)
		}
	}
}
