package spannerfront

import (
	"regexp"
	"strings"
)

// GetDatabaseDdl's role statements in a PostgreSQL-dialect database (#2343).
//
// Google's GetDatabaseDdl answers with the schema as it is, not with the
// statements that made it: a role's privileges are printed as the GRANTs
// that give them, once, in the documented PostgreSQL form ("CREATE ROLE
// hr_analyst", "GRANT SELECT, INSERT, UPDATE ON TABLE employees, contractors
// TO hr_analyst", "GRANT role1 TO role2", Configure fine-grained access
// control, re-read 2026-12-11), with no REVOKE. The front keeps the
// statements as they were run (roles.go: fgac.go and backups replay them)
// and prints them here from the privileges they leave.
//
// UNVERIFIED (2026-12-11): Google does not document GetDatabaseDdl's text
// for roles. The keywords are upper case, the optional TABLE keyword is
// printed (as in every documented example), and an identifier is quoted
// only when PostgreSQL would not read it back unquoted.

// pgPlainIdent is an identifier PostgreSQL reads back unquoted.
var pgPlainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_$]*$`)

// pgQuote is name (a role or a possibly schema-qualified object, as the
// database keeps it) as GetDatabaseDdl prints it.
func pgQuote(name string) string {
	parts := strings.Split(name, ".")
	for i, p := range parts {
		if !pgPlainIdent.MatchString(p) || pgReserved[strings.ToUpper(p)] {
			parts[i] = `"` + strings.ReplaceAll(p, `"`, `""`) + `"`
		}
	}
	return strings.Join(parts, ".")
}

// pgReserved are PostgreSQL's reserved key words that can name nothing
// unquoted (PostgreSQL's SQL Key Words appendix, "reserved").
var pgReserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`ALL ANALYSE ANALYZE AND ANY ARRAY AS ASC ASYMMETRIC BOTH CASE CAST CHECK
		COLLATE COLUMN CONSTRAINT CREATE CURRENT_CATALOG CURRENT_DATE CURRENT_ROLE CURRENT_TIME
		CURRENT_TIMESTAMP CURRENT_USER DEFAULT DEFERRABLE DESC DISTINCT DO ELSE END EXCEPT FALSE FETCH
		FOR FOREIGN FROM GRANT GROUP HAVING IN INITIALLY INTERSECT INTO LATERAL LEADING LIMIT LOCALTIME
		LOCALTIMESTAMP NOT NULL OFFSET ON ONLY OR ORDER PLACING PRIMARY REFERENCES RETURNING SELECT
		SESSION_USER SOME SYMMETRIC TABLE THEN TO TRAILING TRUE UNION UNIQUE USER USING VARIADIC WHEN
		WHERE WINDOW WITH`) {
		pgReserved[w] = true
	}
}

// pgRoleDDL is kept, a PostgreSQL database's role statements as they were
// run, as GetDatabaseDdl prints them: the CREATE ROLEs, then each GRANT
// with the privileges it still gives (split per object and grantee when a
// REVOKE took part of it), in the order they were run, so that the
// statements run again make the same roles.
func pgRoleDDL(kept []string) []string {
	live := liveFacts(kept, true)
	printed := map[string]bool{}
	var out []string
	for _, st := range kept {
		if m := roleStmt.FindStringSubmatch(st); m != nil && strings.EqualFold(m[1], "CREATE") {
			_, role := normalRole(st, true)
			out = append(out, "CREATE ROLE "+pgQuote(role))
		}
	}
	for _, st := range kept {
		if roleStmt.MatchString(st) {
			continue
		}
		facts, _, grant, ok := grantFacts(st, true)
		if !ok || !grant {
			continue
		}
		var left []string
		for _, f := range facts {
			if live[f] && !printed[f] {
				printed[f] = true
				left = append(left, f)
			}
		}
		out = append(out, pgGrants(left)...)
	}
	return out
}

// grantFact is one fact of grantFacts: a privilege (priv on kind:object to
// grantee) or a membership (member to grantee).
type grantFact struct {
	priv, kind, object, member, grantee string
}

func parseFact(f string) grantFact {
	if m, ok := strings.CutPrefix(f, "member:"); ok {
		member, grantee, _ := strings.Cut(m, "|")
		return grantFact{member: member, grantee: grantee}
	}
	parts := strings.SplitN(f, "|", 3)
	kind, object, _ := strings.Cut(parts[1], ":")
	return grantFact{priv: parts[0], kind: kind, object: object, grantee: parts[2]}
}

// pgGrants prints facts, all from one GRANT statement: one statement when
// they are every privilege on every object to every grantee, else one per
// object and grantee (memberships: per grantee).
func pgGrants(facts []string) []string {
	if len(facts) == 0 {
		return nil
	}
	var fs []grantFact
	for _, f := range facts {
		fs = append(fs, parseFact(f))
	}
	whole := func(fs []grantFact) bool {
		a, b, c := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, f := range fs {
			a[f.priv+f.member], b[f.object], c[f.grantee] = true, true, true
		}
		return len(a)*len(b)*len(c) == len(fs)
	}
	if whole(fs) {
		return []string{pgGrant(fs)}
	}
	var order []string
	groups := map[string][]grantFact{}
	for _, f := range fs {
		k := f.object + "|" + f.grantee
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], f)
	}
	var out []string
	for _, k := range order {
		out = append(out, pgGrant(groups[k]))
	}
	return out
}

// pgGrant prints fs, every privilege (or membership) on every object to
// every grantee, as one GRANT.
func pgGrant(fs []grantFact) string {
	var privs, objects, grantees []string
	seen := map[string]bool{}
	add := func(list *[]string, kind, v string) {
		if !seen[kind+v] {
			seen[kind+v] = true
			*list = append(*list, v)
		}
	}
	for _, f := range fs {
		if f.member != "" {
			add(&privs, "p", pgQuote(f.member))
		} else {
			add(&privs, "p", f.priv)
			add(&objects, "o", pgQuote(f.object))
		}
		add(&grantees, "g", pgQuote(f.grantee))
	}
	to := " TO " + strings.Join(grantees, ", ")
	if fs[0].member != "" {
		return "GRANT " + strings.Join(privs, ", ") + to
	}
	return "GRANT " + strings.Join(pgPrivileges(privs), ", ") + " ON " + fs[0].kind + " " + strings.Join(objects, ", ") + to
}

// pgPrivileges joins the column privileges of one privilege: SELECT(a)
// and SELECT(b) are printed SELECT(a, b), at the first one's place.
func pgPrivileges(privs []string) []string {
	var out []string
	at := map[string]int{}
	for _, p := range privs {
		name, col, ok := strings.Cut(p, "(")
		if !ok {
			out = append(out, p)
			continue
		}
		col = pgQuote(strings.TrimSuffix(col, ")"))
		if i, ok := at[name]; ok {
			out[i] = strings.TrimSuffix(out[i], ")") + ", " + col + ")"
			continue
		}
		at[name] = len(out)
		out = append(out, name+"("+col+")")
	}
	return out
}
