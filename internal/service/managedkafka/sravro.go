package managedkafka

// The schema registry's Avro schemas (#2358 round 6, ported 2026-12-03
// from github.com/hamba/avro/v2, whose v2.31.0 had three called
// denial-of-service vulnerabilities with no fixed version: GO-2026-5046,
// GO-2026-5047, GO-2026-5048). The parser, the form a normalized schema
// is stored in and the compatibility check keep hamba/avro's behaviour,
// which follows the Avro specification
// (https://avro.apache.org/docs/1.12.0/specification/):
//
//   - parsing: names and namespaces ("Names"), a record's fields, an
//     enum's symbols and default, a fixed's size, unions without nested
//     unions or two branches of one type, field defaults of their type
//     (a union's of its first branch), and named types resolved by their
//     full name in the enclosing namespace, references' types included;
//   - the normalized form: the Parsing Canonical Form's shape (full
//     names, only name, type, fields, symbols, items, values and size,
//     a named type defined where it first occurs and named after) with
//     the logical types hamba/avro recognizes kept;
//   - compatibility: "Schema Resolution", a reader resolving a writer's
//     data: promotions int to long, float, double, long to float, double,
//     float to double, string to and from bytes; unions branch by branch;
//     records, enums and fixeds matched by unqualified name or a reader
//     alias; a reader's field missing from the writer needs a default; an
//     enum symbol the reader lacks needs the reader's default; fixed sizes
//     equal.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Avro type names.
const (
	avNull    = "null"
	avBoolean = "boolean"
	avInt     = "int"
	avLong    = "long"
	avFloat   = "float"
	avDouble  = "double"
	avBytes   = "bytes"
	avString  = "string"
	avRecord  = "record"
	avError   = "error"
	avEnum    = "enum"
	avArray   = "array"
	avMap     = "map"
	avUnion   = "union"
	avFixed   = "fixed"
)

// avroSchema is a parsed Avro schema. A named type is one node however
// many times it is used, so a recursive record refers to itself.
type avroSchema struct {
	typ string // an Avro type name; avError's kind is avRecord

	// Named types.
	name, namespace, full string
	aliases               []string // full names

	fields  []*avroField // records
	symbols []string     // enums
	enumDef string       // an enum's default symbol, "" for none
	size    int          // fixeds

	items  *avroSchema   // arrays
	values *avroSchema   // maps
	types  []*avroSchema // unions

	// logical is a recognized logical type's canonical properties
	// (`"logicalType":"date"`), logicalType its name.
	logical, logicalType string
}

type avroField struct {
	name    string
	aliases []string
	typ     *avroSchema
	def     any
	hasDef  bool
}

// kind is the schema's type for resolution: an error is a record.
func (s *avroSchema) kind() string {
	if s.typ == avError {
		return avRecord
	}
	return s.typ
}

func (s *avroSchema) named() bool {
	switch s.typ {
	case avRecord, avError, avEnum, avFixed:
		return true
	}
	return false
}

// String is the schema's normalized form.
func (s *avroSchema) String() string {
	var b strings.Builder
	s.write(&b, map[*avroSchema]bool{})
	return b.String()
}

