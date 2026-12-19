package redisadmin

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// criShell runs each program on this machine the way containerd's CRI exec
// connects an exec's streams (internal/cri/io ExecIO.Attach): the stream's
// stdin reaches the program only after lag, the copy to it lagging behind
// as it does on a loaded node, and once the copy of the program's stdout has
// ended (every holder of the stdout pipe closed it), what stdin has not yet
// passed on is dropped and the program's stdin is closed (StdinOnce). Before
// that, stdin stays open, as the exec stream holds it (#3237).
type criShell struct{ lag time.Duration }

func (s criShell) Exec(ctx context.Context, _ string, stdin []byte, argv ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer outR.Close()
	inR, inW, err := os.Pipe()
	if err != nil {
		outW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout = inR, outW
	err = cmd.Start()
	outW.Close()
	inR.Close()
	if err != nil {
		inW.Close()
		return nil, err
	}
	var out bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&out, outR)
		close(outDone)
	}()
	go func() {
		defer inW.Close()
		select {
		case <-outDone: // the output copy ended first: stdin is dropped
			return
		case <-time.After(s.lag):
		}
		_, _ = inW.Write(stdin)
		<-outDone
	}()
	err = cmd.Wait()
	<-outDone
	return out.Bytes(), err
}

// #3237: main run 50403128836 copied a 103 byte and a 93 byte RDB file into
// a server's pod and both arrived empty, twice each, though the exec's
// stdin was held open (#3124). The copy ran `sh -c "head -c N > file"`, in
// which head takes the shell's place with the file for its stdout: nothing
// held the exec's stdout, so containerd stopped passing stdin on before any
// of it arrived. copyCommand keeps the shell, and its stdout, until head has
// read the data, and so copies the whole file however late stdin arrives.
func TestCopyKeepsTheExecsStdoutOpen3237(t *testing.T) {
	shortLoadTimeout(t, 10*time.Second)
	dir := t.TempDir()
	ctx := context.Background()
	sh := criShell{lag: 200 * time.Millisecond}
	for _, data := range [][]byte{bytes.Repeat([]byte("R"), 103), bytes.Repeat([]byte{0, 1, 2, 0xff}, 300_000)} {
		file := filepath.Join(dir, "cloudburrow-import.rdb")
		if err := copyWhole(ctx, sh, "s", file, data); err != nil {
			t.Fatalf("copyWhole of %d bytes: %v", len(data), err)
		}
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, data) {
			t.Errorf("the file holds %d bytes, %v; want the %d copied", len(got), err, len(data))
		}
	}

	// What it replaced: the copy that leaves the exec's stdout to the file
	// reads nothing, ends with status 0, and leaves the file empty, which
	// is what both copies did in main run 50403128836.
	file := filepath.Join(dir, "old")
	if _, err := sh.Exec(ctx, "s", []byte("REDIS0011"), "sh", "-c", "exec head -c 9 > "+file); err != nil {
		t.Fatalf("the old copy: %v", err)
	}
	if got, _ := os.ReadFile(file); len(got) != 0 {
		t.Errorf("the old copy wrote %d bytes; criShell does not drop stdin once stdout ends", len(got))
	}
}

// TestCopyWholeReportsTheSizeTheCopyAnswered: the copy's own answer is
// the size checked, and a copy that answers short is made once more.
func TestCopyWholeReportsTheSizeTheCopyAnswered(t *testing.T) {
	data := []byte("REDIS0011")
	for _, tc := range []struct {
		answers []string
		err     string
	}{
		{[]string{"9\n"}, ""},
		{[]string{"       9\n"}, ""}, // BSD wc pads
		{[]string{"0\n", "9\n"}, ""},
		{[]string{"0\n", "4\n"}, "4 of its 9 bytes arrived"},
		{[]string{"", ""}, " of its 9 bytes arrived"},
	} {
		n := 0
		sh := shellFunc(func(_ context.Context, _ string, stdin []byte, argv ...string) ([]byte, error) {
			if want := "head -c " + strconv.Itoa(len(data)) + " > /f && wc -c < /f"; argv[2] != want || !bytes.Equal(stdin, data) {
				t.Fatalf("copy ran %q with %q; want %q with the data", argv[2], stdin, want)
			}
			n++
			return []byte(tc.answers[n-1]), nil
		})
		err := copyWhole(context.Background(), sh, "s", "/f", data)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("answers %q: copyWhole = %v; want %q", tc.answers, err, tc.err)
		}
		if n != len(tc.answers) {
			t.Errorf("answers %q: %d copies made", tc.answers, n)
		}
	}
}

type shellFunc func(ctx context.Context, server string, stdin []byte, argv ...string) ([]byte, error)

func (f shellFunc) Exec(ctx context.Context, server string, stdin []byte, argv ...string) ([]byte, error) {
	return f(ctx, server, stdin, argv...)
}
