package datamigration

import (
	"fmt"
	"regexp"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Conversion mapping files (#2257): importMappingRules with
// IMPORT_RULES_FILE_FORMAT_ORATOPG_CONFIG_FILE, the Ora2Pg-style
// directives Google documents for Oracle conversion workspaces
// (oracle-to-postgresql/about-conversion-workspaces, read 2026-11-28),
// each turned into the mapping rules that do the same:
//
//	EXPORT_SCHEMA 1                     mandatory in every file
//	SCHEMA NAME                         scopes the file's other directives
//	CASE_HANDLING LOWERCASE|UPPERCASE|PRESERVE_ORIGINAL   multiEntityRename
//	REPLACE_TABLES a:b ...              singleEntityRename (tables)
//	REPLACE_COLS t(a:b,...),...         singleEntityRename (columns)
//	RENAME_<TYPE>S a:b ...              singleEntityRename
//	RENAME_COLUMNS t.a:b ...            singleEntityRename (columns)
//	RENAME_SCHEMA a:b                   singleEntityRename, once per file
//	MOVE_<TYPE>S a:schema ...           entityMove
//	DATA_TYPE ORA:PG,...                multiColumnDataTypeChange
//	MODIFY_TYPE t:c:TYPE,...            singleColumnChange
//	GENERATE_MISSING_PK 0|1             convertRowidColumn (1, the default)
//
// The documented precedence is kept in rule_order (lower applies first, a
// later rule overriding it): CASE_HANDLING, then REPLACE_*, then RENAME_*
// ("RENAME_* and MOVE_* take precedence over CASE_HANDLING", RENAME_TABLES
// overrides REPLACE_TABLES), then MOVE_* ("Renames run before moves"),
// then the type changes. A directive not listed above is refused, as are
// conflicting CASE_HANDLING values across files ("Conflicting values
// across files raise an error during schema import"); the error texts are
// CloudBurrow's (UNVERIFIED).
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/oracle-to-postgresql/about-conversion-workspaces

const (
	orderCase    = 100
	orderReplace = 200
	orderRename  = 300
	orderMove    = 400
	orderType    = 500
	orderModify  = 600
	orderPK      = 700
)

var renameTypes = map[string]dmspb.DatabaseEntityType{
	"TABLES":             dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE,
	"VIEWS":              dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_VIEW,
	"MATERIALIZED_VIEWS": dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_MATERIALIZED_VIEW,
	"SEQUENCES":          dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SEQUENCE,
	"FUNCTIONS":          dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_FUNCTION,
	"STORED_PROCEDURES":  dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_STORED_PROCEDURE,
	"PROCEDURES":         dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_STORED_PROCEDURE,
	"PACKAGES":           dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_DATABASE_PACKAGE,
	"UDTS":               dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_UDT,
	"SYNONYMS":           dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SYNONYM,
	"INDEXES":            dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_INDEX,
	"CONSTRAINTS":        dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_CONSTRAINT,
	"TRIGGERS":           dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TRIGGER,
}

// caseScopes are the entity types CASE_HANDLING renames.
var caseScopes = []dmspb.DatabaseEntityType{
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_CONSTRAINT,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_INDEX,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_VIEW,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_MATERIALIZED_VIEW,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SEQUENCE,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_FUNCTION,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_STORED_PROCEDURE,
	dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_UDT,
}

var replaceColsRE = regexp.MustCompile(`([^\s(),]+)\(([^)]*)\)`)

type mappingFile struct {
	name     string
	schema   string
	order    int64
	rules    []*dmspb.MappingRule
	renamedS bool
}

func (f *mappingFile) errf(line int, format string, a ...any) error {
	return apierror.InvalidArgument("%s line %d: %s", f.name, line, fmt.Sprintf(format, a...))
}

// qualify is name as a fully qualified entity name: SCHEMA's when the
// file sets one and name is not qualified.
func (f *mappingFile) qualify(line int, name string, parts int) (string, error) {
	name = strings.Trim(name, `"`)
	if strings.Count(name, ".") >= parts-1 {
		return name, nil
	}
	if f.schema == "" {
		return "", f.errf(line, "%q is not fully qualified (SCHEMA.OBJECT) and the file sets no SCHEMA", name)
	}
	return f.schema + "." + name, nil
}

func (f *mappingFile) add(scope dmspb.DatabaseEntityType, order int64, display string, filter *dmspb.MappingRuleFilter, m *dmspb.MappingRule) {
	m.RuleScope, m.Filter, m.RuleOrder, m.DisplayName = scope, filter, order, display
	f.order++
	m.RuleOrder += f.order
	f.rules = append(f.rules, m)
}

func pairs(line string) [][2]string {
	var out [][2]string
	for _, p := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
		if i := strings.LastIndex(p, ":"); i > 0 {
			out = append(out, [2]string{strings.Trim(p[:i], `"`), strings.Trim(p[i+1:], `"`)})
		} else {
			out = append(out, [2]string{p, ""})
		}
	}
	return out
}

// parseMappingFiles turns conversion mapping files into mapping rules.
func parseMappingFiles(files []*dmspb.ImportMappingRulesRequest_RulesFile) ([]*dmspb.MappingRule, error) {
	var out []*dmspb.MappingRule
	caseSeen := ""
	for _, rf := range files {
		f := &mappingFile{name: rf.GetRulesSourceFilename()}
		if f.name == "" {
			f.name = "rules file"
		}
		exported := false
		for i, raw := range strings.Split(rf.GetRulesContent(), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			n := i + 1
			dir, val, _ := strings.Cut(line, " ")
			if j := strings.IndexByte(dir, '\t'); j >= 0 {
				dir, val = line[:j], line[j+1:]
			}
			dir, val = strings.ToUpper(strings.TrimSpace(dir)), strings.TrimSpace(val)
			switch {
			case dir == "EXPORT_SCHEMA":
				if val != "1" && val != "0" {
					return nil, f.errf(n, "EXPORT_SCHEMA takes 1 or 0, not %q", val)
				}
				exported = true
			case dir == "SCHEMA":
				if val == "" {
					return nil, f.errf(n, "SCHEMA needs a schema name")
				}
				f.schema = strings.Trim(val, `"`)
			case dir == "CASE_HANDLING":
				var tr dmspb.EntityNameTransformation
				switch strings.ToUpper(val) {
				case "LOWERCASE":
					tr = dmspb.EntityNameTransformation_ENTITY_NAME_TRANSFORMATION_LOWER_CASE
				case "UPPERCASE":
					tr = dmspb.EntityNameTransformation_ENTITY_NAME_TRANSFORMATION_UPPER_CASE
				case "PRESERVE_ORIGINAL":
					tr = dmspb.EntityNameTransformation_ENTITY_NAME_TRANSFORMATION_NO_TRANSFORMATION
				default:
					return nil, f.errf(n, "CASE_HANDLING takes UPPERCASE, LOWERCASE or PRESERVE_ORIGINAL, not %q", val)
				}
				if caseSeen != "" && caseSeen != strings.ToUpper(val) {
					return nil, f.errf(n, "CASE_HANDLING %s conflicts with CASE_HANDLING %s in another file", strings.ToUpper(val), caseSeen)
				}
				caseSeen = strings.ToUpper(val)
				// "It is global and ignores SCHEMA."
				for _, sc := range caseScopes {
					f.add(sc, orderCase, "CASE_HANDLING "+caseSeen, &dmspb.MappingRuleFilter{},
						&dmspb.MappingRule{Details: &dmspb.MappingRule_MultiEntityRename{MultiEntityRename: &dmspb.MultiEntityRename{
							NewNamePattern: "{name}", SourceNameTransformation: tr}}})
				}
			case dir == "GENERATE_MISSING_PK":
				switch val {
				case "1":
					f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, orderPK, "GENERATE_MISSING_PK 1", &dmspb.MappingRuleFilter{},
						&dmspb.MappingRule{Details: &dmspb.MappingRule_ConvertRowidColumn{ConvertRowidColumn: &dmspb.ConvertRowIdToColumn{OnlyIfNoPrimaryKey: true}}})
				case "0":
				default:
					return nil, f.errf(n, "GENERATE_MISSING_PK takes 1 or 0, not %q", val)
				}
			case dir == "REPLACE_TABLES":
				for _, p := range pairs(val) {
					if p[1] == "" {
						return nil, f.errf(n, "REPLACE_TABLES takes SOURCE:DESTINATION pairs, not %q", p[0])
					}
					src, err := f.qualify(n, p[0], 2)
					if err != nil {
						return nil, err
					}
					dst := p[1]
					if strings.Contains(dst, ".") {
						// "Add a schema prefix to the destination to move a table."
						schema, tbl, _ := strings.Cut(dst, ".")
						f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, orderReplace, "REPLACE_TABLES "+p[0], &dmspb.MappingRuleFilter{Entities: []string{src}},
							&dmspb.MappingRule{Details: &dmspb.MappingRule_EntityMove{EntityMove: &dmspb.EntityMove{NewSchema: schema}}})
						dst = tbl
					}
					f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, orderReplace, "REPLACE_TABLES "+p[0], &dmspb.MappingRuleFilter{Entities: []string{src}},
						&dmspb.MappingRule{Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: dst}}})
				}
			case dir == "REPLACE_COLS":
				ms := replaceColsRE.FindAllStringSubmatch(val, -1)
				if len(ms) == 0 {
					return nil, f.errf(n, "REPLACE_COLS takes TABLE(SOURCE:DESTINATION,...), not %q", val)
				}
				for _, m := range ms {
					tbl, err := f.qualify(n, m[1], 2)
					if err != nil {
						return nil, err
					}
					for _, p := range pairs(m[2]) {
						if p[1] == "" {
							return nil, f.errf(n, "REPLACE_COLS takes SOURCE:DESTINATION column pairs, not %q", p[0])
						}
						f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN, orderReplace, "REPLACE_COLS "+m[1]+"."+p[0],
							&dmspb.MappingRuleFilter{Entities: []string{tbl + "." + p[0]}},
							&dmspb.MappingRule{Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: p[1]}}})
					}
				}
			case dir == "RENAME_SCHEMA":
				if f.renamedS {
					return nil, f.errf(n, "a file can contain only one RENAME_SCHEMA directive")
				}
				f.renamedS = true
				ps := pairs(val)
				if len(ps) != 1 || ps[0][1] == "" {
					return nil, f.errf(n, "RENAME_SCHEMA takes one SOURCE:DESTINATION pair")
				}
				f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA, orderRename, "RENAME_SCHEMA "+ps[0][0], &dmspb.MappingRuleFilter{Entities: []string{ps[0][0]}},
					&dmspb.MappingRule{Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: ps[0][1]}}})
			case dir == "RENAME_COLUMNS":
				for _, p := range pairs(val) {
					if p[1] == "" || !strings.Contains(p[0], ".") {
						return nil, f.errf(n, "RENAME_COLUMNS takes TABLE.SOURCE_COLUMN:DESTINATION_COLUMN pairs, not %q", p[0])
					}
					col, err := f.qualify(n, p[0], 3)
					if err != nil {
						return nil, err
					}
					f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN, orderRename, "RENAME_COLUMNS "+p[0], &dmspb.MappingRuleFilter{Entities: []string{col}},
						&dmspb.MappingRule{Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: p[1]}}})
				}
			case strings.HasPrefix(dir, "RENAME_") || strings.HasPrefix(dir, "MOVE_"):
				verb, kind, _ := strings.Cut(dir, "_")
				scope, ok := renameTypes[kind]
				if !ok || verb == "MOVE" && (scope == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SYNONYM || scope == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_DATABASE_PACKAGE || scope == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TRIGGER) {
					return nil, f.errf(n, "%s is not a conversion mapping directive", dir)
				}
				for _, p := range pairs(val) {
					if p[1] == "" {
						return nil, f.errf(n, "%s takes SOURCE_NAME:DESTINATION pairs, not %q", dir, p[0])
					}
					src, err := f.qualify(n, p[0], 2)
					if err != nil {
						return nil, err
					}
					if verb == "MOVE" {
						f.add(scope, orderMove, dir+" "+p[0], &dmspb.MappingRuleFilter{Entities: []string{src}},
							&dmspb.MappingRule{Details: &dmspb.MappingRule_EntityMove{EntityMove: &dmspb.EntityMove{NewSchema: p[1]}}})
						continue
					}
					f.add(scope, orderRename, dir+" "+p[0], &dmspb.MappingRuleFilter{Entities: []string{src}},
						&dmspb.MappingRule{Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: p[1]}}})
				}
			case dir == "DATA_TYPE":
				for _, p := range strings.Split(val, ",") {
					from, to, ok := strings.Cut(strings.TrimSpace(p), ":")
					if !ok || from == "" || to == "" {
						return nil, f.errf(n, "DATA_TYPE takes ORACLE_TYPE:PGSQL_TYPE pairs, not %q", p)
					}
					filter := &dmspb.MappingRuleFilter{}
					if f.schema != "" {
						filter.ParentEntity = f.schema
					}
					f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN, orderType, "DATA_TYPE "+from, filter,
						&dmspb.MappingRule{Details: &dmspb.MappingRule_MultiColumnDataTypeChange{MultiColumnDataTypeChange: &dmspb.MultiColumnDatatypeChange{
							SourceDataTypeFilter: strings.TrimSpace(from), NewDataType: pgTypeAlias(strings.TrimSpace(to))}}})
				}
			case dir == "MODIFY_TYPE":
				for _, p := range strings.Split(val, ",") {
					parts := strings.SplitN(strings.TrimSpace(p), ":", 3)
					if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
						return nil, f.errf(n, "MODIFY_TYPE takes TABLE:COLUMN:TYPE, not %q", p)
					}
					tbl, err := f.qualify(n, parts[0], 2)
					if err != nil {
						return nil, err
					}
					f.add(dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN, orderModify, "MODIFY_TYPE "+parts[0]+"."+parts[1],
						&dmspb.MappingRuleFilter{Entities: []string{tbl + "." + parts[1]}},
						&dmspb.MappingRule{Details: &dmspb.MappingRule_SingleColumnChange{SingleColumnChange: &dmspb.SingleColumnChange{DataType: pgTypeAlias(parts[2])}}})
				}
			default:
				return nil, f.errf(n, "%s is not a conversion mapping directive CloudBurrow imports (docs/gaps.md)", dir)
			}
		}
		if !exported {
			return nil, apierror.InvalidArgument("%s: EXPORT_SCHEMA is a mandatory directive of every conversion mapping file", f.name)
		}
		out = append(out, f.rules...)
	}
	for _, m := range out {
		if err := checkRule(m); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pgTypeAlias resolves the PostgreSQL type aliases Google lists for
// DATA_TYPE and MODIFY_TYPE.
func pgTypeAlias(t string) string {
	switch strings.ToLower(t) {
	case "int8":
		return "BIGINT"
	case "int2":
		return "SMALLINT"
	case "int4", "int":
		return "INTEGER"
	case "float8":
		return "DOUBLE PRECISION"
	case "float4":
		return "REAL"
	case "timestamptz":
		return "TIMESTAMPTZ"
	case "uuid":
		return "UUID"
	}
	return t
}
