//go:build compat

package compat

// oracle_fdw 1.2, opt-in (#2316). Google's extensions page lists oracle_fdw
// 1.2 on every AlloyDB instance; it links Oracle Instant Client, whose
// terms only the end user may accept, so CloudBurrow builds it only for a
// cluster created under the user's acceptance (`cloudburrow up
// --accept-oracle-instant-client-terms`, its environment variable, or the
// console's checkbox and its request header). Nobody, these tests and CI
// included, accepts them on anyone's behalf, and no test here sends the
// acceptance: the end-to-end behaviour of oracle_fdw is UNVERIFIED (re-read 2026-12-01)
// (docs/gaps.md). The acceptance's plumbing up to the build, which a fake
// stands in for, is cmd/cloudburrow's TestOracleFDWAcceptancePlumbedToTheBuild.

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/googleapis/gax-go/v2/callctx"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
)

// oracleTermsHeader is the opt-in's request header, CloudBurrow's own, in
// lower case (gRPC metadata keys must be).
const oracleTermsHeader = "x-cloudburrow-accept-oracle-instant-client-terms"

// TestAlloyDBOracleFDWRefusedWithoutAcceptance (#2316): with no acceptance
// of Oracle Instant Client's terms, through the official AlloyDB client
// over gRPC and REST, a header value other than Y is INVALID_ARGUMENT
// naming Oracle's terms and makes no cluster; a cluster made without the
// header has, on its primary reached through the official connector
// (alloydbconn) and pgx, no oracle_fdw: it is not in pg_available_extensions
// and CREATE EXTENSION oracle_fdw answers that it is not available, as
// before #2316, while the page's other foreign data wrappers are there.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/GetCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance
func TestAlloyDBOracleFDWRefusedWithoutAcceptance(t *testing.T) {
	h := New(t)
	if os.Getenv("CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS") == "Y" {
		t.Skip("this instance was started by a user who accepted Oracle Instant Client's terms, so the refusal is not what it answers")
	}
	clients := alloyDBClients(t, h)
	ctx := alloyDBWait(t)
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	network := "projects/" + project + "/global/networks/default"
	alloyDBPeered(t, h, project)
	suffix := time.Now().UnixNano() % 1e6
	for transport, c := range clients {
		id := fmt.Sprintf("ora-%s-%d", transport, suffix)
		for _, v := range []string{"yes", "true", "N"} {
			_, err := c.CreateCluster(callctx.SetHeaders(ctx, oracleTermsHeader, v), &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id,
				Cluster: &alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16,
					NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}}})
			if alloyDBCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "oracle.com/downloads/licenses/instant-client-lic.html") {
				t.Errorf("%s: %s: %s: %v, want INVALID_ARGUMENT naming Oracle's terms", transport, oracleTermsHeader, v, err)
			}
		}
		if _, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: loc + "/clusters/" + id}); alloyDBCode(err) != codes.NotFound {
			t.Errorf("%s: the refused cluster: %v, want NOT_FOUND", transport, err)
		}
	}

	c := clients["grpc"]
	primary := alloyDBOmniCluster(ctx, t, c, loc, network, fmt.Sprintf("ora-pg-%d", suffix), alloydbpb.DatabaseVersion_POSTGRES_16, nil)
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary, "postgres", "burrow-pw")
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_available_extensions WHERE name = 'oracle_fdw'"); n != "0" {
		t.Errorf("oracle_fdw is available without the acceptance (%s rows)", n)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_available_extensions WHERE name IN ('tds_fdw', 'postgres_fdw')"); n != "2" {
		t.Errorf("the page's other foreign data wrappers: %s of tds_fdw and postgres_fdw", n)
	}
	_, err := pg.Exec(ctx, "CREATE EXTENSION oracle_fdw")
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "0A000" || !strings.Contains(pe.Message, `extension "oracle_fdw" is not available`) {
		t.Errorf("CREATE EXTENSION oracle_fdw without the acceptance: %v, want 0A000 not available", err)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_extension WHERE extname = 'oracle_fdw'"); n != "0" {
		t.Errorf("oracle_fdw was created (%s rows)", n)
	}
}
