"""Google Cloud Pipeline Components' ModelBatchPredictOp on Agent Platform
Pipelines, against a CloudBurrow instance (#2387):
TestPythonGCPCBatchPredictionLabels runs this in a container on an
internal Docker network whose only route is a relay to the instance's
Agent Platform port (host.docker.internal).

With the pinned SDKs (google-cloud-pipeline-components, kfp,
google-cloud-aiplatform 1.x), as Google's guides use them: a pipeline
imports the Model Registry model CB_MODEL (a google.VertexModel artifact,
dsl.importer) and runs two ModelBatchPredictOp tasks of it over the JSON
Lines instances CB_SOURCE into CB_DEST: "batch-predict", labelled
team=compat, and "batch-predict-own-billing", whose labels set the run's
billing ID key (vertex-ai-pipelines-run-billing-id) themselves.
aiplatform.PipelineJob runs it.

The credential is the instance's ADC fixture in the universe
cloudburrow.localhost (docs/security.md). Prints one line, RESULT followed
by JSON: the run.
"""

import json
import os
import sys
import tempfile

from google.cloud import aiplatform
from google.oauth2 import service_account
from google.protobuf import json_format
from google_cloud_pipeline_components.types.artifact_types import VertexModel
from google_cloud_pipeline_components.v1.batch_predict_job import ModelBatchPredictOp
from kfp import compiler, dsl

LOCATION = os.environ.get("CB_LOCATION", "us-central1")
ENV = os.environ


@dsl.pipeline(name="cb-gcpc-batch-labels")
def batch(project: str):
    model = dsl.importer(
        artifact_uri="https://" + LOCATION + "-aiplatform.googleapis.com/v1/" + ENV.get("CB_MODEL", ""),
        artifact_class=VertexModel,
        metadata={"resourceName": ENV.get("CB_MODEL", "")},
    ).set_display_name("model")
    for name, labels in (
        ("batch-predict", {"team": "compat"}),
        ("batch-predict-own-billing", {"vertex-ai-pipelines-run-billing-id": "user-set"}),
    ):
        ModelBatchPredictOp(
            project=project,
            location=LOCATION,
            job_display_name="cb-" + name,
            model=model.output,
            gcs_source_uris=[ENV.get("CB_SOURCE", "")],
            instances_format="jsonl",
            predictions_format="jsonl",
            gcs_destination_output_uri_prefix=ENV.get("CB_DEST", "") + "/" + name,
            manual_batch_tuning_parameters_batch_size=2,
            labels=labels,
        ).set_display_name(name)


def main():
    endpoint = ENV["CB_ENDPOINT"]
    if not endpoint.startswith("http://"):
        sys.exit("CB_ENDPOINT must be the instance's http:// address")
    project = ENV["CB_PROJECT"]
    creds = service_account.Credentials.from_service_account_file(
        ENV["CB_CREDENTIALS"], scopes=["https://www.googleapis.com/auth/cloud-platform"]
    ).with_universe_domain("cloudburrow.localhost")
    aiplatform.init(project=project, location=LOCATION, credentials=creds, api_endpoint=endpoint,
                    api_transport="rest", staging_bucket=ENV["CB_STAGING"])
    with tempfile.TemporaryDirectory() as d:
        path = os.path.join(d, "batch.yaml")
        compiler.Compiler().compile(batch, path)
        job = aiplatform.PipelineJob(display_name="cb-gcpc-batch-labels", template_path=path,
                                     pipeline_root=ENV["CB_PIPELINE_ROOT"], parameter_values={"project": project},
                                     enable_caching=False)
        job.submit()
        try:
            job.wait()
        except RuntimeError as e:
            print("the run failed:", e, file=sys.stderr)
    print("RESULT " + json.dumps({"run": json_format.MessageToDict(job.gca_resource._pb)}))


if __name__ == "__main__":
    main()
