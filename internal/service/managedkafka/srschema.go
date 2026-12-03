package managedkafka

// The schema registry's schemas (#2358 round 6): parsing, identity and
// compatibility of the two formats Google's registry takes, Apache Avro
// and Protocol Buffers ("The schema registry API doesn't support JSON",
// schema-registry-overview, read 2026-12-02).
//
// Avro's compatibility is the Avro specification's schema resolution
// (hamba/avro's SchemaCompatibility, MIT): a schema is backward compatible
// when, as the reader, it resolves data written with the earlier one, and
// forward compatible when the earlier one, as the reader, resolves data
// written with it. Protocol Buffers' is the field-level rule set of the
// Confluent Schema Registry, whose REST API Google's registry implements
// ("The registry implements the Confluent Schema Registry REST API"):
// removing a message, changing a field's kind, scalar type outside its
// wire-compatible group or named type, changing a string, bytes or
// message field between singular and repeated, adding or removing a
// required field, removing a field of a oneof and moving fields into a
// oneof are incompatible; adding or removing messages' fields, renaming
// fields, enums and packages are not. Which of these Google applies is
// UNVERIFIED: its pages define the compatibility types, not the rules
// (docs re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/schema-registry/schema-lifecycle).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/hamba/avro/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Schema types, as the registry names them.
const (
	srAvro     = "AVRO"
	srProtobuf = "PROTOBUF"
	srJSON     = "JSON"
)

// srRef is a schema reference: the name it is imported or used by, and
// the subject version holding it.
type srRef struct {
	Name    string `json:"name"`
	Subject string `json:"subject"`
	Version int32  `json:"version"`
}

// srParsed is a parsed schema: its identity (the text a lookup compares)
// and, for checking compatibility, its Avro schema or Protocol Buffers
// file.
type srParsed struct {
	typ      string
	identity string
	avro     avro.Schema
	proto    protoreflect.FileDescriptor
}

// srResolvedRef is a reference's schema, with its own references
// resolved before it.
type srResolvedRef struct {
	Name    string
	Type    string
	Payload string
}

// parseSchema parses payload of typ, its references' schemas given in
// dependency order (a reference's own references first).
func parseSchema(typ, payload string, refs []srResolvedRef, normalize bool) (*srParsed, error) {
	switch typ {
	case srAvro:
		cache := &avro.SchemaCache{}
		for _, r := range refs {
			if r.Type != srAvro {
				return nil, apierror.InvalidArgument("Invalid schema: the reference %q is a %s schema, not AVRO", r.Name, r.Type)
			}
			if _, err := avro.ParseWithCache(r.Payload, "", cache); err != nil {
				return nil, apierror.InvalidArgument("Invalid schema: the reference %q: %v", r.Name, err)
			}
		}
		s, err := avro.ParseWithCache(payload, "", cache)
		if err != nil {
			return nil, apierror.InvalidArgument("Invalid schema: %v", err)
		}
		id := compactJSON(payload)
		if normalize {
			id = s.String() // Avro's Parsing Canonical Form
		}
		return &srParsed{typ: typ, identity: id, avro: s}, nil
	case srProtobuf:
		fd, err := compileProto(payload, refs)
		if err != nil {
			return nil, err
		}
		// The file's descriptor, deterministic: the same schema however
		// written (whitespace, comments).
		fdp := protodesc.ToFileDescriptorProto(fd)
		fdp.Name = nil
		fdp.SourceCodeInfo = nil
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(fdp)
		if err != nil {
			return nil, apierror.Internal(err, "encode the schema")
		}
		return &srParsed{typ: typ, identity: string(b), proto: fd}, nil
	case srJSON:
		return nil, apierror.InvalidArgument("Invalid schema type JSON: the schema registry supports AVRO and PROTOBUF schemas")
	}
	return nil, apierror.InvalidArgument("Invalid schema type %q: the schema registry supports AVRO and PROTOBUF schemas", typ)
}

// compactJSON is s without insignificant whitespace, or s itself when it
// is not JSON.
func compactJSON(s string) string {
	var b bytes.Buffer
	if json.Compact(&b, []byte(s)) != nil {
		return strings.TrimSpace(s)
	}
	return b.String()
}

// protoMain is the file name a Protocol Buffers schema is compiled as.
const protoMain = "cloudburrow-schema-registry/schema.proto"

