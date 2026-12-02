package assetinv

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The search query syntax, as Google documents it
// (https://docs.cloud.google.com/asset-inventory/docs/query-syntax, read
// 2026-12-01):
//
//   - field:value is "has": the value's words, tokenized as the field's
//     are (any character but [a-zA-Z0-9], _ and & is a delimiter), appear
//     consecutively in one of the field's values, case-insensitively; a
//     word ending in * is a prefix; a value that is only * is "the field
//     exists" (labels.key:*).
//   - field:(a b) is every word, in any order, each in any value; (a OR b)
//     either; a phrase inside keeps its order.
//   - field=value is exact, case-sensitive, against any one value.
//   - createTime and updateTime compare with =, >, >=, < and <= against
//     epoch seconds, a date (YYYY-MM-DD) or a quoted date-time.
//   - A value with no field is free text, matched against every searchable
//     field.
//   - AND (optional) and OR, uppercase, and parentheses; one group may not
//     mix them. NOT, uppercase, is the resource search's only.
//   - At most 10 comparisons and 2,048 characters.

// MaxQueryLength and MaxComparisons are the documented limits.
const (
	MaxQueryLength = 2048
	MaxComparisons = 10
)

// Query is a parsed search query.
type Query struct {
	root node
	// Fields are the fields the query names, for an explanation.
	Fields map[string][]string
}

// Doc is what a query is matched against: each field's values, and the
// time fields.
type Doc struct {
	Fields map[string][]string
	// FreeText are the values free text matches, beside Fields' own.
	FreeText []string
	Times    map[string]time.Time
	// Prefixed are the map-like fields (labels, relationships, ...):
	// prefix -> key -> values.
	Prefixed map[string]map[string][]string
	// NoFree are fields only a field term matches, never free text (an
	// IAM search's policy.role.permissions).
	NoFree map[string][]string
}

// Matches reports whether d matches q. An empty query matches everything.
func (q *Query) Matches(d Doc) bool {
	if q == nil || q.root == nil {
		return true
	}
	return q.root.eval(d)
}

// Grammar describes which fields a query may name.
type Grammar struct {
	// Fields are the plain fields.
	Fields map[string]bool
	// Prefixed are the map fields: labels names labels and labels.KEY.
	Prefixed map[string]bool
	// Times are the comparable time fields.
	Times map[string]bool
	// NoNot refuses NOT (the IAM policy search's).
	NoNot bool
	// ColonOnly are fields that take only ":" (policy).
	ColonOnly map[string]bool
}

// ParseError is a query the syntax refuses.
type ParseError struct{ Msg string }

func (e *ParseError) Error() string { return e.Msg }

func perr(format string, a ...any) error { return &ParseError{Msg: fmt.Sprintf(format, a...)} }

// Parse parses a query against a grammar.
func Parse(s string, g Grammar) (*Query, error) {
	if len(s) > MaxQueryLength {
		return nil, perr("Invalid query: the query is longer than %d characters.", MaxQueryLength)
	}
	toks, err := lex(s)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, g: g, fields: map[string][]string{}}
	if len(toks) == 0 {
		return &Query{Fields: p.fields}, nil
	}
	root, err := p.expr(false)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.toks) {
		return nil, perr("Invalid query: unexpected %q.", p.toks[p.pos].text)
	}
	if p.comparisons > MaxComparisons {
		return nil, perr("Invalid query: the query has more than %d comparisons.", MaxComparisons)
	}
	return &Query{root: root, Fields: p.fields}, nil
}

type tokKind int

const (
	tWord tokKind = iota
	tQuoted
	tLParen
	tRParen
	tOp
)

type token struct {
	kind tokKind
	text string
	// glued is whether the token follows the previous with no space.
	glued bool
}

