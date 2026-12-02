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

// TestCloudSQLIAMGroupDatabaseRoles1524 (#1524): an IAM group's database
// roles, with the official google.golang.org/api/sqladmin/v1 and
// cloudidentity/v1 clients, cloud.google.com/go/cloudsqlconn (pgx v5 and
// MySQL drivers) and gcloud sql users assign-roles, on PostgreSQL and MySQL
// 8.4 with the IAM flag on. Google's pages give IAM users and groups the
// same databaseRoles as built-in users ("When you create a ... user, you
// can assign the user with one or more database roles", create-manage-users
// and add-manage-iam-users, re-read 2026-12-01):
//   - users.insert of a CLOUD_IAM_GROUP with databaseRoles [reader] makes
//     the group a member of reader, so a member of the group, signing in
//     with its own token through the connector, reads what reader may and
//     nothing writer may;
//   - users.update's databaseRoles[] adds writer to the group's roles;
//   - gcloud sql users assign-roles --type=CLOUD_IAM_GROUP
//     --revoke-existing-roles leaves it writer's alone, and the member
//     loses reader's table.
//
// covers: sql.users.insert, sql.users.update, sql.users.list
func TestCloudSQLIAMGroupDatabaseRoles1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	g := newGcloudSession(t, h)
	ci := cloudIdentity(t, h, shardEndpoint(h, envSQLResourceManager, EnvResourceManager))
	project := iamProject(t, h, "sqlgr-")
	member := newIAMPrincipalIn(t, h, envSQLResourceManager, project, "sqlrm")
	sfx := time.Now().UnixNano() % 1e6

	type engine struct {
		name, version, flag, admin string
		mysql                      bool
	}
	var engines []engine
	if os.Getenv(EnvCloudSQL) != "" {
		engines = append(engines, engine{"postgres", "POSTGRES_17", "cloudsql.iam_authentication", "postgres", false})
	}
	if os.Getenv(EnvMySQL) != "" {
		engines = append(engines, engine{"mysql", "MYSQL_8_4", "cloudsql_iam_authentication", "root", true})
	}
	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			h := h.For(t)
			grp, _ := groupFixture(t, ci, fmt.Sprintf("sqlr-g%s-%d", eng.name[:2], sfx), fmt.Sprintf("sqlr-n%s-%d", eng.name[:2], sfx))
			addMember(t, ci, grp.Name, member.email)
			change := projectRoles(t, h, project, "group:"+grp.GroupKey.Id)
			change(sqlInstanceUserRole, true)
			t.Cleanup(func() { change(sqlInstanceUserRole, false) })

			inst := fmt.Sprintf("grr-%s-%d", eng.name[:2], sfx)
			in := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: inst, DatabaseVersion: eng.version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
					DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: eng.flag, Value: "on"}}}})
			group := grp.GroupKey.Id
			reader, writer := fmt.Sprintf("reader_%d", sfx), fmt.Sprintf("writer_%d", sfx)

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			n := 0
			// open signs in through the connector as user (with tok as the
			// password, or as the IAM login token) and runs q's statements,
			// answering the last SELECT's value.
			open := func(user, tok string, iam bool, q string) (string, error) {
				n++
				drv := fmt.Sprintf("cloudsql-grr-%s-%d-%d", eng.name, sfx, n)
				opts := connectorOptions(h)
				if iam {
					api := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "cloudburrow", Expiry: time.Now().Add(time.Hour)})
					login := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: tok, Expiry: time.Now().Add(50 * time.Minute)})
					opts = connectorDialOptions(h, cloudsqlconn.WithIAMAuthN(), cloudsqlconn.WithIAMAuthNTokenSources(api, login))
				}
				var db *sql.DB
				var err error
				if eng.mysql {
					cleanup, rerr := cloudsqlmysql.RegisterDriver(drv, opts...)
					if rerr != nil {
						return "", rerr
					}
					defer cleanup()
					pw, extra := "", ""
					if !iam {
						pw, extra = ":"+tok, "?allowCleartextPasswords=true"
					}
					db, err = sql.Open(drv, fmt.Sprintf("%s%s@%s(%s)/app%s", user, pw, drv, in.ConnectionName, extra))
				} else {
					cleanup, rerr := pgxv5.RegisterDriver(drv, opts...)
					if rerr != nil {
						return "", rerr
					}
					defer cleanup()
					dsn := fmt.Sprintf("host=%s user=%s dbname=postgres sslmode=disable", in.ConnectionName, user)
					if !iam {
						dsn += " password=" + tok
					}
					db, err = sql.Open(drv, dsn)
				}
				if err != nil {
					return "", err
				}
				defer db.Close()
				var out string
				for _, stmt := range strings.Split(q, ";") {
					if stmt = strings.TrimSpace(stmt); stmt == "" {
						continue
					}
					if strings.HasPrefix(strings.ToUpper(stmt), "SELECT") {
						if err := db.QueryRowContext(ctx, stmt).Scan(&out); err != nil {
							return "", err
						}
					} else if _, err := db.ExecContext(ctx, stmt); err != nil {
						return "", err
					}
				}
				return out, nil
			}

			// Two roles, each granted one table.
			setup := fmt.Sprintf(`CREATE ROLE %[1]s NOLOGIN; CREATE ROLE %[2]s NOLOGIN;
				CREATE TABLE notes (msg TEXT); INSERT INTO notes VALUES ('for readers'); GRANT SELECT ON notes TO %[1]s;
				CREATE TABLE tasks (msg TEXT); INSERT INTO tasks VALUES ('for writers'); GRANT SELECT ON tasks TO %[2]s`, reader, writer)
			mine := strings.TrimSuffix(member.email, ".gserviceaccount.com")
			if eng.mysql {
				op, err := svc.Databases.Insert(project, inst, &sqladmin.Database{Name: "app"}).Do()
				if err != nil {
					t.Fatalf("databases.insert app: %v", err)
				}
				waitSQLOp(t, svc, project, op)
				setup = fmt.Sprintf(`CREATE ROLE '%[1]s'; CREATE ROLE '%[2]s';
					CREATE TABLE notes (msg TEXT); INSERT INTO notes VALUES ('for readers'); GRANT SELECT ON app.notes TO '%[1]s';
					CREATE TABLE tasks (msg TEXT); INSERT INTO tasks VALUES ('for writers'); GRANT SELECT ON app.tasks TO '%[2]s'`, reader, writer)
				mine, _, _ = strings.Cut(member.email, "@")
			}
			if _, err := open(eng.admin, "Root-pass1", false, setup); err != nil {
				t.Fatalf("the roles and tables as %s: %v", eng.admin, err)
			}

			// The group, a member of reader.
			op, err := svc.Users.Insert(project, inst, &sqladmin.User{Name: group, Type: "CLOUD_IAM_GROUP", DatabaseRoles: []string{reader}}).Do()
			if err != nil {
				t.Fatalf("users.insert of the group %s with databaseRoles [%s]: %v", group, reader, err)
			}
			waitSQLOp(t, svc, project, op)
			list, err := svc.Users.List(project, inst).Do()
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, u := range list.Items {
				found = found || (u.Type == "CLOUD_IAM_GROUP" && (u.Name == group || u.Name+"@"+u.Host == group))
			}
			if !found {
				t.Fatalf("users.list has no CLOUD_IAM_GROUP %s", group)
			}

			can := func(what, table string, want bool) {
				t.Helper()
				got, err := open(mine, member.token, true, "SELECT msg FROM "+table)
				switch {
				case want && err != nil:
					t.Errorf("%s: the group member cannot read %s: %v", what, table, err)
				case want && !strings.HasPrefix(got, "for "):
					t.Errorf("%s: the group member read %q from %s", what, got, table)
				case !want && err == nil:
					t.Errorf("%s: the group member read %s (%q); want it refused", what, table, got)
				case !want && !strings.Contains(strings.ToLower(err.Error()), "denied"):
					t.Errorf("%s: reading %s: %v; want the database's permission refusal", what, table, err)
				}
			}
			// The member's first sign-in makes its account.
			if _, err := open(mine, member.token, false, "SELECT 1"); err != nil {
				t.Fatalf("first sign-in of the group member %s: %v", mine, err)
			}
			can("the group with databaseRoles ["+reader+"]", "notes", true)
			can("the group with databaseRoles ["+reader+"]", "tasks", false)

			// users.update adds writer.
			op, err = svc.Users.Update(project, inst, &sqladmin.User{Name: group, Type: "CLOUD_IAM_GROUP"}).Name(group).DatabaseRoles(writer).Do()
			if err != nil {
				t.Fatalf("users.update of the group with databaseRoles[] %s: %v", writer, err)
			}
			waitSQLOp(t, svc, project, op)
			can("after users.update added "+writer, "notes", true)
			can("after users.update added "+writer, "tasks", true)

			// gcloud sql users assign-roles --revoke-existing-roles.
			if out, err := g.run(nil, "sql", "users", "assign-roles", group, "--instance", inst, "--project", project,
				"--type=CLOUD_IAM_GROUP", "--database-roles="+writer, "--revoke-existing-roles"); err != nil {
				t.Fatalf("gcloud sql users assign-roles %s --type=CLOUD_IAM_GROUP: %v %s", group, err, out)
			}
			can("after gcloud sql users assign-roles --revoke-existing-roles", "notes", false)
			can("after gcloud sql users assign-roles --revoke-existing-roles", "tasks", true)
		})
	}
}
