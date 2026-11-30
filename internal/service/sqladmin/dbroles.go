package sqladmin

// A built-in user's database roles (#1524), as Cloud SQL's "Manage users
// with built-in authentication" pages for PostgreSQL and MySQL
// (https://docs.cloud.google.com/sql/docs/postgres/create-manage-users,
// https://docs.cloud.google.com/sql/docs/mysql/create-manage-users) and the
// users.insert and users.update references (re-read 2026-11-29) describe
// them:
//
//   - users.insert takes databaseRoles: "When you create a built-in user,
//     you can assign the user with one or more database roles." Without
//     them, a PostgreSQL user, and a MySQL 8.0 or later one, "is granted the
//     cloudsqlsuperuser role automatically"; "If you assign one or more
//     custom database roles when you create the user in Cloud SQL, then the
//     user isn't granted the cloudsqlsuperuser role." On PostgreSQL the
//     role carries CREATEROLE and CREATEDB.
//   - "the role must already exist": a custom role is made in the database
//     first. cloudsqlsuperuser is the instance's own, made here the first
//     time a user needs it.
//   - users.update takes the query parameters databaseRoles[] ("List of
//     database roles to grant to the user. body.database_roles will be
//     ignored for update request") and revokeExistingRoles ("whether to
//     revoke existing roles that are not present in the databaseRoles
//     field. If false or unset, the database roles specified in
//     databaseRoles are added to the user's existing roles"); gcloud sql
//     users assign-roles sends them.
//   - "When you assign database roles, you can't update password policy
//     parameters in the same API request" (MySQL's page).
//   - "You can't assign roles to any of the MySQL system users", nor, on
//     PostgreSQL, "any of the predefined system roles ... except for the
//     cloudsqlsuperuser".
//
// UNVERIFIED (the pages give no error texts): the 400s' messages for a
// role that does not exist, a system role, MySQL 5.7 and 5.6 (whose
// servers have no roles; Google's pages give roles for MySQL 8.0 and
// later), and roles beside a password policy. Whether users.get and
// users.list return databaseRoles is not documented either: they are not
// returned.

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

// cloudSQLSuperuser is Cloud SQL's role for built-in users.
const cloudSQLSuperuser = "cloudsqlsuperuser"

// roleEngine is an engine whose users take database roles.
type roleEngine interface {
	// CreateUserWithRoles creates u as CreateUser does, but a member of
	// roles instead of cloudsqlsuperuser.
	CreateUserWithRoles(ctx context.Context, u User, password string, roles []string) error
	// GrantRoles grants u roles; with revoke, u first loses every role
	// it has that roles does not name.
	GrantRoles(ctx context.Context, u User, roles []string, revoke bool) error
	// CheckRoles is GrantRoles's check of roles, without a user.
	CheckRoles(ctx context.Context, roles []string) error
}

func (p *Postgres) CheckRoles(ctx context.Context, roles []string) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	c, err := p.conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	return p.pgCheckRoles(ctx, c, roles)
}

func (m *MySQL) CheckRoles(ctx context.Context, roles []string) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = m.myCheckRoles(ctx, db, roles)
	return err
}

// checkRoleRequest refuses roles an engine cannot take, and roles beside
// a password policy.
func checkRoleRequest(e Engine, roles []string, withPolicy bool) (roleEngine, error) {
	re, ok := e.(roleEngine)
	if !ok {
		return nil, unimplemented("databaseRoles on "+e.DatabaseVersion(), "database roles are served for PostgreSQL and MySQL 8.0 and later")
	}
	if legacyMySQL(e.DatabaseVersion()) {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: database roles are for MySQL 8.0 and later instances; %s has no roles.", e.DatabaseVersion())
	}
	if withPolicy {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: database roles and password policy parameters cannot be changed in the same request.")
	}
	for _, r := range roles {
		if strings.TrimSpace(r) == "" {
			return nil, Errorf(http.StatusBadRequest, "Invalid request: a database role has no name.")
		}
	}
	return re, nil
}

// roleMissing is the refusal of a role that is not in the instance.
func roleMissing(role, instance string) error {
	return Errorf(http.StatusBadRequest, "Invalid request: database role %s does not exist in instance %s; create it in the database first.", role, instance)
}

func roleSystem(role string) error {
	return Errorf(http.StatusBadRequest, "Invalid request: %s is a system role of the instance, which cannot be assigned.", role)
}