func lex(s string) ([]token, error) {
	var out []token
	i := 0
	space := true
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			space = true
			continue
		case c == '(':
			out = append(out, token{kind: tLParen, text: "(", glued: !space})
			i++
		case c == ')':
			out = append(out, token{kind: tRParen, text: ")", glued: !space})
			i++
		case c == ':' || c == '=':
			out = append(out, token{kind: tOp, text: string(c), glued: !space})
			i++
		case c == '<' || c == '>':
			op := string(c)
			if i+1 < len(s) && s[i+1] == '=' {
				op += "="
			}
			out = append(out, token{kind: tOp, text: op, glued: !space})
			i += len(op)
		case c == '"':
			var b strings.Builder
			j := i + 1
			closed := false
			for j < len(s) {
				if s[j] == '\\' && j+1 < len(s) {
					b.WriteByte(s[j+1])
					j += 2
					continue
				}
				if s[j] == '"' {
					closed = true
					j++
					break
				}
				b.WriteByte(s[j])
				j++
			}
			if !closed {
				return nil, perr("Invalid query: unterminated quoted phrase.")
			}
			out = append(out, token{kind: tQuoted, text: b.String(), glued: !space})
			i = j
		default:
			j := i
			for j < len(s) && !strings.ContainsRune(" \t\n\r():=<>\"", rune(s[j])) {
				j++
			}
			out = append(out, token{kind: tWord, text: s[i:j], glued: !space})
			i = j
		}
		space = false
	}
	return out, nil
}

type parser struct {
	toks        []token
	pos         int
	g           Grammar
	fields      map[string][]string
	comparisons int
}

func (p *parser) peek() *token {
	if p.pos < len(p.toks) {
		return &p.toks[p.pos]
	}
	return nil
}

func (p *parser) isWord(t *token, w string) bool {
	return t != nil && t.kind == tWord && t.text == w
}

// expr is a group: terms joined by AND (or nothing) or by OR, not both.
func (p *parser) expr(nested bool) (node, error) {
	var terms []node
	conj := ""
	for {
		t := p.peek()
		if t == nil || t.kind == tRParen {
			break
		}
		if len(terms) > 0 {
			op := "AND"
			if p.isWord(t, "OR") || p.isWord(t, "AND") {
				op = t.text
				p.pos++
			}
			if conj != "" && conj != op {
				return nil, perr("Invalid query: AND and OR may not be mixed in one group; use parentheses.")
			}
			conj = op
		}
		n, err := p.unary()
		if err != nil {
			return nil, err
		}
		terms = append(terms, n)
	}
	if len(terms) == 0 {
		return nil, perr("Invalid query: an empty group.")
	}
	if len(terms) == 1 {
		return terms[0], nil
	}
	if conj == "OR" {
		return orNode(terms), nil
	}
	return andNode(terms), nil
}

func (p *parser) unary() (node, error) {
	t := p.peek()
	if t == nil {
		return nil, perr("Invalid query: the query ends early.")
	}
	if p.isWord(t, "NOT") {
		if p.g.NoNot {
			return nil, perr("Invalid query: NOT is not supported in an IAM policy search.")
		}
		p.pos++
		n, err := p.unary()
		if err != nil {
			return nil, err
		}
		return notNode{n}, nil
	}
	if t.kind == tLParen {
		p.pos++
		n, err := p.expr(true)
		if err != nil {
			return nil, err
		}
		if r := p.peek(); r == nil || r.kind != tRParen {
			return nil, perr("Invalid query: unbalanced parentheses.")
		}
		p.pos++
		return n, nil
	}
	if t.kind == tRParen || t.kind == tOp {
		return nil, perr("Invalid query: unexpected %q.", t.text)
	}
	if p.isWord(t, "AND") || p.isWord(t, "OR") {
		return nil, perr("Invalid query: unexpected %s.", t.text)
	}
	// field op value, or free text.
	if next := p.peekAt(1); t.kind == tWord && next != nil && next.kind == tOp && next.glued {
		field := t.text
		op := next.text
		p.pos += 2
		return p.fieldTerm(field, op)
	}
	p.pos++
	p.comparisons++
	ph := newPhrase(t.text, t.kind == tQuoted)
	return freeNode{ph}, nil
}

func (p *parser) peekAt(n int) *token {
	if p.pos+n < len(p.toks) {
		return &p.toks[p.pos+n]
	}
	return nil
}

