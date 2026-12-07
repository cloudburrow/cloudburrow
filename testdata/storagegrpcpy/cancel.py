"""CancelResumableWrite through the official Python google-cloud-storage
SDK's generated gRPC client of google.storage.v2, over an insecure channel to
CB_ENDPOINT (a relay to the instance's Cloud Storage port), with no
credentials. Prints one RESULT line of JSON for the Go test to check."""

import json
import os

import grpc
from google.api_core import exceptions
from google.cloud import _storage_v2 as storage_v2
from google.cloud._storage_v2.services.storage.transports import StorageGrpcTransport


def code(fn):
    try:
        fn()
        return "OK"
    except exceptions.GoogleAPICallError as e:
        return e.grpc_status_code.name if e.grpc_status_code else type(e).__name__


def main():
    channel = grpc.insecure_channel(os.environ["CB_ENDPOINT"])
    client = storage_v2.StorageClient(transport=StorageGrpcTransport(channel=channel))
    bucket = "projects/_/buckets/" + os.environ["CB_BUCKET"]
    res = {}

    def start(name):
        spec = storage_v2.WriteObjectSpec(resource=storage_v2.Object(bucket=bucket, name=name))
        return client.start_resumable_write(request=storage_v2.StartResumableWriteRequest(write_object_spec=spec)).upload_id

    upload = start("cancelled.txt")
    res["uploadId"] = bool(upload)
    st = client.query_write_status(request=storage_v2.QueryWriteStatusRequest(upload_id=upload))
    res["persistedBefore"] = st.persisted_size
    resp = client.cancel_resumable_write(request=storage_v2.CancelResumableWriteRequest(upload_id=upload))
    res["cancelResponse"] = type(resp).__name__
    res["queryAfter"] = code(lambda: client.query_write_status(request=storage_v2.QueryWriteStatusRequest(upload_id=upload)))

    def write_after():
        req = storage_v2.WriteObjectRequest(upload_id=upload, write_offset=0,
                                            checksummed_data=storage_v2.ChecksummedData(content=b"late"), finish_write=True)
        client.write_object(requests=iter([req]))

    res["writeAfter"] = code(write_after)

    # A session that is not cancelled still finishes, so the cancel did
    # not end the others.
    kept = start("kept.txt")
    req = storage_v2.WriteObjectRequest(upload_id=kept, write_offset=0,
                                        checksummed_data=storage_v2.ChecksummedData(content=b"kept"), finish_write=True)
    out = client.write_object(requests=iter([req]))
    res["keptSize"] = out.resource.size
    print("RESULT " + json.dumps(res), flush=True)


if __name__ == "__main__":
    main()
