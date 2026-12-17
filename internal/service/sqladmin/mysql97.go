package sqladmin

// Cloud SQL for MySQL 9.7 (#2829): the MYSQL_9_7 database version, as
// docs.cloud.google.com/sql/docs/mysql/db-versions ("MySQL 9.7 | 9.7.4"),
// the 9.7 release note (2026-08-13), editions-intro, the flags page and
// upgrade-major-db-version-inplace give it (all re-read 2026-12-16). Its
// server is the official mysql:9.7.4 (components.CloudSQLMySQL97Image);
// Enterprise Plus is its default edition (editionOf); it is upgraded to
// from MySQL 8.4 only (mysqlUpgradeOrder); and its flags are the 8.0 and
// 8.4 ones less those 9.7 removed, with those it added (flagsdata.go).

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// mysqlFlagVersions are, by name, the MySQL versions each MySQL flag of
// flagsdata.go applies to.
var mysqlFlagVersions = func() map[string][]string {
	m := map[string][]string{}
	for _, f := range documentedFlags {
		for _, v := range f.AppliesTo {
			if strings.HasPrefix(v, "MYSQL_") {
				m[f.Name] = append(m[f.Name], v)
			}
		}
	}
	return m
}()

// mysqlFlagVersionRefusal refuses, on a MySQL 8.0, 8.4 or 9.7 instance, a
// database flag Cloud SQL lists for MySQL but not for the instance's
// version: a flag MySQL 9.7 removed (innodb_log_file_size,
// replica_parallel_type, replica_parallel_workers) on 9.7, or one it
// added (activate_mandatory_roles, ...) before it. mysqld would not
// start with a flag its version lacks. UNVERIFIED (re-read 2026-12-16,
// which documents no error): the code and wording, which are those a
// Cloud SQL user reported for a flag Cloud SQL does not support
// ("HTTPError 404: The requested flag is either misspelled or unsupported
// by Cloud SQL.").
func mysqlFlagVersionRefusal(spec Spec) error {
	v := spec.DatabaseVersion
	if !slices.Contains(mysqlAll, v) {
		return nil
	}
	for _, f := range spec.Flags {
		vs, ok := mysqlFlagVersions[f.Name]
		if !ok {
			continue
		}
		if !slices.Contains(vs, v) {
			return Errorf(http.StatusNotFound, "The requested flag is either misspelled or unsupported by Cloud SQL: %s is not a flag of %s "+
				"(it applies to %s).", f.Name, v, strings.Join(vs, ", "))
		}
	}
	return nil
}

// SkipCharsetHandshakeFlag is the flag Cloud SQL lists for every MySQL
// version ("skip_character_set_client_handshake | boolean | on | off |
// default: off", no version note; the flags page, re-read 2026-12-16)
// whose server option mysqld 8.3 removed: MySQL 8.4's and 9.7's mysqld
// refuse to start with it (`mysqld --verbose --help` of 8.4 and 9.7.4
// lists no such option).
const SkipCharsetHandshakeFlag = "skip_character_set_client_handshake"

// SkipCharsetHandshakeEmulated reports whether s's server has the flag
// but not the option: a MySQL 8.4 or 9.7 server, where the flag is never
// passed to mysqld and, while it is on, the vector front gives each
// session the server's character sets, as the option did (#3027).
func (s Spec) SkipCharsetHandshakeEmulated() bool {
	v := s.DatabaseVersion
	return s.MySQL() && (v == "MYSQL_8_4" || strings.HasPrefix(v, "MYSQL_8_4_") || mysql97(v))
}

// SkipCharsetHandshake reports whether s's server ignores the character
// set its clients ask for (the flag on) on a version where it is
// emulated.
func (s Spec) SkipCharsetHandshake() bool {
	if !s.SkipCharsetHandshakeEmulated() {
		return false
	}
	for _, f := range s.Flags {
		if f.Name == SkipCharsetHandshakeFlag {
			return strings.EqualFold(f.Value, "on")
		}
	}
	return false
}

