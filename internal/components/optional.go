package components

import (
	"encoding/base64"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/rediscmek"
	"github.com/cloudburrow/cloudburrow/internal/redistlsfront"
)

// Optional emulator components.
//
// Each wraps a Google-published emulator rather than reimplementing a database
// (ADR-0005). Bigtable and Spanner are in-memory by design, which is why
// neither is given a volume: provisioning one would imply durability they do
// not have. Datastore's emulator stores to disk, so in persistent mode it is
// given one (#307); Firestore's is in-memory too, but exports and imports its
// documents, which its front does on a volume in persistent mode (#1615).
const (
	// SpannerImage is Google's Spanner emulator, pinned by digest. Unlike the
	// others it ships as its own image rather than inside the Cloud SDK.
	SpannerImage = "gcr.io/cloud-spanner-emulator/emulator@sha256:c6f3402f2599684f295a0fdefb6fbbbfb18a0e43e309ff5456ccb452a4570a79"

	FirestorePort = 8080
	// FirestoreMongoDBPort is Firestore with MongoDB compatibility's wire
	// protocol (#1703), which the Firestore pod's call front serves.
	FirestoreMongoDBPort = 27017
	DatastorePort        = 8081
	BigtablePort         = 8086
	// BigtableEmulatorPort is the Bigtable emulator's own port, on its
	// pod's loopback alone: its front serves BigtablePort (#1206).
	BigtableEmulatorPort = 8096
	// SpannerPort is the gRPC port the official clients use. SpannerRESTPort
	// is the emulator's REST API (instance and database admin among it),
	// which the Terraform provider uses (#1331); the call front serves both.
	SpannerPort     = 9010
	SpannerRESTPort = 9020

	// The emulators' own ports behind their call fronts
	// (internal/callfront, #1288), on their pods' loopback alone: the
	// fronts serve FirestorePort, DatastorePort and SpannerPort.
	FirestoreEmulatorPort = 8090
	DatastoreEmulatorPort = 8091
	SpannerEmulatorPort   = 9011
	// SpannerEmulatorRESTPort is the emulator's own REST port, behind the
	// front's SpannerRESTPort.
	SpannerEmulatorRESTPort = 9021

	// CloudSQLImage is PostgreSQL 17.11, pinned by digest.
	//
	// Not a Google-published component, and the only backend here that is
	// not. Google publishes no Cloud SQL emulator — the sole Cloud SQL tool
	// they ship is the Auth Proxy, which connects to a real instance in GCP —
	// so there is nothing of theirs to reuse. What runs is the database Cloud
	// SQL runs underneath. See #121 and docs/cloudsql.md.
	CloudSQLImage = "postgres:17-alpine@sha256:b0f9560a2de083e2cc7382e75f808c7381a32852a7ec49117deedb300e552b24"
	CloudSQLPort  = 5432

	// The BigQuery emulator's image is not pulled (#1061): `up` builds it
	// from the patched goccy/bigquery-emulator v0.8.1 this CLI embeds
	// (internal/bigqueryimage), and LifecycleComponent.SetBigQueryImage
	// supplies its reference.
	//
	// Community, MIT-licensed, not Google's: Google publishes no BigQuery
	// emulator. It runs on ZetaSQL, so the SQL it accepts is GoogleSQL's, but
	// how much of BigQuery's behaviour it reproduces is only what the compat
	// suite shows (docs/compatibility.md).
	//
	// BigQueryPort is the REST API; BigQueryStoragePort the gRPC Storage
	// Read API. The REST port is the validating front's (#902); the
	// emulator's own REST port, BigQueryEmulatorPort, is its pod's alone.
	BigQueryPort         = 9050
	BigQueryStoragePort  = 9060
	BigQueryEmulatorPort = 9051
	// BigQueryEmulatorStoragePort is the emulator's own Storage Read
	// port, its pod's alone: the front serves BigQueryStoragePort (#1032).
	BigQueryEmulatorStoragePort = 9061
	// BigQueryStorageProxyPort is the front's Cloud Storage proxy on its
	// pod's loopback, which the emulator's own gs:// reads go through to
	// present the pod's credential (#3413): its pod's alone.
	BigQueryStorageProxyPort = 9052
	// BigQueryFrontStateDir is where the BigQuery front keeps its state,
	// on its emptyDir (#1115).
	BigQueryFrontStateDir = "/var/lib/bigquery-front"
	// BigQueryEngineLivenessPath is the BigQuery front's path that says
	// whether the emulator's engine works (#989), which the supervisor of
	// the emulator's process gets (#1091); it is
	// bigqueryfront.EngineLivenessPath, which a test holds it to.
	BigQueryEngineLivenessPath = "/cloudburrow/bigquery-engine-live"
	// BigQueryEntrypoint is where the locally built emulator image
	// (internal/bigqueryimage, #1061) puts the emulator, which the
	// supervisor runs (#1091); the image must keep it or change it here.
	BigQueryEntrypoint = "/bin/bigquery-emulator"

	// MemorystoreImage is Valkey 8.1.10 (valkey/valkey:8.1-alpine), pinned
	// by the index digest, which carries linux/amd64 and linux/arm64.
	//
	// Not Google-published: Google publishes no Memorystore emulator. Valkey
	// is the open-source, Redis-compatible server Memorystore for Valkey
	// runs, so what an application gets is a real RESP data plane — and none
	// of the Memorystore admin API. See #296 and docs/memorystore.md.
	MemorystoreImage = "valkey/valkey:8.1-alpine@sha256:081c2f5cb575efc901aa80ff9cdbd1ec6a301682fd35e1ebb4b0990a4a4a8507"
	MemorystorePort  = 6379

	// CloudSQLMySQLImage is MySQL 8.4.11 (mysql:8.4, the LTS line), pinned
	// by the index digest, which carries linux/amd64 and linux/arm64.
	//
	// Like CloudSQLImage, not Google-published and not an emulator: it is the
	// database Cloud SQL for MySQL runs. See #297 and docs/cloudsql.md.
	CloudSQLMySQLImage = "mysql:8.4@sha256:0744ee5ef89ce6ccfa13de3e579fe6b9e27f93dd70da9c06d2c908b1b193fb8d"
	CloudSQLMySQLPort  = 3306
)

// The servers of the other database versions an Admin API instance can
// be created with (#1381): each the official image of that major version,
// pinned by its index digest (linux/amd64 and linux/arm64), at the minor
// version Cloud SQL lists for it (docs.cloud.google.com/sql/docs/db-versions,
// 2026-10-16). Like CloudSQLImage, none is Google-published. A node pulls
// one only when an instance of its version is created.
//
// PostgreSQL 9.6 to 12 (#1462) are past their upstream end of life, as
// Cloud SQL's extended support says; each official image's last build,
// the final minor version, is what runs (12.22, 11.22, 10.23, 9.6.24),
// and each index still carries linux/amd64 and linux/arm64 (checked with
// docker buildx imagetools inspect, 2026-10-16). MySQL 5.6 and 5.7 have
// none to run: their official images are linux/amd64 only (5.7.44, last
// built 2023-12; 5.6.51, 2021-12), so an arm64 node cannot run them, and
// SQL Server's image (mcr.microsoft.com/mssql/server, not a Docker Hub
// official image) is linux/amd64 only as well.
const (
	CloudSQLPostgres96Image = "postgres:9.6-alpine@sha256:8342bcb43446694428ec6594e72e4299692854f0fc3aca090b0ab46f4c7f32a1" // 9.6.24
	CloudSQLPostgres10Image = "postgres:10-alpine@sha256:63cfb6eac6b362c7c994f22c3804c61b31898cf0cb52f8e7e86bd99a244f4366"  // 10.23
	CloudSQLPostgres11Image = "postgres:11-alpine@sha256:ea50b9fd617b66c9135816a4536cf6e0697d4eea7014a7194479c95f6edd5ef9"  // 11.22
	CloudSQLPostgres12Image = "postgres:12-alpine@sha256:7c8f4870583184ebadf7f17a6513620aac5f365a7938dc6a6911c1d5df2f481a"  // 12.22
	CloudSQLPostgres13Image = "postgres:13-alpine@sha256:fb9065b6e3e213bdc07edd372a5b2a26245840b7fb65d1fd8b6700106d51805c"  // 13.23
	CloudSQLPostgres14Image = "postgres:14-alpine@sha256:4ea9e5ed06591da7ea23eb65465e8d3187fe79f4d5ec3ae976d29a33b013e77a"  // 14.24
	CloudSQLPostgres15Image = "postgres:15-alpine@sha256:f7d23353e1b15400d22ebe31189f4d314b87a4c129cc400c8c2d8d4ca127bf81"  // 15.19
	CloudSQLPostgres16Image = "postgres:16-alpine@sha256:721873c34ceb9f8d8fc265984940dc982404c105f19ad51be9fdc5970a6080ea"  // 16.15
	CloudSQLPostgres18Image = "postgres:18-alpine@sha256:77f585114c32fbca283dc835b0596f4e52b51b4c6662d7810b2f4084f60a1873"  // 18.6
	CloudSQLMySQL80Image    = "mysql:8.0@sha256:7dcddc01f13bab2f15cde676d44d01f61fc9f99fe7785e86196dfc07d358ae2b"           // 8.0.46
)

// CloudSQLMySQL97Image is MYSQL_9_7's server (#2829): the official
// mysql:9.7.4, the minor version Cloud SQL lists for MySQL 9.7
// (docs.cloud.google.com/sql/docs/mysql/db-versions, re-read 2026-12-16),
// pinned by its index's digest, which carries linux/amd64 and linux/arm64
// (docker buildx imagetools inspect, 2026-12-16; built 2026-12-14).
const CloudSQLMySQL97Image = "mysql:9.7.4@sha256:2649e23cc0ddb47550b1d4159662390e43a2326a190ae40365479ef94bded9c0" // 9.7.4

// CloudSQLMySQL57Image is MYSQL_5_7's server (#1524): the official
// mysql:5.7, last built 2023-12 at 5.7.44, which is linux/amd64 only. It
// is pinned by its linux/amd64 manifest's digest, not the index's, so a
// linux/arm64 node that runs amd64 binaries through binfmt_misc (Rosetta
// or qemu-x86_64) pulls it too: measured 2026-11-18 on a kind node of
// Docker Desktop on Apple silicon, where the CRI pulled it by this digest
// and the pod served 5.7.44.
const CloudSQLMySQL57Image = "mysql:5.7@sha256:dab0a802b44617303694fb17d166501de279c3031ddeb28c56ecf7fcab5ef0da" // 5.7.44

// CloudSQLMySQL56Image is MYSQL_5_6's server (#1524): the official
// mysql:5.6, last built 2021-12 at 5.6.51, linux/amd64 only too, pinned
// by its linux/amd64 manifest's digest as MySQL 5.7's is
// (docker buildx imagetools inspect mysql:5.6, 2026-11-18).
const CloudSQLMySQL56Image = "mysql:5.6@sha256:897086d07d1efa876224b147397ea8d3147e61dd84dce963aace1d5e9dc2802d" // 5.6.51

