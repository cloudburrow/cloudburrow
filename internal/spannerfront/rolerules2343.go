package spannerfront

import (
	"context"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Google's rules for role statements, in both dialects (#2343).
//
// The emulator enforces almost none of them (measured 2026-12-11 on
// emulator 1.5.58-cb.57392b206887, both dialects): it accepted a second
// CREATE ROLE of a name, a role name with a hyphen or a leading
// underscore or of 129 characters, CREATE ROLE public and spanner_... in
// GoogleSQL, DROP ROLE of a role that does not exist and of a system role,
// and a GRANT to a role, of a role, or on a table or column that does not
// exist. Google documents each:
//   - Names (GoogleSQL data definition language, "The following rules apply
//     to names for ... roles"): at least one and at most 128 characters,
//     starting with a letter, of letters, numbers and underscores; no two
//     objects with names that differ only in capitalization.
//   - CREATE ROLE: "Role names can't start with pg_" (PostgreSQL), "The role
//     name public and role names starting with spanner_ are reserved for
//     system roles"; "You can create up to 100 roles for a database" (About
//     fine-grained access control).
//   - DROP ROLE: "You can't drop system roles".
//   - GRANT and REVOKE name existing roles and objects, in "the case that
//     was specified when the object was created"; "When granting
//     column-level privileges on multiple tables, each table must contain
//     the named columns."
//
// UNVERIFIED (re-read 2026-12-11): Google documents the rules, not the codes
// or messages of their refusals. The emulator's own are used where it has
// one (its PostgreSQL translator's for public, pg_ and spanner_, its schema
// errors' "Duplicate name in schema" (FailedPrecondition, as for a second
// CREATE TABLE), "Table not found", "Column not found
// in table"); the others follow them.

// maxRoles is the number of roles a database can have, besides the system
// roles.
const maxRoles = 100

var (
	anyRoleStmt = regexp.MustCompile(`(?is)^\s*(CREATE|DROP)\s+ROLE\s+(.*?)\s*;?\s*$`)
	roleName    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
)

// checkRoleRules refuses the first of stmts, run after kept (the
// database's role statements), that breaks one of Google's rules for
// roles. Only role statements are looked at.
func checkRoleRules(kept, stmts []string, pg bool) error {
	key := func(r string) string {
		if pg {
			return r
		}
		return strings.ToLower(r)
	}
	created := map[string]bool{} // by key
	exists := func(r string) bool {
		for _, sr := range systemRole {
			if key(r) == sr {
				return true
			}
		}
		return created[key(r)]
	}
	// names that differ only in capitalization are one name
	folded := map[string]bool{}
	for _, st := range kept {
		if m := roleStmt.FindStringSubmatch(st); m != nil && strings.EqualFold(m[1], "CREATE") {
			_, r := normalRole(st, pg)
			created[key(r)] = true
			folded[strings.ToLower(r)] = true
		}
	}
	for _, st := range stmts {
		st = strings.TrimSpace(st)
		if m := anyRoleStmt.FindStringSubmatch(st); m != nil {
			raw := m[2]
			r := roleIdent(raw, pg)
			if !roleName.MatchString(r) {
				return status.Errorf(codes.InvalidArgument,
					"Invalid role name: %s. A role name starts with a letter and has only letters, numbers and underscores, up to 128 characters.", raw)
			}
			if strings.EqualFold(m[1], "CREATE") {
				lower := strings.ToLower(r)
				switch {
				case lower == "public":
					return status.Errorf(codes.InvalidArgument, `[ERROR] role name "public" is reserved; failed to parse the DDL statements.`)
				case strings.HasPrefix(lower, "spanner_"):
					return status.Error(codes.FailedPrecondition, "'spanner_' is not supported as a prefix for a role name.")
				case pg && strings.HasPrefix(lower, "pg_"):
					return status.Error(codes.FailedPrecondition, "'pg_' is not supported as a prefix for a role name.")
				case folded[lower]:
					return status.Errorf(codes.FailedPrecondition, "Duplicate name in schema: %s.", r)
				case len(created) >= maxRoles:
					return status.Errorf(codes.FailedPrecondition, "Cannot add Role %s: too many roles (limit %d).", r, maxRoles)
				}
				created[key(r)] = true
				folded[lower] = true
				continue
			}
			for _, sr := range systemRole {
				if strings.EqualFold(r, sr) {
					return status.Errorf(codes.FailedPrecondition, "System role %s can't be dropped.", sr)
				}
			}
			if !created[key(r)] {
				return status.Errorf(codes.NotFound, "Role not found: %s.", r)
			}
			delete(created, key(r))
			delete(folded, strings.ToLower(r))
			continue
		}
		if !grantStmt.MatchString(st) {
			continue
		}
		facts, to, _, ok := grantFacts(st, pg)
		if !ok {
			continue
		}
		for _, g := range to {
			if !exists(g) {
				return status.Errorf(codes.NotFound, "Role not found: %s.", g)
			}
		}
		for _, f := range facts {
			if m, ok := strings.CutPrefix(f, "member:"); ok {
				if r, _, _ := strings.Cut(m, "|"); !exists(r) {
					return status.Errorf(codes.NotFound, "Role not found: %s.", r)
				}
			}
		}
	}
	return nil
}

// createdTable is a CREATE TABLE or CREATE VIEW statement and its name.
var createdTable = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TABLE|VIEW)\s+(?:IF\s+NOT\s+EXISTS\s+)?((?:[` + "`" + `"]?[\w]+[` + "`" + `"]?\.)?[` + "`" + `"]?[\w]+[` + "`" + `"]?)`)

// checkRoleObjects refuses the first GRANT or REVOKE of stmts on a table or
// view database does not have (nor stmts create), or on a column one of
// its tables does not have. The other kinds of object are left to the
// emulator. schema is nil for a database being created.
func checkRoleObjects(sc *planSchema, stmts []string, pg bool) error {
	tables := map[string][]string{} // name -> columns, nil when not known
	if sc != nil {
		for _, t := range sc.tables {
			tables[t.name] = append([]string{}, t.cols...)
		}
		for k := range sc.views {
			// views are keyed in lower case; the name as created is not
			// kept, so a view matches in any case
			tables["\x00view:"+k] = nil
		}
	}
	known := func(name string) ([]string, bool) {
		if pg {
			// public is PostgreSQL's default schema
			name = strings.TrimPrefix(name, "public.")
		}
		if cols, ok := tables[name]; ok {
			return cols, true
		}
		if _, ok := tables["\x00view:"+strings.ToLower(name)]; ok {
			return nil, true
		}
		return nil, false
	}
	for _, st := range stmts {
		if m := createdTable.FindStringSubmatch(st); m != nil {
			n := m[1]
			if a, b, ok := strings.Cut(n, "."); ok {
				n = roleIdent(a, pg) + "." + roleIdent(b, pg)
			} else {
				n = roleIdent(n, pg)
			}
			if _, ok := tables[n]; !ok {
				tables[n] = nil
			}
			continue
		}
		if !grantStmt.MatchString(st) {
			continue
		}
		facts, _, _, ok := grantFacts(st, pg)
		if !ok {
			continue
		}
		for _, f := range facts {
			if strings.HasPrefix(f, "member:") {
				continue
			}
			gf := parseFact(f)
			if gf.kind != "TABLE" {
				continue
			}
			cols, ok := known(gf.object)
			if !ok {
				return status.Errorf(codes.NotFound, "Table not found: %s", gf.object)
			}
			if _, col, isCol := strings.Cut(gf.priv, "("); isCol && cols != nil {
				col = strings.TrimSuffix(col, ")")
				found := false
				for _, c := range cols {
					if c == col {
						found = true
					}
				}
				if !found {
					return status.Errorf(codes.NotFound, "Column not found in table %s: %s", gf.object, col)
				}
			}
		}
	}
	return nil
}

// checkGrantObjects is checkRoleObjects on database's schema, read only
// when stmts grant or revoke privileges on tables.
func (s *Instances) checkGrantObjects(ctx context.Context, database string, stmts []string, pg bool) error {
	need := false
	for _, st := range stmts {
		if privilegeGrant.MatchString(st) {
			need = true
		}
	}
	if !need {
		return nil
	}
	sc := s.schemaOf(ctx, database)
	if sc == nil {
		return nil
	}
	return checkRoleObjects(sc, stmts, pg)
}
