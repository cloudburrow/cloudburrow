package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/unserved"
)

// bq's flags file (#3441).
//
// bq reads its global flags from the file BIGQUERYRC names, before those on
// its command line. Its gcloud wrapper reads gcloud's properties, the
// BigQuery endpoint override among them, only from `gcloud config
// config-helper` (or `gcloud config list` with --nouse_google_auth), and
// config-helper fails without an account; bq then carries on at
// bigquery.googleapis.com. Before #3413 gcloud held no credential here, so
// bq refused for want of an account. Since gcloud has the instance's
// credential (CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE, gcloud-setup's
// auth/credential_file_override), the wrapper passes bq that credential's
// token, and a plain `bq ls` sent it to Google.
//
// So the instance writes bq a flags file of its own: --api, this instance's
// BigQuery (or, when BigQuery is not served, its local refusal, so bq fails
// here rather than at Google) and --project_id. A flag on the command line
// still wins. bq authenticates with the gcloud credential it already
// reads, refreshed at this instance's token endpoint: no access token is
// written to the file.

// bigqueryRCName is the flags file's name in the instance directory.
const bigqueryRCName = "bigqueryrc"

// bigqueryAPI is the endpoint bq is given: this instance's BigQuery, or the
// local refusal when it is not served.
func bigqueryAPI(cfg config.Config) string {
	if serviceEnabled(cfg, config.ServiceBigQuery) && cfg.Endpoints.BigQuery != 0 {
		return "http://" + net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.BigQuery))
	}
	return strings.TrimSuffix(unserved.URL(refusalBase(cfg), "bigquery"), "/")
}

// bigqueryRC is the flags file's content.
func bigqueryRC(cfg config.Config, project string) string {
	return fmt.Sprintf("--api=%s\n--project_id=%s\n", bigqueryAPI(cfg), project)
}

// writeBigqueryRC writes the flags file in the instance directory and
// returns its path.
func writeBigqueryRC(cfg config.Config, project string) (string, error) {
	dir := cfg.InstanceDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, bigqueryRCName)
	if err := os.WriteFile(path, []byte(bigqueryRC(cfg, project)), 0o644); err != nil {
		return "", fmt.Errorf("write bq's flags file: %w", err)
	}
	return path, nil
}

// gcloudSetupEnvNames are the variables of `env`'s that gcloud-setup
// exports beside the configuration's name, because no gcloud configuration
// can set them and bq needs them (#3441):
//
//   - BIGQUERYRC: bq reads no gcloud property without an account, so only
//     its flags file can name this instance's BigQuery.
//   - GCE_METADATA_ROOT, and GCE_METADATA_HOST and GCE_METADATA_IP, which
//     the libraries that read those instead consult: bq's launcher
//     (bin/bootstrapping/bq.py) calls gce.Metadata() to ask whether the
//     account is a GCE service account, and gce_cache asks the metadata
//     server at GCE_METADATA_ROOT, metadata.google.internal by default,
//     whatever core/check_gce_metadata says. gcloud's own commands skip that
//     probe because metrics/environment is set; bq's launcher does not.
var gcloudSetupEnvNames = []string{"BIGQUERYRC", "GCE_METADATA_ROOT", "GCE_METADATA_HOST", "GCE_METADATA_IP"}

// gcloudSetupEnv is what gcloud-setup exports for cfg, taken from envVars,
// the function `env` exports from, so the two cannot drift, with bq's flags
// file at rc.
func gcloudSetupEnv(cfg config.Config, rc string) []envVar {
	have := map[string]envVar{"BIGQUERYRC": {Name: "BIGQUERYRC", Value: rc}}
	for _, v := range envVars(cfg, cfg.DefaultProject(), "") {
		have[v.Name] = v
	}
	var out []envVar
	for _, n := range gcloudSetupEnvNames {
		if v, ok := have[n]; ok && v.Value != "" {
			out = append(out, envVar{Name: n, Value: v.Value})
		}
	}
	return out
}

// gcloudSetupRecordName is the file in the instance directory where
// gcloud-setup records what it exported, for gcloud-teardown to unset
// exactly those values even if the instance's ports have changed since.
const gcloudSetupRecordName = "gcloud-setup.env"

func writeGcloudSetupRecord(cfg config.Config, vars []envVar) error {
	var b strings.Builder
	for _, v := range vars {
		fmt.Fprintf(&b, "%s=%s\n", v.Name, v.Value)
	}
	return os.WriteFile(filepath.Join(cfg.InstanceDir(), gcloudSetupRecordName), []byte(b.String()), 0o644)
}

// gcloudSetupRecorded is what gcloud-setup last exported for cfg, or, with
// no record, what it would export now.
func gcloudSetupRecorded(cfg config.Config) []envVar {
	b, err := os.ReadFile(filepath.Join(cfg.InstanceDir(), gcloudSetupRecordName))
	if err != nil {
		return gcloudSetupEnv(cfg, filepath.Join(cfg.InstanceDir(), bigqueryRCName))
	}
	var out []envVar
	for _, line := range strings.Split(string(b), "\n") {
		if n, v, ok := strings.Cut(line, "="); ok && n != "" {
			out = append(out, envVar{Name: n, Value: v})
		}
	}
	return out
}