// NodeImagePlatforms are the node images published for one platform
// only, by reference, with that platform (#2768): MySQL 5.7's and 5.6's
// servers and XtraBackup 2.4, each a single linux/amd64 manifest, which
// an arm64 node runs through binfmt_misc (LegacyUnrunnable checks it).
// `cloudburrow prefetch` stores each for that platform, on any host, and
// `up` imports it into a node for that platform: the nodes' own platform
// would find no image in it.
var NodeImagePlatforms = map[string]string{
	CloudSQLMySQL57Image: "linux/amd64",
	CloudSQLMySQL56Image: "linux/amd64",
	XtraBackup24Image:    "linux/amd64",
}

// cloudSQLMySQL57Command starts MySQL 5.7's and 5.6's entrypoint with a
// lower open-files limit: mysqld 5.7 sizes its tables from RLIMIT_NOFILE, and
// containerd's default of 2^30 made the server OOMKilled at its first
// start (measured 2026-11-18); 1048576 is Docker's own default.
var cloudSQLMySQL57Command = []string{"bash", "-c", `ulimit -n 1048576 && exec docker-entrypoint.sh "$@"`, "bash"}

// The Percona XtraBackup images a Cloud SQL for MySQL instance's physical
// external sync (#1570) runs as a Job, the official percona/percona-xtrabackup
// of the instance's major version, as Google's guide names them ("For MySQL
// 5.7, install Percona XtraBackup 2.4"; for 8.0, XtraBackup 8.0,
// docs.cloud.google.com/sql/docs/mysql/migrate-xtrabackup-physical-file,
// re-read 2026-11-23). 8.0's is pinned by the index digest, which carries
// linux/amd64 and linux/arm64 (docker buildx imagetools inspect,
// 2026-10-17): XtraBackup 8.0.35-36. 2.4's (#1524), XtraBackup 2.4.29, is a
// single linux/amd64 manifest, pinned by its digest (imagetools inspect,
// 2026-11-23), and runs where MYSQL_5_7's own image does: on a node that
// runs linux/amd64 binaries, natively or through binfmt_misc emulation. A
// node pulls one only when a physical sync runs. Google supports no
// physical migration of MySQL 5.6 or 8.4 ("MySQL 5.6 and 8.4 are not
// supported"), so neither has one.
const (
	XtraBackup80Image = "percona/percona-xtrabackup:8.0@sha256:368c3429c4ccddc46eb88e7f6afb0dd31db28e5611a053f4bb6401e4251a3319"
	XtraBackup24Image = "percona/percona-xtrabackup:2.4@sha256:11b92a7f7362379fc6b0de92382706153f2ac007ebf0d7ca25bac2c7303fdf10" // 2.4.29
)

// XtraBackupImage is the XtraBackup image for a MySQL databaseVersion, or
// "" for one Google supports no physical migration of.
func XtraBackupImage(version string) string {
	switch {
	case strings.HasPrefix(version, "MYSQL_8_0"):
		return XtraBackup80Image
	case version == "MYSQL_5_7":
		return XtraBackup24Image
	}
	return ""
}

// XtraBackupBackupImage is the XtraBackup image that takes a physical
// backup of a server of a MySQL databaseVersion without the clone plugin
// (#2667): XtraBackup 2.4 backs up MySQL 5.6 and 5.7 ("It can back up
// data from InnoDB, XtraDB, and MyISAM tables on MySQL 5.1, 5.5, 5.6 and
// 5.7 servers", docs.percona.com/percona-xtrabackup/2.4, read 2026-12-13).
// "" for any other version.
func XtraBackupBackupImage(version string) string {
	switch version {
	case "MYSQL_5_6", "MYSQL_5_7":
		return XtraBackup24Image
	}
	return ""
}

// CloudSQLVersionImages are the images of the Cloud SQL databaseVersion
// values a created instance can have, by that value.
var CloudSQLVersionImages = map[string]string{
	"POSTGRES_9_6": CloudSQLPostgres96Image,
	"POSTGRES_10":  CloudSQLPostgres10Image,
	"POSTGRES_11":  CloudSQLPostgres11Image,
	"POSTGRES_12":  CloudSQLPostgres12Image,
	"POSTGRES_13":  CloudSQLPostgres13Image,
	"POSTGRES_14":  CloudSQLPostgres14Image,
	"POSTGRES_15":  CloudSQLPostgres15Image,
	"POSTGRES_16":  CloudSQLPostgres16Image,
	"POSTGRES_17":  CloudSQLImage,
	"POSTGRES_18":  CloudSQLPostgres18Image,
	"MYSQL_5_6":    CloudSQLMySQL56Image,
	"MYSQL_5_7":    CloudSQLMySQL57Image,
	"MYSQL_8_0":    CloudSQLMySQL80Image,
	"MYSQL_8_4":    CloudSQLMySQLImage,
	"MYSQL_9_7":    CloudSQLMySQL97Image,
}

// OptionalBackend returns the backend for an opt-in service, and whether one
// exists.
func OptionalBackend(s config.Service, project string, persistent bool) (Backend, bool) {
	switch s {
	case config.ServiceFirestore:
		return firestoreBackend(persistent), true
	case config.ServiceDatastore:
		return datastoreBackend(project, persistent), true
	case config.ServiceBigtable:
		return bigtableBackend(project), true
	case config.ServiceSpanner:
		return spannerBackend(), true
	case config.ServiceCloudSQL:
		return cloudSQLBackend(persistent), true
	case config.ServiceBigQuery:
		return bigQueryBackend(project), true
	case config.ServiceMemorystore:
		return memorystoreBackend(persistent), true
	case config.ServiceCloudSQLMySQL:
		// The password is the instance's own; LifecycleComponent.Backends
		// supplies it. Without one the image refuses to initialise, which is
		// the right failure for a backend built without its credentials.
		return CloudSQLMySQLBackend(persistent, MySQLCredentials{}), true
	default:
		return Backend{}, false
	}
}

// OptionalPort returns the container port an opt-in service listens on.
func OptionalPort(s config.Service) int {
	switch s {
	case config.ServiceFirestore:
		return FirestorePort
	case config.ServiceDatastore:
		return DatastorePort
	case config.ServiceBigtable:
		return BigtablePort
	case config.ServiceSpanner:
		return SpannerPort
	case config.ServiceCloudSQL:
		return CloudSQLPort
	case config.ServiceBigQuery:
		return BigQueryPort
	case config.ServiceMemorystore:
		return MemorystorePort
	case config.ServiceCloudSQLMySQL:
		return CloudSQLMySQLPort
	default:
		return 0
	}
}

// callFront is the call front (internal/callfront, #1288) serving port for
// the emulator on upstream on the pod's loopback: it passes every call
// through unread and keeps its method, outcome and duration for the CLI's
// request metrics, request log and traces, so a pod's calls are seen as
// the host's are. Its image is the storage image, which
// LifecycleComponent.Backends sets.
// FrontStateDir is where the Spanner, Bigtable, Firestore and Datastore fronts keep
// their records and data copies (#1514), on an emptyDir of their pod
// limited to FrontStateSizeLimit: a restart of the front's container keeps
// them, and a restart of the pod loses them with the emulator's data.
const (
	FrontStateDir       = "/var/lib/cloudburrow-front"
	FrontStateSizeLimit = "1Gi"
)

// withState has the front keep its state in FrontStateDir.
func withState(f *Front) *Front {
	f.Args = append(f.Args, "--state-dir", FrontStateDir)
	f.StateDir, f.StateSizeLimit = FrontStateDir, FrontStateSizeLimit
	return f
}

// service is the Service's name, which pods dial the front by and its Host
// check passes (#1587).
func callFront(service string, port, upstream int) *Front {
	return &Front{
		Name:       "front",
		PullPolicy: "Never",
		Args: []string{"call-front", "--listen", fmt.Sprintf("0.0.0.0:%d", port),
			"--upstream", fmt.Sprintf("127.0.0.1:%d", upstream), "--service", service},
		UpstreamPort: upstream,
	}
}

// FirestoreDocumentsDir is where the Firestore front has the emulator
// export its documents, and imports them from (#1615): under the front's
// state directory, on the volume the emulator's container shares.
const FirestoreDocumentsDir = FrontStateDir + "/documents"

// FirestoreUser is the user both of the Firestore pod's containers run as:
// the storage image's, which the front runs as, so each can remove what
// the other wrote in the volume they share.
const FirestoreUser = 65532

// FirestoreExportInterval is how often the Firestore front exports the
// emulator's documents while calls write (#1615): the Datastore
// emulator's own save interval (#1611).
const FirestoreExportInterval = "30s"

const firestoreEmulator = "/google-cloud-sdk/platform/cloud-firestore-emulator"

// FirestoreHeapLog is the Firestore emulator JVM's collection log, which
// the front reads for its heap's use (#1969): firestoreadmin.HeapLogFile
// in the documents directory.
const FirestoreHeapLog = FirestoreDocumentsDir + "/emulator-gc.log"

// FirestoreRestartFile, followed by the pod's host name, in the documents
// directory, is the front's request for a restart of the emulator's JVM
// (#1969): firestoreadmin.RestartFile.
const FirestoreRestartFile = "restart-"

// firestoreBackend runs the Firestore emulator, its documents kept by the
// front (internal/firestoreadmin, documents.go, #1615): exported to the
// pod's shared volume every FirestoreExportInterval while calls write,
// and when the pod stops, and imported each time the emulator starts.
//
// The volume is a PersistentVolumeClaim in persistent mode, holding the
// front's Admin API state too, so documents, databases and backups
// survive `stop` and `up` together; an emptyDir in ephemeral mode, so they
// survive the emulator's exit (a full heap, #1611) and go with the pod.
//
// The JVM is started directly, as gcloud's wrapper and the emulator's
// script would, with SIGTERM ignored (a JVM keeps an inherited ignore),
// by a shell that waits on it: a stopping pod's SIGTERM, which reaches the
// front and the emulator together, and every process at once when the
// kind node stops, would otherwise end the emulator before the front's
// last export. The shell, given SIGTERM, waits for the front to write
// its StoppedFile, named for the pod (at most 10 seconds) and then kills the JVM; the JVM's own
// exit ends the shell with it, so the kubelet restarts the container as
// before.
//
// The front compacts the emulator's versions before they fill its heap
// (#1969, firestoreadmin/compact.go): the JVM logs its collections to the
// shared volume (FirestoreHeapLog), and the front, once it has exported
// the documents, asks for a restart by creating FirestoreRestartFile. A
// watcher in the shell then kills the JVM, marking the exit as planned,
// and removes the request; the shell starts another JVM in the same
// container, whose documents the front imports. Any other exit of the JVM
// still ends the container.
func firestoreBackend(persistent bool) Backend {
	stopped := FirestoreDocumentsDir + "/stopped-$HOSTNAME"
	restart := FirestoreDocumentsDir + "/" + FirestoreRestartFile + "$HOSTNAME"
	const pidFile, planned = "/tmp/emulator.pid", "/tmp/emulator.planned"
	script := `trap '' TERM; rm -f ` + restart + ` ` + planned + `; ` +
		`start() { java -Duser.language=en -Xlog:gc,gc+init:file=` + FirestoreHeapLog + `:uptime:filecount=2,filesize=4m ` +
		`-cp ` + firestoreEmulator + `/cloud-firestore-emulator.jar com.google.cloud.datastore.emulator.firestore.CloudFirestore start ` +
		fmt.Sprintf(`--host=127.0.0.1 --port=%d --database-mode=firestore-native --database-edition=enterprise & pid=$!; echo $pid > %s; }; start; `, FirestoreEmulatorPort, pidFile) +
		`(while :; do if [ -e ` + restart + ` ]; then touch ` + planned + `; kill -KILL "$(cat ` + pidFile + `)" 2>/dev/null; rm -f ` + restart + `; fi; sleep 0.2; done) & ` +
		`trap 'i=0; while [ ! -e ` + stopped + ` ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done; kill -KILL $pid 2>/dev/null; wait $pid; exit 0' TERM; ` +
		`while :; do wait $pid; rc=$?; if [ -e ` + planned + ` ]; then rm -f ` + planned + `; echo "restarting the emulator to compact its versions"; start; continue; fi; exit $rc; done`
	b := Backend{
		Name:      "firestore",
		Image:     PubSubImage, // the same digest-pinned Cloud SDK emulators image
		Port:      FirestorePort,
		Command:   []string{"sh", "-c", script},
		Env:       map[string]string{"HOME": "/tmp"},
		JVM:       true,
		RunAsUser: FirestoreUser,
		Front:     firestoreFront(),
		// Firestore with MongoDB compatibility (#1703), the front's own.
		ExtraPorts: []NamedPort{{Name: "mongodb", Port: FirestoreMongoDBPort}},
	}
	if persistent {
		b.Persistent, b.OwnsClaim = true, true
	} else {
		// The kind node's restart keeps the pod and its emptyDir: the
		// documents must not survive `stop` and `up` in ephemeral mode.
		b.Front.Args = append(b.Front.Args, "--firestore-documents-fresh")
	}
	return b
}

