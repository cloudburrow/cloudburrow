package alloydb

// A backup with a customer-managed key, and every dump of a cluster with
// one (an upgrade's copy, a restore's data), is kept sealed (#2313): each
// file of the dump's directory is encrypted as it is written, never on
// disk in the clear. A file's key is derived with HKDF-SHA256 from the
// dump's 256-bit data key, a random 128-bit salt written after the magic
// (so no two files share a key, however often one data key seals a file
// of the same name) and the file's name, and its contents are cut
// into chunks of sealChunk bytes, each sealed with AES-256-GCM, the nonce
// the chunk's number and whether it is the last, so chunks cannot be
// reordered, dropped or cut off. The data key is kept only as Cloud KMS
// wrapped it (dataKey).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

const sealChunk = 1 << 16

// SealMagic starts a sealed dump file.
var SealMagic = []byte("CBADBEN2")

const sealSalt = 16

func sealNonce(n uint64, last bool) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint64(b[:8], n)
	if last {
		b[8] = 1
	}
	return b
}

func fileAEAD(dek, salt []byte, name string) (cipher.AEAD, error) {
	if len(dek) != 32 {
		return nil, errors.New("alloydb: a dump's data key is 256 bits")
	}
	k, err := hkdf.Key(sha256.New, dek, salt, "cloudburrow alloydb dump "+filepath.ToSlash(name), 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type sealWriter struct {
	w    io.Writer
	aead cipher.AEAD
	buf  []byte
	n    uint64
	done bool
}

// SealWriter encrypts what is written to it onto w, as the file called
// name (its path in the dump); Close seals the last chunk and must be
// called.
func SealWriter(w io.Writer, dek []byte, name string) (io.WriteCloser, error) {
	salt := make([]byte, sealSalt)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	aead, err := fileAEAD(dek, salt, name)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(append(append([]byte{}, SealMagic...), salt...)); err != nil {
		return nil, err
	}
	return &sealWriter{w: w, aead: aead, buf: make([]byte, 0, sealChunk)}, nil
}

func (s *sealWriter) flush(last bool) error {
	out := s.aead.Seal(nil, sealNonce(s.n, last), s.buf, nil)
	s.n++
	s.buf = s.buf[:0]
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(out)))
	if _, err := s.w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := s.w.Write(out)
	return err
}

func (s *sealWriter) Write(p []byte) (int, error) {
	if s.done {
		return 0, errors.New("alloydb: write after Close")
	}
	total := len(p)
	for len(p) > 0 {
		if len(s.buf) == sealChunk {
			if err := s.flush(false); err != nil {
				return 0, err
			}
		}
		k := min(sealChunk-len(s.buf), len(p))
		s.buf = append(s.buf, p[:k]...)
		p = p[k:]
	}
	return total, nil
}

func (s *sealWriter) Close() error {
	if s.done {
		return nil
	}
	s.done = true
	return s.flush(true)
}

type openReader struct {
	r    *bufio.Reader
	aead cipher.AEAD
	n    uint64
	buf  []byte
	last bool
}

// OpenReader decrypts the sealed file called name that r reads.
func OpenReader(r io.Reader, dek []byte, name string) (io.Reader, error) {
	br := bufio.NewReader(r)
	head := make([]byte, len(SealMagic)+sealSalt)
	if _, err := io.ReadFull(br, head); err != nil || !bytes.Equal(head[:len(SealMagic)], SealMagic) {
		return nil, fmt.Errorf("alloydb: %s is not a sealed dump file", name)
	}
	aead, err := fileAEAD(dek, head[len(SealMagic):], name)
	if err != nil {
		return nil, err
	}
	return &openReader{r: br, aead: aead}, nil
}

func (o *openReader) Read(p []byte) (int, error) {
	for len(o.buf) == 0 {
		if o.last {
			return 0, io.EOF
		}
		var hdr [4]byte
		if _, err := io.ReadFull(o.r, hdr[:]); err != nil {
			return 0, fmt.Errorf("alloydb: a sealed dump file is cut off: %w", err)
		}
		size := binary.BigEndian.Uint32(hdr[:])
		if size > sealChunk+uint32(o.aead.Overhead()) {
			return 0, errors.New("alloydb: a sealed dump file's chunk is too large")
		}
		ct := make([]byte, size)
		if _, err := io.ReadFull(o.r, ct); err != nil {
			return 0, fmt.Errorf("alloydb: a sealed dump file is cut off: %w", err)
		}
		pt, err := o.aead.Open(nil, sealNonce(o.n, false), ct, nil)
		if err != nil {
			if pt, err = o.aead.Open(nil, sealNonce(o.n, true), ct, nil); err != nil {
				return 0, errors.New("alloydb: a sealed dump file does not open with its key")
			}
			o.last = true
			if _, err := o.r.ReadByte(); err != io.EOF {
				return 0, errors.New("alloydb: a sealed dump file has data after its last chunk")
			}
		}
		o.n++
		o.buf = pt
	}
	n := copy(p, o.buf)
	o.buf = o.buf[n:]
	return n, nil
}

// KeyedDumps is an Engine that writes and reads dumps sealed with a data
// key (SealWriter, OpenReader), as dumps of a cluster or backup with a
// customer-managed key are kept.
type KeyedDumps interface {
	DumpSealed(ctx context.Context, server, dir string, dek []byte) error
	LoadSealed(ctx context.Context, server, dir string, dek []byte) error
	RecoverToSealed(ctx context.Context, server string, at time.Time, dir string, dek []byte) error
}

func (s *Server) keyed() (KeyedDumps, error) {
	if k, ok := s.opts.Engine.(KeyedDumps); ok {
		return k, nil
	}
	return nil, apierror.FailedPrecondition("this instance's engine cannot keep encrypted dumps")
}

// dump, load and recoverTo are the Engine's, sealed with dek when it is
// not nil.
func (s *Server) dump(ctx context.Context, server, dir string, dek []byte) error {
	if dek == nil {
		return s.opts.Engine.Dump(ctx, server, dir)
	}
	k, err := s.keyed()
	if err != nil {
		return err
	}
	return k.DumpSealed(ctx, server, dir, dek)
}

func (s *Server) loadDump(ctx context.Context, server, dir string, dek []byte) error {
	if dek == nil {
		return s.opts.Engine.Load(ctx, server, dir)
	}
	k, err := s.keyed()
	if err != nil {
		return err
	}
	return k.LoadSealed(ctx, server, dir, dek)
}

func (s *Server) recoverTo(ctx context.Context, server string, at time.Time, dir string, dek []byte) error {
	if dek == nil {
		return s.opts.Engine.RecoverTo(ctx, server, at, dir)
	}
	k, err := s.keyed()
	if err != nil {
		return err
	}
	return k.RecoverToSealed(ctx, server, at, dir, dek)
}

// writeSealed writes data as the file name of dir, sealed with dek when it
// is not nil.
func writeSealed(dir, name string, data, dek []byte) error {
	if dek == nil {
		return os.WriteFile(filepath.Join(dir, name), data, 0o600)
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w, err := SealWriter(f, dek, name)
	if err == nil {
		if _, err = w.Write(data); err == nil {
			err = w.Close()
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// readSealed reads the file name of dir, opening it with dek when it is
// sealed.
func readSealed(dir, name string, dek []byte) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.HasPrefix(b, SealMagic) {
		return b, err
	}
	if dek == nil {
		return nil, fmt.Errorf("alloydb: %s is sealed, and no key was given", name)
	}
	r, err := OpenReader(bytes.NewReader(b), dek, name)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}
