package statefmt

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A directory v0.14.0 or v0.15.0 left: the host-side stores and the
// credentials, and no record.
func legacyDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "inst")
	write(t, dir, "kubeconfig", "apiVersion: v1\n")
	write(t, filepath.Join(dir, "tasks"), "metadata.json", "{}")
	write(t, dir, "up.log", "older log\n")
	return dir
}

func TestALegacyDirectoryIsMigratedToTheCurrentFormat(t *testing.T) {
	dir := legacyDir(t)
	p, err := Check(dir, "v0.16.0")
	if err != nil {
		t.Fatal(err)
	}
	if p.Fresh || p.Found != nil || p.From != Legacy || !p.Migrating() || len(p.Steps) != Current-Legacy {
		t.Fatalf("plan for a legacy directory: %+v", p)
	}
	rec, err := p.Apply("v0.16.0", now)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Format != Current || rec.WrittenBy != "v0.16.0" || !rec.Updated.Equal(now) {
		t.Errorf("record after the migration: %+v", rec)
	}
	if len(rec.Migrations) != 1 || rec.Migrations[0] != (Migration{From: Legacy, To: 1, By: "v0.16.0", At: now}) {
		t.Errorf("migrations recorded: %+v", rec.Migrations)
	}
	got, err := Read(dir)
	if err != nil || got == nil || got.Format != Current || len(got.Migrations) != 1 {
		t.Fatalf("the record on disk: %+v, %v", got, err)
	}
	// The state itself is untouched.
	if b, err := os.ReadFile(filepath.Join(dir, "tasks", "metadata.json")); err != nil || string(b) != "{}" {
		t.Errorf("tasks store after the migration: %q, %v", b, err)
	}
	// The next up has nothing to migrate.
	p, err = Check(dir, "v0.16.1")
	if err != nil || p.Migrating() || p.From != Current || p.Found == nil {
		t.Fatalf("second check: %+v, %v", p, err)
	}
	rec, err = p.Apply("v0.16.1", now.Add(time.Hour))
	if err != nil || rec.WrittenBy != "v0.16.1" || len(rec.Migrations) != 1 {
		t.Errorf("refresh: %+v, %v", rec, err)
	}
}

func TestANewDirectoryIsRecordedInTheCurrentFormat(t *testing.T) {
	for name, setup := range map[string]func(dir string){
		"missing": func(string) {},
		"empty":   func(dir string) { _ = os.MkdirAll(dir, 0o700) },
		// up --detach opens the log before its background up starts.
		"log only": func(dir string) { write(t, dir, "up.log", "") },
		"runtime files": func(dir string) {
			write(t, dir, "up.log", "")
			write(t, dir, "up.json", "{}")
			write(t, dir, "admin-token", "x")
			write(t, dir, "."+FileName+"-123", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "inst")
			setup(dir)
			p, err := Check(dir, "v0.16.0")
			if err != nil {
				t.Fatal(err)
			}
			if !p.Fresh || p.Migrating() || p.From != Current {
				t.Fatalf("plan: %+v", p)
			}
			rec, err := p.Apply("v0.16.0", now)
			if err != nil || rec.Format != Current || len(rec.Migrations) != 0 || rec.WrittenBy != "v0.16.0" {
				t.Fatalf("record: %+v, %v", rec, err)
			}
			fi, err := os.Stat(filepath.Join(dir, FileName))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("record mode %v, want 0600", fi.Mode().Perm())
			}
		})
	}
}

func TestANewerFormatIsRefused(t *testing.T) {
	dir := legacyDir(t)
	if err := Write(dir, Record{Format: Current + 1, WrittenBy: "v1.3.0", Updated: now}); err != nil {
		t.Fatal(err)
	}
	_, err := Check(dir, "v1.0.0")
	var newer *NewerError
	if !errors.As(err, &newer) {
		t.Fatalf("Check of a newer format: %v, want a NewerError", err)
	}
	if newer.Format != Current+1 || newer.Reads != Current || newer.WrittenBy != "v1.3.0" {
		t.Errorf("NewerError: %+v", newer)
	}
	msg := err.Error()
	for _, want := range []string{dir, "v1.3.0", "v1.0.0", "downgrading is not supported", "another --name or --state-dir"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not say %q", msg, want)
		}
	}
	// Nothing changed.
	rec, err := Read(dir)
	if err != nil || rec.Format != Current+1 || rec.WrittenBy != "v1.3.0" {
		t.Errorf("the record after a refusal: %+v, %v", rec, err)
	}
}

