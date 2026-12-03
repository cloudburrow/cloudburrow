package datamigration

import (
	"encoding/json"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// The fields Google's v1 reference (and gcloud database-migration, whose
// generated client is built from its discovery document) has and the
// newest published clouddmspb (v1.16.1) lacks: they are decoded from and
// written to JSON through overlay, and read here with str and boolOf.
// gcloud sends role on every profile, databaseVersionName on a cloudsql
// profile, and postgresHomogeneousConfig for --use-postgres-native.
//
// SslConfig.SslType's REQUIRED and NONE are added too, with Google's
// numbers (google/cloud/clouddms/v1/clouddms_resources.proto: REQUIRED = 3,
// NONE = 4).
var overlay = rest.MustOverlay("google.cloud.clouddms.v1", addFields)

func overlayField(name, json string, num int32, typ descriptorpb.FieldDescriptorProto_Type, msg string) *descriptorpb.FieldDescriptorProto {
	f := &descriptorpb.FieldDescriptorProto{Name: proto.String(name), JsonName: proto.String(json), Number: proto.Int32(num),
		Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: typ.Enum()}
	if msg != "" {
		f.TypeName = proto.String(msg)
	}
	return f
}

func repeated(f *descriptorpb.FieldDescriptorProto) *descriptorpb.FieldDescriptorProto {
	f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	return f
}

func enumField(name, json string, num int32, typ string) *descriptorpb.FieldDescriptorProto {
	f := overlayField(name, json, num, descriptorpb.FieldDescriptorProto_TYPE_ENUM, "")
	f.TypeName = proto.String(typ)
	return f
}

func enumOf(name string, values ...string) *descriptorpb.EnumDescriptorProto {
	e := &descriptorpb.EnumDescriptorProto{Name: proto.String(name)}
	for i, v := range values {
		e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(v), Number: proto.Int32(int32(i))})
	}
	return e
}

