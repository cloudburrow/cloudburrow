package alloydb

// Parameterized secure views' syntax (#2317). AlloyDB declares a view's
// named parameters as $@NAME and extends PREPARE and EXECUTE:
//
//	CREATE VIEW secure_checked_items WITH (security_barrier) AS
//	SELECT bag_id, timestamp, location FROM checked_items t
//	WHERE customer_id = $@app_end_userid;
//	PREPARE pquery (timestamp) AS RESTRICTED SELECT * FROM secure_checked_items WHERE timestamp > $1;
//	EXECUTE pquery (current_date - 1) WITH VIEW PARAMETERS (app_end_userid = 40);
//
// (docs.cloud.google.com/alloydb/docs/manage-application-data-security-
// parameterized-secure-views, read 2026-12-01). Google changed
// PostgreSQL's parser for it and publishes no source; stock PostgreSQL's
// lexer answers a syntax error at "$", and its parser has no hook. So the
// instance rewrites the three forms where every client's SQL passes
// through it, its server-side proxy (the connectors, the Auth Proxy, the
// instance's own address and its pooler) and ExecuteSql (AlloyDB Studio),
// into SQL the server's parameterized_views extension
// (components' alloydbgoogle/parameterized_views.c) gives Google's
// behaviour to:
//
//   - $@NAME becomes parameterized_views.view_parameter('NAME'), whose
//     type CREATE VIEW infers as PostgreSQL infers a prepared statement's
//     parameter's;
//   - PREPARE ... AS RESTRICTED query becomes PREPARE ... AS
//     /*parameterized_views:restricted*/ query, the comment marking the
//     statement restricted;
//   - EXECUTE name [(args)] WITH VIEW PARAMETERS (p = v, ...) becomes
//     EXECUTE name (args, parameterized_views.with_view_parameters("p" =>
//     (v), ...)), the extension taking the last argument off.
//
// Only an instance whose parameterized_views.enabled flag is on rewrites:
// with it off the syntax stays the error it is on Google. SQL inside
// string constants, quoted identifiers, dollar quotes (function bodies)
// and comments is never touched, and $@ is no valid token of stock
// PostgreSQL anywhere else, so no valid statement changes meaning.

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// psvFlag is the flag that turns parameterized secure views on.
const psvFlag = "parameterized_views.enabled"

// psvRestrictedMarker is what PREPARE's RESTRICTED becomes.
const psvRestrictedMarker = "/*parameterized_views:restricted*/"

// psvOn is whether in's parameterized_views.enabled flag is on.
func psvOn(in *alloydbpb.Instance) bool {
	return strings.EqualFold(in.GetDatabaseFlags()[psvFlag], "on")
}

// psvToken is one lexical token of a statement.
type psvToken struct {
	kind       psvKind
	start, end int
}

type psvKind int

const (
	tokWord       psvKind = iota // keyword or unquoted identifier
	tokQuoted                    // "quoted identifier"
	tokString                    // a string constant, any form
	tokNumber                    // a number or positional parameter
	tokOp                        // an operator
	tokPunct                     // ( ) , ; [ ] . :
	tokNamedParam                // $@NAME
)

func isIdentStart(r rune) bool { return r == '_' || r >= 0x80 || r < 0x80 && unicode.IsLetter(r) }

func isIdentCont(r rune) bool { return isIdentStart(r) || r == '$' || r >= '0' && r <= '9' }

const psvOpChars = "+-*/<>=~!@#%^&|`?"

