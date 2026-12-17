package mysqlvector

import (
	"bufio"
	"encoding/binary"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

// The command phase of a MySQL session, as the vector front (front.go)
// sees it once TLS and compression are taken off (#2545): every statement
// a client can send reaches the same rewrite and checks, whichever way it
// is sent.
//
//   - COM_QUERY, with or without query attributes: the attributes
//     (parameter_count, parameter_set_count, the NULL bitmap, the types
//     and names, and the binary values) come before the statement when the
//     session has CLIENT_QUERY_ATTRIBUTES, and are kept as they are.
//   - COM_STMT_PREPARE: rewritten and checked as COM_QUERY is; what its
//     statement does on success (a vector index made, one dropped, a table
//     renamed) is done when COM_STMT_EXECUTE runs it, so the statement's
//     id, from the server's COM_STMT_PREPARE_OK, keeps it.
//   - PREPARE name FROM '...': the string's statement, rewritten and
//     checked, and EXECUTE name as COM_STMT_EXECUTE.
//
// The protocol is the one the MySQL 8.0 and 8.4 source documentation
// gives (dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_com_query.html,
// page_protocol_com_stmt_prepare.html, page_protocol_com_stmt_execute.html,
// page_protocol_binary_resultset.html for the values' encodings).

const (
	myComInitDB          = 0x02
	myComChangeUser      = 0x11
	myComStmtExecute     = 0x17
	myComStmtClose       = 0x19
	myComResetConnection = 0x1f
)

// hooks are what one session's command and reply copies share: armed is
// set when a statement whose OK syncs the MUTATIONS triggers is sent,
// always when one whose reply of any kind does (a rename, #2506);
// beforeRename runs before a rename is sent; has says whether a table of
// a name has a vector index (#2464); onIndex syncs the triggers; stmts
// keeps the prepared statements that arm when they run.
type hooks struct {
	armed, always *atomic.Bool
	beforeRename  func(string)
	has           func(db, tbl string) bool
	vecCol        func(db, tbl string) bool
	onIndex       func()
	stmts         *preparedArms
	// nearest and withColumn read the server's metadata for NEAREST..TO
	// (#2666); session is the session's database.
	nearest    func(db, tbl string) nearestInfo
	withColumn func(tables []vecTable, col string) []vecTable
	session    *sessionDB
	// v97 is MySQL 9.7's vector syntax (#3027); noVector is a server
	// with cloudsql_vector off, whose statements are rewritten no further
	// (none at all before 9.7).
	v97, noVector bool
	// skipHandshake is skipHandshakeCommand's body on a server with
	// skip_character_set_client_handshake on MySQL 8.4 or 9.7 (#3027),
	// sent again on up once a COM_CHANGE_USER is answered OK (reinit).
	skipHandshake []byte
	reinit        atomic.Bool
	up            io.Writer
}

// sessionDB is a session's current database, as the front follows it
// (#2666): the handshake's, then each COM_INIT_DB's, USE's or
// COM_CHANGE_USER's, once the server answers it OK.
type sessionDB struct {
	mu         sync.Mutex
	db         string
	pending    string
	hasPending bool
}

func (s *sessionDB) get() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db
}

// change is a command that sets the database to db when it succeeds.
func (s *sessionDB) change(db string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending, s.hasPending = db, true
}

// reply is the first packet of a command's answer: an OK makes a pending
// change the database.
func (s *sessionDB) reply(ok bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasPending && ok {
		s.db = s.pending
	}
	s.hasPending = false
}

// stmtArm is what a prepared statement does when it runs: it arms the
// triggers' sync, and renames when rename (its text) is set.
type stmtArm struct{ rename string }

// preparedArms are a session's prepared statements that arm (#2545): by
// COM_STMT_PREPARE's statement id, and by PREPARE's name; pending is the
// COM_STMT_PREPARE whose answer, with the id, is awaited.
type preparedArms struct {
	mu      sync.Mutex
	pending *stmtArm
	byID    map[uint32]stmtArm
	byName  map[string]stmtArm
}

func newPreparedArms() *preparedArms {
	return &preparedArms{byID: map[uint32]stmtArm{}, byName: map[string]stmtArm{}}
}

func (p *preparedArms) setPending(a *stmtArm) {
	p.mu.Lock()
	p.pending = a
	p.mu.Unlock()
}

// prepared records the pending statement under id, from the server's
// COM_STMT_PREPARE_OK.
func (p *preparedArms) prepared(ok bool, id uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending != nil && ok {
		p.byID[id] = *p.pending
	}
	p.pending = nil
}

func (p *preparedArms) byStmt(id uint32) (stmtArm, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.byID[id]
	return a, ok
}

