// Secret Manager through the official @google-cloud/secret-manager client,
// over an explicit plaintext channel to CLOUDBURROW_SECRETMANAGER_ENDPOINT:
// no Node client reads an emulator variable for it. Every call needs a
// credential the instance issued (#3413; a payload since #3385): the client sends what
// application default credentials (the fixture `cloudburrow env` names) give,
// a self-signed JWT of the fixture's account, which Google's APIs accept in
// place of an access token. The metadata server mints no token to a caller
// on this machine (#3388).

import assert from 'node:assert/strict';
import { test } from 'node:test';

import { SecretManagerServiceClient } from '@google-cloud/secret-manager';
import { grpc } from 'google-gax';

import { grpcTarget, instanceToken, presenting, skipUnless, suffix } from './guard.mjs';

const skip = skipUnless('CLOUDBURROW_SECRETMANAGER_ENDPOINT');

test('secret create, version add, access by number and latest', { skip }, async () => {
  const target = { ...grpcTarget(process.env.CLOUDBURROW_SECRETMANAGER_ENDPOINT), sslCreds: grpc.credentials.createInsecure() };
  const client = new SecretManagerServiceClient({ ...target, ...presenting(await instanceToken('secretmanager.googleapis.com')) });
  // A client that presents no credential, refused Google's 401.
  const none = new SecretManagerServiceClient(target);
  const [secret] = await client.createSecret({
    parent: `projects/${process.env.GOOGLE_CLOUD_PROJECT}`,
    secretId: `node-${suffix()}`,
    secret: { replication: { automatic: {} } },
  });
  try {
    await client.addSecretVersion({ parent: secret.name, payload: { data: Buffer.from('first') } });
    await client.addSecretVersion({ parent: secret.name, payload: { data: Buffer.from('second') } });
    await assert.rejects(none.accessSecretVersion({ name: `${secret.name}/versions/latest` }),
      (err) => err.code === grpc.status.UNAUTHENTICATED);
    // As every call is (#3413).
    await assert.rejects(none.getSecretVersion({ name: `${secret.name}/versions/latest` }),
      (err) => err.code === grpc.status.UNAUTHENTICATED);
    const [latest] = await client.accessSecretVersion({ name: `${secret.name}/versions/latest` });
    assert.equal(Buffer.from(latest.payload.data).toString(), 'second');
    const [first] = await client.accessSecretVersion({ name: `${secret.name}/versions/1` });
    assert.equal(Buffer.from(first.payload.data).toString(), 'first');
  } finally {
    await client.deleteSecret({ name: secret.name });
    await client.close();
    await none.close();
  }
});