// psvLex splits sql into tokens, skipping spaces and comments. An
// unterminated quote or comment runs to the end, as PostgreSQL would
// refuse it anyway.
func psvLex(sql string) []psvToken {
	var toks []psvToken
	i := 0
	n := len(sql)
	for i < n {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' && sql[i] != '\r' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			depth := 0
			for i < n {
				if i+1 < n && sql[i] == '/' && sql[i+1] == '*' {
					depth++
					i += 2
				} else if i+1 < n && sql[i] == '*' && sql[i+1] == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case c == '\'':
			toks = append(toks, psvToken{tokString, i, psvSkipString(sql, i, false)})
			i = toks[len(toks)-1].end
		case (c == 'e' || c == 'E') && i+1 < n && sql[i+1] == '\'':
			toks = append(toks, psvToken{tokString, i, psvSkipString(sql, i+1, true)})
			i = toks[len(toks)-1].end
		case (c == 'b' || c == 'B' || c == 'x' || c == 'X' || c == 'n' || c == 'N') && i+1 < n && sql[i+1] == '\'':
			toks = append(toks, psvToken{tokString, i, psvSkipString(sql, i+1, false)})
			i = toks[len(toks)-1].end
		case (c == 'u' || c == 'U') && i+2 < n && sql[i+1] == '&' && (sql[i+2] == '\'' || sql[i+2] == '"'):
			k := tokString
			if sql[i+2] == '"' {
				k = tokQuoted
			}
			toks = append(toks, psvToken{k, i, psvSkipString(sql, i+2, false)})
			i = toks[len(toks)-1].end
		case c == '"':
			toks = append(toks, psvToken{tokQuoted, i, psvSkipString(sql, i, false)})
			i = toks[len(toks)-1].end
		case c == '$':
			end := psvDollar(sql, i)
			switch {
			case end > 0:
				toks = append(toks, psvToken{tokString, i, end})
				i = end
			case i+1 < n && sql[i+1] == '@':
				if j := psvParamName(sql, i+2); j > i+2 {
					toks = append(toks, psvToken{tokNamedParam, i, j})
					i = j
					continue
				}
				toks = append(toks, psvToken{tokPunct, i, i + 1})
				i++
			case i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9':
				j := i + 1
				for j < n && sql[j] >= '0' && sql[j] <= '9' {
					j++
				}
				toks = append(toks, psvToken{tokNumber, i, j})
				i = j
			default:
				toks = append(toks, psvToken{tokPunct, i, i + 1})
				i++
			}
		case c >= '0' && c <= '9' || c == '.' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9':
			j := i
			for j < n && (sql[j] >= '0' && sql[j] <= '9' || sql[j] == '.' || sql[j] == '_' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 'A' && sql[j] <= 'Z' ||
				(sql[j] == '+' || sql[j] == '-') && j > i && (sql[j-1] == 'e' || sql[j-1] == 'E')) {
				j++
			}
			toks = append(toks, psvToken{tokNumber, i, j})
			i = j
		case strings.IndexByte(psvOpChars, c) >= 0:
			j := i
			for j < n && strings.IndexByte(psvOpChars, sql[j]) >= 0 {
				if j+1 < n && (sql[j] == '-' && sql[j+1] == '-' || sql[j] == '/' && sql[j+1] == '*') {
					break
				}
				j++
			}
			toks = append(toks, psvToken{tokOp, i, j})
			i = j
		case strings.IndexByte("(),;[].:", c) >= 0:
			toks = append(toks, psvToken{tokPunct, i, i + 1})
			i++
		default:
			r, size := utf8.DecodeRuneInString(sql[i:])
			if !isIdentStart(r) {
				toks = append(toks, psvToken{tokPunct, i, i + size})
				i += size
				continue
			}
			j := i + size
			for j < n {
				r, size := utf8.DecodeRuneInString(sql[j:])
				if !isIdentCont(r) {
					break
				}
				j += size
			}
			toks = append(toks, psvToken{tokWord, i, j})
			i = j
		}
	}
	return toks
}

// psvSkipString is the end of the quoted text that starts at i (its
// opening quote), a doubled quote standing for one; backslash escapes
// one character when escapes is set (E'...').
func psvSkipString(sql string, i int, escapes bool) int {
	q := sql[i]
	j := i + 1
	for j < len(sql) {
		switch {
		case escapes && sql[j] == '\\':
			j += 2
		case sql[j] == q:
			if j+1 < len(sql) && sql[j+1] == q {
				j += 2
				continue
			}
			return j + 1
		default:
			j++
		}
	}
	return len(sql)
}

// psvDollar is the end of the dollar-quoted string starting at i, 0 when
// none starts there.
func psvDollar(sql string, i int) int {
	j := i + 1
	for j < len(sql) {
		r, size := utf8.DecodeRuneInString(sql[j:])
		if r == '$' {
			break
		}
		if j == i+1 && !isIdentStart(r) || j > i+1 && !(isIdentStart(r) || r >= '0' && r <= '9') {
			return 0
		}
		j += size
	}
	if j >= len(sql) {
		return 0
	}
	tag := sql[i : j+1]
	if k := strings.Index(sql[j+1:], tag); k >= 0 {
		return j + 1 + k + len(tag)
	}
	return len(sql)
}

// psvParamName is the end of a named view parameter's name starting at
// i: a letter, then letters, digits and underscores ("Named view
// parameters must begin with a letter ... Subsequent characters can be
// letters, underscores, or digits (0-9). Named view parameters can't
// contain $."); i when none starts there.
func psvParamName(sql string, i int) int {
	j := i
	for j < len(sql) {
		r, size := utf8.DecodeRuneInString(sql[j:])
		if j == i && !unicode.IsLetter(r) || j > i && !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
			break
		}
		j += size
	}
	return j
}

