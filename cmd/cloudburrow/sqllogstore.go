package main

// Shipping a switched instance's transaction log into the backup store
// (#2422, internal/service/sqladmin/logstorage.go). PostgreSQL's archived
// WAL segments are moved from pgPITRDir/wal, which becomes a spool, into
// the store, and a recovery's restore_command reads them back from there.
// MySQL's closed binary logs are copied, the server keeping its own for
// replication as Cloud SQL does; a recovery finds where to stop in the
// store's copies.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

var _ sqladmin.LogShipper = (*sqlDumper)(nil)

func (d *sqlDumper) ShipLogs(ctx context.Context, t sqladmin.DumpTarget, dir string) error {
	defer pitrLock(d.deployment(t))()
	return d.shipLogs(ctx, t, dir)
}

// shipLogs is ShipLogs with t's lock held.
func (d *sqlDumper) shipLogs(ctx context.Context, t sqladmin.DumpTarget, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var out bytes.Buffer
	var src string
	if t.MySQL {
		// Every binary log but the one being written.
		if err := d.sh(ctx, t, nil, &out, mysqlPITRPrelude+`dirname "$(mysql $MYSQL_LOCAL -N -B -e 'SELECT @@log_bin_basename')"
mysql $MYSQL_LOCAL -N -B -e 'SHOW BINARY LOGS' | awk '{print $1}' | sed '$d'`); err != nil {
			return fmt.Errorf("list the binary logs: %w", err)
		}
		lines := strings.Fields(out.String())
		if len(lines) == 0 {
			return fmt.Errorf("list the binary logs: no log directory")
		}
		src = lines[0]
		return d.copyIn(ctx, t, src, lines[1:], dir, false)
	}
	if err := d.sh(ctx, t, nil, &out, pgPITRPrelude+`ls "$R/wal" 2>/dev/null | grep -v '^\.' || true`); err != nil {
		return fmt.Errorf("list the archived WAL: %w", err)
	}
	return d.copyIn(ctx, t, pgPITRDir+"/wal", strings.Fields(out.String()), dir, true)
}

// copyIn copies each named file of the server's directory src that dir
// lacks into dir, through a temporary name; move removes the server's copy
// once dir holds it.
func (d *sqlDumper) copyIn(ctx context.Context, t sqladmin.DumpTarget, src string, names []string, dir string, move bool) error {
	for _, n := range names {
		if strings.ContainsAny(n, "/\\") || n == "" {
			continue
		}
		dst := filepath.Join(dir, n)
		if _, err := os.Stat(dst); err != nil {
			tmp := filepath.Join(dir, ".tmp-"+n)
			if err := d.toFile(ctx, t, tmp, `exec cat "$1/$2"`, src, n); err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("ship %s: %w", n, err)
			}
			// Every byte, or not shipped (nor dropped from the spool).
			var size bytes.Buffer
			if err := d.sh(ctx, t, nil, &size, `wc -c < "$1/$2"`, src, n); err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("ship %s: %w", n, err)
			}
			if st, err := os.Stat(tmp); err != nil || fmt.Sprint(st.Size()) != strings.TrimSpace(size.String()) {
				_ = os.Remove(tmp)
				return fmt.Errorf("ship %s: the copy is short of the server's %s bytes", n, strings.TrimSpace(size.String()))
			}
			if err := os.Rename(tmp, dst); err != nil {
				return err
			}
		}
		if move {
			if err := d.sh(ctx, t, nil, io.Discard, `rm -f "$1/$2"`, src, n); err != nil {
				return fmt.Errorf("drop %s from the spool: %w", n, err)
			}
		}
	}
	return nil
}

// walSegment is a WAL segment file's name: timeline, log and segment.
var walSegment = regexp.MustCompile(`^[0-9A-F]{24}$`)

// pruneStore drops the store's log files that only bases older than the
// kept one needed: WAL segments (and their .backup labels) before seg, or
// binary logs before the kept base's file. Timeline history files are kept.
func pruneStore(dir, before string, mysql bool) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range ents {
		n := e.Name()
		name := n
		if !mysql {
			name, _, _ = strings.Cut(n, ".")
			if !walSegment.MatchString(name) {
				continue
			}
		}
		if name < before {
			if err := os.Remove(filepath.Join(dir, n)); err != nil {
				return err
			}
		}
	}
	return nil
}

// pushStore copies every file of the store dir into the server's
// directory to, which is made afresh, for a recovery to read.
func (d *sqlDumper) pushStore(ctx context.Context, t sqladmin.DumpTarget, dir, to string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if err := d.sh(ctx, t, nil, io.Discard, `rm -rf "$1"; mkdir -p "$1"`, to); err != nil {
		return err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if err := d.pushFile(ctx, t, filepath.Join(dir, n), to, n); err != nil {
			return fmt.Errorf("read %s from the store: %w", n, err)
		}
	}
	return nil
}

// pushChunk is how much of a file one exec carries: the exec's stdin is
// not binary-safe and is cut short past about 85 KB, so a file goes
// compressed (a WAL segment switched out early is mostly zeros), as
// base64 text, in chunks.
const pushChunk = 64 << 10

// pushFile copies the host file path into the server's dir/name, and
// checks the server's copy has every byte.
func (d *sqlDumper) pushFile(ctx context.Context, t sqladmin.DumpTarget, path, dir, name string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	b64 := []byte(base64.StdEncoding.EncodeToString(z.Bytes()))
	if err := d.sh(ctx, t, nil, io.Discard, `: > "$1/.$2.b64"`, dir, name); err != nil {
		return err
	}
	for off := 0; off < len(b64); off += pushChunk {
		end := min(off+pushChunk, len(b64))
		// kubectl exec -i can end before the whole of stdin has arrived:
		// a chunk is appended only once all of it has, else sent again.
		// head reads exactly the chunk ($3 bytes), not to the end of
		// stdin (#3124), and the shell, which runs more after it, holds
		// the exec's stdout while head reads: containerd stops passing
		// stdin on once that has closed (#3238, copyInScript).
		var ok bytes.Buffer
		for try := 0; try < 5 && strings.TrimSpace(ok.String()) != "ok"; try++ {
			ok.Reset()
			if err := d.sh(ctx, t, bytes.NewReader(b64[off:end]), &ok, `head -c "$3" > "$1/.$2.part"
if [ "$(wc -c < "$1/.$2.part")" -eq "$3" ]; then cat "$1/.$2.part" >> "$1/.$2.b64"; echo ok; fi
rm -f "$1/.$2.part"`, dir, name, fmt.Sprint(end-off)); err != nil {
				return err
			}
		}
		if strings.TrimSpace(ok.String()) != "ok" {
			return fmt.Errorf("%s: a chunk at %d did not arrive whole in 5 tries", name, off)
		}
	}
	var out bytes.Buffer
	if err := d.sh(ctx, t, nil, &out, `base64 -d "$1/.$2.b64" | gzip -dc > "$1/$2" && rm -f "$1/.$2.b64" && wc -c < "$1/$2"`, dir, name); err != nil {
		return err
	}
	if got := strings.TrimSpace(out.String()); got != fmt.Sprint(len(raw)) {
		return fmt.Errorf("%s arrived with %s bytes of %d", name, got, len(raw))
	}
	return nil
}