func (p *preparedArms) closeStmt(id uint32) {
	p.mu.Lock()
	delete(p.byID, id)
	p.mu.Unlock()
}

func (p *preparedArms) named(name string) (stmtArm, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.byName[strings.ToLower(name)]
	return a, ok
}

func (p *preparedArms) setNamed(name string, a *stmtArm) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a == nil {
		delete(p.byName, strings.ToLower(name))
		return
	}
	p.byName[strings.ToLower(name)] = *a
}

// reset forgets every statement: the server deallocates them on
// COM_RESET_CONNECTION and COM_CHANGE_USER.
func (p *preparedArms) reset() {
	p.mu.Lock()
	p.byID, p.byName, p.pending = map[uint32]stmtArm{}, map[string]stmtArm{}, nil
	p.mu.Unlock()
}

// fire arms the reply copy for a statement that does what a does, running
// the rename hook first.
func (h *hooks) fire(a stmtArm) {
	if h.armed == nil {
		return
	}
	h.armed.Store(true)
	if h.always != nil && a.rename != "" {
		if h.beforeRename != nil {
			h.beforeRename(a.rename)
		}
		h.always.Store(true)
	}
}

// armOf is what statement q, sent as out, does on success; nil when it
// arms nothing.
func armOf(q, out string) *stmtArm {
	if !armsVectorTriggers(out) && !armsVectorTriggers(q) {
		return nil
	}
	a := &stmtArm{}
	if isVectorRename(q) {
		a.rename = q
	}
	return a
}

// rewriteStatement is q rewritten (RewriteVectorSQL) and, when it alters
// a table with a vector index, or modifies a column of a table with a
// vector embedding column (#2716), checked (guardVectorDDL).
func (h *hooks) rewriteStatement(q string) (out string, changed bool, err *VectorError) {
	if h.v97 {
		return h.rewriteStatement97(q)
	}
	if h.noVector {
		return q, false, nil
	}
	src := q
	nq, near, nerr := rewriteNearest(q, nearestLookup{sessionDB: h.session.get(), info: h.nearest, withColumn: h.withColumn})
	if nerr != nil {
		return q, false, nerr
	}
	if near {
		src = nq
	}
	out, changed, err = RewriteVectorSQL(src)
	if err != nil {
		return q, false, err
	}
	if near {
		return out, true, nil
	}
	if !changed && (h.has != nil || h.vecCol != nil) {
		if g, ok := guardVectorDDL(q, h.guarded(q)); ok {
			return g, true, nil
		}
	}
	return out, changed, nil
}

// guarded is whether statement q, altering table tbl (db "" when
// unqualified), goes through the server's check: the table's name has a
// vector index (has), or q modifies or changes a column and the table's
// name has a vector embedding column (vecCol, #2716).
func (h *hooks) guarded(q string) func(db, tbl string) bool {
	return func(db, tbl string) bool {
		if h.has != nil && h.has(db, tbl) {
			return true
		}
		return h.vecCol != nil && changesColumn(q) && h.vecCol(db, tbl)
	}
}

// copyCommands copies a MySQL client's packets from client to up,
// rewriting and checking its statements; a statement it refuses is
// answered on toClient with an error packet and never sent. caps are the
// session's capabilities: a compressed protocol is copied unchanged (the
// front takes the compression off first).
func copyCommands(up io.Writer, client io.Reader, toClient io.Writer, caps uint32, h *hooks) error {
	if caps&myCompress != 0 {
		_, err := io.Copy(up, client)
		return err
	}
	r := bufio.NewReader(client)
	var hdr [4]byte
	continued := false
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		seq := hdr[3]
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}
		big := n == myMaxPayload
		if !continued && !big && seq == 0 && n > 0 {
			var refuse *VectorError
			body, refuse = h.command(body, caps)
			if refuse != nil {
				if _, err := toClient.Write(myPacket(1, refuse.packet())); err != nil {
					return err
				}
				continue
			}
		}
		continued = big
		if _, err := up.Write(myPacket(seq, body)); err != nil {
			return err
		}
	}
}