// compileProto compiles a .proto schema, its imports its references (by
// their names) and the well-known types.
func compileProto(payload string, refs []srResolvedRef) (protoreflect.FileDescriptor, error) {
	files := map[string]string{protoMain: payload}
	for _, r := range refs {
		if r.Type != srProtobuf {
			return nil, apierror.InvalidArgument("Invalid schema: the reference %q is a %s schema, not PROTOBUF", r.Name, r.Type)
		}
		files[r.Name] = r.Payload
	}
	var msgs []string
	c := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{Accessor: protocompile.SourceAccessorFromMap(files)}),
		Reporter: reporter.NewReporter(func(err reporter.ErrorWithPos) error { msgs = append(msgs, err.Error()); return err }, nil),
	}
	out, err := c.Compile(context.Background(), protoMain)
	if err != nil {
		if len(msgs) > 0 {
			return nil, apierror.InvalidArgument("Invalid schema: %s", strings.ReplaceAll(strings.Join(msgs, "; "), protoMain+":", ""))
		}
		return nil, apierror.InvalidArgument("Invalid schema: %s", strings.ReplaceAll(err.Error(), protoMain+":", ""))
	}
	return out[0], nil
}

// compatible checks s against the earlier schemas prev (the latest last)
// under the compatibility level: nil messages when compatible.
func compatible(level string, s *srParsed, prev []*srParsed) []string {
	if level == "NONE" || len(prev) == 0 {
		return nil
	}
	against := prev
	if !strings.HasSuffix(level, "_TRANSITIVE") {
		against = prev[len(prev)-1:]
	}
	var msgs []string
	for _, p := range against {
		if p.typ != s.typ {
			msgs = append(msgs, fmt.Sprintf("Incompatible schema type: the new schema is %s, an earlier version %s", s.typ, p.typ))
			continue
		}
		if strings.HasPrefix(level, "BACKWARD") || strings.HasPrefix(level, "FULL") {
			msgs = append(msgs, oneWay(s, p, "BACKWARD")...)
		}
		if strings.HasPrefix(level, "FORWARD") || strings.HasPrefix(level, "FULL") {
			msgs = append(msgs, oneWay(p, s, "FORWARD")...)
		}
	}
	return msgs
}

// oneWay checks that reader reads what writer wrote.
func oneWay(reader, writer *srParsed, how string) []string {
	switch reader.typ {
	case srAvro:
		if err := avro.NewSchemaCompatibility().Compatible(reader.avro, writer.avro); err != nil {
			return []string{fmt.Sprintf("%s incompatible: %v", how, err)}
		}
	case srProtobuf:
		var out []string
		for _, d := range protoDiff(writer.proto, reader.proto) {
			out = append(out, how+" incompatible: "+d)
		}
		return out
	}
	return nil
}

// protoDiff is the incompatible changes from orig to upd.
func protoDiff(orig, upd protoreflect.FileDescriptor) []string {
	om, um := protoMessages(orig), protoMessages(upd)
	var names []string
	for n := range om {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []string
	for _, n := range names {
		o := om[n]
		u, ok := um[n]
		if !ok {
			out = append(out, fmt.Sprintf("MESSAGE_REMOVED: message %s was removed", n))
			continue
		}
		out = append(out, protoFieldDiff(n, o, u, orig.Package(), upd.Package())...)
	}
	return out
}

// protoMessages are a file's messages, nested ones too, by their name in
// the file's package (a package rename is compatible).
func protoMessages(fd protoreflect.FileDescriptor) map[string]protoreflect.MessageDescriptor {
	out := map[string]protoreflect.MessageDescriptor{}
	var walk func(ms protoreflect.MessageDescriptors)
	walk = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			m := ms.Get(i)
			if m.IsMapEntry() {
				continue
			}
			out[relName(m.FullName(), fd.Package())] = m
			walk(m.Messages())
		}
	}
	walk(fd.Messages())
	return out
}

func relName(n, pkg protoreflect.FullName) string {
	if pkg != "" && strings.HasPrefix(string(n), string(pkg)+".") {
		return string(n)[len(pkg)+1:]
	}
	return string(n)
}

// scalarGroup is a scalar kind's wire-compatible group.
func scalarGroup(k protoreflect.Kind) string {
	switch k {
	case protoreflect.Int32Kind, protoreflect.Uint32Kind, protoreflect.Int64Kind, protoreflect.Uint64Kind, protoreflect.BoolKind:
		return "varint"
	case protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		return "zigzag"
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind:
		return "fixed32"
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		return "fixed64"
	case protoreflect.StringKind, protoreflect.BytesKind:
		return "length"
	}
	return k.String()
}

