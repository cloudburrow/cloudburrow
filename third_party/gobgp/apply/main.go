// Command apply applies unified diffs to a source tree, strictly: every
// hunk's context and removed lines must be found exactly where the hunk
// says, or it fails and changes nothing. The GoBGP image's build
// (cmd/cloudburrow/computebgp.go, gobgpDockerfile) runs it on GoBGP's
// module with CloudBurrow's patches (the *.patch beside this directory),
// as the pinned golang image has no patch(1). Standard library only.
//
//	go run ./apply -dir /gobgp 0001-....patch ...
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	dir := flag.String("dir", ".", "the tree the patches' a/ and b/ paths are relative to")
	flag.Parse()
	for _, p := range flag.Args() {
		raw, err := os.ReadFile(p)
		if err == nil {
			err = applyPatch(*dir, string(raw))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "apply %s: %v\n", p, err)
			os.Exit(1)
		}
		fmt.Printf("applied %s\n", filepath.Base(p))
	}
}

// filePatch is one file's hunks.
type filePatch struct {
	path  string
	hunks []hunk
}

// hunk is one @@ section: where its old lines start (1-based) and its
// lines, each with its ' ', '-' or '+' prefix.
type hunk struct {
	oldStart int
	lines    []string
}

// parsePatch reads a unified diff; text before the first "--- " line (a
// description) is ignored.
func parsePatch(text string) ([]filePatch, error) {
	var out []filePatch
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "--- ") {
			continue
		}
		if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ b/") {
			return nil, fmt.Errorf("line %d: a \"--- \" line without its \"+++ b/\" line", i+1)
		}
		fp := filePatch{path: strings.TrimPrefix(lines[i+1], "+++ b/")}
		i += 2
		for i < len(lines) && strings.HasPrefix(lines[i], "@@ ") {
			start, oldN, newN, err := hunkHeader(lines[i])
			if err != nil {
				return nil, fmt.Errorf("line %d: %v", i+1, err)
			}
			h := hunk{oldStart: start}
			i++
			for oldN > 0 || newN > 0 {
				if i >= len(lines) {
					return nil, errors.New("a hunk ends early")
				}
				l := lines[i]
				if l == "" {
					l = " "
				}
				switch l[0] {
				case ' ':
					oldN--
					newN--
				case '-':
					oldN--
				case '+':
					newN--
				default:
					return nil, fmt.Errorf("line %d: %q is no hunk line", i+1, l)
				}
				if oldN < 0 || newN < 0 {
					return nil, fmt.Errorf("line %d: more lines than the hunk's header counts", i+1)
				}
				h.lines = append(h.lines, l)
				i++
			}
			fp.hunks = append(fp.hunks, h)
		}
		i--
		if len(fp.hunks) == 0 {
			return nil, fmt.Errorf("%s: no hunks", fp.path)
		}
		out = append(out, fp)
	}
	if len(out) == 0 {
		return nil, errors.New("no file in the patch")
	}
	return out, nil
}

// hunkHeader parses "@@ -l,n +l,n @@".
func hunkHeader(l string) (start, oldN, newN int, err error) {
	f := strings.Fields(l)
	if len(f) < 4 || f[0] != "@@" || f[3] != "@@" || !strings.HasPrefix(f[1], "-") || !strings.HasPrefix(f[2], "+") {
		return 0, 0, 0, fmt.Errorf("bad hunk header %q", l)
	}
	rng := func(s string) (int, int, error) {
		a, b, ok := strings.Cut(s, ",")
		n := 1
		if ok {
			v, err := strconv.Atoi(b)
			if err != nil {
				return 0, 0, err
			}
			n = v
		}
		v, err := strconv.Atoi(a)
		return v, n, err
	}
	start, oldN, err = rng(f[1][1:])
	if err != nil {
		return 0, 0, 0, fmt.Errorf("bad hunk header %q", l)
	}
	_, newN, err = rng(f[2][1:])
	if err != nil {
		return 0, 0, 0, fmt.Errorf("bad hunk header %q", l)
	}
	return start, oldN, newN, nil
}

// applyText applies a file's hunks to its content.
func applyText(content string, fp filePatch) (string, error) {
	src := strings.Split(content, "\n")
	var out []string
	next := 0 // the next source line (0-based) not yet copied
	for _, h := range fp.hunks {
		at := h.oldStart - 1
		if h.oldStart == 0 {
			at = 0
		}
		if at < next || at > len(src) {
			return "", fmt.Errorf("%s: a hunk at line %d is out of order or past the end", fp.path, h.oldStart)
		}
		out = append(out, src[next:at]...)
		i := at
		for _, l := range h.lines {
			switch l[0] {
			case ' ', '-':
				if i >= len(src) || src[i] != l[1:] {
					return "", fmt.Errorf("%s: line %d is not %q: the patch does not apply", fp.path, i+1, l[1:])
				}
				if l[0] == ' ' {
					out = append(out, src[i])
				}
				i++
			case '+':
				out = append(out, l[1:])
			}
		}
		next = i
	}
	out = append(out, src[next:]...)
	return strings.Join(out, "\n"), nil
}

// applyPatch applies a patch under dir: every file is checked before any
// is written.
func applyPatch(dir, text string) error {
	fps, err := parsePatch(text)
	if err != nil {
		return err
	}
	results := map[string]string{}
	for _, fp := range fps {
		if strings.Contains(fp.path, "..") || filepath.IsAbs(fp.path) {
			return fmt.Errorf("%s: not a path in the tree", fp.path)
		}
		f := filepath.Join(dir, filepath.FromSlash(fp.path))
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		s, err := applyText(string(raw), fp)
		if err != nil {
			return err
		}
		results[f] = s
	}
	for f, s := range results {
		if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
			return err
		}
	}
	return nil
}
