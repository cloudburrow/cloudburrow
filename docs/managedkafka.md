# Managed Service for Apache Kafka

`--services managedkafka` serves the Managed Service for Apache Kafka API
(`managedkafka.googleapis.com` v1) on `--port-managedkafka` (default `9078`), gRPC and JSON on one
port (#2358). Each cluster is three real Apache Kafka brokers: the official `apache/kafka` image
(4.1.1, Apache-2.0, pinned by digest in `dependencies.json`) in KRaft mode, run on the instance's
cluster. Clients reach the brokers at the address Google gives them, through a SASL_SSL front on
`--port-managedkafka-broker` (default `9092`), and with client certificates through an mTLS
front on `--port-managedkafka-mtls` (default `9093`; Google's mTLS port, `9192`, is what pods dial, and it would fall outside the port base's block on the host). `env` exports:

| Variable | For |
|---|---|
| `CLOUDBURROW_MANAGEDKAFKA_ENDPOINT` | the client libraries' `WithEndpoint` (`http://` + it for REST) |
| `CLOUDSDK_API_ENDPOINT_OVERRIDES_MANAGEDKAFKA` | `gcloud managed-kafka` |
| `CLOUDBURROW_MANAGEDKAFKA_BROKERS` | the host address of the brokers' SASL_SSL front |
| `CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS` | the host address of the brokers' mTLS front |
| `CLOUDBURROW_MANAGEDKAFKA_CA_FILE` | the certificate authority of the brokers' certificates, PEM: your Kafka client's trust store |

Terraform's `google_managed_kafka_cluster`, `google_managed_kafka_topic`, `google_managed_kafka_acl`,
`google_managed_kafka_connect_cluster` and `google_managed_kafka_connector` reach the API through
`cloudburrow terraform` (`managed_kafka_custom_endpoint`). In the console, Managed Service for
Apache Kafka is in the Integration services menu, beside Pub/Sub. Its Clusters page creates a
cluster. A cluster's page has these tabs:

- Configurations, with the bootstrap URL;
- Brokers;
- Topics, where you create, edit and delete topics;
- Consumer groups, where you set a partition's committed offset and delete a group;
- ACLs, where Create ACL makes one; an ACL's page adds and removes entries and deletes it.

The Connect clusters page (`/managedkafka/connect-clusters`) creates Connect clusters. A Connect
cluster's page lists its connectors, with Create connector; a connector's page pauses, resumes,
stops, restarts, edits and deletes it.

The Schema registries page (`/managedkafka/schema-registries`) creates schema registries. A
registry's page lists its subjects, with Create subject (subject name, context, Avro or Protocol
Buffer, the definition and its references), and edits the registry's compatibility and mode; a
subject's page lists its versions with their schemas, adds a version, deletes one (soft, then
permanent), edits the subject's compatibility and mode, and deletes it.

## Clusters

Google's rules apply. A cluster needs at least 3 vCPUs and 3 GiB of memory, with 1 to 8 GiB per
vCPU. It takes 1 to 10 subnets, each in the cluster's region. When `compute` is served, each
subnet must exist. The rebalance mode defaults to `AUTO_REBALANCE_ON_SCALE_UP`.

A cluster is `CREATING` until its brokers serve, then `ACTIVE`. That takes about a minute on a
laptop; Google's clusters take 20 to 30 minutes. The first cluster also pulls the image. The
brokers are placed in the region's zones (`us-central1-a`, `-b` and `-c`), and `GetCluster` with
`view=CLUSTER_VIEW_FULL` lists them with their racks and the Kafka version.

## Sizing

Google's broker count applies: `max(3, ceil(vCPUs / 15))` brokers, all the same size, each with
its share of the cluster's vCPUs and memory. Brokers are never removed, as on Google.

`UpdateCluster` of `capacity_config` follows Google's rules
([Update a cluster](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/update-cluster)):

- every broker keeps at least 1 vCPU and 1 GiB;
- an upscale that adds brokers may not lower the average vCPU or memory per broker by more than
  10%, unless `update_options.allow_broker_downscale_on_cluster_upscale` is set
  (`INVALID_ARGUMENT` otherwise; the wording is UNVERIFIED, docs re-read 2026-12-02:
  <https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/update-cluster>);