func (p *parser) fieldTerm(field, op string) (node, error) {
	base, key, hasKey := strings.Cut(field, ".")
	prefixed := false
	switch {
	case p.g.Times[field] || p.g.Fields[field]:
		base, key, hasKey = field, "", false
	case p.g.Prefixed[base]:
		prefixed = true
	default:
		return nil, perr("Invalid query: %q is not a searchable field.", field)
	}
	p.comparisons++
	if p.g.ColonOnly[base] && op != ":" {
		return nil, perr("Invalid query: %s takes only the : operator.", base)
	}
	t := p.peek()
	if t == nil {
		return nil, perr("Invalid query: %s%s has no value.", field, op)
	}
	if p.g.Times[field] {
		if t.kind != tWord && t.kind != tQuoted {
			return nil, perr("Invalid query: %s%s takes a time.", field, op)
		}
		p.pos++
		at, err := parseTime(t.text)
		if err != nil {
			return nil, err
		}
		if op == ":" {
			op = "="
		}
		p.fields[field] = append(p.fields[field], t.text)
		return timeNode{field: field, op: op, at: at}, nil
	}
	if op != ":" && op != "=" {
		return nil, perr("Invalid query: %s compares only with : and =.", field)
	}
	if t.kind == tLParen {
		p.pos++
		v, err := p.valueExpr(fieldNode{base: base, key: key, hasKey: hasKey, prefixed: prefixed, exact: op == "="})
		if err != nil {
			return nil, err
		}
		if r := p.peek(); r == nil || r.kind != tRParen {
			return nil, perr("Invalid query: unbalanced parentheses.")
		}
		p.pos++
		return v, nil
	}
	if t.kind != tWord && t.kind != tQuoted {
		return nil, perr("Invalid query: %s%s has no value.", field, op)
	}
	p.pos++
	p.fields[field] = append(p.fields[field], t.text)
	return fieldNode{base: base, key: key, hasKey: hasKey, prefixed: prefixed, exact: op == "=", ph: newPhrase(t.text, t.kind == tQuoted)}, nil
}

// valueExpr is a parenthesized combination of one field's values.
func (p *parser) valueExpr(f fieldNode) (node, error) {
	var terms []node
	conj := ""
	for {
		t := p.peek()
		if t == nil || t.kind == tRParen {
			break
		}
		if len(terms) > 0 {
			c := "AND"
			if p.isWord(t, "OR") || p.isWord(t, "AND") {
				c = t.text
				p.pos++
				t = p.peek()
			}
			if conj != "" && conj != c {
				return nil, perr("Invalid query: AND and OR may not be mixed in one group; use parentheses.")
			}
			conj = c
		}
		if t == nil {
			return nil, perr("Invalid query: unbalanced parentheses.")
		}
		var n node
		switch {
		case p.isWord(t, "NOT"):
			if p.g.NoNot {
				return nil, perr("Invalid query: NOT is not supported in an IAM policy search.")
			}
			p.pos++
			inner, err := p.valueExpr1(f)
			if err != nil {
				return nil, err
			}
			n = notNode{inner}
		default:
			var err error
			if n, err = p.valueExpr1(f); err != nil {
				return nil, err
			}
		}
		terms = append(terms, n)
	}
	if len(terms) == 0 {
		return nil, perr("Invalid query: an empty group.")
	}
	if len(terms) == 1 {
		return terms[0], nil
	}
	if conj == "OR" {
		return orNode(terms), nil
	}
	return andNode(terms), nil
}

func (p *parser) valueExpr1(f fieldNode) (node, error) {
	t := p.peek()
	if t == nil {
		return nil, perr("Invalid query: unbalanced parentheses.")
	}
	if t.kind == tLParen {
		p.pos++
		n, err := p.valueExpr(f)
		if err != nil {
			return nil, err
		}
		if r := p.peek(); r == nil || r.kind != tRParen {
			return nil, perr("Invalid query: unbalanced parentheses.")
		}
		p.pos++
		return n, nil
	}
	if t.kind != tWord && t.kind != tQuoted {
		return nil, perr("Invalid query: unexpected %q.", t.text)
	}
	p.pos++
	field := f.base
	if f.hasKey {
		field += "." + f.key
	}
	p.fields[field] = append(p.fields[field], t.text)
	f.ph = newPhrase(t.text, t.kind == tQuoted)
	return f, nil
}

// parseTime reads epoch seconds, YYYY-MM-DD, YYYY-MM-DDThh:mm:ss (UTC) or
// RFC 3339.
func parseTime(s string) (time.Time, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0).UTC(), nil
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02T15:04:05", time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Truncate(time.Second), nil
		}
	}
	return time.Time{}, perr("Invalid query: %q is not a time: use epoch seconds, YYYY-MM-DD or \"YYYY-MM-DDThh:mm:ss\".", s)
}

// ---- matching ----

type node interface{ eval(Doc) bool }

type andNode []node

func (n andNode) eval(d Doc) bool {
	for _, x := range n {
		if !x.eval(d) {
			return false
		}
	}
	return true
}

type orNode []node

func (n orNode) eval(d Doc) bool {
	for _, x := range n {
		if x.eval(d) {
			return true
		}
	}
	return false
}

