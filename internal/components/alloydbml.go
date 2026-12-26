package components

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// AlloyDB AI's google_ml_integration on the PostgreSQL engine (#2285).
// Google ships the extension on every AlloyDB version and its model
// endpoint management behind the google_ml_integration.* flags
// (docs.cloud.google.com/alloydb/docs/ai/model-endpoint-overview). The
// PostgreSQL images CloudSQLVersionImages names have no such extension,
// so a server whose flags use it runs an image built here, from that
// image (or the pgAudit image built from it, AlloyDBPgAuditBuild), with
// CloudBurrow's own google_ml_integration compiled into it: the
// documented SQL surface in PL/pgSQL (alloydbml/*.sql) over one C
// function (alloydbml/google_ml_http.c) that POSTs to CloudBurrow's
// AlloyDB model gateway with libcurl (the curl licence, permissive). The
// gateway answers from the instance's local Agent Platform models and
// never calls Google (internal/service/alloydb/ml.go).

//go:embed alloydbml/Makefile alloydbml/*.c alloydbml/google_ml_integration.control alloydbml/*.sql
var alloyDBMLFiles embed.FS

// AlloyDB's own extensions that Google publishes no source of (#2317):
// CloudBurrow's alloydb_scann, google_columnar_engine, google_db_advisor and
// bigquery_fdw (alloydbgoogle/), built into the same image, so that every
// PostgreSQL-engine server has them (alloydbgoogle.go).
//
//go:embed alloydbgoogle/Makefile alloydbgoogle/*.c alloydbgoogle/*.control alloydbgoogle/*.sql alloydbgoogle/versions.sh
var alloyDBGoogleFiles embed.FS

// AlloyDBMLVersion is the google_ml_integration version the image makes:
// the extension's default_version (alloydbml/google_ml_integration.control).
const AlloyDBMLVersion = "1.6.5"

// AlloyDBMLDockerfile builds google_ml_integration into a PostgreSQL
// image, BASE, and AlloyDB's other own extensions (#2317). The
// extensions' sources are the build context's google_ml/ and google/;
// google/versions.sh sets each to its version on BASE's PostgreSQL (none
// of google_columnar_engine on 14). The build tools are removed after, so
// the image adds libcurl, the libraries and the extensions' files.
const AlloyDBMLDockerfile = `ARG BASE=postgres
FROM ${BASE}
COPY google_ml/ /tmp/google_ml/
COPY google/ /tmp/google/
RUN set -eux; \
    apk add --no-cache libcurl; \
    apk add --no-cache --virtual .google-ml-build build-base curl-dev; \
    make -C /tmp/google_ml USE_PGXS=1 with_llvm=no install; \
    make -C /tmp/google USE_PGXS=1 with_llvm=no install; \
    sh /tmp/google/versions.sh; \
    rm -rf /tmp/google_ml /tmp/google; \
    apk del --no-network .google-ml-build
`

