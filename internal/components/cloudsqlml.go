package components

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"
)

// Cloud SQL for PostgreSQL's google_ml_integration (#2420). Google's
// extensions page gives Cloud SQL's version as 1.4.3, on PostgreSQL 12
// and later, and the Vertex AI integration page gates its model calls on
// settings.enableGoogleMlIntegration and the cloudsql.enable_google_ml_integration
// flag. A server with the setting runs an image built here, from its
// version's image, with AlloyDB's google_ml_integration (alloydbml/, #2285)
// installed as 1.4.3: its SQL with Cloud SQL's names
// (cloudsql_service_agent_iam, cloudsqlsuperuser), model endpoint
// management off until google_ml_integration.enable_model_support is on,
// and every call refused while the flag is off (cloudsqlml/cloudsql.sql).
// The calls go to the same model gateway as AlloyDB's, which answers from
// the instance's local Agent Platform models and never calls Google.
// AlloyDB's other extensions (alloydbgoogle/) are not built in: Cloud SQL
// has none of them.

//go:embed cloudsqlml/cloudsql.sql
var cloudSQLMLTail []byte

// CloudSQLMLVersion is the google_ml_integration version Cloud SQL's image
// makes (docs.cloud.google.com/sql/docs/postgres/extensions, re-read
// 2026-12-03 per #1524 round 5).
const CloudSQLMLVersion = "1.4.3"

// CloudSQLMLDockerfile builds google_ml_integration CloudSQLMLVersion into
// a PostgreSQL image, BASE, from the build context's google_ml/ (AlloyDB's
// sources) and cloudsql/ (Cloud SQL's tail). PostgreSQL 12 has no trusted
// extensions, so there only a superuser (CloudBurrow's management role,
// or a cloudsqlsuperuser member that is one) creates it. The build tools
// are removed after.
const CloudSQLMLDockerfile = `ARG BASE=postgres
FROM ${BASE}
COPY google_ml/ /tmp/google_ml/
COPY cloudsql/ /tmp/cloudsql/
RUN set -eux; \
    apk add --no-cache libcurl; \
    apk add --no-cache --virtual .google-ml-build build-base curl-dev; \
    cd /tmp/google_ml; \
    sed -e 's/alloydb_service_agent_iam/cloudsql_service_agent_iam/g' \
        -e 's/alloydbsuperuser/cloudsqlsuperuser/g' \
        -e "s/_require('enable_model_support', true,/_require('enable_model_support', false,/g" \
        -e 's/^CREATE FUNCTION google_ml\._call(/CREATE FUNCTION google_ml._cloudsql_call(/' \
        google_ml_integration--` + AlloyDBMLVersion + `.sql > google_ml_integration--` + CloudSQLMLVersion + `.sql; \
    cat /tmp/cloudsql/cloudsql.sql >> google_ml_integration--` + CloudSQLMLVersion + `.sql; \
    rm google_ml_integration--` + AlloyDBMLVersion + `.sql; \
    sed -i "s/^default_version = .*/default_version = '` + CloudSQLMLVersion + `'/" google_ml_integration.control; \
    if [ "$PG_MAJOR" = 12 ]; then sed -i '/^trusted/d' google_ml_integration.control; sed -i 's/@extowner@/CURRENT_USER/g' google_ml_integration--` + CloudSQLMLVersion + `.sql; fi; \
    make -C /tmp/google_ml USE_PGXS=1 with_llvm=no install; \
    cd /; rm -rf /tmp/google_ml /tmp/cloudsql; \
    apk del --no-network .google-ml-build
`

// CloudSQLMLContext is the docker build context of CloudSQLMLDockerfile.
func CloudSQLMLContext() ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := add("Dockerfile", []byte(CloudSQLMLDockerfile)); err != nil {
		return nil, err
	}
	names, err := alloyDBMLSources()
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		b, err := alloyDBMLFiles.ReadFile("alloydbml/" + n)
		if err != nil {
			return nil, err
		}
		if err := add("google_ml/"+n, b); err != nil {
			return nil, err
		}
	}
	if err := add("cloudsql/cloudsql.sql", cloudSQLMLTail); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CloudSQLMLBuild is what builds version's Cloud SQL google_ml_integration
// image: its tag and build arguments; ok is false for a version with no
// such image (MySQL, SQL Server, PostgreSQL before 12).
func CloudSQLMLBuild(version string) (tag string, args []string, ok bool) {
	base := CloudSQLVersionImages[version]
	major := strings.TrimPrefix(version, "POSTGRES_")
	if !strings.HasPrefix(version, "POSTGRES_") || base == "" || version == "POSTGRES_9_6" || major == "10" || major == "11" {
		return "", nil, false
	}
	h := sha256.New()
	h.Write([]byte(CloudSQLMLDockerfile))
	names, _ := alloyDBMLSources()
	for _, n := range names {
		b, _ := alloyDBMLFiles.ReadFile("alloydbml/" + n)
		h.Write([]byte{0})
		h.Write([]byte(n))
		h.Write([]byte{0})
		h.Write(b)
	}
	h.Write([]byte{0})
	h.Write(cloudSQLMLTail)
	h.Write([]byte{0})
	h.Write([]byte(base))
	tag = "dev.local/cloudburrow-cloudsql-postgres:" + major + "-ml" + CloudSQLMLVersion + "-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, []string{"BASE=" + base}, true
}

// WithCloudSQLML runs b from image, a build of CloudSQLMLBuild's, with the
// settings its google_ml_integration reads: the model gateway's URL,
// server's name there, and the instance's project and region, which the
// URLs of Vertex AI's models name. The library is preloaded after
// whatever b preloads.
func WithCloudSQLML(b Backend, image, gateway, server, project, region string) Backend {
	b.Image, b.PullPolicy = image, "Never"
	var args []string
	preload := ""
	for i := 0; i < len(b.Args); i++ {
		if b.Args[i] == "-c" && i+1 < len(b.Args) {
			if v, ok := strings.CutPrefix(b.Args[i+1], "shared_preload_libraries="); ok {
				preload = strings.Trim(v, `'"`)
				i++
				continue
			}
		}
		args = append(args, b.Args[i])
	}
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	libs := []string{}
	for _, l := range strings.Split(preload, ",") {
		if l = strings.TrimSpace(l); l != "" && l != "google_ml_integration" {
			libs = append(libs, l)
		}
	}
	libs = append(libs, "google_ml_integration")
	b.Args = append(args, "-c", "shared_preload_libraries="+strings.Join(libs, ","), "-c", "cloudburrow.ml_gateway="+gateway,
		"-c", "cloudburrow.ml_server="+server, "-c", "cloudburrow.ml_project="+project, "-c", "cloudburrow.ml_location="+region,
		"-c", fmt.Sprintf("cloudburrow.ml_vcpus=%d", 0))
	return b
}
