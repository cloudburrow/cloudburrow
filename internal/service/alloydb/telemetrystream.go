package alloydb

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// LogFileStreamer is an Engine that reads a server's files where they
// are, on the volume its server writes, rather than over its tunnel
// (#2810): the collector reads the log's bytes so. A server's tunnel (the
// Kubernetes port-forward, internal/netfwd) carried pg_read_binary_file's
// 4 MB in 300 to 400 ms, about 9 MB/s, where a user's auto_explain flood
// writes 70 to 200 MB/s: the collector fell more than
// telemetryLogDiskMax behind and passed lines over. Its listing, its
// start, its disk bound and every read that fails are still over SQL.
type LogFileStreamer interface {
	// StreamServerFiles opens a stream of reads of server's files. ctx
	// bounds the opening only: the stream lasts until it is closed or
	// fails.
	StreamServerFiles(ctx context.Context, server string) (ServerFileStream, error)
}

// ServerFileStream reads a server's files, the reads asked answered in
// the order they were asked, so the next ones are read while the last is
// used. Ask and Answer may be called from different goroutines; Answer
// from one at a time.
type ServerFileStream interface {
	// Ask asks for n bytes of path, an absolute path in the server's
	// container, from offset on.
	Ask(path string, offset, n int64) error
	// Answer is the oldest read asked and not answered yet: its bytes
	// (fewer than asked at the file's end). After an error the stream
	// answers no more.
	Answer() ([]byte, error)
	Close() error
}

// The stream's reads (#2810): telemetryFileChunk bytes each, up to
// telemetryFileReadMax of a file in a pass (whose time bounds it too: a
// pass ended by telemetryReadMax waited for the next tick, up to a second,
// with the log behind), and after the stream fails, the log's reads over
// SQL for fileReadRetry. telemetryStreams streams are open to a server,
// and telemetryStreamAhead reads at most, and telemetryStreamAheadBytes
// bytes, are asked and not yet taken by a pass: they are read while the
// pass parses and ships, and between passes, so the node never waits for
// the collector's ticks. #2875: a chunk is what a pass parses and ships at
// once, its lines taking two to three times its bytes until Cloud Logging
// has them, so it is small: six 64 MB chunks ahead, and a 64 MB chunk's
// lines in each of three shipping batches, held 1.3 GB of a 4 GB burst.
var (
	telemetryFileChunk        int64 = 16 << 20
	telemetryFileReadMax      int64 = 1 << 30
	telemetryStreams                = 2
	telemetryStreamAhead            = 8
	telemetryStreamAheadBytes int64 = 128 << 20
	fileReadRetry                   = time.Minute
)

// streamRead is one read asked of a logStream.
type streamRead struct {
	name      string
	offset, n int64
	gen       int
	done      chan struct{}
	b         []byte
	err       error
}

// streamConn is one of a logStream's streams and the reads it was asked,
// which its goroutine answers in order.
type streamConn struct {
	fs    ServerFileStream
	asked chan *streamRead
}

// logStream reads a server's log files through its Engine's streams
// (LogFileStreamer), ahead of the collector's passes: it lives as long
// as the server's telemetryState, across passes, and keeps up to
// telemetryStreamAhead chunks read or being read. A pass takes the chunk
// at its file's offset; chunks it does not want (the file was rewritten,
// or bytes were passed over) are dropped.
type logStream struct {
	eng    LogFileStreamer
	server string
	dir    string // the server's log directory, ending in "/"
	mu     sync.Mutex
	conns  []*streamConn
	next   int
	// gen counts the streams opened: a read of streams since closed
	// closes no newer ones.
	gen int
	// queue are the reads asked and not taken, in the order asked.
	queue []*streamRead
}

func newLogStream(eng LogFileStreamer, server, dataDir string) *logStream {
	return &logStream{eng: eng, server: server, dir: trimSlash(dataDir) + "/" + telemetryLogDir + "/"}
}

func trimSlash(s string) string {
	for len(s) > 1 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// open opens the streams, if they are not. The caller holds l.mu.
func (l *logStream) openLocked(ctx context.Context) error {
	if len(l.conns) > 0 {
		return nil
	}
	l.gen++
	for i := 0; i < telemetryStreams; i++ {
		fs, err := l.eng.StreamServerFiles(ctx, l.server)
		if err != nil {
			l.closeLocked()
			return err
		}
		c := &streamConn{fs: fs, asked: make(chan *streamRead, telemetryStreamAhead+telemetryStreams)}
		l.conns = append(l.conns, c)
		go c.answer()
	}
	return nil
}

// answer answers c's reads in order until c is closed; after a failure,
// every read with that failure.
func (c *streamConn) answer() {
	var failed error
	for r := range c.asked {
		if failed == nil {
			r.b, r.err = c.fs.Answer()
			failed = r.err
		} else {
			r.err = failed
		}
		close(r.done)
	}
}

// closeLocked closes the streams and drops the reads asked. The caller
// holds l.mu.
func (l *logStream) closeLocked() {
	for _, c := range l.conns {
		_ = c.fs.Close()
		close(c.asked)
	}
	l.conns, l.queue, l.next = nil, nil, 0
}

// close closes the streams.
func (l *logStream) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closeLocked()
}