func addFields(f *descriptorpb.FileDescriptorProto) {
	const (
		tMsg  = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
		tStr  = descriptorpb.FieldDescriptorProto_TYPE_STRING
		tBool = descriptorpb.FieldDescriptorProto_TYPE_BOOL
		tI32  = descriptorpb.FieldDescriptorProto_TYPE_INT32
		tI64  = descriptorpb.FieldDescriptorProto_TYPE_INT64
		pkg   = ".google.cloud.clouddms.v1."
	)
	byName := map[string]*descriptorpb.DescriptorProto{}
	for _, m := range f.GetMessageType() {
		byName[m.GetName()] = m
	}
	add := func(msg string, fields ...*descriptorpb.FieldDescriptorProto) {
		m := byName[msg]
		if m == nil {
			return
		}
		have := map[string]bool{}
		for _, fd := range m.GetField() {
			have[fd.GetName()] = true
		}
		for _, fd := range fields {
			if !have[fd.GetName()] {
				m.Field = append(m.Field, fd)
			}
		}
	}
	if _, ok := byName["MigrationJob"]; ok {
		f.MessageType = append(f.MessageType,
			&descriptorpb.DescriptorProto{Name: proto.String("PostgresHomogeneousConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("is_native_logical", "isNativeLogical", 1, tBool, ""),
				overlayField("max_additional_subscriptions", "maxAdditionalSubscriptions", 2, tI32, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("MySqlHomogeneousConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("is_primary_destination", "isPrimaryDestination", 1, tBool, ""),
			}},
			// The objects a job migrates (#2257): objectsConfig's
			// sourceObjectsConfig, as gcloud's datamigration_v1 messages
			// and the REST reference have them.
			&descriptorpb.DescriptorProto{Name: proto.String("SourceObjectIdentifier"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("database", "database", 1, tStr, ""),
				overlayField("schema", "schema", 2, tStr, ""),
				overlayField("table", "table", 3, tStr, ""),
				enumField("type", "type", 4, pkg+"SourceObjectIdentifier.MigrationJobObjectType"),
			}, EnumType: []*descriptorpb.EnumDescriptorProto{enumOf("MigrationJobObjectType",
				"MIGRATION_JOB_OBJECT_TYPE_UNSPECIFIED", "DATABASE", "SCHEMA", "TABLE")}},
			&descriptorpb.DescriptorProto{Name: proto.String("SourceObjectConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("object_identifier", "objectIdentifier", 1, tMsg, pkg+"SourceObjectIdentifier"),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SourceObjectsConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				repeated(overlayField("excluded_object_configs", "excludedObjectConfigs", 1, tMsg, pkg+"SourceObjectConfig")),
				repeated(overlayField("object_configs", "objectConfigs", 2, tMsg, pkg+"SourceObjectConfig")),
				enumField("objects_selection_type", "objectsSelectionType", 3, pkg+"SourceObjectsConfig.ObjectsSelectionType"),
			}, EnumType: []*descriptorpb.EnumDescriptorProto{enumOf("ObjectsSelectionType",
				"OBJECTS_SELECTION_TYPE_UNSPECIFIED", "ALL_OBJECTS", "SPECIFIED_OBJECTS")}},
			&descriptorpb.DescriptorProto{Name: proto.String("MigrationJobObjectsConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("source_objects_config", "sourceObjectsConfig", 1, tMsg, pkg+"SourceObjectsConfig"),
			}},
			// A private connection's Private Service Connect interface
			// (#2257 round 6): pscInterfaceConfig.networkAttachment, and
			// gcloud's reserved public IP addresses (reservedPublicIpConfig,
			// refused), as the REST reference and the discovery document
			// have them (read 2026-12-02).
			&descriptorpb.DescriptorProto{Name: proto.String("PscInterfaceConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("network_attachment", "networkAttachment", 1, tStr, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("ReservedPublicIpConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("nat_ips_count", "natIpsCount", 1, tI32, ""),
				repeated(overlayField("egress_public_ips", "egressPublicIps", 2, tStr, "")),
			}})
		// SQL Server homogeneous migrations (#2257, sqlserver.go): the
		// connection profile's sqlserver and the job's
		// sqlserverHomogeneousMigrationJobConfig, as the REST reference and
		// gcloud's datamigration_v1 messages have them
		// (https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.connectionProfiles#sqlserverconnectionprofile
		// and .migrationJobs#sqlserverhomogeneousmigrationjobconfig, read
		// 2026-12-02).
		f.MessageType = append(f.MessageType,
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerBackups"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("gcs_bucket", "gcsBucket", 1, tStr, ""),
				overlayField("gcs_prefix", "gcsPrefix", 2, tStr, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerConnectionProfile"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("host", "host", 1, tStr, ""),
				overlayField("port", "port", 2, tI32, ""),
				overlayField("username", "username", 3, tStr, ""),
				overlayField("password", "password", 4, tStr, ""),
				overlayField("password_set", "passwordSet", 5, tBool, ""),
				overlayField("ssl", "ssl", 6, tMsg, pkg+"SslConfig"),
				overlayField("cloud_sql_id", "cloudSqlId", 7, tStr, ""),
				overlayField("backups", "backups", 8, tMsg, pkg+"SqlServerBackups"),
				overlayField("private_service_connect_connectivity", "privateServiceConnectConnectivity", 9, tMsg, pkg+"PrivateServiceConnectConnectivity"),
				overlayField("static_ip_connectivity", "staticIpConnectivity", 10, tMsg, pkg+"StaticIpConnectivity"),
				overlayField("private_connectivity", "privateConnectivity", 11, tMsg, pkg+"PrivateConnectivity"),
				overlayField("forward_ssh_connectivity", "forwardSshConnectivity", 12, tMsg, pkg+"ForwardSshTunnelConnectivity"),
				overlayField("database", "database", 13, tStr, ""),
				overlayField("cloud_sql_project_id", "cloudSqlProjectId", 14, tStr, ""),
				overlayField("dbm_port", "dbmPort", 15, tI32, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerEncryptionOptions"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("cert_path", "certPath", 1, tStr, ""),
				overlayField("pvk_path", "pvkPath", 2, tStr, ""),
				overlayField("pvk_password", "pvkPassword", 3, tStr, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerDatabaseBackup"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("database", "database", 1, tStr, ""),
				overlayField("encryption_options", "encryptionOptions", 2, tMsg, pkg+"SqlServerEncryptionOptions"),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerDagConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("source_ag", "sourceAg", 1, tStr, ""),
				overlayField("linked_server", "linkedServer", 2, tStr, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerHomogeneousMigrationJobConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("backup_file_pattern", "backupFilePattern", 1, tStr, ""),
				repeated(overlayField("database_backups", "databaseBackups", 2, tMsg, pkg+"SqlServerDatabaseBackup")),
				overlayField("use_diff_backup", "useDiffBackup", 3, tBool, ""),
				overlayField("promote_when_ready", "promoteWhenReady", 4, tBool, ""),
				overlayField("dag_config", "dagConfig", 5, tMsg, pkg+"SqlServerDagConfig"),
			}},
			// A heterogeneous SQL Server to PostgreSQL job's settings
			// (#2257 round 7; the REST reference, read 2026-12-02).
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerSourceConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("skip_full_dump", "skipFullDump", 1, tBool, ""),
				overlayField("cdc_start_position", "cdcStartPosition", 2, tStr, ""),
				overlayField("max_concurrent_cdc_connections", "maxConcurrentCdcConnections", 3, tI32, ""),
				overlayField("max_concurrent_full_dump_connections", "maxConcurrentFullDumpConnections", 4, tI32, ""),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("PostgresDestinationConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("max_concurrent_connections", "maxConcurrentConnections", 1, tI32, ""),
				overlayField("transaction_timeout", "transactionTimeout", 2, tMsg, ".google.protobuf.Duration"),
			}},
			&descriptorpb.DescriptorProto{Name: proto.String("SqlServerToPostgresConfig"), Field: []*descriptorpb.FieldDescriptorProto{
				overlayField("sqlserver_source_config", "sqlserverSourceConfig", 1, tMsg, pkg+"SqlServerSourceConfig"),
				overlayField("postgres_destination_config", "postgresDestinationConfig", 2, tMsg, pkg+"PostgresDestinationConfig"),
			}})
	}
	add("ConnectionProfile", overlayField("role", "role", 1001, tStr, ""),
		overlayField("sqlserver", "sqlserver", 1002, tMsg, pkg+"SqlServerConnectionProfile"),
		overlayField("satisfies_pzs", "satisfiesPzs", 1003, tBool, ""),
		overlayField("satisfies_pzi", "satisfiesPzi", 1004, tBool, ""))
	// "Output only. Reserved for future use." (the REST reference, read
	// 2026-12-02): never set here.
	add("MigrationJob", overlayField("satisfies_pzs", "satisfiesPzs", 1101, tBool, ""),
		overlayField("satisfies_pzi", "satisfiesPzi", 1102, tBool, ""))
	add("PrivateConnection", overlayField("psc_interface_config", "pscInterfaceConfig", 1001, tMsg, pkg+"PscInterfaceConfig"),
		overlayField("reserved_public_ip_config", "reservedPublicIpConfig", 1002, tMsg, pkg+"ReservedPublicIpConfig"),
		overlayField("satisfies_pzs", "satisfiesPzs", 1003, tBool, ""),
		overlayField("satisfies_pzi", "satisfiesPzi", 1004, tBool, ""))
	// Request fields Google's v1 has and clouddmspb v1.16.1 lacks, which
	// gcloud sends (its generated datamigration_v1 messages): resume's
	// skipValidation, promote's failback, restart's restartFailedObjects.
	add("ResumeMigrationJobRequest", overlayField("skip_validation", "skipValidation", 1001, tBool, ""))
	// "For PSC Interface only - get the tenant project before creating the
	// resource" (the discovery document's validateOnly, 2026-12-02).
	add("CreatePrivateConnectionRequest", overlayField("validate_only", "validateOnly", 1001, tBool, ""))
	add("PromoteMigrationJobRequest", overlayField("failback", "failback", 1001, tBool, ""),
		overlayField("objects_filter", "objectsFilter", 1002, tMsg, pkg+"MigrationJobObjectsConfig"))
	add("RestartMigrationJobRequest", overlayField("restart_failed_objects", "restartFailedObjects", 1001, tBool, ""),
		overlayField("objects_filter", "objectsFilter", 1002, tMsg, pkg+"MigrationJobObjectsConfig"))
	add("PostgreSqlConnectionProfile",
		overlayField("database", "database", 1001, tStr, ""),
		overlayField("alloydb_cluster_id", "alloydbClusterId", 1002, tStr, ""),
		overlayField("enable_iam_authentication", "enableIamAuthentication", 1003, tBool, ""),
		overlayField("private_connectivity", "privateConnectivity", 1004, tMsg, pkg+"PrivateConnectivity"),
		overlayField("forward_ssh_connectivity", "forwardSshConnectivity", 1005, tMsg, pkg+"ForwardSshTunnelConnectivity"))
	add("MySqlConnectionProfile",
		overlayField("private_connectivity", "privateConnectivity", 1001, tMsg, pkg+"PrivateConnectivity"),
		overlayField("private_service_connect_connectivity", "privateServiceConnectConnectivity", 1002, tMsg, pkg+"PrivateServiceConnectConnectivity"),
		overlayField("static_service_ip_connectivity", "staticServiceIpConnectivity", 1003, tMsg, pkg+"StaticServiceIpConnectivity"),
		overlayField("forward_ssh_connectivity", "forwardSshConnectivity", 1004, tMsg, pkg+"ForwardSshTunnelConnectivity"))
	// A Cloud SQL destination's data cache and Hyperdisk Balanced
	// provisioning (#2257 round 7), as the REST reference has them
	// ("Data cache is an optional feature available for Cloud SQL for
	// MySQL Enterprise Plus edition only"; "This field is only used for
	// hyperdisk-balanced disk types", read 2026-12-02): passed to the
	// Cloud SQL instance, whose API checks them.
	if _, ok := byName["CloudSqlSettings"]; ok {
		f.MessageType = append(f.MessageType, &descriptorpb.DescriptorProto{Name: proto.String("DataCacheConfig"),
			Field: []*descriptorpb.FieldDescriptorProto{overlayField("data_cache_enabled", "dataCacheEnabled", 1, tBool, "")}})
	}
	add("CloudSqlSettings", overlayField("database_version_name", "databaseVersionName", 1001, tStr, ""),
		overlayField("data_cache_config", "dataCacheConfig", 1002, tMsg, pkg+"DataCacheConfig"),
		overlayField("data_disk_provisioned_iops", "dataDiskProvisionedIops", 1003, tI64, ""),
		overlayField("data_disk_provisioned_throughput", "dataDiskProvisionedThroughput", 1004, tI64, ""))
	if cs := byName["CloudSqlSettings"]; cs != nil {
		for _, e := range cs.GetEnumType() {
			if e.GetName() != "SqlDataDiskType" {
				continue
			}
			have := map[string]bool{}
			for _, v := range e.GetValue() {
				have[v.GetName()] = true
			}
			// google/cloud/clouddms/v1/clouddms_resources.proto:
			// OBSOLETE_LOCAL_SSD = 3, HYPERDISK_BALANCED = 4.
			for _, v := range []struct {
				name string
				num  int32
			}{{"OBSOLETE_LOCAL_SSD", 3}, {"HYPERDISK_BALANCED", 4}} {
				if !have[v.name] {
					e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(v.name), Number: proto.Int32(v.num)})
				}
			}
		}
	}
	add("AlloyDbSettings", overlayField("database_version", "databaseVersion", 1001, tStr, ""))
	// The primary's network (#2257): PrimaryInstanceSettings'
	// instanceNetworkConfig, which gcloud's `connection-profiles create
	// alloydb` always sends (--enable-public-ip, --enable-outbound-public-ip,
	// --authorized-network-cidr-ranges), and clouddmspb v1.16.1 lacks
	// (https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.connectionProfiles#instancenetworkconfig,
	// read 2026-11-30).
	if adb := byName["AlloyDbSettings"]; adb != nil {
		for _, nt := range adb.GetNestedType() {
			if nt.GetName() != "PrimaryInstanceSettings" {
				continue
			}
			have := false
			for _, fd := range nt.GetField() {
				have = have || fd.GetName() == "instance_network_config"
			}
			if have {
				break
			}
			nt.NestedType = append(nt.NestedType, &descriptorpb.DescriptorProto{Name: proto.String("InstanceNetworkConfig"),
				Field: []*descriptorpb.FieldDescriptorProto{
					repeated(overlayField("authorized_external_networks", "authorizedExternalNetworks", 1, tMsg,
						pkg+"AlloyDbSettings.PrimaryInstanceSettings.InstanceNetworkConfig.AuthorizedNetwork")),
					overlayField("enable_public_ip", "enablePublicIp", 2, tBool, ""),
					overlayField("enable_outbound_public_ip", "enableOutboundPublicIp", 3, tBool, ""),
				},
				NestedType: []*descriptorpb.DescriptorProto{{Name: proto.String("AuthorizedNetwork"), Field: []*descriptorpb.FieldDescriptorProto{
					overlayField("cidr_range", "cidrRange", 1, tStr, ""),
				}}}})
			nt.Field = append(nt.Field, overlayField("instance_network_config", "instanceNetworkConfig", 1001, tMsg,
				pkg+"AlloyDbSettings.PrimaryInstanceSettings.InstanceNetworkConfig"))
		}
	}
	add("MigrationJob",
		overlayField("postgres_homogeneous_config", "postgresHomogeneousConfig", 1001, tMsg, pkg+"PostgresHomogeneousConfig"),
		overlayField("mysql_homogeneous_config", "mysqlHomogeneousConfig", 1002, tMsg, pkg+"MySqlHomogeneousConfig"),
		overlayField("dump_type", "dumpType", 1003, tStr, ""),
		overlayField("purpose", "purpose", 1004, tStr, ""),
		overlayField("objects_config", "objectsConfig", 1005, tMsg, pkg+"MigrationJobObjectsConfig"),
		overlayField("sqlserver_homogeneous_migration_job_config", "sqlserverHomogeneousMigrationJobConfig", 1006, tMsg,
			pkg+"SqlServerHomogeneousMigrationJobConfig"),
		overlayField("sqlserver_to_postgres_config", "sqlserverToPostgresConfig", 1007, tMsg, pkg+"SqlServerToPostgresConfig"))
	// MigrationJob.Phase's PREPARING_THE_DUMP (5) and READY_FOR_PROMOTE (6),
	// which a SQL Server migration enters once its databases' final log
	// backups are restored (#2257).
	if mj := byName["MigrationJob"]; mj != nil {
		for _, e := range mj.GetEnumType() {
			if e.GetName() != "Phase" {
				continue
			}
			have := map[string]bool{}
			for _, v := range e.GetValue() {
				have[v.GetName()] = true
			}
			for _, v := range []struct {
				name string
				num  int32
			}{{"PREPARING_THE_DUMP", 5}, {"READY_FOR_PROMOTE", 6}} {
				if !have[v.name] {
					e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(v.name), Number: proto.Int32(v.num)})
				}
			}
		}
	}
	// A conversion workspace's providers (#2257), DatabaseEngine
	// SQLSERVER (3) and DatabaseEntityView DATABASE_ENTITY_VIEW_FULL_COMPACT
	// (4, what gcloud's describe-entities sends), which Google's v1 has.
	add("ConversionWorkspace",
		enumField("destination_provider", "destinationProvider", 1001, pkg+"DatabaseProvider"),
		enumField("source_provider", "sourceProvider", 1002, pkg+"DatabaseProvider"))
	extra := map[string][2]any{"DatabaseEngine": {"SQLSERVER", int32(3)}, "DatabaseEntityView": {"DATABASE_ENTITY_VIEW_FULL_COMPACT", int32(fullCompactView)}}
	for _, e := range f.GetEnumType() {
		x, ok := extra[e.GetName()]
		if !ok {
			continue
		}
		have := false
		for _, v := range e.GetValue() {
			have = have || v.GetName() == x[0].(string)
		}
		if !have {
			e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(x[0].(string)), Number: proto.Int32(x[1].(int32))})
		}
	}
	if ssl := byName["SslConfig"]; ssl != nil {
		for _, e := range ssl.GetEnumType() {
			if e.GetName() != "SslType" {
				continue
			}
			have := map[string]bool{}
			for _, v := range e.GetValue() {
				have[v.GetName()] = true
			}
			for _, v := range []struct {
				name string
				num  int32
			}{{"REQUIRED", 3}, {"NONE", 4}} {
				if !have[v.name] {
					e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(v.name), Number: proto.Int32(v.num)})
				}
			}
		}
	}
}