// firestoreFront is the call front, serving the Firestore Admin API itself
// (internal/firestoreadmin, #1331): the emulator serves the documents API
// alone; and PartitionQuery, which it does not serve (internal/queryfront,
// #1405).
func firestoreFront() *Front {
	f := callFront("firestore", FirestorePort, FirestoreEmulatorPort)
	f.Args = append(f.Args, "--firestore-admin", "--queries", "firestore",
		"--firestore-documents", FirestoreDocumentsDir, "--firestore-export-interval", FirestoreExportInterval,
		"--mongodb-listen", fmt.Sprintf("0.0.0.0:%d", FirestoreMongoDBPort))
	// The front serves the port itself; the emulator's container
	// declares a port nothing listens on, as the others' fronts do.
	f.Extra = []FrontPort{{Port: FirestoreMongoDBPort, Upstream: FirestoreMongoDBPort + 1}}
	withState(f)
	f.ShareState = true
	return f
}

// datastoreFront is the call front, answering RunAggregationQuery, which
// the emulator does not serve, from its RunQuery (internal/queryfront,
// #1405), and recording the named databases calls name, for a project's
// purge (internal/callfront, #1550).
func datastoreFront() *Front {
	f := callFront("datastore", DatastorePort, DatastoreEmulatorPort)
	f.Args = append(f.Args, "--queries", "datastore", "--datastore-databases")
	// The versions of the entities (#1967), on the front's emptyDir: a
	// restart of the front keeps them, a restart of the pod starts them
	// again (the log's generation marker tells it the entities it goes
	// with).
	withState(f)
	return f
}

// DatastoreLockFile is the file on persistent Datastore's volume whose lock
// the running emulator holds (#1307).
const DatastoreLockFile = "/data/datastore.lock"

// datastoreBackend runs the Datastore emulator.
//
// In persistent mode its on-disk store is on a volume (#307), and the
// emulator itself is the container's process: `gcloud beta emulators
// datastore start` and the cloud_datastore_emulator script both run the JVM
// as a child, so the SIGTERM a deleted pod gets never reached it, it never
// shut down cleanly, and an entity written shortly before was lost (measured
// in CI). The data directory is created as gcloud's own wrapper does, when it
// is empty, and the JVM is exec'd so it receives the signal.
//
// The emulator loads the store when it starts and saves it when it shuts
// down, and every 30 seconds while it has changes (a fixed delay of its
// own, measured #1611), so a JVM that exits on a full heap, saving
// nothing, loses only the writes since its last save. A deleted pod's
// replacement, which the ReplicaSet creates at
// once on the same volume, could start before the old pod's JVM had even
// been sent SIGTERM: it then loaded the store without the last writes, and
// served and later saved that (#1307, measured with the call front in the
// pod: the new JVM loaded at 26.69 s, the old one was signalled at 27.33 s
// and saved in 3 ms, and TestDatastoreSurvivesAPodRestart lost the entity
// in three runs of three). So the JVM holds an exclusive flock(1) on a file
// in the volume for as long as it runs, an inherited descriptor that exec
// keeps open, and the next pod's emulator waits for it: the old JVM's lock
// goes only when it has exited, after its save, or when it is killed. A
// ReadWriteOnce volume is on one node, so both pods share its kernel's locks.
//
// Ephemeral mode keeps the gcloud wrapper with --no-store-on-disk, because
// writing to a directory nothing preserves only slows startup.
//
// Both modes run as Firestore in Datastore mode (#371), which is what a
// Datastore database in Google Cloud is today, and which is strongly
// consistent. Without it the emulator defaults to --consistency=0.9: about
// one query in ten missed an entity written just before it (19 of 200,
// measured).
func datastoreBackend(project string, persistent bool) Backend {
	b := Backend{Name: "datastore", Image: PubSubImage, Port: DatastorePort,
		JVM: true, Front: datastoreFront()}
	if !persistent {
		b.Command = []string{"gcloud", "beta", "emulators", "datastore", "start",
			"--project=" + project,
			fmt.Sprintf("--host-port=127.0.0.1:%d", DatastoreEmulatorPort),
			"--no-store-on-disk", "--use-firestore-in-datastore-mode"}
		return b
	}
	const emu = "/google-cloud-sdk/platform/cloud-datastore-emulator"
	b.Command = []string{"sh", "-c", fmt.Sprintf(
		`exec 9>`+DatastoreLockFile+`; if ! flock -n 9; then echo "waiting for the previous emulator to save /data/datastore"; flock 9; fi; `+
			`d=/data/datastore; if [ -z "$(ls -A "$d" 2>/dev/null)" ]; then %s/cloud_datastore_emulator create --project_id=%s "$d"; fi; `+
			`exec java -cp %s/CloudDatastore.jar com.google.cloud.datastore.emulator.CloudDatastore start `+
			`--host=127.0.0.1 --port=%d --store_on_disk=true --allow_remote_shutdown --firestore_in_datastore_mode "$d"`,
		emu, project, emu, DatastoreEmulatorPort)}
	b.Persistent, b.MountPath, b.OwnsClaim = true, "/data", true
	return b
}

// bigtableEmulator is where the emulators image carries the Bigtable
// emulator: Google's emulators Dockerfile installs the bigtable component
// with the Datastore, Firestore and Pub/Sub emulators.
const bigtableEmulator = "/google-cloud-sdk/platform/bigtable-emulator/cbtemulator"

// bigtableBackend runs the emulator the image carries.
//
// It used to run `gcloud components install bigtable` first, believing the
// component absent from the image. It is not, so the install did nothing but
// fetch the component snapshot from dl.google.com on every start, and a
// restart with no DNS crashed gcloud and the emulator never listened (#611).
// The emulator is the container's command, with no install to fall back to:
// the image is pinned by digest, so the binary is either there on every
// start or on none, and a fallback that reached the network would break
// the promise `up --offline` makes (#604).
//
// The front (internal/bigtablefront, #1206) runs beside it in the pod, as
// `cloudburrow-storage bigtable-front` from the locally built storage image,
// whose reference LifecycleComponent.Backends sets. The emulator panics on
// every RPC it does not implement (backups, schema bundles, UndeleteTable,
// change streams), restarting the pod and losing every table; the front
// answers those UNIMPLEMENTED and forwards the rest. It serves the
// Service's port, so every client goes through it, and the emulator listens
// on BigtableEmulatorPort on the pod's loopback alone.
func bigtableBackend(project string) Backend {
	return Backend{
		Name:    "bigtable",
		Image:   PubSubImage,
		Command: []string{bigtableEmulator, "-host", "127.0.0.1", "-port", fmt.Sprint(BigtableEmulatorPort)},
		Port:    BigtablePort,
		Front: withState(&Front{
			Name:       "front",
			PullPolicy: "Never",
			Args: []string{"bigtable-front", "--listen", fmt.Sprintf("0.0.0.0:%d", BigtablePort),
				"--upstream", fmt.Sprintf("127.0.0.1:%d", BigtableEmulatorPort)},
			UpstreamPort: BigtableEmulatorPort,
		}),
	}
}

// spannerBackend runs the image's gateway on the pod's loopback, its gRPC
// port behind the call front (#1288). Its REST port is behind the same
// front (#1331), on a second Service port, so the calls the Terraform
// provider makes over REST are in the same call log as the clients' gRPC.
func spannerBackend() Backend {
	front := callFront("spanner", SpannerPort, SpannerEmulatorPort)
	front.Args = append(front.Args, "--rest-listen", fmt.Sprintf("0.0.0.0:%d", SpannerRESTPort),
		"--rest-upstream", fmt.Sprintf("127.0.0.1:%d", SpannerEmulatorRESTPort),
		"--spanner-instances")
	withState(front)
	front.Extra = []FrontPort{{Port: SpannerRESTPort, Upstream: SpannerEmulatorRESTPort}}
	return Backend{
		Name:  "spanner",
		Image: SpannerImage,
		Port:  SpannerPort,
		Command: []string{"./gateway_main", "--hostname", "127.0.0.1",
			"--grpc_port", fmt.Sprint(SpannerEmulatorPort), "--http_port", fmt.Sprint(SpannerEmulatorRESTPort)},
		ExtraPorts: []NamedPort{{Name: "rest", Port: SpannerRESTPort}},
		Front:      front,
	}
}