// askLocked asks for name's n bytes from offset on, of the next stream.
// The caller holds l.mu, and the streams are open.
func (l *logStream) askLocked(name string, offset, n int64) (*streamRead, error) {
	c := l.conns[l.next%len(l.conns)]
	l.next++
	if err := c.fs.Ask(l.dir+name, offset, n); err != nil {
		return nil, err
	}
	r := &streamRead{name: name, offset: offset, n: n, gen: l.gen, done: make(chan struct{})}
	c.asked <- r
	return r, nil
}

// errStreamFailed marks a read that failed with the stream, not the
// caller's context.
var errStreamFailed = errors.New("the stream failed")

// read is name's n bytes (fewer at its end) from offset on: the chunk
// read ahead there, or one asked now. A read that fails closes the
// streams, opens them again (the Engine looks the server up again) and
// is asked once more.
func (l *logStream) read(ctx context.Context, name string, offset, n int64) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		b, err := l.readOnce(ctx, name, offset, n)
		if err == nil || ctx.Err() != nil || attempt > 0 {
			return b, err
		}
	}
}

func (l *logStream) readOnce(ctx context.Context, name string, offset, n int64) ([]byte, error) {
	l.mu.Lock()
	var r *streamRead
	for i := 0; i < len(l.queue); i++ {
		q := l.queue[i]
		if q.name != name {
			continue
		}
		if q.offset == offset && r == nil {
			r = q
		}
		// The file's reads before this one, and any not at offset, are
		// not wanted.
		l.queue = slices.Delete(l.queue, i, i+1)
		i--
		if r != nil {
			break
		}
	}
	if r == nil {
		// Drop name's reads further on, too: they follow a chunk not taken.
		l.queue = slices.DeleteFunc(l.queue, func(q *streamRead) bool { return q.name == name })
		if err := l.openLocked(ctx); err != nil {
			l.mu.Unlock()
			return nil, err
		}
		var err error
		if r, err = l.askLocked(name, offset, n); err != nil {
			l.closeLocked()
			l.mu.Unlock()
			return nil, err
		}
	}
	l.mu.Unlock()
	select {
	case <-r.done:
	case <-ctx.Done():
		// Kept for the next pass, which wants it.
		l.mu.Lock()
		if len(l.conns) > 0 && l.gen == r.gen {
			l.queue = append([]*streamRead{r}, l.queue...)
		}
		l.mu.Unlock()
		return nil, ctx.Err()
	}
	if r.err != nil {
		l.mu.Lock()
		if l.gen == r.gen {
			l.closeLocked()
		}
		l.mu.Unlock()
		return nil, errors.Join(errStreamFailed, r.err)
	}
	b := r.b
	if int64(len(b)) > n {
		// Asked for more than the pass now wants (its read bound): the
		// rest is kept for the next read.
		rest := &streamRead{name: name, offset: offset + n, n: r.n - n, gen: r.gen, done: r.done, b: b[n:]}
		b = b[:n:n]
		l.mu.Lock()
		if len(l.conns) > 0 && l.gen == r.gen {
			l.queue = append([]*streamRead{rest}, l.queue...)
		}
		l.mu.Unlock()
	}
	return b, nil
}

// ahead asks for name's chunks from offset on, up to end, after those
// already asked, while fewer than telemetryStreamAhead, and fewer than
// telemetryStreamAheadBytes, are asked and not taken. It asks nothing if
// the streams are not open, or fail.
func (l *logStream) ahead(name string, offset, end int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.conns) == 0 {
		return
	}
	asked := int64(0)
	for _, q := range l.queue {
		asked += q.n
		if q.name == name {
			offset = max(offset, q.offset+q.n)
		}
	}
	for len(l.queue) < telemetryStreamAhead && offset < end {
		n := min(telemetryFileChunk, end-offset)
		if len(l.queue) > 0 && asked+n > telemetryStreamAheadBytes {
			return
		}
		asked += n
		r, err := l.askLocked(name, offset, n)
		if err != nil {
			l.closeLocked()
			return
		}
		l.queue = append(l.queue, r)
		offset += n
	}
}
