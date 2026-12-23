"""Secret Manager through the official google-cloud-secret-manager client,
over an explicit plaintext channel to CLOUDBURROW_SECRETMANAGER_ENDPOINT.

A payload is served only to a credential the instance issued (#3385): the
access calls send the token the instance's metadata server (GCE_METADATA_HOST)
mints, as a workload on Google sends its own."""

import json
import os
import urllib.request

import grpc
from google.cloud import secretmanager
from google.cloud.secretmanager_v1.services.secret_manager_service.transports import SecretManagerServiceGrpcTransport

from conftest import channel_target


def secrets_client():
    channel = grpc.insecure_channel(channel_target(os.environ["CLOUDBURROW_SECRETMANAGER_ENDPOINT"]))
    return secretmanager.SecretManagerServiceClient(transport=SecretManagerServiceGrpcTransport(channel=channel))


def instance_token():
    req = urllib.request.Request(
        f"http://{os.environ['GCE_METADATA_HOST']}/computeMetadata/v1/instance/service-accounts/default/token",
        headers={"Metadata-Flavor": "Google"})
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.load(resp)["access_token"]


def test_secret_version_add_and_access(project, suffix):
    client = secrets_client()
    secret = client.create_secret(parent=f"projects/{project}", secret_id=f"py-{suffix}",
                                  secret={"replication": {"automatic": {}}})
    try:
        client.add_secret_version(parent=secret.name, payload={"data": b"first"})
        client.add_secret_version(parent=secret.name, payload={"data": b"second"})
        auth = [("authorization", f"Bearer {instance_token()}")]
        try:
            client.access_secret_version(name=f"{secret.name}/versions/latest")
            raise AssertionError("a payload was served without credentials")
        except grpc.RpcError as e:
            assert e.code() == grpc.StatusCode.UNAUTHENTICATED, e
        latest = client.access_secret_version(name=f"{secret.name}/versions/latest", metadata=auth)
        assert latest.payload.data == b"second"
        first = client.access_secret_version(name=f"{secret.name}/versions/1", metadata=auth)
        assert first.payload.data == b"first"
    finally:
        client.delete_secret(name=secret.name)
