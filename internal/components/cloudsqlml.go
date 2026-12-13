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

// Cloud SQL for PostgreSQL's google_ml_integration (#2420, #2429).
// Google's extensions page gives Cloud SQL's version as 1.4.3 on
// PostgreSQL 12 and later; model-endpoint-register-model installs 1.4.2
// (CREATE EXTENSION google_ml_integration VERSION '1.4.2', ALTER EXTENSION
// ... UPDATE TO '1.4.2'), and the release notes upgrade 1.4.2 to 1.4.3
// (2025-09-09) (all read 2026-12-05). The image built here, from its
// version's image, has both, from CloudSQLMLScript: the core of AlloyDB's
// google_ml_integration (alloydbml/, #2285) cut down to Cloud SQL's
// documented surface (embedding, ml_predict_row, model endpoint management:
// google_ml.create_model, alter_model, drop_model, list_model, the
// secrets, google_ml.embedding and predict_row, model_info_view), under
// Cloud SQL's names, with model endpoint management off until
// google_ml_integration.enable_model_support is on and every call refused
// while cloudsql.enable_google_ml_integration is off (cloudsqlml/). The
// calls go to the same model gateway as AlloyDB's, which answers from the
// instance's local Agent Platform models and never calls Google.
// AlloyDB's other extensions (alloydbgoogle/) are not built in: Cloud SQL
// has none of them.

//go:embed cloudsqlml/cloudsql.sql
var cloudSQLMLTail []byte

//go:embed cloudsqlml/models.sql
var cloudSQLMLModels string

// CloudSQLMLVersion is the google_ml_integration version Cloud SQL's image
// makes by default (docs.cloud.google.com/sql/docs/postgres/extensions,
// re-read 2026-12-05).
const CloudSQLMLVersion = "1.4.3"

// CloudSQLMLVersions are the versions the image offers, oldest first.
// What 1.4.3 changed over 1.4.2 is not documented (UNVERIFIED, release
// notes re-read 2026-12-05): both have the same SQL here, and the update
// script between them changes nothing.
var CloudSQLMLVersions = []string{"1.4.2", CloudSQLMLVersion}

// cloudSQLMLCut replaces the text of AlloyDB's script from start (which
// must occur once) up to end (exclusive; "" is start's own line) with
// repl.
type cloudSQLMLCut struct{ start, end, repl string }

var cloudSQLMLCuts = []cloudSQLMLCut{
	{"-- CloudBurrow's google_ml_integration " + AlloyDBMLVersion, "\\echo Use",
		"-- CloudBurrow's google_ml_integration 1.4.x for Cloud SQL for PostgreSQL\n" +
			"-- (#2420, #2429): the core of its AlloyDB script (#2285) cut down to the\n" +
			"-- surface docs.cloud.google.com/sql/docs/postgres/model-endpoint-management-reference,\n" +
			"-- invoke-online-predictions and work-with-vectors document (read\n" +
			"-- 2026-12-05). Every model call goes through google_ml.cloudburrow_post to\n" +
			"-- CloudBurrow's model gateway (cloudburrow.ml_gateway), which answers\n" +
			"-- Vertex AI URLs from the instance's local Agent Platform models, calls\n" +
			"-- only endpoints on this machine or its private networks, and never calls\n" +
			"-- Google. CloudBurrow's own code (Apache-2.0).\n\n"},
	// No ai schema: its functions are AlloyDB's.
	{"CREATE SCHEMA ai;\n", "", ""},
	// The one pre-registered model model-endpoint-management-reference
	// names: "the textembedding-gecko@001 model is pre-registered".
	{"-- The models registered for every cluster", "-- The Vertex AI URL of a resource path",
		"-- The model registered for every instance (model-endpoint-management-reference,\n" +
			"-- read 2026-12-05): usable without create_model.\n" +
			"CREATE FUNCTION google_ml._preregistered() RETURNS TABLE (model_id varchar(100), model_provider text, model_type text, model_qualified_name text)\n" +
			"  LANGUAGE sql IMMUTABLE AS $$\n" +
			"  VALUES ('textembedding-gecko@001'::varchar(100), 'google', 'text_embedding', 'textembedding-gecko@001')\n" +
			"  $$;\n\n"},
	// AlloyDB's model_qualified_name_of: not Cloud SQL's.
	{"-- A model's qualified name (register-model-endpoint's Cohere example).", "-- Tells the gateway", ""},
	// model_type: "text_embedding" or "generic" (the reference).
	{"  IF m.model_type NOT IN ('text_embedding', 'multimodal_embedding', 'reranking', 'generic', 'llm', 'ts_forecasting') THEN\n",
		"  IF m.model_type = 'generic' AND",
		"  IF m.model_type NOT IN ('text_embedding', 'generic') THEN\n" +
			"    RAISE EXCEPTION 'model_type must be text_embedding or generic, not \"%\"', m.model_type\n" +
			"      USING ERRCODE = 'invalid_parameter_value';\n  END IF;\n"},
	// create_model and alter_model with Cloud SQL's ten parameters.
	{"CREATE PROCEDURE google_ml.create_model(", "CREATE PROCEDURE google_ml.drop_model(", ""},
	// google_ml.embedding(model_id, contents): the tail's.
	{"CREATE FUNCTION google_ml.embedding(model_id varchar(100), content text)", "-- public.embedding:", ""},
}

