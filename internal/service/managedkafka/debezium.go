package managedkafka

// Google's PostgreSQL source connectors (#2358 round 4): Debezium's
// PostgresConnector (3.4.3.Final, Apache-2.0) on the workers, as Google
// documents the two:
//
//   - the Cloud SQL for PostgreSQL Source
//     (connect-cluster/create-cloud-sql-postgres-source-connector, read
//     2026-12-02) names the instance, PROJECT:REGION:INSTANCE, in
//     driver.cloudSqlInstance, with driver.enableIamAuth=true,
//     driver.ipTypes (PRIVATE, PSC or PUBLIC, in order) and
//     driver.sslmode=disable. Its configuration has no host, user or
//     password: the connector signs in as the Managed Kafka service agent's
//     IAM database user, service-NUMBER@gcp-sa-managedkafka.iam, through
//     Google's Cloud SQL socket factory, which the workers' image carries
//     beside Debezium's PostgreSQL driver. The workers add what Google's
//     add: the socket factory, the user and a host for the driver's URL,
//     which the socket factory ignores. The socket factory asks the Cloud
//     SQL Admin API at sqladmin.googleapis.com (the Google API relay) for
//     the instance's addresses and an ephemeral certificate, with the
//     service agent's token from the metadata server, and dials the
//     instance's connector on port 3307.
//   - the Generic PostgreSQL Source
//     (connect-cluster/create-generic-postgres-source-connector, read
//     2026-12-02) names database.hostname, database.user and
//     database.password, which takes "only secret paths": a
//     ${directory:/var/secrets:...} reference to a version the Connect
//     cluster mounts. A host that is the private IP of a Cloud SQL
//     instance on one of the Connect cluster's networks is that instance's
//     server, which the workers reach in the cluster, as Google's workers
//     reach a private IP of their VPC network; any other host is dialed as
//     written.
//
// Google documents no MySQL source for Managed Kafka Connect (the
// connectors overview, re-read 2026-12-02), so Debezium's MySqlConnector
// is a class the service does not run, INVALID_ARGUMENT, as any other.

