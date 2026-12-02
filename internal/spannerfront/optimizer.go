package spannerfront

import (
	"strconv"
	"strings"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The query optimizer version (#2029). Google documents it on Query
// optimizer versions (<https://docs.cloud.google.com/spanner/docs/query-optimizer/versions>,
// read 2026-12-01: versions 1 to 9, "The current default version is 8",
// 9 the latest) and Manage the query optimizer
// (<https://docs.cloud.google.com/spanner/docs/query-optimizer/manage-query-optimizer>,
// read 2026-12-01): a query takes the version of its statement hint, else
// its client query option, else the database option, else Spanner's
// default; `latest_version` is the latest version and `default_version`
// the default; "If the version you specify is out of range, the query
// fails", with "Query optimizer version: 10 is not supported"; and "set
// --query-mode=PROFILE to see the version" in gcloud, where it is the
// query statistics' optimizer_version (a string, "8" and "7" in Spanner's
// PROFILE captures, planscan.go). ExecuteSqlRequest.QueryOptions'
// optimizer_version (spanner.proto) adds `latest` and says an invalid
// version "fails with an INVALID_ARGUMENT error".
//
// Measured on the emulator (1.5.58 and CloudBurrow's patched build,
// 2026-12-01): it takes any query option value (10, abc) and ignores it,
// refuses the OPTIMIZER_VERSION statement hint in both dialects
// ("Unsupported hint: OPTIMIZER_VERSION."), and has no optimizer_version
// database option ("Option: optimizer_version is unknown."). The front
// enforces the query option's values in every mode, and since #2369
// (optimizer2369.go) serves the hint and the database option too: a
// query's version is its hint's, else its query option's, else the
// database option's, else the default. The engine has one evaluator and no
// optimizer, so the version is the one in effect for the query, as Spanner
// reports it; it changes no plan here (docs/gaps.md).
const (
	optimizerVersionDefault = 8
	optimizerVersionLatest  = 9
)

// optimizerVersion is the optimizer version a query runs with, from its
// query option, or the error Spanner fails it with.
func optimizerVersion(req *spannerpb.ExecuteSqlRequest) (string, error) {
	v := strings.TrimSpace(req.GetQueryOptions().GetOptimizerVersion())
	switch strings.ToLower(v) {
	case "":
		return strconv.Itoa(optimizerVersionDefault), nil
	case "latest", "latest_version":
		return strconv.Itoa(optimizerVersionLatest), nil
	case "default_version":
		return strconv.Itoa(optimizerVersionDefault), nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > optimizerVersionLatest {
		// the message Google's page gives for a version out of range; for
		// a value that is no number the message is
		// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/query-optimizer/manage-query-optimizer>: none given)
		return "", status.Errorf(codes.InvalidArgument, "Query optimizer version: %s is not supported", v)
	}
	return strconv.Itoa(n), nil
}