func TestAFormatTooOldToMigrateIsRefused(t *testing.T) {
	r := rules{current: 3, oldest: 2, steps: []Step{{From: 2, Apply: func(string) error { return nil }}}}
	dir := legacyDir(t)
	_, err := r.check(dir, "v2.0.0")
	var old *TooOldError
	if !errors.As(err, &old) {
		t.Fatalf("legacy directory under a build migrating format 2 and newer: %v", err)
	}
	if old.Format != Legacy || old.Oldest != 2 || !strings.Contains(err.Error(), LegacyReleases) ||
		!strings.Contains(err.Error(), "state save") {
		t.Errorf("TooOldError: %v", err)
	}
	if err := Write(dir, Record{Format: 1, WrittenBy: "v1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.check(dir, "v2.0.0"); !errors.As(err, &old) || !strings.Contains(err.Error(), "v1.0.0") {
		t.Errorf("format 1 under a build migrating format 2 and newer: %v", err)
	}
}

func TestStepsRunInOrderAndAnInterruptedMigrationResumes(t *testing.T) {
	var ran []int
	fail := true
	r := rules{current: 3, oldest: 0, steps: []Step{
		{From: 1, What: "second", Apply: func(dir string) error {
			ran = append(ran, 1)
			if fail {
				return errors.New("disk full")
			}
			return nil
		}},
		{From: 0, What: "first", Apply: func(string) error { ran = append(ran, 0); return nil }},
		{From: 2, What: "third", Apply: func(string) error { ran = append(ran, 2); return nil }},
	}}
	dir := legacyDir(t)
	p, err := r.check(dir, "v3")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 3 || p.Steps[0].What != "first" || p.Steps[2].What != "third" {
		t.Fatalf("steps planned: %+v", p.Steps)
	}
	_, err = p.Apply("v3", now)
	if err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "from state format 1 to 2") {
		t.Fatalf("a failing step: %v", err)
	}
	// The first step is recorded; the failed one is not.
	rec, err := Read(dir)
	if err != nil || rec == nil || rec.Format != 1 || len(rec.Migrations) != 1 {
		t.Fatalf("record after the failure: %+v, %v", rec, err)
	}
	fail = false
	p, err = r.check(dir, "v3")
	if err != nil || len(p.Steps) != 2 || p.From != 1 {
		t.Fatalf("plan after the failure: %+v, %v", p, err)
	}
	got, err := p.Apply("v3", now)
	if err != nil || got.Format != 3 || len(got.Migrations) != 3 {
		t.Fatalf("resumed migration: %+v, %v", got, err)
	}
	if want := []int{0, 1, 1, 2}; len(ran) != len(want) || ran[0] != 0 || ran[1] != 1 || ran[2] != 1 || ran[3] != 2 {
		t.Errorf("steps ran %v, want %v", ran, want)
	}
}

func TestAMissingStepIsRefused(t *testing.T) {
	r := rules{current: 2, oldest: 0, steps: []Step{{From: 0, Apply: func(string) error { return nil }}}}
	if _, err := r.check(legacyDir(t), "v2"); err == nil || !strings.Contains(err.Error(), "no migration from state format 1") {
		t.Errorf("a build with no step from format 1: %v", err)
	}
}

func TestAnUnreadableRecordIsRefused(t *testing.T) {
	for name, body := range map[string]string{"not JSON": "{", "negative": `{"format": -1}`} {
		t.Run(name, func(t *testing.T) {
			dir := legacyDir(t)
			write(t, dir, FileName, body)
			if _, err := Check(dir, "v0.16.0"); !errors.Is(err, ErrUnreadable) {
				t.Errorf("Check: %v, want ErrUnreadable", err)
			}
		})
	}
}

// This build's own steps reach Current from every format it claims to
// migrate, each from the one before.
func TestThisBuildMigratesEveryFormatFromOldest(t *testing.T) {
	if Oldest > Current || Oldest < Legacy {
		t.Fatalf("Oldest %d, Current %d", Oldest, Current)
	}
	for f := Oldest; f < Current; f++ {
		if _, ok := build.step(f); !ok {
			t.Errorf("no step from format %d", f)
		}
	}
	seen := map[int]bool{}
	for _, s := range steps {
		if seen[s.From] {
			t.Errorf("two steps from format %d", s.From)
		}
		seen[s.From] = true
		if s.Apply == nil || s.What == "" {
			t.Errorf("step from %d has no Apply or What", s.From)
		}
		if s.From >= Current {
			t.Errorf("a step from format %d, at or past Current %d", s.From, Current)
		}
	}
}
