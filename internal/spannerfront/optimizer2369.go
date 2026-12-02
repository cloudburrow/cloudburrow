package spannerfront

// Query optimizer controls (#2369): the OPTIMIZER_VERSION and
// OPTIMIZER_STATISTICS_PACKAGE statement hints, the optimizer_version and
// optimizer_statistics_package database options, SPANNER_SYS.
// SUPPORTED_OPTIMIZER_VERSIONS, and query optimizer statistics packages
// (INFORMATION_SCHEMA.SPANNER_STATISTICS, ANALYZE, ALTER STATISTICS ... SET
// OPTIONS (allow_gc = ...)), in both dialects, as Google documents them
// (all read 2026-12-01):
//   - Manage the query optimizer
//     <https://docs.cloud.google.com/spanner/docs/query-optimizer/manage-query-optimizer>:
//     the hints `@{OPTIMIZER_VERSION=9}`, `@{OPTIMIZER_VERSION=latest_version}`,
//     `@{OPTIMIZER_STATISTICS_PACKAGE=auto_20191128_14_47_22UTC}`, `latest`,
//     both in one hint, and PostgreSQL's `/*@OPTIMIZER_VERSION=9*/`; the
//     version's precedence (Spanner default, database option, client app,
//     environment variable, client query, statement hint, the last
//     winning); "Query optimizer version: 10 is not supported"; a package a
//     query names "needs to be either" set at the database level or marked
//     ALLOW_GC=false; the database options in both dialects, cleared by
//     NULL (GoogleSQL) or DEFAULT (PostgreSQL), and read from
//     DATABASE_OPTIONS (GoogleSQL SCHEMA_NAME "", PostgreSQL 'public');
//     ANALYZE's packages `auto_{PACKAGE_TIMESTAMP}UTC` (GoogleSQL) and
//     `analyze_{PACKAGE_TIMESTAMP}UTC` (PostgreSQL), the timestamp the UTC
//     start of the construction; `ALTER STATISTICS <package_name> SET
//     OPTIONS (allow_gc=false)` and PostgreSQL's `spanner."<package_name>"`.
//   - Query optimizer versions
//     <https://docs.cloud.google.com/spanner/docs/query-optimizer/versions>:
//     versions 1 to 9 and their release dates, 8 the default.
//   - Optimizer version statistics
//     <https://docs.cloud.google.com/spanner/docs/query-optimizer/version-statistics>:
//     SUPPORTED_OPTIMIZER_VERSIONS is VERSION INT64, RELEASE_DATE DATE,
//     IS_DEFAULT BOOL.
//   - Query optimizer overview
//     <https://docs.cloud.google.com/spanner/docs/query-optimizer/overview>:
//     "Spanner automatically generates a new statistics packages every three
//     days"; packages "are kept for a period of 30 days since their
//     creation", unless pinned to the database or ALLOW_GC=FALSE; a
//     database uses the latest package by default.
//   - Information schema: SPANNER_STATISTICS is CATALOG_NAME (""),
//     SCHEMA_NAME, PACKAGE_NAME, ALLOW_GC.
//   - The DDL references: optimizer_version `{ 1 ... 9 | null }`,
//     optimizer_statistics_package `{ 'package_name' | null }`; PostgreSQL's
//     `spanner.optimizer_version { TO | = } { 1 ... 9 | DEFAULT }`, RESET;
//     ANALYZE "starts a new query optimizer statistics package
//     construction".
//   - QueryOptions (REST): an invalid version, or a package that is invalid
//     or not exempt from garbage collection, fails INVALID_ARGUMENT.
//
// Measured on the emulator (1.5.58 and the patched cb3159a51e9f,
// 2026-12-01): it refuses both hints ("Unsupported hint: OPTIMIZER_VERSION."),
// both database options ("Option: optimizer_version is unknown.";
// PostgreSQL "Invalid Alter Database Option"), PostgreSQL's ANALYZE
// (FAILED_PRECONDITION "<ANALYZE> statement is not supported.") and ALTER
// STATISTICS in both dialects; takes GoogleSQL's ANALYZE and does nothing;
// has SPANNER_STATISTICS, always empty (PostgreSQL's allow_gc a character
// varying); answers SUPPORTED_OPTIMIZER_VERSIONS with one placeholder row
// (42, 2023-09-19, default); and refuses a DDL batch whole, synchronously,
// when one statement fails.
//
// So the front does it all, without a new emulator build: it takes the two
// hints out of a statement's hint before the engine sees it, keeps each
// database's options and packages (persisted with the rest of its state),
// runs the DDL statements the engine refuses itself, passing the rest of a
// batch on, and answers the three views with its rows in their place. The
// engine has one evaluator and no optimizer or statistics, so a version
// or package changes no plan here (docs/gaps.md); PROFILE reports the
// version and package in effect.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// optimizerVersions are Google's versions and their release dates (Query
// optimizer versions, read 2026-12-01).
var optimizerVersions = []struct {
	version int
	date    string
}{
	{1, "2019-06-18"}, {2, "2020-03-01"}, {3, "2021-08-01"}, {4, "2022-03-01"}, {5, "2022-07-15"},
	{6, "2023-09-11"}, {7, "2024-05-22"}, {8, "2024-10-28"}, {9, "2026-07-21"},
}

const (
	// statsEvery is how often Spanner builds a package by itself, and
	// statsKept how long one is kept unless pinned (Query optimizer
	// overview).
	statsEvery = 3 * 24 * time.Hour
	statsKept  = 30 * 24 * time.Hour
	// statsLayout is a package name's timestamp: auto_20191128_14_47_22UTC.
	statsLayout = "20060102_15_04_05"
)

