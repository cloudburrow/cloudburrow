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
