package logging

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sync"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/klauspost/compress/zstd"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"
)

// DefaultResidentBytes is how many bytes of entries (their wire size) the
// store holds in memory (#2875, main run 49172733506). Past it the oldest
// entries' bodies go to a spill file on disk, compressed, and each read
// that needs one reads it back: Cloud Logging keeps a bucket's entries for
// the bucket's retention (30 days for _Default, 400 for _Required;
// docs.cloud.google.com/logging/docs/buckets#custom-retention), whatever
// their size, so a burst of 256 KiB entries (an AlloyDB extension script's
// auto_explain plans) must not push out what a client wrote before it. A
// byte bound that dropped them lost TestAlloyDBExtensions2311's plans.
const DefaultResidentBytes = 256 << 20

// spillCompactMin is the spill file's size below which its dead records
// are never compacted away.
const spillCompactMin = 64 << 20

// spillRef is where an entry's body is in the spill file: n bytes of zstd
// at off, size bytes of wire format once read.
type spillRef struct {
	off  int64
	n    int
	size int
}

// spillFile is the store's spill file: an unlinked temporary file, so it
// goes with the process, however it ends.
type spillFile struct {
	f    *os.File
	end  int64 // where the next record goes
	live int64 // the records' bytes still referenced
}

var (
	spillEncoder = sync.OnceValue(func() *zstd.Encoder {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		if err != nil {
			panic(err)
		}
		return enc
	})
	spillDecoder = sync.OnceValue(func() *zstd.Decoder {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0))
		if err != nil {
			panic(err)
		}
		return dec
	})
)

// SetResidentLimit sets how many bytes of entries the store holds in
// memory before it spills the oldest to disk (n > 0).
func (s *Store) SetResidentLimit(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > 0 {
		s.residentLimit = n
		s.spillLocked(0)
	}
}

// SetSpillDir sets the directory of the spill file (the system's temporary
// directory by default). The file is made there on the first spill.
func (s *Store) SetSpillDir(dir string) { s.mu.Lock(); s.spillDir = dir; s.mu.Unlock() }

// spillStub is what the store keeps in memory of a spilled entry: the
// fields a read that skips the payload looks at (the log's name, the
// timestamps and insert ID a listing orders by, the severity, the
// resource, the trace and span), so it reads no disk. Its labels, payload
// and other fields are on disk.
func spillStub(e *loggingpb.LogEntry) *loggingpb.LogEntry {
	st := &loggingpb.LogEntry{LogName: e.GetLogName(), Timestamp: e.GetTimestamp(), ReceiveTimestamp: e.GetReceiveTimestamp(),
		InsertId: e.GetInsertId(), Severity: e.GetSeverity(), Trace: e.GetTrace(), SpanId: e.GetSpanId(), TraceSampled: e.GetTraceSampled()}
	if r := e.GetResource(); r != nil {
		st.Resource = proto.Clone(r).(*monitoredres.MonitoredResource)
	}
	return st
}

// spillLocked moves the oldest entries' bodies to disk while the store
// holds more than its resident limit of them, but for the newest entries,
// a write's own, which its tails and observer are about to be told about
// by their pointers. s.mu is held. A store under its limit does nothing
// here, and allocates nothing (#1594).
func (s *Store) spillLocked(newest int) {
	if s.residentLimit <= 0 || s.bytes <= s.residentLimit || s.spillFailed {
		return
	}
	enc := spillEncoder()
	var buf []byte
	for ; s.cold < len(s.entries)-newest && s.bytes > s.residentLimit; s.cold++ {
		e := s.entries[s.cold]
		if _, done := s.spilled[e]; done || sealedOnly(s.routed[e]) || e.GetPayload() == nil {
			continue
		}
		raw, err := proto.Marshal(e)
		if err != nil {
			continue
		}
		buf = enc.EncodeAll(raw, buf[:0])
		ref, err := s.spillWrite(buf)
		if err != nil {
			log.Printf("logging: entries stay in memory: spilling to disk: %v", err)
			s.spillFailed = true
			return
		}
		ref.size = len(raw)
		st := spillStub(e)
		s.entries[s.cold] = st
		if r, ok := s.routed[e]; ok {
			delete(s.routed, e)
			s.routed[st] = r
		}
		if s.spilled == nil {
			s.spilled = map[*loggingpb.LogEntry]spillRef{}
		}
		s.spilled[st] = ref
		s.bytes += int64(proto.Size(st) - len(raw))
	}
}