func protoFieldDiff(msg string, o, u protoreflect.MessageDescriptor, opkg, upkg protoreflect.FullName) []string {
	var out []string
	of, uf := o.Fields(), u.Fields()
	movedToNew := map[string]int{}
	for i := 0; i < of.Len(); i++ {
		f := of.Get(i)
		g := uf.ByNumber(f.Number())
		where := fmt.Sprintf("%s.%s (%d)", msg, f.Name(), f.Number())
		if g == nil {
			if f.Cardinality() == protoreflect.Required {
				out = append(out, "REQUIRED_FIELD_REMOVED: field "+where+" was required and removed")
			}
			if oo := f.ContainingOneof(); oo != nil && !oo.IsSynthetic() {
				out = append(out, "ONEOF_FIELD_REMOVED: field "+where+" of a oneof was removed")
			}
			continue
		}
		fk, gk := f.Kind(), g.Kind()
		named := func(k protoreflect.Kind) bool {
			return k == protoreflect.MessageKind || k == protoreflect.GroupKind || k == protoreflect.EnumKind
		}
		switch {
		case named(fk) != named(gk) || (named(fk) && (fk == protoreflect.EnumKind) != (gk == protoreflect.EnumKind)):
			out = append(out, fmt.Sprintf("FIELD_KIND_CHANGED: field %s changed from %s to %s", where, fk, gk))
		case named(fk):
			on, un := typeName(f, opkg), typeName(g, upkg)
			if on != un {
				out = append(out, fmt.Sprintf("FIELD_NAMED_TYPE_CHANGED: field %s changed from %s to %s", where, on, un))
			}
		case scalarGroup(fk) != scalarGroup(gk):
			out = append(out, fmt.Sprintf("FIELD_SCALAR_KIND_CHANGED: field %s changed from %s to %s", where, fk, gk))
		}
		if f.IsList() != g.IsList() && (fk == protoreflect.StringKind || fk == protoreflect.BytesKind || named(fk)) && fk != protoreflect.EnumKind {
			out = append(out, "FIELD_STRING_OR_BYTES_LABEL_CHANGED: field "+where+" changed between singular and repeated")
		}
		if f.IsMap() != g.IsMap() {
			out = append(out, "FIELD_KIND_CHANGED: field "+where+" changed between a map and a non-map")
		}
		if f.Cardinality() != protoreflect.Required && g.Cardinality() == protoreflect.Required {
			out = append(out, "REQUIRED_FIELD_ADDED: field "+where+" became required")
		}
		oo, uo := realOneof(f), realOneof(g)
		switch {
		case oo == nil && uo != nil:
			if o.Oneofs().ByName(uo.Name()) != nil && realOneofDesc(o.Oneofs().ByName(uo.Name())) {
				out = append(out, "FIELD_MOVED_TO_EXISTING_ONEOF: field "+where+" moved into the existing oneof "+string(uo.Name()))
			} else {
				movedToNew[string(uo.Name())]++
			}
		case oo != nil && uo == nil:
			out = append(out, "ONEOF_FIELD_REMOVED: field "+where+" was moved out of its oneof")
		}
	}
	for n, c := range movedToNew {
		if c > 1 {
			out = append(out, fmt.Sprintf("MULTIPLE_FIELDS_MOVED_TO_ONEOF: %d fields of %s moved into the new oneof %s", c, msg, n))
		}
	}
	for i := 0; i < uf.Len(); i++ {
		g := uf.Get(i)
		if of.ByNumber(g.Number()) == nil && g.Cardinality() == protoreflect.Required {
			out = append(out, fmt.Sprintf("REQUIRED_FIELD_ADDED: required field %s.%s (%d) was added", msg, g.Name(), g.Number()))
		}
	}
	sort.Strings(out)
	return out
}

func realOneof(f protoreflect.FieldDescriptor) protoreflect.OneofDescriptor {
	if o := f.ContainingOneof(); o != nil && !o.IsSynthetic() {
		return o
	}
	return nil
}

func realOneofDesc(o protoreflect.OneofDescriptor) bool { return o != nil && !o.IsSynthetic() }

// typeName is a message or enum field's type, by its name in its file's
// package.
func typeName(f protoreflect.FieldDescriptor, pkg protoreflect.FullName) string {
	if f.Kind() == protoreflect.EnumKind {
		return relName(f.Enum().FullName(), pkg)
	}
	return relName(f.Message().FullName(), pkg)
}