- the brokers restart one at a time, each back in sync before the next, so producers and
  consumers carry on; new brokers join after.

A developer's machine is not Google's fleet, so each broker's container is fitted to the machine
the instance's cluster runs on (Docker's memory and CPUs):

| | Rule |
|---|---|
| Memory | three quarters of the broker's share of the cluster's memory, at least 768 MiB and at most 1/16 of the machine's memory; the JVM heap is half of it |
| CPU | the broker's share of the cluster's vCPUs, at least half a core and at most half the machine's CPUs |

Google's smallest cluster (3 vCPUs, 3 GiB) is three brokers of 768 MiB. A 46-vCPU cluster is
four brokers. A Connect cluster is three workers, as Google spreads its workers over at least three
zones (the count is UNVERIFIED: Google does not say how it grows with the capacity, docs re-read 2026-12-02: <https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-connect-overview>).
Each worker has a third of the Connect cluster's memory, at least 768 MiB and at most 1/16 of the
machine's, and a third of its vCPUs, at most half the machine's.

## Connecting a Kafka client

The bootstrap address is Google's:
`bootstrap.<cluster>.<region>.managedkafka.<project>.cloud.goog:9092`. Each broker is at
`broker-<n>.<cluster>.<region>.managedkafka.<project>.cloud.goog:9092`.

Those names do not resolve on your machine. Dial `CLOUDBURROW_MANAGEDKAFKA_BROKERS` instead, and
keep the Google name as the TLS server name. The front picks the cluster and broker by SNI, and the
brokers advertise their own names, so a client needs one dial rule: every
`*.managedkafka.<project>.cloud.goog` name goes to that address. Trust
`CLOUDBURROW_MANAGEDKAFKA_CA_FILE`.

