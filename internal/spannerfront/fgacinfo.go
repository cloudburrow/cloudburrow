package spannerfront

// The INFORMATION_SCHEMA views of fine-grained access control (#2343),
// which the emulator lacks: answered from the roles and grants the front
// keeps (roles.go), as infoschema.go answers the other views it lacks. The
// views and their columns are Google's
// (https://docs.cloud.google.com/spanner/docs/information-schema, read
// 2026-12-02; PostgreSQL's as the emulator's own column metadata names
// them): ROLES, ROLE_GRANTEES, TABLE_PRIVILEGES, COLUMN_PRIVILEGES,
// CHANGE_STREAM_PRIVILEGES, ROUTINE_PRIVILEGES and the ROLE_*_GRANTS views;
// PostgreSQL's enabled_roles and applicable_roles in place of ROLES and
// ROLE_GRANTEES.
//
// Each is row-filtered as the page says: a principal with database-level
// IAM permissions (a session without a role) or a role that is a member of
// spanner_info_reader sees every row; another role sees
//   - ROLES: the roles it was granted, directly or through inheritance;
//   - ROLE_GRANTEES: the memberships granted to it or to a role it is a
//     member of (no row for the implicit membership in public);
//   - TABLE_PRIVILEGES and COLUMN_PRIVILEGES: the privileges on the tables
//     (columns) on which it, its parent roles or public hold a privilege;
//   - CHANGE_STREAM_PRIVILEGES and ROUTINE_PRIVILEGES: those granted to it;
//   - the ROLE_*_GRANTS views: those granted to it and to the roles it is a
//     member of, not public.
// ROLE_COLUMN_GRANTS lists the privileges granted on columns and, as the
// page says since #2694, "the SELECT, INSERT, and UPDATE privileges that
// the column inherits from the table or view": one row for each column of
// a table a role holds one of them on.

import (
	"context"
	"sort"
	"strings"
)

// fgacViewColumns are each view's columns, by dialect and lower-case name.
var fgacViewColumns = map[bool]map[string][]string{
	false: {
		"roles":                     {"role_name", "is_system"},
		"role_grantees":             {"role_name", "grantee"},
		"table_privileges":          {"table_catalog", "table_schema", "table_name", "privilege_type", "grantee"},
		"column_privileges":         {"table_catalog", "table_schema", "table_name", "column_name", "privilege_type", "grantee"},
		"change_stream_privileges":  {"change_stream_catalog", "change_stream_schema", "change_stream_name", "privilege_type", "grantee"},
		"routine_privileges":        {"specific_catalog", "specific_schema", "specific_name", "privilege_type", "grantee"},
		"role_table_grants":         {"grantor", "grantee", "table_catalog", "table_schema", "table_name", "privilege_type", "is_grantable"},
		"role_column_grants":        {"grantor", "grantee", "table_catalog", "table_schema", "table_name", "column_name", "privilege_type", "is_grantable"},
		"role_change_stream_grants": {"change_stream_catalog", "change_stream_schema", "change_stream_name", "privilege_type", "grantee"},
		"role_routine_grants":       {"grantor", "grantee", "specific_catalog", "specific_schema", "specific_name", "privilege_type", "is_grantable"},
	},
	true: {
		"enabled_roles":    {"role_name", "spanner_is_system"},
		"applicable_roles": {"grantee", "role_name", "is_grantable"},
		"table_privileges": {"grantor", "grantee", "table_catalog", "table_schema", "table_name", "privilege_type", "is_grantable", "with_hierarchy"},
		"column_privileges": {"grantor", "grantee", "table_catalog", "table_schema", "table_name", "column_name", "privilege_type",
			"is_grantable"},
		"change_stream_privileges": {"grantor", "grantee", "change_stream_catalog", "change_stream_schema", "change_stream_name",
			"privilege_type", "is_grantable"},
		"routine_privileges": {"grantor", "grantee", "specific_catalog", "specific_schema", "specific_name", "routine_catalog",
			"routine_schema", "routine_name", "privilege_type", "is_grantable"},
		"role_table_grants": {"grantor", "grantee", "table_catalog", "table_schema", "table_name", "privilege_type", "is_grantable",
			"with_hierarchy"},
		"role_column_grants": {"grantor", "grantee", "table_catalog", "table_schema", "table_name", "column_name", "privilege_type",
			"is_grantable"},
		"role_change_stream_grants": {"grantor", "grantee", "change_stream_catalog", "change_stream_schema", "change_stream_name",
			"privilege_type", "is_grantable"},
		"role_routine_grants": {"grantor", "grantee", "specific_catalog", "specific_schema", "specific_name", "routine_catalog",
			"routine_schema", "routine_name", "privilege_type", "is_grantable"},
	},
}

// fgacFact is one privilege a GRANT gave: priv on kind object (col for a
// column's), to grantee.
type fgacFact struct{ priv, kind, object, col, grantee string }

