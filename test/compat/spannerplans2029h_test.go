//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	sp "cloud.google.com/go/spanner/apiv1"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSpannerQueryOptimizerVersion (#2029) drives the official Go client
// with a query's optimizer version, in both dialects, as Google documents
// it (Manage the query optimizer and Query optimizer versions, read
// 2026-12-01; spanner.proto's QueryOptions): a query that sets none runs
// with the default version, 8, and PROFILE's query statistics report it as
// optimizer_version; a query option of 7 reports 7, `latest` and
// `latest_version` the latest, 9, and `default_version` 8, in PROFILE and
// WITH_PLAN_AND_STATS, unary and streaming, and when the client sets it for
// every query (ClientConfig.QueryOptions, what SPANNER_OPTIMIZER_VERSION
// sets); a version out of range fails the query in every mode with
// INVALID_ARGUMENT, "Query optimizer version: 10 is not supported", over
// gRPC and REST, where the emulator ran it. The OPTIMIZER_VERSION statement
// hint wins over the query option (#2369, TestSpannerOptimizerOptions2369).
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerQueryOptimizerVersion(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	rest := h.Endpoint(EnvSpannerREST)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	for _, pg := range []bool{false, true} {
		dialect, dbID := "GoogleSQL", "optvgsql"
		if pg {
			dialect, dbID = "PostgreSQL", "optvpg"
		}
		t.Run(dialect, func(t *testing.T) {
			client := plansDB(t, ctx, addr, h.Project(), dbID, pg)
			sql := "SELECT LastName FROM Singers WHERE SingerId = 1"
			if pg {
				sql = "SELECT lastname FROM singers WHERE singerid = 1"
			}
			opts := func(mode sppb.ExecuteSqlRequest_QueryMode, v string) spanner.QueryOptions {
				o := spanner.QueryOptions{Mode: &mode}
				if v != "" {
					o.Options = &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: v}
				}
				return o
			}
			run := func(c *spanner.Client, o spanner.QueryOptions) (map[string]any, int, error) {
				it := c.Single().QueryWithOptions(ctx, spanner.Statement{SQL: sql}, o)
				defer it.Stop()
				n := 0
				for {
					_, err := it.Next()
					if err == iterator.Done {
						return it.QueryStats, n, nil
					}
					if err != nil {
						return nil, n, err
					}
					n++
				}
			}
			for _, c := range []struct{ opt, want string }{
				{"", "8"}, {"7", "7"}, {"1", "1"}, {"9", "9"}, {"latest", "9"}, {"latest_version", "9"}, {"default_version", "8"},
			} {
				for _, mode := range []sppb.ExecuteSqlRequest_QueryMode{sppb.ExecuteSqlRequest_PROFILE, sppb.ExecuteSqlRequest_WITH_PLAN_AND_STATS} {
					qs, n, err := run(client, opts(mode, c.opt))
					if err != nil || n != 1 || qs["optimizer_version"] != c.want {
						t.Errorf("%s with optimizer version %q: %d rows, err %v, optimizer_version %v; want 1 row and %s", mode, c.opt, n, err, qs["optimizer_version"], c.want)
					}
				}
			}
			// PLAN has no query statistics
			if qs, _, err := run(client, opts(sppb.ExecuteSqlRequest_PLAN, "7")); err != nil || qs["optimizer_version"] != nil {
				t.Errorf("PLAN: err %v, query statistics %v; want none", err, qs)
			}
			// unary ExecuteSql: the client's AnalyzeQuery
			if _, err := client.Single().AnalyzeQuery(ctx, spanner.Statement{SQL: sql}); err != nil {
				t.Errorf("AnalyzeQuery: %v", err)
			}
			// the version the client sets for every query
			cc, err := localclient.SpannerWithConfig(ctx, client.DatabaseName(), spanner.ClientConfig{
				QueryOptions: spanner.QueryOptions{Options: &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: "6"}}}, spannerOpts(addr)...)
			if err != nil {
				t.Fatalf("localclient.SpannerWithConfig: %v", err)
			}
			defer cc.Close()
			if qs, _, err := run(cc, opts(sppb.ExecuteSqlRequest_PROFILE, "")); err != nil || qs["optimizer_version"] != "6" {
				t.Errorf("a client set to version 6: err %v, optimizer_version %v; want 6", err, qs["optimizer_version"])
			}
			// a query's own option wins over the client's
			if qs, _, err := run(cc, opts(sppb.ExecuteSqlRequest_PROFILE, "5")); err != nil || qs["optimizer_version"] != "5" {
				t.Errorf("a query option of 5 on a client set to 6: err %v, optimizer_version %v; want 5", err, qs["optimizer_version"])
			}

			for _, v := range []string{"10", "0"} {
				for _, mode := range []sppb.ExecuteSqlRequest_QueryMode{sppb.ExecuteSqlRequest_NORMAL, sppb.ExecuteSqlRequest_PLAN,
					sppb.ExecuteSqlRequest_PROFILE, sppb.ExecuteSqlRequest_WITH_STATS} {
					_, _, err := run(client, opts(mode, v))
					if spanner.ErrCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "Query optimizer version: "+v+" is not supported") {
						t.Errorf("%s with optimizer version %s: %v; want INVALID_ARGUMENT, Query optimizer version: %s is not supported", mode, v, err, v)
					}
				}
			}
			// DML in a read-write transaction fails the same way
			_, err = client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
				upd := "UPDATE Singers SET LastName = 'x' WHERE SingerId = 1"
				if pg {
					upd = "UPDATE singers SET lastname = 'x' WHERE singerid = 1"
				}
				_, err := tx.UpdateWithOptions(ctx, spanner.Statement{SQL: upd}, spanner.QueryOptions{Options: &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: "10"}})
				return err
			})
			if spanner.ErrCode(err) != codes.InvalidArgument {
				t.Errorf("UPDATE with optimizer version 10: %v; want INVALID_ARGUMENT", err)
			}

			// REST executeSql, NORMAL mode, through the official REST client:
			// the front checks the version too
			rc, err := sp.NewRESTClient(ctx, option.WithEndpoint(rest), option.WithoutAuthentication())
			if err != nil {
				t.Fatalf("spanner.NewRESTClient: %v", err)
			}
			defer rc.Close()
			sess, err := rc.CreateSession(ctx, &sppb.CreateSessionRequest{Database: client.DatabaseName()})
			if err != nil {
				t.Fatalf("REST CreateSession: %v", err)
			}
			for v, ok := range map[string]bool{"10": false, "8": true} {
				rs, err := rc.ExecuteSql(ctx, &sppb.ExecuteSqlRequest{Session: sess.GetName(), Sql: sql,
					QueryOptions: &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: v}})
				if ok && (err != nil || len(rs.GetRows()) != 1) {
					t.Errorf("REST ExecuteSql with optimizer version %s: %v, %v; want 1 row", v, rs, err)
				}
				if !ok && (status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "Query optimizer version: 10 is not supported")) {
					t.Errorf("REST ExecuteSql with optimizer version %s: %v; want INVALID_ARGUMENT, Query optimizer version: 10 is not supported", v, err)
				}
			}

			// the statement hint wins over the query option (#2369)
			hint := "@{OPTIMIZER_VERSION=7} " + sql
			if pg {
				hint = "/*@OPTIMIZER_VERSION=7*/ " + sql
			}
			it := client.Single().QueryWithOptions(ctx, spanner.Statement{SQL: hint}, opts(sppb.ExecuteSqlRequest_PROFILE, "5"))
			for {
				_, err = it.Next()
				if err != nil {
					break
				}
			}
			it.Stop()
			if err != iterator.Done || it.QueryStats["optimizer_version"] != "7" {
				t.Errorf("the OPTIMIZER_VERSION hint 7 over the query option 5: %v, optimizer_version %v; want 7", err, it.QueryStats["optimizer_version"])
			}
		})
	}
}
