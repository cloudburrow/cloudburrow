"""Google Cloud Pipeline Components' Dataflow components on Agent Platform
Pipelines, against a CloudBurrow instance (#2362).

TestPythonDataflowPipelineComponents and
TestPythonDataflowPipelineComponentsCancel run this in a container on an
internal Docker network whose one route is a relay to the instance's Agent
Platform port (host.docker.internal). With the pinned SDKs
(google-cloud-pipeline-components 2.23.0, kfp, google-cloud-aiplatform 1.x),
as Google's guides use them, kfp compiles each pipeline and
aiplatform.PipelineJob runs it:

  - CB_MODE=batch: DataflowPythonJobOp launches the Beam program
    CB_MODULE (a word count of CB_INPUT into CB_PY_OUTPUT), its launcher
    given the requirements file CB_REQS, and
    DataflowFlexTemplateJobOp the Flex Template CB_FLEX_SPEC (the same
    count into CB_FLEX_OUTPUT), and a WaitGcpResourcesOp waits for each
    job (the "batch" run); then a run whose DataflowPythonJobOp's program
    reads a file that does not exist and whose DataflowFlexTemplateJobOp
    names a spec that does not exist, both of which fail (the "errors" run);
  - CB_MODE=cancel: DataflowPythonJobOp launches CB_MODULE as a streaming
    job (CB_SUBSCRIPTION to CB_TOPIC) and WaitGcpResourcesOp waits for it;
    once the wait task runs, PipelineJob.cancel() cancels the run (the
    "cancel" run, with the Dataflow job's gcp_resources as "resources").

The credential is the instance's ADC fixture in the universe
cloudburrow.localhost (docs/security.md). Prints one line, RESULT followed
by JSON.
"""

import json
import os
import sys
import tempfile
import time

from google.cloud import aiplatform
from google.oauth2 import service_account
from google.protobuf import json_format
from google_cloud_pipeline_components.v1.dataflow import DataflowFlexTemplateJobOp, DataflowPythonJobOp
from google_cloud_pipeline_components.v1.wait_gcp_resources import WaitGcpResourcesOp
from kfp import compiler, dsl

LOCATION = os.environ.get("CB_LOCATION", "us-central1")
ENV = os.environ


@dsl.pipeline(name="cb-gcpc-dataflow")
def batch(project: str):
    reqs = ENV.get("CB_REQS", "")
    py = DataflowPythonJobOp(
        project=project,
        location=LOCATION,
        python_module_path=ENV.get("CB_MODULE", ""),
        temp_location=ENV.get("CB_TEMP", ""),
        requirements_file_path=reqs,
        args=["--input", ENV.get("CB_INPUT", ""), "--output", ENV.get("CB_PY_OUTPUT", "")],
    ).set_display_name("python-job")
    WaitGcpResourcesOp(gcp_resources=py.outputs["gcp_resources"]).set_display_name("wait-python")
    flex = DataflowFlexTemplateJobOp(
        project=project,
        location=LOCATION,
        container_spec_gcs_path=ENV.get("CB_FLEX_SPEC", ""),
        job_name=ENV.get("CB_FLEX_JOB", "cb-gcpc-flex"),
        parameters={"input": ENV.get("CB_INPUT", ""), "output": ENV.get("CB_FLEX_OUTPUT", "")},
        temp_location=ENV.get("CB_TEMP", ""),
        max_workers=2,
        additional_user_labels={"team": "compat"},
    ).set_display_name("flex-job")
    WaitGcpResourcesOp(gcp_resources=flex.outputs["gcp_resources"]).set_display_name("wait-flex")


@dsl.pipeline(name="cb-gcpc-dataflow-errors")
def errors(project: str):
    DataflowPythonJobOp(
        project=project,
        location=LOCATION,
        python_module_path=ENV.get("CB_MODULE", ""),
        temp_location=ENV.get("CB_TEMP", ""),
        args=["--input", ENV.get("CB_MISSING", ""), "--output", ENV.get("CB_PY_OUTPUT", "") + "-x"],
    ).set_display_name("python-missing-input")
    DataflowFlexTemplateJobOp(
        project=project,
        location=LOCATION,
        container_spec_gcs_path=ENV.get("CB_MISSING", "") + ".json",
        parameters={"input": ENV.get("CB_INPUT", "")},
    ).set_display_name("flex-missing-spec")


@dsl.pipeline(name="cb-gcpc-dataflow-cancel")
def streaming(project: str):
    py = DataflowPythonJobOp(
        project=project,
        location=LOCATION,
        python_module_path=ENV.get("CB_MODULE", ""),
        temp_location=ENV.get("CB_TEMP", ""),
        args=["--subscription", ENV.get("CB_SUBSCRIPTION", ""), "--topic", ENV.get("CB_TOPIC", "")],
    ).set_display_name("python-streaming")
    WaitGcpResourcesOp(gcp_resources=py.outputs["gcp_resources"]).set_display_name("wait-streaming")


def submit(fn, name, d, root, project):
    path = os.path.join(d, name + ".yaml")
    compiler.Compiler().compile(fn, path)
    job = aiplatform.PipelineJob(display_name="cb-gcpc-" + name, template_path=path, pipeline_root=root,
                                 parameter_values={"project": project}, enable_caching=False)
    job.submit()
    return job


def finish(job):
    try:
        job.wait()
    except RuntimeError as e:
        print("the run failed:", e, file=sys.stderr)
    return json_format.MessageToDict(job.gca_resource._pb)


def task(job, name):
    for t in job.gca_resource.job_detail.task_details:
        if t.task_name == name:
            return t
    return None


def main():
    endpoint = ENV["CB_ENDPOINT"]
    if not endpoint.startswith("http://"):
        sys.exit("CB_ENDPOINT must be the instance's http:// address")
    project = ENV["CB_PROJECT"]
    creds = service_account.Credentials.from_service_account_file(
        ENV["CB_CREDENTIALS"], scopes=["https://www.googleapis.com/auth/cloud-platform"]
    ).with_universe_domain("cloudburrow.localhost")
    root = ENV["CB_PIPELINE_ROOT"]
    aiplatform.init(project=project, location=LOCATION, credentials=creds, api_endpoint=endpoint, api_transport="rest")
    out = {}
    with tempfile.TemporaryDirectory() as d:
        if ENV.get("CB_MODE") == "cancel":
            job = submit(streaming, "cancel", d, root, project)
            deadline = time.time() + 600
            resources = ""
            while time.time() < deadline:
                job._sync_gca_resource()
                w, launch = task(job, "wait-streaming"), task(job, "python-streaming")
                # An output parameter is in the task's execution's metadata.
                if launch is not None and "output:gcp_resources" in launch.execution.metadata:
                    resources = launch.execution.metadata["output:gcp_resources"]
                if w is not None and w.state == w.State.RUNNING and resources:
                    break
                if job.state in (aiplatform.gapic.PipelineState.PIPELINE_STATE_FAILED,):
                    break
                time.sleep(2)
            print("cancelling: wait task %s, gcp_resources %r" % (w.state.name if w is not None else None, resources), file=sys.stderr)
            # Long enough for the Dataflow job to be running.
            time.sleep(int(ENV.get("CB_CANCEL_AFTER", "20")))
            job.cancel()
            out["cancel"] = finish(job)
            out["resources"] = resources
        else:
            b = submit(batch, "batch", d, root, project)
            e = submit(errors, "errors", d, root, project)
            out["batch"] = finish(b)
            out["errors"] = finish(e)
    print("RESULT " + json.dumps(out))


if __name__ == "__main__":
    main()