// command is one whole command packet's body as it is sent on, or the
// refusal it is answered with instead.
func (h *hooks) command(body []byte, caps uint32) ([]byte, *VectorError) {
	switch body[0] {
	case myComQuery, myComStmtPrepare:
	case myComStmtExecute:
		if h.stmts != nil && len(body) >= 5 {
			if a, ok := h.stmts.byStmt(binary.LittleEndian.Uint32(body[1:])); ok {
				h.fire(a)
			}
		}
		return body, nil
	case myComStmtClose:
		if h.stmts != nil && len(body) >= 5 {
			h.stmts.closeStmt(binary.LittleEndian.Uint32(body[1:]))
		}
		return body, nil
	case myComInitDB:
		h.session.change(string(body[1:]))
		return body, nil
	case myComResetConnection, myComChangeUser:
		if h.stmts != nil {
			h.stmts.reset()
		}
		if body[0] == myComChangeUser {
			if db, ok := changeUserDB(body, caps); ok {
				h.session.change(db)
			}
			if h.skipHandshake != nil {
				h.reinit.Store(true)
			}
		}
		return body, nil
	default:
		return body, nil
	}
	off := 1
	if body[0] == myComQuery && caps&myQueryAttributes != 0 {
		if off = queryOffset(body); off < 0 {
			// Attributes this copy cannot read: sent as they are, as
			// mysqld will refuse them.
			return body, nil
		}
	}
	q := string(body[off:])
	if body[0] == myComQuery {
		if db, ok := useDB(q); ok {
			h.session.change(db)
		}
	}
	out, changed, refuse := h.rewriteStatement(q)
	if refuse != nil {
		return nil, refuse
	}
	var named *stmtArm
	prepName := ""
	if body[0] == myComQuery && !changed {
		// PREPARE name FROM '...': the string's statement (#2545).
		if name, inner, lo, hi, ok := prepareFrom(q); ok {
			o, ch, rerr := h.rewriteStatement(inner)
			if rerr != nil {
				return nil, rerr
			}
			if ch {
				out, changed = q[:lo]+sqlString(o)+q[hi:], true
			}
			prepName, named = name, armOf(inner, o)
		}
	}
	if changed && len(out)+off < myMaxPayload {
		body = append(append([]byte{}, body[:off]...), out...)
	} else {
		out = q
	}
	if body[0] == myComStmtPrepare {
		if h.stmts != nil {
			h.stmts.setPending(armOf(q, out))
		}
		return body, nil
	}
	if prepName != "" {
		if h.stmts != nil {
			h.stmts.setNamed(prepName, named)
		}
		return body, nil
	}
	if name, ok := executeName(q); ok && h.stmts != nil {
		if a, ok := h.stmts.named(name); ok {
			h.fire(a)
		}
		return body, nil
	}
	if a := armOf(q, out); a != nil {
		h.fire(*a)
	}
	return body, nil
}

// copyReplies copies the server's packets from up to the client; when
// armed (a vector index's creation, a DROP INDEX or an ALTER TABLE was
// sent), a first reply packet that is OK runs onIndex before it is
// passed on, so the triggers follow the indexes before the client learns
// of the change (#2470, #2475), and when always is set any first reply
// does (#2506). A COM_STMT_PREPARE's answer gives its pending statement
// its id. A compressed protocol is copied unchanged.
func copyReplies(toClient io.Writer, up io.Reader, caps uint32, h *hooks) error {
	if caps&myCompress != 0 {
		_, err := io.Copy(toClient, up)
		return err
	}
	r := bufio.NewReader(up)
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		pkt := make([]byte, 4+n)
		copy(pkt, hdr[:])
		if _, err := io.ReadFull(r, pkt[4:]); err != nil {
			return err
		}
		if hdr[3] == 1 {
			h.session.reply(n > 0 && pkt[4] == 0x00)
			ok := h.armed != nil && h.armed.Swap(false) && n > 0 && pkt[4] == 0x00
			anyReply := h.always != nil && h.always.Swap(false)
			if (ok || anyReply) && h.onIndex != nil {
				h.onIndex()
			}
			if h.stmts != nil {
				okPrep := n >= 5 && pkt[4] == 0x00
				var id uint32
				if okPrep {
					id = binary.LittleEndian.Uint32(pkt[5:])
				}
				h.stmts.prepared(okPrep, id)
			}
		}
		if n > 0 && (pkt[4] == 0x00 || pkt[4] == 0xff) && h.reinit.Swap(false) && pkt[4] == 0x00 && h.up != nil {
			// A COM_CHANGE_USER's OK (#3027): the session's character
			// set is the server's again before the client learns of it;
			// the client sends nothing until then.
			if _, err := h.up.Write(myPacket(0, h.skipHandshake)); err != nil {
				return err
			}
			if _, err := readRawPacket(r); err != nil {
				return err
			}
		}
		if _, err := toClient.Write(pkt); err != nil {
			return err
		}
	}
}

