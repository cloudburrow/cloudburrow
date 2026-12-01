package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/ocr"
	"github.com/cloudburrow/cloudburrow/internal/speech"
)

// runSelfTest is `cloudburrow selftest wasm`, a release check left out of
// the usage: it runs every embedded WebAssembly module (rnnoise,
// opencore-amr, whisper.cpp and Tesseract) through wazero's compiler, with
// no instance, model or network. The release runs it on the signed darwin
// binaries, whose hardened runtime kills a process that executes the
// compiler's code unless deploy/macos/cloudburrow.entitlements was applied
// (v0.10.0 died on its first Speech transcription). A failure here is the
// process being killed, so the caller checks the exit status and the
// final "ok" line.
func runSelfTest(args []string, stdout, stderr io.Writer) error {
	if len(args) != 1 || args[0] != "wasm" {
		fmt.Fprintln(stderr, "Usage: cloudburrow selftest wasm")
		return errUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, c := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"speech (rnnoise, opencore-amr, whisper.cpp)", speech.SelfTest},
		{"ocr (Tesseract)", ocr.SelfTest},
	} {
		start := time.Now()
		if err := c.run(ctx); err != nil {
			return fmt.Errorf("selftest wasm: %s: %w", c.name, err)
		}
		fmt.Fprintf(stdout, "%s: ran in %s\n", c.name, time.Since(start).Round(time.Millisecond))
	}
	fmt.Fprintln(stdout, "selftest wasm: ok")
	return nil
}
