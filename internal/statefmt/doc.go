// Package statefmt versions an instance's state directory (#2624).
//
// The state directory (<state-dir>/<name>) holds what an instance keeps on
// the host: the credentials, the stores of the services that run in the
// CLI, the kubeconfig. Until v0.15.0 nothing in it said which release wrote
// it, so a newer release could only assume it could read it, and an older
// one could not tell that it could not.
//
// Now the directory carries state-format.json, which records the format of
// its layout and the release that last brought it up. `up` checks it before
// anything is created:
//
//   - no record, in a directory that holds state, is the format every
//     release up to v0.15.0 wrote (Legacy), and is migrated;
//   - an older format is migrated, one step at a time, the record being
//     rewritten after each step, so an interrupted migration resumes where
//     it stopped;
//   - a format older than the oldest one this build migrates is refused,
//     naming the release to upgrade through first;
//   - a newer format, written by a newer release, is refused: downgrading is
//     not supported.
//
// The format number changes only when the layout of the directory, or of
// the state the cluster keeps for it, changes in a way an older release
// cannot read. A release that changes it adds a Step from the previous
// format.
package statefmt
