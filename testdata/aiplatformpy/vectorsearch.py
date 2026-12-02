"""The Vertex AI SDK's Vector Search flow (aiplatform.MatchingEngineIndex
and MatchingEngineIndexEndpoint), against a CloudBurrow instance (#2360):
TestPythonAIPlatformVectorSearch runs it as flow.py runs, in a container on
an internal Docker network whose only route is a relay to the instance's
Agent Platform port, with the instance's ADC fixture in the universe
cloudburrow.localhost.

A tree-AH index is made from a Cloud Storage folder and a brute-force
streaming index empty; the streaming one takes upsert_datapoints and
remove_datapoints; the batch one update_embeddings from a second folder. A
public endpoint is created and both deployed, and queried with the SDK's
own MatchingEngineIndexEndpoint.find_neighbors and read_index_datapoints
(#2364): with aiplatform.init's api_endpoint, the SDK sends a public
endpoint's queries there rather than to its publicEndpointDomainName, as it
does for every other call. The SDK's v1beta1 MatchServiceClient, which
those methods use, answers too. Everything is then undeployed and deleted.
Prints one JSON line, the results.
"""

import json
import os
import sys

from google.cloud import aiplatform
from google.cloud import aiplatform_v1beta1
from google.cloud.aiplatform.compat.types import index as gca_index
from google.cloud.aiplatform.matching_engine.matching_engine_index_endpoint import Namespace
from google.oauth2 import service_account


def main():
    endpoint = os.environ["CB_ENDPOINT"]
    if not endpoint.startswith("http://"):
        sys.exit("CB_ENDPOINT must be the instance's http:// Agent Platform address")
    project, location = os.environ["CB_PROJECT"], os.environ["CB_LOCATION"]
    bucket, suffix = os.environ["CB_BUCKET"], os.environ["CB_SUFFIX"]
    creds = service_account.Credentials.from_service_account_file(
        os.environ["CB_CREDENTIALS"], scopes=["https://www.googleapis.com/auth/cloud-platform"]
    ).with_universe_domain("cloudburrow.localhost")
    aiplatform.init(project=project, location=location, credentials=creds, api_endpoint=endpoint, api_transport="rest")

    out = {}
    index = aiplatform.MatchingEngineIndex.create_tree_ah_index(
        display_name="py-vs-" + suffix,
        contents_delta_uri=f"gs://{bucket}/emb",
        dimensions=2,
        approximate_neighbors_count=5,
        distance_measure_type="DOT_PRODUCT_DISTANCE",
        leaf_node_embedding_count=500,
        leaf_nodes_to_search_percent=7,
        sync=True,
    )
    out["index"] = index.resource_name
    out["vectors"] = int(index.gca_resource.index_stats.vectors_count)

    stream = aiplatform.MatchingEngineIndex.create_brute_force_index(
        display_name="py-vs-stream-" + suffix,
        dimensions=2,
        distance_measure_type="SQUARED_L2_DISTANCE",
        index_update_method="STREAM_UPDATE",
        sync=True,
    )
    out["stream"] = stream.resource_name
    stream.upsert_datapoints(
        datapoints=[
            gca_index.IndexDatapoint(datapoint_id="s1", feature_vector=[0.0, 0.0]),
            gca_index.IndexDatapoint(datapoint_id="s2", feature_vector=[3.0, 3.0]),
        ]
    )
    stream.remove_datapoints(datapoint_ids=["s1"])

    ep = aiplatform.MatchingEngineIndexEndpoint.create(
        display_name="py-vs-ep-" + suffix, public_endpoint_enabled=True, sync=True
    )
    out["endpoint"] = ep.resource_name
    out["domain"] = ep.public_endpoint_domain_name
    deployed, streamed = "py_vs_" + suffix, "py_vs_stream_" + suffix
    ep.deploy_index(index=index, deployed_index_id=deployed, display_name="py deployed")
    ep.deploy_index(index=stream, deployed_index_id=streamed)

    match = aiplatform_v1beta1.MatchServiceClient(
        credentials=creds, transport="rest", client_options={"api_endpoint": endpoint}
    )

    def find(deployed_id, vector, restricts=None, n=10):
        dp = aiplatform_v1beta1.IndexDatapoint(datapoint_id="q", feature_vector=vector, restricts=restricts or [])
        resp = match.find_neighbors(
            aiplatform_v1beta1.FindNeighborsRequest(
                index_endpoint=ep.resource_name,
                deployed_index_id=deployed_id,
                queries=[aiplatform_v1beta1.FindNeighborsRequest.Query(datapoint=dp, neighbor_count=n)],
            )
        )
        return [nb.datapoint.datapoint_id for nb in resp.nearest_neighbors[0].neighbors]

    # The SDK's own methods (#2364).
    sdk = ep.find_neighbors(deployed_index_id=deployed, queries=[[1.0, 0.0]], num_neighbors=10)
    out["sdk_nearest"] = [n.id for n in sdk[0]]
    sdk = ep.find_neighbors(
        deployed_index_id=deployed,
        queries=[[1.0, 0.0]],
        num_neighbors=10,
        filter=[Namespace("kind", ["y"], [])],
        return_full_datapoint=True,
    )
    out["sdk_filtered"] = [n.id for n in sdk[0]]
    out["sdk_full_vector"] = [float(v) for v in sdk[0][0].feature_vector] if sdk[0] else []
    out["sdk_read"] = [dp.datapoint_id for dp in ep.read_index_datapoints(deployed_index_id=deployed, ids=["b", "missing"])]

    out["nearest"] = find(deployed, [1.0, 0.0])
    out["filtered"] = find(
        deployed, [1.0, 0.0], [aiplatform_v1beta1.IndexDatapoint.Restriction(namespace="kind", allow_list=["y"])]
    )
    out["streamed"] = find(streamed, [0.0, 0.0])
    index.update_embeddings(contents_delta_uri=f"gs://{bucket}/more")
    out["after_update"] = find(deployed, [1.0, 0.0])
    read = match.read_index_datapoints(
        aiplatform_v1beta1.ReadIndexDatapointsRequest(
            index_endpoint=ep.resource_name, deployed_index_id=deployed, ids=["a", "missing"]
        )
    )
    out["read"] = [dp.datapoint_id for dp in read.datapoints]

    ep.undeploy_index(deployed_index_id=deployed)
    ep.delete(force=True)
    index.delete()
    stream.delete()
    out["deleted"] = True
    print("RESULT " + json.dumps(out), flush=True)


if __name__ == "__main__":
    main()
