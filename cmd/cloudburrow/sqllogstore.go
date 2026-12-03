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
	"context"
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
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			return err
		}
		err = d.sh(ctx, t, f, io.Discard, `cat > "$1/$2"`, to, n)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("read %s from the store: %w", n, err)
		}
	}
	return nil
}
