"""Secret Manager through the official google-cloud-secret-manager client,
over an explicit plaintext channel to CLOUDBURROW_SECRETMANAGER_ENDPOINT.

A payload is served only to a credential the instance issued (#3385): the
access calls send the token application default credentials (the fixture
`cloudburrow env` names) are exchanged for at the instance's token endpoint,
as a client on a developer's machine sends one. The metadata server mints no
token to a caller on this machine (#3388)."""

import os

import google.auth
import google.auth.transport.requests

import grpc
import pytest
from google.api_core import exceptions
from google.cloud import secretmanager
from google.cloud.secretmanager_v1.services.secret_manager_service.transports import SecretManagerServiceGrpcTransport

from conftest import channel_target


def secrets_client():
    channel = grpc.insecure_channel(channel_target(os.environ["CLOUDBURROW_SECRETMANAGER_ENDPOINT"]))
    return secretmanager.SecretManagerServiceClient(transport=SecretManagerServiceGrpcTransport(channel=channel))


def instance_token():
    creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
    creds.refresh(google.auth.transport.requests.Request())
    return creds.token


def test_secret_version_add_and_access(project, suffix):
    client = secrets_client()
    secret = client.create_secret(parent=f"projects/{project}", secret_id=f"py-{suffix}",
                                  secret={"replication": {"automatic": {}}})
    try:
        client.add_secret_version(parent=secret.name, payload={"data": b"first"})
        client.add_secret_version(parent=secret.name, payload={"data": b"second"})
        auth = [("authorization", f"Bearer {instance_token()}")]
        # The GAPIC client raises google.api_core's exception for the
        # status, not the grpc.RpcError it wraps: Google's 401
        # UNAUTHENTICATED with ErrorInfo CREDENTIALS_MISSING.
        with pytest.raises(exceptions.Unauthenticated) as refused:
            client.access_secret_version(name=f"{secret.name}/versions/latest")
        assert refused.value.grpc_status_code == grpc.StatusCode.UNAUTHENTICATED, refused.value
        assert refused.value.reason == "CREDENTIALS_MISSING", refused.value
        latest = client.access_secret_version(name=f"{secret.name}/versions/latest", metadata=auth)
        assert latest.payload.data == b"second"
        first = client.access_secret_version(name=f"{secret.name}/versions/1", metadata=auth)
        assert first.payload.data == b"first"
    finally:
        client.delete_secret(name=secret.name)