// dbOptimizer is a database's optimizer options and statistics packages.
type dbOptimizer struct {
	// Version is the optimizer_version option, 0 when unset; Package the
	// optimizer_statistics_package option, "" when unset.
	Version int    `json:"version,omitempty"`
	Package string `json:"package,omitempty"`
	// Since is when the database was created, or first known to the front:
	// Spanner's automatic packages are every statsEvery after it.
	Since time.Time `json:"since"`
	// Analyzed are the packages ANALYZE built, by name.
	Analyzed []string `json:"analyzed,omitempty"`
	// AllowGC are the packages ALTER STATISTICS set allow_gc on.
	AllowGC map[string]bool `json:"allowGC,omitempty"`
}

func (o *dbOptimizer) clone() *dbOptimizer {
	if o == nil {
		return nil
	}
	c := *o
	c.Analyzed = append([]string(nil), o.Analyzed...)
	c.AllowGC = make(map[string]bool, len(o.AllowGC))
	for k, v := range o.AllowGC {
		c.AllowGC[k] = v
	}
	return &c
}

// statsPackage is a statistics package of a database.
type statsPackage struct {
	name    string
	created time.Time
	allowGC bool
}

func packageName(prefix string, t time.Time) string {
	return prefix + t.UTC().Format(statsLayout) + "UTC"
}

// packageCreated reads the creation time a package's name carries.
func packageCreated(name string) (time.Time, bool) {
	i := strings.IndexByte(name, '_')
	if i < 0 || !strings.HasSuffix(name, "UTC") {
		return time.Time{}, false
	}
	t, err := time.Parse(statsLayout, strings.TrimSuffix(name[i+1:], "UTC"))
	return t, err == nil
}

// packages are o's packages at now, oldest first: those Spanner built by
// itself and those ANALYZE built, less those garbage collected.
func (o *dbOptimizer) packages(now time.Time) []statsPackage {
	if o == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []statsPackage
	add := func(name string, t time.Time) {
		if seen[name] {
			return
		}
		seen[name] = true
		allow := true
		if v, ok := o.AllowGC[name]; ok {
			allow = v
		}
		if allow && name != o.Package && now.Sub(t) > statsKept {
			return
		}
		out = append(out, statsPackage{name, t, allow})
	}
	if !o.Since.IsZero() {
		for t := o.Since.Add(statsEvery); !t.After(now); t = t.Add(statsEvery) {
			add(packageName("auto_", t), t.Truncate(time.Second))
		}
	}
	for _, n := range o.Analyzed {
		if t, ok := packageCreated(n); ok {
			add(n, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].created.Before(out[j].created) })
	return out
}

// pkg is the package named name, if o has it at now.
func (o *dbOptimizer) pkg(name string, now time.Time) (statsPackage, bool) {
	for _, p := range o.packages(now) {
		if p.name == name {
			return p, true
		}
	}
	return statsPackage{}, false
}

// optimizerOf is a copy of database's optimizer state, nil when it has
// none; known adds one, as of now, when it has none.
func (s *Instances) optimizerOf(database string, known bool) *dbOptimizer {
	s.mu.Lock()
	o := s.optimizers[database]
	added := false
	if o == nil && known {
		o = &dbOptimizer{Since: s.now()}
		s.optimizers[database] = o
		added = true
	}
	c := o.clone()
	s.mu.Unlock()
	if added {
		s.persist()
	}
	return c
}

// newOptimizer starts database's optimizer state afresh (a database just
// created or restored).
func (s *Instances) newOptimizer(database string) {
	s.mu.Lock()
	s.optimizers[database] = &dbOptimizer{Since: s.now()}
	s.mu.Unlock()
}

// dropOptimizer forgets database's (and, for an instance's name, its
// databases') optimizer state. s.mu is held.
func (s *Instances) dropOptimizer(database string) {
	for name := range s.optimizers {
		if name == database || strings.HasPrefix(name, database+"/") {
			delete(s.optimizers, name)
		}
	}
}

// isPGDatabase says whether database is in the PostgreSQL dialect.
func (s *Instances) isPGDatabase(ctx context.Context, database string) bool {
	if s.emuDB == nil {
		return false
	}
	db, err := s.emuDB.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: database})
	return err == nil && db.GetDatabaseDialect() == databasepb.DatabaseDialect_POSTGRESQL
}

