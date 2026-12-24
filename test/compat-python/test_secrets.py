"""Secret Manager through the official google-cloud-secret-manager client,
over an explicit plaintext channel to CLOUDBURROW_SECRETMANAGER_ENDPOINT.

Every call needs a credential the instance issued (#3413; a payload since
#3385): the client presents the token application default credentials (the
fixture `cloudburrow env` names) are exchanged for at the instance's token
endpoint, as a client on a developer's machine sends one. The metadata server
mints no token to a caller on this machine (#3388). A client that presents
none is refused Google's 401."""

import os

import grpc
import pytest
from google.api_core import exceptions
from google.cloud import secretmanager
from google.cloud.secretmanager_v1.services.secret_manager_service.transports import SecretManagerServiceGrpcTransport

from conftest import anonymous_channel, instance_channel


def secrets_client(channel):
    return secretmanager.SecretManagerServiceClient(transport=SecretManagerServiceGrpcTransport(channel=channel))


def test_secret_version_add_and_access(project, suffix):
    endpoint = os.environ["CLOUDBURROW_SECRETMANAGER_ENDPOINT"]
    client = secrets_client(instance_channel(endpoint))
    none = secrets_client(anonymous_channel(endpoint))
    secret = client.create_secret(parent=f"projects/{project}", secret_id=f"py-{suffix}",
                                  secret={"replication": {"automatic": {}}})
    try:
        client.add_secret_version(parent=secret.name, payload={"data": b"first"})
        client.add_secret_version(parent=secret.name, payload={"data": b"second"})
        # The GAPIC client raises google.api_core's exception for the
        # status, not the grpc.RpcError it wraps: Google's 401
        # UNAUTHENTICATED with ErrorInfo CREDENTIALS_MISSING, for the
        # payload and, as for every call (#3413), for the version itself.
        for call in (lambda: none.access_secret_version(name=f"{secret.name}/versions/latest"),
                     lambda: none.get_secret_version(name=f"{secret.name}/versions/latest")):
            with pytest.raises(exceptions.Unauthenticated) as refused:
                call()
            assert refused.value.grpc_status_code == grpc.StatusCode.UNAUTHENTICATED, refused.value
            assert refused.value.reason == "CREDENTIALS_MISSING", refused.value
        latest = client.access_secret_version(name=f"{secret.name}/versions/latest")
        assert latest.payload.data == b"second"
        first = client.access_secret_version(name=f"{secret.name}/versions/1")
        assert first.payload.data == b"first"
    finally:
        client.delete_secret(name=secret.name)
