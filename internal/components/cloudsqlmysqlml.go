package components

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strconv"
	"strings"
)

// Cloud SQL for MySQL's Vertex AI integration (#2428), as
// docs.cloud.google.com/sql/docs/mysql/integrate-cloud-sql-with-vertex-ai
// and invoke-online-predictions give it (read 2026-12-03): with
// settings.enableGoogleMlIntegration on a MySQL 8.0.36 or later instance,
// mysql.ml_embedding(model_id, content) and mysql.ml_predict_row(model,
// request) call Vertex AI's models. A server with the setting runs an
// image built here from its version's official image, with a loadable
// function of CloudBurrow's own (cloudsqlmysqlml/cloudsql_ml.c, compiled
// in the image's own Oracle Linux by its gcc, which is not kept) and the
// two stored functions over it (cloudsqlmysqlml/init.sql), made at every
// start (cloudsqlmysqlml/entrypoint.sh). The function sends each call to Cloud
// SQL's model gateway (cmd/cloudburrow/cloudsqlml.go), which answers from
// the instance's local Agent Platform models and never calls Google.

//go:embed cloudsqlmysqlml/cloudsql_ml.c
var cloudSQLMySQLMLSource []byte

//go:embed cloudsqlmysqlml/init.sql
var cloudSQLMySQLMLInit []byte

//go:embed cloudsqlmysqlml/entrypoint.sh
var cloudSQLMySQLMLEntrypoint []byte

// Cloud SQL for MySQL's vector search (#2453): the vector functions'
// loadable library (cloudsqlmysqlml/cloudsql_vector.c, built as
// cloudsql_ml.c is) and the SQL that makes them when cloudsql_vector is
// on and drops them when it is off.
//
//go:embed cloudsqlmysqlml/cloudsql_vector.c
var cloudSQLMySQLVectorSource []byte

//go:embed cloudsqlmysqlml/vector-on.sql
var cloudSQLMySQLVectorOn []byte

//go:embed cloudsqlmysqlml/vector-off.sql
var cloudSQLMySQLVectorOff []byte

// CloudSQLMySQLMLImageRepository is the repository of every image
// CloudSQLMySQLMLBuild builds; CloudSQLMySQLMLEntrypoint is their
// ENTRYPOINT (CloudSQLMySQLMLDockerfile's), which makes the functions and
// then runs the official image's docker-entrypoint.sh.
const (
	CloudSQLMySQLMLImageRepository = "dev.local/cloudburrow-cloudsql-mysql"
	CloudSQLMySQLMLEntrypoint      = "cloudsql-ml-entrypoint.sh"
)

// IsCloudSQLMySQLMLImage reports whether image is a build of
// CloudSQLMySQLMLBuild's, whose entrypoint is CloudSQLMySQLMLEntrypoint.
func IsCloudSQLMySQLMLImage(image string) bool {
	return strings.HasPrefix(image, CloudSQLMySQLMLImageRepository+":")
}

// CloudSQLMySQLMLInitFile is where the image keeps init.sql.
const CloudSQLMySQLMLInitFile = "/etc/cloudsql-ml/init.sql"

// CloudSQLMySQLMLDockerfile builds the loadable functions in a stage of
// BASE's own, so they link against that image's C library, and copies
// them and their SQL into BASE, with an entrypoint that makes the
// functions at each start. A MySQL 9 BASE keeps the 9.7 SQL
// (cloudSQLMySQL97SQL, #3027) and a vector library of MySQL 9.7's
// 16,383 dimensions.
const CloudSQLMySQLMLDockerfile = `ARG BASE=mysql
FROM ${BASE} AS build
COPY cloudsql_ml.c cloudsql_vector.c /tmp/
RUN set -eux; \
    microdnf install -y --nodocs gcc; \
    gcc -O2 -Wall -fPIC -shared -o /tmp/cloudsql_ml.so /tmp/cloudsql_ml.c; \
    v=$(mysqld --version | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -n1); \
    id=$(echo "$v" | awk -F. '{print $1*10000+$2*100+$3}'); \
    dims=16000; [ "$id" -lt 90000 ] || dims=16383; \
    gcc -O2 -Wall -fPIC -shared -DVEC_MYSQL_VERSION_ID="$id" -DVEC_MAX_DIMS="$dims" -o /tmp/cloudsql_vector.so /tmp/cloudsql_vector.c -lm -lpthread
FROM ${BASE}
COPY --from=build /tmp/cloudsql_ml.so /tmp/cloudsql_vector.so /usr/lib64/mysql/plugin/
COPY init.sql init-97.sql vector-on.sql vector-off.sql vector-on-97.sql vector-off-97.sql /etc/cloudsql-ml/
COPY entrypoint.sh /usr/local/bin/cloudsql-ml-entrypoint.sh
RUN set -eu; cd /etc/cloudsql-ml; \
    case "$(mysqld --version)" in *" 9."*) for f in init vector-on vector-off; do mv "$f-97.sql" "$f.sql"; done ;; *) rm -f ./*-97.sql ;; esac; \
    chmod 0755 /usr/local/bin/cloudsql-ml-entrypoint.sh && chown mysql:mysql /etc/cloudsql-ml /docker-entrypoint-initdb.d
ENTRYPOINT ["cloudsql-ml-entrypoint.sh"]
CMD ["mysqld"]
`

