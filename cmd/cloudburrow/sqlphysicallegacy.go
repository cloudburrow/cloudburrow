package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// A physical backup of a MySQL 5.6 or 5.7 server (#2667), which has no
// clone plugin: Percona XtraBackup 2.4 (components.XtraBackupBackupImage,
// the image the physical external sync of a MYSQL_5_7 replica runs, #1524,
// linux/amd64 only, as the servers' own images are) takes it, in an
// ephemeral container added to the server's pod with the server's volume
// mounted where the server has it (/var/lib/mysql), so the paths the
// server reports hold. XtraBackup connects over the pod's loopback as
// CloudBurrow's administrative account, copies the data directory while
// the server runs into a folder beside it on the volume, and prepares the
// copy (applies its redo log), which is then a data directory the same
// server version starts on. The server's own container then tars it to
// stdout, into the backup's physical.tar, and removes it, as MySQL 8.0's
// clone is (sqlphysicalbackup.go): XtraBackup 2.4's image has no tar
// (measured 2026-12-13: "tar: command not found"). It is restored the
// same way as the clone: by a swap of the
// target's data directory (sqlphysicalswap.go) or, where no swap is made,
// started as a scratch server (mysqlPhysicalStart, in 5.6's and 5.7's
// options and statements).
//
// The container waits for its done file, which the backup leaves however
// it ends, so it stops instead of idling in the pod; a pod keeps its
// ended ephemeral containers until it goes.

const (
	// legacyPhysicalWork is where the copy is taken and prepared: beside
	// the data directory on the server's volume, as a clone is.
	legacyPhysicalWork = mysqlPhysicalClone
	// legacyPhysicalDone ends the ephemeral container.
	legacyPhysicalDone = "/tmp/cloudsql-physical-done"
)

// legacyPhysicalIdle is the ephemeral container's command: it waits, at
// most two hours, for legacyPhysicalDone.
var legacyPhysicalIdle = []string{"sh", "-c", `i=0; while [ ! -e ` + legacyPhysicalDone + ` ] && [ $i -lt 7200 ]; do sleep 1; i=$((i+1)); done`}

// legacyPhysicalBackup takes and prepares the copy in legacyPhysicalWork,
// which it removes if it fails; $1 and $2 are the account and its
// password.
const legacyPhysicalBackup = `set -euo pipefail
B=` + legacyPhysicalWork + `
trap 'rc=$?; [ $rc = 0 ] || rm -rf "$B"; touch ` + legacyPhysicalDone + `' EXIT
rm -rf "$B"; mkdir -p "$B"
xtrabackup --backup --datadir=/var/lib/mysql/data --target-dir="$B" \
  --host=127.0.0.1 --port=3306 --user="$1" --password="$2" 2>&1
xtrabackup --prepare --target-dir="$B" 2>&1
[ -d "$B/mysql" ] || { echo "the prepared copy has no mysql schema" >&2; exit 1; }
`

// legacyPhysicalTar, in the server's container, tars the prepared copy
// to stdout and removes it.
const legacyPhysicalTar = `set -e
B=` + legacyPhysicalWork + `
trap 'rm -rf "$B"' EXIT
[ -d "$B/mysql" ] || { echo "no prepared copy" >&2; exit 1; }
tar -C "$B" -cf - .`

// legacyPhysical is whether t's server is MySQL 5.6 or 5.7's.
func legacyPhysical(t sqladmin.DumpTarget) bool {
	return t.MySQL && sqladmin.IsLegacyMySQL(t.Version)
}

// legacyPhysicalUnsupported is why t's MySQL 5.6 or 5.7 server cannot be
// backed up physically, or "".
func legacyPhysicalUnsupported(t sqladmin.DumpTarget) string {
	switch {
	case components.XtraBackupBackupImage(t.Version) == "":
		return "there is no Percona XtraBackup image for " + t.Version
	case !t.Created:
		return "a MySQL " + t.Version + " server runs only as a created instance's"
	}
	return ""
}

// serverDeployment is the Deployment of t's server that its Service
// selects: a high-availability instance's primary, whichever node it is.
func (d *sqlDumper) serverDeployment(ctx context.Context, t sqladmin.DumpTarget) string {
	deploy := d.deployment(t)
	if app, err := d.installer().Kubectl(ctx, "-n", d.cfg.Cluster.Namespace, "get", "service", deploy, "-o",
		"jsonpath={.spec.selector.app}"); err == nil && strings.TrimSpace(app) != "" {
		return strings.TrimSpace(app)
	}
	return deploy
}

// legacyPhysicalDump writes the prepared copy of t's MySQL 5.6 or 5.7
// server's data directory, as a tar, to w.
func (d *sqlDumper) legacyPhysicalDump(ctx context.Context, t sqladmin.DumpTarget, w io.Writer) error {
	if why := legacyPhysicalUnsupported(t); why != "" {
		return fmt.Errorf("%s", why)
	}
	p := &sqlProvisioner{cfg: d.cfg, inst: d.installer()}
	deploy := d.serverDeployment(ctx, t)
	pod, _, err := p.podOf(ctx, deploy, "data")
	if err != nil {
		return err
	}
	name := fmt.Sprintf("xtrabackup-backup-%d", time.Now().UnixNano())
	if err := p.addDebugContainerOf(ctx, pod, debugContainer{name: name, image: components.XtraBackupBackupImage(t.Version),
		mount: mysqlVolume, command: legacyPhysicalIdle}); err != nil {
		return err
	}
	defer func() {
		_ = p.execContainer(context.WithoutCancel(ctx), pod, name, nil, io.Discard, "touch", legacyPhysicalDone)
	}()
	var out bytes.Buffer
	if err := p.execContainer(ctx, pod, name, nil, &out, "bash", "-c", legacyPhysicalBackup, "bash",
		sqladmin.MySQLAdminUser, postgresAdminPassword(d.cfg)); err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(tail(out.String(), 2000)))
	}
	return nodeExec(d.cfg, deploy)(ctx, nil, w, "sh", "-c", legacyPhysicalTar)
}
