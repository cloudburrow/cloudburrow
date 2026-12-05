package main

import (
	"errors"
	"testing"
)

// TestCopyVerdict2494: a disk copy ends as soon as its pod fails or its
// source claim goes before the pod could mount it (a vault force-deleted
// during a restore), instead of waiting out the 10-minute timeout; a
// source deleted under a Running copy is kept until the copy ends.
func TestCopyVerdict2494(t *testing.T) {
	const ts = "2026-12-03T21:00:00Z"
	for _, c := range []struct {
		name, out string
		done      bool
		err       bool
		gone      bool
	}{
		{"pending, source live", "Pod|Pending|\nPersistentVolumeClaim|Bound|\n", false, false, false},
		{"running, source live", "Pod|Running|\nPersistentVolumeClaim|Bound|\n", false, false, false},
		{"succeeded", "Pod|Succeeded|\nPersistentVolumeClaim|Bound|\n", true, false, false},
		{"succeeded, source deleted after", "Pod|Succeeded|\n", true, false, false},
		{"failed", "Pod|Failed|\nPersistentVolumeClaim|Bound|\n", false, true, false},
		{"pod gone", "PersistentVolumeClaim|Bound|\n", false, true, false},
		{"pending, source gone", "Pod|Pending|\n", false, true, true},
		{"pending, source terminating", "Pod|Pending|\nPersistentVolumeClaim|Bound|" + ts + "\n", false, true, true},
		{"running, source terminating", "Pod|Running|\nPersistentVolumeClaim|Bound|" + ts + "\n", false, false, false},
	} {
		done, err := copyVerdict(c.out)
		if done != c.done || (err != nil) != c.err || errors.Is(err, errCopySourceGone) != c.gone {
			t.Errorf("%s: done %v, err %v; want done %v, err %v (source gone %v)", c.name, done, err, c.done, c.err, c.gone)
		}
	}
}
