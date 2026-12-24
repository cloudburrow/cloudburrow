// Secret Manager through the official @google-cloud/secret-manager client,
// over an explicit plaintext channel to CLOUDBURROW_SECRETMANAGER_ENDPOINT:
// no Node client reads an emulator variable for it. A payload is served only to
// a credential the instance issued (#3385): the access calls send what
// application default credentials (the fixture `cloudburrow env` names) give,
// a self-signed JWT of the fixture's account, which Google's APIs accept in
// place of an access token. The metadata server mints no token to a caller
// on this machine (#3388).

import assert from 'node:assert/strict';
import { test } from 'node:test';

import { SecretManagerServiceClient } from '@google-cloud/secret-manager';
import { GoogleAuth } from 'google-auth-library';
import { grpc } from 'google-gax';

import { grpcTarget, skipUnless, suffix } from './guard.mjs';

const skip = skipUnless('CLOUDBURROW_SECRETMANAGER_ENDPOINT');

async function instanceToken() {
  // Without scopes the service account client signs a JWT for the API's
  // audience itself, and never asks a token endpoint.
  const client = await new GoogleAuth().getClient();
  const headers = await client.getRequestHeaders('https://secretmanager.googleapis.com/');
  const value = typeof headers.get === 'function' ? headers.get('authorization') : (headers.Authorization ?? headers.authorization);
  assert.ok(value && value.startsWith('Bearer '), 'application default credentials gave no bearer credential');
  return value.slice('Bearer '.length);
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