// bigQueryBackend runs the BigQuery emulator for the instance's project.
//
// The emulator serves exactly one project, the one it is started with: any
// other answers 404 "project ... is not found" (measured, #277). So it is
// given the instance's default project, and clients must use that project.
// It is in-memory — a restart loses every dataset, measured the same way — so
// it is given no volume, whatever the instance's mode.
//
// The validating front (internal/bigqueryfront, #861) runs beside it in the
// pod (#902), as `cloudburrow-storage bigquery-front` from the locally built
// storage image, whose reference LifecycleComponent.Backends sets. It serves
// the Service's REST port, so every client goes through it: the host's
// tunnel, and any pod that dials bigquery.<namespace>, with or without
// Cloud Run and without pods reaching the host (#575). The emulator's REST port moves to
// BigQueryEmulatorPort, which the Service does not publish. The front
// serves the Storage Read API's port (gRPC) too (#1032), and the emulator's
// moves to BigQueryEmulatorStoragePort, which the Service does not publish
// either.
func bigQueryBackend(project string) Backend {
	return Backend{
		Name: "bigquery",
		// Built locally and loaded into kind (#1061), never pulled; the
		// reference is LifecycleComponent.SetBigQueryImage's.
		PullPolicy: "Never",
		Port:       BigQueryPort,
		// The image's entrypoint, which the supervisor runs (#1091).
		Command: []string{BigQueryEntrypoint},
		// On the pod's loopback alone (#1114): its host defaults to
		// 0.0.0.0, and a pod that reached its ports at the pod's IP would
		// pass every check of the front's, the ones that keep a request
		// from crashing it among them.
		Args: []string{"--project=" + project, "--host=127.0.0.1",
			fmt.Sprintf("--port=%d", BigQueryEmulatorPort), fmt.Sprintf("--grpc-port=%d", BigQueryEmulatorStoragePort)},
		ExtraPorts: []NamedPort{{Name: "storage-read", Port: BigQueryStoragePort}},
		Front: &Front{
			Name:       "front",
			PullPolicy: "Never",
			Args: []string{"bigquery-front", "--listen", fmt.Sprintf("0.0.0.0:%d", BigQueryPort),
				"--upstream", fmt.Sprintf("127.0.0.1:%d", BigQueryEmulatorPort),
				"--storage-read-listen", fmt.Sprintf("0.0.0.0:%d", BigQueryStoragePort),
				"--storage-read-upstream", fmt.Sprintf("127.0.0.1:%d", BigQueryEmulatorStoragePort),
				"--state-dir", BigQueryFrontStateDir},
			UpstreamPort: BigQueryEmulatorPort,
			// The Storage Write API's streams, the rows they hold, and the
			// functions the front knows of are kept here (#1115): a
			// restart of the front's container keeps them, a restart of
			// the pod loses them with the emulator's tables, as Pub/Sub's
			// front state (#898).
			StateDir: BigQueryFrontStateDir,
			Extra:    []FrontPort{{Port: BigQueryStoragePort, Upstream: BigQueryEmulatorStoragePort}},
			// The front fails it once the emulator's SQL engine has
			// failed for good (#989, bigqueryfront.EngineLivenessPath),
			// and the supervisor then restarts the emulator's process in
			// its container at once, with no Kubernetes back-off (#1091).
			BackendLivenessPath: BigQueryEngineLivenessPath,
			SuperviseBackend:    true,
		},
	}
}

// cloudSQLBackend runs PostgreSQL in the cluster.
//
// Every TCP sign-in is checked by password, as Cloud SQL checks it (#2208,
// pgauth.go): the image initialises the data directory with trust, and
// pgStartCommand then holds every host line of pg_hba.conf to the
// password, leaving only the socket in the pod trusted. The application's
// user and CloudBurrow's management role get their passwords from
// WithPostgresAuth.
//
// Unlike the emulators beside it this is a real database, so it is given a
// volume when the instance is persistent and keeps its data across a restart.
func cloudSQLBackend(persistent bool) Backend {
	return Backend{
		Name:  "cloudsql",
		Image: CloudSQLImage,
		Port:  CloudSQLPort,
		// The entrypoint's own pg_hba.conf, which pgStartCommand rewrites.
		Command: pgStartCommand,
		Env: map[string]string{
			// Initialised with no password, which WithPostgresAuth then
			// sets; pg_hba.conf asks for it (pgauth.go).
			"POSTGRES_HOST_AUTH_METHOD": "trust",
			"POSTGRES_USER":             CloudSQLUser,
			"POSTGRES_DB":               CloudSQLDatabase,
			// The image refuses to initialise into a non-empty mount, which a
			// PVC's lost+found makes it. A subdirectory avoids that.
			"PGDATA": "/var/lib/postgresql/data/pgdata",
		},
		// pg_stat_statements preloaded, as Cloud SQL has it (CREATE
		// EXTENSION pg_stat_statements needs no flag there): Query insights
		// reads it (#2141).
		Args:       []string{"postgres", "-c", pgPreload},
		Persistent: persistent,
		MountPath:  "/var/lib/postgresql/data",
		OwnsClaim:  persistent,
	}
}

// pgPreload is the PostgreSQL servers' shared_preload_libraries.
const pgPreload = "shared_preload_libraries=pg_stat_statements"

// memorystoreBackend runs Valkey in the cluster.
//
// No password, for the reason Cloud SQL has none: nothing in CloudBurrow
// authenticates a request, and the endpoint is bound to loopback on the host.
// Protected mode is off because it refuses every non-loopback client of a
// server with no password — which, inside a pod, is every client.
//
// Persistent mode keeps an append-only file on a volume, fsynced every
// second, which is Valkey's own recommended durability setting. Ephemeral
// mode writes nothing to disk at all: no RDB snapshots and no AOF, so a
// restart starts empty, which is what ephemeral means everywhere else.
func memorystoreBackend(persistent bool) Backend {
	// maxmemory is the instance's size, as Memorystore sizes one: 1 GB, the
	// smallest Basic tier instance, which the admin API reports as
	// memory_size_gb (#1302), with Memorystore's default eviction policy.
	return MemorystoreServer("memorystore", persistent, 1<<30, "", nil)
}

// MemorystoreServer is a Valkey server of the image and settings the
// instance `up` runs (memorystoreBackend), named name: the one `up` runs,
// and each instance the Memorystore admin API's CreateInstance makes
// (#1302), with that instance's maxmemory in bytes, AUTH string (""
// for none) and further settings, by Valkey's names. It follows the
// instance's mode as the first does: an append-only file on a volume of
// its own when persistent, nothing on disk when ephemeral.
func MemorystoreServer(name string, persistent bool, maxmemory int64, password string, settings map[string]string) Backend {
	return MemorystoreServerOf(MemorystoreSettings{Name: name, Persistent: persistent, MaxMemory: maxmemory,
		Password: password, Settings: settings})
}

// MemorystoreSettings are what MemorystoreServerOf starts a server with.
type MemorystoreSettings struct {
	Name       string
	Persistent bool
	// MaxMemory is the server's maxmemory, in bytes.
	MaxMemory int64
	// Password is its AUTH string, "" for none.
	Password string
	// Settings are further server settings, by their own names.
	Settings map[string]string
	// Image is the server's image: "" is MemorystoreImage (Valkey,
	// REDIS_7_2), or one of the Redis images of an older Memorystore
	// version (#1386).
	Image string
	// RDBSeconds, above 0, is RDB persistence (#1384): a snapshot once that
	// many seconds have passed with a change, written again when the server
	// stops, in place of the append-only file. In persistent mode the
	// snapshot is on the server's volume, so its data comes back with it.
	RDBSeconds int
	// NoPersistence, without RDBSeconds, is a created Memorystore for
	// Redis instance's persistence_config DISABLED (#1911): even in
	// persistent mode the server writes neither an append-only file nor a
	// snapshot, and the files a previous run left on its volume are
	// removed before it starts, so a restart of the server starts it
	// empty, as Memorystore documents of an instance without persistence.
	NoPersistence bool
	// ReplicaOf, host:port, starts the server as a replica of it
	// (--replicaof): a Memorystore Standard tier node (#1412).
	ReplicaOf string
	// TLSCert, TLSKey and TLSCA, PEM, are in-transit encryption (#1413):
	// the server serves TLS only, on MemorystoreTLSPort, with this
	// certificate, and replicates over TLS trusting the CA. "" for none.
	TLSCert, TLSKey, TLSCA string
	// TLSPort is the port the server serves TLS on: 0 is
	// MemorystoreTLSPort. A Redis Cluster node serves its own (#1549).
	TLSPort int
	// Dir, in persistent mode, is the server's data directory on its
	// volume in place of /data itself, made before the server starts: a
	// Redis Cluster or Valkey node's, one per formation (#1557), so a node
	// never loads files a previous formation left. When Settings has
	// appendonly, it is the node's persistence and the mode's own
	// append-only file is not added.
	Dir string
	// PodAndLoopback6 binds the server to its pod's address and to ::1
	// only, not to 127.0.0.1 (#1614): a host tunnel (kubectl port-forward)
	// then reaches it over IPv6, as the kubelet's port forwarding dials
	// localhost over IPv4 first and over IPv6 when nothing listens there,
	// while pods reach it over IPv4; a Redis Cluster node announces a
	// client address per family (cluster-announce-client-ipv4, -ipv6), so
	// host clients and in-cluster clients are each given one they reach.
	PodAndLoopback6 bool

	// TLSFront, with TLSCert, serves in-transit encryption from a front
	// of its own (internal/redistlsfront, #1768), for a Redis before 6.0,
	// which has no TLS: the server listens on the pod's loopback, and the
	// front, from FrontImage, serves TLS on TLSPort and relays
	// replication to the nodes of Instance, in Namespace, over TLS.
	TLSFront bool
	// FrontImage, Instance and Namespace are TLSFront's image, the
	// instance's server name and its Services' namespace.
	FrontImage, Instance, Namespace string

	// CMEK, when set, is a customer-managed key (#2113): the server's
	// persistence files are kept sealed with the instance's data key
	// (internal/rediscmek), never in the clear on a disk.
	CMEK *MemorystoreCMEK
}

// MemorystoreCMEK is a Memorystore server's customer-managed key: Key, the
// CryptoKey that wrapped the data key Wrapped, which the server's pod asks
// the Cloud KMS at KMS (host:port, gRPC) to unwrap; the keeper is
// cloudburrow-storage from Image.
type MemorystoreCMEK struct {
	Image, Key, KMS string
	Wrapped         []byte
}

// MemorystoreSealedDir is where a CMEK server's volume is mounted, for its
// sealed files (#2113): the server's own directory, /data, is in memory.
const MemorystoreSealedDir = "/sealed"

// memorystoreBindPodAndLoopback6 is the bind PodAndLoopback6 adds:
// hostname -i is the pod's address, from the hosts file the kubelet writes.
const memorystoreBindPodAndLoopback6 = ` --bind "$(hostname -i)" ::1`

// MemorystoreTLSPort is the port a Memorystore server with in-transit
// encryption serves TLS on, as Memorystore's does (#1413).
const MemorystoreTLSPort = 6378

// memorystoreTLSDir is where a server's TLS files are written in its
// container, from its environment, before it starts.
const memorystoreTLSDir = "/tmp/tls"

// MemorystoreTLSDir is where a Memorystore server's TLS files are in its
// pod, where a certificate rotation writes the next ones (#1918).
const MemorystoreTLSDir = memorystoreTLSDir

// Redis images of Memorystore's older versions (#1386), each the last
// release of its line, pinned by the index digest (linux/amd64 and
// linux/arm64 among others). Both are BSD-3-Clause, as every Redis before
// 7.4 is. Memorystore's REDIS_6_X is 6.2, and REDIS_7_0 is 7.0.
const (
	MemorystoreRedis62Image = "redis:6.2.24-alpine@sha256:b362b5dff9d14d961dc3352db4776aba6a8c53ca2661d7c74ad2c121f82cdaea"
	MemorystoreRedis70Image = "redis:7.0.15-alpine@sha256:c9d92d840fd011c908f040592857c724ae6d877f2aba5c40ad963276507386b2"
)

