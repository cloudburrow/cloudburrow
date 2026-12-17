package dataplex

import (
	"regexp"
	"strconv"
	"strings"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
)

// partitionFilter parses ListPartitions's filter, as its comment gives
// the syntax: key-value comparisons (<, >, >=, <=, =, !=, LIKE) on the
// entity's partition keys, joined by AND and OR, grouped by parentheses;
// keys are case-insensitive; a LIKE's right-hand side is a pattern where
// "." and "*" are wildcards ("value1 LIKE ".*oo.*""); up to 20 pairs, of
// which only the first 10 filter. Values compare as numbers when both
// sides are numbers, as strings otherwise (UNVERIFIED: the reference does
// not say how values compare).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func partitionFilter(filter string, fields []*pb.Schema_PartitionField) (func(*pb.Partition) bool, error) {
	if strings.TrimSpace(filter) == "" {
		return func(*pb.Partition) bool { return true }, nil
	}
	toks, err := lexFilter(filter)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for i, f := range fields {
		idx[strings.ToLower(f.GetName())] = i
	}
	p := &fparser{toks: toks, idx: idx, filter: filter}
	e, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.toks) {
		return nil, invalid("Invalid filter %q: unexpected %q.", filter, p.toks[p.pos].text)
	}
	if p.pairs > 20 {
		return nil, invalid("Invalid filter %q: at most 20 key value pairs are allowed.", filter)
	}
	return func(part *pb.Partition) bool { return e(part.GetValues()) }, nil
}

type ftok struct {
	text   string
	quoted bool
}

func lexFilter(s string) ([]ftok, error) {
	var out []ftok
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case c == '(' || c == ')':
			out = append(out, ftok{text: string(c)})
			i++
		case c == '"' || c == '\'':
			j := i + 1
			var b strings.Builder
			for j < len(s) && s[j] != c {
				if s[j] == '\\' && j+1 < len(s) {
					j++
				}
				b.WriteByte(s[j])
				j++
			}
			if j >= len(s) {
				return nil, invalid("Invalid filter %q: an unterminated quoted value.", s)
			}
			out = append(out, ftok{text: b.String(), quoted: true})
			i = j + 1
		case c == '<' || c == '>' || c == '!' || c == '=':
			if i+1 < len(s) && s[i+1] == '=' {
				out = append(out, ftok{text: s[i : i+2]})
				i += 2
			} else {
				if c == '!' {
					return nil, invalid("Invalid filter %q: ! must be followed by =.", s)
				}
				out = append(out, ftok{text: string(c)})
				i++
			}
		default:
			j := i
			for j < len(s) && !strings.ContainsRune(" \t\n()<>!=\"'", rune(s[j])) {
				j++
			}
			out = append(out, ftok{text: s[i:j]})
			i = j
		}
	}
	return out, nil
}

type fparser struct {
	toks   []ftok
	pos    int
	idx    map[string]int
	filter string
	pairs  int
}

type fexpr func(values []string) bool

func (p *fparser) peek() (ftok, bool) {
	if p.pos < len(p.toks) {
		return p.toks[p.pos], true
	}
	return ftok{}, false
}

func (p *fparser) keyword(w string) bool {
	t, ok := p.peek()
	if ok && !t.quoted && strings.EqualFold(t.text, w) {
		p.pos++
		return true
	}
	return false
}

func (p *fparser) or() (fexpr, error) {
	l, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.keyword("OR") {
		r, err := p.and()
		if err != nil {
			return nil, err
		}
		a, b := l, r
		l = func(v []string) bool { return a(v) || b(v) }
	}
	return l, nil
}

func (p *fparser) and() (fexpr, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.keyword("AND") {
		r, err := p.unary()
		if err != nil {
			return nil, err
		}
		a, b := l, r
		l = func(v []string) bool { return a(v) && b(v) }
	}
	return l, nil
}

func (p *fparser) unary() (fexpr, error) {
	t, ok := p.peek()
	if !ok {
		return nil, invalid("Invalid filter %q: it ends early.", p.filter)
	}
	if t.text == "(" && !t.quoted {
		p.pos++
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if c, ok := p.peek(); !ok || c.text != ")" || c.quoted {
			return nil, invalid("Invalid filter %q: a parenthesis is not closed.", p.filter)
		}
		p.pos++
		return e, nil
	}
	return p.cmp()
}

func (p *fparser) cmp() (fexpr, error) {
	k, ok := p.peek()
	if !ok || k.quoted {
		return nil, invalid("Invalid filter %q: a comparison starts with a partition key.", p.filter)
	}
	p.pos++
	op, ok := p.peek()
	if !ok {
		return nil, invalid("Invalid filter %q: %s has no operator.", p.filter, k.text)
	}
	p.pos++
	opText := op.text
	if !op.quoted && strings.EqualFold(op.text, "LIKE") {
		opText = "LIKE"
	}
	switch opText {
	case "<", ">", "<=", ">=", "=", "!=", "LIKE":
	default:
		return nil, invalid("Invalid filter %q: unknown operator %q.", p.filter, op.text)
	}
	v, ok := p.peek()
	if !ok {
		return nil, invalid("Invalid filter %q: %s %s has no value.", p.filter, k.text, op.text)
	}
	p.pos++
	p.pairs++
	i, known := p.idx[strings.ToLower(k.text)]
	if !known {
		return nil, invalid("Invalid filter %q: %s is not a partition key of the entity.", p.filter, k.text)
	}
	if p.pairs > 10 {
		// "only the first 10 will be used as a filter".
		return func([]string) bool { return true }, nil
	}
	want := v.text
	if opText == "LIKE" {
		re, err := regexp.Compile("^(?:" + want + ")$")
		if err != nil {
			return nil, invalid("Invalid filter %q: %s is not a pattern: %v", p.filter, want, err)
		}
		return func(vals []string) bool { return i < len(vals) && re.MatchString(vals[i]) }, nil
	}
	return func(vals []string) bool {
		if i >= len(vals) {
			return false
		}
		c := compareValues(vals[i], want)
		switch opText {
		case "<":
			return c < 0
		case ">":
			return c > 0
		case "<=":
			return c <= 0
		case ">=":
			return c >= 0
		case "=":
			return c == 0
		}
		return c != 0
	}, nil
}

func compareValues(a, b string) int {
	fa, ea := strconv.ParseFloat(a, 64)
	fb, eb := strconv.ParseFloat(b, 64)
	if ea == nil && eb == nil {
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		return 0
	}
	return strings.Compare(a, b)
}
