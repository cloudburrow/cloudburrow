"""The Vertex AI SDK's TensorBoard, Feature Store and RAG Engine flows
against a CloudBurrow instance (#2402): TestPythonAgentPlatform2402 runs it
as flow.py runs, in a container on an internal Docker network whose only
route is a relay to the instance's Agent Platform port, with the instance's
ADC fixture in the universe cloudburrow.localhost.

TensorBoard: aiplatform.Tensorboard, TensorboardExperiment and
TensorboardRun are created, a scalar time series written three steps and
read back with read_time_series_data, then everything deleted.

Feature Store (vertexai.resources.preview): a FeatureGroup on a BigQuery
table with two features, a Bigtable FeatureOnlineStore (an Optimized
store's reads dial its public endpoint domain, which nothing local
resolves), a FeatureView of the group's features, synced, and read by key.

RAG Engine (vertexai.rag): a corpus whose embedding model is the local
EmbeddingGemma, files imported from a Cloud Storage folder, retrieval_query,
the files listed, the RAG Engine config read, and the files and the corpus deleted.

Prints one JSON line, the results.
"""

import json
import os
import sys
import time

from google.cloud import aiplatform
from google.oauth2 import service_account
from vertexai import rag
from vertexai.resources.preview import (
    FeatureGroup,
    FeatureGroupBigQuerySource,
    FeatureOnlineStore,
)
from vertexai.resources.preview.feature_store import utils as fs_utils


def main():
    endpoint = os.environ["CB_ENDPOINT"]
    if not endpoint.startswith("http://"):
        sys.exit("CB_ENDPOINT must be the instance's http:// Agent Platform address")
    project, location = os.environ["CB_PROJECT"], os.environ["CB_LOCATION"]
    bucket, suffix, table = os.environ["CB_BUCKET"], os.environ["CB_SUFFIX"], os.environ["CB_TABLE"]
    model = os.environ["CB_EMBEDDING_MODEL"]
    creds = service_account.Credentials.from_service_account_file(
        os.environ["CB_CREDENTIALS"], scopes=["https://www.googleapis.com/auth/cloud-platform"]
    ).with_universe_domain("cloudburrow.localhost")
    aiplatform.init(project=project, location=location, credentials=creds, api_endpoint=endpoint, api_transport="rest")

    out = {}

    # TensorBoard.
    tb = aiplatform.Tensorboard.create(display_name="py-tb-" + suffix, description="from the SDK")
    out["tensorboard"] = tb.resource_name
    exp = aiplatform.TensorboardExperiment.create(
        tensorboard_experiment_id="py-exp", tensorboard_name=tb.resource_name, display_name="py experiment"
    )
    run = aiplatform.TensorboardRun.create(tensorboard_run_id="py-run", tensorboard_experiment_name=exp.resource_name)
    run.create_tensorboard_time_series(display_name="loss")
    for step, value in ((1, 0.9), (2, 0.5), (3, 0.25)):
        run.write_tensorboard_scalar_data(time_series_data={"loss": value}, step=step)
    data = run.read_time_series_data()
    out["tb_steps"] = [int(v.step) for v in data["loss"].values]
    out["tb_values"] = [float(v.scalar.value) for v in data["loss"].values]
    out["tb_runs"] = [r.display_name for r in aiplatform.TensorboardRun.list(tensorboard_experiment_name=exp.resource_name)]
    tb.delete()

    # Feature Store.
    group_id = "py_users_" + suffix
    fg = FeatureGroup.create(group_id, source=FeatureGroupBigQuerySource(uri=table, entity_id_columns=["entity_id"]))
    fg.create_feature("age")
    fg.create_feature("score")
    out["features"] = sorted(f.name for f in fg.list_features())
    fos = FeatureOnlineStore.create_bigtable_store("py_bt_" + suffix)
    fv = fos.create_feature_view(
        "py_view", source=fs_utils.FeatureViewRegistrySource(features=[group_id + ".age", group_id + ".score"])
    )
    fv.sync()
    deadline = time.time() + 120
    rows = None
    while time.time() < deadline:
        syncs = fv.list_syncs()
        # run_time is a google.type.Interval, a plain protobuf message, so an
        # unset end_time is an empty Timestamp, which is truthy: a sync has
        # ended when its end time has seconds.
        done = [
            s
            for s in syncs
            if s.gca_resource.final_status.code == 0 and s.gca_resource.run_time.end_time.seconds > 0
        ]
        if done:
            rows = int(done[0].gca_resource.sync_summary.row_synced)
            break
        time.sleep(1)
    out["rows_synced"] = rows
    read = fv.read(key=["alice"]).to_dict()
    out["alice"] = {f["name"]: f["value"] for f in read["features"]}
    fos.delete(force=True)
    fg.delete(force=True)

    # RAG Engine.
    corpus = rag.create_corpus(
        display_name="py-rag-" + suffix,
        backend_config=rag.RagVectorDbConfig(
            rag_embedding_model_config=rag.RagEmbeddingModelConfig(
                vertex_prediction_endpoint=rag.VertexPredictionEndpoint(publisher_model="publishers/google/models/" + model)
            )
        ),
    )
    out["corpus"] = corpus.name
    out["corpus_model"] = corpus.backend_config.rag_embedding_model_config.vertex_prediction_endpoint.publisher_model
    imported = rag.import_files(
        corpus.name,
        ["gs://%s/docs/" % bucket],
        transformation_config=rag.TransformationConfig(chunking_config=rag.ChunkingConfig(chunk_size=128, chunk_overlap=16)),
    )
    out["imported"] = int(imported.imported_rag_files_count)
    out["files"] = sorted(f.display_name for f in rag.list_files(corpus.name))
    resp = rag.retrieval_query(
        text="Which animals purr?",
        rag_resources=[rag.RagResource(rag_corpus=corpus.name)],
        rag_retrieval_config=rag.RagRetrievalConfig(top_k=1),
    )
    out["retrieved"] = [c.source_uri for c in resp.contexts.contexts]
    cfg = rag.get_rag_engine_config(name="projects/%s/locations/%s/ragEngineConfig" % (project, location))
    out["engine_tier"] = type(cfg.rag_managed_db_config.tier).__name__
    # delete_corpus sends no force (google-cloud-aiplatform 2.9.0), and a
    # corpus holding files is deleted only with it, so the files go first.
    for f in rag.list_files(corpus.name):
        rag.delete_file(f.name)
    rag.delete_corpus(corpus.name)
    out["corpora_after"] = [c.name for c in rag.list_corpora() if c.name == corpus.name]

    print("RESULT " + json.dumps(out))


if __name__ == "__main__":
    main()
