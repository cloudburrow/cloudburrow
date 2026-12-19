package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// criExec runs argv on this machine the way containerd's CRI exec
// connects a `kubectl exec -i`'s streams (internal/cri/io ExecIO.Attach,
// as redisadmin's criShell, #3237): the stream's stdin reaches the program
// only after lag, as on a loaded node, and stays open (the exec stream
// holds it) until the copy of the program's stdout has ended; then what
// stdin has not yet passed on is dropped and the program's stdin is closed.
// Each exec ends within 10 s. root, when set, stands in for /var/opt/mssql
// in argv.
func criExec(lag time.Duration, root string) containerExec {
	return func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var data []byte
		if stdin != nil {
			var err error
			if data, err = io.ReadAll(stdin); err != nil {
				return err
			}
		}
		if root != "" {
			argv = append([]string(nil), argv...)
			for i, a := range argv {
				argv[i] = strings.ReplaceAll(a, "/var/opt/mssql", root)
			}
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		outR, outW, err := os.Pipe()
		if err != nil {
			return err
		}
		defer outR.Close()
		inR, inW, err := os.Pipe()
		if err != nil {
			outW.Close()
			return err
		}
		cmd.Stdin, cmd.Stdout = inR, outW
		err = cmd.Start()
		outW.Close()
		inR.Close()
		if err != nil {
			inW.Close()
			return err
		}
		outDone := make(chan struct{})
		go func() {
			_, _ = io.Copy(stdout, outR)
			close(outDone)
		}()
		go func() {
			defer inW.Close()
			select {
			case <-outDone: // the output copy ended first: stdin is dropped
				return
			case <-time.After(lag):
			}
			_, _ = inW.Write(data)
			<-outDone
		}()
		err = cmd.Wait()
		<-outDone
		return err
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func sameFile(t *testing.T, file string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("%s holds %d bytes (%v); want the %d copied", filepath.Base(file), len(got), err, len(want))
	}
}

// #3238: every Cloud SQL copy into a server's container ran
// `sh -c 'mkdir -p "$(dirname "$1")" && cat > "$1"'` (or `cat > "$1"`)
// through kubectl exec -i. dash and busybox run that last cat in the
// shell's place, its stdout the file, so nothing held the exec's stdout
// and containerd stopped passing stdin on before the data arrived: the
// file was left empty or short, with exit status 0. copyIntoContainer
// keeps the shell, and its stdout, until head has read the data.
func TestCopyIntoContainerKeepsTheExecsStdoutOpen3238(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	sh := criExec(200*time.Millisecond, "")
	for i, data := range [][]byte{nil, randomBytes(t, 103), randomBytes(t, 1_200_000)} {
		file := filepath.Join(dir, "sub", string(rune('a'+i)), "file")
		if err := copyIntoContainer(ctx, sh, file, bytes.NewReader(data)); err != nil {
			t.Fatalf("copy of %d bytes: %v", len(data), err)
		}
		sameFile(t, file, data)
	}

	// What it replaced. A shell that runs cat in its own place (dash,
	// busybox; `exec` makes every shell do it) leaves the file empty with
	// status 0; one that does not runs cat until the end of stdin, which
	// the exec holds open while the shell holds its stdout: either way the
	// copy does not arrive.
	data := randomBytes(t, 4096)
	for _, old := range []string{`mkdir -p "$(dirname "$1")" && exec cat > "$1"`, `exec cat > "$1"`, `mkdir -p "$(dirname "$1")" && cat > "$1"`} {
		file := filepath.Join(dir, "old")
		_ = os.Remove(file)
		octx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := sh(octx, bytes.NewReader(data), io.Discard, "sh", "-c", old, "sh", file)
		cancel()
		if got, _ := os.ReadFile(file); err == nil && bytes.Equal(got, data) {
			t.Errorf("the old copy %q copied the whole file; criExec does not model containerd", old)
		}
	}
}

// TestCopyIntoContainerChecksTheSize: the copy's own answer is the size
// checked; a short copy is made once more, from the start of what was
// to be copied, whatever kind of reader holds it.
func TestCopyIntoContainerChecksTheSize(t *testing.T) {
	data := []byte("BAK|2|db|payload")
	f, err := os.CreateTemp(t.TempDir(), "bak")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append([]byte("skip"), data...)); err != nil {
		t.Fatal(err)
	}
	readers := map[string]func() io.Reader{
		"bytes": func() io.Reader { return bytes.NewReader(data) },
		"file": func() io.Reader {
			if _, err := f.Seek(4, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			return f
		},
		"stream": func() io.Reader { return io.MultiReader(bytes.NewReader(data)) },
	}
	for name, reader := range readers {
		for _, tc := range []struct {
			answers []string
			fail    error
			err     string
		}{
			{answers: []string{"16\n"}},
			{answers: []string{"      16\n"}}, // BSD wc pads
			{answers: []string{"0\n", "16\n"}},
			{answers: []string{"0\n", "4\n"}, err: `twice the copy held "4" of its 16 bytes`},
			{answers: []string{"", ""}, err: `twice the copy held "" of its 16 bytes`},
			{answers: []string{""}, fail: errors.New("exit status 1"), err: "exit status 1"},
		} {
			n := 0
			sh := func(_ context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
				got, _ := io.ReadAll(stdin)
				want := []string{"sh", "-c", copyInScript, "sh", "/var/opt/mssql/x.bak", "16"}
				if strings.Join(argv, "\x00") != strings.Join(want, "\x00") || !bytes.Equal(got, data) {
					t.Fatalf("%s: copy ran %q with %q; want %q with the data", name, argv, got, want)
				}
				n++
				_, _ = io.WriteString(stdout, tc.answers[n-1])
				return tc.fail
			}
			err := writeServerFile(context.Background(), sh, "/var/opt/mssql/x.bak", reader())
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%s: answers %q: = %v; want %q", name, tc.answers, err, tc.err)
			}
			if n != len(tc.answers) {
				t.Errorf("%s: answers %q: %d copies made", name, tc.answers, n)
			}
		}
	}
}