// Overlay is the JSON API's overlay, for the console's pages.
func Overlay() *rest.Overlay { return overlay }

// str is an added string field of m, "" when unset.
func str(m proto.Message, field protoreflect.Name) string {
	if v, ok := overlay.Get(m, field); ok {
		return v.String()
	}
	return ""
}

// setStr sets an added string field of m.
func setStr(m proto.Message, field protoreflect.Name, v string) {
	val := protoreflect.Value{}
	if v != "" {
		val = protoreflect.ValueOfString(v)
	}
	_ = overlay.Set(m, field, val)
}

// has reports whether m sets an added field.
func has(m proto.Message, field protoreflect.Name) bool {
	_, ok := overlay.Get(m, field)
	return ok
}

// nestedBool is an added message field's bool field: postgresHomogeneous
// Config.isNativeLogical.
func nestedBool(m proto.Message, field, sub protoreflect.Name) bool {
	v, ok := overlay.Get(m, field)
	if !ok {
		return false
	}
	msg := v.Message()
	fd := msg.Descriptor().Fields().ByName(sub)
	return fd != nil && msg.Get(fd).Bool()
}

// nestedStr is an added message field's string field.
func nestedStr(m proto.Message, field, sub protoreflect.Name) string {
	v, ok := overlay.Get(m, field)
	if !ok {
		return ""
	}
	msg := v.Message()
	fd := msg.Descriptor().Fields().ByName(sub)
	if fd == nil {
		return ""
	}
	return msg.Get(fd).String()
}