type psvEdit struct {
	start, end int
	text       string
}

// RewriteParameterizedViews rewrites sql's parameterized secure views
// syntax for the server's parameterized_views extension (see the top of
// this file); sql comes back as it is when it has none.
func RewriteParameterizedViews(sql string) string {
	if !strings.Contains(sql, "$@") && !strings.Contains(strings.ToLower(sql), "restricted") && !strings.Contains(strings.ToLower(sql), "parameters") {
		return sql
	}
	toks := psvLex(sql)
	var edits []psvEdit
	word := func(t psvToken, w string) bool {
		return t.kind == tokWord && strings.EqualFold(sql[t.start:t.end], w)
	}
	punct := func(t psvToken, p string) bool { return t.kind == tokPunct && sql[t.start:t.end] == p }
	// closing is the index of the token closing the group opened at i.
	closing := func(i int) int {
		depth := 0
		for j := i; j < len(toks); j++ {
			switch {
			case punct(toks[j], "(") || punct(toks[j], "["):
				depth++
			case punct(toks[j], ")") || punct(toks[j], "]"):
				depth--
				if depth == 0 {
					return j
				}
			}
		}
		return -1
	}
	for _, t := range toks {
		if t.kind == tokNamedParam {
			edits = append(edits, psvEdit{t.start, t.end, "parameterized_views.view_parameter('" + sql[t.start+2:t.end] + "')"})
		}
	}
	// Statements, by their first tokens.
	start := 0
	for start < len(toks) {
		end := start
		for end < len(toks) && !punct(toks[end], ";") {
			end++
		}
		st := toks[start:end]
		switch {
		case len(st) >= 4 && word(st[0], "prepare"):
			i := 2
			if i < len(st) && punct(st[i], "(") {
				c := closing(start + i)
				if c < 0 || c >= end {
					break
				}
				i = c - start + 1
			}
			if i+1 < len(st) && word(st[i], "as") && word(st[i+1], "restricted") {
				edits = append(edits, psvEdit{st[i+1].start, st[i+1].end, psvRestrictedMarker})
			}
		case len(st) >= 6 && word(st[0], "execute") && (st[1].kind == tokWord || st[1].kind == tokQuoted):
			i := 2
			argsOpen, argsClose := -1, -1
			if punct(st[i], "(") {
				c := closing(start + i)
				if c < 0 || c >= end {
					break
				}
				argsOpen, argsClose = i, c-start
				i = argsClose + 1
			}
			if i+3 >= len(st) || !word(st[i], "with") || !word(st[i+1], "view") || !word(st[i+2], "parameters") || !punct(st[i+3], "(") {
				break
			}
			c := closing(start + i + 3)
			if c < 0 || c+1 != end {
				break
			}
			list, ok := psvViewParams(sql, toks[start+i+4:c])
			if !ok {
				break
			}
			call := "parameterized_views.with_view_parameters(" + list + ")"
			if argsOpen >= 0 {
				sep := ", "
				if argsClose == argsOpen+1 {
					sep = ""
				}
				edits = append(edits, psvEdit{st[argsClose].start, st[argsClose].start, sep + call})
			} else {
				edits = append(edits, psvEdit{st[1].end, st[1].end, " (" + call + ")"})
			}
			// From the end of what precedes WITH, the spaces before it too.
			edits = append(edits, psvEdit{st[i-1].end, toks[c].end, ""})
		}
		start = end + 1
	}
	if len(edits) == 0 {
		return sql
	}
	// A named parameter inside WITH VIEW PARAMETERS' values is in the
	// range that list's removal drops: psvViewParams rewrote the values.
	return psvApply(sql, edits)
}

// psvViewParams turns WITH VIEW PARAMETERS' list (its tokens, between
// the parentheses) into named arguments, "name" => (value); false when
// it is not such a list.
func psvViewParams(sql string, toks []psvToken) (string, bool) {
	if len(toks) == 0 {
		return "", true
	}
	var items [][]psvToken
	depth, from := 0, 0
	for j, t := range toks {
		s := sql[t.start:t.end]
		switch {
		case t.kind == tokPunct && (s == "(" || s == "["):
			depth++
		case t.kind == tokPunct && (s == ")" || s == "]"):
			depth--
		case t.kind == tokPunct && s == "," && depth == 0:
			items = append(items, toks[from:j])
			from = j + 1
		}
	}
	items = append(items, toks[from:])
	out := make([]string, 0, len(items))
	for _, it := range items {
		if len(it) < 2 || (it[0].kind != tokWord && it[0].kind != tokQuoted) || it[1].kind != tokOp || sql[it[1].start] != '=' {
			return "", false
		}
		name := sql[it[0].start:it[0].end]
		if it[0].kind == tokWord {
			name = `"` + name + `"`
		}
		// "=" may lead an operator token ("=-1" lexes as "=" "-1" in
		// PostgreSQL); the value is everything after the "=".
		value := strings.TrimSpace(sql[it[1].start+1 : it[len(it)-1].end])
		if value == "" {
			return "", false
		}
		out = append(out, name+" => ("+RewriteParameterizedViews(value)+")")
	}
	return strings.Join(out, ", "), true
}