// parseOptimizerVersion is the version v names, "" when v is empty.
// hint is a statement hint's value, which takes latest_version and
// default_version but not the query option's `latest`.
func parseOptimizerVersion(v string, hint bool) (string, error) {
	v = strings.TrimSpace(v)
	switch strings.ToLower(v) {
	case "":
		return "", nil
	case "latest_version":
		return strconv.Itoa(optimizerVersionLatest), nil
	case "latest":
		if !hint {
			return strconv.Itoa(optimizerVersionLatest), nil
		}
	case "default_version":
		return strconv.Itoa(optimizerVersionDefault), nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > optimizerVersionLatest {
		// Google's message for a version out of range; for a value that
		// is no number, or the query option's `latest` in a hint, the
		// message is UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/query-optimizer/manage-query-optimizer>: none given)
		return "", status.Errorf(codes.InvalidArgument, "Query optimizer version: %s is not supported", v)
	}
	return strconv.Itoa(n), nil
}

// hintEntry is one `key=value` of a statement hint, by its place.
type hintEntry struct {
	key, value string
	start, end int
}

// statementHint is a statement's hint: where it is in sql, where its body
// is, and its entries (offsets in sql).
type statementHint struct {
	start, end int
	entries    []hintEntry
	pg         bool
}

// findStatementHint finds sql's statement hint: GoogleSQL's leading
// `@{...}`, PostgreSQL's leading `/*@ ... */`.
func findStatementHint(sql string, pg bool) (*statementHint, bool) {
	toks, err := lexSQL(sql, pg)
	if err != nil || len(toks) == 0 {
		return nil, false
	}
	var body []token
	h := &statementHint{pg: pg}
	switch {
	case !pg && toks[0].kind == tkPunct && toks[0].text == "@{":
		depth := 1
		i := 1
		for ; i < len(toks) && toks[i].kind != tkEOF; i++ {
			if toks[i].kind == tkPunct && (toks[i].text == "{" || toks[i].text == "@{") {
				depth++
			}
			if toks[i].kind == tkPunct && toks[i].text == "}" {
				if depth--; depth == 0 {
					break
				}
			}
		}
		if i >= len(toks) || toks[i].kind == tkEOF {
			return nil, false
		}
		h.start, h.end = toks[0].start, toks[i].end
		body = toks[1:i]
	case pg && toks[0].kind == tkPGHint:
		h.start, h.end = toks[0].start, toks[0].end
		// the body's tokens, at their places in sql
		raw := sql[h.start+3 : h.end-2] // between "/*@" and "*/"
		bt, err := lexSQL(raw, true)
		if err != nil {
			return nil, false
		}
		for _, t := range bt {
			if t.kind == tkEOF {
				continue
			}
			t.start += h.start + 3
			t.end += h.start + 3
			body = append(body, t)
		}
	default:
		return nil, false
	}
	depth := 0
	from := 0
	flush := func(to int) {
		if from >= to {
			return
		}
		part := body[from:to]
		e := hintEntry{start: part[0].start, end: part[len(part)-1].end}
		eq := -1
		for k, t := range part {
			if t.kind == tkPunct && t.text == "=" {
				eq = k
				break
			}
		}
		if eq > 0 {
			e.key = strings.TrimSpace(sql[part[0].start:part[eq-1].end])
			if eq+1 < len(part) {
				e.value = strings.TrimSpace(sql[part[eq+1].start:part[len(part)-1].end])
			}
		} else {
			e.key = strings.TrimSpace(sql[e.start:e.end])
		}
		h.entries = append(h.entries, e)
	}
	for k, t := range body {
		if t.kind == tkPunct {
			switch t.text {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ",":
				if depth == 0 {
					flush(k)
					from = k + 1
				}
			}
		}
	}
	flush(len(body))
	return h, true
}

// optimizerHints are a statement hint's optimizer version and statistics
// package, and sql without them (its other hints kept).
func optimizerHints(sql string, pg bool) (version, pkg, rest string, found bool) {
	h, ok := findStatementHint(sql, pg)
	if !ok {
		return "", "", sql, false
	}
	var kept []string
	for _, e := range h.entries {
		switch strings.ToUpper(e.key) {
		case "OPTIMIZER_VERSION":
			version, found = e.value, true
			if version == "" {
				version = " " // a key with no value is no version
			}
		case "OPTIMIZER_STATISTICS_PACKAGE":
			pkg, found = unquoteHintValue(e.value), true
			if pkg == "" {
				pkg = " "
			}
		default:
			kept = append(kept, sql[e.start:e.end])
		}
	}
	if !found {
		return "", "", sql, false
	}
	hint := ""
	if len(kept) > 0 {
		if pg {
			hint = "/*@ " + strings.Join(kept, ", ") + " */"
		} else {
			hint = "@{" + strings.Join(kept, ", ") + "}"
		}
	}
	return version, pkg, sql[:h.start] + hint + sql[h.end:], true
}

// unquoteHintValue is a hint value with a string literal's quotes taken off.
func unquoteHintValue(v string) string {
	if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

// optimizerInEffect is the optimizer version and statistics package a
// query runs with, as PROFILE reports them; pkg is "" when the database
// has no package yet.
type optimizerInEffect struct {
	version, pkg string
	// sql is the query as the client sent it, hints and all: PROFILE's
	// query_text
	sql string
}

type optimizerKey struct{}

// withOptimizer carries a query's optimizer in effect to its statistics.
func withOptimizer(ctx context.Context, eff optimizerInEffect) context.Context {
	return context.WithValue(ctx, optimizerKey{}, eff)
}

func optimizerFrom(ctx context.Context) (optimizerInEffect, bool) {
	eff, ok := ctx.Value(optimizerKey{}).(optimizerInEffect)
	return eff, ok
}

// errNoStatsPackage is the refusal of a package a query may not name.
// Google: INVALID_ARGUMENT (QueryOptions); the message is
// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/query-optimizer/manage-query-optimizer>: "A query fails if an invalid statistics package name is provided", no text given)
func errNoStatsPackage(name string) error {
	return status.Errorf(codes.InvalidArgument,
		"Query optimizer statistics package: %s is not found or is not exempt from garbage collection (ALTER STATISTICS %s SET OPTIONS (allow_gc=false))", name, name)
}

// prepareQuery is req as the engine is to run it: its optimizer hints
// taken out and the optimizer views answered with the front's rows (not
// in a mode with a plan, whose planner refuses the views by name). It
// also returns the version and package the query runs with, or the error
// Spanner fails it with.
func (s *Instances) prepareQuery(ctx context.Context, req *spannerpb.ExecuteSqlRequest) (*spannerpb.ExecuteSqlRequest, optimizerInEffect, error) {
	sql := req.GetSql()
	lower := strings.ToLower(sql)
	database := databaseOfSession(req.GetSession())
	hinted := strings.Contains(lower, "optimizer_")
	views := !planModes[req.GetQueryMode()] && (strings.Contains(lower, "supported_optimizer_versions") ||
		strings.Contains(lower, "spanner_statistics") || strings.Contains(lower, "database_options"))
	optPkg := strings.TrimSpace(req.GetQueryOptions().GetOptimizerStatisticsPackage())
	planned := planModes[req.GetQueryMode()]

	pg := false
	if hinted || views {
		pg = s.isPGDatabase(ctx, database)
	}
	hv, hp, rest := "", "", sql
	if hinted {
		var found bool
		if hv, hp, rest, found = optimizerHints(sql, pg); !found {
			rest = sql
		}
	}

	// the version: the hint's, else the query option's, else the
	// database option's, else the default
	o := s.optimizerOf(database, false)
	eff := optimizerInEffect{}
	v, err := parseOptimizerVersion(hv, true)
	if err != nil {
		return nil, eff, err
	}
	if v == "" {
		if v, err = parseOptimizerVersion(req.GetQueryOptions().GetOptimizerVersion(), false); err != nil {
			return nil, eff, err
		}
	}
	if v == "" && o != nil && o.Version != 0 {
		v = strconv.Itoa(o.Version)
	}
	if v == "" {
		v = strconv.Itoa(optimizerVersionDefault)
	}
	eff.version = v

	// the package: the hint's, else the query option's, else the
	// database option's, else the latest
	explicit := strings.TrimSpace(hp)
	if hp == "" {
		explicit = optPkg
	}
	if explicit != "" || planned || views || req.GetQueryMode() == spannerpb.ExecuteSqlRequest_WITH_STATS {
		o = s.optimizerOf(database, true)
		now := s.now()
		if explicit != "" && !strings.EqualFold(explicit, "latest") {
			p, ok := o.pkg(explicit, now)
			if !ok || (p.allowGC && p.name != o.Package) {
				return nil, eff, errNoStatsPackage(explicit)
			}
			eff.pkg = p.name
		} else if o.Package != "" && explicit == "" {
			eff.pkg = o.Package
		} else if ps := o.packages(now); len(ps) > 0 {
			eff.pkg = ps[len(ps)-1].name
		}
	}

	if views {
		rest = s.optimizerViews(rest, pg, o)
	}
	if rest == sql {
		return req, eff, nil
	}
	r := proto.Clone(req).(*spannerpb.ExecuteSqlRequest)
	r.Sql = rest
	return r, eff, nil
}

// aliasEnds are the words that may follow a table reference that has no
// alias.
var aliasEnds = map[string]bool{
	"WHERE": true, "JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true, "ON": true,
	"USING": true, "GROUP": true, "ORDER": true, "LIMIT": true, "OFFSET": true, "UNION": true, "INTERSECT": true,
	"EXCEPT": true, "HAVING": true, "WINDOW": true, "TABLESAMPLE": true, "QUALIFY": true, "FOR": true, "NATURAL": true,
	"FETCH": true, "WITH": true, "LATERAL": true,
}

// optimizerViews is sql with SUPPORTED_OPTIMIZER_VERSIONS and
// SPANNER_STATISTICS, and DATABASE_OPTIONS when the database sets an
// optimizer option, each in a subquery of its rows: Google's versions, the
// database's packages and options.
func (s *Instances) optimizerViews(sql string, pg bool, o *dbOptimizer) string {
	toks, err := lexSQL(sql, pg)
	if err != nil {
		return sql
	}
	name := func(t token) string {
		if t.kind == tkIdent || t.kind == tkQIdent {
			return strings.ToLower(t.text)
		}
		return ""
	}
	var b strings.Builder
	last := 0
	for i := 0; i+2 < len(toks); i++ {
		if !(toks[i+1].kind == tkPunct && toks[i+1].text == ".") {
			continue
		}
		schema, view := name(toks[i]), name(toks[i+2])
		var rows string
		switch {
		case schema == "spanner_sys" && view == "supported_optimizer_versions":
			rows = supportedVersionsRows(pg)
		case schema == "information_schema" && view == "spanner_statistics":
			rows = statisticsRows(sql[toks[i].start:toks[i+2].end], pg, o.packages(s.now()))
		case schema == "information_schema" && view == "database_options" && o != nil && (o.Version != 0 || o.Package != ""):
			rows = databaseOptionRows(sql[toks[i].start:toks[i+2].end], pg, o)
		default:
			continue
		}
		// a path that goes on (information_schema.v.column) is left
		if i+3 < len(toks) && toks[i+3].kind == tkPunct && toks[i+3].text == "." {
			continue
		}
		next := toks[i+3]
		aliased := next.kind == tkQIdent || (next.kind == tkIdent && !aliasEnds[strings.ToUpper(next.text)])
		b.WriteString(sql[last:toks[i].start])
		b.WriteString("(" + rows + ")")
		if !aliased {
			b.WriteString(" AS " + view)
		}
		last = toks[i+2].end
		i += 2
	}
	if last == 0 {
		return sql
	}
	b.WriteString(sql[last:])
	return b.String()
}

// optLiteral is s as a string literal of either dialect (the optimizer
// tables' values, which hold no quote or backslash of their own).
func optLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// supportedVersionsRows is SUPPORTED_OPTIMIZER_VERSIONS: Google's versions,
// in its columns' order (VERSION, RELEASE_DATE, IS_DEFAULT).
func supportedVersionsRows(pg bool) string {
	var parts []string
	for i, v := range optimizerVersions {
		def := v.version == optimizerVersionDefault
		var row string
		switch {
		case pg && i == 0:
			row = fmt.Sprintf("SELECT CAST(%d AS bigint) AS version, CAST(%s AS date) AS release_date, %t AS is_default", v.version, optLiteral(v.date), def)
		case pg:
			row = fmt.Sprintf("SELECT CAST(%d AS bigint), CAST(%s AS date), %t", v.version, optLiteral(v.date), def)
		case i == 0:
			row = fmt.Sprintf("SELECT %d AS VERSION, DATE %s AS RELEASE_DATE, %s AS IS_DEFAULT", v.version, optLiteral(v.date), strings.ToUpper(strconv.FormatBool(def)))
		default:
			row = fmt.Sprintf("SELECT %d, DATE %s, %s", v.version, optLiteral(v.date), strings.ToUpper(strconv.FormatBool(def)))
		}
		parts = append(parts, row)
	}
	return strings.Join(parts, " UNION ALL ")
}

// statisticsRows is SPANNER_STATISTICS (ref, the engine's own, empty)
// with the database's packages. CATALOG_NAME is "" (Information schema);
// SCHEMA_NAME is "" in GoogleSQL, the default schema, and 'public' in
// PostgreSQL, as the PostgreSQL DATABASE_OPTIONS query Google gives reads
// the database's options; PostgreSQL's allow_gc, a character varying on
// the engine, is 'YES' or 'NO', as PostgreSQL's information schema writes
// a boolean: UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/information-schema-pg>: no example rows)
func statisticsRows(ref string, pg bool, ps []statsPackage) string {
	out := "SELECT * FROM " + ref
	for _, p := range ps {
		if pg {
			gc := "'NO'"
			if p.allowGC {
				gc = "'YES'"
			}
			out += fmt.Sprintf(" UNION ALL SELECT CAST('' AS character varying), CAST('public' AS character varying), CAST(%s AS character varying), CAST(%s AS character varying)", optLiteral(p.name), gc)
		} else {
			out += fmt.Sprintf(" UNION ALL SELECT '', '', %s, %s", optLiteral(p.name), strings.ToUpper(strconv.FormatBool(p.allowGC)))
		}
	}
	return out
}

// databaseOptionRows is DATABASE_OPTIONS (ref, the engine's) with the
// database's optimizer options, typed as the engine types its own:
// GoogleSQL INT64 and STRING, PostgreSQL bigint and character varying; in
// the catalog and schema the engine gives an option ALTER DATABASE sets
// ("" and "", PostgreSQL "" and 'public', measured 2026-12-01).
func databaseOptionRows(ref string, pg bool, o *dbOptimizer) string {
	out := "SELECT * FROM " + ref
	row := func(name, typ, value string) {
		if pg {
			out += fmt.Sprintf(" UNION ALL SELECT CAST('' AS character varying), CAST('public' AS character varying), CAST(%s AS character varying), CAST(%s AS character varying), CAST(%s AS character varying)",
				optLiteral(name), optLiteral(typ), optLiteral(value))
		} else {
			out += fmt.Sprintf(" UNION ALL SELECT '', '', %s, %s, %s", optLiteral(name), optLiteral(typ), optLiteral(value))
		}
	}
	if o.Version != 0 {
		typ := "INT64"
		if pg {
			typ = "bigint"
		}
		row("optimizer_version", typ, strconv.Itoa(o.Version))
	}
	if o.Package != "" {
		typ := "STRING"
		if pg {
			typ = "character varying"
		}
		row("optimizer_statistics_package", typ, o.Package)
	}
	return out
}

// optDDL is the effect of a DDL statement the front runs itself.
type optDDL struct {
	setVersion bool
	version    int // 0 clears it
	setPackage bool
	pkg        string // "" clears it
	gcPackage  string
	allowGC    bool
	analyze    bool
}

// ddlParseError is the engine's refusal of a statement it cannot parse,
// in its words ("Error parsing Spanner DDL statement: <stmt> : <why>").
func ddlParseError(stmt, why string) error {
	return status.Errorf(codes.InvalidArgument, "Error parsing Spanner DDL statement: %s : %s", stmt, why)
}

func isWord(t token, w string) bool { return t.kind == tkIdent && strings.EqualFold(t.text, w) }

func isPunct(t token, p string) bool { return t.kind == tkPunct && t.text == p }

// literalString is a string literal token's value.
func literalString(t token) (string, bool) {
	if t.kind != tkString {
		return "", false
	}
	v := t.text
	for len(v) > 0 && (v[0] == 'r' || v[0] == 'R' || v[0] == 'b' || v[0] == 'B') {
		v = v[1:]
	}
	if len(v) >= 6 && (strings.HasPrefix(v, `"""`) || strings.HasPrefix(v, `'''`)) {
		return v[3 : len(v)-3], true
	}
	if len(v) < 2 {
		return "", false
	}
	q := string(v[0])
	return strings.ReplaceAll(v[1:len(v)-1], q+q, q), true
}

// splitOptimizerDDL splits stmt into what the engine is to run (forward,
// "" for nothing) and what the front runs itself (acts); a statement the
// front has nothing to do with is forwarded whole.
func splitOptimizerDDL(stmt string, pg bool) (forward string, acts []optDDL, err error) {
	toks, lerr := lexSQL(stmt, pg)
	if lerr != nil || len(toks) < 2 {
		return stmt, nil, nil
	}
	n := len(toks) - 1 // without EOF
	switch {
	case n == 1 && isWord(toks[0], "ANALYZE"), n == 2 && isWord(toks[0], "ANALYZE") && isPunct(toks[1], ";"):
		return "", []optDDL{{analyze: true}}, nil
	case n >= 2 && isWord(toks[0], "ALTER") && isWord(toks[1], "STATISTICS"):
		return alterStatistics(stmt, toks[:n], pg)
	case n >= 3 && isWord(toks[0], "ALTER") && isWord(toks[1], "DATABASE"):
		if pg {
			return alterDatabasePG(stmt, toks[:n])
		}
		return alterDatabaseOptions(stmt, toks[:n])
	}
	return stmt, nil, nil
}

// alterStatistics is `ALTER STATISTICS <package> SET OPTIONS (allow_gc =
// { true | false })`, PostgreSQL's package `spanner."<package>"`.
func alterStatistics(stmt string, toks []token, pg bool) (string, []optDDL, error) {
	i := 2
	if pg {
		if i+2 >= len(toks) || !isWord(toks[i], "spanner") || !isPunct(toks[i+1], ".") {
			return "", nil, ddlParseError(stmt, `a statistics package is named spanner."<package_name>"`)
		}
		i += 2
	}
	if i >= len(toks) || (toks[i].kind != tkIdent && toks[i].kind != tkQIdent) {
		return "", nil, ddlParseError(stmt, "a statistics package name is expected after ALTER STATISTICS")
	}
	pkg := toks[i].text
	i++
	if i+7 != len(toks) || !isWord(toks[i], "SET") || !isWord(toks[i+1], "OPTIONS") || !isPunct(toks[i+2], "(") ||
		!isWord(toks[i+3], "allow_gc") || !isPunct(toks[i+4], "=") || !isPunct(toks[len(toks)-1], ")") {
		// allow_gc is the one option (the DDL references)
		return "", nil, ddlParseError(stmt, "expected SET OPTIONS (allow_gc = { true | false })")
	}
	switch v := toks[i+5]; {
	case isWord(v, "true"):
		return "", []optDDL{{gcPackage: pkg, allowGC: true}}, nil
	case isWord(v, "false"):
		return "", []optDDL{{gcPackage: pkg, allowGC: false}}, nil
	}
	return "", nil, ddlParseError(stmt, "allow_gc takes true or false")
}

// alterDatabaseOptions is GoogleSQL's `ALTER DATABASE db SET OPTIONS (...)`:
// its optimizer options are the front's, the rest the engine's.
func alterDatabaseOptions(stmt string, toks []token) (string, []optDDL, error) {
	// ALTER DATABASE <name> SET OPTIONS ( ... )
	if len(toks) < 7 || !isWord(toks[3], "SET") || !isWord(toks[4], "OPTIONS") || !isPunct(toks[5], "(") || !isPunct(toks[len(toks)-1], ")") {
		return stmt, nil, nil
	}
	body := toks[6 : len(toks)-1]
	var entries [][]token
	depth, from := 0, 0
	for k, t := range body {
		switch {
		case isPunct(t, "(") || isPunct(t, "["):
			depth++
		case isPunct(t, ")") || isPunct(t, "]"):
			depth--
		case isPunct(t, ",") && depth == 0:
			entries = append(entries, body[from:k])
			from = k + 1
		}
	}
	entries = append(entries, body[from:])
	var acts []optDDL
	var others []string
	for _, e := range entries {
		if len(e) == 0 {
			return stmt, nil, nil
		}
		key := strings.ToLower(e[0].text)
		if key != "optimizer_version" && key != "optimizer_statistics_package" {
			others = append(others, stmt[e[0].start:e[len(e)-1].end])
			continue
		}
		if len(e) != 3 || !isPunct(e[1], "=") {
			return "", nil, ddlParseError(stmt, "expected "+key+" = <value>")
		}
		v := e[2]
		null := isWord(v, "NULL")
		switch key {
		case "optimizer_version":
			if null {
				acts = append(acts, optDDL{setVersion: true})
				continue
			}
			if v.kind != tkNumber {
				// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/reference/standard-sql/data-definition-language>: the type is { 1 ... 9 | null }, no message given)
				return "", nil, ddlParseError(stmt, "Invalid value for option optimizer_version: "+stmt[v.start:v.end]+". Expected an integer or NULL.")
			}
			n, err := strconv.Atoi(v.text)
			if err != nil || n < 1 || n > optimizerVersionLatest {
				// the query's message for a version out of range (Manage
				// the query optimizer); for the option it is
				// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/reference/standard-sql/data-definition-language>: { 1 ... 9 | null }, no message given)
				return "", nil, status.Errorf(codes.InvalidArgument, "Query optimizer version: %s is not supported", v.text)
			}
			acts = append(acts, optDDL{setVersion: true, version: n})
		case "optimizer_statistics_package":
			if null {
				acts = append(acts, optDDL{setPackage: true})
				continue
			}
			s, ok := literalString(v)
			if !ok {
				// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/reference/standard-sql/data-definition-language>: { 'package_name' | null }, no message given)
				return "", nil, ddlParseError(stmt, "Invalid value for option optimizer_statistics_package: "+stmt[v.start:v.end]+". Expected a string or NULL.")
			}
			acts = append(acts, optDDL{setPackage: true, pkg: s})
		}
	}
	if len(acts) == 0 {
		return stmt, nil, nil
	}
	if len(others) == 0 {
		return "", acts, nil
	}
	return stmt[:toks[5].end] + strings.Join(others, ", ") + ")", acts, nil
}

// alterDatabasePG is PostgreSQL's `ALTER DATABASE db SET
// spanner.optimizer_version { TO | = } { n | DEFAULT }` and `RESET
// spanner.optimizer_version`, and the same for
// spanner.optimizer_statistics_package.
func alterDatabasePG(stmt string, toks []token) (string, []optDDL, error) {
	i := 3
	if i >= len(toks) {
		return stmt, nil, nil
	}
	reset := isWord(toks[i], "RESET")
	if !reset && !isWord(toks[i], "SET") {
		return stmt, nil, nil
	}
	i++
	param := ""
	switch {
	case i < len(toks) && toks[i].kind == tkQIdent:
		param = strings.ToLower(toks[i].text)
		i++
	case i+2 < len(toks) && toks[i].kind == tkIdent && isPunct(toks[i+1], ".") && (toks[i+2].kind == tkIdent || toks[i+2].kind == tkQIdent):
		param = strings.ToLower(toks[i].text) + "." + strings.ToLower(toks[i+2].text)
		i += 3
	default:
		return stmt, nil, nil
	}
	if param != "spanner.optimizer_version" && param != "spanner.optimizer_statistics_package" {
		return stmt, nil, nil
	}
	isVersion := param == "spanner.optimizer_version"
	clear := func() []optDDL {
		if isVersion {
			return []optDDL{{setVersion: true}}
		}
		return []optDDL{{setPackage: true}}
	}
	if reset {
		if i != len(toks) {
			return "", nil, ddlParseError(stmt, "unexpected text after RESET "+param)
		}
		return "", clear(), nil
	}
	if i >= len(toks) || !(isWord(toks[i], "TO") || isPunct(toks[i], "=")) {
		return "", nil, ddlParseError(stmt, "expected TO or = after "+param)
	}
	i++
	if i+1 != len(toks) {
		return "", nil, ddlParseError(stmt, "expected one value for "+param)
	}
	v := toks[i]
	if isWord(v, "DEFAULT") {
		return "", clear(), nil
	}
	if isVersion {
		n, err := strconv.Atoi(v.text)
		if v.kind != tkNumber || err != nil || n < 1 || n > optimizerVersionLatest {
			// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/reference/postgresql/data-definition-language>: { 1 ... 9 | DEFAULT }, no message given)
			return "", nil, status.Errorf(codes.InvalidArgument, "Query optimizer version: %s is not supported", stmt[v.start:v.end])
		}
		return "", []optDDL{{setVersion: true, version: n}}, nil
	}
	// the package: a string literal (the DDL reference) or, as Manage the
	// query optimizer writes it, a double-quoted name
	name, ok := literalString(v)
	if !ok && (v.kind == tkQIdent || v.kind == tkIdent) {
		name, ok = v.text, true
	}
	if !ok {
		return "", nil, ddlParseError(stmt, "expected a statistics package name or DEFAULT for "+param)
	}
	return "", []optDDL{{setPackage: true, pkg: name}}, nil
}

// splitDDL splits a DDL batch: the statements the engine is to run, and,
// for each statement of the batch, what the front runs itself.
func splitDDL(stmts []string, pg bool) (forward []string, fwdIndex []int, acts [][]optDDL, err error) {
	acts = make([][]optDDL, len(stmts))
	for k, st := range stmts {
		f, a, err := splitOptimizerDDL(st, pg)
		if err != nil {
			return nil, nil, nil, err
		}
		acts[k] = a
		if f != "" {
			forward = append(forward, f)
			fwdIndex = append(fwdIndex, k)
		}
	}
	return forward, fwdIndex, acts, nil
}

// hasOptimizerDDL says whether any statement may be one the front runs.
func hasOptimizerDDL(stmts []string) bool {
	for _, st := range stmts {
		l := strings.ToLower(st)
		if strings.Contains(l, "optimizer_") || strings.Contains(l, "statistics") || strings.Contains(l, "analyze") {
			return true
		}
	}
	return false
}

// applyOptimizerDDL checks acts against database's state, in the batch's
// order, and returns the state they leave, without keeping it.
func (s *Instances) applyOptimizerDDL(database string, pg bool, acts [][]optDDL, now time.Time, trusted bool) (*dbOptimizer, error) {
	o := s.optimizerOf(database, true)
	prefix := "auto_"
	if pg {
		prefix = "analyze_"
	}
	for _, as := range acts {
		for _, a := range as {
			switch {
			case a.analyze:
				o.Analyzed = append(o.Analyzed, packageName(prefix, now))
			case a.setVersion:
				o.Version = a.version
			case a.setPackage:
				if a.pkg != "" && !trusted {
					if _, ok := o.pkg(a.pkg, now); !ok {
						// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/query-optimizer/manage-query-optimizer>: "any available statistics package version", no message given)
						return nil, status.Errorf(codes.FailedPrecondition, "Statistics package %s does not exist.", a.pkg)
					}
				}
				o.Package = a.pkg
			case a.gcPackage != "":
				if _, ok := o.pkg(a.gcPackage, now); !ok {
					// UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/reference/standard-sql/data-definition-language>: "The name of an existing query optimizer statistics package", no message given)
					return nil, status.Errorf(codes.FailedPrecondition, "Statistics package %s does not exist.", a.gcPackage)
				}
				if o.AllowGC == nil {
					o.AllowGC = map[string]bool{}
				}
				o.AllowGC[a.gcPackage] = a.allowGC
			}
		}
	}
	return o, nil
}

// updateOptimizerDDL runs a batch with statements the front runs itself:
// it checks them, runs the rest on the engine, which takes or refuses
// the batch whole, keeps their effect if it took it, and answers the
// batch's operation with every statement.
func (d databases) updateOptimizerDDL(ctx context.Context, req *databasepb.UpdateDatabaseDdlRequest) (*longrunningpb.Operation, bool, error) {
	s := d.s
	stmts := req.GetStatements()
	pg := s.isPGDatabase(ctx, req.GetDatabase())
	forward, fwdIndex, acts, err := splitDDL(stmts, pg)
	if err != nil {
		return nil, true, err
	}
	front := false
	for _, a := range acts {
		front = front || len(a) > 0
	}
	if !front {
		return nil, false, nil
	}
	if _, err := s.emuDB.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: req.GetDatabase()}); err != nil {
		return nil, true, err
	}
	now := s.now()
	next, err := s.applyOptimizerDDL(req.GetDatabase(), pg, acts, now, false)
	if err != nil {
		return nil, true, err
	}
	name := ""
	stamps := make([]*timestamppb.Timestamp, len(stmts))
	if len(forward) > 0 {
		r := proto.Clone(req).(*databasepb.UpdateDatabaseDdlRequest)
		r.Statements = forward
		op, err := s.emuDB.UpdateDatabaseDdl(ctx, r)
		if err != nil {
			return nil, true, err
		}
		if op.GetError() != nil {
			return op, true, nil
		}
		name = op.GetName()
		meta := &databasepb.UpdateDatabaseDdlMetadata{}
		if op.GetMetadata().UnmarshalTo(meta) == nil {
			for k, ts := range meta.GetCommitTimestamps() {
				if k < len(fwdIndex) {
					stamps[fwdIndex[k]] = ts
				}
			}
		}
		s.trackRoles(req.GetDatabase(), forward, pg)
	}
	for k := range stamps {
		if stamps[k] == nil {
			stamps[k] = timestamppb.New(now)
		}
	}
	s.mu.Lock()
	s.optimizers[req.GetDatabase()] = next
	s.mu.Unlock()
	if name == "" {
		id := req.GetOperationId()
		if id == "" {
			id = opID()
		}
		name = req.GetDatabase() + "/operations/" + id
	}
	meta, err := anypb.New(&databasepb.UpdateDatabaseDdlMetadata{Database: req.GetDatabase(), Statements: stmts, CommitTimestamps: stamps})
	if err != nil {
		return nil, true, status.Errorf(codes.Internal, "operation metadata: %v", err)
	}
	resp, _ := anypb.New(&emptypb.Empty{})
	return s.record(&longrunningpb.Operation{Name: name, Metadata: meta, Done: true,
		Result: &longrunningpb.Operation_Response{Response: resp}}), true, nil
}

