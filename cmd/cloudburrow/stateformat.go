package main

import (
	"fmt"
	"io"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/statefmt"
	"github.com/cloudburrow/cloudburrow/internal/version"
)

// applyStateFormat migrates the state directory as plan says and records
// it in this release's format (#2624), saying what it migrated.
func applyStateFormat(plan statefmt.Plan, stdout io.Writer) error {
	v := version.Get().Version
	if plan.Migrating() {
		from := fmt.Sprintf("state format %d", plan.From)
		if plan.Found == nil {
			from += " (no record: written by CloudBurrow " + statefmt.LegacyReleases + ")"
		} else if plan.Found.WrittenBy != "" {
			from += " (written by CloudBurrow " + plan.Found.WrittenBy + ")"
		}
		fmt.Fprintf(stdout, "state directory %s: migrating from %s to state format %d\n", plan.Dir, from, statefmt.Current)
		for _, s := range plan.Steps {
			fmt.Fprintf(stdout, "  %d -> %d: %s\n", s.From, s.From+1, s.What)
		}
	}
	if _, err := plan.Apply(v, time.Now()); err != nil {
		return err
	}
	return nil
}
