package datamigration

import (
	"fmt"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
)

// applyRules applies a workspace's enabled mapping rules, in rule_order,
// to the DRAFT entities (draft[i] the conversion of source[i]), as the
// MappingRule reference describes each (read 2026-12-02): renames,
// entity_move, the column changes, filter_table_columns and
// set_table_primary_key. A rule's filter is matched against the SOURCE
// entities' names, case-insensitively: entities their full names, parent_entity
// a schema (or schema.table for a column, constraint or index), and the
// prefix, suffix and contains filters the short name. The other rules
// (conditional_column_set_value, convert_rowid_column,
// single_package_change, source_sql_change) are Oracle's or need the
// conversion engine's code conversion, and change nothing here
// (docs/gaps.md).
func applyRules(source, draft []*dmspb.DatabaseEntity, rules []*dmspb.MappingRule) {
	for _, r := range rules {
		if st := r.GetState(); st != dmspb.MappingRule_ENABLED && st != dmspb.MappingRule_STATE_UNSPECIFIED {
			continue
		}
		scope := r.GetRuleScope()
		if scope == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN {
			applyColumnRule(source, draft, r)
			continue
		}
		for i, s := range source {
			if draft[i] == nil || s.GetEntityType() != scope || !ruleMatches(r.GetFilter(), s.GetParentEntity(), s.GetShortName()) {
				continue
			}
			applyEntityRule(draft, i, r)
		}
	}
}

// ruleMatches reports whether an entity named parent.short matches f.
func ruleMatches(f *dmspb.MappingRuleFilter, parent, short string) bool {
	full := short
	if parent != "" {
		full = parent + "." + short
	}
	if es := f.GetEntities(); len(es) > 0 {
		ok := false
		for _, e := range es {
			ok = ok || strings.EqualFold(e, full)
		}
		if !ok {
			return false
		}
	}
	if p := f.GetParentEntity(); p != "" && !strings.EqualFold(p, parent) && !strings.EqualFold(p, schemaOf(parent)) {
		return false
	}
	l := strings.ToLower(short)
	if p := f.GetEntityNamePrefix(); p != "" && !strings.HasPrefix(l, strings.ToLower(p)) {
		return false
	}
	if p := f.GetEntityNameSuffix(); p != "" && !strings.HasSuffix(l, strings.ToLower(p)) {
		return false
	}
	if p := f.GetEntityNameContains(); p != "" && !strings.Contains(l, strings.ToLower(p)) {
		return false
	}
	return true
}

func schemaOf(parent string) string {
	if i := strings.Index(parent, "."); i >= 0 {
		return parent[:i]
	}
	return parent
}

// renamed is a name after a multi_entity_rename: the pattern's {name}
// is the source name transformed.
func renamed(m *dmspb.MultiEntityRename, name string) string {
	switch m.GetSourceNameTransformation() {
	case dmspb.EntityNameTransformation_ENTITY_NAME_TRANSFORMATION_LOWER_CASE:
		name = strings.ToLower(name)
	case dmspb.EntityNameTransformation_ENTITY_NAME_TRANSFORMATION_UPPER_CASE:
		name = strings.ToUpper(name)
	case dmspb.EntityNameTransformation_ENTITY_NAME_TRANSFORMATION_CAPITALIZED_CASE:
		if name != "" {
			name = strings.ToUpper(name[:1]) + strings.ToLower(name[1:])
		}
	}
	p := m.GetNewNamePattern()
	if p == "" {
		p = "{name}"
	}
	return strings.ReplaceAll(p, "{name}", name)
}

