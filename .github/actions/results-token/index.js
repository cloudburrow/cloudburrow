// The results-token action (action.yml): this job's Actions results
// service URL and runtime token, which the runner gives JavaScript actions
// only, for fetch-artifact.sh and wait-artifact.sh in later run steps. The
// backend IDs come from the token's scp claim,
// "Actions.Results:<run backend id>:<job backend id>", as
// @actions/artifact's getBackendIdsFromToken reads them.
'use strict';

const fs = require('fs');
const path = require('path');

function fail(msg) {
  process.stdout.write(`::error title=results-token::${msg}\n`);
  process.exit(1);
}

const token = process.env.ACTIONS_RUNTIME_TOKEN || '';
const url = process.env.ACTIONS_RESULTS_URL || '';
const temp = process.env.RUNNER_TEMP || '';
const envFile = process.env.GITHUB_ENV || '';
if (!token) fail('the runner gave this action no ACTIONS_RUNTIME_TOKEN');
if (!url) fail('the runner gave this action no ACTIONS_RESULTS_URL');
if (!temp || !envFile) fail('RUNNER_TEMP or GITHUB_ENV is not set');
process.stdout.write(`::add-mask::${token}\n`);

let claims;
try {
  const parts = token.split('.');
  if (parts.length !== 3) throw new Error(`${parts.length} parts, not 3`);
  claims = JSON.parse(Buffer.from(parts[1], 'base64url').toString('utf8'));
} catch (e) {
  fail(`the runtime token is not a JWT: ${e.message}`);
}
let run = '';
let job = '';
for (const scope of String(claims.scp || '').split(' ')) {
  const p = scope.split(':');
  if (p[0] === 'Actions.Results' && p.length === 3) {
    run = p[1];
    job = p[2];
  }
}
if (!run || !job) fail('the runtime token has no Actions.Results scope');
const safe = /^[A-Za-z0-9-]+$/;
if (!safe.test(run) || !safe.test(job)) fail('the runtime token\'s backend IDs are not plain IDs');
if (/[\r\n]/.test(url)) fail('ACTIONS_RESULTS_URL holds a line break');

// In a directory of its own, 0700, which no step mounts into a container
// (test/repo's TestResultsTokenIsDroppedBeforeTests), removed by the job's
// "Drop the artifact service token" step before any test runs. The token
// is written to this file and masked, never printed.
const dir = path.join(temp, '.results-token');
fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
fs.chmodSync(dir, 0o700);
const file = path.join(dir, 'token');
fs.writeFileSync(file, token, { mode: 0o600 });
fs.chmodSync(file, 0o600);
fs.appendFileSync(envFile, [
  `FETCH_RESULTS_URL=${url}`,
  `FETCH_RESULTS_TOKEN_FILE=${file}`,
  `FETCH_RESULTS_RUN=${run}`,
  `FETCH_RESULTS_JOB=${job}`,
  '',
].join('\n'));
process.stdout.write(`results-token: the results service and this job's token (in ${file}) for the run's artifacts\n`);
