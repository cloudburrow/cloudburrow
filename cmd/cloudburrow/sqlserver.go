package main

// Cloud SQL for SQL Server's servers (#1916, internal/service/sqladmin's
// sqlserver.go): Microsoft's linux/amd64-only image, served where the
// node runs linux/amd64 binaries (sqllegacy.go), and started with
// ACCEPT_EULA=Y only for an instance whose record says who accepted
// Microsoft's licence.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// sqlServerBackend is spec's server. An instance with no acceptance on
// record gets no ACCEPT_EULA, so its server does not start: the API never
// creates one (instances.insert refuses it), and a record edited by hand
// cannot start one either.
func sqlServerBackend(spec sqladmin.Spec) components.Backend {
	pid, _ := sqladmin.MSSQLPID(spec.DatabaseVersion)
	return components.CloudSQLServerBackend(spec.ServerName(), spec.DatabaseVersion, pid, spec.SAPassword,
		eulaAccepted(spec.MSSQLEULA))
}

// eulaAccepted is whether a an acceptance record names who accepted and
// when.
func eulaAccepted(a *sqladmin.EULAAcceptance) bool {
	return a != nil && a.AcceptedBy != "" && a.AcceptedAt != ""
}

// mssqlEULAOf is the acceptance of Microsoft's licence cfg was started
// with (`up --accept-mssql-eula`, CLOUDBURROW_ACCEPT_MSSQL_EULA=Y or the
// configuration file's acceptMssqlEula), recorded as made by the user
// running `up`, now; nil when it was not.
func mssqlEULAOf(cfg config.Config, now string) *sqladmin.EULAAcceptance {
	if !cfg.AcceptMSSQLEULA {
		return nil
	}
	via := sqladmin.EULAViaFile
	switch cfg.Source.MSSQLEULA {
	case "flag":
		via = sqladmin.EULAViaFlag
	case "env":
		via = sqladmin.EULAViaEnv
	}
	return &sqladmin.EULAAcceptance{AcceptedBy: sqladmin.LocalUser(), AcceptedAt: now, Via: via}
}

// mssqlEULAFile is where `up` records the acceptance it was started with,
// in the instance's directory, for `status`; it is removed when `up` is
// started without one.
const mssqlEULAFile = "mssql-eula.json"

func recordMSSQLEULA(cfg config.Config, a *sqladmin.EULAAcceptance) error {
	path := filepath.Join(cfg.InstanceDir(), mssqlEULAFile)
	if a == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// mssqlEULAStatus is what `status` says of Microsoft's SQL Server licence:
// the acceptance `up` was started with, and each SQL Server instance's own.
type mssqlEULAStatus struct {
	Up        *sqladmin.EULAAcceptance            `json:"up,omitempty"`
	Instances map[string]*sqladmin.EULAAcceptance `json:"instances,omitempty"`
}

func readMSSQLEULAStatus(cfg config.Config) mssqlEULAStatus {
	var st mssqlEULAStatus
	if b, err := os.ReadFile(filepath.Join(cfg.InstanceDir(), mssqlEULAFile)); err == nil {
		var a sqladmin.EULAAcceptance
		if json.Unmarshal(b, &a) == nil {
			st.Up = &a
		}
	}
	if path := sqlInstancesStatePath(cfg); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			var specs []sqladmin.Spec
			if json.Unmarshal(b, &specs) == nil {
				for _, sp := range specs {
					if sqladmin.IsSQLServer(sp.DatabaseVersion) {
						if st.Instances == nil {
							st.Instances = map[string]*sqladmin.EULAAcceptance{}
						}
						st.Instances[sp.Name] = sp.MSSQLEULA
					}
				}
			}
		}
	}
	return st
}

// mssqlEULALines are status's lines for st.
func mssqlEULALines(st mssqlEULAStatus) []string {
	var out []string
	if st.Up != nil {
		out = append(out, fmt.Sprintf("SQL Server licence: accepted by %s at %s via %s", st.Up.AcceptedBy, st.Up.AcceptedAt, st.Up.Via))
	} else {
		out = append(out, "SQL Server licence: not accepted (cloudburrow up --accept-mssql-eula accepts it for every instance)")
	}
	names := make([]string, 0, len(st.Instances))
	for n := range st.Instances {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if a := st.Instances[n]; a != nil {
			out = append(out, fmt.Sprintf("  %s: accepted by %s at %s via %s", n, a.AcceptedBy, a.AcceptedAt, a.Via))
		} else {
			out = append(out, fmt.Sprintf("  %s: no acceptance on record; its server is not started", n))
		}
	}
	return out
}

// mssqlEULAReport is status --format json's mssql_eula: nil when there is
// no acceptance to report.
func mssqlEULAReport(cfg config.Config) *mssqlEULAStatus {
	return mssqlEULAReportOf(readMSSQLEULAStatus(cfg))
}

// mssqlEULAReportOf is mssqlEULAReport for an acceptance status already read.
func mssqlEULAReportOf(st mssqlEULAStatus) *mssqlEULAStatus {
	if st.Up == nil && len(st.Instances) == 0 {
		return nil
	}
	return &st
}

