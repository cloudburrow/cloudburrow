package sqladmin

// tdsFake is a stand-in SQL Server for the tests: it speaks TDS 7.4 as SQL
// Server does on the wire (PRELOGIN with encryption on, the TLS handshake
// inside PRELOGIN packets, LOGIN7 with SQL authentication, SQL batches
// answered with COLMETADATA, ROW, INFO, ERROR and DONE tokens), so
// SQLServer.RunSQL is checked through the real driver, with its real
// connection settings, without Microsoft's image (whose licence only the
// user accepts, #1916). It answers only the batches a test scripts.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

// TDS packet types and tokens (MS-TDS 2.2.3.1.1, 2.2.7).
const (
	tdsBatch     = 0x01
	tdsReply     = 0x04
	tdsRPC       = 0x03
	tdsAttention = 0x06
	tdsLogin7    = 0x10
	tdsPrelogin  = 0x12

	tdsTokColMetadata = 0x81
	tdsTokError       = 0xAA
	tdsTokInfo        = 0xAB
	tdsTokLoginAck    = 0xAD
	tdsTokRow         = 0xD1
	tdsTokDone        = 0xFD
)

// tdsCol is a result column: its name and one of the types the fake
// writes (int, nvarchar, varbinary, bit, datetime2, uniqueidentifier,
// decimal(9,2)).
type tdsCol struct{ name, typ string }

// tdsStep is one statement's answer: a result set (cols and rows), a
// count of rows affected (affected >= 0), an informational message
// (info), or an error.
type tdsStep struct {
	cols     []tdsCol
	rows     [][]any
	affected int64
	info     string
	errNum   int32
	errMsg   string
}

type tdsFake struct {
	t     *testing.T
	ln    net.Listener
	mu    sync.Mutex
	users map[string]string // login: password
	// batches are the scripted answers, by batch text; a batch not
	// scripted is answered with SQL Server's syntax error.
	batches map[string][]tdsStep
	// block, when set, holds every batch until it is closed.
	block chan struct{}
	// logins are the sign-ins made, "user/database"; ran the batches.
	logins, ran []string
}

func newTDSFake(t *testing.T) *tdsFake {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &tdsFake{t: t, ln: ln, users: map[string]string{}, batches: map[string][]tdsStep{}}
	cert := tdsCert(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c, cert)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *tdsFake) addr() string { return f.ln.Addr().String() }

func tdsCert(t *testing.T) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tdsfake"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// readTDS reads one message (its packets up to end of message).
func readTDS(r io.Reader) (byte, []byte, error) {
	var typ byte
	var msg []byte
	for {
		var h [8]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return 0, nil, err
		}
		typ = h[0]
		n := int(binary.BigEndian.Uint16(h[2:4])) - 8
		if n < 0 {
			return 0, nil, errors.New("short packet")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return 0, nil, err
		}
		msg = append(msg, b...)
		if h[1]&0x01 != 0 {
			return typ, msg, nil
		}
	}
}

// writeTDS writes msg as one or more packets of typ.
func writeTDS(w io.Writer, typ byte, msg []byte) error {
	const max = 4096 - 8
	id := byte(1)
	for {
		chunk, last := msg, true
		if len(chunk) > max {
			chunk, last = msg[:max], false
		}
		h := []byte{typ, 0, 0, 0, 0, 0, id, 0}
		if last {
			h[1] = 0x01
		}
		binary.BigEndian.PutUint16(h[2:4], uint16(len(chunk)+8))
		if _, err := w.Write(append(h, chunk...)); err != nil {
			return err
		}
		msg, id = msg[len(chunk):], id+1
		if last {
			return nil
		}
	}
}

// tdsHandshake carries the TLS handshake inside PRELOGIN packets, as SQL
// Server does, and the TLS records raw once it is done.
type tdsHandshake struct {
	net.Conn
	raw     bool
	in      []byte
	pending []byte
}

func (c *tdsHandshake) flush() error {
	if len(c.pending) == 0 {
		return nil
	}
	err := writeTDS(c.Conn, tdsPrelogin, c.pending)
	c.pending = nil
	return err
}

func (c *tdsHandshake) Read(b []byte) (int, error) {
	if c.raw {
		return c.Conn.Read(b)
	}
	if err := c.flush(); err != nil {
		return 0, err
	}
	if len(c.in) == 0 {
		typ, msg, err := readTDS(c.Conn)
		if err != nil {
			return 0, err
		}
		if typ != tdsPrelogin {
			return 0, errors.New("expected a PRELOGIN packet in the TLS handshake")
		}
		c.in = msg
	}
	n := copy(b, c.in)
	c.in = c.in[n:]
	return n, nil
}

func (c *tdsHandshake) Write(b []byte) (int, error) {
	if c.raw {
		return c.Conn.Write(b)
	}
	c.pending = append(c.pending, b...)
	return len(b), nil
}