func (s *avroSchema) write(b *strings.Builder, seen map[*avroSchema]bool) {
	if s.named() {
		if seen[s] {
			b.WriteString(`"` + s.full + `"`)
			return
		}
		seen[s] = true
	}
	switch s.typ {
	case avRecord, avError:
		b.WriteString(`{"name":"` + s.full + `","type":"` + s.typ + `","fields":[`)
		for i, f := range s.fields {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"name":"` + f.name + `","type":`)
			f.typ.write(b, seen)
			b.WriteByte('}')
		}
		b.WriteString("]}")
	case avEnum:
		b.WriteString(`{"name":"` + s.full + `","type":"enum","symbols":[`)
		for i, sym := range s.symbols {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"` + sym + `"`)
		}
		b.WriteString("]}")
	case avFixed:
		b.WriteString(`{"name":"` + s.full + `","type":"fixed","size":` + strconv.Itoa(s.size))
		if s.logical != "" {
			b.WriteString("," + s.logical)
		}
		b.WriteByte('}')
	case avArray:
		b.WriteString(`{"type":"array","items":`)
		s.items.write(b, seen)
		b.WriteByte('}')
	case avMap:
		b.WriteString(`{"type":"map","values":`)
		s.values.write(b, seen)
		b.WriteByte('}')
	case avUnion:
		b.WriteByte('[')
		for i, t := range s.types {
			if i > 0 {
				b.WriteByte(',')
			}
			t.write(b, seen)
		}
		b.WriteByte(']')
	default:
		if s.logical == "" {
			b.WriteString(`"` + s.typ + `"`)
		} else {
			b.WriteString(`{"type":"` + s.typ + `",` + s.logical + `}`)
		}
	}
}

// avroNames are the named types a schema can use, by full name and
// alias: its references' and, as they are parsed, its own.
type avroNames map[string]*avroSchema

// parseAvro parses an Avro schema whose named types may be names'. On
// success the schema's named types are added to names.
func parseAvro(payload string, names avroNames) (*avroSchema, error) {
	var v any
	d := json.NewDecoder(strings.NewReader(payload))
	d.UseNumber()
	if err := d.Decode(&v); err != nil || d.More() || trailing(d) {
		v = payload // not JSON: a bare type name
	}
	p := &avroParser{names: avroNames{}, seen: map[string]bool{}}
	for k, s := range names {
		p.names[k] = s
	}
	s, err := p.parse("", v)
	if err != nil {
		return nil, err
	}
	for k, s := range p.names {
		names[k] = s
	}
	return s, nil
}

// trailing reports whether anything but whitespace follows the decoder's
// value.
func trailing(d *json.Decoder) bool {
	var rest bytes.Buffer
	_, _ = rest.ReadFrom(d.Buffered())
	return len(bytes.TrimSpace(rest.Bytes())) > 0
}

type avroParser struct {
	names avroNames
	seen  map[string]bool // the full names this schema defines
}

func (p *avroParser) parse(ns string, v any) (*avroSchema, error) {
	switch val := v.(type) {
	case nil:
		return &avroSchema{typ: avNull}, nil
	case string:
		return p.parseName(ns, val)
	case map[string]any:
		return p.parseComplex(ns, val)
	case []any:
		return p.parseUnion(ns, val)
	}
	return nil, fmt.Errorf("avro: unknown type: %v", jsonText(v))
}

func isPrimitive(t string) bool {
	switch t {
	case avNull, avBoolean, avInt, avLong, avFloat, avDouble, avBytes, avString:
		return true
	}
	return false
}

// parseName is a primitive type or a named type, by its full name or its
// name in namespace ns.
func (p *avroParser) parseName(ns, n string) (*avroSchema, error) {
	if isPrimitive(n) {
		return &avroSchema{typ: n}, nil
	}
	if s := p.names[avroFullName(ns, n)]; s != nil {
		return s, nil
	}
	return nil, fmt.Errorf("avro: unknown type: %s", n)
}

func avroFullName(ns, n string) string {
	if ns == "" || strings.Contains(n, ".") {
		return n
	}
	return ns + "." + n
}

func (p *avroParser) parseComplex(ns string, m map[string]any) (*avroSchema, error) {
	if u, ok := m["type"].([]any); ok {
		return p.parseUnion(ns, u)
	}
	t, ok := m["type"].(string)
	if !ok {
		return nil, fmt.Errorf("avro: unknown type: %s", jsonText(m))
	}
	switch t {
	case avNull, avBoolean, avInt, avLong, avFloat, avDouble, avBytes, avString:
		return parsePrimitive(t, m), nil
	case avRecord, avError:
		return p.parseRecord(t, ns, m)
	case avEnum:
		return p.parseEnum(ns, m)
	case avArray:
		if _, ok := m["items"]; !ok {
			return nil, errors.New("avro: array must have an items key")
		}
		items, err := p.parse(ns, m["items"])
		if err != nil {
			return nil, err
		}
		return &avroSchema{typ: avArray, items: items}, nil
	case avMap:
		if _, ok := m["values"]; !ok {
			return nil, errors.New("avro: map must have an values key")
		}
		values, err := p.parse(ns, m["values"])
		if err != nil {
			return nil, err
		}
		return &avroSchema{typ: avMap, values: values}, nil
	case avFixed:
		return p.parseFixed(ns, m)
	}
	return p.parse(ns, t)
}

// parsePrimitive is a primitive type with properties, its logical type
// kept when it is one the type supports (an unknown one is ignored, as
// the specification says).
func parsePrimitive(t string, m map[string]any) *avroSchema {
	s := &avroSchema{typ: t}
	lt, _ := m["logicalType"].(string)
	switch {
	case lt == "":
	case t == avString && lt == "uuid",
		t == avInt && (lt == "date" || lt == "time-millis"),
		t == avLong && (lt == "time-micros" || lt == "timestamp-millis" || lt == "timestamp-micros" ||
			lt == "local-timestamp-millis" || lt == "local-timestamp-micros"):
		s.logical, s.logicalType = `"logicalType":"`+lt+`"`, lt
	case t == avBytes && lt == "decimal":
		s.logical, s.logicalType = decimalLogical(-1, m)
	}
	return s
}

// decimalLogical is a decimal's canonical properties, "" when its
// precision or scale is invalid for a fixed of size (-1 for bytes).
func decimalLogical(size int, m map[string]any) (string, string) {
	prec, err1 := mapInt(m, "precision")
	scale, err2 := mapInt(m, "scale")
	if err1 != nil || err2 != nil || prec <= 0 || scale < 0 || scale > prec {
		return "", ""
	}
	if size > 0 && prec > int(math.Floor(math.Log10(math.Pow(2, 8*float64(size))-1))) {
		return "", ""
	}
	out := `"logicalType":"decimal","precision":` + strconv.Itoa(prec)
	if scale > 0 {
		out += `,"scale":` + strconv.Itoa(scale)
	}
	return out, "decimal"
}

// avroName is a named type's name: its full name, the namespace its
// fields' types are in and its aliases' full names.
func avroName(n, ns string, aliases []string) (name, space, full string, al []string, err error) {
	if i := strings.LastIndexByte(n, '.'); i > -1 {
		ns, n = n[:i], n[i+1:]
	}
	full = n
	if ns != "" {
		full = ns + "." + n
	}
	for _, part := range strings.Split(full, ".") {
		if err := validAvroName(part); err != nil {
			return "", "", "", nil, fmt.Errorf("avro: invalid name part %q in name %q: %w", full, part, err)
		}
	}
	for _, a := range aliases {
		if !strings.Contains(a, ".") {
			if err := validAvroName(a); err != nil {
				return "", "", "", nil, fmt.Errorf("avro: invalid name %q: %w", a, err)
			}
			al = append(al, avroFullName(ns, a))
			continue
		}
		for _, part := range strings.Split(a, ".") {
			if err := validAvroName(part); err != nil {
				return "", "", "", nil, fmt.Errorf("avro: invalid name part %q in name %q: %w", full, part, err)
			}
		}
		al = append(al, a)
	}
	return n, ns, full, al, nil
}

// validAvroName checks a name: [A-Za-z_][A-Za-z0-9_]*.
func validAvroName(n string) error {
	if n == "" {
		return errors.New("name must be a non-empty")
	}
	for i, r := range n {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '_' || i > 0 && r >= '0' && r <= '9') {
			return fmt.Errorf("invalid name %s", n)
		}
	}
	return nil
}