// mysql97UpgradeRefusal is what refuses a major version upgrade to MySQL
// 9.7 of an instance whose flags 9.7 does not have: the precheck lists it
// as an ERROR (preCheckMajorVersionUpgrade), as Cloud SQL's precheck does
// a blocker. UNVERIFIED (re-read 2026-12-16): the wording.
func mysql97UpgradeRefusal(c *created, version string) error {
	if version != "MYSQL_9_7" {
		return nil
	}
	var removed []string
	for _, f := range c.spec.Flags {
		if vs, ok := mysqlFlagVersions[f.Name]; ok && !slices.Contains(vs, version) {
			removed = append(removed, f.Name)
		}
	}
	if len(removed) > 0 {
		return Errorf(http.StatusBadRequest, "Invalid request: %s has the database flags %s, which MySQL 9.7 removed; "+
			"clear them before upgrading to MYSQL_9_7.", c.spec.Name, strings.Join(removed, ", "))
	}
	return nil
}

// NativePasswordAccounts are the accounts of the server that sign in with
// mysql_native_password, as 'user'@'host', but CloudBurrow's own: MySQL
// 9.7 has no such plugin ("The plugin is removed completely from Cloud
// SQL for MySQL 9.7. If any user accounts use the mysql_native_password
// plugin, then those accounts aren't able to connect to your database",
// upgrade-major-db-version-inplace, re-read 2026-12-16).
func (m *MySQL) NativePasswordAccounts(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT User, Host FROM mysql.user WHERE plugin = 'mysql_native_password' ORDER BY User, Host`)
	if err != nil {
		return nil, myError(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u, h string
		if err := rows.Scan(&u, &h); err != nil {
			return nil, err
		}
		if !mysqlHidden(u, h) {
			out = append(out, "'"+u+"'@'"+h+"'")
		}
	}
	return out, rows.Err()
}

// mysql97PrecheckFindings are what the precheck of an upgrade to MySQL 9.7
// reports of the server (#2829): each account that still signs in with
// mysql_native_password, which Cloud SQL lists among the precheck's
// common issues ("You have remaining built-in database user accounts that
// use the mysql_native_password plugin"), as an ERROR, with the action
// the page gives ("You must change any remaining accounts to use the
// caching_sha2_password plugin ... before you upgrade to Cloud SQL for
// MySQL 9.7"). The upgrade itself goes ahead, and those accounts cannot
// sign in after it, as the page says. UNVERIFIED (re-read 2026-12-16): the
// finding's wording.
func mysql97PrecheckFindings(ctx context.Context, e Engine, target string, vectorOn bool) []any {
	m, ok := e.(*MySQL)
	if !ok || target != "MYSQL_9_7" {
		return nil
	}
	var out []any
	if blocker, err := m.Vector97UpgradeBlocker(ctx, vectorOn); err != nil {
		out = append(out, map[string]any{"messageType": "WARNING", "message": "The vector embedding columns could not be read: " + err.Error(),
			"actionsRequired": []any{"Run the precheck again."}})
	} else if blocker != nil {
		out = append(out, map[string]any{"messageType": "ERROR", "message": blocker.message, "actionsRequired": []any{blocker.action}})
	}
	accts, err := m.NativePasswordAccounts(ctx)
	if err != nil {
		return append(out, map[string]any{"messageType": "WARNING", "message": "The accounts' authentication plugins could not be read: " + err.Error(),
			"actionsRequired": []any{"Run the precheck again."}})
	}
	if len(accts) == 0 {
		return out
	}
	return append(out, map[string]any{"messageType": "ERROR",
		"message": "The accounts " + strings.Join(accts, ", ") + " use the mysql_native_password authentication plugin, which is removed in " +
			"MySQL 9.7: they aren't able to connect after the upgrade.",
		"actionsRequired": []any{"Change the accounts to the caching_sha2_password plugin (ALTER USER ... IDENTIFIED WITH caching_sha2_password BY " +
			"'password') before you upgrade to MySQL 9.7."}})
}

// vector97Blocker is what stops an upgrade to MySQL 9.7 for the server's
// vector embeddings (#3027): the error, and what resolves it.
type vector97Blocker struct{ message, action string }

// Vector97UpgradeBlocker is the vector embeddings' reason an upgrade of
// the server (MySQL 8.0 or 8.4) to MySQL 9.7 fails, or nil, as
// upgrade-major-db-version-inplace's "Common issues found in upgrades from
// MySQL 8.4 to MySQL 9.7" give them (re-read 2026-12-16): with
// cloudsql_vector on (vectorOn), "you can't have a secondary non-vector
// index on a column that has any Cloud SQL vector embeddings" ("Non-vector
// secondary indexes are disallowed on vector columns when cloudsql_vector
// is enabled."; "drop the secondary index before you upgrade"); with it
// off, embeddings stored ("update the cloudsql_vector flag to on ...
// Alternatively ... delete the vector data manually"). A vector embedding
// column is one the vector front made (its COMMENT, vectorrewrite.go).
// UNVERIFIED (re-read 2026-12-16): the second error's wording, which the
// page does not give.
func (m *MySQL) Vector97UpgradeBlocker(ctx context.Context, vectorOn bool) (*vector97Blocker, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	type col struct{ db, tbl, col string }
	var cols []col
	rows, err := db.QueryContext(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME FROM information_schema.COLUMNS WHERE DATA_TYPE = 'varbinary' `+
		`AND COLUMN_COMMENT LIKE 'cloudsql\_vector VECTOR(%' AND TABLE_SCHEMA NOT IN ('mysql', 'sys', 'information_schema', 'performance_schema') `+
		`ORDER BY TABLE_SCHEMA, TABLE_NAME, ORDINAL_POSITION`)
	if err != nil {
		return nil, myError(err)
	}
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.db, &c.tbl, &c.col); err != nil {
			rows.Close()
			return nil, err
		}
		cols = append(cols, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	quote := func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
	var bad []string
	for _, c := range cols {
		name := c.db + "." + c.tbl + "." + c.col
		if vectorOn {
			var idx []string
			r, err := db.QueryContext(ctx, `SELECT DISTINCT INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? `+
				`AND COLUMN_NAME = ? AND INDEX_NAME <> 'PRIMARY' AND INDEX_COMMENT NOT LIKE 'cloudsql\_vector SCANN %' ORDER BY INDEX_NAME`, c.db, c.tbl, c.col)
			if err != nil {
				return nil, myError(err)
			}
			for r.Next() {
				var n string
				if err := r.Scan(&n); err != nil {
					r.Close()
					return nil, err
				}
				idx = append(idx, n)
			}
			r.Close()
			if len(idx) > 0 {
				bad = append(bad, name+" ("+strings.Join(idx, ", ")+")")
			}
			continue
		}
		var has int
		if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+quote(c.db)+"."+quote(c.tbl)+" WHERE "+quote(c.col)+" IS NOT NULL)").Scan(&has); err != nil {
			return nil, myError(err)
		}
		if has == 1 {
			bad = append(bad, name)
		}
	}
	if len(bad) == 0 {
		return nil, nil
	}
	if vectorOn {
		return &vector97Blocker{message: "Non-vector secondary indexes are disallowed on vector columns when cloudsql_vector is enabled: " + strings.Join(bad, ", ") + ".",
			action: "Drop the secondary index before you upgrade to MySQL 9.7."}, nil
	}
	return &vector97Blocker{message: "The vector embedding columns " + strings.Join(bad, ", ") + " have vector embeddings, and cloudsql_vector is off: " +
		"they can't be migrated to MySQL 9.7's community vector format.",
		action: "Set the cloudsql_vector flag to on and upgrade, or delete the vector data before you upgrade to MySQL 9.7."}, nil
}

// vector97UpgradeCheck is Vector97UpgradeBlocker's refusal of an upgrade
// of from to to (#3027): the upgrade's operation fails, with the
// blocker's error, and the instance is not changed.
func vector97UpgradeCheck(ctx context.Context, e Engine, from, to Spec) error {
	m, ok := e.(*MySQL)
	if !ok || !to.MySQL97() || from.MySQL97() {
		return nil
	}
	b, err := m.Vector97UpgradeBlocker(ctx, from.VectorOn())
	if err != nil {
		return fmt.Errorf("reading the vector embedding columns: %w", err)
	}
	if b != nil {
		return Errorf(http.StatusBadRequest, "%s %s", b.message, b.action)
	}
	return nil
}