func applyEntityRule(draft []*dmspb.DatabaseEntity, i int, r *dmspb.MappingRule) {
	d := draft[i]
	rename := func(to string) {
		old := d.GetShortName()
		d.ShortName = to
		if d.GetEntityType() == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA {
			for _, o := range draft {
				if o != nil && o.GetParentEntity() == old {
					o.ParentEntity = to
				}
			}
		}
	}
	switch {
	case r.GetSingleEntityRename() != nil:
		rename(r.GetSingleEntityRename().GetNewName())
	case r.GetMultiEntityRename() != nil:
		rename(renamed(r.GetMultiEntityRename(), d.GetShortName()))
	case r.GetEntityMove() != nil:
		if d.GetEntityType() != dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA {
			d.ParentEntity = r.GetEntityMove().GetNewSchema()
		}
	case r.GetFilterTableColumns() != nil:
		t := d.GetTable()
		if t == nil {
			return
		}
		f := r.GetFilterTableColumns()
		in := func(list []string, name string) bool {
			for _, x := range list {
				if strings.EqualFold(x, name) {
					return true
				}
			}
			return false
		}
		var keep []*dmspb.ColumnEntity
		for _, c := range t.GetColumns() {
			src := columnSource(c)
			if len(f.GetIncludeColumns()) > 0 && !in(f.GetIncludeColumns(), src) || in(f.GetExcludeColumns(), src) {
				continue
			}
			keep = append(keep, c)
		}
		t.Columns = keep
	case r.GetSetTablePrimaryKey() != nil:
		t := d.GetTable()
		if t == nil {
			return
		}
		p := r.GetSetTablePrimaryKey()
		var cons []*dmspb.ConstraintEntity
		for _, k := range t.GetConstraints() {
			if k.GetType() != "PRIMARY_KEY" {
				cons = append(cons, k)
			}
		}
		name := p.GetPrimaryKey()
		if name == "" {
			name = d.GetShortName() + "_pk"
		}
		var cols []string
		for _, c := range p.GetPrimaryKeyColumns() {
			cols = append(cols, draftColumn(t, c))
		}
		t.Constraints = append([]*dmspb.ConstraintEntity{{Name: name, Type: "PRIMARY_KEY", TableColumns: cols}}, cons...)
	}
}

// draftColumn is the DRAFT name of a table's column a rule names by its
// SOURCE name.
func draftColumn(t *dmspb.TableEntity, source string) string {
	for _, c := range t.GetColumns() {
		if strings.EqualFold(columnSource(c), source) {
			return c.GetName()
		}
	}
	return pgIdent(source)
}

// applyColumnRule applies a COLUMN-scoped rule to the columns of the
// tables it matches; a renamed column's constraints and indexes follow it.
func applyColumnRule(source, draft []*dmspb.DatabaseEntity, r *dmspb.MappingRule) {
	for i, s := range source {
		st, d := s.GetTable(), draft[i]
		if st == nil || d == nil {
			continue
		}
		table := fullName(s)
		for _, c := range d.GetTable().GetColumns() {
			src := columnSource(c)
			var sc *dmspb.ColumnEntity
			for _, x := range st.GetColumns() {
				if strings.EqualFold(x.GetName(), src) {
					sc = x
				}
			}
			if sc == nil || !ruleMatches(r.GetFilter(), table, src) {
				continue
			}
			setFeature(c, featSource, src)
			switch {
			case r.GetSingleEntityRename() != nil:
				renameColumn(d.GetTable(), c, r.GetSingleEntityRename().GetNewName())
			case r.GetMultiEntityRename() != nil:
				renameColumn(d.GetTable(), c, renamed(r.GetMultiEntityRename(), c.GetName()))
			case r.GetMultiColumnDataTypeChange() != nil:
				m := r.GetMultiColumnDataTypeChange()
				if !strings.EqualFold(sc.GetDataType(), m.GetSourceDataTypeFilter()) {
					continue
				}
				c.DataType = typeWith(m.GetNewDataType(), m.GetOverrideLength(), m.GetOverridePrecision(), m.GetOverrideScale(), m.GetOverrideFractionalSecondsPrecision())
				setFeature(c, featTypeChanged, true)
			case r.GetSingleColumnChange() != nil:
				m := r.GetSingleColumnChange()
				if m.GetDataType() != "" {
					c.DataType = typeWith(m.GetDataType(), m.GetLength(), m.GetPrecision(), m.GetScale(), m.GetFractionalSecondsPrecision())
					setFeature(c, featTypeChanged, true)
				}
				c.Nullable = m.GetNullable()
				if m.GetComment() != "" {
					c.Comment = m.GetComment()
				}
			}
		}
	}
}

// typeWith is a data type with its length, precision and scale, or
// fractional seconds precision.
func typeWith(t string, length int64, precision, scale, fsp int32) string {
	switch {
	case length > 0:
		return fmt.Sprintf("%s(%d)", t, length)
	case precision > 0:
		return fmt.Sprintf("%s(%d,%d)", t, precision, scale)
	case fsp > 0:
		return fmt.Sprintf("%s(%d)", t, fsp)
	}
	return t
}

func renameColumn(t *dmspb.TableEntity, c *dmspb.ColumnEntity, to string) {
	old := c.GetName()
	c.Name = to
	fix := func(cols []string) {
		for i, x := range cols {
			if x == old {
				cols[i] = to
			}
		}
	}
	for _, k := range t.GetConstraints() {
		fix(k.TableColumns)
	}
	for _, x := range t.GetIndices() {
		fix(x.TableColumns)
	}
}
