"""Google Cloud Pipeline Components' Endpoint, Model, dataset, Dataproc and
notification email components on Agent Platform Pipelines, against a
CloudBurrow instance (#2362): TestPythonGCPCModelsAndEndpoints,
TestPythonGCPCDatasets and TestPythonGCPCDataprocBatches run this in a
container on an internal Docker network whose only route is a relay to the
instance's Agent Platform port (host.docker.internal).

With the pinned SDKs (google-cloud-pipeline-components, kfp,
google-cloud-aiplatform 1.x), as Google's guides use them; CB_MODE picks
the pipeline, which aiplatform.PipelineJob runs:
  - registry: inside a dsl.ExitHandler whose exit task is
    VertexNotificationEmailOp (to CB_MAIL), ModelUploadOp of an imported
    UnmanagedContainerModel (CB_ARTIFACT, the image CB_IMAGE), labelled
    team=compat; ModelExportOp of it ("custom-trained", to CB_EXPORT);
    EndpointCreateOp, labelled team=compat; ModelDeployOp of the uploaded
    model to that endpoint; and ModelGetOp of the model CB_MODEL_ID;
  - teardown: ModelUndeployOp of the imported model CB_UPLOADED (a
    MODEL@VERSION name) from the imported endpoint CB_ENDPOINT_NAME, then
    EndpointDeleteOp, then ModelDeleteOp;
  - errors: inside an ExitHandler with VertexNotificationEmailOp,
    ModelDeleteOp of a model that does not exist and ModelGetOp of one;
  - datasets: ImageDatasetCreateOp with an import (CB_BUCKET's
    flowers.jsonl) and its ImageDatasetExportDataOp; TextDatasetCreateOp,
    TextDatasetImportDataOp and TextDatasetExportDataOp; the same for
    video; TabularDatasetCreateOp and TimeSeriesDatasetCreateOp from CSV
    files;
  - dataset-errors: ImageDatasetCreateOp with a gcs_source but no
    import_schema_uri, and TabularDatasetExportDataOp;
  - dataproc: DataprocPySparkBatchOp, DataprocSparkBatchOp,
    DataprocSparkSqlBatchOp and DataprocSparkRBatchOp of CB_BUCKET's files,
    each labelled team=compat.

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
from google_cloud_pipeline_components.types import artifact_types
from google_cloud_pipeline_components.v1 import dataproc as gdp
from google_cloud_pipeline_components.v1 import dataset as gds
from google_cloud_pipeline_components.v1.endpoint import (EndpointCreateOp, EndpointDeleteOp, ModelDeployOp,
                                                          ModelUndeployOp)
from google_cloud_pipeline_components.v1.model import ModelDeleteOp, ModelExportOp, ModelGetOp, ModelUploadOp
from google_cloud_pipeline_components.v1.vertex_notification_email import VertexNotificationEmailOp
from kfp import compiler, dsl

LOCATION = os.environ.get("CB_LOCATION", "us-central1")
ENV = os.environ
PREFIX = "https://" + LOCATION + "-aiplatform.googleapis.com/v1/"
SCHEMA = "gs://google-cloud-aiplatform/schema/dataset/ioformat/"


def bucket(name):
    return "gs://" + ENV.get("CB_BUCKET", "") + "/" + name


@dsl.pipeline(name="cb-gcpc-registry")
def registry(project: str):
    notify = VertexNotificationEmailOp(recipients=[ENV.get("CB_MAIL", "")])
    with dsl.ExitHandler(notify):
        unmanaged = dsl.importer(
            artifact_uri=ENV.get("CB_ARTIFACT", ""),
            artifact_class=artifact_types.UnmanagedContainerModel,
            metadata={"containerSpec": {"imageUri": ENV.get("CB_IMAGE", ""), "predictRoute": "/v1/models/linear:predict",
                                        "healthRoute": "/v1/models/linear", "ports": [{"containerPort": 7080}]}},
        ).set_display_name("unmanaged")
        upload = ModelUploadOp(project=project, location=LOCATION, display_name="cb-gcpc-model",
                               unmanaged_container_model=unmanaged.output, labels={"team": "compat"}).set_display_name("upload")
        ModelExportOp(model=upload.outputs["model"], export_format_id="custom-trained",
                      artifact_destination=ENV.get("CB_EXPORT", "")).set_display_name("export")
        endpoint = EndpointCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-endpoint",
                                    labels={"team": "compat"}).set_display_name("create-endpoint")
        ModelDeployOp(model=upload.outputs["model"], endpoint=endpoint.outputs["endpoint"],
                      deployed_model_display_name="cb-gcpc-deployed", traffic_split={"0": 100},
                      dedicated_resources_machine_type="n1-standard-2", dedicated_resources_min_replica_count=1,
                      dedicated_resources_max_replica_count=1).set_display_name("deploy")
        ModelGetOp(model_name=ENV.get("CB_MODEL_ID", ""), project=project, location=LOCATION).set_display_name("get")


@dsl.pipeline(name="cb-gcpc-registry-teardown")
def teardown():
    model = dsl.importer(artifact_uri=PREFIX + ENV.get("CB_UPLOADED", ""), artifact_class=artifact_types.VertexModel,
                         metadata={"resourceName": ENV.get("CB_UPLOADED", "")}).set_display_name("model")
    endpoint = dsl.importer(artifact_uri=PREFIX + ENV.get("CB_ENDPOINT_NAME", ""), artifact_class=artifact_types.VertexEndpoint,
                            metadata={"resourceName": ENV.get("CB_ENDPOINT_NAME", "")}).set_display_name("endpoint")
    undeploy = ModelUndeployOp(model=model.output, endpoint=endpoint.output).set_display_name("undeploy")
    delete_endpoint = EndpointDeleteOp(endpoint=endpoint.output).after(undeploy).set_display_name("delete-endpoint")
    ModelDeleteOp(model=model.output).after(delete_endpoint).set_display_name("delete-model")


@dsl.pipeline(name="cb-gcpc-registry-errors")
def errors(project: str):
    notify = VertexNotificationEmailOp(recipients=[ENV.get("CB_MAIL", "")])
    with dsl.ExitHandler(notify):
        missing = "projects/" + ENV.get("CB_PROJECT", "") + "/locations/" + LOCATION + "/models/cb-missing"
        model = dsl.importer(artifact_uri=PREFIX + missing, artifact_class=artifact_types.VertexModel,
                             metadata={"resourceName": missing}).set_display_name("missing")
        ModelDeleteOp(model=model.output).set_display_name("delete-missing")
        ModelGetOp(model_name="cb-missing", project=project, location=LOCATION).set_display_name("get-missing")


@dsl.pipeline(name="cb-gcpc-datasets")
def datasets(project: str):
    images = gds.ImageDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-images",
                                      gcs_source=bucket("flowers.jsonl"),
                                      import_schema_uri=SCHEMA + "image_classification_single_label_io_format_1.0.0.yaml",
                                      labels={"team": "compat"}).set_display_name("images")
    gds.ImageDatasetExportDataOp(project=project, location=LOCATION, dataset=images.outputs["dataset"],
                                 output_dir=bucket("export/images")).set_display_name("export-images")
    text = gds.TextDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-text").set_display_name("text")
    imported = gds.TextDatasetImportDataOp(project=project, location=LOCATION, dataset=text.outputs["dataset"],
                                           gcs_source=bucket("reviews.jsonl"),
                                           import_schema_uri=SCHEMA + "text_sentiment_io_format_1.0.0.yaml").set_display_name("import-text")
    gds.TextDatasetExportDataOp(project=project, location=LOCATION, dataset=imported.outputs["dataset"],
                                output_dir=bucket("export/text")).set_display_name("export-text")
    video = gds.VideoDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-video").set_display_name("video")
    vimported = gds.VideoDatasetImportDataOp(project=project, location=LOCATION, dataset=video.outputs["dataset"],
                                             gcs_source=bucket("videos.jsonl"),
                                             import_schema_uri=SCHEMA + "video_classification_io_format_1.0.0.yaml").set_display_name("import-video")
    gds.VideoDatasetExportDataOp(project=project, location=LOCATION, dataset=vimported.outputs["dataset"],
                                 output_dir=bucket("export/video")).set_display_name("export-video")
    gds.TabularDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-tabular",
                               gcs_source=bucket("tab.csv")).set_display_name("tabular")
    gds.TimeSeriesDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-series",
                                  gcs_source=bucket("series.csv")).set_display_name("series")


@dsl.pipeline(name="cb-gcpc-dataset-errors")
def dataset_errors(project: str):
    gds.ImageDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-no-schema",
                             gcs_source=bucket("flowers.jsonl")).set_display_name("no-schema")
    tabular = gds.TabularDatasetCreateOp(project=project, location=LOCATION, display_name="cb-gcpc-tabular-export",
                                         gcs_source=bucket("tab.csv")).set_display_name("tabular")
    gds.TabularDatasetExportDataOp(project=project, location=LOCATION, dataset=tabular.outputs["dataset"],
                                   output_dir=bucket("export/tabular")).set_display_name("export-tabular")


@dsl.pipeline(name="cb-gcpc-dataproc")
def dataproc(project: str):
    labels = {"team": "compat"}
    gdp.DataprocPySparkBatchOp(project=project, location=LOCATION, main_python_file_uri=bucket("count.py"),
                               args=["compat"], labels=labels).set_display_name("pyspark")
    gdp.DataprocSparkBatchOp(project=project, location=LOCATION, batch_id=ENV.get("CB_SPARK_ID", ""),
                             main_class="org.apache.spark.examples.SparkPi",
                             jar_file_uris=["file:///usr/lib/spark/examples/jars/spark-examples.jar"], args=["4"],
                             labels=labels).set_display_name("spark")
    gdp.DataprocSparkSqlBatchOp(project=project, location=LOCATION, query_file_uri=bucket("q.sql"),
                                query_variables={"n": "21"}, labels=labels).set_display_name("spark-sql")
    gdp.DataprocSparkRBatchOp(project=project, location=LOCATION, main_r_file_uri=bucket("count.R"),
                              labels=labels).set_display_name("spark-r")


PIPELINES = {"registry": (registry, True), "teardown": (teardown, False), "errors": (errors, True),
             "datasets": (datasets, True), "dataset-errors": (dataset_errors, True), "dataproc": (dataproc, True)}


def main():
    pipeline, takes_project = PIPELINES[ENV["CB_MODE"]]
    if ENV.get("CB_COMPILE_ONLY"):
        # The compiled IR alone (the unit tests' fixtures), with no instance.
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "pipeline.json")
            compiler.Compiler().compile(pipeline, path)
            with open(path) as f:
                print(f.read())
        return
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
        path = os.path.join(d, "pipeline.yaml")
        compiler.Compiler().compile(pipeline, path)
        job = aiplatform.PipelineJob(display_name="cb-gcpc-" + ENV["CB_MODE"], template_path=path,
                                     pipeline_root=ENV["CB_PIPELINE_ROOT"],
                                     parameter_values={"project": project} if takes_project else {},
                                     enable_caching=False)
        job.submit()
        try:
            job.wait()
        except RuntimeError as e:
            print("the run failed:", e, file=sys.stderr)
    print("RESULT " + json.dumps({"run": json_format.MessageToDict(job.gca_resource._pb)}))


if __name__ == "__main__":
    main()