Authentication follows [Google's guide](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka):

- **SASL/OAUTHBEARER** takes Google's token. It is three base64url parts joined by dots:
  - the header `{"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"}`;
  - the claims, with the principal's email as `sub` and the token's `exp` and `iat`;
  - an access token from the instance's token endpoint. `cloudburrow env`'s ADC fixture mints
    one, as Google's auth libraries do.

  Google's Kafka auth handlers for Java and Python build this token.
- **SASL/PLAIN** takes the principal's email as the user and an access token as the password.
- **SASL/PLAIN with a service account key**: the password is the key file, base64-encoded
  (`base64 -w 0 < key.json`), and the user is the key's service account. Only keys this instance
  issued (`CreateServiceAccountKey`, `gcloud iam service-accounts keys create`) are accepted, and a
  deleted key stops working.

The principal needs `managedkafka.clusters.connect` on the cluster, as on Google. A token the
instance did not mint, or a name that is not the token's principal, is refused. Every refusal
reads as Google's does, `Authentication failed: Invalid username or password`
([troubleshoot-clusters](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/troubleshooting/troubleshoot-clusters));
the CLI's log has the reason.

A session lasts as long as its credential: at most the token's expiry (30 minutes for a key), as
the front tells the client in its SASL handshake. Clients re-authenticate in the session before
then, as Kafka's own clients and Google's login handlers do. A client whose token has expired is
disconnected at its next request.

### From pods in the instance's cluster

Pods resolve Google's names too: a CoreDNS rule sends every
`*.managedkafka.<project>.cloud.goog` name to the instance's host service, port 9092, which
leads to the same front. A pod connects with the bootstrap address as Google gives it, SASL_SSL,
and the CA in its trust store, with no dial rule. CoreDNS picks up the rule within 30 seconds of
the first cluster's creation.

### From VMs on the cluster's subnets

With `compute` served, a cluster reaches its connected subnets as Google's does. Google "creates a
Private Service Connect endpoint for the bootstrap address and one endpoint for each broker" in
each connected network, with addresses "allocated in each subnet" and "DNS entries ... created in
the corresponding VPC networks"
([networking-kafka](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/networking-kafka),
read 2026-12-02). Here:

- Each subnet in `network_configs` gets one address for the bootstrap name and one for each
  broker's name, taken from the subnet's range. VMs and forwarding rules never get them. A new
  broker gets its address within 2 seconds, and a deleted cluster's addresses are freed.
- A VM's connection to one of those addresses, on 9092 or the mTLS port 9192, goes to the brokers'
  front, which picks the cluster and broker by the TLS server name.
- Cloud DNS answers the names (automated records in the zone `managedkafka`):
  - A VM or pod on a connected network gets its subnet's address.
  - The instance's own pods get the host service, as before.
  - Another network gets `NXDOMAIN` for a private cluster's names. For a public cluster, it gets
    the host service.
  - The internet gets a public cluster's external address, and its discovery DNS records.

A VM connects with the bootstrap address as Google gives it, SASL_SSL and the instance's CA, with no
dial rule (`TestManagedKafkaFromVMs`, with franz-go on the VM). The zone's name and its records'
TTL are UNVERIFIED (docs re-read 2026-12-02: Google says only "You can find the actual broker IP
addresses and URLs in Cloud DNS").

### From Dataflow jobs

A Dataflow job on a connected network reaches the cluster as its VMs do (#2266 round 6). Its
launcher and workers resolve the bootstrap and broker names to their addresses in the subnet. Google's
Kafka templates then read the cluster at its bootstrap address with
`kafkaReadAuthenticationMode=APPLICATION_DEFAULT_CREDENTIALS`, signing in as the job's service
account from the metadata server. The job's JVMs trust the instance's CA, which stands in for the
publicly trusted certificate of Google's brokers (`TestDataflowProvidedManagedKafkaToBigQuery`).

With franz-go, for example (the compat test `TestManagedKafkaClusterTopicsAndGroups` does this):

```go
kgo.NewClient(
	kgo.SeedBrokers(cluster.GetBootstrapAddress()),
	kgo.DialTLSConfig(&tls.Config{RootCAs: pool}),
	kgo.Dialer(func(ctx context.Context, network, host string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, os.Getenv("CLOUDBURROW_MANAGEDKAFKA_BROKERS"))
	}),
	kgo.SASL(oauth.Auth{Token: googleToken}.AsMechanism()),
)
```

## Topics and consumer groups

Topics take a partition count, a replication factor (at most the three brokers) and Kafka
configurations. Partitions can only be added, and the replication factor cannot change, as on
Google.

Consumer groups are the brokers' own. `GetConsumerGroup` reads each partition's committed
offset. `UpdateConsumerGroup` sets offsets; gcloud's `--topics-file` uses it too. A group with
active members cannot be changed or deleted.

## ACLs

ACLs are the brokers' own Kafka ACLs (`StandardAuthorizer`), read and written through the API, so
Kafka's own tools (`kafka-acls.sh`, an admin client) see the API's ACLs and the API lists theirs.
One Acl resource is one resource pattern, named as Google names it:

| `acl_id` | Pattern |
|---|---|
| `cluster` | the cluster |
| `topic/NAME`, `consumerGroup/NAME`, `transactionalId/NAME` | one resource |
| `topicPrefixed/P`, `consumerGroupPrefixed/P`, `transactionalIdPrefixed/P` | names starting with `P` |
| `allTopics`, `allConsumerGroups`, `allTransactionalIds` | the wildcard `*` |

Each entry's principal is `User:` and a Google account's email (or `User:*`), as the front signs
clients in: a client authenticated as `app@p.iam.gserviceaccount.com` is the Kafka principal
`User:app@p.iam.gserviceaccount.com`. The host must be `*`, and an ACL holds at most 100 entries.
As on Google, a resource no ACL matches is open to every authenticated principal
(`allow.everyone.if.no.acl.found`).

`UpdateAcl` replaces the entries and needs the ACL's current `etag`; a stale one is `ABORTED`.
`AddAclEntry` creates a missing ACL (`acl_created`), and `RemoveAclEntry` of the last entry deletes
it (`acl_deleted`). The error codes for a duplicate entry (`ALREADY_EXISTS`) and a stale etag are
UNVERIFIED: Google documents none (docs re-read 2026-12-02:
<https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls>).

## Managed Kafka Connect

A Connect cluster is Apache Kafka's own Kafka Connect runtime (`connect-distributed`, 4.1.1) in
the instance's cluster, on an image the CLI builds once (`dev.local/cloudburrow-kafka-connect`)
with the connector plugins Google offers, each pinned by checksum in `dependencies.json`:

| Connector | Plugin |
|---|---|
| MirrorMaker 2.0 Source, Checkpoint, Heartbeat | Apache Kafka's own |
| Pub/Sub Source and Sink | Google's `pubsub-group-kafka-connector` 1.3.3 (Apache-2.0) |
| Cloud Storage Sink | Aiven's `gcs-sink-connector-for-apache-kafka` 3.4.4 (Apache-2.0) |
| BigQuery Sink | Aiven's `bigquery-connector-for-apache-kafka` 2.15.0 (Apache-2.0) |
| Cloud SQL for PostgreSQL Source, Generic PostgreSQL Source | Debezium's `debezium-connector-postgres` 3.4.3.Final (Apache-2.0), with Google's Cloud SQL socket factory (`postgres-socket-factory` 1.31.1, Apache-2.0) and its dependencies, each jar pinned |

With `compute` served, each worker subnet (`network_configs[].primary_subnet`) must follow
[create-connect-cluster](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster)
(read 2026-12-02), or the request is `INVALID_ARGUMENT`
(wording UNVERIFIED, docs re-read 2026-12-02):

- it is in the VPC network of one of the Kafka cluster's subnets;
- its range is at least `/22` (1024 addresses);
- its range is outside `172.16.0.0/14`.

The workers join the primary Kafka cluster as its service agent. They reach the instance's
Pub/Sub, Cloud Storage and BigQuery at Google's own names (`pubsub.googleapis.com`,
`storage.googleapis.com`, `bigquery.googleapis.com`), through a relay of the CLI that answers with
the instance's CA, and take their tokens from the instance's metadata server as the service
agent, as Google's workers do: `GCE_METADATA_HOST` names the metadata server under a name of the
agent's own (a `cloudburrow-sa-` Service, as Cloud Run's workloads have), so every token and the
`email` the workers are told are the agent's. Grant the agent what its connectors use, as on
Google. So a connector's configuration is the one you would write for Google:
`cps.project` and `cps.subscription`, `gcs.bucket.name` with `gcs.credentials.default=true`, and
so on. MirrorMaker 2 bootstrap servers that name a cluster of the instance are rewritten to its
brokers' in-cluster listener.

Nothing a connector is configured with reaches Google (#2680). The relay also serves the BigQuery
Storage API (`bigquerystorage.googleapis.com`, the BigQuery sink's `useStorageWriteApi=true`),
every region's Pub/Sub endpoints (`REGION-pubsub.googleapis.com` and
`pubsub.REGION.rep.googleapis.com`, a Pub/Sub connector's `cps.endpoint`), Cloud Storage at a
`gcs.endpoint` of `https://storage.googleapis.com`, and Managed Kafka's own API
(`managedkafka.googleapis.com`, a converter's `schema.registry.url`). The other Google hosts the
connectors' libraries can dial are answered only to be refused with `PERMISSION_DENIED`: the
token endpoints a service account key or impersonation uses (`oauth2.googleapis.com`,
`accounts.google.com`, `iamcredentials`, `sts`), the `*.mtls.googleapis.com` endpoints, Cloud
Storage's metrics exporter (`monitoring.googleapis.com`) and DirectPath. A connector's or a
Connect cluster's configuration that names any other Google host (for example
`storage.us-central1.rep.googleapis.com` as `gcs.endpoint`) is refused with `INVALID_ARGUMENT`,
a CloudBurrow refusal: Google's workers would reach Google. `TestManagedKafkaConnectGoogleHosts`
runs the connectors at those endpoints behind the kind nodes' egress block.

Google's required configurations are checked when a connector is created. A connector class
Google does not offer is `INVALID_ARGUMENT`, Debezium's MySQL connector among them: Google
documents no MySQL source for Managed Kafka Connect. Google's limits
apply: at most 20 connectors in a Connect cluster (`RESOURCE_EXHAUSTED`) and 200 tasks in a
connector (`tasks.max`, `INVALID_ARGUMENT`); their codes and wording are UNVERIFIED (docs re-read 2026-12-02: <https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/troubleshoot-kafka-connect>).

A BigQuery Sink with Google's example configuration (StringConverter keys, JsonConverter values
without schemas, `defaultDataset`) streams the records into the table named after the topic in the
instance's BigQuery (`TestManagedKafkaBigQuerySink`). The service agent needs BigQuery Data
Editor (`roles/bigquery.dataEditor`) on the table's project, or write access to its dataset, as
Google's guide says. As the guide also says, plain JSON takes its
schema from the table, which must already exist, and `bigQueryPartitionDecorator=false`; records with an embedded schema can have the
connector create it (`autoCreateTables`).

### PostgreSQL sources (Debezium)

The Cloud SQL for PostgreSQL Source takes
[Google's configuration](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-cloud-sql-postgres-source-connector)
as written: `driver.cloudSqlInstance` (`PROJECT:REGION:INSTANCE`), `driver.enableIamAuth=true`,
`driver.ipTypes`, `driver.sslmode=disable`, `plugin.name=pgoutput`, `database.dbname`,
`topic.prefix`, `slot.name` and `table.include.list`, with no host, user or password. Prepare the
instance of `--services cloudsql` as Google's guide does:

1. set the flags `cloudsql.logical_decoding=on` and `cloudsql.iam_authentication=on`;
2. add the Managed Kafka service agent,
   `service-PROJECT_NUMBER@gcp-sa-managedkafka.iam.gserviceaccount.com`, as an IAM database user
   (`CLOUD_IAM_SERVICE_ACCOUNT`), and grant it `roles/cloudsql.client` and
   `roles/cloudsql.instanceUser`;
3. as `postgres`, `ALTER USER "service-PROJECT_NUMBER@gcp-sa-managedkafka.iam" WITH REPLICATION`,
   grant it `SELECT` on the tables, and `CREATE PUBLICATION dbz_publication FOR TABLE ...`.

The workers add what Google's add: Google's socket factory, the service agent's database user and
a placeholder host. The socket factory asks the instance's Cloud SQL Admin API at
`sqladmin.googleapis.com` (the workers' API relay) for the instance's addresses and an ephemeral
certificate, signs in with the service agent's token (IAM database authentication), and dials the
instance's connector. A `PRIVATE` address is served when the instance has one, else `PUBLIC`.
Workers "can reach any network destination that is accessible from the subnet's VPC network"
([create-connect-cluster](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster),
read 2026-12-02), so a `PRIVATE` address is reachable only when the instance's private network
is one of the Connect cluster's networks. The socket factory's Admin API path
(`driver.cloudSqlAdminServicePath`, which the workers set) names the Connect cluster. On any
other network, connect.get answers the instance's real private IP, which a worker cannot reach,
and the connection times out, as on Google. With `driver.ipTypes=PRIVATE,PUBLIC`, the socket
factory takes the first address, `PRIVATE`.
To a worker the address is the instance's DNS name, `INSTANCE.PROJECT.REGION.sql.cloudburrow.internal`,
which the cluster's DNS resolves to the connector: the socket factory sends no TLS server name for
an IP address, and the name, sent as SNI, is what picks the instance on the shared listener.
The Admin API accepts the gzip-encoded bodies google-http-client sends, as Google's does.
Debezium takes a snapshot of the tables and then streams their changes into
`PREFIX.SCHEMA.TABLE` (`TestManagedKafkaDebeziumCloudSQL`).

The Generic PostgreSQL Source names `database.hostname`, `database.user` and
`database.password`, which must be a secret path such as
`${directory:/var/secrets:PROJECT_ID-SECRET-VERSION}` from the Connect cluster's `secret_paths`:
a plaintext password is `INVALID_ARGUMENT`, as Google says "Plaintext passwords are not
supported" (the wording is UNVERIFIED, docs re-read 2026-12-02:
<https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-generic-postgres-source-connector>).
A host that is the private IP of a Cloud SQL instance on one of the Connect cluster's networks is
that instance's server, which the workers reach in the cluster; any other host is dialed as
written.

### Topics and restarts

The workers keep their configurations, offsets and statuses in Google's topics,
`connect-configs-`, `connect-offsets-` and `connect-status-` followed by
`PROJECT-LOCATION-CONNECT_CLUSTER-UUID`. When the primary Kafka cluster is deleted, its Connect
clusters become `DETACHED` and stop for good, as on Google; they can still be deleted.

`secret_paths` mounts Secret Manager versions (exact versions, as on Google) in the workers at
`/var/secrets/PROJECT-SECRET-VERSION`, each file holding the version's bytes as they are (no
newline added; round 6 fixed workers that stopped at start when a secret was mounted), for
configurations such as `${file:...}` and `${directory:...}`. The task restart
policy (`task_restart_policy`) restarts failed tasks with Google's exponential backoff, 60
seconds to 12 hours by default; `taskRetryDisabled` (gcloud's `--task-retry-disabled`) turns it off.

Operations survive a restart: a cluster or Connect cluster still `CREATING`, updating or deleting
when the instance stops finishes when it starts again.

## mTLS

`tls_config` sets up mTLS as [Google's guide](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka-mtls)
does (gcloud's `--mtls-ca-pools` and `--ssl-principal-mapping-rules`; Terraform's `tls_config`;
the console's Optional mTLS configuration):

- `trust_config.cas_configs` names up to 10 CA pools of the instance's Certificate Authority
  Service (`--services privateca`), as `projects/PROJECT/locations/LOCATION/caPools/POOL`, each
  once. The cluster trusts every CA certificate of the pools (`FetchCaCerts`), read when the
  cluster is created or its `tls_config` changes and then every hour. A pool that cannot be read
  keeps its last certificates. The trust store holds at most 1000 KiB.
- Clients connect at the bootstrap address with port 9192 (`security.protocol=SSL` and a client
  certificate a trusted CA issued), through `CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS` with the Google
  name as the TLS server name, as for SASL_SSL. Pods reach port 9192 of the same names.
- The client's Kafka principal is its certificate's subject, as Java writes it (RFC 2253, such as
  `CN=app,OU=marketing,O=company,C=US`), mapped by `ssl_principal_mapping_rules`: Kafka's
  `ssl.principal.mapping.rules` (`DEFAULT` and `RULE:pattern/replacement/[LU]`). Google's example
  `RULE:^.*[Cc][Nn]=([a-zA-Z0-9.-]*).*$/$1/L,DEFAULT` makes it the CN in lowercase. The patterns are
  Go's regular expressions: a rule cannot use Java's lookaround or backreferences. A name that no
  rule maps is refused, and CloudBurrow's own broker users (its admin and the service agent) cannot
  be a certificate's principal.
- mTLS principals are authorized by Kafka ACLs only, not IAM, as on Google: an ACL entry names
  `User:` and the mapped name.
- Setting or changing the mapping rules restarts the brokers one at a time, as Google's static
  broker configuration does.

Google's refusals and their wording apply: a malformed rule, a rule list with a newline, a pool
name of the wrong form, more than 10 pools and a duplicate pool are `INVALID_ARGUMENT`
([troubleshoot-mTLS](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/troubleshooting/troubleshoot-mTLS)).
The trust store's refreshes write Google's messages to the instance's Cloud Logging when it is
served: `Managed Service for Apache Kafka updated the mTLS trust store`, `Added root CA certificate
to trust store.`, and `Managed Service for Apache Kafka failed to fetch certificates from CA pool
POOL. Error: ERR.` (their log name, `managedkafka.googleapis.com/mtls`, is UNVERIFIED, docs re-read 2026-12-02: <https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/troubleshooting/troubleshoot-mTLS>).

## Public clusters and the brokers' disk

Public clusters and the brokers' disk size are in Google's v1 REST discovery document, but not in
any published `google.cloud.managedkafka.v1` proto (googleapis, and
`cloud.google.com/go/managedkafka` v1.3.1, read 2026-12-02). So the JSON API serves them, for
gcloud, Terraform and `google.golang.org/api/managedkafka/v1`, and a gRPC client has no fields for
them, as on Google.

- `gcp_config.access_config.public_cluster_config.allowed_source_ip_ranges` (gcloud's
  `--public-cluster --allowed-source-ip-ranges=...`; `--no-public-cluster` clears it; Terraform's
  `public_cluster_config`): IPv4 CIDR ranges, each `/16` to `/32`, publicly routable and not
  overlapping, at most 500, and at least one. "Private IP ranges, such as 10.0.0.0/8 (RFC
  1918), are rejected" (networking-kafka, read 2026-12-02). The following ranges are refused,
  because VPC lists them as private or they are reserved:
  - RFC 1918;
  - `100.64.0.0/10`, `192.0.0.0/24`, `192.88.99.0/24`, `198.18.0.0/15` and `240.0.0.0/4`;
  - `0.0.0.0/8`, `127.0.0.0/8`, `169.254.0.0/16` and `224.0.0.0/4`.

  RFC 5737's documentation ranges are accepted, as Google's own examples use them (UNVERIFIED,
  docs re-read 2026-12-02). `public_cluster_details.external_ip_addresses` is the instance's bind
  address. `discovery_dns_records` are Google's: one record, holding the bootstrap address, for 29
  or fewer brokers, and one more for every further 30. The first is
  `discovery-1.CLUSTER.LOCATION.managedkafka.PROJECT.cloud.goog`, and the next `discovery-2...`
  (the further names are UNVERIFIED, docs re-read 2026-12-02: Google shows only the first).
  Cloud DNS answers them to the
  internet with the external address. The brokers' front applies the ranges: a client at a publicly routable
  address (an instance started with `--bind-address` and `--allow-remote`) gets in only to a public
  cluster whose ranges hold its address. Clients on the machine or on a private network are the
  private path, which works whatever the setting, as a VPC's clients reach Google's private
  endpoints. A change applies to new connections, as on Google.
- `broker_capacity_config.disk_size_gib` (gcloud's `--broker-disk`; Terraform's
  `broker_capacity_config`): at least 100 GiB for each vCPU of a broker and at most 32768 GiB. It
  cannot be lowered or removed once set. Without it, each broker has 100 GiB a vCPU, never
  lowered. `effective_capacity_config` (the broker count and each broker's disk) is in the
  `CLUSTER_VIEW_FULL` view. Each broker's log directory is an ext4 file system of that size (a
  sparse image on the cluster's node, which uses disk only for the blocks written), so Kafka's
  `DescribeLogDirs` reports it (`TestManagedKafkaPublicClusterAndDisk`). A broker whose disk fills
  stops, as Kafka does when its only log directory fails. Producers then see
  `NotEnoughReplicasException`, as in Google's
  [troubleshooting](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/troubleshooting/troubleshoot-clusters)
  (read 2026-12-02; re-read 2026-12-03: "brokers can't roll active segments or write new
  segments", the in-sync replicas drop, and "increase the broker disk size" is the fix). Until
  then Kubernetes starts the stopped broker again and again on its full disk (CrashLoopBackOff).
  A larger `disk_size_gib` grows every broker's file system in place and restarts at once each
  broker that is not ready or stopped in the last ten minutes (#2497), as Google says increasing
  the disk makes "the cluster operational". The machine's own disk must have the room: a broker's
  image can fill it first. Clusters made before round 5 keep their volumes.

  Each broker's image is on a loop device of the machine's (Docker's VM has few). Deleting a
  cluster detaches its disks, a busy one lazily; `up` removes the disks of brokers no cluster
  keeps (a deletion interrupted, an ephemeral run's clusters); and `cloudburrow delete` detaches
  every one of the instance's before its node goes (#2497).

  The cluster defaults are Google's: `min.insync.replicas=2` and `default.replication.factor=3`
  (create-topic, read 2026-12-02).

The rules' error wording is UNVERIFIED (docs re-read 2026-12-02:
<https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/brokers/configure-disk-size>).
The console's Create Kafka cluster and Edit cluster pages have Broker disk size and Enable public
access, and the cluster's page shows both.

## Customer-managed encryption keys

`gcp_config.kms_key` (gcloud's `--encryption-key`; Terraform's `gcp_config.kms_key`; the console's
Encryption, Cloud KMS key) takes a key of the instance's Cloud KMS (`--services kms`), as
[Google's guide](https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/encryption)
describes it:

- the key is in the cluster's region (`INVALID_ARGUMENT` otherwise) and cannot be changed;
- the project's service agent, `service-PROJECT_NUMBER@gcp-sa-managedkafka.iam.gserviceaccount.com`,
  needs `roles/cloudkms.cryptoKeyEncrypterDecrypter` on it. With `--iam-enforcement=on`, a create
  without it fails with Google's text, `Service agent ... has not been granted the required role
  cloudkms.cryptoKeyEncrypterDecrypter to encrypt data using the KMS key.`;
- the key is a key-encryption key: each start of the brokers wraps a new data key with the key's
  primary version, so a new primary version is used from the next restart, and while the primary
  version is disabled or destroyed, or the agent's role is revoked, broker restarts fail (a
  create, a resize's rolling restart, the instance's restart);
- the key is checked every 15 seconds. While its primary version cannot be used, publishing and
  delivery fail: the front answers every Produce and Fetch with `KAFKA_STORAGE_ERROR`, which
  Kafka clients retry. They resume once the key can be used again, sooner than Google's 12 hours
  (publishing) and 2 hours (delivery). A disabled version that is not the primary changes nothing.

The cluster's page shows the key, the version in use and whether the key can be used. The brokers'
volumes are not themselves encrypted with the data key, as Cloud SQL's are not.

## Schema registry

The schema registry (Google's `google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry`,
in Preview) is served on the same port, over gRPC and JSON (#2358 round 6). Its JSON API is the
Confluent Schema Registry REST API under a registry's name, so a Confluent-compatible serializer
uses the registry as Google's quickstart configures one, with `managedkafka.googleapis.com`
replaced by the local endpoint:

```
schema.registry.url=http://$CLOUDBURROW_MANAGEDKAFKA_ENDPOINT/v1/projects/PROJECT/locations/REGION/schemaRegistries/REGISTRY
bearer.auth.credentials.source=CUSTOM
```

What it does, as Google documents it:

- a registry's ID starts with a letter and has letters, digits and underscores (at most 63); it is
  created at once (not an operation) with its default context `.`;
- subjects hold versions of AVRO (the default) and PROTOBUF schemas, with references to other
  subjects' versions (a `.proto` import names the reference); JSON Schema is refused, as Google
  refuses it;
- registering a schema equal to one of the subject's versions answers that version's ID; a schema
  is parsed and checked first (an invalid Avro or `.proto` is `INVALID_ARGUMENT`);
- compatibility `BACKWARD` (the default), `BACKWARD_TRANSITIVE`, `FORWARD`,
  `FORWARD_TRANSITIVE`, `FULL`, `FULL_TRANSITIVE` and `NONE`, at the registry and per subject;
  Avro schemas are checked with Avro's schema resolution rules, Protocol Buffers with the
  wire-compatibility rules Confluent's registry applies (a field's number reused with another
  kind, a removed message, a field moved into a oneof, ...); `CheckCompatibility` answers the
  reasons with `verbose`;
- modes `READWRITE` (the default), `READONLY` (no new versions or configuration changes) and
  `IMPORT` (versions with their own IDs and version numbers, unchecked), at the registry and per
  subject;
- contexts: a subject in a context (`.../contexts/CONTEXT/subjects/S`, or `:.CONTEXT:S` as
  Confluent's clients name it) has the context's own schema IDs; a registry's subject listing
  names other contexts' subjects qualified;
- soft deletes, then hard (`permanent`) deletes, of versions and subjects; a version another
  schema references cannot be deleted;
- not supported, as Google documents: `DeleteSchemaMode` (`UNIMPLEMENTED`), `normalize` in a
  config, `READONLY_OVERRIDE`.

Registries are kept beside the clusters' state and survive restarts; `cloudburrow reset` deletes a
project's. They need no Kafka cluster: a serializer's records carry the schema ID in Confluent's
wire format, which any cluster stores as bytes.

## Not built yet

[gaps.md](gaps.md#managed-service-for-apache-kafka) lists what differs from Google. The
per-method status is in [coverage/managedkafka.md](coverage/managedkafka.md).