// ReadServerFile, WriteServerFile and RemoveServerFile move the .bak
// files of a SQL Server instance's backups, restores, clones and BAK
// imports and exports (sqladmin.ServerFiles, #1916) in and out of its
// server's container, through `kubectl exec`, as the image's own user
// (mssql, or root on 2017), whose server reads and writes them. Only
// paths in the server's volume under /var/opt/mssql/ are touched.
func (p *sqlProvisioner) ReadServerFile(ctx context.Context, server, path string, w io.Writer) error {
	if err := mssqlPath(path); err != nil {
		return err
	}
	return podExec(p.cfg, p.serverDeployment(server))(ctx, nil, w, "cat", "--", path)
}

func (p *sqlProvisioner) WriteServerFile(ctx context.Context, server, path string, r io.Reader) error {
	return writeServerFile(ctx, podExec(p.cfg, p.serverDeployment(server)), path, r)
}

// writeServerFile is WriteServerFile through exec (copyIntoContainer,
// #3238). The path is passed as an argument, never in the script.
func writeServerFile(ctx context.Context, exec containerExec, path string, r io.Reader) error {
	if err := mssqlPath(path); err != nil {
		return err
	}
	return copyIntoContainer(ctx, exec, path, r)
}

func (p *sqlProvisioner) RemoveServerFile(ctx context.Context, server, path string) error {
	if err := mssqlPath(path); err != nil {
		return err
	}
	return podExec(p.cfg, p.serverDeployment(server))(ctx, nil, io.Discard, "rm", "-f", "--", path)
}

var _ sqladmin.ServerFiles = (*sqlProvisioner)(nil)

// serverDeployment is the Deployment whose pod runs server: its primary
// node's, which a failover of a REGIONAL instance changes.
func (p *sqlProvisioner) serverDeployment(server string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return nodeName(server, p.primaries[server])
}

// mssqlPath refuses a path outside the server's volume.
func mssqlPath(path string) error {
	if !strings.HasPrefix(path, "/var/opt/mssql/") || strings.Contains(path, "..") {
		return fmt.Errorf("%q is not a path in a SQL Server server's volume", path)
	}
	return nil
}

// High availability of a SQL Server instance (#1916). Cloud SQL's
// standby takes over the instance's regional persistent disk, "each write
// made to the primary instance is replicated to persistent disks in both
// zones" (docs.cloud.google.com/sql/docs/sqlserver/high-availability):
// here both servers mount the instance's one volume, and only one runs at
// a time, so the standby has every committed transaction. A failover
// stops the primary's server (SQL Server checkpoints and shuts down on
// SIGTERM), then starts the standby's on the same volume behind the
// instance's Service, which recovers each database from its log, as SQL
// Server does after any stop. The old primary's Deployment stays, with no
// pod, as the new standby. Two SQL Servers never open the same files:
// the standby's Deployment is applied only once the primary's pod is
// gone, and every Deployment is replaced, not rolled (Recreate).

// sqlServerNodeBackend is server node of spec, on the volume of node 0.
func sqlServerNodeBackend(spec sqladmin.Spec, node int) components.Backend {
	b := sqlServerBackend(spec)
	b.Name = nodeName(spec.ServerName(), node)
	b.ClaimName = components.SQLInstancePrefix + spec.ServerName() + "-data"
	b.OwnsClaim = true
	if node == 0 {
		b.Selects = nodeName(spec.ServerName(), spec.PrimaryNode())
	}
	return b
}

// sqlServerStandby makes sure the non-primary server has no pod; for a
// ZONAL instance it removes that server's Deployment, never the volume,
// which the primary's server uses.
func (p *sqlProvisioner) sqlServerStandby(ctx context.Context, spec sqladmin.Spec) error {
	if spec.HAEpochs == [2]int{} {
		return nil // never had a standby
	}
	sb := nodeName(spec.ServerName(), 1-spec.PrimaryNode())
	if spec.Regional() {
		_, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "scale", "deployment/"+sb, "--replicas=0")
		if err != nil && !strings.Contains(err.Error(), "NotFound") && !strings.Contains(err.Error(), "not found") {
			return err
		}
		return nil
	}
	obj := []string{"deployment/" + sb}
	if spec.PrimaryNode() == 0 {
		obj = append(obj, "service/"+sb)
	}
	_, err := p.inst.Kubectl(ctx, append(append([]string{"-n", p.inst.Namespace, "delete"}, obj...), "--ignore-not-found", "--wait=true")...)
	return err
}

// sqlServerFailover stops from's primary server and starts to's on the
// same volume.
func (p *sqlProvisioner) sqlServerFailover(ctx context.Context, from, to sqladmin.Spec) error {
	oldPrimary := nodeName(from.ServerName(), from.PrimaryNode())
	if err := p.applyService(ctx, to); err != nil {
		return err
	}
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "scale", "deployment/"+oldPrimary, "--replicas=0"); err != nil {
		return err
	}
	if _, err := p.inst.Kubectl(ctx, "-n", p.inst.Namespace, "wait", "--for=delete", "pod", "-l", "app="+oldPrimary,
		"--timeout=180s"); err != nil && !strings.Contains(err.Error(), "no matching resources") {
		return fmt.Errorf("stop the primary %s: %w", oldPrimary, err)
	}
	// The host tunnel and the connector reach the instance's Service,
	// which now selects the new primary, as on a PostgreSQL or MySQL
	// failover.
	return p.Start(ctx, to)
}
