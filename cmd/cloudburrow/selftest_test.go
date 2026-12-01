package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestSelfTestWasm(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"selftest", "wasm"}, &stdout, &stderr); err != nil {
		t.Fatalf("selftest wasm: %v\n%s", err, stderr.String())
	}
	if !strings.HasSuffix(stdout.String(), "selftest wasm: ok\n") {
		t.Errorf("selftest wasm printed:\n%s", stdout.String())
	}
	if err := run([]string{"selftest"}, &stdout, &stderr); !errors.Is(err, errUsage) {
		t.Errorf("selftest with no check: %v, want the usage error", err)
	}
}
