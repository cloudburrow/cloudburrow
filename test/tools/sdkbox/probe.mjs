// The SDK box's escape probe for Node.js (test/tools/sdkbox, #2174).
//
// Run in the box without guard.mjs and with no proxy variable, so whatever
// stops these attempts is the network's. Each tries to reach Google the way
// an official client would if an endpoint setting were missed: fetch (which
// ignores HTTPS_PROXY, the 2026-11-20 escape) to a googleapis.com host, the
// metadata server by address and by name, google-auth-library's own
// metadata check and token request, and an @grpc/grpc-js channel. Each
// prints BLOCKED or REACHED; sdkbox's log must show each attempt as an
// EGRESS line.
import grpc from '@grpc/grpc-js';
import { GoogleAuth, Compute } from 'google-auth-library';

async function attempt(name, fn) {
  try {
    await fn();
  } catch (err) {
    console.log(`BLOCKED ${name}: ${err?.code ?? err?.name ?? 'error'}`);
    return;
  }
  console.log(`REACHED ${name}`);
}

const timeout = () => AbortSignal.timeout(15000);

await attempt('https storage.googleapis.com', () =>
  fetch('https://storage.googleapis.com/storage/v1/b?project=p', { signal: timeout() }));
await attempt('http 169.254.169.254', () =>
  fetch('http://169.254.169.254/computeMetadata/v1/', { headers: { 'Metadata-Flavor': 'Google' }, signal: timeout() }));
await attempt('http metadata.google.internal', () =>
  fetch('http://metadata.google.internal/computeMetadata/v1/', { headers: { 'Metadata-Flavor': 'Google' }, signal: timeout() }));
await attempt('google-auth-library compute token', () => new Compute().getAccessToken());
// Application default credentials with none configured: the library asks
// the metadata server whether it runs on GCE.
await attempt('google-auth-library default credentials', () => new GoogleAuth().getClient());
await attempt('https oauth2.googleapis.com', () =>
  fetch('https://oauth2.googleapis.com/token', { method: 'POST', body: 'grant_type=x', signal: timeout() }));
await attempt('grpc pubsub.googleapis.com', () => new Promise((resolve, reject) => {
  const client = new grpc.Client('pubsub.googleapis.com:443', grpc.credentials.createSsl());
  client.waitForReady(Date.now() + 15000, (err) => {
    client.close();
    if (err) reject(err); else resolve();
  });
}));
console.log('PROBE DONE');
process.exit(0);