// optimizerDDL are database's optimizer options as GetDatabaseDdl lists
// them, put into the engine's own statements (stmts): GoogleSQL's options
// in the one ALTER DATABASE ... SET OPTIONS, which comes first, each
// option's name in order; PostgreSQL's one ALTER DATABASE ... SET each,
// after the engine's (measured: the engine lists them so). Spanner's own
// layout of several options is UNVERIFIED (docs re-read 2026-12-01 <https://docs.cloud.google.com/spanner/docs/reference/rpc/google.spanner.admin.database.v1#getdatabaseddlresponse>: no example).
func optimizerDDL(database string, pg bool, o *dbOptimizer, stmts []string) []string {
	if o == nil || (o.Version == 0 && o.Package == "") {
		return stmts
	}
	id := database[strings.LastIndex(database, "/")+1:]
	if pg {
		out := append([]string(nil), stmts...)
		if o.Version != 0 {
			out = append(out, fmt.Sprintf(`ALTER DATABASE %s SET "spanner.optimizer_version" = %d`, id, o.Version))
		}
		if o.Package != "" {
			out = append(out, fmt.Sprintf(`ALTER DATABASE %s SET "spanner.optimizer_statistics_package" = %s`, id, optLiteral(o.Package)))
		}
		return out
	}
	var opts []string
	if o.Version != 0 {
		opts = append(opts, fmt.Sprintf("optimizer_version = %d", o.Version))
	}
	if o.Package != "" {
		opts = append(opts, "optimizer_statistics_package = "+optLiteral(o.Package))
	}
	out := append([]string(nil), stmts...)
	for k, st := range out {
		toks, err := lexSQL(st, false)
		if err == nil && len(toks) > 6 && isWord(toks[0], "ALTER") && isWord(toks[1], "DATABASE") && isWord(toks[3], "SET") &&
			isWord(toks[4], "OPTIONS") && isPunct(toks[5], "(") {
			body := strings.TrimSpace(st[toks[5].end:strings.LastIndex(st, ")")])
			all := append(opts, splitOptionList(body)...)
			sort.Strings(all)
			out[k] = st[:toks[5].end] + strings.Join(all, ", ") + ")"
			return out
		}
	}
	return append([]string{fmt.Sprintf("ALTER DATABASE %s SET OPTIONS (%s)", id, strings.Join(opts, ", "))}, out...)
}

