// Secret Manager through the official @google-cloud/secret-manager client,
// over an explicit plaintext channel to CLOUDBURROW_SECRETMANAGER_ENDPOINT:
// no Node client reads an emulator variable for it. A payload is served only to
// a credential the instance issued (#3385): the access calls send the token the
// instance's metadata server (GCE_METADATA_HOST) mints.

import assert from 'node:assert/strict';
import { test } from 'node:test';

import { SecretManagerServiceClient } from '@google-cloud/secret-manager';
import { grpc } from 'google-gax';

import { grpcTarget, skipUnless, suffix } from './guard.mjs';

const skip = skipUnless('CLOUDBURROW_SECRETMANAGER_ENDPOINT');

async function instanceToken() {
  const res = await fetch(
    `http://${process.env.GCE_METADATA_HOST}/computeMetadata/v1/instance/service-accounts/default/token`,
    { headers: { 'Metadata-Flavor': 'Google' } });
  return (await res.json()).access_token;
}

test('secret create, version add, access by number and latest', { skip }, async () => {
  const client = new SecretManagerServiceClient({
    ...grpcTarget(process.env.CLOUDBURROW_SECRETMANAGER_ENDPOINT),
    sslCreds: grpc.credentials.createInsecure(),
  });
  const [secret] = await client.createSecret({
    parent: `projects/${process.env.GOOGLE_CLOUD_PROJECT}`,
    secretId: `node-${suffix()}`,
    secret: { replication: { automatic: {} } },
  });
  try {
    await client.addSecretVersion({ parent: secret.name, payload: { data: Buffer.from('first') } });
    await client.addSecretVersion({ parent: secret.name, payload: { data: Buffer.from('second') } });
    await assert.rejects(client.accessSecretVersion({ name: `${secret.name}/versions/latest` }),
      (err) => err.code === grpc.status.UNAUTHENTICATED);
    const auth = { otherArgs: { headers: { authorization: `Bearer ${await instanceToken()}` } } };
    const [latest] = await client.accessSecretVersion({ name: `${secret.name}/versions/latest` }, auth);
    assert.equal(Buffer.from(latest.payload.data).toString(), 'second');
    const [first] = await client.accessSecretVersion({ name: `${secret.name}/versions/1` }, auth);
    assert.equal(Buffer.from(first.payload.data).toString(), 'first');
  } finally {
    await client.deleteSecret({ name: secret.name });
    await client.close();
  }
});