// fgacInfoView is view (lower case) as a subquery of its rows for session,
// and whether it is one of fine-grained access control's.
func (s *Instances) fgacInfoView(ctx context.Context, session, view string, pg bool) (string, bool) {
	cols, ok := fgacViewColumns[pg][view]
	if !ok {
		return "", false
	}
	database := databaseOfSession(session)
	var columnsOf func(string) []string
	if view == "role_column_grants" {
		if c := s.roleCatalogOn(ctx, session, pg); c != nil {
			columnsOf = func(t string) []string { return c.columns[t] }
		}
	}
	rows := s.fgacInfoRows(database, s.sessionRole(session), view, pg, columnsOf)
	return fgacRowsSQL(cols, rows, pg), true
}

// fgacInfoRows are view's rows in database as role (none: every row) sees
// them; a missing column is NULL. columnsOf (nil: none known) is a table's
// or view's columns, by its name as the database keeps it, for
// ROLE_COLUMN_GRANTS' inherited privileges.
func (s *Instances) fgacInfoRows(database, role, view string, pg bool, columnsOf func(string) []string) []map[string]any {
	key := func(r string) string {
		if pg {
			return r
		}
		return strings.ToLower(r)
	}
	all := true
	var mine map[string]bool // the role and the roles it is a member of, public
	if role != "" {
		if p, err := s.privilegesOf(database, role, pg); err == nil && !p.infoReader() {
			all, mine = false, p.roles
		}
	}
	self := key(role)
	notPublic := func(g string) bool { return all || (mine[key(g)] && key(g) != "public") }

	facts := liveFacts(s.roleDDL(database), pg)
	var grants []fgacFact
	var members [][2]string // role, grantee
	for f := range facts {
		if m, ok := strings.CutPrefix(f, "member:"); ok {
			parent, child, _ := strings.Cut(m, "|")
			members = append(members, [2]string{parent, child})
			continue
		}
		parts := strings.SplitN(f, "|", 3)
		if len(parts) != 3 {
			continue
		}
		kind, obj, _ := strings.Cut(parts[1], ":")
		priv, cs := parsePriv(parts[0])
		for _, p := range expandAll(priv, kind) {
			if len(cs) == 0 {
				grants = append(grants, fgacFact{p, kind, obj, "", parts[2]})
			}
			for _, c := range cs {
				grants = append(grants, fgacFact{p, kind, obj, c, parts[2]})
			}
		}
	}
	catalog := ""
	if pg {
		catalog = database[strings.LastIndex(database, "/")+1:]
	}
	schemaOf := func(obj string) (string, string) {
		sc, o := splitSchema(obj, pg)
		if sc == "" && pg {
			sc = "public"
		}
		return sc, o
	}
	// the tables (lower-case schema-qualified) the role, its parents or
	// public hold a privilege on
	held := map[string]bool{}
	for _, g := range grants {
		if g.kind == "TABLE" && (all || mine[key(g.grantee)]) {
			sc, o := schemaOf(g.object)
			held[strings.ToLower(sc+"."+o)] = true
		}
	}
	yesNo := func(b bool) any {
		if pg {
			return map[bool]string{true: "YES", false: "NO"}[b]
		}
		return b
	}
	pgGrant := func(row map[string]any) map[string]any {
		if pg {
			row["is_grantable"] = "NO"
		}
		return row
	}
	var rows []map[string]any
	switch view {
	case "roles", "enabled_roles":
		system := map[string]bool{}
		for _, r := range systemRole {
			system[r] = true
		}
		for r := range s.roles(database) {
			if all || mine[key(r)] {
				col := "is_system"
				if pg {
					col = "spanner_is_system"
				}
				rows = append(rows, map[string]any{"role_name": r, col: yesNo(system[r])})
			}
		}
	case "role_grantees", "applicable_roles":
		for _, m := range members {
			if all || (mine[key(m[1])] && key(m[1]) != "public") {
				rows = append(rows, pgGrant(map[string]any{"role_name": m[0], "grantee": m[1]}))
			}
		}
	case "table_privileges", "column_privileges", "role_table_grants", "role_column_grants":
		column := strings.HasPrefix(view, "column") || strings.HasPrefix(view, "role_column")
		roleView := strings.HasPrefix(view, "role_")
		list := grants
		if view == "role_column_grants" && columnsOf != nil {
			// the privileges a column inherits from its table or view
			seen := map[fgacFact]bool{}
			for _, g := range grants {
				seen[g] = true
			}
			for _, g := range grants {
				if g.kind != "TABLE" || g.col != "" || (g.priv != "SELECT" && g.priv != "INSERT" && g.priv != "UPDATE") {
					continue
				}
				for _, c := range columnsOf(normalName(g.object, pg)) {
					f := fgacFact{g.priv, g.kind, g.object, c, g.grantee}
					if !seen[f] {
						seen[f] = true
						list = append(list, f)
					}
				}
			}
		}
		for _, g := range list {
			if g.kind != "TABLE" || (g.col != "") != column || !tablePrivilege(g.priv, column) {
				continue
			}
			sc, o := schemaOf(g.object)
			if roleView && !notPublic(g.grantee) {
				continue
			}
			if !roleView && !all && !held[strings.ToLower(sc+"."+o)] {
				continue
			}
			if roleView && !pg {
				sc = "" // "Not used. Always an empty string."
			}
			row := pgGrant(map[string]any{"grantee": g.grantee, "table_catalog": catalog, "table_schema": sc,
				"table_name": o, "privilege_type": g.priv})
			if column {
				row["column_name"] = g.col
			}
			if pg && !column {
				row["with_hierarchy"] = "NO"
			}
			if roleView && !pg {
				row["is_grantable"] = "NO"
			}
			rows = append(rows, row)
		}
	case "change_stream_privileges", "role_change_stream_grants":
		roleView := strings.HasPrefix(view, "role_")
		for _, g := range grants {
			if g.kind != "CHANGE STREAM" || g.priv != "SELECT" {
				continue
			}
			if (roleView && !notPublic(g.grantee)) || (!roleView && !all && key(g.grantee) != self) {
				continue
			}
			sc, o := splitSchema(g.object, pg)
			if pg && sc == "" {
				sc = "public"
			}
			rows = append(rows, pgGrant(map[string]any{"grantee": g.grantee, "change_stream_catalog": catalog,
				"change_stream_schema": sc, "change_stream_name": o, "privilege_type": "SELECT"}))
		}
	case "routine_privileges", "role_routine_grants":
		roleView := strings.HasPrefix(view, "role_")
		for _, g := range grants {
			if g.priv != "EXECUTE" || !readFunction(g.kind, g.object, pg) {
				continue
			}
			if (roleView && !notPublic(g.grantee)) || (!roleView && !all && key(g.grantee) != self) {
				continue
			}
			sc, o := splitSchema(g.object, pg)
			row := map[string]any{"grantee": g.grantee, "specific_catalog": catalog, "specific_schema": sc,
				"specific_name": o, "privilege_type": "EXECUTE"}
			if pg {
				row["routine_catalog"], row["routine_schema"], row["routine_name"] = catalog, sc, o
				row["is_grantable"] = "NO"
			} else if roleView {
				row["is_grantable"] = "NO"
			}
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rowKey(rows[i]) < rowKey(rows[j]) })
	return rows
}