// Redis images of Memorystore's end-of-life versions (#1524), each the
// last release of its line the Docker official image built (3.2.12 in
// 2018, 4.0.14 in 2020, 5.0.14 in 2022; Memorystore runs 3.2.13, 4.0.14
// and 5.0.14), pinned by the index digest (linux/amd64 and linux/arm64
// among others), BSD-3-Clause.
const (
	MemorystoreRedis32Image = "redis:3.2.12-alpine@sha256:e9083e10f5f81d350a3f687d582aefd06e114890b03e7f08a447fa1a1f66d967"
	MemorystoreRedis40Image = "redis:4.0.14-alpine@sha256:aaf7c123077a5e45ab2328b5ef7e201b5720616efac498d55e65a7afbb96ae20"
	MemorystoreRedis50Image = "redis:5.0.14-alpine@sha256:1a3c609295332f1ce603948142a132656c92a08149d7096e203058533c415b8c"
)

// Images of each Memorystore for Redis line's previous maintenance release
// (#2446): the patch build before the line's image above, of the same
// major and minor version, so a resource on it has a newer release
// (availableMaintenanceVersions) and a self-service update moves it onto
// the line's image, its data kept. Each is pinned by the index digest
// (linux/amd64 and linux/arm64 among others) and BSD-3-Clause:
// Redis 3.2.11, 4.0.13, 5.0.13, 6.2.23 and 7.0.14, and Valkey 8.1.9 for
// REDIS_7_2 and a Redis cluster's nodes (MemorystoreImage, Valkey 8.1.10,
// being the newer).
const (
	MemorystoreRedis32PreviousImage  = "redis:3.2.11-alpine@sha256:ebf1948b84dcaaa0f8a2849cce6f2548edb8862e2829e3e7d9e4cd5a324fb3b7"
	MemorystoreRedis40PreviousImage  = "redis:4.0.13-alpine@sha256:2d82b0968340166dfbe2bd80c47520c3e13216d5658be972254623adbfa5bdcb"
	MemorystoreRedis50PreviousImage  = "redis:5.0.13-alpine@sha256:fea243676a4d2d67f5990ddcbd4a56db9423b7f25e55758491e39988efc1cfbe"
	MemorystoreRedis62PreviousImage  = "redis:6.2.23-alpine@sha256:ec5e187c913d422cdf60f4216a5fdfb95246792c6de6fe21ff5bed75cbfc8c23"
	MemorystoreRedis70PreviousImage  = "redis:7.0.14-alpine@sha256:45de526e9fbc1a4b183957ab93a448294181fae10ced9184fc6efe9956ca0ccc"
	MemorystoreValkey81PreviousImage = "valkey/valkey:8.1.9-alpine@sha256:4934d214fd7e091d4ee77b398945b3fd62c6dd0ac71d8b79e2e3cbad8364f3b1"
)

// Images of Memorystore for Valkey's other engine lines' previous
// maintenance release (#2458), likewise the patch build before the line's
// image, pinned by the index digest (linux/amd64 and linux/arm64 among
// others) and BSD-3-Clause: Valkey 7.2.13 (VALKEY_7_2, whose newer is
// 7.2.14), 9.0.5 (VALKEY_9_0, 9.0.6) and 9.1.3 (VALKEY_9_1, 9.1.4).
// VALKEY_8_0's is MemorystoreValkey81PreviousImage.
const (
	MemorystoreValkey72PreviousImage = "valkey/valkey:7.2.13-alpine@sha256:ac32d5e70f29e2be83384f5173180911b666c79a0e91ac0d074de5771638ed91"
	MemorystoreValkey90PreviousImage = "valkey/valkey:9.0.5-alpine@sha256:c65fca7f083aaba3c2cf79602e65d61c90906f664d54d6cc2420afdb17670071"
	MemorystoreValkey91PreviousImage = "valkey/valkey:9.1.3-alpine@sha256:bf09d58e96d6b4524a15396b65b242bbe18beebbcc15a04d8ee75ddac62fae0b"
)

// MemorystorePreviousImages are the previous maintenance releases' images
// (#2446, #2458), which `cloudburrow prefetch` keeps with memorystore
// enabled, so a self-service maintenance pulls nothing inside an egress
// block.
var MemorystorePreviousImages = []string{
	MemorystoreRedis32PreviousImage, MemorystoreRedis40PreviousImage, MemorystoreRedis50PreviousImage,
	MemorystoreRedis62PreviousImage, MemorystoreRedis70PreviousImage, MemorystoreValkey81PreviousImage,
	MemorystoreValkey72PreviousImage, MemorystoreValkey90PreviousImage, MemorystoreValkey91PreviousImage,
}

// memorystoreBeforeReplicaOf is whether image is a Redis before 5.0,
// which names replication SLAVEOF only.
func memorystoreBeforeReplicaOf(image string) bool {
	return strings.HasPrefix(image, "redis:3.") || strings.HasPrefix(image, "redis:4.")
}

// Valkey images of Memorystore for Valkey's other engine versions (#1557),
// each the latest release of its line, pinned by the index digest
// (linux/amd64 and linux/arm64 among others): VALKEY_7_2 is Valkey 7.2.14,
// VALKEY_9_0 is Valkey 9.0.6 and VALKEY_9_1, Google's default (#2019), is
// Valkey 9.1.4. MemorystoreImage is VALKEY_8_0's.
const (
	MemorystoreValkey72Image = "valkey/valkey:7.2-alpine@sha256:c6c2f0020be34bbf684a53a0ef716ab16ff70295186d4d9f2518435beb7afbff"
	MemorystoreValkey90Image = "valkey/valkey:9.0-alpine@sha256:187679e3bd4036959631e3f03983ab2ba503ab21e6fd0454d508e909db2ee989"
	MemorystoreValkey91Image = "valkey/valkey:9.1-alpine@sha256:56729e68bdda139cbd3f6a2538683dc3523325fc5711ea1a379938f1b37893f0"
)

// MemorystoreBinary is the prefix of image's server programs: "valkey"
// (valkey-server, valkey-cli, valkey-check-rdb) for the Valkey image, and
// "redis" for a Redis one.
func MemorystoreBinary(image string) string {
	if image == "" || strings.HasPrefix(image, "valkey/") {
		return "valkey"
	}
	return "redis"
}

// MemorystoreServerOf is MemorystoreServer with every setting, the image
// and RDB persistence among them.
func MemorystoreServerOf(o MemorystoreSettings) Backend {
	name, persistent, maxmemory, password, settings := o.Name, o.Persistent, o.MaxMemory, o.Password, o.Settings
	image := o.Image
	if image == "" {
		image = MemorystoreImage
	}
	args := []string{MemorystoreBinary(image) + "-server", "--protected-mode", "no", "--maxmemory", fmt.Sprint(maxmemory)}
	if maxmemory == 1<<30 {
		args[len(args)-1] = "1gb"
	}
	policy := "volatile-lru"
	if p, ok := settings["maxmemory-policy"]; ok {
		policy = p
	}
	args = append(args, "--maxmemory-policy", policy)
	keys := make([]string, 0, len(settings))
	for k := range settings {
		if k != "maxmemory-policy" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--"+k, settings[k])
	}
	if password != "" {
		args = append(args, "--requirepass", password)
	}
	if h, p, err := net.SplitHostPort(o.ReplicaOf); err == nil {
		flag := "--replicaof"
		if memorystoreBeforeReplicaOf(image) {
			flag = "--slaveof" // REPLICAOF is new in Redis 5.0
		}
		args = append(args, flag, h, p)
	}
	dir := ""
	if persistent && o.Dir != "" && strings.HasPrefix(o.Dir, "/data/") {
		dir = o.Dir
	}
	_, ownPersistence := settings["appendonly"]
	forget := false
	switch {
	case dir != "" && ownPersistence:
		args = append(args, "--dir", dir)
	case dir != "":
		args = append(args, "--dir", dir, "--appendonly", "yes", "--appendfsync", "everysec")
	case o.RDBSeconds > 0 && persistent:
		args = append(args, "--dir", "/data", "--appendonly", "no", "--save", fmt.Sprintf("%d 1", o.RDBSeconds))
	case o.RDBSeconds > 0:
		args = append(args, "--appendonly", "no", "--save", fmt.Sprintf("%d 1", o.RDBSeconds))
	case o.NoPersistence && persistent:
		// The volume still is the server's directory, so a snapshot or an
		// RDB persistence set later (CONFIG SET save) is written there.
		args = append(args, "--dir", "/data", "--save", "", "--appendonly", "no")
		forget = true
	case persistent:
		args = append(args, "--dir", "/data", "--appendonly", "yes", "--appendfsync", "everysec")
	default:
		args = append(args, "--save", "", "--appendonly", "no")
	}
	b := Backend{
		Name:       name,
		Image:      image,
		Port:       MemorystorePort,
		Args:       args,
		Persistent: persistent,
		MountPath:  "/data",
		OwnsClaim:  persistent,
	}
	if dir != "" && (o.TLSCert == "" || o.TLSFront) {
		// The directory is made, then the image's own entrypoint starts
		// the server as it always does, owning it.
		b.Args = append([]string{"sh", "-c", `set -e; mkdir -p "$0"; exec docker-entrypoint.sh "$@"`, dir}, args...)
	}
	if o.TLSCert != "" && o.TLSFront {
		// The server on the pod's loopback alone, the front serving TLS
		// and relaying replication (#1768).
		up := MemorystorePort
		b.Args = append(b.Args, "--port", fmt.Sprint(up), "--bind", "127.0.0.1")
		args := []string{"redis-tls-front", "--listen", fmt.Sprintf("0.0.0.0:%d", MemorystoreTLSPort),
			"--upstream", fmt.Sprintf("127.0.0.1:%d", up)}
		if o.Instance != "" {
			args = append(args, "--instance", o.Instance, "--namespace", o.Namespace)
		}
		b.Port = MemorystoreTLSPort
		b.Front = &Front{Name: "tls", Image: o.FrontImage, PullPolicy: "Never", Args: args, UpstreamPort: up,
			Env: map[string]string{redistlsfront.EnvCert: o.TLSCert, redistlsfront.EnvKey: o.TLSKey, redistlsfront.EnvCA: o.TLSCA}}
	} else if o.TLSCert != "" {
		// TLS only (--port 0), clients not asked for a certificate
		// (SERVER_AUTHENTICATION), replication over TLS. The files are
		// written from the environment, then the image's own entrypoint
		// starts the server as it always does.
		d := memorystoreTLSDir
		tlsPort := o.TLSPort
		if tlsPort == 0 {
			tlsPort = MemorystoreTLSPort
		}
		args = append(args, "--port", "0", "--tls-port", fmt.Sprint(tlsPort),
			"--tls-cert-file", d+"/server.crt", "--tls-key-file", d+"/server.key", "--tls-ca-cert-file", d+"/ca.crt",
			"--tls-auth-clients", "no", "--tls-replication", "yes")
		mk := ""
		if dir != "" {
			mk = `mkdir -p ` + dir + `; `
		}
		script := `set -e; ` + mk + `mkdir -p ` + d + `; printf '%s' "$MEMORYSTORE_TLS_CERT" > ` + d + `/server.crt; ` +
			`printf '%s' "$MEMORYSTORE_TLS_KEY" > ` + d + `/server.key; printf '%s' "$MEMORYSTORE_TLS_CA" > ` + d + `/ca.crt; ` +
			`chmod 0755 ` + d + `; chmod 0644 ` + d + `/*; exec docker-entrypoint.sh "$@"`
		b.Args = append([]string{"sh", "-c", script, "sh"}, args...)
		b.Port = tlsPort
		b.Env = map[string]string{"MEMORYSTORE_TLS_CERT": o.TLSCert, "MEMORYSTORE_TLS_KEY": o.TLSKey, "MEMORYSTORE_TLS_CA": o.TLSCA}
	}
	if forget {
		// Nodes do not load files made before persistence was disabled.
		const rm = `rm -rf /data/dump.rdb /data/appendonly.aof /data/appendonlydir; `
		if len(b.Args) > 2 && b.Args[0] == "sh" {
			b.Args = append([]string{}, b.Args...)
			b.Args[2] = rm + b.Args[2]
		} else {
			b.Args = append([]string{"sh", "-c", rm + `exec docker-entrypoint.sh "$@"`, "sh"}, b.Args...)
		}
	}
	if o.CMEK != nil {
		// The keeper unwraps the data key, opens the sealed files into the
		// memory directory, then runs the image's own entrypoint with the
		// server's arguments, as without it.
		args := []string{"memorystore-cmek", "--plain", "/data", "--sealed", MemorystoreSealedDir,
			"--key", o.CMEK.Key, "--kms", o.CMEK.KMS}
		if forget {
			args = append(args, "--forget")
		}
		b.Sealed = &Sealed{Image: o.CMEK.Image, PullPolicy: "Never", Dir: MemorystoreSealedDir, Args: args}
		b.Command = []string{"docker-entrypoint.sh"}
		env := map[string]string{rediscmek.EnvWrapped: base64.StdEncoding.EncodeToString(o.CMEK.Wrapped)}
		for k, v := range b.Env {
			env[k] = v
		}
		b.Env = env
	}
	if o.PodAndLoopback6 {
		if len(b.Args) > 2 && b.Args[0] == "sh" {
			b.Args = append([]string{}, b.Args...)
			b.Args[2] = strings.Replace(b.Args[2], `exec docker-entrypoint.sh "$@"`, `exec docker-entrypoint.sh "$@"`+memorystoreBindPodAndLoopback6, 1)
		} else {
			b.Args = append([]string{"sh", "-c", `exec docker-entrypoint.sh "$@"` + memorystoreBindPodAndLoopback6, "sh"}, b.Args...)
		}
	}
	return b
}

