# Node.js

Every block on this page is run by the Node.js compatibility suite
(`test/compat-node/examples.test.mjs`), against a live instance, with only
what `eval "$(cloudburrow env)"` exports. If a block here stops working, CI
fails.

The client versions are those pinned in
[`test/compat-node/package-lock.json`](../../test/compat-node/package-lock.json).
Each block is an ES module (`.mjs`, or `"type": "module"`), and uses top-level
`await`.

Every call needs a credential the instance issued (#3413), as every Google API
call needs one. Each block presents what application default credentials (the
fixture `cloudburrow env` names in `GOOGLE_APPLICATION_CREDENTIALS`) give: a
self-signed JWT of the fixture's account for the API's audience, which
Google's APIs, and the instance, accept in place of an access token.
google-auth-library signs it itself and asks no token endpoint. The metadata
server mints no token to a program on your machine (#3388).

gRPC refuses call credentials on a plaintext channel, so the gRPC blocks set
the credential as each call's `authorization` metadata, through
`@grpc/grpc-js`'s `callInvocationTransformer` option, which `google-gax`
passes to the channel (as `grpc.callInvocationTransformer`).

## Cloud Storage

The Node client cannot use `STORAGE_EMULATOR_HOST` as `cloudburrow env`
exports it. It takes the variable verbatim as the JSON API's base URL, which
would then need `/storage/v1`, and as the upload URL, which must not have it.
Pass the value as `apiEndpoint` instead and take the variable out of the
environment, where the client would still read it.

Give the client an `OAuth2Client` holding the credential, which it sends as
is. `@google-cloud/storage` 9 authenticates every JSON API request, custom
endpoint or not
([googleapis/google-cloud-node#9873](https://github.com/googleapis/google-cloud-node/issues/9873)),
and with application default credentials as they are it would fetch a token
from `oauth2.googleapis.com` first. **Set `useAuthWithCustomEndpoint: true`
too.** A resumable upload does not go through that path: for an endpoint
outside `googleapis.com` it sends its requests with plain gaxios, with no
credential, unless the option is `true` (`resumable-upload.js`, 9.0.0).
Every API here needs the instance's credential (#3413), so without it the
upload is 401. A client that signs URLs still needs its
`credentials`; signing makes no request.

Pass `resumable: false` to `save()` (or give `createWriteStream()` a
`chunkSize`). The client's default for both is a resumable upload sent as one
streamed request with `Content-Range: bytes 0-*/*`, and the builtin server
refuses that range with 400 `Invalid Content-Range` (see
[the Node.js section of compatibility.md](../compatibility.md#nodejs-client-libraries)).

```js
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { Storage } from '@google-cloud/storage';
import { GoogleAuth, OAuth2Client } from 'google-auth-library';

const adc = await new GoogleAuth().getClient();
const headers = await adc.getRequestHeaders('https://storage.googleapis.com/');
const authorization = typeof headers.get === 'function' ? headers.get('authorization') : headers.Authorization;
const authClient = new OAuth2Client();
authClient.setCredentials({ access_token: authorization.slice('Bearer '.length) });

const apiEndpoint = process.env.STORAGE_EMULATOR_HOST;
delete process.env.STORAGE_EMULATOR_HOST;
const storage = new Storage({ apiEndpoint, projectId: process.env.GOOGLE_CLOUD_PROJECT, authClient, useAuthWithCustomEndpoint: true });

const [bucket] = await storage.createBucket(`example-${randomUUID()}`);
await bucket.file('hello.txt').save('hello', { resumable: false });
const [data] = await bucket.file('hello.txt').download();
assert.equal(data.toString(), 'hello');
await bucket.deleteFiles({ force: true });
await bucket.delete();
```

## Pub/Sub

`PUBSUB_EMULATOR_HOST` names the endpoint: the client opens a plaintext
channel to it, with no credentials of its own, so set the credential on
each call.

```js
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { once } from 'node:events';
import { PubSub } from '@google-cloud/pubsub';
import { GoogleAuth } from 'google-auth-library';

const adc = await new GoogleAuth().getClient();
const headers = await adc.getRequestHeaders('https://pubsub.googleapis.com/');
const authorization = typeof headers.get === 'function' ? headers.get('authorization') : headers.Authorization;
const pubsub = new PubSub({
  projectId: process.env.GOOGLE_CLOUD_PROJECT,
  'grpc.callInvocationTransformer': (call) => {
    if (call.metadata.get('authorization').length === 0) call.metadata.set('authorization', authorization);
    return call;
  },
});
const [topic] = await pubsub.createTopic(`example-${randomUUID()}`);
const [subscription] = await topic.createSubscription(`example-${randomUUID()}`);

await topic.publishMessage({ data: Buffer.from('hello') });
const [message] = await once(subscription, 'message', { signal: AbortSignal.timeout(30_000) });
assert.equal(message.data.toString(), 'hello');
message.ack();

await subscription.close();
await subscription.delete();
await topic.delete();
await pubsub.close();
```

## Cloud Tasks

No Node client reads an emulator variable for Cloud Tasks. Pass the host and
port of `CLOUDBURROW_TASKS_ENDPOINT` as `apiEndpoint` and `port`, with
plaintext credentials from `google-gax`, the gRPC layer every generated client
is built on, and the credential on each call.

```js
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { CloudTasksClient } from '@google-cloud/tasks';
import { GoogleAuth } from 'google-auth-library';
import { grpc } from 'google-gax';

const adc = await new GoogleAuth().getClient();
const headers = await adc.getRequestHeaders('https://cloudtasks.googleapis.com/');
const authorization = typeof headers.get === 'function' ? headers.get('authorization') : headers.Authorization;
const endpoint = new URL(`http://${process.env.CLOUDBURROW_TASKS_ENDPOINT}`);
const client = new CloudTasksClient({
  apiEndpoint: endpoint.hostname,
  port: Number(endpoint.port),
  sslCreds: grpc.credentials.createInsecure(),
  'grpc.callInvocationTransformer': (call) => {
    if (call.metadata.get('authorization').length === 0) call.metadata.set('authorization', authorization);
    return call;
  },
});

const parent = `projects/${process.env.GOOGLE_CLOUD_PROJECT}/locations/us-central1`;
const [queue] = await client.createQueue({ parent, queue: { name: `${parent}/queues/example-${randomUUID()}` } });
const [got] = await client.getQueue({ name: queue.name });
assert.equal(got.name, queue.name);
await client.deleteQueue({ name: queue.name });
await client.close();
```

## Secret Manager

The same, with `CLOUDBURROW_SECRETMANAGER_ENDPOINT`. A payload needed a
credential the instance issued first (#3385,
[credentials.md](../credentials.md#a-secrets-payload-needs-a-credential-3385));
now every call does.

```js
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { SecretManagerServiceClient } from '@google-cloud/secret-manager';
import { GoogleAuth } from 'google-auth-library';
import { grpc } from 'google-gax';

const adc = await new GoogleAuth().getClient();
const headers = await adc.getRequestHeaders('https://secretmanager.googleapis.com/');
const authorization = typeof headers.get === 'function' ? headers.get('authorization') : headers.Authorization;
const endpoint = new URL(`http://${process.env.CLOUDBURROW_SECRETMANAGER_ENDPOINT}`);
const client = new SecretManagerServiceClient({
  apiEndpoint: endpoint.hostname,
  port: Number(endpoint.port),
  sslCreds: grpc.credentials.createInsecure(),
  'grpc.callInvocationTransformer': (call) => {
    if (call.metadata.get('authorization').length === 0) call.metadata.set('authorization', authorization);
    return call;
  },
});

const [secret] = await client.createSecret({
  parent: `projects/${process.env.GOOGLE_CLOUD_PROJECT}`,
  secretId: `example-${randomUUID()}`,
  secret: { replication: { automatic: {} } },
});
await client.addSecretVersion({ parent: secret.name, payload: { data: Buffer.from('s3cret') } });
const [version] = await client.accessSecretVersion({ name: `${secret.name}/versions/latest` });
assert.equal(Buffer.from(version.payload.data).toString(), 's3cret');
await client.deleteSecret({ name: secret.name });
await client.close();
```

## Firestore

`FIRESTORE_EMULATOR_HOST` names the endpoint: the client opens a plaintext
channel to it and sends the emulator's `owner` token, which is no
credential. Pass the credential as the `Authorization` custom header, which
takes precedence over it.

```js
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { Firestore } from '@google-cloud/firestore';
import { GoogleAuth } from 'google-auth-library';

const adc = await new GoogleAuth().getClient();
const headers = await adc.getRequestHeaders('https://firestore.googleapis.com/');
const authorization = typeof headers.get === 'function' ? headers.get('authorization') : headers.Authorization;
const db = new Firestore({ projectId: process.env.GOOGLE_CLOUD_PROJECT, customHeaders: { Authorization: authorization } });
const doc = db.collection(`example-${randomUUID()}`).doc('hello');
await doc.set({ greeting: 'hello' });
assert.equal((await doc.get()).get('greeting'), 'hello');
await doc.delete();
await db.terminate();
```