func (f *tdsFake) serve(c net.Conn, cert tls.Certificate) {
	defer c.Close()
	typ, _, err := readTDS(c)
	if err != nil || typ != tdsPrelogin {
		return
	}
	// PRELOGIN: VERSION 16.0, ENCRYPTION on.
	opts := []struct {
		tok byte
		val []byte
	}{{0, []byte{16, 0, 0x10, 0, 0, 0}}, {1, []byte{1}}}
	var head, body []byte
	off := 5*len(opts) + 1
	for _, o := range opts {
		head = append(head, o.tok, byte(off>>8), byte(off), byte(len(o.val)>>8), byte(len(o.val)))
		body = append(body, o.val...)
		off += len(o.val)
	}
	if err := writeTDS(c, tdsReply, append(append(head, 0xFF), body...)); err != nil {
		return
	}
	hs := &tdsHandshake{Conn: c}
	tc := tls.Server(hs, &tls.Config{Certificates: []tls.Certificate{cert}})
	if err := tc.Handshake(); err != nil {
		f.t.Logf("tdsfake: TLS handshake: %v", err)
		return
	}
	if err := hs.flush(); err != nil {
		return
	}
	hs.raw = true

	typ, login, err := readTDS(tc)
	if err != nil || typ != tdsLogin7 || len(login) < 94 {
		return
	}
	field := func(at int, password bool) string {
		ib, cch := int(binary.LittleEndian.Uint16(login[at:])), int(binary.LittleEndian.Uint16(login[at+2:]))
		if ib+2*cch > len(login) {
			return ""
		}
		b := append([]byte(nil), login[ib:ib+2*cch]...)
		if password {
			for i, x := range b {
				x ^= 0xA5
				b[i] = x<<4 | x>>4
			}
		}
		return ucs2(b)
	}
	user, password, database := field(40, false), field(44, true), field(68, false)
	f.mu.Lock()
	want, ok := f.users[user]
	f.logins = append(f.logins, user+"/"+database)
	f.mu.Unlock()
	if !ok || want != password {
		var out bytes.Buffer
		tdsError(&out, tdsTokError, 18456, 14, "Login failed for user '"+user+"'.")
		tdsDone(&out, 0x02, 0, 0)
		_ = writeTDS(tc, tdsReply, out.Bytes())
		return
	}
	var out bytes.Buffer
	ack := []byte{1, 0x74, 0, 0, 0x04}
	name := utf16le("Microsoft SQL Server")
	ack = append(ack, byte(len(name)/2))
	ack = append(ack, name...)
	ack = append(ack, 16, 0, 0x10, 0)
	out.WriteByte(tdsTokLoginAck)
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(ack)))
	out.Write(ack)
	tdsDone(&out, 0, 0, 0)
	if err := writeTDS(tc, tdsReply, out.Bytes()); err != nil {
		return
	}

	for {
		typ, msg, err := readTDS(tc)
		if err != nil {
			return
		}
		switch typ {
		case tdsAttention:
			var out bytes.Buffer
			tdsDone(&out, 0x20, 0, 0)
			_ = writeTDS(tc, tdsReply, out.Bytes())
			continue
		case tdsBatch, tdsRPC:
		default:
			return
		}
		if len(msg) < 4 {
			return
		}
		skip := int(binary.LittleEndian.Uint32(msg))
		if skip > len(msg) {
			return
		}
		batch := ucs2(msg[skip:])
		if typ == tdsRPC {
			// A batch that is one name is sent as a call of that
			// stored procedure, as SQL Server runs it.
			rpc := msg[skip:]
			n := int(binary.LittleEndian.Uint16(rpc))
			if n == 0xFFFF || 2+2*n > len(rpc) {
				return
			}
			batch = "EXEC " + ucs2(rpc[2:2+2*n])
		}
		f.mu.Lock()
		steps, ok := f.batches[batch]
		f.ran = append(f.ran, batch)
		block := f.block
		f.mu.Unlock()
		if block != nil {
			<-block
		}
		switch {
		case !ok && strings.HasPrefix(batch, "EXEC "):
			steps = []tdsStep{{errNum: 2812, errMsg: "Could not find stored procedure '" + strings.TrimPrefix(batch, "EXEC ") + "'."}}
		case !ok:
			steps = []tdsStep{{errNum: 102, errMsg: "Incorrect syntax near '" + batch + "'."}}
		}
		if err := writeTDS(tc, tdsReply, tdsAnswer(steps)); err != nil {
			return
		}
	}
}