// MemorystorePrimaryService is the Service of a Standard tier Memorystore
// instance (#1385), named name, selecting the pod of node, its primary's
// server: a failover applies it again with the new primary.
func MemorystorePrimaryService(name, node, namespace, instance string, port int) string {
	if port == 0 {
		port = MemorystorePort
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %q
    cloudburrow.dev/memorystore-primary: %s
spec:
  selector:
    app: %s
  ports:
    - name: api
      port: %d
      targetPort: %d
`, name, namespace, instance, node, node, port, port)
}

// MemorystoreRoleServices are a Memorystore for Valkey instance's
// Services in CLUSTER_DISABLED mode (#1614), base+"-primary" and
// base+"-reader", selecting its pods by the role label each node's pod
// carries (MemorystoreRoleLabel: primary or replica), on the port each
// pod names portName: every node serves on a port of its own.
func MemorystoreRoleServices(base, namespace, instance, portName string, port int) string {
	var sb strings.Builder
	for i, ep := range [][2]string{{"primary", "primary"}, {"reader", "replica"}} {
		if i > 0 {
			sb.WriteString("---\n")
		}
		fmt.Fprintf(&sb, `apiVersion: v1
kind: Service
metadata:
  name: %s-%s
  namespace: %s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %q
spec:
  selector:
    %s: %s
    %s: %s
  ports:
    - name: api
      port: %d
      targetPort: %s
`, base, ep[0], namespace, instance, MemorystoreOfLabel, base, MemorystoreRoleLabel, ep[1], port, portName)
	}
	return sb.String()
}

// MemorystoreOfLabel names the instance a Memorystore for Valkey node's
// pod is of, and MemorystoreRoleLabel its role, primary or replica
// (#1614): the role Services select by both.
const (
	MemorystoreOfLabel   = "cloudburrow.dev/memorystore-of"
	MemorystoreRoleLabel = "cloudburrow.dev/memorystore-role"
)

// MySQLCredentials are an instance's generated MySQL passwords.
type MySQLCredentials struct {
	Password     string `json:"password"`
	RootPassword string `json:"rootPassword"`
}

// CloudSQLMySQLBackend runs MySQL in the cluster.
//
// Unlike PostgreSQL's it has a password: the MySQL image has no trust mode,
// and an empty root password is a switch (MYSQL_ALLOW_EMPTY_PASSWORD) whose
// name tells a reader something is wrong. The password is generated per
// instance and kept on the host, so it is local and stable across restarts
// — the data directory is initialised with it once.
//
// The application's user owns the default database. The root password is
// for CloudBurrow's reset, which drops every database the application made.
func CloudSQLMySQLBackend(persistent bool, creds MySQLCredentials) Backend {
	return Backend{
		Name:  "cloudsql-mysql",
		Image: CloudSQLMySQLImage,
		Port:  CloudSQLMySQLPort,
		Env: map[string]string{
			"MYSQL_DATABASE":      CloudSQLDatabase,
			"MYSQL_USER":          CloudSQLUser,
			"MYSQL_PASSWORD":      creds.Password,
			"MYSQL_ROOT_PASSWORD": creds.RootPassword,
		},
		Persistent: persistent,
		MountPath:  "/var/lib/mysql",
		OwnsClaim:  persistent,
		// The image refuses to initialise into a non-empty directory, which a
		// PVC's lost+found makes it; mysqld's --ignore-db-dir went in 8.0.
		Args: []string{"mysqld", "--datadir=/var/lib/mysql/data"},
	}
}

// The identity an application connects as, and the database it gets.
const (
	CloudSQLUser     = "cloudburrow"
	CloudSQLDatabase = "cloudburrow"
)

// SQLInstancePrefix starts the name of every Deployment, Service and
// volume of a Cloud SQL instance created through the Admin API (#1330).
// The prefix keeps them apart from the servers `up` runs.
const SQLInstancePrefix = "sqlinst-"

// SQLInstanceFlag is one database flag of a created instance.
type SQLInstanceFlag struct{ Name, Value string }

// legacyMySQLArgs are the options of a MYSQL_5_7 or MYSQL_5_6 server
// (#1524), which MySQL 8.0 has by default or sets with SET PERSIST, which
// 5.7 and 5.6 lack: the binary log (off by default before 8.0, and needing
// a server ID), in row format (5.6's default is STATEMENT), logging what
// a replica applies, and GTIDs, which every Cloud SQL for MySQL instance
// has and MySQL 5.6 can turn on only at startup. A replica's options
// follow, and its server ID wins.
var legacyMySQLArgs = []string{"--server-id=1", "--log-bin=mysql-bin", "--binlog-format=ROW", "--log-slave-updates=ON",
	"--gtid-mode=ON", "--enforce-gtid-consistency=ON"}

// mysqlRelayLogArgs are the relay log options of every MySQL server of a
// created instance (#2737), of every version: any of them replicates, or
// may come to (a read replica, a high-availability standby, a primary a
// switchover or demoteMaster makes a replica). The relay log's name is
// fixed: its default is the host's, a pod's, which changes at each
// restart, and a restarted replica whose applier metadata names a relay
// log its new index lacks starts with its replication threads stopped
// and no error in SHOW REPLICA STATUS ("Could not find target log file
// mentioned in applier metadata in the index file", MY-011059, in the
// error log only), where a Cloud SQL replica keeps replicating across a
// restart of itself or of its primary. relay_log_recovery makes the
// restart crash-safe, as MySQL's replication guide has it for a replica
// (its relay logs are discarded and fetched again from where the applier
// stopped), and recovers a replica made before #2737, whose metadata
// still names its old pod's relay log.
var mysqlRelayLogArgs = []string{"--relay-log=relay-bin", "--relay-log-recovery=ON"}

// CloudSQLInstanceBackend is a Cloud SQL instance created through the Admin
// API's instances.insert (#1330): the same image and the same settings as
// cloudSQLBackend or CloudSQLMySQLBackend, under its own name, with
// Cloud SQL's default user for the engine (postgres, or root with
// rootPassword) and its database flags passed to the server, as -c
// name=value to postgres and --name=value to mysqld, on the image of its
// databaseVersion, version (CloudSQLVersionImages).
func CloudSQLInstanceBackend(name, version string, persistent bool, rootPassword string, flags []SQLInstanceFlag) Backend {
	var b Backend
	mysql := strings.HasPrefix(version, "MYSQL_")
	if mysql {
		b = CloudSQLMySQLBackend(persistent, MySQLCredentials{RootPassword: rootPassword})
		b.Env = map[string]string{"MYSQL_ROOT_PASSWORD": rootPassword}
		if rootPassword == "" {
			// Cloud SQL's root of an instance created with no password.
			b.Env = map[string]string{"MYSQL_ALLOW_EMPTY_PASSWORD": "yes"}
		}
		b.Args = append([]string{}, b.Args...)
		if version == "MYSQL_5_7" || version == "MYSQL_5_6" {
			b.Args = append(b.Args, legacyMySQLArgs...)
		}
		b.Args = append(b.Args, mysqlRelayLogArgs...)
		if version == "MYSQL_8_0" {
			// "Cloud SQL for MySQL 8.0 uses mysql_native_password as the
			// default authentication plugin for new users instead of
			// caching_sha2_password" (#2208, docs.cloud.google.com/sql/docs/
			// mysql/features); the default_authentication_plugin flag,
			// after it, still wins. 8.4's default is caching_sha2_password,
			// as the image's is, and 5.7's and 5.6's mysql_native_password.
			b.Args = append(b.Args, "--default-authentication-plugin=mysql_native_password")
		}
		if version == "MYSQL_8_4" {
			// "Cloud SQL for MySQL 8.4 continues to support existing
			// accounts that use mysql_native_password ... they can
			// continue to connect after an instance is upgraded" (same
			// page): the plugin MySQL 8.4 leaves unloaded is loaded, so an
			// 8.0 instance's users, copied by a major version upgrade,
			// keep signing in. New users still get caching_sha2_password.
			b.Args = append(b.Args, "--mysql-native-password=ON")
		}
		for _, f := range flags {
			b.Args = append(b.Args, "--"+f.Name+"="+f.Value)
		}
	} else {
		b = cloudSQLBackend(persistent)
		b.Env["POSTGRES_USER"] = "postgres"
		b.Env["POSTGRES_DB"] = "postgres"
		if version == "POSTGRES_9_6" {
			// PostgreSQL 10's replication defaults, which 9.6 lacks
			// (wal_level minimal, no WAL senders, hot_standby off): a
			// Cloud SQL 9.6 instance can have read replicas (#1524).
			// Database flags, after them, still win.
			b.Args = []string{"postgres", "-c", "wal_level=replica", "-c", "max_wal_senders=10",
				"-c", "max_replication_slots=10", "-c", "hot_standby=on", "-c", pgPreload}
		}
		if len(flags) > 0 {
			if len(b.Args) == 0 {
				b.Args = []string{"postgres"}
			}
			for _, f := range flags {
				switch f.Name {
				case "cloudsql.logical_decoding":
					// Cloud SQL's switch for logical decoding (#1524).
					if strings.EqualFold(f.Value, "on") {
						b.Args = append(b.Args, "-c", "wal_level=logical")
					}
				case "cloudsql.enable_pglogical":
					// Recorded: an external replica's sync uses the
					// built-in logical replication, and the images have
					// no pglogical.
				default:
					b.Args = append(b.Args, "-c", f.Name+"="+f.Value)
				}
			}
		}
	}
	if img, ok := CloudSQLVersionImages[version]; ok {
		b.Image = img
	}
	if version == "MYSQL_5_7" || version == "MYSQL_5_6" {
		b.Command = cloudSQLMySQL57Command
	}
	b.Name = SQLInstancePrefix + name
	return b
}

// SQLReplicaSource is the primary a read replica replicates from: its
// Service in the namespace and the password of its replication user,
// cloudsqlreplica, as Cloud SQL names it.
type SQLReplicaSource struct {
	Host     string
	Password string
	// ServerID is the replica's MySQL server_id, which must differ from
	// its primary's.
	ServerID uint32
	// User and Port are an external primary's replication user and port
	// (#1501); "" and 0 are SQLReplicaUser and the primary's 3306.
	User string
	Port int
	// Logical is a PostgreSQL replica of an external primary (#1524): its
	// server starts empty, and the provisioner subscribes it to the
	// source's databases by logical replication at startExternalSync.
	Logical bool
	// Epoch is a PostgreSQL replica's rebuild (#1524): a former primary a
	// switchover made a replica has data that diverged from its new
	// primary's, so when the epoch its volume records differs, its data
	// directory is replaced by a pg_basebackup of the primary. 0 is a
	// replica created as one, which takes a base backup only when its data
	// directory is empty.
	Epoch int
	// CACert, ClientCert and ClientKey are an external primary's TLS
	// certificates (#2257), PEM; the replica's setup writes them beside its
	// data and verifies the primary's certificate against CACert.
	CACert, ClientCert, ClientKey string
	// DumpFlags are extra mysqldump options of an external MySQL
	// primary's dump (#2257).
	DumpFlags []string
	// Databases are the databases a MySQL replica of an external primary
	// replicates (#2257, selectedObjects): each one a --replicate-do-db.
	Databases []string
	// AppName, when set, is the application_name a PostgreSQL replica's
	// base backup connects as (PGAPPNAME), so its primary's
	// pg_stat_replication names it while it is built (an AlloyDB server,
	// #2261).
	AppName string
}

// SQLReplicaUser is the replication user a replica connects to its
// primary as.
const SQLReplicaUser = "cloudsqlreplica"

// CloudSQLReplicaBackend makes b, a created instance's server, a read
// replica of src (#1330). A PostgreSQL replica's data directory is a
// pg_basebackup of the primary, taken once, written with -R so the server
// starts as a hot standby streaming from it. A MySQL replica runs with
// GTIDs and read_only; it is given the primary's data and its replication
// source once it serves (cmd/cloudburrow's provisioner), as MySQL's own
// GTID replication setup does.
func CloudSQLReplicaBackend(b Backend, mysql bool, src SQLReplicaSource) Backend {
	b.Env = copyEnv(b.Env)
	b.Env["CLOUDSQL_REPLICATION_PASSWORD"] = src.Password
	b.Env["CLOUDSQL_PRIMARY_HOST"] = src.Host
	if src.User != "" {
		b.Env["CLOUDSQL_PRIMARY_USER"] = src.User
	}
	if src.Port != 0 {
		b.Env["CLOUDSQL_PRIMARY_PORT"] = fmt.Sprint(src.Port)
	}
	for k, v := range map[string]string{"CLOUDSQL_PRIMARY_SSL_CA": src.CACert, "CLOUDSQL_PRIMARY_SSL_CERT": src.ClientCert,
		"CLOUDSQL_PRIMARY_SSL_KEY": src.ClientKey, "CLOUDSQL_DUMP_FLAGS": strings.Join(src.DumpFlags, " ")} {
		if v != "" {
			b.Env[k] = v
		}
	}
	if src.Logical {
		return b
	}
	if mysql {
		b.Args = append(append([]string{}, b.Args...), fmt.Sprintf("--server-id=%d", src.ServerID),
			"--gtid-mode=ON", "--enforce-gtid-consistency=ON", "--read-only=ON")
		for _, db := range src.Databases {
			b.Args = append(b.Args, "--replicate-do-db="+db)
		}
		return b
	}
	args := b.Args
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	// A rebuilt replica's marker beside its data directory records the
	// epoch it was rebuilt at (#1524).
	rebuild, mark := `[ ! -s "$PGDATA/PG_VERSION" ]`, ""
	if src.Epoch > 0 {
		b.Env["CLOUDSQL_REBUILD_EPOCH"] = fmt.Sprint(src.Epoch)
		rebuild = `[ "$(cat "$(dirname "$PGDATA")/cloudsql-rebuild-epoch" 2>/dev/null)" != "$CLOUDSQL_REBUILD_EPOCH" ]`
		mark = `
  echo "$CLOUDSQL_REBUILD_EPOCH" > "$(dirname "$PGDATA")/cloudsql-rebuild-epoch"`
	}
	// The base backup's application_name, set for it alone: the server's
	// own connections (dblink, postgres_fdw) keep libpq's default.
	appName := ""
	if src.AppName != "" {
		b.Env["CLOUDSQL_BASEBACKUP_APPNAME"] = src.AppName
		appName = `PGAPPNAME="$CLOUDSQL_BASEBACKUP_APPNAME" `
	}
	b.Command = []string{"sh", "-c", `set -e
if ` + rebuild + `; then
  mkdir -p "$PGDATA" && rm -rf "$PGDATA"/* && chown -R postgres:postgres "$(dirname "$PGDATA")" && chmod 700 "$PGDATA"
  asuser=$(command -v su-exec || command -v gosu)
  until PGPASSWORD="$CLOUDSQL_REPLICATION_PASSWORD" ` + appName + `"$asuser" postgres pg_basebackup -h "$CLOUDSQL_PRIMARY_HOST" -p ` +
		fmt.Sprint(CloudSQLPort) + ` -U ` + SQLReplicaUser + ` -D "$PGDATA" -R -X stream -c fast; do
    echo "waiting for the primary $CLOUDSQL_PRIMARY_HOST"; rm -rf "$PGDATA"/* ; sleep 2
  done
  # Before PostgreSQL 12, -R writes recovery.conf, whose timeline is the
  # current one: a replica of a replica that is promoted then stops at
  # the new timeline. 'latest', 12's default, follows it (#1524).
  if [ -f "$PGDATA/recovery.conf" ]; then echo "recovery_target_timeline = 'latest'" >> "$PGDATA/recovery.conf"; fi` + mark + `
fi
` + pgAuthPrelude + `exec docker-entrypoint.sh ` + strings.Join(quoted, " ")}
	b.Args = nil
	return b
}

func copyEnv(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// SQLStandbyPrefix starts the name of the Deployment, Service and volume
// of the second server of a Cloud SQL high-availability instance (#1408):
// "sqlha-" and the instance's name fit the 63 characters a Service's name
// may have, as "sqlinst-" and it do.
const SQLStandbyPrefix = "sqlha-"

// SQLStandbyApplicationName is the application_name a high-availability
// standby streams as, which its primary's synchronous_standby_names names,
// so a read replica of the primary is never the synchronous standby.
const SQLStandbyApplicationName = "cloudsqlstandby"

// CloudSQLStandbyBackend makes b, one of the two PostgreSQL servers of a
// high-availability instance, a standby built at epoch (#1408). When its
// volume's recorded epoch differs, the server's data directory is
// replaced by a pg_basebackup of the primary, host (the instance's
// Service, which selects the primary), and the server starts as a hot
// standby streaming from it as SQLStandbyApplicationName. When the epoch
// is the recorded one, the data is kept: a standby resumes streaming, and
// a standby promoted since starts as the primary it is now.
func CloudSQLStandbyBackend(b Backend, host string, epoch int) Backend {
	b.Env = copyEnv(b.Env)
	b.Env["CLOUDSQL_PRIMARY_HOST"] = host
	b.Env["CLOUDSQL_STANDBY_EPOCH"] = fmt.Sprint(epoch)
	args := b.Args
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	b.Command = []string{"sh", "-c", `set -e
marker="$(dirname "$PGDATA")/cloudsql-standby-epoch"
if [ "$(cat "$marker" 2>/dev/null)" != "$CLOUDSQL_STANDBY_EPOCH" ]; then
  mkdir -p "$PGDATA" && rm -rf "$PGDATA" && mkdir -p "$PGDATA"
  chown -R postgres:postgres "$(dirname "$PGDATA")" && chmod 700 "$PGDATA"
  asuser=$(command -v su-exec || command -v gosu)
  until "$asuser" postgres pg_basebackup -h "$CLOUDSQL_PRIMARY_HOST" -p ` + fmt.Sprint(CloudSQLPort) + ` -U ` + SQLReplicaUser +
		` -D "$PGDATA" -R -X stream -c fast; do
    echo "waiting for the primary $CLOUDSQL_PRIMARY_HOST"; rm -rf "$PGDATA" && mkdir -p "$PGDATA" && chown postgres:postgres "$PGDATA" && chmod 700 "$PGDATA"; sleep 2
  done
  # Before PostgreSQL 12 the standby's settings are recovery.conf's, which
  # -R wrote, and its timeline is the current one unless told (#1524).
  conf="$PGDATA/postgresql.auto.conf"
  if [ -f "$PGDATA/recovery.conf" ]; then conf="$PGDATA/recovery.conf"; echo "recovery_target_timeline = 'latest'" >> "$conf"; fi
  echo "primary_conninfo = 'host=$CLOUDSQL_PRIMARY_HOST port=` + fmt.Sprint(CloudSQLPort) + ` user=` + SQLReplicaUser +
		` application_name=` + SQLStandbyApplicationName + `'" >> "$conf"
  echo "$CLOUDSQL_STANDBY_EPOCH" > "$marker"
fi
` + pgAuthPrelude + `exec docker-entrypoint.sh ` + strings.Join(quoted, " ")}
	b.Args = nil
	return b
}

// SQLStandbyUser is the replication user a MySQL high-availability
// standby connects to its primary as (#1408), apart from the read
// replicas' cloudsqlreplica, whose password each replica's creation sets.
const SQLStandbyUser = "cloudsqlstandby"

// CloudSQLMySQLStandbyBackend makes b, one of the two MySQL servers of a
// high-availability instance, a standby built at epoch (#1408): when its
// volume's recorded epoch differs, its data directory is removed, so the
// image initialises a new one, which the provisioner fills from the
// primary and starts replicating (cmd/cloudburrow's sqlha.go). It runs
// with GTIDs and serverID; when the epoch is the recorded one, the data is
// kept, as for a standby promoted since. Its command is the image's
// entrypoint without PostgreSQL's pgAuthPrelude (#3271): the prelude's
// initialisation script runs psql, which a MySQL image lacks, so every new
// standby's initialisation failed once its temporary server had started,
// and the container restarted on a data directory whose initialisation
// had been cut off. The entrypoint is the image's own (#3276): a Cloud SQL
// for MySQL ML image's (IsCloudSQLMySQLMLImage) makes the Agent Platform
// integration's and the vector functions at every start, out of the binary
// log, so neither replication nor the standby's fill (which skips the
// mysql schema) brings them; without it a standby promoted by a failover
// had none, where Google's primary always has them.
func CloudSQLMySQLStandbyBackend(b Backend, host string, epoch int, serverID uint32) Backend {
	b.Env = copyEnv(b.Env)
	b.Env["CLOUDSQL_PRIMARY_HOST"] = host
	b.Env["CLOUDSQL_STANDBY_EPOCH"] = fmt.Sprint(epoch)
	args := append(append([]string{}, b.Args...), fmt.Sprintf("--server-id=%d", serverID),
		"--gtid-mode=ON", "--enforce-gtid-consistency=ON")
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	ulimit := ""
	if b.Image == CloudSQLMySQL57Image || b.Image == CloudSQLMySQL56Image {
		// cloudSQLMySQL57Command's limit, which this command replaces (#1524).
		ulimit = "ulimit -n 1048576\n"
	}
	entrypoint := "docker-entrypoint.sh"
	if IsCloudSQLMySQLMLImage(b.Image) {
		entrypoint = CloudSQLMySQLMLEntrypoint
	}
	b.Command = []string{"sh", "-c", `set -e
` + ulimit + `marker=/var/lib/mysql/cloudsql-standby-epoch
if [ "$(cat "$marker" 2>/dev/null)" != "$CLOUDSQL_STANDBY_EPOCH" ]; then
  rm -rf /var/lib/mysql/data
  echo "$CLOUDSQL_STANDBY_EPOCH" > "$marker"
fi
exec ` + entrypoint + ` ` + strings.Join(quoted, " ")}
	b.Args = nil
	return b
}

// The environment Firestore's front reads Firestore with MongoDB
// compatibility's TLS server certificate and key from (#1738); the same
// names as firestoreadmin.MongoTLSCertEnv and MongoTLSKeyEnv.
const (
	FirestoreMongoTLSCertEnv = "FIRESTORE_MONGODB_TLS_CERT"
	FirestoreMongoTLSKeyEnv  = "FIRESTORE_MONGODB_TLS_KEY"
)

// Microsoft's SQL Server container images (#1916), mcr.microsoft.com/mssql/server
// of each release Cloud SQL offers, which are linux/amd64 only: each tag is
// one linux/amd64 OCI image manifest, no index, pinned by that manifest's
// digest. Read from the registry's manifest and config without pulling
// anything (2026-11-19): 2017-latest is 14.0.3570.2 (Ubuntu 18.04, runs as
// root), 2019-latest 15.0.4510.2, 2022-latest 16.0.4325.4 and 2025-latest
// 17.0.5065.9 (each runs as mssql, uid 10001). A node pulls one only when a
// SQL Server instance whose user accepted Microsoft's licence is created.
const (
	CloudSQLServer2017Image = "mcr.microsoft.com/mssql/server:2017-latest@sha256:5f6fd78f8752390dbd3584b91dee463f1f4b2b30beef9af3fd35753d32940c52"
	CloudSQLServer2019Image = "mcr.microsoft.com/mssql/server:2019-latest@sha256:debdc21628cddd1a4433371c601c8dee9bad3533ae8b18fe9dc8c5596368b10d"
	CloudSQLServer2022Image = "mcr.microsoft.com/mssql/server:2022-latest@sha256:4525e3efac9f3e241cb003bb2ff2a82818b502f37e12049d788b1a9fa7e13b7f"
	CloudSQLServer2025Image = "mcr.microsoft.com/mssql/server:2025-latest@sha256:05644dad1266ca3d445d1e8f6d2ebb9a6a03df9a39376e0f7b48917356dca9d9"
)

// CloudSQLServerPort is SQL Server's port, 1433.
const CloudSQLServerPort = 1433

// CloudSQLServerImage is the image of a SQLSERVER_<year>_<edition>
// version, by its year; "" for none.
func CloudSQLServerImage(version string) string {
	switch {
	case strings.HasPrefix(version, "SQLSERVER_2017_"):
		return CloudSQLServer2017Image
	case strings.HasPrefix(version, "SQLSERVER_2019_"):
		return CloudSQLServer2019Image
	case strings.HasPrefix(version, "SQLSERVER_2022_"):
		return CloudSQLServer2022Image
	case strings.HasPrefix(version, "SQLSERVER_2025_"):
		return CloudSQLServer2025Image
	}
	return ""
}

// CloudSQLServerBackend is a Cloud SQL for SQL Server instance's server
// (#1916): Microsoft's image of its release, as the edition pid
// (MSSQL_PID), with saPassword for sa, and its data in a volume at
// /var/opt/mssql. eulaAccepted is whether the instance's user accepted
// Microsoft's licence: only then is ACCEPT_EULA=Y set, and without it the
// image does not start. Nothing else ever sets it.
func CloudSQLServerBackend(name, version, pid, saPassword string, eulaAccepted bool) Backend {
	b := Backend{
		Name:  SQLInstancePrefix + name,
		Image: CloudSQLServerImage(version),
		Port:  CloudSQLServerPort,
		Env: map[string]string{
			"MSSQL_PID":         pid,
			"MSSQL_SA_PASSWORD": saPassword,
			// SQL Server Agent runs, as on Cloud SQL, where change data
			// capture's capture and cleanup jobs need it (#2257 round 7).
			"MSSQL_AGENT_ENABLED": "true",
		},
		Persistent: true,
		MountPath:  "/var/opt/mssql",
		OwnsClaim:  true,
		// SQL Server needs 2 GB of memory (Microsoft's requirements).
		MemoryRequest: "2Gi",
	}
	if eulaAccepted {
		b.Env["ACCEPT_EULA"] = "Y"
	}
	return b
}

// Google's AlloyDB Omni images (#2207), google/alloydbomni of each major
// version Google publishes on Docker Hub, pinned by the multi-arch index
// digest (linux/amd64 and linux/arm64, arm64 in preview), read from the
// registry's manifest API without pulling anything (2026-11-24): the
// 15, 16 and 17 tags were then 15.18.0, 16.14.0 and 17.10.0. Its use is
// governed by Google's AlloyDB Omni licence terms, so a node pulls one only
// for an AlloyDB cluster whose user accepted them.
const (
	AlloyDBOmni15Image = "google/alloydbomni:15.18.0@sha256:8d626c5540b7c8eda0635fb62005833cd44d9c9aff588a509cbe9223a5cf9120"
	AlloyDBOmni16Image = "google/alloydbomni:16.14.0@sha256:6f9f2a87354dac2eed5e3a84fb1e6ccfce0429d4176623a3396a6012e6fc5e47"
	AlloyDBOmni17Image = "google/alloydbomni:17.10.0@sha256:ee3a5ed22fe0d239db05c990b2e0bdee6af9a40e6b7f3566fc2be4c1d4947a3e"
)

// AlloyDBOmniImage is the Omni image of an AlloyDB database version
// (POSTGRES_15 ...), "" for a version Google publishes none of.
func AlloyDBOmniImage(version string) string {
	switch version {
	case "POSTGRES_15":
		return AlloyDBOmni15Image
	case "POSTGRES_16":
		return AlloyDBOmni16Image
	case "POSTGRES_17":
		return AlloyDBOmni17Image
	}
	return ""
}

// AlloyDBOmniPreload is the shared_preload_libraries Google's Omni images
// set (15.18.0, 16.14.0 and 17.10.0, amd64 and arm64 alike): the line their
// Dockerfile appends to postgresql.conf.sample, as Docker Hub publishes
// each tag's build steps (hub.docker.com/v2/repositories/google/alloydbomni/
// tags/<tag>/images, read 2026-11-28, nothing pulled). A server's -c
// shared_preload_libraries replaces the file's, so a server that preloads
// anything more names these first.
const AlloyDBOmniPreload = "g_stats,google_columnar_engine,google_job_scheduler,google_ml_integration,google_storage"

// alloyDBOmniColumnarMiB is google_columnar_engine.memory_size_in_mb's
// default (docs.cloud.google.com/alloydb/omni/containers/current/docs/columnar-engine/configure).
const alloyDBOmniColumnarMiB = 1024

// AlloyDBOmniBackend makes b, an AlloyDB instance's PostgreSQL server of
// version (CloudSQLInstanceBackend), run Google's AlloyDB Omni image of
// that version instead: the image takes the official PostgreSQL image's
// environment (POSTGRES_*, PGDATA) and arguments, as its Docker Hub page
// documents. Its own shared_preload_libraries (AlloyDBOmniPreload: the
// columnar engine and the rest) are kept, ahead of any the server is given
// (the PostgreSQL servers' pg_stat_statements, a shared_preload_libraries
// flag), in one setting, as a server's last setting of a name wins; its
// shared memory is sized for the columnar engine's store (Google's fix for
// "insufficient shared memory" is the container's shared memory); and it
// asks for the 2 GB of memory Google's requirements name. ok is false, and
// b is unchanged, for a version Google publishes no Omni image of.
func AlloyDBOmniBackend(b Backend, version string, flags []SQLInstanceFlag) (Backend, bool) {
	img := AlloyDBOmniImage(version)
	if img == "" {
		return b, false
	}
	b.Image = img
	preload := strings.Split(AlloyDBOmniPreload, ",")
	var args []string
	for i := 0; i < len(b.Args); i++ {
		if b.Args[i] == "-c" && i+1 < len(b.Args) {
			if v, ok := strings.CutPrefix(b.Args[i+1], "shared_preload_libraries="); ok {
				for _, l := range strings.Split(strings.Trim(v, `'"`), ",") {
					if l = strings.TrimSpace(l); l != "" && !slices.Contains(preload, l) {
						preload = append(preload, l)
					}
				}
				i++
				continue
			}
		}
		args = append(args, b.Args[i])
	}
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	b.Args = append(args, "-c", "shared_preload_libraries="+strings.Join(preload, ","))
	columnar := alloyDBOmniColumnarMiB
	for _, f := range flags {
		if f.Name == "google_columnar_engine.memory_size_in_mb" {
			if n, err := strconv.Atoi(f.Value); err == nil && n > 0 {
				columnar = n
			}
		}
	}
	b.ShmSize = fmt.Sprintf("%dMi", columnar+256)
	b.MemoryRequest = "2Gi"
	return b, true
}
