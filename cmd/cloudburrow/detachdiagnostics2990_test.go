package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// A failed `up --detach` prints the readiness diagnostics up wrote before
// its error, not only the log's last 40 lines, which held only their end
// (#2990); a block the tail shows anyway is not printed twice, and a log
// without one prints nothing more.
func TestADetachedUpPrintsItsReadinessDiagnostics2990(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name string, lines []string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var long []string
	long = append(long, "ts   starting", "ts   "+components.DiagnosticsBegin+" knative-serving/activator")
	for i := 0; i < 120; i++ {
		long = append(long, fmt.Sprintf("ts   diagnostic line %d", i))
	}
	long = append(long, "ts   "+components.DiagnosticsEnd, "ts   cloudburrow: start knative: component install failed")
	var b strings.Builder
	printDiagnostics(&b, write("long.log", long), 40)
	got := b.String()
	if !strings.Contains(got, "readiness diagnostics from") || !strings.Contains(got, "diagnostic line 0\n") ||
		!strings.Contains(got, "diagnostic line 119\n") || !strings.Contains(got, components.DiagnosticsEnd) ||
		strings.Contains(got, "starting") || strings.Contains(got, "component install failed") {
		t.Errorf("printed:\n%s", got)
	}

	b.Reset()
	short := []string{"ts   " + components.DiagnosticsBegin + " ns", "ts   one", "ts   " + components.DiagnosticsEnd, "ts   failed"}
	printDiagnostics(&b, write("short.log", short), 40)
	if b.Len() != 0 {
		t.Errorf("a block within the tail was printed again:\n%s", b.String())
	}

	b.Reset()
	printDiagnostics(&b, write("none.log", []string{"ts   ready", "ts   failed"}), 40)
	printDiagnostics(&b, filepath.Join(dir, "missing.log"), 40)
	if b.Len() != 0 {
		t.Errorf("printed without a block:\n%s", b.String())
	}

	// Bounded.
	var huge []string
	huge = append(huge, components.DiagnosticsBegin)
	for i := 0; i < 5000; i++ {
		huge = append(huge, "x")
	}
	b.Reset()
	printDiagnostics(&b, write("huge.log", huge), 40)
	if n := strings.Count(b.String(), "\n"); n > maxDiagnosticsLines+3 {
		t.Errorf("printed %d lines", n)
	}
}