// boolField is an added bool field of m.
func boolField(m proto.Message, field protoreflect.Name) bool {
	v, ok := overlay.Get(m, field)
	return ok && v.Bool()
}

// SSLRequired and SSLNone are SslConfig.SslType's REQUIRED and NONE, which
// clouddmspb v1.16.1 does not name.
const (
	SSLRequired = 3
	SSLNone     = 4
)

// CloudSQLVersionName is a Cloud SQL destination's database version:
// databaseVersionName, or the enum's name.
func CloudSQLVersionName(s *dmspb.CloudSqlSettings) string { return cloudSQLVersion(s) }

// SetCloudSQLVersionName sets databaseVersionName, which clouddmspb
// v1.16.1 does not have.
func SetCloudSQLVersionName(s *dmspb.CloudSqlSettings, v string) {
	setStr(s, "database_version_name", v)
}

// SetAlloyDBVersion sets an AlloyDB destination's databaseVersion.
func SetAlloyDBVersion(s *dmspb.AlloyDbSettings, v string) { setStr(s, "database_version", v) }

// NativeLogical reports whether a job migrates with PostgreSQL's native
// logical replication (postgresHomogeneousConfig.isNativeLogical).
func NativeLogical(j *dmspb.MigrationJob) bool { return nativeLogical(j) }

