// The Cloud SQL Node.js connector's Private Service Connect probe (#2348).
//
// Runs on a Compute Engine VM and connects to a Cloud SQL instance through
// Google's Cloud SQL Node.js connector (@google-cloud/cloud-sql-connector)
// with ipType PSC, as configure-private-service-connect documents it: the
// connector reads the instance's connect settings from the Admin API,
// resolves its Private Service Connect DNS name on the VM and dials it at
// 3307 (pg or mysql2). With --dns, --instance is a domain whose TXT record
// names the instance (the connector's domainName option). It runs the query
// and prints each row as ROW=VALUE, then OK, or FAIL with the error.
//
// It talks only to the Admin API at --admin (CloudBurrow's, in the cluster)
// with the access token in --token-file, and to the endpoint the name resolves to.
import {readFileSync} from 'node:fs';
import {parseArgs} from 'node:util';
import {Connector, IpAddressTypes} from '@google-cloud/cloud-sql-connector';
import {OAuth2Client} from 'google-auth-library';
import pg from 'pg';
import mysql from 'mysql2/promise';

const {values: a} = parseArgs({
  options: {
    admin: {type: 'string'},
    'token-file': {type: 'string'},
    instance: {type: 'string'},
    engine: {type: 'string'},
    user: {type: 'string'},
    password: {type: 'string'},
    db: {type: 'string'},
    query: {type: 'string'},
    dns: {type: 'boolean', default: false},
  },
});

const auth = new OAuth2Client();
auth.setCredentials({access_token: readFileSync(a['token-file'], 'utf8').trim(), expiry_date: Date.now() + 3600e3});
const connector = new Connector({auth, sqlAdminAPIEndpoint: a.admin});
try {
  const which = a.dns ? {domainName: a.instance} : {instanceConnectionName: a.instance};
  const opts = await connector.getOptions({...which, ipType: IpAddressTypes.PSC});
  let rows;
  if (a.engine === 'mysql') {
    const conn = await mysql.createConnection({...opts, user: a.user, password: a.password, database: a.db});
    [rows] = await conn.query({sql: a.query, rowsAsArray: true});
    await conn.end();
  } else {
    const client = new pg.Client({...opts, user: a.user, password: a.password, database: a.db});
    await client.connect();
    rows = (await client.query({text: a.query, rowMode: 'array'})).rows;
    await client.end();
  }
  for (const r of rows) console.log('ROW=' + r[0]);
  console.log('OK');
  connector.close();
  process.exit(0);
} catch (e) {
  console.log('FAIL', e && (e.stack || e));
  connector.close();
  process.exit(1);
}
