package statefmt

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileName is the record's name in the state directory.
const FileName = "state-format.json"

const (
	// Legacy is the format of a directory written before the record
	// existed: by v0.15.0 and every release before it.
	Legacy = 0
	// Current is the format this build writes.
	Current = 1
	// Oldest is the oldest format this build migrates. v0.14.0's and
	// v0.15.0's directories are Legacy, and test/upgrade brings both up.
	Oldest = Legacy
)

// LegacyReleases names the releases that wrote Legacy, for messages.
const LegacyReleases = "v0.15.0 or earlier"

// Record is what state-format.json holds.
type Record struct {
	// Format is the directory's format.
	Format int `json:"format"`
	// WrittenBy is the release that last brought the directory up.
	WrittenBy string `json:"writtenBy"`
	// Updated is when it did.
	Updated time.Time `json:"updated"`
	// Migrations are the steps that brought the directory to Format,
	// oldest first; empty for a directory created in Format.
	Migrations []Migration `json:"migrations,omitempty"`
}

// Migration is one step a release applied.
type Migration struct {
	From int       `json:"from"`
	To   int       `json:"to"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

// Step migrates a directory from one format to the next.
type Step struct {
	// From is the format it reads; it writes From+1.
	From int
	// What says what it changes, for `up`'s output.
	What string
	// Apply changes the directory. It must be safe to run again over a
	// directory it already changed: the record is written only after it
	// returns, so an interrupted step runs again.
	Apply func(dir string) error
}

// steps are this build's migrations. Legacy to 1 changes no file: v0.14.0
// and v0.15.0 wrote what this release reads, and the migrations of the
// layouts before them run in the components that own them (Cloud Storage's
// volume, #1606; PostgreSQL's passwords, #2208). It only records the format.
var steps = []Step{
	{From: Legacy, What: "record the state format; the layout is read as it is", Apply: func(string) error { return nil }},
}

// rules are the formats and steps a check works with: this build's, or a
// test's.
type rules struct {
	current, oldest int
	steps           []Step
}

var build = rules{current: Current, oldest: Oldest, steps: steps}

// Plan is what a check found, and what Apply will do.
type Plan struct {
	// Dir is the state directory.
	Dir string
	// Found is the record found; nil for a directory without one.
	Found *Record
	// From is the directory's format: Found's, Legacy for a directory with
	// state but no record, or the current format for a new one.
	From int
	// Fresh is true for a directory that holds no state yet.
	Fresh bool
	// Steps are the migrations Apply runs, in order.
	Steps []Step

	current int
}

// Migrating reports whether Apply will run any step.
func (p Plan) Migrating() bool { return len(p.Steps) > 0 }

// NewerError refuses a directory a newer release wrote.
type NewerError struct {
	Dir       string
	Format    int
	WrittenBy string
	// Reads is the newest format this build reads.
	Reads   int
	Version string
}

func (e *NewerError) Error() string {
	by := e.WrittenBy
	if by == "" {
		by = "a newer CloudBurrow"
	}
	return fmt.Sprintf("the state directory %s was written by CloudBurrow %s in state format %d, "+
		"and this CloudBurrow (%s) reads state format %d at most: downgrading is not supported. "+
		"Run CloudBurrow %s or newer with this state, or bring up another instance "+
		"(another --name or --state-dir), which leaves this one as it is",
		e.Dir, by, e.Format, e.Version, e.Reads, by)
}

// TooOldError refuses a directory older than any this build migrates.
type TooOldError struct {
	Dir       string
	Format    int
	WrittenBy string
	Oldest    int
	Version   string
}

func (e *TooOldError) Error() string {
	by := e.WrittenBy
	if by == "" {
		by = LegacyReleases
	}
	return fmt.Sprintf("the state directory %s is in state format %d, written by CloudBurrow %s, "+
		"and this CloudBurrow (%s) migrates state format %d and newer only. "+
		"Bring it up once with a release in between, which migrates it, then with this one; "+
		"or save it with that release's `cloudburrow state save` and load it into a new instance",
		e.Dir, e.Format, by, e.Version, e.Oldest)
}

// ErrUnreadable wraps a record that cannot be read.
var ErrUnreadable = errors.New("unreadable state format record")

// Check reads dir's record and plans what `up` must do, changing nothing.
// It refuses a newer format, one too old to migrate, and a record it
// cannot read.
func Check(dir, version string) (Plan, error) { return build.check(dir, version) }

func (r rules) check(dir, version string) (Plan, error) {
	p := Plan{Dir: dir, current: r.current}
	rec, err := Read(dir)
	switch {
	case err != nil:
		return Plan{}, err
	case rec != nil:
		p.Found, p.From = rec, rec.Format
	default:
		fresh, err := holdsNoState(dir)
		if err != nil {
			return Plan{}, err
		}
		if fresh {
			p.Fresh, p.From = true, r.current
			return p, nil
		}
		p.From = Legacy
	}
	writtenBy := ""
	if p.Found != nil {
		writtenBy = p.Found.WrittenBy
	}
	if p.From > r.current {
		return Plan{}, &NewerError{Dir: dir, Format: p.From, WrittenBy: writtenBy, Reads: r.current, Version: version}
	}
	if p.From < r.oldest {
		return Plan{}, &TooOldError{Dir: dir, Format: p.From, WrittenBy: writtenBy, Oldest: r.oldest, Version: version}
	}
	for f := p.From; f < r.current; f++ {
		s, ok := r.step(f)
		if !ok {
			// A build whose steps skip a format is a bug in it; refuse
			// rather than record a format it did not reach.
			return Plan{}, fmt.Errorf("this CloudBurrow (%s) has no migration from state format %d of %s", version, f, dir)
		}
		p.Steps = append(p.Steps, s)
	}
	return p, nil
}

func (r rules) step(from int) (Step, bool) {
	for _, s := range r.steps {
		if s.From == from {
			return s, true
		}
	}
	return Step{}, false
}

// Apply runs the plan's steps, rewriting the record after each, and leaves
// the record naming version as the last to bring the directory up. A
// directory already in the current format has only its record refreshed.
func (p Plan) Apply(version string, now time.Time) (Record, error) {
	rec := Record{Format: p.From}
	if p.Found != nil {
		rec = *p.Found
		rec.Migrations = append([]Migration(nil), p.Found.Migrations...)
	}
	if p.Fresh {
		rec = Record{Format: p.current}
	}
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return Record{}, err
	}
	for _, s := range p.Steps {
		if s.From != rec.Format {
			return Record{}, fmt.Errorf("state format migration from %d applied to a directory in format %d", s.From, rec.Format)
		}
		if err := s.Apply(p.Dir); err != nil {
			return Record{}, fmt.Errorf("migrate the state directory %s from state format %d to %d (%s): %w",
				p.Dir, s.From, s.From+1, s.What, err)
		}
		rec.Format = s.From + 1
		rec.Migrations = append(rec.Migrations, Migration{From: s.From, To: s.From + 1, By: version, At: now.UTC()})
		rec.WrittenBy, rec.Updated = version, now.UTC()
		if err := Write(p.Dir, rec); err != nil {
			return Record{}, err
		}
	}
	rec.WrittenBy, rec.Updated = version, now.UTC()
	if err := Write(p.Dir, rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Read returns dir's record, or nil when it has none.
func Read(dir string) (*Record, error) {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w %s: %v", ErrUnreadable, filepath.Join(dir, FileName), err)
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("%w %s: %v; it records which CloudBurrow wrote this state, so `up` will not guess at it: "+
			"restore it from a backup, or bring the instance up with the release that wrote it", ErrUnreadable, filepath.Join(dir, FileName), err)
	}
	if rec.Format < 0 {
		return nil, fmt.Errorf("%w %s: format %d", ErrUnreadable, filepath.Join(dir, FileName), rec.Format)
	}
	return &rec, nil
}

// Write replaces dir's record, whole: written to a temporary file in dir
// and renamed over it.
func Write(dir string, rec Record) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+FileName+"-*")
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", filepath.Join(dir, FileName), err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, FileName)); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", filepath.Join(dir, FileName), err)
	}
	return nil
}

// notState are the files a directory may hold before any state is in it:
// what `up --detach` creates before its background `up` starts (the log),
// and what a run leaves that holds nothing of the instance's (its runtime
// file and admin token, removed when it stops). A temporary record of ours
// is not state either.
var notState = map[string]bool{"up.log": true, "up.json": true, "admin-token": true}

// holdsNoState reports whether dir is missing, or holds nothing but
// notState.
func holdsNoState(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the state directory %s: %w", dir, err)
	}
	for _, e := range entries {
		n := e.Name()
		if notState[n] || strings.HasPrefix(n, "."+FileName+"-") {
			continue
		}
		return false, nil
	}
	return true, nil
}