// pgEnsureSuperuserRole makes cloudsqlsuperuser: NOLOGIN, with CREATEROLE
// and CREATEDB.
func pgEnsureSuperuserRole(ctx context.Context, c *pgx.Conn) error {
	var exists bool
	if err := c.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", cloudSQLSuperuser).Scan(&exists); err != nil {
		return pgError(err)
	}
	if !exists {
		if _, err := c.Exec(ctx, "CREATE ROLE "+cloudSQLSuperuser+" NOLOGIN CREATEDB CREATEROLE"); err != nil && !strings.Contains(err.Error(), "already exists") {
			return pgError(err)
		}
	}
	return nil
}

// pgInternalRoles are roles CloudBurrow's own features make members of,
// which revokeExistingRoles leaves alone: IAM users' and groups' markers
// and the password policy's.
var pgInternalRoles = map[string]bool{
	pgIAMUserGroup: true, pgIAMServiceAccountGroup: true, pgIAMGroupRole: true, pgIAMGroupUserRole: true,
	pgIAMGroupServiceAccountRole: true, pgPolicyGroup: true,
}

// pgCheckRoles checks that each of roles exists and may be assigned.
func (p *Postgres) pgCheckRoles(ctx context.Context, c *pgx.Conn, roles []string) error {
	for _, r := range roles {
		if r == cloudSQLSuperuser {
			if err := pgEnsureSuperuserRole(ctx, c); err != nil {
				return err
			}
			continue
		}
		if r == pgAdminUser || r == pgAlloyDBAdminUser || r == p.User || pgInternalRoles[r] {
			return roleSystem(r)
		}
		var super bool
		err := c.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = $1", r).Scan(&super)
		if err == pgx.ErrNoRows {
			return roleMissing(r, p.Name)
		}
		if err != nil {
			return pgError(err)
		}
		if super {
			return roleSystem(r)
		}
	}
	return nil
}