// cloudSQLMLRenames are AlloyDB's names and the Cloud SQL ones that take
// their place; functions Cloud SQL does not document become internal.
var cloudSQLMLRenames = []string{
	"alloydb_service_agent_iam", "cloudsql_service_agent_iam",
	"google_ml.generate_model_request_url(", "google_ml._request_url(",
	"google_ml.vertexai_text_embedding_", "google_ml._vertexai_text_embedding_",
	"_require('enable_model_support', true,", "_require('enable_model_support', false,",
	"CREATE FUNCTION google_ml._call(", "CREATE FUNCTION google_ml._cloudsql_call(",
}

// CloudSQLMLScript is google_ml_integration's install script of Cloud SQL's
// 1.4.x: AlloyDB's script up to its multimodal embeddings (what follows
// is AlloyDB AI's alone: ai.*, auto embeddings, optimized functions), cut
// and renamed, then Cloud SQL's procedures and tail.
func CloudSQLMLScript() (string, error) {
	b, err := alloyDBMLFiles.ReadFile("alloydbml/google_ml_integration--" + AlloyDBMLVersion + ".sql")
	if err != nil {
		return "", err
	}
	s := string(b)
	i := strings.Index(s, "-- Multimodal embeddings")
	if i < 0 {
		return "", fmt.Errorf("AlloyDB's script has no multimodal embeddings section")
	}
	s = s[:i]
	for _, c := range cloudSQLMLCuts {
		if strings.Count(s, c.start) != 1 {
			return "", fmt.Errorf("AlloyDB's script has %d of %q", strings.Count(s, c.start), c.start)
		}
		a := strings.Index(s, c.start)
		e := a + len(c.start)
		if c.end != "" {
			n := strings.Index(s[a:], c.end)
			if n < 0 {
				return "", fmt.Errorf("AlloyDB's script has no %q after %q", c.end, c.start)
			}
			e = a + n
		}
		s = s[:a] + c.repl + s[e:]
	}
	for i := 0; i < len(cloudSQLMLRenames); i += 2 {
		if !strings.Contains(s, cloudSQLMLRenames[i]) {
			return "", fmt.Errorf("AlloyDB's script has no %q", cloudSQLMLRenames[i])
		}
		s = strings.ReplaceAll(s, cloudSQLMLRenames[i], cloudSQLMLRenames[i+1])
	}
	// create_model and alter_model go where AlloyDB's were, before drop_model.
	d := strings.Index(s, "CREATE PROCEDURE google_ml.drop_model(")
	s = s[:d] + cloudSQLMLModels + s[d:]
	return s + "\n" + string(cloudSQLMLTail), nil
}

// cloudSQLMLControl is the extension's control file: AlloyDB's, defaulting
// to CloudSQLMLVersion.
func cloudSQLMLControl() ([]byte, error) {
	b, err := alloyDBMLFiles.ReadFile("alloydbml/google_ml_integration.control")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "default_version") {
			l = "default_version = '" + CloudSQLMLVersion + "'"
		}
		out = append(out, l)
	}
	return []byte("# Cloud SQL's google_ml_integration (#2420, #2429), CloudBurrow's.\n" + strings.Join(out, "\n")), nil
}

// CloudSQLMLDockerfile builds google_ml_integration's CloudSQLMLVersions
// into a PostgreSQL image, BASE, from the build context's google_ml/
// (AlloyDB's C sources and Makefile, with CloudSQLMLScript's scripts).
// PostgreSQL 12 has no trusted extensions, so there only a superuser
// (CloudBurrow's management role, or a cloudsqlsuperuser member that is
// one) creates it. The build tools are removed after.
const CloudSQLMLDockerfile = `ARG BASE=postgres
FROM ${BASE}
COPY google_ml/ /tmp/google_ml/
RUN set -eux; \
    apk add --no-cache libcurl; \
    apk add --no-cache --virtual .google-ml-build build-base curl-dev; \
    cd /tmp/google_ml; \
    if [ "$PG_MAJOR" = 12 ]; then sed -i '/^trusted/d' google_ml_integration.control; sed -i 's/@extowner@/CURRENT_USER/g' google_ml_integration--*.sql; fi; \
    make -C /tmp/google_ml USE_PGXS=1 with_llvm=no install; \
    cd /; rm -rf /tmp/google_ml; \
    apk del --no-network .google-ml-build
`

