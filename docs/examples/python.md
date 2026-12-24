# Python

Every block on this page is run by the Python compatibility suite
(`test/compat-python/test_examples.py`), against a live instance, with only
what `eval "$(cloudburrow env)"` exports. If a block here stops working, CI
fails.

The client versions are those pinned in
[`test/compat-python/requirements.lock`](../../test/compat-python/requirements.lock).

Every call needs a credential the instance issued (#3413), as every Google API
call needs one: the access token application default credentials (the fixture
`cloudburrow env` names in `GOOGLE_APPLICATION_CREDENTIALS`) are exchanged for
at the instance's token endpoint, the fixture's `token_uri`. A client that
reads an emulator variable sends no credential, so each block gives it the
credentials explicitly. The metadata server mints no token to a program on
your machine (#3388).

Over gRPC, the plaintext channel carries the token as call credentials:
`grpc.local_channel_credentials()` is gRPC's plaintext transport for a
loopback address that may carry them, which `grpc.insecure_channel` may not.

## Cloud Storage

`STORAGE_EMULATOR_HOST` points the client at the instance. Python needs the
scheme in it, which `cloudburrow env` includes. Under the variable the client
sends no credential unless given one, so pass application default credentials.

```python
import uuid
import google.auth
from google.cloud import storage

creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
client = storage.Client(credentials=creds)
bucket = client.create_bucket(f"example-{uuid.uuid4().hex[:12]}")
bucket.blob("hello.txt").upload_from_string("hello")
assert bucket.blob("hello.txt").download_as_text() == "hello"
bucket.delete(force=True)
```

## Pub/Sub

`PUBSUB_EMULATOR_HOST` names the endpoint. The channel the client dials from
it carries no credential, so give the client a channel of your own that does.

```python
import os, uuid, grpc
import google.auth, google.auth.transport.grpc, google.auth.transport.requests
from google.cloud import pubsub_v1
from google.pubsub_v1.services.publisher.transports import PublisherGrpcTransport
from google.pubsub_v1.services.subscriber.transports import SubscriberGrpcTransport

creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
plugin = google.auth.transport.grpc.AuthMetadataPlugin(creds, google.auth.transport.requests.Request())
channel_creds = grpc.composite_channel_credentials(grpc.local_channel_credentials(), grpc.metadata_call_credentials(plugin))
channel = lambda: grpc.secure_channel(os.environ["PUBSUB_EMULATOR_HOST"], channel_creds)

project = os.environ["GOOGLE_CLOUD_PROJECT"]
publisher = pubsub_v1.PublisherClient(transport=PublisherGrpcTransport(channel=channel()))
subscriber = pubsub_v1.SubscriberClient(transport=SubscriberGrpcTransport(channel=channel()))
topic = publisher.topic_path(project, f"example-{uuid.uuid4().hex[:12]}")
sub = subscriber.subscription_path(project, f"example-{uuid.uuid4().hex[:12]}")
publisher.create_topic(name=topic)
subscriber.create_subscription(name=sub, topic=topic)

publisher.publish(topic, b"hello").result(timeout=30)
messages = subscriber.pull(subscription=sub, max_messages=1, timeout=30).received_messages
assert messages[0].message.data == b"hello"
subscriber.acknowledge(subscription=sub, ack_ids=[messages[0].ack_id])

subscriber.delete_subscription(subscription=sub)
publisher.delete_topic(topic=topic)
```

## Cloud Tasks

No Python client reads an emulator variable for Cloud Tasks. Give it a
plaintext gRPC channel to `CLOUDBURROW_TASKS_ENDPOINT` carrying the token.
`client_options` alone is not enough, since the channel it builds uses TLS.

```python
import os, uuid, grpc
import google.auth, google.auth.transport.grpc, google.auth.transport.requests
from google.cloud import tasks_v2
from google.cloud.tasks_v2.services.cloud_tasks.transports import CloudTasksGrpcTransport

creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
plugin = google.auth.transport.grpc.AuthMetadataPlugin(creds, google.auth.transport.requests.Request())
channel = grpc.secure_channel(os.environ["CLOUDBURROW_TASKS_ENDPOINT"], grpc.composite_channel_credentials(
    grpc.local_channel_credentials(), grpc.metadata_call_credentials(plugin)))
client = tasks_v2.CloudTasksClient(transport=CloudTasksGrpcTransport(channel=channel))

parent = f"projects/{os.environ['GOOGLE_CLOUD_PROJECT']}/locations/us-central1"
queue = client.create_queue(parent=parent, queue={"name": f"{parent}/queues/example-{uuid.uuid4().hex[:12]}"})
assert client.get_queue(name=queue.name).name == queue.name
client.delete_queue(name=queue.name)
```

## Secret Manager

The same, with `CLOUDBURROW_SECRETMANAGER_ENDPOINT`. A payload needed a
credential the instance issued first (#3385,
[credentials.md](../credentials.md#a-secrets-payload-needs-a-credential-3385));
now every call does.

```python
import os, uuid, grpc
import google.auth, google.auth.transport.grpc, google.auth.transport.requests
from google.cloud import secretmanager
from google.cloud.secretmanager_v1.services.secret_manager_service.transports import SecretManagerServiceGrpcTransport

creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
plugin = google.auth.transport.grpc.AuthMetadataPlugin(creds, google.auth.transport.requests.Request())
channel = grpc.secure_channel(os.environ["CLOUDBURROW_SECRETMANAGER_ENDPOINT"], grpc.composite_channel_credentials(
    grpc.local_channel_credentials(), grpc.metadata_call_credentials(plugin)))
client = secretmanager.SecretManagerServiceClient(transport=SecretManagerServiceGrpcTransport(channel=channel))

secret = client.create_secret(parent=f"projects/{os.environ['GOOGLE_CLOUD_PROJECT']}",
                              secret_id=f"example-{uuid.uuid4().hex[:12]}",
                              secret={"replication": {"automatic": {}}})
client.add_secret_version(parent=secret.name, payload={"data": b"s3cret"})
assert client.access_secret_version(name=f"{secret.name}/versions/latest").payload.data == b"s3cret"
client.delete_secret(name=secret.name)
```