func (p *Postgres) CreateUserWithRoles(ctx context.Context, u User, password string, roles []string) error {
	if err := checkName("user", u.Name); err != nil {
		return err
	}
	if err := pgSystem(u); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	c, err := p.conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	if err := p.pgCheckRoles(ctx, c, roles); err != nil {
		return err
	}
	stmt := "CREATE ROLE " + pgQuoteIdent(u.Name) + " LOGIN"
	if contains(roles, cloudSQLSuperuser) {
		stmt += " CREATEDB CREATEROLE"
	}
	if password != "" {
		stmt += " PASSWORD " + quotePGString(password)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		return pgError(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, stmt); err != nil {
		return pgError(err)
	}
	for _, r := range roles {
		if _, err := tx.Exec(ctx, "GRANT "+pgQuoteIdent(r)+" TO "+pgQuoteIdent(u.Name)); err != nil {
			return pgError(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return pgError(err)
	}
	return nil
}

func (p *Postgres) GrantRoles(ctx context.Context, u User, roles []string, revoke bool) error {
	if err := pgSystem(u); err != nil {
		return err
	}
	if u.Name == p.User {
		return Errorf(http.StatusBadRequest, "Invalid request: %s is the server's own superuser, which cannot be assigned database roles.", u.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	c, err := p.conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	if err := p.pgCheckRoles(ctx, c, roles); err != nil {
		return err
	}
	var current []string
	rows, err := c.Query(ctx, `SELECT g.rolname FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles g ON g.oid = m.roleid
		JOIN pg_catalog.pg_roles r ON r.oid = m.member WHERE r.rolname = $1 ORDER BY g.rolname`, u.Name)
	if err != nil {
		return pgError(err)
	}
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			rows.Close()
			return pgError(err)
		}
		current = append(current, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return pgError(err)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		return pgError(err)
	}
	defer tx.Rollback(context.Background())
	user := pgQuoteIdent(u.Name)
	if revoke {
		for _, g := range current {
			if pgInternalRoles[g] || contains(roles, g) {
				continue
			}
			if _, err := tx.Exec(ctx, "REVOKE "+pgQuoteIdent(g)+" FROM "+user); err != nil {
				return pgError(err)
			}
		}
		if !contains(roles, cloudSQLSuperuser) {
			if _, err := tx.Exec(ctx, "ALTER ROLE "+user+" NOCREATEDB NOCREATEROLE"); err != nil {
				return pgError(err)
			}
		}
	}
	for _, r := range roles {
		if contains(current, r) {
			continue
		}
		if _, err := tx.Exec(ctx, "GRANT "+pgQuoteIdent(r)+" TO "+user); err != nil {
			return pgError(err)
		}
	}
	if contains(roles, cloudSQLSuperuser) {
		if _, err := tx.Exec(ctx, "ALTER ROLE "+user+" CREATEDB CREATEROLE"); err != nil {
			return pgError(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return pgError(err)
	}
	return nil
}

// myRole is a role's account: name@'%', or name@host as 'name'@'host'
// (or name@host) gives it.
func myRole(r string) (name, host string) {
	r = strings.TrimSpace(r)
	if i := strings.LastIndex(r, "@"); i > 0 {
		name, host = strings.Trim(r[:i], "'`\""), strings.Trim(r[i+1:], "'`\"")
		return name, host
	}
	return strings.Trim(r, "'`\""), "%"
}

// myEnsureSuperuserRole makes cloudsqlsuperuser, with every privilege on
// every database (MySQL 8.0 and later), which its members may grant on:
// a user created in Cloud SQL has "the same privileges as the default
// 'root'@'%' user" (MySQL users page), who creates roles and grants them
// privileges. SUPER and FILE, which Google withholds, are not withheld
// here, as they were not before roles.
func myEnsureSuperuserRole() []string {
	acct := myAccount(cloudSQLSuperuser, "%")
	return []string{"CREATE ROLE IF NOT EXISTS " + acct, "GRANT ALL PRIVILEGES ON *.* TO " + acct + " WITH GRANT OPTION"}
}

// myCheckRoles checks that each of roles exists and may be assigned, and
// returns their accounts.
func (m *MySQL) myCheckRoles(ctx context.Context, db *sql.DB, roles []string) ([]string, error) {
	var out []string
	for _, r := range roles {
		name, host := myRole(r)
		if name == cloudSQLSuperuser && host == "%" {
			out = append(out, myAccount(name, host))
			continue
		}
		if mysqlHidden(name, host) || name == "root" || name == m.admin() {
			return nil, roleSystem(r)
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mysql.user WHERE User = ? AND Host = ?", name, host).Scan(&n); err != nil {
			return nil, myError(err)
		}
		if n == 0 {
			return nil, roleMissing(r, m.Name)
		}
		out = append(out, myAccount(name, host))
	}
	return out, nil
}

func (m *MySQL) CreateUserWithRoles(ctx context.Context, u User, password string, roles []string) error {
	if err := checkName("user", u.Name); err != nil {
		return err
	}
	if err := m.system(u); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	accts, err := m.myCheckRoles(ctx, db, roles)
	if err != nil {
		return err
	}
	acct := myAccount(u.Name, hostOr(u.Host))
	stmts := []string{"CREATE USER " + acct + " IDENTIFIED BY " + myString(password)}
	if contains(roles, cloudSQLSuperuser) {
		stmts = append(myEnsureSuperuserRole(), stmts...)
	}
	for _, a := range accts {
		stmts = append(stmts, "GRANT "+a+" TO "+acct)
	}
	stmts = append(stmts, "SET DEFAULT ROLE ALL TO "+acct)
	return m.exec(ctx, stmts...)
}

func (m *MySQL) GrantRoles(ctx context.Context, u User, roles []string, revoke bool) error {
	if err := m.system(u); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	accts, err := m.myCheckRoles(ctx, db, roles)
	if err != nil {
		return err
	}
	host := hostOr(u.Host)
	acct := myAccount(u.Name, host)
	var stmts []string
	if contains(roles, cloudSQLSuperuser) {
		stmts = append(stmts, myEnsureSuperuserRole()...)
	}
	if revoke {
		rows, err := db.QueryContext(ctx, "SELECT FROM_USER, FROM_HOST FROM mysql.role_edges WHERE TO_USER = ? AND TO_HOST = ?", u.Name, host)
		if err != nil {
			return myError(err)
		}
		for rows.Next() {
			var n, h string
			if err := rows.Scan(&n, &h); err != nil {
				rows.Close()
				return myError(err)
			}
			if a := myAccount(n, h); !contains(accts, a) {
				stmts = append(stmts, "REVOKE "+a+" FROM "+acct)
			}
		}
		rows.Close()
	}
	for _, a := range accts {
		stmts = append(stmts, "GRANT "+a+" TO "+acct)
	}
	stmts = append(stmts, "SET DEFAULT ROLE ALL TO "+acct)
	return m.exec(ctx, stmts...)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
