# Managed Service for Apache Kafka

`--services managedkafka` serves the Managed Service for Apache Kafka API
(`managedkafka.googleapis.com` v1) on `--port-managedkafka` (default `9078`), gRPC and JSON on one
port (#2358). Each cluster is three real Apache Kafka brokers: the official `apache/kafka` image
(4.1.1, Apache-2.0, pinned by digest in `dependencies.json`) in KRaft mode, run on the instance's
cluster. Clients reach the brokers at the address Google gives them, through a SASL_SSL front on
`--port-managedkafka-broker` (default `9092`). `env` exports:

| Variable | For |
|---|---|
| `CLOUDBURROW_MANAGEDKAFKA_ENDPOINT` | the client libraries' `WithEndpoint` (`http://` + it for REST) |
| `CLOUDSDK_API_ENDPOINT_OVERRIDES_MANAGEDKAFKA` | `gcloud managed-kafka` |
| `CLOUDBURROW_MANAGEDKAFKA_BROKERS` | the host address of the brokers' SASL_SSL front |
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
  (`INVALID_ARGUMENT` otherwise; the wording is UNVERIFIED, docs re-read 2026-12-01:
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
four brokers. A Connect cluster is one worker with the Connect cluster's memory, at least 1 GiB
and at most 1/16 of the machine's, and its vCPUs, at most half the machine's.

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
instance did not mint, or a name that is not the token's principal, is refused.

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
UNVERIFIED: Google documents none (docs re-read 2026-12-01:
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

The workers join the primary Kafka cluster as its service agent. They reach the instance's
Pub/Sub, Cloud Storage and BigQuery at Google's own names (`pubsub.googleapis.com`,
`storage.googleapis.com`, `bigquery.googleapis.com`), through a relay of the CLI that answers with
the instance's CA, and take tokens from the instance's metadata server, as Google's workers take
their service agent's. So a connector's configuration is the one you would write for Google:
`cps.project` and `cps.subscription`, `gcs.bucket.name` with `gcs.credentials.default=true`, and
so on. MirrorMaker 2 bootstrap servers that name a cluster of the instance are rewritten to its
brokers' in-cluster listener.

Google's required configurations are checked when a connector is created. A connector class
Google does not offer is `INVALID_ARGUMENT`. The PostgreSQL source (Debezium) answers
`UNIMPLEMENTED`: see [gaps.md](gaps.md#managed-service-for-apache-kafka).

`secret_paths` mounts Secret Manager versions (exact versions, as on Google) in the workers at
`/var/secrets/PROJECT-SECRET-VERSION`, for configurations such as `${file:...}`. The task restart
policy (`task_restart_policy`) restarts failed tasks with Google's exponential backoff, 60
seconds to 12 hours by default; `taskRetryDisabled` (gcloud's `--task-retry-disabled`) turns it off.

Operations survive a restart: a cluster or Connect cluster still `CREATING`, updating or deleting
when the instance stops finishes when it starts again.

## Not built yet

Customer-managed encryption keys (`gcpConfig.kmsKey`) and mTLS (`tlsConfig`) answer
`UNIMPLEMENTED`. [gaps.md](gaps.md#managed-service-for-apache-kafka) lists them with the other
gaps. The per-method status is in [coverage/managedkafka.md](coverage/managedkafka.md).