// splitOptionList splits an option list at its top-level commas.
func splitOptionList(body string) []string {
	var out []string
	depth, from := 0, 0
	inQuote := byte(0)
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inQuote != 0:
			if c == '\\' {
				i++
			} else if c == inQuote {
				inQuote = 0
			}
		case c == '\'' || c == '"':
			inQuote = c
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			depth--
		case c == ',' && depth == 0:
			out = append(out, strings.TrimSpace(body[from:i]))
			from = i + 1
		}
	}
	if t := strings.TrimSpace(body[from:]); t != "" {
		out = append(out, t)
	}
	return out
}

// optimizerOrNone is ctx's optimizer in effect, or none.
func optimizerOrNone(ctx context.Context) optimizerInEffect {
	eff, _ := optimizerFrom(ctx)
	return eff
}

// restHintedData is a REST executeBatchDml or partitionQuery call, which
// the front answers when its statements may carry an optimizer hint.
var restHintedData = regexp.MustCompile(`^/v1/(` + pDB + `/sessions/[^/:]+):(executeBatchDml|partitionQuery)$`)

// claimsRESTHinted says whether r is a REST executeBatchDml or
// partitionQuery call whose statements may carry an optimizer hint; its
// body is put back for whoever answers it.
func claimsRESTHinted(r *http.Request) bool {
	if r.Method != http.MethodPost || r.Body == nil || !restHintedData.MatchString(r.URL.Path) {
		return false
	}
	b, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(b))
	return err == nil && bytes.Contains(bytes.ToLower(b), []byte("optimizer_"))
}