// spillWrite appends one record to the spill file. s.mu is held.
func (s *Store) spillWrite(b []byte) (spillRef, error) {
	if s.spill == nil {
		f, err := os.CreateTemp(s.spillDir, "cloudburrow-logging-spill-*")
		if err != nil {
			return spillRef{}, err
		}
		// Unlinked at once: the space is the open file's, and goes with it.
		if err := os.Remove(f.Name()); err != nil {
			_ = f.Close()
			return spillRef{}, err
		}
		s.spill = &spillFile{f: f}
	}
	sp := s.spill
	if _, err := sp.f.WriteAt(b, sp.end); err != nil {
		return spillRef{}, err
	}
	ref := spillRef{off: sp.end, n: len(b)}
	sp.end += int64(len(b))
	sp.live += int64(len(b))
	return ref, nil
}

// forgetLocked is the store's bookkeeping for an entry it no longer holds:
// its route, its bytes and its spilled body. s.mu is held.
func (s *Store) forgetLocked(e *loggingpb.LogEntry) {
	delete(s.routed, e)
	s.bytes -= int64(proto.Size(e))
	if ref, ok := s.spilled[e]; ok {
		delete(s.spilled, e)
		s.spill.live -= int64(ref.n)
	}
	if s.pins > 0 {
		if s.dead == nil {
			s.dead = map[*loggingpb.LogEntry]struct{}{}
		}
		s.dead[e] = struct{}{}
	}
}

// hold pins (pin) a read that snapshots entries after it, until release.
func (s *Store) hold() (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pin()
}

// errEntryGone is full's error for an entry the store forgot (aged out,
// deleted) after a pinned read took it: for a spilled one, its stub.
var errEntryGone = errors.New("the entry is no longer stored")

// pin marks a read that took entries' stubs under s.mu and reads their
// bodies back after letting go of it: an entry forgotten meanwhile is then
// errEntryGone to full, and a spilled one never handed out as its stub. The caller holds s.mu, and
// calls the returned unpin, once, when the read is done.
func (s *Store) pin() (unpin func()) {
	s.pins++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.pins--; s.pins == 0 {
				s.dead = nil
			}
			s.mu.Unlock()
		})
	}
}

// compactLocked rewrites the spill file without its dead records once they
// are most of it; with none live, it closes it. s.mu is held.
func (s *Store) compactLocked() {
	sp := s.spill
	if sp == nil {
		return
	}
	if len(s.spilled) == 0 {
		_ = sp.f.Close()
		s.spill = nil
		return
	}
	if sp.end < spillCompactMin || sp.end < 2*sp.live {
		return
	}
	s.spill = nil
	refs := make(map[*loggingpb.LogEntry]spillRef, len(s.spilled))
	var buf []byte
	for _, e := range s.entries {
		ref, ok := s.spilled[e]
		if !ok {
			continue
		}
		if cap(buf) < ref.n {
			buf = make([]byte, ref.n)
		}
		buf = buf[:ref.n]
		if _, err := sp.f.ReadAt(buf, ref.off); err == nil {
			var nref spillRef
			if nref, err = s.spillWrite(buf); err == nil {
				nref.size = ref.size
				refs[e] = nref
				continue
			}
		}
		// The new file failed: keep the old one as it is.
		if s.spill != nil {
			_ = s.spill.f.Close()
		}
		s.spill = sp
		return
	}
	_ = sp.f.Close()
	s.spilled = refs
}

// full is e as it was written: e itself, or, for an entry whose body the
// store spilled, the entry read back from disk.
func (s *Store) full(e *loggingpb.LogEntry) (*loggingpb.LogEntry, error) {
	s.mu.Lock()
	if _, gone := s.dead[e]; gone {
		s.mu.Unlock()
		return nil, errEntryGone
	}
	ref, ok := s.spilled[e]
	if !ok {
		s.mu.Unlock()
		return e, nil
	}
	buf := make([]byte, ref.n)
	_, err := s.spill.f.ReadAt(buf, ref.off)
	s.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("reading a spilled entry: %w", err)
	}
	raw, err := spillDecoder().DecodeAll(buf, make([]byte, 0, ref.size))
	if err != nil {
		return nil, fmt.Errorf("reading a spilled entry: %w", err)
	}
	out := &loggingpb.LogEntry{}
	if err := proto.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("reading a spilled entry: %w", err)
	}
	return out, nil
}

// size is e's wire size as it was written.
func (s *Store) size(e *loggingpb.LogEntry) int {
	s.mu.Lock()
	ref, ok := s.spilled[e]
	s.mu.Unlock()
	if ok {
		return ref.size
	}
	return proto.Size(e)
}

// Full is a stored entry as it was written. ProjectEntries hands out an
// entry whose body the store spilled to disk (DefaultResidentBytes) as its
// stub (spillStub: no payload or labels); Full reads it back whole. Any
// other entry is returned as it is.
func (s *Server) Full(e *loggingpb.LogEntry) (*loggingpb.LogEntry, error) { return s.store.full(e) }

// EntrySize is a stored entry's wire size as it was written, a spilled
// entry's included.
func (s *Server) EntrySize(e *loggingpb.LogEntry) int { return s.store.size(e) }
