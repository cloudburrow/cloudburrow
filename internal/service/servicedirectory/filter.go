package servicedirectory

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Service Directory's list and resolve filter, as its protos document it
// (ListNamespacesRequest.filter and the others): `<field> <operator>
// <value>` restrictions joined by AND, OR and NOT, with parentheses;
// operators < > <= >= != = and ":" ("HAS, and is roughly the same as =");
// a bare map key (labels.owner) true when the key is present; a field the
// resource does not have (doesnotexist.foo=bar) matching nothing, "it
// returns no results", rather than failing as AIP-160's shared filter
// (internal/aipfilter) does. Values compare as the field's type: port as a
// number, the rest as strings, name > NAME alphabetically.

// record is what a filter reads from one resource: its plain fields and
// its maps, by the names the API version uses.
type record struct {
	strs map[string]string
	ints map[string]int64
	maps map[string]map[string]string
}

type fnode interface{ eval(r record) bool }

type fand []fnode
type foor []fnode
type fnot struct{ n fnode }
type frestr struct {
	field, op, value string
	num              int64
	isNum            bool
}

func (a fand) eval(r record) bool {
	for _, n := range a {
		if !n.eval(r) {
			return false
		}
	}
	return true
}

func (o foor) eval(r record) bool {
	for _, n := range o {
		if n.eval(r) {
			return true
		}
	}
	return false
}

func (n fnot) eval(r record) bool { return !n.n.eval(r) }

func (x frestr) eval(r record) bool {
	if v, ok := r.ints[x.field]; ok {
		if x.op == "" {
			return true
		}
		return cmpOp(x.op, compareInt(v, x.num))
	}
	if v, ok := r.strs[x.field]; ok {
		if x.op == "" {
			return v != ""
		}
		return cmpOp(x.op, strings.Compare(v, x.value))
	}
	if m, ok := r.maps[x.field]; ok {
		// labels:owner, as labels.owner.
		if x.op == ":" {
			_, has := m[x.value]
			return has
		}
		return false
	}
	head, key, ok := strings.Cut(x.field, ".")
	if !ok {
		return false
	}
	m, ok := r.maps[head]
	if !ok {
		return false
	}
	v, has := m[key]
	if !has {
		return false
	}
	if x.op == "" {
		return true
	}
	return cmpOp(x.op, strings.Compare(v, x.value))
}

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpOp(op string, c int) bool {
	switch op {
	case "=", ":":
		return c == 0
	case "!=":
		return c != 0
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	case ">=":
		return c >= 0
	}
	return false
}

// filter is a compiled filter; nil matches everything.
type filter struct{ root fnode }

func (f *filter) match(r record) bool { return f == nil || f.root.eval(r) }

// compileFilter parses src; numeric are the fields whose values are
// numbers (port), whose restrictions must give a number.
func compileFilter(field, src string, numeric ...string) (*filter, error) {
	if strings.TrimSpace(src) == "" {
		return nil, nil
	}
	p := &fparser{src: src, numeric: map[string]bool{}, field: field}
	for _, n := range numeric {
		p.numeric[n] = true
	}
	n, err := p.expr()
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.pos < len(p.src) {
		return nil, p.errorf("unexpected %q", p.src[p.pos:])
	}
	return &filter{root: n}, nil
}

type fparser struct {
	src     string
	pos     int
	numeric map[string]bool
	field   string
}

func (p *fparser) errorf(format string, a ...any) error {
	return apierror.InvalidArgument("invalid %s %q: %s", p.field, p.src, fmt.Sprintf(format, a...))
}

func (p *fparser) ws() {
	for p.pos < len(p.src) && unicode.IsSpace(rune(p.src[p.pos])) {
		p.pos++
	}
}

// keyword is whether the word kw (AND, OR, NOT) is next, followed by a
// space or a parenthesis.
func (p *fparser) keyword(kw string) bool {
	p.ws()
	if !strings.HasPrefix(p.src[p.pos:], kw) {
		return false
	}
	end := p.pos + len(kw)
	if end < len(p.src) && !unicode.IsSpace(rune(p.src[end])) && p.src[end] != '(' {
		return false
	}
	p.pos = end
	return true
}

// expr is AND-joined (or space-joined) sequences of OR-joined factors:
// AIP-160's precedence, OR binding tighter than AND.
func (p *fparser) expr() (fnode, error) {
	var and fand
	for {
		n, err := p.orSeq()
		if err != nil {
			return nil, err
		}
		and = append(and, n)
		p.ws()
		if p.pos >= len(p.src) || p.src[p.pos] == ')' {
			break
		}
		p.keyword("AND")
	}
	if len(and) == 1 {
		return and[0], nil
	}
	return and, nil
}

