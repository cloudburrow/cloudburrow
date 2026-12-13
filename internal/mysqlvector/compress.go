package mysqlvector

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"errors"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// The compressed protocol (#2545), as the MySQL source documentation gives
// it (dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_basic_compression.html,
// page_protocol_basic_compression_packet.html): once the server's OK ends
// the authentication of a session whose client and server both set
// CLIENT_COMPRESS (zlib) or CLIENT_ZSTD_COMPRESSION_ALGORITHM (zstd),
// each direction is a stream of compressed packets, a 7-byte header (the
// compressed payload's length, a sequence number, the uncompressed
// payload's length, 0 when the payload is sent as it is) and the payload,
// whose bytes, joined, are the ordinary packets. A compressed packet's
// sequence number restarts at 0 with each command and goes on from the
// last one received; the server checks the ones it is sent, and clients
// do not (the Go driver's compress.go says so of mysqlclient and
// MariaDB's client). The front takes the compression off each side, so
// its copies see the ordinary packets, and puts it back on what it sends,
// numbering each side's compressed packets itself; the ordinary packets
// keep the numbers their sender gave them.

const (
	capCompress = myCompress
	capZstd     = 1 << 26
	// minCompressLength is MySQL's MIN_COMPRESS_LENGTH: a shorter payload
	// is sent uncompressed.
	minCompressLength = 50
)

// compSide is one side of a session in the compressed protocol: reads
// give the ordinary packets' bytes, and each write of whole packets goes
// out as compressed packets.
type compSide struct {
	r    *bufio.Reader
	w    io.Writer
	zstd bool
	// toServer: this side is the server, whose compressed packets restart
	// at 0 with each command the front sends.
	toServer bool

	rmu     sync.Mutex
	pending []byte

	wmu  sync.Mutex
	next byte // the next compressed packet's number
	nmu  sync.Mutex

	dec *zstd.Decoder
	enc *zstd.Encoder
}

func newCompSide(r *bufio.Reader, w io.Writer, zstdAlgo, toServer bool) (*compSide, error) {
	c := &compSide{r: r, w: w, zstd: zstdAlgo, toServer: toServer}
	if zstdAlgo {
		var err error
		if c.dec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1)); err != nil {
			return nil, err
		}
		if c.enc, err = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1)); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *compSide) close() {
	if c.dec != nil {
		c.dec.Close()
	}
	if c.enc != nil {
		_ = c.enc.Close()
	}
}

func (c *compSide) setNext(n byte) {
	c.nmu.Lock()
	c.next = n
	c.nmu.Unlock()
}

func (c *compSide) takeNext(restart bool) byte {
	c.nmu.Lock()
	defer c.nmu.Unlock()
	if restart {
		c.next = 0
	}
	n := c.next
	c.next++
	return n
}

// Read reads the ordinary packets' bytes, a compressed packet at a time.
func (c *compSide) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	for len(c.pending) == 0 {
		var h [7]byte
		if _, err := io.ReadFull(c.r, h[:]); err != nil {
			return 0, err
		}
		clen := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
		ulen := int(h[4]) | int(h[5])<<8 | int(h[6])<<16
		payload := make([]byte, clen)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return 0, err
		}
		c.setNext(h[3] + 1)
		if ulen == 0 {
			c.pending = payload
			continue
		}
		out, err := c.decompress(payload, ulen)
		if err != nil {
			return 0, err
		}
		c.pending = out
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *compSide) decompress(payload []byte, ulen int) ([]byte, error) {
	if c.zstd {
		out, err := c.dec.DecodeAll(payload, make([]byte, 0, ulen))
		if err != nil {
			return nil, err
		}
		if len(out) != ulen {
			return nil, errors.New("a zstd compressed packet of the wrong length")
		}
		return out, nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	out := make([]byte, ulen)
	if _, err := io.ReadFull(zr, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Write sends p, whole ordinary packets, as compressed packets of at most
// 16 MiB - 1 uncompressed bytes each. To the server, a first packet of
// sequence number 0, a command's, restarts the compressed packets'
// numbering.
func (c *compSide) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	restart := c.toServer && len(p) >= 4 && p[3] == 0
	for off := 0; off < len(p) || off == 0; {
		end := min(off+myMaxPayload, len(p))
		chunk := p[off:end]
		payload, ulen := chunk, 0
		if len(chunk) >= minCompressLength {
			if z, err := c.compress(chunk); err == nil && len(z) < len(chunk) {
				payload, ulen = z, len(chunk)
			}
		}
		h := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), c.takeNext(restart),
			byte(ulen), byte(ulen >> 8), byte(ulen >> 16)}
		restart = false
		if _, err := c.w.Write(append(h, payload...)); err != nil {
			return off, err
		}
		off = end
		if off == len(p) {
			break
		}
	}
	return len(p), nil
}

func (c *compSide) compress(b []byte) ([]byte, error) {
	if c.zstd {
		return c.enc.EncodeAll(b, nil), nil
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