// psvApply applies edits, which are in order of position except that an
// insertion may follow a later one; edits inside a removed range are
// dropped.
func psvApply(sql string, edits []psvEdit) string {
	// Sort by start (stable: insertions before the removal at the same
	// position keep their order).
	for i := 1; i < len(edits); i++ {
		for j := i; j > 0 && edits[j].start < edits[j-1].start; j-- {
			edits[j], edits[j-1] = edits[j-1], edits[j]
		}
	}
	var b strings.Builder
	pos := 0
	for _, e := range edits {
		if e.start < pos {
			continue
		}
		b.WriteString(sql[pos:e.start])
		b.WriteString(e.text)
		pos = e.end
	}
	b.WriteString(sql[pos:])
	return b.String()
}

// psvFrontend reads a client's messages after its startup message,
// rewriting the SQL of each Query and Parse (RewriteParameterizedViews);
// every other message passes as it is, a long one streamed.
type psvFrontend struct {
	r    *bufio.Reader
	out  []byte    // what is to be read before the next message
	body io.Reader // the rest of a message streamed as it is
	err  error
}

// newPSVFrontend wraps r, the client's messages after the startup
// message.
func newPSVFrontend(r io.Reader) io.Reader {
	return &psvFrontend{r: bufio.NewReaderSize(r, 64<<10)}
}

// psvMaxRewrite is the longest Query or Parse rewritten; a longer one
// passes as it is.
const psvMaxRewrite = 64 << 20

func (p *psvFrontend) Read(b []byte) (int, error) {
	for {
		if len(p.out) > 0 {
			n := copy(b, p.out)
			p.out = p.out[n:]
			return n, nil
		}
		if p.body != nil {
			n, err := p.body.Read(b)
			if err == io.EOF {
				p.body = nil
				if n > 0 {
					return n, nil
				}
				continue
			}
			return n, err
		}
		if p.err != nil {
			return 0, p.err
		}
		p.next()
	}
}

// next reads the next message's header and decides how it passes.
func (p *psvFrontend) next() {
	head := make([]byte, 5)
	if _, err := io.ReadFull(p.r, head); err != nil {
		if err == io.ErrUnexpectedEOF {
			err = io.EOF
		}
		p.err = err
		return
	}
	size := int(binary.BigEndian.Uint32(head[1:]))
	if size < 4 {
		p.err = fmt.Errorf("malformed message")
		return
	}
	if (head[0] != 'Q' && head[0] != 'P') || size > psvMaxRewrite {
		p.out = head
		p.body = io.LimitReader(p.r, int64(size-4))
		return
	}
	body := make([]byte, size-4)
	if _, err := io.ReadFull(p.r, body); err != nil {
		p.err = io.EOF
		return
	}
	p.out = psvRewriteMessage(head[0], body)
}

// psvRewriteMessage is a Query's or Parse's message with its SQL
// rewritten.
func psvRewriteMessage(typ byte, body []byte) []byte {
	pre, rest := []byte(nil), body
	if typ == 'P' {
		k := strings.IndexByte(string(body), 0)
		if k < 0 {
			return psvMessage(typ, body)
		}
		pre, rest = body[:k+1], body[k+1:]
	}
	k := strings.IndexByte(string(rest), 0)
	if k < 0 {
		return psvMessage(typ, body)
	}
	sql := string(rest[:k])
	out := RewriteParameterizedViews(sql)
	if out == sql {
		return psvMessage(typ, body)
	}
	nb := make([]byte, 0, len(body)+len(out)-len(sql))
	nb = append(append(append(append(nb, pre...), out...), 0), rest[k+1:]...)
	return psvMessage(typ, nb)
}

func psvMessage(typ byte, body []byte) []byte {
	m := make([]byte, 5, 5+len(body))
	m[0] = typ
	binary.BigEndian.PutUint32(m[1:], uint32(len(body)+4))
	return append(m, body...)
}