type cloudSQLMLFile struct {
	name string
	data []byte
}

// cloudSQLMLFiles are google_ml/'s files: AlloyDB's C sources and Makefile,
// Cloud SQL's control file, an install script of each CloudSQLMLVersions
// and the update scripts between them.
func cloudSQLMLFiles() ([]cloudSQLMLFile, error) {
	names, err := alloyDBMLSources()
	if err != nil {
		return nil, err
	}
	var out []cloudSQLMLFile
	for _, n := range names {
		if strings.HasSuffix(n, ".sql") {
			continue
		}
		b, err := alloyDBMLFiles.ReadFile("alloydbml/" + n)
		if err != nil {
			return nil, err
		}
		if n == "google_ml_integration.control" {
			if b, err = cloudSQLMLControl(); err != nil {
				return nil, err
			}
		}
		out = append(out, cloudSQLMLFile{n, b})
	}
	script, err := CloudSQLMLScript()
	if err != nil {
		return nil, err
	}
	for i, v := range CloudSQLMLVersions {
		out = append(out, cloudSQLMLFile{"google_ml_integration--" + v + ".sql", []byte(script)})
		if i > 0 {
			out = append(out, cloudSQLMLFile{"google_ml_integration--" + CloudSQLMLVersions[i-1] + "--" + v + ".sql",
				[]byte("-- google_ml_integration " + CloudSQLMLVersions[i-1] + " to " + v + " (#2429): the same SQL here (UNVERIFIED, re-read 2026-12-05: docs.cloud.google.com/sql/docs/postgres/release-notes does not say what changed).\n" +
					"\\echo Use \"ALTER EXTENSION google_ml_integration UPDATE TO '" + v + "'\" to load this file. \\quit\n")})
		}
	}
	return out, nil
}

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
	files, err := cloudSQLMLFiles()
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := add("google_ml/"+f.name, f.data); err != nil {
			return nil, err
		}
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
	return CloudSQLMLBuildRelease(version, "")
}

// CloudSQLMLReleaseImage is the image a server of version on maintenance
// version mv runs (#2416): mv's release's image, or the version's own
// (its newest release's) for "" or a maintenance version it has not.
func CloudSQLMLReleaseImage(version, mv string) string {
	if img := CloudSQLMaintenanceImage(version, mv); img != "" {
		return img
	}
	return CloudSQLVersionImages[version]
}

// CloudSQLMLBuildRelease is CloudSQLMLBuild over the image of version's
// maintenance version mv (CloudSQLMLReleaseImage), so a server on an
// older release keeps that release's minor version with the extension
// (#2432): "the current software version on the instance" is its
// maintenanceVersion's, and its databaseInstalledVersion that minor. The
// newest release's tag is CloudSQLMLBuild's.
func CloudSQLMLBuildRelease(version, mv string) (tag string, args []string, ok bool) {
	base := CloudSQLMLReleaseImage(version, mv)
	major := strings.TrimPrefix(version, "POSTGRES_")
	if !strings.HasPrefix(version, "POSTGRES_") || base == "" || version == "POSTGRES_9_6" || major == "10" || major == "11" {
		return "", nil, false
	}
	h := sha256.New()
	h.Write([]byte(CloudSQLMLDockerfile))
	files, _ := cloudSQLMLFiles()
	for _, f := range files {
		h.Write([]byte{0})
		h.Write([]byte(f.name))
		h.Write([]byte{0})
		h.Write(f.data)
	}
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

// WithCloudSQLMLOff runs b from image, a build of CloudSQLMLBuild's, for a
// server without settings.enableGoogleMlIntegration (#2429): Google's
// extensions page lists google_ml_integration on PostgreSQL 12 and later
// with no condition, and integrate-cloud-sql-with-vertex-ai's
// troubleshooting table answers a call without the setting "Failed to
// connect to remote host: Connection refused." (read 2026-12-05). So the
// extension stays installable and installed, nothing is preloaded, and
// no model gateway is set.
func WithCloudSQLMLOff(b Backend, image string) Backend {
	b.Image, b.PullPolicy = image, "Never"
	return b
}