// queryOffset is where COM_QUERY body's statement starts in a session
// with CLIENT_QUERY_ATTRIBUTES, after parameter_count, parameter_set_count
// and, when there are parameters, the NULL bitmap, new_params_bind_flag,
// each parameter's type and name and the values of those not NULL; -1
// when the attributes cannot be read.
func queryOffset(body []byte) int {
	p := body[1:]
	count, n := readLenEnc(p)
	if n == 0 {
		return -1
	}
	p = p[n:]
	if _, n = readLenEnc(p); n == 0 {
		return -1
	}
	p = p[n:]
	if count == 0 {
		return len(body) - len(p)
	}
	if count > uint64(len(p)) {
		return -1
	}
	nulls := int(count+7) / 8
	if len(p) < nulls+1 {
		return -1
	}
	bitmap := p[:nulls]
	if p[nulls] != 1 {
		// No types: the values cannot be read.
		return -1
	}
	p = p[nulls+1:]
	types := make([]byte, count)
	for i := range types {
		if len(p) < 2 {
			return -1
		}
		types[i] = p[0]
		p = p[2:]
		l, n := readLenEnc(p)
		if n == 0 || uint64(len(p)-n) < l {
			return -1
		}
		p = p[n+int(l):]
	}
	for i, t := range types {
		if bitmap[i/8]&(1<<(i%8)) != 0 {
			continue
		}
		size := binaryValueSize(t, p)
		if size < 0 || size > len(p) {
			return -1
		}
		p = p[size:]
	}
	return len(body) - len(p)
}

// binaryValueSize is the size of a binary protocol value of MySQL type t
// at the start of p, -1 when it cannot be read.
func binaryValueSize(t byte, p []byte) int {
	switch t {
	case 0x06: // MYSQL_TYPE_NULL
		return 0
	case 0x01: // TINY
		return 1
	case 0x02, 0x0d: // SHORT, YEAR
		return 2
	case 0x03, 0x09, 0x04: // LONG, INT24, FLOAT
		return 4
	case 0x08, 0x05: // LONGLONG, DOUBLE
		return 8
	case 0x0a, 0x07, 0x0c, 0x0b, 0x11, 0x12, 0x13: // DATE, TIMESTAMP, DATETIME, TIME and their 2 forms
		if len(p) == 0 {
			return -1
		}
		return 1 + int(p[0])
	}
	// Strings, decimals, BIT, JSON, ENUM, SET, BLOBs, GEOMETRY: a
	// length-encoded string.
	l, n := readLenEnc(p)
	if n == 0 || uint64(len(p)-n) < l {
		return -1
	}
	return n + int(l)
}

// readLenEnc reads a length-encoded integer at the start of p: its value
// and size, size 0 when it cannot be read.
func readLenEnc(p []byte) (uint64, int) {
	if len(p) == 0 {
		return 0, 0
	}
	switch h := p[0]; {
	case h < 0xfb:
		return uint64(h), 1
	case h == 0xfc && len(p) >= 3:
		return uint64(binary.LittleEndian.Uint16(p[1:])), 3
	case h == 0xfd && len(p) >= 4:
		return uint64(p[1]) | uint64(p[2])<<8 | uint64(p[3])<<16, 4
	case h == 0xfe && len(p) >= 9:
		return binary.LittleEndian.Uint64(p[1:]), 9
	}
	return 0, 0
}

// prepareFrom reads PREPARE name FROM '...': the statement's name, the
// string's statement, and where the string is in q.
func prepareFrom(q string) (name, inner string, lo, hi int, ok bool) {
	toks := lexSQL(q)
	for len(toks) > 0 && toks[len(toks)-1].punct(';') {
		toks = toks[:len(toks)-1]
	}
	if len(toks) != 4 || !toks[0].is("PREPARE") || !toks[1].nameLike() || !toks[2].is("FROM") || toks[3].kind != tokString {
		return "", "", 0, 0, false
	}
	s := toks[3].text
	if s[0] != '\'' || len(s) < 2 || s[len(s)-1] != '\'' {
		// A "..." string is an identifier under ANSI_QUOTES: left alone.
		return "", "", 0, 0, false
	}
	return toks[1].word(), unquoteSQLString(s[1 : len(s)-1]), toks[3].start, toks[3].end, true
}

// executeName reads EXECUTE name [USING ...]: the statement's name.
func executeName(q string) (string, bool) {
	toks := lexSQL(q)
	if len(toks) < 2 || !toks[0].is("EXECUTE") || !toks[1].nameLike() {
		return "", false
	}
	return toks[1].word(), true
}

// unquoteSQLString is the value of a '...' string literal's text: MySQL's
// backslash escapes and doubled quotes (dev.mysql.com/doc/refman/8.0/en/string-literals.html);
// \% and \_ keep their backslash.
func unquoteSQLString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && i+1 < len(s) && s[i+1] == '\'':
			b.WriteByte('\'')
			i++
		case c == '\\' && i+1 < len(s):
			i++
			switch e := s[i]; e {
			case '0':
				b.WriteByte(0)
			case 'b':
				b.WriteByte('\b')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'Z':
				b.WriteByte(0x1a)
			case '%', '_':
				b.WriteByte('\\')
				b.WriteByte(e)
			default:
				b.WriteByte(e)
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