// define records a named type this schema defines.
func (p *avroParser) define(s *avroSchema) error {
	if p.seen[s.full] {
		return fmt.Errorf("duplicate name %q", s.full)
	}
	p.seen[s.full] = true
	p.names[s.full] = s
	for _, a := range s.aliases {
		p.names[a] = s
	}
	return nil
}

func (p *avroParser) namedHeader(what string, ns string, m map[string]any) (*avroSchema, error) {
	n, err := mapString(m, "name")
	if err == nil {
		var space string
		space, err = mapString(m, "namespace")
		if space == "" {
			space = ns
		}
		if err == nil {
			if what != "fixed" { // a fixed has no doc
				_, err = mapString(m, "doc")
			}
		}
		if err == nil {
			var aliases []string
			if aliases, err = mapStrings(m, "aliases"); err == nil {
				if n == "" {
					return nil, errors.New("avro: non-empty name key required")
				}
				s := &avroSchema{}
				s.name, s.namespace, s.full, s.aliases, err = avroName(n, space, aliases)
				return s, err
			}
		}
	}
	return nil, fmt.Errorf("avro: error decoding %s: %w", what, err)
}

func (p *avroParser) parseRecord(t, ns string, m map[string]any) (*avroSchema, error) {
	s, err := p.namedHeader("record", ns, m)
	if err != nil {
		return nil, err
	}
	s.typ = t
	raw, present := m["fields"]
	var fields []map[string]any
	switch r := raw.(type) {
	case nil:
	case []any:
		for _, f := range r {
			fm, ok := f.(map[string]any)
			if !ok && f != nil {
				return nil, fmt.Errorf("avro: error decoding record: 'fields' expected a map, got %s", jsonText(f))
			}
			fields = append(fields, fm)
		}
	default:
		return nil, fmt.Errorf("avro: error decoding record: 'fields' expected a slice, got %s", jsonText(raw))
	}
	if !present {
		return nil, errors.New("avro: record must have an array of fields")
	}
	if err := p.define(s); err != nil {
		return nil, err
	}
	s.fields = make([]*avroField, 0, len(fields))
	names := map[string]bool{}
	for _, fm := range fields {
		f, err := p.parseField(s.namespace, fm)
		if err != nil {
			return nil, err
		}
		if names[f.name] {
			return nil, fmt.Errorf("avro: duplicate field name %q", f.name)
		}
		names[f.name] = true
		s.fields = append(s.fields, f)
	}
	return s, nil
}

