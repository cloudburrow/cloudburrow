package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// containerExec runs argv in a container through `kubectl exec`, with
// stdin when it is not nil (podExec, nodeExec, execContainer).
type containerExec = func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error

// copyInScript writes the first $2 bytes of its stdin to the file $1,
// making its directory, and then writes the file's size to its stdout.
//
// The shell stays the exec's process, holding the exec's stdout, until
// head has read the data (#3238, as redisadmin.copyCommand, #3237).
// containerd's CRI exec (internal/cri/io ExecIO.Attach, containerd 2.3.4 in
// kind's node) stops passing the exec stream's stdin on to the process as
// soon as the copy of its stdout ends, and then closes the process's stdin.
// `sh -c 'mkdir -p ... && cat > "$1"'`, which every Cloud SQL copy ran,
// lets the shell (dash, busybox) run cat in its own place with the file
// for its stdout: nothing holds the exec's stdout, its copy ends at once,
// and whatever of stdin containerd had not yet passed on is lost, so a file
// arrived empty or short with exit status 0 (in kind: 14 of 400 100-byte
// files empty, a 1 MiB file cut to 32-98 KiB every time). head reads
// exactly $2 bytes, so the copy ends by itself and does not depend on when
// the end of stdin arrives (#3124); one that ends early is a short file,
// which the size it answers shows. An empty file is made without head,
// which BSD's refuses a count of 0.
const copyInScript = `mkdir -p "$(dirname "$1")" && { [ "$2" = 0 ] || head -c "$2"; } > "$1" && wc -c < "$1"`

// copyIntoContainer writes what remains of r to path in exec's container,
// checks the size the copy answers, and makes a short copy once more: an
// exec's stdin can still end before all of it has arrived (#3124). r is
// read twice at most, from where it stands.
func copyIntoContainer(ctx context.Context, exec containerExec, path string, r io.Reader) error {
	rs, ok := r.(io.ReadSeeker)
	if !ok {
		b, err := io.ReadAll(r)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		rs = bytes.NewReader(b)
	}
	start, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	want := strconv.FormatInt(end-start, 10)
	got := ""
	for range 2 {
		if _, err := rs.Seek(start, io.SeekStart); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		var out bytes.Buffer
		if err := exec(ctx, rs, &out, "sh", "-c", copyInScript, "sh", path, want); err != nil {
			return fmt.Errorf("copy %s into the container: %w", path, err)
		}
		if got = strings.TrimSpace(out.String()); got == want {
			return nil
		}
	}
	return fmt.Errorf("copy %s into the container: twice the copy held %q of its %s bytes", path, got, want)
}
