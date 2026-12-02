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

Terraform's `google_managed_kafka_cluster` and `google_managed_kafka_topic` reach the API through
`cloudburrow terraform` (`managed_kafka_custom_endpoint`). In the console, Managed Service for
Apache Kafka is in the Integration services menu, beside Pub/Sub. Its Clusters page creates a
cluster. A cluster's page has these tabs:

- Configurations, with the bootstrap URL;
- Brokers;
- Topics, where you create, edit and delete topics;
- Consumer groups, where you set a partition's committed offset and delete a group.

## Clusters

Google's rules apply. A cluster needs at least 3 vCPUs and 3 GiB of memory, with 1 to 8 GiB per
vCPU. It takes 1 to 10 subnets, each in the cluster's region. When `compute` is served, each
subnet must exist. The rebalance mode defaults to `AUTO_REBALANCE_ON_SCALE_UP`.

A cluster is `CREATING` until its brokers serve, then `ACTIVE`. That takes about a minute on a
laptop; Google's clusters take 20 to 30 minutes. The first cluster also pulls the image. The
brokers are placed in the region's zones (`us-central1-a`, `-b` and `-c`), and `GetCluster` with
`view=CLUSTER_VIEW_FULL` lists them with their racks and the Kafka version.

The vCPUs and memory are recorded and checked, but they do not size the brokers. Every cluster is
three brokers of 768 MiB each (see [gaps.md](gaps.md#managed-service-for-apache-kafka)).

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

The principal needs `managedkafka.clusters.connect` on the cluster, as on Google. A token the
instance did not mint, or a name that is not the token's principal, is refused.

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

## Not built yet

Round 2 of #2358 covers:

- ACLs;
- Managed Kafka Connect;
- customer-managed encryption keys;
- mTLS;
- SASL/PLAIN with a service account key as the password;
- the bootstrap name resolving inside the instance's cluster.

Each answers `UNIMPLEMENTED`, or is refused with a message naming #2358.
[gaps.md](gaps.md#managed-service-for-apache-kafka) lists them. The per-method status is in
[coverage/managedkafka.md](coverage/managedkafka.md).