// TestCloudSQLCopiesKeepTheExecsStdoutOpen3238 copies through each Cloud
// SQL site that wrote a file from an exec's stdin, under criExec: a SQL
// Server .bak file (WriteServerFile), a physical backup's files (both the
// replica's upload and the ephemeral restore), a MySQL CSV import, and a
// shipped log file pushed back for a recovery (pushFile). Each ran `cat >`
// and so lost its data here, as in kind.
func TestCloudSQLCopiesKeepTheExecsStdoutOpen3238(t *testing.T) {
	ctx := context.Background()
	lag := 200 * time.Millisecond

	t.Run("sqlserver", func(t *testing.T) {
		root := t.TempDir()
		data := randomBytes(t, 300_000)
		if err := writeServerFile(ctx, criExec(lag, root), "/var/opt/mssql/data/cloudburrow-import-0.bak", bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		sameFile(t, filepath.Join(root, "data", "cloudburrow-import-0.bak"), data)
	})

	t.Run("physical", func(t *testing.T) {
		dir := t.TempDir()
		files := map[string][]byte{"ibdata1": randomBytes(t, 200_000), "db/t.ibd": randomBytes(t, 97), "xtrabackup_checkpoints": []byte("backup_type = full-backuped\n")}
		b := sqladmin.PhysicalBackup{Files: []string{"ibdata1", "db/t.ibd", "../xtrabackup_checkpoints"}, Read: func(_ context.Context, f string) ([]byte, error) {
			return files[strings.TrimPrefix(f, "../")], nil
		}}
		if err := copyPhysicalFiles(ctx, criExec(lag, ""), dir, b); err != nil {
			t.Fatal(err)
		}
		for f, data := range files {
			sameFile(t, filepath.Join(dir, f), data)
		}
	})

	t.Run("csv", func(t *testing.T) {
		dir := t.TempDir()
		csv := bytes.Repeat([]byte("1,\"a\",2026-12-18\n"), 5000)
		sh := criExec(lag, "")
		var loaded []byte
		d := &sqlDumper{exec: func(string) containerExec {
			return func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
				script := argv[len(argv)-1]
				if len(argv) > 2 {
					script = argv[2]
				}
				switch {
				case strings.Contains(script, "secure_file_priv"):
					_, err := io.WriteString(stdout, dir+"/\n")
					return err
				case strings.Contains(script, "LOAD DATA INFILE"):
					i := strings.Index(script, dir)
					file := script[i : i+strings.Index(script[i:], "'")]
					var err error
					loaded, err = os.ReadFile(file)
					return err
				case strings.Contains(script, "mysql"):
					return errors.New("unexpected: " + script)
				}
				return sh(ctx, stdin, stdout, argv...)
			}
		}}
		if err := (sqlTransferer{d}).ImportCSV(ctx, sqladmin.DumpTarget{Instance: "i", MySQL: true, Created: true}, "db", "t", nil, sqladmin.CSVOptions{}, "", bytes.NewReader(csv)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(loaded, csv) {
			t.Errorf("LOAD DATA read %d bytes; want the %d imported", len(loaded), len(csv))
		}
	})

	t.Run("logstore", func(t *testing.T) {
		host, dir := t.TempDir(), t.TempDir()
		raw := randomBytes(t, 150_000)
		var z bytes.Buffer
		zw := gzip.NewWriter(&z)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		if n := base64.StdEncoding.EncodedLen(z.Len()); n < 2*pushChunk {
			t.Fatalf("the file's base64 is %d bytes: fewer than two chunks of %d", n, pushChunk)
		}
		if err := os.WriteFile(filepath.Join(host, "000000010000000000000003"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		sh := criExec(lag, "")
		d := &sqlDumper{exec: func(string) containerExec {
			return func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
				if !strings.Contains(argv[2], "base64 -d") {
					return sh(ctx, stdin, stdout, argv...)
				}
				// The last step, which BSD base64 cannot run: decode
				// what the chunks made, as it does.
				b64 := filepath.Join(argv[4], "."+argv[5]+".b64")
				text, err := os.ReadFile(b64)
				if err != nil {
					return err
				}
				zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(text)))
				if err != nil {
					return err
				}
				out, err := io.ReadAll(zr)
				if err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(argv[4], argv[5]), out, 0o644); err != nil {
					return err
				}
				_, err = fmt.Fprintln(stdout, len(out))
				return errors.Join(err, os.Remove(b64))
			}
		}}
		if err := d.pushFile(ctx, sqladmin.DumpTarget{}, filepath.Join(host, "000000010000000000000003"), dir, "000000010000000000000003"); err != nil {
			t.Fatal(err)
		}
		sameFile(t, filepath.Join(dir, "000000010000000000000003"), raw)
	})
}
