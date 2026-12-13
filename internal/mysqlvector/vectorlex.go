package mysqlvector

import "strings"

// A MySQL tokenizer for the connector's approx_distance rewrite (#2509).
// It follows mysqld's lexer (sql/sql_lex.cc) where the rewrite depends on
// it: comments ("#" and "-- " to the end of the line, "/* ... */") are
// skipped, but an executable comment's text ("/*!80000 ... */") is code,
// as mysqld runs it; strings in '...' and "..." take backslash escapes and
// doubled quotes; `...` is a quoted identifier with doubled backticks;
// keywords and function names are case-insensitive. "..." is a string
// under the default sql_mode and an identifier under ANSI_QUOTES, which
// the connector cannot see, so a reader that needs a name takes either.

type sqlTokKind int

const (
	tokIdent  sqlTokKind = iota // a bare word: a keyword or an identifier
	tokQIdent                   // `quoted identifier`
	tokString                   // '...' or "..."
	tokNumber
	tokParam // ?
	tokVar   // @name, @'name', @@name
	tokPunct // ( ) , . ; and operators, one byte each
)

type sqlTok struct {
	kind       sqlTokKind
	start, end int // byte offsets in the statement
	text       string
}

// word is the token's identifier, unquoted, or "" for a token that is not
// one; a "..." string counts (ANSI_QUOTES).
func (t sqlTok) word() string {
	switch t.kind {
	case tokIdent:
		return t.text
	case tokQIdent:
		return strings.ReplaceAll(t.text[1:len(t.text)-1], "``", "`")
	case tokString:
		if t.text[0] == '"' {
			return strings.ReplaceAll(t.text[1:len(t.text)-1], `""`, `"`)
		}
	}
	return ""
}

// is reports whether t is the bare keyword kw (upper case).
func (t sqlTok) is(kw string) bool { return t.kind == tokIdent && strings.EqualFold(t.text, kw) }

func (t sqlTok) punct(c byte) bool { return t.kind == tokPunct && t.text[0] == c }

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || (c >= '0' && c <= '9') || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

// lexSQL splits q into tokens.
func lexSQL(q string) []sqlTok {
	var toks []sqlTok
	inExec := false // inside /*! ... */
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '#' || (c == '-' && i+1 < len(q) && q[i+1] == '-' && (i+2 == len(q) || q[i+2] <= ' ')):
			for i < len(q) && q[i] != '\n' {
				i++
			}
		case c == '/' && strings.HasPrefix(q[i:], "/*!") && !inExec:
			i += 3
			for i < len(q) && q[i] >= '0' && q[i] <= '9' {
				i++
			}
			inExec = true
		case c == '*' && inExec && strings.HasPrefix(q[i:], "*/"):
			i += 2
			inExec = false
		case c == '/' && strings.HasPrefix(q[i:], "/*"):
			j := strings.Index(q[i+2:], "*/")
			if j < 0 {
				i = len(q)
			} else {
				i += j + 4
			}
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(q) {
				if q[j] == '\\' && c != '`' {
					j += 2
					continue
				}
				if q[j] == c {
					if j+1 < len(q) && q[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j >= len(q) {
				j = len(q) - 1 // unterminated: mysqld refuses it anyway
			}
			k := tokString
			if c == '`' {
				k = tokQIdent
			}
			toks = append(toks, sqlTok{k, i, j + 1, q[i : j+1]})
			i = j + 1
		case c == '@':
			j := i + 1
			if j < len(q) && q[j] == '@' {
				j++
			}
			if j < len(q) && (q[j] == '\'' || q[j] == '"' || q[j] == '`') {
				sub := lexSQL(q[j:])
				if len(sub) > 0 {
					j += sub[0].end
				}
			} else {
				for j < len(q) && (isIdentByte(q[j]) || q[j] == '.') {
					j++
				}
			}
			toks = append(toks, sqlTok{tokVar, i, j, q[i:j]})
			i = j
		case c >= '0' && c <= '9':
			// A word of digits is a number; one with letters too (1e3,
			// 0x1F, 9abc) is kept whole. The rewrite reads only plain
			// integers.
			j := i
			for j < len(q) && (isIdentByte(q[j]) || q[j] == '.') {
				j++
			}
			k := tokNumber
			if strings.Trim(q[i:j], "0123456789") != "" {
				k = tokIdent
			}
			toks = append(toks, sqlTok{k, i, j, q[i:j]})
			i = j
		case isIdentByte(c):
			j := i
			for j < len(q) && isIdentByte(q[j]) {
				j++
			}
			toks = append(toks, sqlTok{tokIdent, i, j, q[i:j]})
			i = j
		case c == '?':
			toks = append(toks, sqlTok{tokParam, i, i + 1, "?"})
			i++
		default:
			toks = append(toks, sqlTok{tokPunct, i, i + 1, q[i : i+1]})
			i++
		}
	}
	return toks
}

// nameLike reports whether t can be a name: a bare word, a `quoted`
// identifier, or a "..." string (an identifier under ANSI_QUOTES).
func (t sqlTok) nameLike() bool {
	return t.kind == tokIdent || t.kind == tokQIdent || (t.kind == tokString && t.text[0] == '"')
}