// CloudSQLMySQLMLContext is the docker build context of
// CloudSQLMySQLMLDockerfile.
func CloudSQLMySQLMLContext() ([]byte, error) {
	init97, on97, off97, err := cloudSQLMySQL97SQL()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range []struct {
		name string
		data []byte
	}{{"Dockerfile", []byte(CloudSQLMySQLMLDockerfile)}, {"cloudsql_ml.c", cloudSQLMySQLMLSource}, {"init.sql", cloudSQLMySQLMLInit}, {"entrypoint.sh", cloudSQLMySQLMLEntrypoint},
		{"cloudsql_vector.c", cloudSQLMySQLVectorSource}, {"vector-on.sql", cloudSQLMySQLVectorOn}, {"vector-off.sql", cloudSQLMySQLVectorOff},
		{"init-97.sql", init97}, {"vector-on-97.sql", on97}, {"vector-off-97.sql", off97}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// cloudSQLMySQLMLMajors are the MySQL versions whose images can have the
// integration: 8.0 (whose image is 8.0.46, past the 8.0.36 Google asks
// for), 8.4 and 9.7 (#3027). 5.6 and 5.7 have none.
var cloudSQLMySQLMLMajors = map[string]string{"MYSQL_8_0": "8.0", "MYSQL_8_4": "8.4", "MYSQL_9_7": "9.7"}

// CloudSQLMySQLMLBuild is what builds version's MySQL image with the
// integration: its tag and build arguments; ok is false for a version
// with none.
func CloudSQLMySQLMLBuild(version string) (tag string, args []string, ok bool) {
	return CloudSQLMySQLMLBuildRelease(version, "")
}

// CloudSQLMySQLMLBuildRelease is CloudSQLMySQLMLBuild over the image of
// version's maintenance version mv (CloudSQLMLReleaseImage, #2432): a
// server on an older release keeps that release's build. The newest
// release's tag is CloudSQLMySQLMLBuild's.
func CloudSQLMySQLMLBuildRelease(version, mv string) (tag string, args []string, ok bool) {
	major := ""
	for prefix, m := range cloudSQLMySQLMLMajors {
		if version == prefix || strings.HasPrefix(version, prefix+"_") {
			major = m
			version = prefix
		}
	}
	base := CloudSQLMLReleaseImage(version, mv)
	if major == "" || base == "" {
		return "", nil, false
	}
	init97, on97, off97, err := cloudSQLMySQL97SQL()
	if err != nil {
		return "", nil, false
	}
	h := sha256.New()
	for _, b := range [][]byte{[]byte(CloudSQLMySQLMLDockerfile), cloudSQLMySQLMLSource, cloudSQLMySQLMLInit, cloudSQLMySQLMLEntrypoint,
		cloudSQLMySQLVectorSource, cloudSQLMySQLVectorOn, cloudSQLMySQLVectorOff, init97, on97, off97, []byte(base)} {
		h.Write(b)
		h.Write([]byte{0})
	}
	tag = CloudSQLMySQLMLImageRepository + ":" + major + "-ml-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, []string{"BASE=" + base}, true
}

// WithCloudSQLMySQLML runs b from image, a build of CloudSQLMySQLMLBuild's,
// whose entrypoint makes the two functions at its start, with the settings the loadable
// function reads from its environment: the model gateway's URL, server's
// name there, and the instance's project and region, which the URLs of
// Vertex AI's models name.
func WithCloudSQLMySQLML(b Backend, image, gateway, server, project, region string) Backend {
	b.Image, b.PullPolicy = image, "Never"
	env := make(map[string]string, len(b.Env)+4)
	for k, v := range b.Env {
		env[k] = v
	}
	env["CLOUDSQL_ML_GATEWAY"] = gateway
	env["CLOUDSQL_ML_SERVER"] = server
	env["CLOUDSQL_ML_PROJECT"] = project
	env["CLOUDSQL_ML_REGION"] = region
	b.Env = env
	return b
}

// WithCloudSQLMySQLVector runs b from image, a build of
// CloudSQLMySQLMLBuild's, with cloudsql_vector on or off (#2453): the
// entrypoint makes the vector functions at each start when it is on, and
// drops them when it is off. maxMem is cloudsql_vector_max_mem_size,
// innodb_vector_indexes_memory's TOTAL_MEMORY (#2463).
func WithCloudSQLMySQLVector(b Backend, image string, on bool, maxMem int64) Backend {
	b.Image, b.PullPolicy = image, "Never"
	env := make(map[string]string, len(b.Env)+2)
	for k, v := range b.Env {
		env[k] = v
	}
	env["CLOUDSQL_VECTOR"] = "off"
	if on {
		env["CLOUDSQL_VECTOR"] = "on"
		env["CLOUDSQL_VECTOR_MAX_MEM_SIZE"] = strconv.FormatInt(maxMem, 10)
	}
	b.Env = env
	return b
}

// WithCloudSQLMySQLVectorIterative gives b, a WithCloudSQLMySQLVector
// backend, the instance's cloudsql_vector_iterative_filtering and
// cloudsql_vector_iterative_filtering_max_neighbors flags (#2464): the
// global values of the vector plugin's session variables of those names.
// maxNeighbors 0 keeps the default, 500.
func WithCloudSQLMySQLVectorIterative(b Backend, on bool, maxNeighbors int64) Backend {
	env := make(map[string]string, len(b.Env)+2)
	for k, v := range b.Env {
		env[k] = v
	}
	delete(env, "CLOUDSQL_VECTOR_ITERATIVE_FILTERING")
	delete(env, "CLOUDSQL_VECTOR_ITERATIVE_FILTERING_MAX_NEIGHBORS")
	if on {
		env["CLOUDSQL_VECTOR_ITERATIVE_FILTERING"] = "on"
	}
	if maxNeighbors > 0 {
		env["CLOUDSQL_VECTOR_ITERATIVE_FILTERING_MAX_NEIGHBORS"] = strconv.FormatInt(maxNeighbors, 10)
	}
	b.Env = env
	return b
}

// VectorFrontOptions are what the vector front follows of its server
// (#3027): a MySQL 9.7 server's own VECTOR columns; cloudsql_vector (off:
// no vector index, ANN search or view is rewritten); and
// skip_character_set_client_handshake on MySQL 8.4 or 9.7, whose mysqld
// has no such option.
type VectorFrontOptions struct {
	MySQL97, Vector, SkipCharsetHandshake bool
}

// MySQLVectorFrontPort is the pod port of Cloud SQL for MySQL's vector
// front (#2545), which the instance's Service's 3306 targets while
// cloudsql_vector is on.
const MySQLVectorFrontPort = 13308

// MySQLVectorFrontContainer is the vector front's container.
const MySQLVectorFrontContainer = "vector-front"

// CloudSQLMySQLVectorFront puts Cloud SQL for MySQL's vector front
// (internal/mysqlvector, run from image, the locally built
// cloudburrow-storage image) in front of b's server on every path to it
// (#2545): the Service's 3306, which the connectors, the Auth Proxy, Cloud
// SQL Studio, direct and private IP connections and Private Service Connect
// reach, targets the front, which relays each session to what the Service
// targeted before (mysqld, or the thread pool, #2141). Its management
// connection to mysqld is admin's (adminPassword), or root's (the
// server's MYSQL_ROOT_PASSWORD) on a server made before admin existed.
// opts are the server's version and flags the front follows (#3027).
func CloudSQLMySQLVectorFront(b Backend, image, admin, adminPassword string, opts VectorFrontOptions) Backend {
	env := map[string]string{"CLOUDSQL_ADMIN_USER": admin, "CLOUDSQL_ADMIN_PASSWORD": adminPassword}
	if root := b.Env["MYSQL_ROOT_PASSWORD"]; root != "" {
		env["MYSQL_ROOT_PASSWORD"] = root
	}
	b.Sidecars = append(append([]Sidecar{}, b.Sidecars...), Sidecar{Name: MySQLVectorFrontContainer, Image: image, PullPolicy: "Never",
		Port: MySQLVectorFrontPort, Unpublished: true, Env: env,
		Args: []string{"mysql-vector-front", "--listen", "0.0.0.0:" + strconv.Itoa(MySQLVectorFrontPort),
			"--upstream", "127.0.0.1:" + strconv.Itoa(b.serviceTarget()),
			"--server", "127.0.0.1:" + strconv.Itoa(CloudSQLMySQLPort)}})
	if opts.MySQL97 {
		b.Sidecars[len(b.Sidecars)-1].Args = append(b.Sidecars[len(b.Sidecars)-1].Args, "--mysql97")
	}
	if !opts.Vector {
		b.Sidecars[len(b.Sidecars)-1].Args = append(b.Sidecars[len(b.Sidecars)-1].Args, "--cloudsql-vector=off")
	}
	if opts.SkipCharsetHandshake {
		b.Sidecars[len(b.Sidecars)-1].Args = append(b.Sidecars[len(b.Sidecars)-1].Args, "--skip-character-set-client-handshake")
	}
	b.ServiceTargetPort = MySQLVectorFrontPort
	return b
}