func (p *avroParser) parseField(ns string, m map[string]any) (*avroField, error) {
	n, err := mapString(m, "name")
	var aliases []string
	if err == nil {
		aliases, err = mapStrings(m, "aliases")
	}
	var order string
	if err == nil {
		if _, err = mapString(m, "doc"); err == nil {
			order, err = mapString(m, "order")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("avro: error decoding field: %w", err)
	}
	if n == "" {
		return nil, errors.New("avro: non-empty name key required")
	}
	if _, ok := m["type"]; !ok {
		return nil, errors.New("avro: field requires a type")
	}
	typ, err := p.parse(ns, m["type"])
	if err != nil {
		return nil, err
	}
	if err := validAvroName(n); err != nil {
		return nil, err
	}
	for _, a := range aliases {
		if err := validAvroName(a); err != nil {
			return nil, err
		}
	}
	switch order {
	case "", "ascending", "descending", "ignore":
	default:
		return nil, fmt.Errorf("avro: field %q order %q is invalid", n, order)
	}
	f := &avroField{name: n, aliases: aliases, typ: typ}
	if def, ok := m["default"]; ok {
		if !validDefault(typ, def) {
			return nil, fmt.Errorf("avro: invalid default for field %s. %s not a %s", n, jsonText(def), typ.kind())
		}
		f.def, f.hasDef = def, true
	}
	return f, nil
}

func (p *avroParser) parseEnum(ns string, m map[string]any) (*avroSchema, error) {
	s, err := p.namedHeader("enum", ns, m)
	if err != nil {
		return nil, err
	}
	s.typ = avEnum
	if s.symbols, err = mapStrings(m, "symbols"); err == nil {
		s.enumDef, err = mapString(m, "default")
	}
	if err != nil {
		return nil, fmt.Errorf("avro: error decoding enum: %w", err)
	}
	if len(s.symbols) == 0 {
		return nil, errors.New("avro: enum must have a non-empty array of symbols")
	}
	syms := map[string]bool{}
	for _, sym := range s.symbols {
		if validAvroName(sym) != nil {
			return nil, fmt.Errorf("avro: invalid symbol %q", sym)
		}
		if syms[sym] {
			return nil, fmt.Errorf("avro: duplicate symbol %q", sym)
		}
		syms[sym] = true
	}
	if s.enumDef != "" && !syms[s.enumDef] {
		return nil, fmt.Errorf("avro: symbol default %q must be a symbol", s.enumDef)
	}
	return s, p.define(s)
}

func (p *avroParser) parseFixed(ns string, m map[string]any) (*avroSchema, error) {
	s, err := p.namedHeader("fixed", ns, m)
	if err != nil {
		return nil, err
	}
	s.typ = avFixed
	if s.size, err = mapInt(m, "size"); err != nil {
		return nil, fmt.Errorf("avro: error decoding fixed: %w", err)
	}
	if _, ok := m["size"]; !ok {
		return nil, errors.New("avro: fixed must have a size")
	}
	switch lt, _ := m["logicalType"].(string); {
	case lt == "duration" && s.size == 12:
		s.logical, s.logicalType = `"logicalType":"duration"`, lt
	case lt == "decimal":
		s.logical, s.logicalType = decimalLogical(s.size, m)
	}
	if s.size < 0 {
		return nil, errors.New("avro: fixed size cannot be negative")
	}
	return s, p.define(s)
}

func (p *avroParser) parseUnion(ns string, v []any) (*avroSchema, error) {
	s := &avroSchema{typ: avUnion}
	for _, e := range v {
		t, err := p.parse(ns, e)
		if err != nil {
			return nil, err
		}
		s.types = append(s.types, t)
	}
	seen := map[string]bool{}
	for _, t := range s.types {
		if t.typ == avUnion {
			return nil, errors.New("avro: union type cannot be a union")
		}
		n := t.typ
		switch {
		case t.named():
			n = t.full
		case t.logicalType != "":
			n += "." + t.logicalType
		}
		if seen[n] {
			return nil, errors.New("avro: union type must be unique")
		}
		seen[n] = true
	}
	return s, nil
}

// validDefault reports whether def, a JSON value, is a default of type s:
// a union's is its first branch's, a bytes' or fixed's a string of code
// points 0-255, a record's an object whose missing fields take their own
// defaults.
func validDefault(s *avroSchema, def any) bool {
	switch s.typ {
	case avNull:
		return def == nil
	case avEnum:
		v, ok := def.(string)
		return ok && slices.Contains(s.symbols, v)
	case avString:
		_, ok := def.(string)
		return ok
	case avBytes, avFixed:
		v, ok := def.(string)
		if !ok {
			return false
		}
		for _, r := range v {
			if r > 255 {
				return false
			}
		}
		return true
	case avBoolean:
		_, ok := def.(bool)
		return ok
	case avInt, avLong, avFloat, avDouble:
		_, ok := def.(json.Number)
		return ok
	case avArray:
		arr, ok := def.([]any)
		if !ok {
			return false
		}
		for _, v := range arr {
			if !validDefault(s.items, v) {
				return false
			}
		}
		return true
	case avMap:
		m, ok := def.(map[string]any)
		if !ok {
			return false
		}
		for _, v := range m {
			if !validDefault(s.values, v) {
				return false
			}
		}
		return true
	case avUnion:
		return len(s.types) > 0 && validDefault(s.types[0], def)
	case avRecord, avError:
		m, ok := def.(map[string]any)
		if !ok {
			return false
		}
		for _, f := range s.fields {
			fd := f.def
			if v, ok := m[f.name]; ok {
				fd = v
			}
			if !validDefault(f.typ, fd) {
				return false
			}
		}
		return true
	}
	return false
}

// mapString is m[k] when it is a string, "" when it is absent or null.
func mapString(m map[string]any, k string) (string, error) {
	switch v := m[k].(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	default:
		return "", fmt.Errorf("'%s' expected type 'string', got %s", k, jsonText(v))
	}
}

// mapStrings is m[k] when it is an array of strings.
func mapStrings(m map[string]any, k string) ([]string, error) {
	switch v := m[k].(type) {
	case nil:
		return nil, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, e := range v {
			s, ok := e.(string)
			if !ok && e != nil {
				return nil, fmt.Errorf("'%s[%d]' expected type 'string', got %s", k, i, jsonText(e))
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("'%s' expected an array of strings, got %s", k, jsonText(v))
	}
}

// mapInt is m[k] when it is a number, truncated, 0 when it is absent.
func mapInt(m map[string]any, k string) (int, error) {
	switch v := m[k].(type) {
	case nil:
		return 0, nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), nil
		}
		f, err := v.Float64()
		if err != nil {
			return 0, fmt.Errorf("'%s' is not a number: %s", k, v)
		}
		return int(f), nil
	default:
		return 0, fmt.Errorf("'%s' expected type 'int', got %s", k, jsonText(v))
	}
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// avroCompat checks that reader resolves data written with writer.
type avroCompat struct {
	done map[[2]*avroSchema]error
}

// errAvroChecking marks a pair being checked: met again (a recursive
// type), it is taken as compatible.
var errAvroChecking = errors.New("checking")

func avroCompatible(reader, writer *avroSchema) error {
	c := &avroCompat{done: map[[2]*avroSchema]error{}}
	return c.compatible(reader, writer)
}

func (c *avroCompat) compatible(reader, writer *avroSchema) error {
	k := [2]*avroSchema{reader, writer}
	if err, ok := c.done[k]; ok {
		if err == errAvroChecking {
			return nil
		}
		return err
	}
	c.done[k] = errAvroChecking
	err := c.match(reader, writer)
	c.done[k] = err
	return err
}

// promotes reports whether a reader of type r reads a writer's type w.
func promotes(w, r string) bool {
	switch w {
	case avInt:
		return r == avLong || r == avFloat || r == avDouble
	case avLong:
		return r == avFloat || r == avDouble
	case avFloat:
		return r == avDouble
	case avString:
		return r == avBytes
	case avBytes:
		return r == avString
	}
	return false
}

func (c *avroCompat) match(reader, writer *avroSchema) error {
	rk, wk := reader.kind(), writer.kind()
	if rk != wk {
		if wk == avUnion {
			for _, t := range writer.types {
				if err := c.compatible(reader, t); err != nil {
					return err
				}
			}
			return nil
		}
		if rk == avUnion {
			for _, t := range reader.types {
				if c.compatible(t, writer) == nil {
					return nil
				}
			}
			return fmt.Errorf("reader union lacking writer schema %s", wk)
		}
		if promotes(wk, rk) {
			return nil
		}
		return fmt.Errorf("reader schema %s not compatible with writer schema %s", rk, wk)
	}
	switch rk {
	case avArray:
		return c.compatible(reader.items, writer.items)
	case avMap:
		return c.compatible(reader.values, writer.values)
	case avFixed:
		if err := avroNameMatch(reader, writer); err != nil {
			return err
		}
		if reader.size != writer.size {
			return fmt.Errorf("%s reader and writer fixed sizes do not match", reader.full)
		}
	case avEnum:
		if err := avroNameMatch(reader, writer); err != nil {
			return err
		}
		for _, sym := range writer.symbols {
			if !slices.Contains(reader.symbols, sym) {
				if reader.enumDef != "" {
					return nil
				}
				return fmt.Errorf("reader %s is missing symbol %s", reader.full, sym)
			}
		}
	case avRecord:
		if err := avroNameMatch(reader, writer); err != nil {
			return err
		}
		for _, rf := range reader.fields {
			wf := avroWriterField(writer, rf)
			if wf == nil {
				if rf.hasDef {
					continue
				}
				return fmt.Errorf("reader field %s is missing in writer schema and has no default", rf.name)
			}
			if err := c.compatible(rf.typ, wf.typ); err != nil {
				return err
			}
		}
	case avUnion:
		for _, t := range writer.types {
			if err := c.compatible(reader, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// avroNameMatch checks that named types match: by unqualified name, or a
// reader alias naming the writer.
func avroNameMatch(reader, writer *avroSchema) error {
	if reader.name != writer.name && !slices.Contains(reader.aliases, writer.full) {
		return fmt.Errorf("reader schema %s and writer schema %s  names do not match", reader.full, writer.full)
	}
	return nil
}

// avroWriterField is the writer's field a reader's field reads: by name,
// or one of the reader field's aliases.
func avroWriterField(writer *avroSchema, rf *avroField) *avroField {
	for _, wf := range writer.fields {
		if wf.name == rf.name || slices.Contains(rf.aliases, wf.name) {
			return wf
		}
	}
	return nil
}