type notNode struct{ n node }

func (n notNode) eval(d Doc) bool { return !n.n.eval(d) }

// phrase is a query value: its words for ":" and its text for "=".
type phrase struct {
	raw   string
	words []string
	// exists is a value that is only "*".
	exists bool
}

func newPhrase(s string, quoted bool) phrase {
	ph := phrase{raw: s}
	if strings.TrimSpace(s) == "*" {
		ph.exists = true
		return ph
	}
	ph.words = queryWords(s)
	return ph
}

// Tokens are a value's words, lowercased: any character but [a-zA-Z0-9],
// _ and & separates them.
func Tokens(s string) []string {
	f := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '_' || r == '&')
	})
	return f
}

// queryWords are a value's words, a trailing * kept as a prefix mark on
// the word it ends ("us-central*" is us, central*); a * elsewhere is a
// delimiter.
func queryWords(s string) []string {
	var out []string
	s = strings.ToLower(s)
	var cur strings.Builder
	flush := func(prefix bool) {
		if cur.Len() > 0 {
			w := cur.String()
			if prefix {
				w += "*"
			}
			out = append(out, w)
			cur.Reset()
		}
	}
	for i, r := range s {
		ok := r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '_' || r == '&'
		if ok {
			cur.WriteRune(r)
			continue
		}
		if r == '*' {
			// A prefix when the * ends the value or a word: what follows
			// is a delimiter or the end.
			end := i+1 >= len(s)
			if !end {
				n := rune(s[i+1])
				end = !(n < unicode.MaxASCII && (unicode.IsLetter(n) || unicode.IsDigit(n)) || n == '_' || n == '&')
			}
			flush(end)
			continue
		}
		flush(false)
	}
	flush(false)
	return out
}

// has is whether the phrase's words appear consecutively in v's tokens.
func (ph phrase) has(v string) bool {
	if len(ph.words) == 0 {
		return false
	}
	toks := Tokens(v)
	for i := 0; i+len(ph.words) <= len(toks); i++ {
		ok := true
		for j, w := range ph.words {
			if !wordMatch(w, toks[i+j]) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func wordMatch(w, tok string) bool {
	if p, ok := strings.CutSuffix(w, "*"); ok {
		return strings.HasPrefix(tok, p)
	}
	return w == tok
}

type fieldNode struct {
	base, key string
	hasKey    bool
	prefixed  bool
	exact     bool
	ph        phrase
}

func (n fieldNode) values(d Doc) ([]string, bool) {
	if n.prefixed {
		pm := d.Prefixed[n.base]
		if n.hasKey {
			v, present := pm[n.key]
			return v, present
		}
		// labels:prod is a key or a value.
		var out []string
		for k, vs := range pm {
			out = append(out, k)
			out = append(out, vs...)
		}
		return out, len(pm) > 0
	}
	v := d.Fields[n.base]
	if nf, ok := d.NoFree[n.base]; ok {
		v = nf
	}
	return v, len(v) > 0
}

func (n fieldNode) eval(d Doc) bool {
	vals, present := n.values(d)
	if n.ph.exists {
		return present
	}
	for _, v := range vals {
		if n.exact {
			if v == n.ph.raw {
				return true
			}
			continue
		}
		if n.ph.has(v) {
			return true
		}
	}
	return false
}

type freeNode struct{ ph phrase }

func (n freeNode) eval(d Doc) bool {
	if n.ph.exists {
		return true
	}
	for _, vs := range d.Fields {
		for _, v := range vs {
			if n.ph.has(v) {
				return true
			}
		}
	}
	for _, v := range d.FreeText {
		if n.ph.has(v) {
			return true
		}
	}
	for _, pm := range d.Prefixed {
		for k, vs := range pm {
			if n.ph.has(k) {
				return true
			}
			for _, v := range vs {
				if n.ph.has(v) {
					return true
				}
			}
		}
	}
	return false
}

type timeNode struct {
	field string
	op    string
	at    time.Time
}

func (n timeNode) eval(d Doc) bool {
	t, ok := d.Times[n.field]
	if !ok || t.IsZero() {
		return false
	}
	t = t.Truncate(time.Second)
	switch n.op {
	case "=":
		return t.Equal(n.at)
	case ">":
		return t.After(n.at)
	case ">=":
		return !t.Before(n.at)
	case "<":
		return t.Before(n.at)
	case "<=":
		return !t.After(n.at)
	}
	return false
}
