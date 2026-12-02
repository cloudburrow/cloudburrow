//go:build compat

package compat

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	instancepb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/api/iterator"
	"google.golang.org/genproto/googleapis/type/expr"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// TestIAMEnforcementSpannerDatabaseRoles (#2343), in the iam shard, with
// the official Go client over gRPC and a minted token, against an instance
// started with --iam-enforcement=on: a fine-grained access control user,
// as Configure fine-grained access control sets one up (re-read
// 2026-12-02), holds Cloud Spanner Fine-grained Access User
// (roles/spanner.fineGrainedAccessUser: spanner.databases.useRoleBasedAccess,
// spanner.databaseRoles.list) on the database and Cloud Spanner Database
// Role User with the console's condition, resource.type ==
// "spanner.googleapis.com/DatabaseRole" &&
// resource.name.endsWith("/hr_rep"). Without the grants a session as
// hr_rep is refused spanner.databases.useRoleBasedAccess; with them a
// query as hr_rep runs, a session as another role is refused
// spanner.databaseRoles.use (the condition is false for it), and a
// session with no role is refused the IAM permissions it lacks
// (spanner.sessions.create): fine-grained access needs no database-level
// IAM read permission.
// covers: google.spanner.v1.Spanner/BatchCreateSessions, google.spanner.admin.database.v1.DatabaseAdmin/SetIamPolicy
func TestIAMEnforcementSpannerDatabaseRoles(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	project := iamProject(t, h, "iespf-")
	p := newIAMPrincipal(t, h, project, "iespf")
	ia, err := instance.NewInstanceAdminClient(ctx, grpcAs(addr, "")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ia.Close() })
	inst := "projects/" + project + "/instances/fgac"
	op, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: "projects/" + project, InstanceId: "fgac",
		Instance: &instancepb.Instance{Config: "projects/" + project + "/instanceConfigs/emulator-config", DisplayName: "fgac", NodeCount: 1}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() { _ = ia.DeleteInstance(context.Background(), &instancepb.DeleteInstanceRequest{Name: inst}) })
	da, err := database.NewDatabaseAdminClient(ctx, grpcAs(addr, "")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = da.Close() })
	dop, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: inst, CreateStatement: "CREATE DATABASE db",
		ExtraStatements: []string{"CREATE TABLE W (Id INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (Id)"}})
	if err == nil {
		_, err = dop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateDatabase: %v", err)
	}
	db := inst + "/databases/db"
	ddl, err := da.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: []string{
		"CREATE ROLE hr_rep", "CREATE ROLE other",
		"GRANT SELECT ON TABLE W TO ROLE hr_rep", "GRANT SELECT ON TABLE W TO ROLE other"}})
	if err == nil {
		err = ddl.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("roles and grants: %v", err)
	}
	as := func(role string) func() error {
		return func() error {
			c, err := localclient.SpannerWithConfig(ctx, db, spanner.ClientConfig{DatabaseRole: role, DisableNativeMetrics: true},
				grpcAs(addr, p.token)...)
			if err != nil {
				return err
			}
			defer c.Close()
			qctx, qcancel := context.WithTimeout(ctx, 20*time.Second)
			defer qcancel()
			it := c.Single().Query(qctx, spanner.Statement{SQL: "SELECT Name FROM W"})
			defer it.Stop()
			_, err = it.Next()
			if errors.Is(err, iterator.Done) {
				err = nil
			}
			return err
		}
	}
	missing := func(what string, err error, perm string) {
		t.Helper()
		if spanner.ErrCode(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "Caller is missing IAM permission "+perm) {
			t.Errorf("%s = %v; want PERMISSION_DENIED missing %s", what, err, perm)
		}
	}
	missing("a session as hr_rep before any grant", as("hr_rep")(), "spanner.databases.useRoleBasedAccess")

	pol, err := da.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: db})
	if err != nil {
		t.Fatal(err)
	}
	member := "serviceAccount:" + p.email
	pol.Version = 3
	pol.Bindings = append(pol.Bindings,
		&iampb.Binding{Role: "roles/spanner.fineGrainedAccessUser", Members: []string{member}},
		&iampb.Binding{Role: "roles/spanner.databaseRoleUser", Members: []string{member}, Condition: &expr.Expr{
			Title:      "hr_rep",
			Expression: `(resource.type == "spanner.googleapis.com/DatabaseRole" && resource.name.endsWith("/hr_rep"))`}})
	if _, err := da.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: db, Policy: pol}); err != nil {
		t.Fatalf("SetIamPolicy: %v", err)
	}
	waitGranted(t, "a query as hr_rep with the role's IAM grants", as("hr_rep"))
	missing("a session as other (the condition is false for it)", as("other")(), "spanner.databaseRoles.use")
	missing("a session without a role", as("")(), "spanner.sessions.create")
}
