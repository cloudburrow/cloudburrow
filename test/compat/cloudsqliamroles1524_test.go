//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	"golang.org/x/oauth2"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLIAMDatabaseRoles1524: database roles for IAM users, through
// the official google.golang.org/api/sqladmin/v1, cloudsqlconn (pgx v5 and
// MySQL drivers), iam/credentials and resourcemanager clients, on a
// POSTGRES_17 and a MYSQL_8_4 instance with the IAM flag on, as Google's
// add-manage-iam-users pages assign them (users.insert's databaseRoles,
// users.update's databaseRoles[] and revokeExistingRoles):
//
//   - a CLOUD_IAM_SERVICE_ACCOUNT user inserted with a custom role signs in
//     with WithIAMAuthN, reads the table the role may read, and cannot
//     write it;
//   - one inserted without roles cannot read it; users.update with the
//     role then lets it, and users.update with revokeExistingRoles and no
//     role takes it away again;
//   - a role that does not exist is 400 for an IAM user too.
//
// covers: sql.users.insert, sql.users.update, sql.instances.insert, sql.connect.generateEphemeral
func TestCloudSQLIAMDatabaseRoles1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	project := iamProject(t, h, "sqlroles-")
	reader := newIAMPrincipalIn(t, h, envSQLResourceManager, project, "sqlrd", sqlInstanceUserRole)
	later := newIAMPrincipalIn(t, h, envSQLResourceManager, project, "sqllt", sqlInstanceUserRole)
	sfx := time.Now().UnixNano() % 1e6

	type engine struct {
		name, version, flag string
		mysql               bool
	}
	var engines []engine
	if os.Getenv(EnvCloudSQL) != "" {
		engines = append(engines, engine{"postgres", "POSTGRES_17", "cloudsql.iam_authentication", false})
	}
	if os.Getenv(EnvMySQL) != "" {
		engines = append(engines, engine{"mysql", "MYSQL_8_4", "cloudsql_iam_authentication", true})
	}
	dbName := func(email string, mysql bool) string {
		if mysql {
			n, _, _ := strings.Cut(email, "@")
			return n
		}
		return strings.TrimSuffix(email, ".gserviceaccount.com")
	}
	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			h := h.For(t)
			inst := fmt.Sprintf("iamroles-%s-%d", eng.name[:2], sfx)
			in := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: inst, DatabaseVersion: eng.version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
					DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: eng.flag, Value: "on"}}}})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()

			// The role and what it may read, made by the instance's root.
			e := sqlEngine{mysql: eng.mysql}
			root := e.root(t, h, in.ConnectionName)
			table := "t1524"
			setup := []string{"CREATE TABLE t1524 (x int)", "INSERT INTO t1524 VALUES (7)", "CREATE ROLE reader1524",
				"GRANT SELECT ON t1524 TO reader1524"}
			if eng.mysql {
				table = "d1524.t1524"
				setup = []string{"CREATE DATABASE d1524", "CREATE TABLE d1524.t1524 (x int)", "INSERT INTO d1524.t1524 VALUES (7)",
					"CREATE ROLE 'reader1524'", "GRANT SELECT ON d1524.t1524 TO 'reader1524'"}
			}
			for _, q := range setup {
				if _, err := root.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}

			insert := func(p *iamPrincipal, roles ...string) error {
				op, err := svc.Users.Insert(project, inst, &sqladmin.User{Name: p.email, Type: "CLOUD_IAM_SERVICE_ACCOUNT", DatabaseRoles: roles}).Do()
				if err == nil {
					waitSQLOp(t, svc, project, op)
				}
				return err
			}
			_, err := svc.Users.Insert(project, inst, &sqladmin.User{Name: "nobody-" + reader.email, Type: "CLOUD_IAM_SERVICE_ACCOUNT",
				DatabaseRoles: []string{"no_such_role_1524"}}).Do()
			wantHTTP(t, "users.insert of an IAM user with a role that does not exist", err, 400)
			if err := insert(reader, "reader1524"); err != nil {
				t.Fatalf("users.insert of %s with reader1524: %v", reader.email, err)
			}
			if err := insert(later); err != nil {
				t.Fatalf("users.insert of %s: %v", later.email, err)
			}

			n := 0
			// run signs in as p with WithIAMAuthN and runs q.
			run := func(p *iamPrincipal, q string) (int, error) {
				n++
				drv := fmt.Sprintf("cloudsql-iamroles-%s-%d-%d", eng.name, sfx, n)
				api := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "cloudburrow", Expiry: time.Now().Add(time.Hour)})
				login := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: p.token, Expiry: time.Now().Add(50 * time.Minute)})
				opts := connectorDialOptions(h, cloudsqlconn.WithIAMAuthN(), cloudsqlconn.WithIAMAuthNTokenSources(api, login))
				user := dbName(p.email, eng.mysql)
				var db *sql.DB
				if eng.mysql {
					cleanup, err := cloudsqlmysql.RegisterDriver(drv, opts...)
					if err != nil {
						return 0, err
					}
					defer cleanup()
					db, err = sql.Open(drv, fmt.Sprintf("%s@%s(%s)/", user, drv, in.ConnectionName))
					if err != nil {
						return 0, err
					}
				} else {
					cleanup, err := pgxv5.RegisterDriver(drv, opts...)
					if err != nil {
						return 0, err
					}
					defer cleanup()
					db, err = sql.Open(drv, fmt.Sprintf("host=%s user=%s dbname=postgres sslmode=disable", in.ConnectionName, user))
					if err != nil {
						return 0, err
					}
				}
				defer db.Close()
				if !strings.HasPrefix(q, "SELECT") {
					_, err := db.ExecContext(ctx, q)
					return 0, err
				}
				var x int
				err := db.QueryRowContext(ctx, q).Scan(&x)
				return x, err
			}
			read := "SELECT x FROM " + table
			denied := func(what string, err error) {
				t.Helper()
				if err == nil {
					t.Errorf("%s: succeeded; want the server's permission error", what)
				} else if s := err.Error(); !strings.Contains(s, "permission denied") && !strings.Contains(s, "command denied") {
					t.Errorf("%s: %v; want the server's permission error", what, err)
				}
			}
			if x, err := run(reader, read); err != nil || x != 7 {
				t.Errorf("%s (reader1524) reads %s: %d, %v; want 7", reader.email, table, x, err)
			}
			_, err = run(reader, "INSERT INTO "+table+" VALUES (8)")
			denied(reader.email+" writes "+table, err)
			_, err = run(later, read)
			denied(later.email+" (no roles) reads "+table, err)

			op, err := svc.Users.Update(project, inst, &sqladmin.User{}).Name(dbName(later.email, eng.mysql)).DatabaseRoles("reader1524").Do()
			if err != nil {
				t.Fatalf("users.update of %s with databaseRoles reader1524: %v", later.email, err)
			}
			waitSQLOp(t, svc, project, op)
			if x, err := run(later, read); err != nil || x != 7 {
				t.Errorf("%s reads %s once given reader1524: %d, %v; want 7", later.email, table, x, err)
			}
			op, err = svc.Users.Update(project, inst, &sqladmin.User{}).Name(dbName(later.email, eng.mysql)).RevokeExistingRoles(true).Do()
			if err != nil {
				t.Fatalf("users.update of %s with revokeExistingRoles: %v", later.email, err)
			}
			waitSQLOp(t, svc, project, op)
			_, err = run(later, read)
			denied(later.email+" reads "+table+" once its roles were revoked", err)
		})
	}
}