func (p *fparser) orSeq() (fnode, error) {
	var or foor
	for {
		n, err := p.factor()
		if err != nil {
			return nil, err
		}
		or = append(or, n)
		if !p.keyword("OR") {
			break
		}
	}
	if len(or) == 1 {
		return or[0], nil
	}
	return or, nil
}

func (p *fparser) factor() (fnode, error) {
	p.ws()
	if p.pos >= len(p.src) {
		return nil, p.errorf("expected a restriction at the end")
	}
	if p.keyword("NOT") {
		n, err := p.factor()
		if err != nil {
			return nil, err
		}
		return fnot{n}, nil
	}
	if p.src[p.pos] == '-' {
		p.pos++
		n, err := p.factor()
		if err != nil {
			return nil, err
		}
		return fnot{n}, nil
	}
	if p.src[p.pos] == '(' {
		p.pos++
		n, err := p.expr()
		if err != nil {
			return nil, err
		}
		p.ws()
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, p.errorf("missing )")
		}
		p.pos++
		return n, nil
	}
	return p.restriction()
}

func (p *fparser) restriction() (fnode, error) {
	start := p.pos
	for p.pos < len(p.src) {
		c := rune(p.src[p.pos])
		if unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_' || c == '.' || c == '-' || c == '/' {
			p.pos++
			continue
		}
		break
	}
	field := p.src[start:p.pos]
	if field == "" {
		return nil, p.errorf("expected a field at offset %d", start)
	}
	p.ws()
	op := ""
	for _, o := range []string{"<=", ">=", "!=", "<", ">", "=", ":"} {
		if strings.HasPrefix(p.src[p.pos:], o) {
			op = o
			p.pos += len(o)
			break
		}
	}
	if op == "" {
		return frestr{field: field}, nil
	}
	p.ws()
	val, err := p.value()
	if err != nil {
		return nil, err
	}
	r := frestr{field: field, op: op, value: val}
	if p.numeric[field] {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return nil, p.errorf("%s takes a number, not %q", field, val)
		}
		r.num, r.isNum = n, true
	}
	return r, nil
}

func (p *fparser) value() (string, error) {
	if p.pos >= len(p.src) {
		return "", p.errorf("expected a value at the end")
	}
	if q := p.src[p.pos]; q == '"' || q == '\'' {
		p.pos++
		var b strings.Builder
		for p.pos < len(p.src) && p.src[p.pos] != q {
			if p.src[p.pos] == '\\' && p.pos+1 < len(p.src) {
				p.pos++
			}
			b.WriteByte(p.src[p.pos])
			p.pos++
		}
		if p.pos >= len(p.src) {
			return "", p.errorf("unterminated string")
		}
		p.pos++
		return b.String(), nil
	}
	start := p.pos
	for p.pos < len(p.src) && !unicode.IsSpace(rune(p.src[p.pos])) && p.src[p.pos] != ')' && p.src[p.pos] != '(' {
		p.pos++
	}
	if p.pos == start {
		return "", p.errorf("expected a value at offset %d", start)
	}
	return p.src[start:p.pos], nil
}

// orderKey is one key of an order_by.
type orderKey struct {
	field string
	desc  bool
}

// compileOrder parses an order_by of allowed fields: `<field> (<asc|desc>)`
// comma-separated; empty is name ascending.
func compileOrder(src string, allowed ...string) ([]orderKey, error) {
	if strings.TrimSpace(src) == "" {
		return []orderKey{{field: "name"}}, nil
	}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	var keys []orderKey
	for _, part := range strings.Split(src, ",") {
		f := strings.Fields(part)
		if len(f) == 0 || len(f) > 2 || !ok[f[0]] {
			return nil, apierror.InvalidArgument("invalid order_by %q: each key is one of %s, then asc or desc", src, strings.Join(allowed, ", "))
		}
		k := orderKey{field: f[0]}
		if len(f) == 2 {
			switch strings.ToLower(f[1]) {
			case "asc":
			case "desc":
				k.desc = true
			default:
				return nil, apierror.InvalidArgument("invalid order_by %q: %q is not asc or desc", src, f[1])
			}
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// sortRecords orders items by keys, reading each one's record.
func sortRecords[T any](items []T, keys []orderKey, rec func(T) record) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := rec(items[i]), rec(items[j])
		for _, k := range keys {
			var c int
			if va, ok := a.ints[k.field]; ok {
				c = compareInt(va, b.ints[k.field])
			} else {
				c = strings.Compare(a.strs[k.field], b.strs[k.field])
			}
			if c == 0 {
				continue
			}
			if k.desc {
				return c > 0
			}
			return c < 0
		}
		return false
	})
}

func sortStrings(s []string) { sort.Strings(s) }

func sortBy[T any](s []T, less func(a, b T) bool) {
	sort.Slice(s, func(i, j int) bool { return less(s[i], s[j]) })
}
