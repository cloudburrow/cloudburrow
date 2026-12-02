// Package iapattr is IAP's attribute propagation (#2298), as
// https://docs.cloud.google.com/iap/docs/saml-attribute-propagation
// describes it (read 2026-11-29): a CEL expression over
// attributes.saml_attributes (the SAML attributes of the sign-in's
// assertion) and attributes.iap_attributes (user_email, device_id and
// timestamp) selects attributes with field selection, filter, `in`,
// selectByName and append, renames them with emitAs and drops the header
// prefix with strict; the selected attributes go to the backend in the
// output credentials the settings name: HEADER (x-goog-iap-attr-NAME,
// names and values URL-escaped as RFC 3986 says and joined with commas),
// JWT and RCTOKEN (additional_claims: NAME -> [values]).
//
// The documented limits are enforced: at most 45 attributes, an
// expression of at most 1,000 characters, at most 2 KB of SAML attribute
// data at sign-in and only low-ASCII values (sign-in fails otherwise),
// and at most 5,000 bytes of encoded names and values across every
// output credential (the request is refused with 401 otherwise).
package iapattr

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

// Documented limits.
const (
	MaxExpression = 1000 // characters in an expression
	MaxSelected   = 45   // attributes an expression selects
	MaxSAMLData   = 2048 // bytes of SAML attribute data at sign-in
	MaxOutput     = 5000 // bytes of encoded names and values, duplicates counted
)

// HeaderPrefix begins a propagated attribute's header unless it is strict.
const HeaderPrefix = "x-goog-iap-attr-"

// Output credentials (AttributePropagationSettings.OutputCredentials).
const (
	Header  = "HEADER"
	JWT     = "JWT"
	RCToken = "RCTOKEN"
)

// Attribute is a named, possibly multi-valued attribute; Emit and Strict
// are what emitAs and strict set on a selected one.
type Attribute struct {
	Name   string
	Values []string
	Emit   string
	Strict bool
}

// OutName is the name the attribute is emitted under.
func (a Attribute) OutName() string {
	if a.Emit != "" {
		return a.Emit
	}
	return a.Name
}

// Input is what an expression reads: attributes.saml_attributes and
// attributes.iap_attributes.
type Input struct {
	SAML []Attribute
	IAP  []Attribute
}

// IAPAttributes are attributes.iap_attributes: user_email, device_id
// (left out when the request has no device, as here: no endpoint
// verification runs on this machine) and timestamp.
func IAPAttributes(email, deviceID, timestamp string) []Attribute {
	out := []Attribute{{Name: "user_email", Values: []string{email}}}
	if deviceID != "" {
		out = append(out, Attribute{Name: "device_id", Values: []string{deviceID}})
	}
	return append(out, Attribute{Name: "timestamp", Values: []string{timestamp}})
}

// SAMLAttributes are a sign-in assertion's attributes in name order,
// checked against the sign-in limits: at most MaxSAMLData bytes of names
// and values, all low ASCII.
func SAMLAttributes(m map[string][]string) ([]Attribute, error) {
	names := make([]string, 0, len(m))
	size := 0
	for n, vs := range m {
		names = append(names, n)
		size += len(n)
		if !lowASCII(n) {
			return nil, fmt.Errorf("the SAML attribute name %q is not low ASCII", n)
		}
		for _, v := range vs {
			size += len(v)
			if !lowASCII(v) {
				return nil, fmt.Errorf("a value of the SAML attribute %q is not low ASCII", n)
			}
		}
	}
	if size > MaxSAMLData {
		return nil, fmt.Errorf("the SAML attributes are %d bytes; at most %d are accepted at sign-in", size, MaxSAMLData)
	}
	sort.Strings(names)
	out := make([]Attribute, 0, len(names))
	for _, n := range names {
		out = append(out, Attribute{Name: n, Values: append([]string(nil), m[n]...)})
	}
	return out, nil
}

func lowASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

var (
	envOnce sync.Once
	env     *cel.Env
	envErr  error
)

func newEnv() (*cel.Env, error) {
	envOnce.Do(func() {
		env, envErr = cel.NewEnv(
			cel.Variable("attributes", cel.MapType(cel.StringType, cel.DynType)),
			cel.Function("selectByName",
				cel.MemberOverload("list_selectByName_string", []*cel.Type{cel.ListType(cel.DynType), cel.StringType}, cel.DynType,
					cel.BinaryBinding(selectByName))),
			cel.Function("append",
				cel.MemberOverload("list_append_dyn", []*cel.Type{cel.ListType(cel.DynType), cel.DynType}, cel.ListType(cel.DynType),
					cel.BinaryBinding(appendAttr))),
			cel.Function("strict",
				cel.MemberOverload("dyn_strict", []*cel.Type{cel.DynType}, cel.DynType,
					cel.UnaryBinding(func(v ref.Val) ref.Val { return mark(v, func(m map[string]any) { m["strict"] = true }) }))),
			cel.Function("emitAs",
				cel.MemberOverload("dyn_emitAs_string", []*cel.Type{cel.DynType, cel.StringType}, cel.DynType,
					cel.BinaryBinding(func(v, name ref.Val) ref.Val {
						n, ok := name.(types.String)
						if !ok {
							return types.NewErr("emitAs takes a string")
						}
						return mark(v, func(m map[string]any) { m["emit"] = string(n) })
					}))),
		)
	})
	return env, envErr
}

// Program is a compiled expression.
type Program struct {
	prg cel.Program
}

// Compile checks an expression: its length, its CEL and its functions.
func Compile(expr string) (*Program, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, fmt.Errorf("the expression is empty")
	}
	if len(expr) > MaxExpression {
		return nil, fmt.Errorf("the expression is %d characters; an expression string cannot exceed %d characters", len(expr), MaxExpression)
	}
	e, err := newEnv()
	if err != nil {
		return nil, err
	}
	ast, iss := e.Compile(expr)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	prg, err := e.Program(ast)
	if err != nil {
		return nil, err
	}
	return &Program{prg: prg}, nil
}

// Eval is the attributes the expression selects from in; an expression
// must return a list of attributes (or one attribute), and may select at
// most MaxSelected.
func (p *Program) Eval(in Input) ([]Attribute, error) {
	act := map[string]any{"attributes": map[string]any{"saml_attributes": toList(in.SAML), "iap_attributes": toList(in.IAP)}}
	out, _, err := p.prg.Eval(act)
	if err != nil {
		return nil, err
	}
	var res []Attribute
	switch v := native(out).(type) {
	case nil:
	case []any:
		for _, it := range v {
			if it == nil {
				continue // a selectByName that found nothing
			}
			a, ok := fromNative(it)
			if !ok {
				return nil, fmt.Errorf("the expression must return a list of attributes")
			}
			res = append(res, a)
		}
	case map[string]any:
		a, ok := fromNative(v)
		if !ok {
			return nil, fmt.Errorf("the expression must return a list of attributes")
		}
		res = append(res, a)
	default:
		return nil, fmt.Errorf("the expression must return a list of attributes")
	}
	if len(res) > MaxSelected {
		return nil, fmt.Errorf("the expression selects %d attributes; an expression can select a maximum of %d attributes", len(res), MaxSelected)
	}
	return res, nil
}

func toList(as []Attribute) []any {
	out := make([]any, 0, len(as))
	for _, a := range as {
		out = append(out, toNative(a))
	}
	return out
}

func toNative(a Attribute) map[string]any {
	vs := make([]any, len(a.Values))
	for i, v := range a.Values {
		vs[i] = v
	}
	return map[string]any{"name": a.Name, "values": vs, "emit": a.Emit, "strict": a.Strict}
}

