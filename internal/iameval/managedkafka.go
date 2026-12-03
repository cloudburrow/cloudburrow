package iameval

import "fmt"

// ManagedKafka is Managed Service for Apache Kafka's table (#2358): its
// clients' connection to a cluster, managedkafka.clusters.connect, which
// roles/managedkafka.client grants on the project ("Authenticate to
// Managed Kafka", https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka,
// read 2026-12-01), which the front checks itself (Enforcer.Authorize);
// and, since round 6, each method of ManagedKafka, ManagedKafkaConnect and
// the schema registry (ManagedSchemaRegistry) with the permission
// "Managed Service for Apache Kafka roles and permissions" names for it
// (https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/access-control,
// read 2026-12-02): the resource's collection and the method's verb, the
// ACL entry methods managedkafka.acls.updateEntries, and the schema
// registry's own collections (contexts, schemas, subjects, versions,
// config, mode). Which permission each of the schema registry's methods
// needs is the page's list of permissions matched to the methods by
// name: UNVERIFIED, neither that page nor IAM's managedkafka roles and
// permissions reference maps methods to permissions (re-read 2026-12-03:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/access-control,
// https://docs.cloud.google.com/iam/docs/roles-permissions/managedkafka).
// Policies are the project's: none of the API's resources has its own.
// The denial's wording is Secret Manager's (UNVERIFIED: neither page
// gives Google's wording, re-read 2026-12-03).
var ManagedKafka = &Service{
	Name: "managedkafka.googleapis.com",
	Types: map[string]string{"clusters": "managedkafka.googleapis.com/Cluster", "topics": "managedkafka.googleapis.com/Topic",
		"consumerGroups": "managedkafka.googleapis.com/ConsumerGroup", "acls": "managedkafka.googleapis.com/Acl",
		"connectClusters": "managedkafka.googleapis.com/ConnectCluster", "connectors": "managedkafka.googleapis.com/Connector",
		"schemaRegistries": "managedkafka.googleapis.com/SchemaRegistry"},
	Methods: func() map[string]Method {
		m := sm(map[string][2]string{
			"ListClusters":        {"managedkafka.clusters.list", "parent"},
			"GetCluster":          {"managedkafka.clusters.get", "name"},
			"CreateCluster":       {"managedkafka.clusters.create", "parent"},
			"UpdateCluster":       {"managedkafka.clusters.update", "cluster.name"},
			"DeleteCluster":       {"managedkafka.clusters.delete", "name"},
			"ListTopics":          {"managedkafka.topics.list", "parent"},
			"GetTopic":            {"managedkafka.topics.get", "name"},
			"CreateTopic":         {"managedkafka.topics.create", "parent"},
			"UpdateTopic":         {"managedkafka.topics.update", "topic.name"},
			"DeleteTopic":         {"managedkafka.topics.delete", "name"},
			"ListConsumerGroups":  {"managedkafka.consumerGroups.list", "parent"},
			"GetConsumerGroup":    {"managedkafka.consumerGroups.get", "name"},
			"UpdateConsumerGroup": {"managedkafka.consumerGroups.update", "consumer_group.name"},
			"DeleteConsumerGroup": {"managedkafka.consumerGroups.delete", "name"},
			"ListAcls":            {"managedkafka.acls.list", "parent"},
			"GetAcl":              {"managedkafka.acls.get", "name"},
			"CreateAcl":           {"managedkafka.acls.create", "parent"},
			"UpdateAcl":           {"managedkafka.acls.update", "acl.name"},
			"DeleteAcl":           {"managedkafka.acls.delete", "name"},
			"AddAclEntry":         {"managedkafka.acls.updateEntries", "acl"},
			"RemoveAclEntry":      {"managedkafka.acls.updateEntries", "acl"},
		}, "/google.cloud.managedkafka.v1.ManagedKafka/")
		for k, v := range sm(map[string][2]string{
			"ListConnectClusters":  {"managedkafka.connectClusters.list", "parent"},
			"GetConnectCluster":    {"managedkafka.connectClusters.get", "name"},
			"CreateConnectCluster": {"managedkafka.connectClusters.create", "parent"},
			"UpdateConnectCluster": {"managedkafka.connectClusters.update", "connect_cluster.name"},
			"DeleteConnectCluster": {"managedkafka.connectClusters.delete", "name"},
			"ListConnectors":       {"managedkafka.connectors.list", "parent"},
			"GetConnector":         {"managedkafka.connectors.get", "name"},
			"CreateConnector":      {"managedkafka.connectors.create", "parent"},
			"UpdateConnector":      {"managedkafka.connectors.update", "connector.name"},
			"DeleteConnector":      {"managedkafka.connectors.delete", "name"},
			"PauseConnector":       {"managedkafka.connectors.pause", "name"},
			"ResumeConnector":      {"managedkafka.connectors.resume", "name"},
			"RestartConnector":     {"managedkafka.connectors.restart", "name"},
			"StopConnector":        {"managedkafka.connectors.stop", "name"},
		}, "/google.cloud.managedkafka.v1.ManagedKafkaConnect/") {
			m[k] = v
		}
		for k, v := range sm(map[string][2]string{
			"GetSchemaRegistry":      {"managedkafka.schemaRegistries.get", "name"},
			"ListSchemaRegistries":   {"managedkafka.schemaRegistries.list", "parent"},
			"CreateSchemaRegistry":   {"managedkafka.schemaRegistries.create", "parent"},
			"DeleteSchemaRegistry":   {"managedkafka.schemaRegistries.delete", "name"},
			"GetContext":             {"managedkafka.contexts.get", "name"},
			"ListContexts":           {"managedkafka.contexts.list", "parent"},
			"GetSchema":              {"managedkafka.schemas.get", "name"},
			"GetRawSchema":           {"managedkafka.schemas.get", "name"},
			"ListSchemaVersions":     {"managedkafka.schemas.listVersions", "parent"},
			"ListSchemaTypes":        {"managedkafka.schemas.listTypes", "parent"},
			"ListSubjects":           {"managedkafka.subjects.list", "parent"},
			"ListSubjectsBySchemaId": {"managedkafka.schemas.listSubjects", "parent"},
			"DeleteSubject":          {"managedkafka.subjects.delete", "name"},
			"LookupVersion":          {"managedkafka.subjects.lookup", "parent"},
			"GetVersion":             {"managedkafka.versions.get", "name"},
			"GetRawSchemaVersion":    {"managedkafka.versions.get", "name"},
			"ListVersions":           {"managedkafka.versions.list", "parent"},
			"CreateVersion":          {"managedkafka.versions.create", "parent"},
			"DeleteVersion":          {"managedkafka.versions.delete", "name"},
			"ListReferencedSchemas":  {"managedkafka.versions.referencedby", "parent"},
			"CheckCompatibility":     {"managedkafka.versions.checkCompatibility", "name"},
			"GetSchemaConfig":        {"managedkafka.config.get", "name"},
			"UpdateSchemaConfig":     {"managedkafka.config.update", "name"},
			"DeleteSchemaConfig":     {"managedkafka.config.delete", "name"},
			"GetSchemaMode":          {"managedkafka.mode.get", "name"},
			"UpdateSchemaMode":       {"managedkafka.mode.update", "name"},
			"DeleteSchemaMode":       {"managedkafka.mode.delete", "name"},
		}, "/google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry/") {
			m[k] = v
		}
		return m
	}(),
	Deny: func(permission, resource string) error {
		return grpcDenied(fmt.Sprintf("Permission '%s' denied for resource '%s' (or it may not exist).", permission, resource),
			permission, resource, true)
	},
}
