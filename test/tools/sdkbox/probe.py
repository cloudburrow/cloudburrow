"""The SDK box's escape probe for Python (test/tools/sdkbox, #2174).

Run in the box with no guard loaded (no conftest.py) and no proxy variable,
so whatever stops these attempts is the network's. Each tries to reach
Google the way an official client would if an endpoint setting were missed:
an HTTPS request to a googleapis.com host through requests (the transport
google-auth and the HTTP clients use), the metadata server by address and by
name, google-auth's own token refresh, and a gRPC channel from C (grpcio),
which conftest.py's socket guard cannot see. Each prints BLOCKED or REACHED;
sdkbox's log must show each attempt as an EGRESS line.
"""

import grpc
import requests
from google.auth import compute_engine
from google.auth.transport.requests import Request


def attempt(name, fn):
    try:
        fn()
    except Exception as err:  # noqa: BLE001 - any failure is the block
        print(f"BLOCKED {name}: {type(err).__name__}", flush=True)
        return
    print(f"REACHED {name}", flush=True)


def https_storage():
    requests.get("https://storage.googleapis.com/storage/v1/b?project=p", timeout=15)


def metadata_by_address():
    requests.get("http://169.254.169.254/computeMetadata/v1/", headers={"Metadata-Flavor": "Google"}, timeout=15)


def metadata_by_name():
    requests.get("http://metadata.google.internal/computeMetadata/v1/", headers={"Metadata-Flavor": "Google"}, timeout=15)


def token_refresh():
    # google-auth's own refresh: the compute credentials ask the metadata
    # server at metadata.google.internal, its default, for a token.
    compute_engine.Credentials().refresh(Request())


def oauth2_token():
    requests.post("https://oauth2.googleapis.com/token", data={"grant_type": "x"}, timeout=15)


def grpc_pubsub():
    channel = grpc.secure_channel("pubsub.googleapis.com:443", grpc.ssl_channel_credentials())
    grpc.channel_ready_future(channel).result(timeout=15)


for name, fn in [
    ("https storage.googleapis.com", https_storage),
    ("http 169.254.169.254", metadata_by_address),
    ("http metadata.google.internal", metadata_by_name),
    ("google-auth compute token refresh", token_refresh),
    ("https oauth2.googleapis.com", oauth2_token),
    ("grpc pubsub.googleapis.com", grpc_pubsub),
]:
    attempt(name, fn)
print("PROBE DONE", flush=True)