// expandAll is ALL [PRIVILEGES] on a table as the privileges it names.
func expandAll(priv, kind string) []string {
	if (priv == "ALL" || priv == "ALLPRIVILEGES") && kind == "TABLE" {
		return []string{"SELECT", "INSERT", "UPDATE", "DELETE"}
	}
	return []string{priv}
}

// tablePrivilege is whether priv is listed in the table (column) views:
// SELECT, INSERT, UPDATE, DELETE (a column has no DELETE).
func tablePrivilege(priv string, column bool) bool {
	switch priv {
	case "SELECT", "INSERT", "UPDATE":
		return true
	case "DELETE":
		return !column
	}
	return false
}

// readFunction is whether an EXECUTE grant is on a change stream's read
// function: GoogleSQL's TABLE FUNCTION READ_<stream>, PostgreSQL's FUNCTION
// spanner.read_json_<stream>.
func readFunction(kind, object string, pg bool) bool {
	if kind == "TABLE FUNCTION" {
		return true
	}
	if !pg || (kind != "FUNCTION" && kind != "ROUTINE") {
		return false
	}
	_, o := splitSchema(strings.ToLower(object), true)
	return strings.HasPrefix(o, "read_json_") || strings.HasPrefix(o, "read_proto_bytes_")
}

func rowKey(r map[string]any) string {
	var ks []string
	for k := range r {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		if v, ok := r[k].(string); ok {
			b.WriteString(v)
		}
		b.WriteByte(0)
	}
	return b.String()
}

// fgacRowsSQL is rows as a subquery with the columns cols: a missing value
// is NULL, a view with no rows an empty subquery of the same columns.
func fgacRowsSQL(cols []string, rows []map[string]any, pg bool) string {
	value := func(v any) string {
		switch v := v.(type) {
		case string:
			return sqlString(v, pg)
		case bool:
			if v {
				return "TRUE"
			}
			return "FALSE"
		}
		if pg {
			return pgString
		}
		return gsqlString
	}
	if len(rows) == 0 {
		var sel []string
		for _, c := range cols {
			v := value(nil)
			if c == "is_system" && !pg {
				v = "CAST(NULL AS BOOL)"
			}
			sel = append(sel, v+" AS "+c)
		}
		return "(SELECT " + strings.Join(sel, ", ") + " LIMIT 0)"
	}
	var out []string
	for _, r := range rows {
		var sel []string
		for _, c := range cols {
			sel = append(sel, value(r[c])+" AS "+c)
		}
		out = append(out, "SELECT "+strings.Join(sel, ", "))
	}
	return "(" + strings.Join(out, " UNION ALL ") + ")"
}