// serveRESTHinted answers a call claimsRESTHinted claimed as the gRPC
// method does.
func (s *Instances) serveRESTHinted(w http.ResponseWriter, r *http.Request) {
	m := restHintedData.FindStringSubmatch(r.URL.Path)
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeError(w, status.Errorf(codes.InvalidArgument, "Invalid JSON payload received. %v", err))
		return
	}
	d := cacheData{s: s}
	u := protojson.UnmarshalOptions{DiscardUnknown: true}
	var resp proto.Message
	if m[2] == "executeBatchDml" {
		req := &spannerpb.ExecuteBatchDmlRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			resp, err = d.ExecuteBatchDml(r.Context(), req)
		}
	} else {
		req := &spannerpb.PartitionQueryRequest{}
		if err = u.Unmarshal(b, req); err == nil {
			req.Session = m[1]
			resp, err = d.PartitionQuery(r.Context(), req)
		}
	}
	if err != nil {
		if _, ok := status.FromError(err); !ok {
			err = status.Errorf(codes.InvalidArgument, "Invalid JSON payload received. %v", err)
		}
		writeError(w, err)
		return
	}
	out, err := protojson.Marshal(resp)
	if err != nil {
		writeError(w, status.Errorf(codes.Internal, "encoding the response: %v", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(out)
}
