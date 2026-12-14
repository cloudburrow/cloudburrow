package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// slowFetchBackend answers QuerySource only once release is closed, with
// err (or the source's databases), as a source reached through a tunnel
// that is slow to come up does.
type slowFetchBackend struct {
	unreachableDMSBackend
	release chan struct{}
	err     error
}

func (b *slowFetchBackend) QuerySource(ctx context.Context, _ datamigration.Target, _ datamigration.Source, _, _ string) ([][]string, error) {
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if b.err != nil {
		return nil, b.err
	}
	return [][]string{{"shop"}, {"postgres"}}, nil
}

func dmsObjectsSection(t *testing.T, d console.Detail) console.Section {
	t.Helper()
	for _, s := range d.Sections {
		if s.ID == "objects" {
			return s
		}
	}
	t.Fatalf("the job's page has no Databases tab: %+v", d.Sections)
	return console.Section{}
}

// TestConsoleDataMigrationFetchFollowsItsOperation (#2926): Fetch source
// objects longer than the action's first seconds is followed on the job's
// Databases tab, as Google's console follows the operations it starts:
// while it runs the tab says so and reloads itself, and when it fails the
// tab shows the operation's error, which before went only to the
// operation (main run 49234822310's tab stayed empty for 3 minutes, saying
// nothing). A later fetch that lists the databases clears the error.
func TestConsoleDataMigrationFetchFollowsItsOperation(t *testing.T) {
	ctx := context.Background()
	const project = "dms-fetch2926"
	b := &slowFetchBackend{release: make(chan struct{}),
		err: &datamigration.ConnError{Msg: "server closed the connection unexpectedly"}}
	api, err := datamigration.NewServer("", datamigration.Options{Backend: b, CloudSQL: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := &dataMigrationService{api: api}
	profiles, jobs := dmsProfilesProvider{svc: svc}, dmsJobsProvider{svc: svc}
	_, pf := profiles.CreateForm()
	src, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "postgresql", "profileId": "pg-src",
		"host": "10.1.2.3", "port": "5432", "username": "postgres", "password": "pw"}))
	if err != nil {
		t.Fatal(err)
	}
	dst, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"kind": "cloudsql-existing", "profileId": "pg-dst",
		"existingId": "pg1", "existingEngine": "postgresql"}))
	if err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Create(ctx, project, formDefaults(jobs.CreateFormFor(ctx, project), map[string]string{"jobId": "j1",
		"source": src, "destination": dst, "databases": "shop"}))
	if err != nil {
		t.Fatal(err)
	}
	d, err := jobs.Detail(ctx, project, []string{job})
	if err != nil {
		t.Fatal(err)
	}
	if s := dmsObjectsSection(t, d); s.Note != "" || s.Listing.RefreshSeconds != 0 {
		t.Errorf("before any fetch the Databases tab says %q (refresh %d), want nothing", s.Note, s.Listing.RefreshSeconds)
	}

	// The action returns after its first seconds with no error: the
	// fetch is still running.
	if err := jobs.ActAt(ctx, project, []string{job}, "fetchObjects", nil); err != nil {
		t.Fatalf("Fetch source objects: %v", err)
	}
	d, _ = jobs.Detail(ctx, project, []string{job})
	s := dmsObjectsSection(t, d)
	if !strings.HasPrefix(s.Note, "Fetching source objects") || s.Listing.RefreshSeconds == 0 {
		t.Errorf("while the fetch runs the Databases tab says %q (refresh %d), want Fetching source objects and a reload", s.Note, s.Listing.RefreshSeconds)
	}

	close(b.release)
	want := "Fetch source objects failed: the destination could not reach the source: server closed the connection unexpectedly"
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		d, _ = jobs.Detail(ctx, project, []string{job})
		s = dmsObjectsSection(t, d)
		if s.Note == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the fetch failed the Databases tab says %q, want %q", s.Note, want)
		}
	}
	if s.Listing.RefreshSeconds != 0 {
		t.Errorf("a finished fetch still reloads the tab every %d s", s.Listing.RefreshSeconds)
	}

	// A fetch that succeeds lists the databases and clears the error.
	b.err = nil
	if err := jobs.ActAt(ctx, project, []string{job}, "fetchObjects", nil); err != nil {
		t.Fatalf("Fetch source objects again: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		d, _ = jobs.Detail(ctx, project, []string{job})
		s = dmsObjectsSection(t, d)
		if s.Note == "" && s.Listing.Total == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a fetch that succeeded the Databases tab says %q with %d rows, want no note and 2 rows", s.Note, s.Listing.Total)
		}
	}
}

// TestTunnelRetryWaitsOutTheTunnelsFirstSSHSignIn (#2926): a tunnelled
// source's connection that the tunnel closed because its SSH leg failed
// (psql's "server closed the connection unexpectedly") is tried again,
// as a refused one is, while a source with no tunnel, and an
// authentication failure, are tried once.
func TestTunnelRetryWaitsOutTheTunnelsFirstSSHSignIn(t *testing.T) {
	closed := errors.New(`psql: exit status 2: psql: error: connection to server at "dms-tunnel" (10.96.0.9), port 5432 failed: server closed the connection unexpectedly
	This probably means the server terminated abnormally`)
	tries := 0
	err := tunnelRetry(context.Background(), true, func() error {
		tries++
		if tries < 3 {
			return closed
		}
		return nil
	})
	if err != nil || tries != 3 {
		t.Errorf("a tunnelled source closed twice: %v after %d tries, want success on the third", err, tries)
	}
	tries = 0
	if err := tunnelRetry(context.Background(), false, func() error { tries++; return closed }); err == nil || tries != 1 {
		t.Errorf("a source with no tunnel: %v after %d tries, want its error after one", err, tries)
	}
	tries = 0
	auth := errors.New(`psql: error: FATAL:  password authentication failed for user "postgres"`)
	if err := tunnelRetry(context.Background(), true, func() error { tries++; return auth }); err == nil || tries != 1 {
		t.Errorf("an authentication failure: %v after %d tries, want its error after one", err, tries)
	}
}