import (
	"regexp"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Google's PostgreSQL source's settings the checks and the workers read.
const (
	pgCloudSQLInstance = "driver.cloudSqlInstance"
	pgSocketFactory    = "driver.socketFactory"
	// pgAdminServicePath is the socket factory's Cloud SQL Admin API
	// service path (ConnectionConfig's cloudSqlAdminServicePath; "" by
	// default, its methods' paths starting sql/v1beta4/).
	pgAdminServicePath = "driver.cloudSqlAdminServicePath"
	// relayConnectPrefix starts the path the workers' socket factory asks
	// the Admin API at: then PROJECT/LOCATION/CONNECT_CLUSTER/.
	relayConnectPrefix = "cloudburrow/connect/"
	// SocketFactoryClass is Google's Cloud SQL socket factory for
	// PostgreSQL's driver.
	SocketFactoryClass = "com.google.cloud.sql.postgres.SocketFactory"
)

// instanceConnRE is a Cloud SQL instance connection name.
var instanceConnRE = regexp.MustCompile(`^[^:\s]+(:[^:\s]+)?:[a-z0-9-]+:[a-z0-9-]+$`)

// secretRefRE is a configuration provider reference, ${provider:...}.
var secretRefRE = regexp.MustCompile(`^\$\{[A-Za-z0-9_.-]+:[^}]+\}$`)

// checkPostgres applies Google's guides to a PostgreSQL source.
// UNVERIFIED wording: Google publishes the properties, not its errors
// (docs re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-generic-postgres-source-connector).
func checkPostgres(c map[string]string) error {
	for _, k := range []string{"database.dbname", "topic.prefix"} {
		if strings.TrimSpace(c[k]) == "" {
			return apierror.InvalidArgument("connector.configs must set %s for %s", k, classPostgres)
		}
	}
	if inst, ok := c[pgCloudSQLInstance]; ok {
		if !instanceConnRE.MatchString(inst) {
			return apierror.InvalidArgument("connector.configs %s %q must be the instance's connection name, PROJECT_ID:REGION:INSTANCE_NAME", pgCloudSQLInstance, inst)
		}
	} else {
		for _, k := range []string{"database.hostname", "database.user"} {
			if strings.TrimSpace(c[k]) == "" {
				return apierror.InvalidArgument("connector.configs must set %s for %s", k, classPostgres)
			}
		}
	}
	// "Only secret paths are accepted ... Plaintext passwords are not
	// supported" (create-generic-postgres-source-connector).
	for _, k := range []string{"database.password", "database.sslpassword"} {
		if v, ok := c[k]; ok && !secretRefRE.MatchString(strings.TrimSpace(v)) {
			return apierror.InvalidArgument("connector.configs %s must be a secret path, such as ${directory:/var/secrets:PROJECT_ID-SECRET_NAME-SECRET_VERSION}: plaintext passwords are not supported", k)
		}
	}
	return nil
}

// postgresWorkerConfigs adds to a PostgreSQL source's configurations what
// the workers add: for the Cloud SQL source, the socket factory, the
// service agent's IAM database user and a host for the driver's URL; for
// a host that is a Cloud SQL instance's private IP on one of the Connect
// cluster's networks, that instance's server in the cluster.
func (s *Server) postgresWorkerConfigs(connectCluster string, out map[string]string) {
	if out["connector.class"] != classPostgres {
		return
	}
	if _, ok := out[pgCloudSQLInstance]; ok {
		if out[pgSocketFactory] == "" {
			out[pgSocketFactory] = SocketFactoryClass
		}
		if out["database.user"] == "" {
			project := ""
			if m := connectClusterRE.FindStringSubmatch(connectCluster); m != nil {
				project = m[1]
			}
			// Cloud SQL drops .gserviceaccount.com from a service
			// account's PostgreSQL user ("because of a length limit").
			out["database.user"] = strings.TrimSuffix(serviceAgent(project), ".gserviceaccount.com")
		}
		if out["database.hostname"] == "" {
			out["database.hostname"] = "localhost"
		}
		// The socket factory's Admin API path names the Connect cluster
		// (cloudSqlAdminServicePath), which the relay takes off and turns
		// into its networks (apirelay.go): connect.get answers a PRIVATE
		// address a worker reaches only on the instance's own network
		// (#2358 round 5).
		if m := connectClusterRE.FindStringSubmatch(connectCluster); m != nil && out[pgAdminServicePath] == "" {
			// The Java client's method paths start sql/v1beta4/ after its
			// service path ("" by default).
			out[pgAdminServicePath] = relayConnectPrefix + m[1] + "/" + m[2] + "/" + m[3] + "/"
		}
		return
	}
	if s.opts.SQLPrivateHosts == nil {
		return
	}
	host := strings.TrimSpace(out["database.hostname"])
	for _, network := range s.connectNetworks(connectCluster) {
		if h, ok := s.opts.SQLPrivateHosts(network)[host]; ok {
			out["database.hostname"] = h
			return
		}
	}
}

// connectNetworks are the VPC networks of a Connect cluster's primary
// subnets, projects/P/global/networks/N: Compute Engine's answer when it
// is served, or else the network named as the subnet (an auto mode
// network's subnets carry its name).
func (s *Server) connectNetworks(name string) []string {
	s.mu.Lock()
	r, ok := s.connect[name]
	var subnets []string
	if ok {
		for _, nc := range r.C.GetGcpConfig().GetAccessConfig().GetNetworkConfigs() {
			subnets = append(subnets, nc.GetPrimarySubnet())
		}
	}
	s.mu.Unlock()
	var out []string
	for _, sn := range subnets {
		m := subnetRE.FindStringSubmatch(sn)
		if m == nil {
			continue
		}
		network := "projects/" + m[1] + "/global/networks/" + m[3]
		if s.opts.Subnets != nil {
			if n, err := s.opts.Subnets(s.bg, sn); err == nil && strings.Contains(n, "projects/") {
				network = n[strings.Index(n, "projects/"):]
			}
		}
		out = append(out, network)
	}
	return out
}