func fromNative(v any) (Attribute, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return Attribute{}, false
	}
	name, ok := m["name"].(string)
	if !ok {
		return Attribute{}, false
	}
	a := Attribute{Name: name}
	a.Emit, _ = m["emit"].(string)
	a.Strict, _ = m["strict"].(bool)
	vs, _ := m["values"].([]any)
	for _, x := range vs {
		if s, ok := x.(string); ok {
			a.Values = append(a.Values, s)
		}
	}
	return a, true
}

// native is a CEL value as Go's maps, lists, strings and bools.
func native(v ref.Val) any {
	switch v.Type() {
	case types.NullType:
		return nil
	case types.StringType:
		return string(v.(types.String))
	case types.BoolType:
		return bool(v.(types.Bool))
	case types.ListType:
		l := v.(traits.Lister)
		n := int(l.Size().(types.Int))
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, native(l.Get(types.Int(i))))
		}
		return out
	case types.MapType:
		m := v.(traits.Mapper)
		out := map[string]any{}
		it := m.Iterator()
		for it.HasNext() == types.True {
			k := it.Next()
			if ks, ok := k.(types.String); ok {
				out[string(ks)] = native(m.Get(k))
			}
		}
		return out
	}
	return v.Value()
}

func selectByName(list, name ref.Val) ref.Val {
	n, ok := name.(types.String)
	if !ok {
		return types.NewErr("selectByName takes a string")
	}
	l, _ := native(list).([]any)
	for _, it := range l {
		if m, ok := it.(map[string]any); ok && m["name"] == string(n) {
			return types.DefaultTypeAdapter.NativeToValue(m)
		}
	}
	return types.NullValue
}

func appendAttr(list, item ref.Val) ref.Val {
	l, _ := native(list).([]any)
	out := append([]any(nil), l...)
	switch v := native(item).(type) {
	case nil:
	case []any:
		out = append(out, v...)
	default:
		out = append(out, v)
	}
	return types.DefaultTypeAdapter.NativeToValue(out)
}

// mark applies f to an attribute, or to each attribute of a list.
func mark(v ref.Val, f func(map[string]any)) ref.Val {
	switch n := native(v).(type) {
	case nil:
		return types.NullValue
	case map[string]any:
		f(n)
		return types.DefaultTypeAdapter.NativeToValue(n)
	case []any:
		for _, it := range n {
			if m, ok := it.(map[string]any); ok {
				f(m)
			}
		}
		return types.DefaultTypeAdapter.NativeToValue(n)
	}
	return types.NewErr("strict and emitAs apply to attributes")
}

// Escape is RFC 3986 percent-encoding: every byte but the unreserved
// characters (ALPHA, DIGIT, "-", ".", "_", "~") as %XX.
func Escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// HeaderField is an attribute's header: its name (without the prefix
// when strict) and its comma-joined value, both escaped.
func HeaderField(a Attribute) (name, value string) {
	vs := make([]string, len(a.Values))
	for i, v := range a.Values {
		vs[i] = Escape(v)
	}
	name = Escape(a.OutName())
	if !a.Strict {
		name = HeaderPrefix + name
	}
	return name, strings.Join(vs, ",")
}

// Claims are the attributes as additional_claims: name -> values.
func Claims(as []Attribute) map[string]any {
	out := make(map[string]any, len(as))
	for _, a := range as {
		vs := make([]any, len(a.Values))
		for i, v := range a.Values {
			vs[i] = v
		}
		if prev, ok := out[a.OutName()].([]any); ok {
			vs = append(prev, vs...)
		}
		out[a.OutName()] = vs
	}
	return out
}

// OutputSize is the encoded size of the attributes' names and values
// across n output credentials (each credential duplicates them).
func OutputSize(as []Attribute, n int) int {
	size := 0
	for _, a := range as {
		name, value := HeaderField(a)
		size += len(strings.TrimPrefix(name, HeaderPrefix)) + len(value)
	}
	return size * n
}