// AlloyDBMLContext is the docker build context of AlloyDBMLDockerfile: a
// tar of the Dockerfile and the extension's sources.
func AlloyDBMLContext() ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := add("Dockerfile", []byte(AlloyDBMLDockerfile)); err != nil {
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
	google, err := alloyDBGoogleSources()
	if err != nil {
		return nil, err
	}
	for _, n := range google {
		b, err := alloyDBGoogleFiles.ReadFile("alloydbgoogle/" + n)
		if err != nil {
			return nil, err
		}
		if err := add("google/"+n, b); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func alloyDBGoogleSources() ([]string, error) {
	ents, err := fs.ReadDir(alloyDBGoogleFiles, "alloydbgoogle")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

func alloyDBMLSources() ([]string, error) {
	ents, err := fs.ReadDir(alloyDBMLFiles, "alloydbml")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// AlloyDBMLBuild is what builds the google_ml_integration image of
// version from base (the version's image, or its pgAudit image): its tag
// and build arguments; ok is false for a version with no image.
func AlloyDBMLBuild(version, base string) (tag string, args []string, ok bool) {
	if !strings.HasPrefix(version, "POSTGRES_") || CloudSQLVersionImages[version] == "" || base == "" {
		return "", nil, false
	}
	args = []string{"BASE=" + base}
	h := sha256.New()
	h.Write([]byte(AlloyDBMLDockerfile))
	names, _ := alloyDBMLSources()
	for _, n := range names {
		b, _ := alloyDBMLFiles.ReadFile("alloydbml/" + n)
		h.Write([]byte{0})
		h.Write([]byte(n))
		h.Write([]byte{0})
		h.Write(b)
	}
	google, _ := alloyDBGoogleSources()
	for _, n := range google {
		b, _ := alloyDBGoogleFiles.ReadFile("alloydbgoogle/" + n)
		h.Write([]byte{0})
		h.Write([]byte("google/" + n))
		h.Write([]byte{0})
		h.Write(b)
	}
	h.Write([]byte{0})
	h.Write([]byte(base))
	major := strings.TrimPrefix(version, "POSTGRES_")
	// The tag names what base adds: the extensions image (#2302) or a
	// pgAudit image (of either).
	extra := ""
	if base != CloudSQLVersionImages[version] {
		extra = "-pgaudit"
		if strings.Contains(base, ":"+major+"-ext-") {
			extra = "-ext"
		}
	}
	tag = "dev.local/cloudburrow-alloydb-postgres:" + major + extra + "-ml" + AlloyDBMLVersion + "-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, args, true
}

// MLServerPath precedes a server's name in the model gateway's URL that
// server is given: {gateway}/servers/{server}, under which the gateway
// answers all it answers at {gateway} (alloydb.Server.MLHandler).
const MLServerPath = "/servers/"

// WithAlloyDBML runs b from image, a build of AlloyDBMLBuild's, with the
// settings its google_ml_integration reads: gateway, the model gateway's
// URL, given with the server's name in its path (MLServerPath), as
// bigquery_fdw's requests name their server nowhere else (#3432), server,
// its name there, and the instance's project and location, which the URLs
// of Vertex AI's models name. The library is
// preloaded after whatever b preloads, as Google's is
// (accelerate-queries-optimized-functions: google_ml_integration in
// shared_preload_libraries), for its optimized ai.if rewrite and its
// training worker (alloydbml/google_ml_proxy.c, #2286). cpus, the
// instance's vCPUs, decides whether its proxy models are retrained
// periodically (#2289: only with 32 or more).
func WithAlloyDBML(b Backend, image, gateway, server, project, location string, cpus int32) Backend {
	if image != "" {
		b.Image, b.PullPolicy = image, "Never"
	}
	preload := []string{}
	var args []string
	for i := 0; i < len(b.Args); i++ {
		if b.Args[i] == "-c" && i+1 < len(b.Args) {
			if v, ok := strings.CutPrefix(b.Args[i+1], "shared_preload_libraries="); ok {
				preload = preload[:0]
				for _, l := range strings.Split(strings.Trim(v, `'"`), ",") {
					if l = strings.TrimSpace(l); l != "" {
						preload = append(preload, l)
					}
				}
				i++
				continue
			}
		}
		args = append(args, b.Args[i])
	}
	have := map[string]bool{}
	for _, l := range preload {
		have[l] = true
	}
	// alloydb_scann's settings and google_columnar_engine's flags and
	// columnar scans (#2317) are its libraries', preloaded as AlloyDB
	// preloads google_columnar_engine; so are google_plan_management's
	// plan repository and steering and parameterized_views' hooks, each
	// idle until its flag (google_plan_management.enabled,
	// parameterized_views.enabled, both restarting the server) is on.
	for _, l := range []string{"google_ml_integration", "alloydb_scann", "google_columnar_engine", "google_plan_management", "parameterized_views"} {
		if !have[l] {
			preload = append(preload, l)
			have[l] = true
		}
	}
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	if gateway != "" {
		gateway += MLServerPath + server
	}
	b.Args = append(args, "-c", "shared_preload_libraries="+strings.Join(preload, ","), "-c", "cloudburrow.ml_gateway="+gateway,
		"-c", "cloudburrow.ml_server="+server, "-c", "cloudburrow.ml_project="+project, "-c", "cloudburrow.ml_location="+location,
		"-c", fmt.Sprintf("cloudburrow.ml_vcpus=%d", cpus))
	return b
}
