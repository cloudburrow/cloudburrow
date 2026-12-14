package dataproc

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
)

// TestOfflineRefusalIsFailedPrecondition2913: the refusal of `up
// --offline` to fetch what its cache lacks (#2904) fails a batch,
// session or cluster with FAILED_PRECONDITION and the refusal's own
// message, whatever wrapped it on the way (the runner's connector
// message, the HTTP answer's text); any other failure keeps UNKNOWN and
// its message.
func TestOfflineRefusalIsFailedPrecondition2913(t *testing.T) {
	refusal := "up --offline: the BigQuery connector for Spark 3.5 is not in the offline cache (expected at /s/models/spark/spark-3.5-bigquery-0.46.2.jar, from https://repo1.maven.org/x.jar). Run `cloudburrow prefetch` …"
	for _, tc := range []struct {
		name     string
		err      error
		wantMsg  string
		wantCode codes.Code
	}{
		{"connector, through the runner", &sparkproc.Unavailable{Msg: "the BigQuery connector for Spark is not available: " + refusal}, refusal, codes.FailedPrecondition},
		{"wrapped by fmt", fmt.Errorf("the cluster's node image: %w", errors.New(refusal)), refusal, codes.FailedPrecondition},
		{"bare", errors.New(refusal), refusal, codes.FailedPrecondition},
		{"image, prefetch.MissingError", &sparkproc.Unavailable{Msg: "the cluster's node image: up --offline: not in the offline cache: Dataproc 2.2's Spark image docker.io/apache/spark@sha256:ab (expected at /c/x.tar)."},
			"up --offline: not in the offline cache: Dataproc 2.2's Spark image docker.io/apache/spark@sha256:ab (expected at /c/x.tar).", codes.FailedPrecondition},
		{"other unavailable", &sparkproc.Unavailable{Msg: "docker is not on PATH"}, "Apache Spark is not available on this instance: docker is not on PATH", codes.Unknown},
		{"offline but not a missing artifact", &sparkproc.Unavailable{Msg: "up --offline: something else"}, "Apache Spark is not available on this instance: up --offline: something else", codes.Unknown},
		{"other", errors.New("exit status 1"), "exit status 1", codes.Unknown},
	} {
		msg, code := sparkFailure(tc.err)
		if msg != tc.wantMsg || code != tc.wantCode {
			t.Errorf("%s: sparkFailure = %q, %v; want %q, %v", tc.name, msg, code, tc.wantMsg, tc.wantCode)
		}
	}
}