// tdsAnswer is the token stream answering a batch of steps.
func tdsAnswer(steps []tdsStep) []byte {
	var out bytes.Buffer
	for i, s := range steps {
		more := uint16(0x01)
		if i == len(steps)-1 {
			more = 0
		}
		switch {
		case s.errMsg != "":
			tdsError(&out, tdsTokError, s.errNum, 16, s.errMsg)
			tdsDone(&out, 0x02|more, 0, 0)
		case s.info != "":
			tdsError(&out, tdsTokInfo, 0, 0, s.info)
			tdsDone(&out, more, 0, 0)
		case s.cols != nil:
			out.WriteByte(tdsTokColMetadata)
			_ = binary.Write(&out, binary.LittleEndian, uint16(len(s.cols)))
			for _, c := range s.cols {
				_ = binary.Write(&out, binary.LittleEndian, uint32(0))
				_ = binary.Write(&out, binary.LittleEndian, uint16(0x0001)) // nullable
				switch c.typ {
				case "int":
					out.Write([]byte{0x26, 4})
				case "nvarchar":
					out.Write([]byte{0xE7, 0x00, 0x01, 0x09, 0x04, 0xD0, 0x00, 0x34})
				case "varbinary":
					out.Write([]byte{0xA5, 0x00, 0x01})
				case "bit":
					out.Write([]byte{0x68, 1})
				case "datetime2":
					out.Write([]byte{0x2A, 7})
				case "uniqueidentifier":
					out.Write([]byte{0x24, 16})
				case "decimal":
					out.Write([]byte{0x6A, 5, 9, 2})
				}
				n := utf16le(c.name)
				out.WriteByte(byte(len(n) / 2))
				out.Write(n)
			}
			for _, r := range s.rows {
				out.WriteByte(tdsTokRow)
				for j, v := range r {
					tdsValue(&out, s.cols[j].typ, v)
				}
			}
			tdsDone(&out, 0x10|more, 0xC1, uint64(len(s.rows)))
		default:
			tdsDone(&out, 0x10|more, 0xC3, uint64(s.affected))
		}
	}
	return out.Bytes()
}

func tdsValue(out *bytes.Buffer, typ string, v any) {
	if v == nil {
		switch typ {
		case "nvarchar", "varbinary":
			out.Write([]byte{0xFF, 0xFF})
		default:
			out.WriteByte(0)
		}
		return
	}
	switch typ {
	case "int":
		out.WriteByte(4)
		_ = binary.Write(out, binary.LittleEndian, int32(v.(int)))
	case "nvarchar":
		b := utf16le(v.(string))
		_ = binary.Write(out, binary.LittleEndian, uint16(len(b)))
		out.Write(b)
	case "varbinary":
		b := v.([]byte)
		_ = binary.Write(out, binary.LittleEndian, uint16(len(b)))
		out.Write(b)
	case "bit":
		out.WriteByte(1)
		if v.(bool) {
			out.WriteByte(1)
		} else {
			out.WriteByte(0)
		}
	case "datetime2":
		t := v.(time.Time)
		mid := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		ticks := uint64(t.Sub(mid) / 100)
		days := uint32(mid.Unix()/86400 + 719162) // days from 0001-01-01 to 1970-01-01
		out.WriteByte(8)
		out.Write([]byte{byte(ticks), byte(ticks >> 8), byte(ticks >> 16), byte(ticks >> 24), byte(ticks >> 32)})
		out.Write([]byte{byte(days), byte(days >> 8), byte(days >> 16)})
	case "uniqueidentifier":
		out.WriteByte(16)
		out.Write(v.([]byte))
	case "decimal": // cents, decimal(9,2)
		n := v.(int)
		sign := byte(1)
		if n < 0 {
			sign, n = 0, -n
		}
		out.Write([]byte{5, sign})
		_ = binary.Write(out, binary.LittleEndian, uint32(n))
	}
}

func tdsError(out *bytes.Buffer, tok byte, num int32, class byte, msg string) {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, num)
	b.Write([]byte{1, class})
	m := utf16le(msg)
	_ = binary.Write(&b, binary.LittleEndian, uint16(len(m)/2))
	b.Write(m)
	srv := utf16le("tdsfake")
	b.WriteByte(byte(len(srv) / 2))
	b.Write(srv)
	b.WriteByte(0)
	_ = binary.Write(&b, binary.LittleEndian, int32(1))
	out.WriteByte(tok)
	_ = binary.Write(out, binary.LittleEndian, uint16(b.Len()))
	out.Write(b.Bytes())
}

func tdsDone(out *bytes.Buffer, status, cmd uint16, count uint64) {
	out.WriteByte(tdsTokDone)
	_ = binary.Write(out, binary.LittleEndian, status)
	_ = binary.Write(out, binary.LittleEndian, cmd)
	_ = binary.Write(out, binary.LittleEndian, count)
}

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, x := range u {
		binary.LittleEndian.PutUint16(b[2*i:], x)
	}
	return b
}

func ucs2(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}