// SetNativeLogical sets postgresHomogeneousConfig.isNativeLogical.
func SetNativeLogical(j *dmspb.MigrationJob, on bool) error {
	b, err := overlay.Marshal(j)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	m["postgresHomogeneousConfig"] = map[string]any{"isNativeLogical": on}
	if b, err = json.Marshal(m); err != nil {
		return err
	}
	proto.Reset(j)
	return overlay.Unmarshal(b, j)
}

// enumField is an added enum field of m, 0 when unset.
func enumOfField(m proto.Message, field protoreflect.Name) protoreflect.EnumNumber {
	if v, ok := overlay.Get(m, field); ok {
		return v.Enum()
	}
	return 0
}

// setEnum sets an added enum field of m.
func setEnum(m proto.Message, field protoreflect.Name, n protoreflect.EnumNumber) {
	_ = overlay.Set(m, field, protoreflect.ValueOfEnum(n))
}

// int64Field is an added int64 field of m, 0 when unset.
func int64Field(m proto.Message, field protoreflect.Name) int64 {
	if v, ok := overlay.Get(m, field); ok {
		return v.Int()
	}
	return 0
}

// CloudSQLStorage is a Cloud SQL destination's data cache (nil when
// dataCacheConfig is unset) and Hyperdisk Balanced provisioning (#2257
// round 7), and its data disk type's name (HYPERDISK_BALANCED, which
// clouddmspb v1.16.1 does not name; "" when unset).
func CloudSQLStorage(s *dmspb.CloudSqlSettings) (dataCache *bool, iops, throughput int64, diskType string) {
	if has(s, "data_cache_config") {
		on := nestedBool(s, "data_cache_config", "data_cache_enabled")
		dataCache = &on
	}
	switch d := s.GetDataDiskType(); d {
	case dmspb.CloudSqlSettings_SQL_DATA_DISK_TYPE_UNSPECIFIED:
	case 3:
		diskType = "OBSOLETE_LOCAL_SSD"
	case 4:
		diskType = "HYPERDISK_BALANCED"
	default:
		diskType = d.String()
	}
	return dataCache, int64Field(s, "data_disk_provisioned_iops"), int64Field(s, "data_disk_provisioned_throughput"), diskType
}
