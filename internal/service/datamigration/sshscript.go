package datamigration

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// generateSshScript (#2257): the script that sets up a migration job's
// reverse SSH tunnel, as Google's reference and guides describe it
// (https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.migrationJobs/generateSshScript,
// .../mysql/configure-connectivity-reverse-ssh-tunnel and
// .../postgres/configure-connectivity-reverse-ssh-tunnel, read
// 2026-12-01). The request names the bastion VM (vm, "Bastion VM
// Instance name to use or to create"), the port "that will be open on
// the bastion host" (vmPort), and either vmCreationConfig (vmMachineType,
// required; vmZone; subnet) or vmSelectionConfig (vmZone, required). The
// script, run "on a machine that has access to both the source database
// and the Compute Engine VM":
//
//   - with vmCreationConfig, creates the VM with `gcloud compute instances
//     create` ("By default, the script generates a public IP"; Google's
//     guide has `--no-address` added for a private one) in the subnet its
//     `export SUBNET_NAME` line names, and sets sshd's GatewayPorts yes,
//     which a selected VM must have set by hand ("set the GatewayPorts
//     parameter to yes in the /etc/ssh/sshd_config file");
//   - "Configures the Compute Engine VM as an SSH tunnel bastion server"
//     and "Establishes a secure SSH connection between the source database
//     and the VPC": `gcloud compute ssh` to the VM with a remote forward
//     of vmPort to the source profile's host and port (Google's guide adds
//     `--internal-ip` for a private VM);
//   - prints the VM's IP, which the job's reverseSshConnectivity.vmIp
//     takes ("copy the VM server IP from the script output").
//
// Google does not publish the script itself, so its exact text is
// CloudBurrow's (UNVERIFIED (re-read 2026-12-01)). It never reaches outside the machine: it
// exports, before any gcloud command, the settings that send gcloud's
// Compute Engine calls and every credential refresh to this instance and
// keep gcloud from Google's metadata, usage reporting and update check
// (Options.ScriptEnv, the same values as `cloudburrow env`), and
// `gcloud compute ssh` dials the port this instance forwards to the VM's
// sshd on 127.0.0.1 (cloudburrowSshAddress), as docs/compute.md
// describes.

// vmNameRE is a Compute Engine instance name.
var vmNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// zoneRE is a Compute Engine zone.
var zoneRE = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+-[a-z]$`)

// subnetRE is a subnet's name or path.
var subnetRE = regexp.MustCompile(`^([a-z]([-a-z0-9]{0,61}[a-z0-9])?|projects/[^/\s'"]+/regions/[a-z0-9-]+/subnetworks/[a-z]([-a-z0-9]{0,61}[a-z0-9])?)$`)

// machineTypeRE is a machine type's name.
var machineTypeRE = regexp.MustCompile(`^[a-z0-9][-a-z0-9]{0,62}$`)

func (s *Server) GenerateSshScript(_ context.Context, req *dmspb.GenerateSshScriptRequest) (*dmspb.SshScript, error) {
	vm := req.GetVm()
	switch {
	case vm == "":
		return nil, apierror.InvalidArgument("vm is required")
	case !vmNameRE.MatchString(vm):
		return nil, apierror.InvalidArgument("vm %q is not a Compute Engine instance name", vm)
	case req.GetVmPort() <= 0 || req.GetVmPort() > 65535:
		// UNVERIFIED (re-read 2026-12-01): Google's reference does not mark vmPort required
		// nor name a default; the script needs a port to forward.
		return nil, apierror.InvalidArgument("vm_port %d must be between 1 and 65535", req.GetVmPort())
	}
	create := req.GetVmCreationConfig()
	sel := req.GetVmSelectionConfig()
	var zone, machine, subnet string
	switch {
	case create != nil:
		machine, zone, subnet = create.GetVmMachineType(), create.GetVmZone(), create.GetSubnet()
		if machine == "" {
			return nil, apierror.InvalidArgument("vm_creation_config.vm_machine_type is required")
		}
		if !machineTypeRE.MatchString(machine) {
			return nil, apierror.InvalidArgument("vm_creation_config.vm_machine_type %q is not a machine type", machine)
		}
		if subnet != "" && !subnetRE.MatchString(subnet) {
			return nil, apierror.InvalidArgument("vm_creation_config.subnet %q is not a subnet's name or projects/{project}/regions/{region}/subnetworks/{subnet}", subnet)
		}
	case sel != nil:
		zone = sel.GetVmZone()
		if zone == "" {
			return nil, apierror.InvalidArgument("vm_selection_config.vm_zone is required")
		}
	default:
		return nil, apierror.InvalidArgument("one of vm_creation_config or vm_selection_config is required")
	}
	s.mu.Lock()
	j, err := s.jobLocked(req.GetMigrationJob())
	var src Source
	if err == nil {
		var p *dmspb.ConnectionProfile
		if p, err = s.profileLocked(j.GetSource()); err == nil {
			src = sourceOf(p)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m := jobRE.FindStringSubmatch(j.GetName())
	project, region := m[1], m[2]
	if zone == "" {
		// UNVERIFIED (re-read 2026-12-01): Google names no default zone for the bastion; its
		// TCP proxy script's default is the region's "-b" zone.
		zone = region + "-b"
	}
	if !zoneRE.MatchString(zone) {
		return nil, apierror.InvalidArgument("the VM zone %q is not a zone", zone)
	}
	if src.Host == "" || src.Port == 0 {
		return nil, failedPrecondition("migration job %s's source %s names no host and port to tunnel to", j.GetName(), j.GetSource())
	}
	if s.opts.ScriptEnv == nil {
		return nil, failedPrecondition("the script runs gcloud compute against this instance's Compute Engine: start the instance with --services including compute")
	}
	env, err := s.opts.ScriptEnv()
	if err != nil {
		return nil, failedPrecondition("the script's gcloud settings: %v", err)
	}
	return &dmspb.SshScript{Script: sshScript(sshScriptParams{Job: j.GetName(), Project: project, Zone: zone, VM: vm,
		Port: int(req.GetVmPort()), Create: create != nil, Machine: machine, Subnet: subnet,
		SourceHost: src.Host, SourcePort: src.Port, Env: env})}, nil
}

// sshScriptParams are what the script is written from.
type sshScriptParams struct {
	Job, Project, Zone, VM string
	Port                   int
	Create                 bool
	Machine, Subnet        string
	SourceHost             string
	SourcePort             int
	Env                    []string
}

// sq quotes s for a POSIX shell.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// sshScript is generateSshScript's script.
func sshScript(p sshScriptParams) string {
	var b strings.Builder
	w := func(lines ...string) {
		for _, l := range lines {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	w("#!/bin/bash",
		"# Database Migration Service: the reverse SSH tunnel of migration job",
		"# "+p.Job+".",
		"# Run it on a machine that has access to both the source database and the",
		"# Compute Engine VM. It configures the Compute Engine VM as an SSH tunnel",
		"# bastion server and establishes a secure SSH connection between the source",
		"# database and the VPC.",
		"#",
		"# CloudBurrow: every gcloud command below goes to this CloudBurrow instance",
		"# (the exports that follow), and ssh dials the port it forwards to the VM on",
		"# 127.0.0.1: nothing leaves this machine.",
		"# Each command reads nothing from stdin, so the script can be piped to bash.",
		"set -euo pipefail",
		"")
	for _, e := range p.Env {
		w("export " + e)
	}
	w("export CLOUDSDK_CORE_PROJECT="+sq(p.Project),
		"",
		"export PROJECT_ID="+sq(p.Project),
		"export ZONE="+sq(p.Zone),
		"export VM_NAME="+sq(p.VM),
		"export VM_PORT="+strconv.Itoa(p.Port),
		"export SOURCE_DB_LOCAL_IP="+sq(p.SourceHost),
		"export SOURCE_DB_LOCAL_PORT="+strconv.Itoa(p.SourcePort))
	if p.Create {
		subnet := p.Subnet
		if subnet == "" {
			subnet = "default"
		}
		w("export VM_MACHINE_TYPE="+sq(p.Machine),
			"# For a bastion VM on a shared VPC subnet, name the full subnetwork path:",
			"# export SUBNET_NAME=projects/myproject/regions/myregion/subnetworks/mysubnetwork",
			"export SUBNET_NAME="+sq(subnet),
			"",
			"# Create the bastion VM. The script gives it a public IP; for a private one,",
			"# add --no-address here and --internal-ip to gcloud compute ssh below.",
			`gcloud compute instances create "${VM_NAME}" \`,
			`  --project="${PROJECT_ID}" \`,
			`  --zone="${ZONE}" \`,
			`  --machine-type="${VM_MACHINE_TYPE}" \`,
			`  --subnet="${SUBNET_NAME}" \`,
			`  --image-family=debian-12 \`,
			`  --image-project=debian-cloud \`,
			`  --metadata=startup-script='#!/bin/bash`,
			`grep -q "^GatewayPorts yes" /etc/ssh/sshd_config || { echo "GatewayPorts yes" >> /etc/ssh/sshd_config; systemctl restart sshd.service || systemctl restart ssh.service; }' </dev/null`)
	} else {
		w("",
			"# The existing VM's sshd must have GatewayPorts yes in /etc/ssh/sshd_config",
			"# (then: sudo systemctl restart sshd.service).")
	}
	w("",
		"# The address this instance forwards to the VM's sshd.",
		"for i in $(seq 1 60); do",
		`  SSH_ADDRESS="$(gcloud compute instances describe "${VM_NAME}" --project="${PROJECT_ID}" --zone="${ZONE}" --format='value(cloudburrowSshAddress)' </dev/null)"`,
		`  [ -n "${SSH_ADDRESS}" ] && break`,
		"  sleep 2",
		"done",
		`SSH_HOST="${SSH_ADDRESS%:*}"`,
		`SSH_PORT="${SSH_ADDRESS##*:}"`,
		`case "${SSH_HOST}" in 127.*|localhost) ;; *) echo "the VM's SSH address ${SSH_ADDRESS} is not on this machine" >&2; exit 1 ;; esac`,
		"",
		"# Wait for the VM's sshd (and, for a new VM, its GatewayPorts).",
		"ssh_vm() {",
		`  gcloud compute ssh "${VM_NAME}" --project="${PROJECT_ID}" --zone="${ZONE}" --strict-host-key-checking=no \`,
		`    --ssh-flag="-p ${SSH_PORT}" --ssh-flag="-o HostName=${SSH_HOST}" --ssh-flag="-o ConnectTimeout=10" "$@" </dev/null`,
		"}",
		"for i in $(seq 1 60); do",
		`  ssh_vm --command="grep -q '^GatewayPorts yes' /etc/ssh/sshd_config" && break`,
		"  sleep 5",
		"done",
		"",
		"# The VM server IP the migration job connects to.",
		`VM_IP="$(gcloud compute instances describe "${VM_NAME}" --project="${PROJECT_ID}" --zone="${ZONE}" --format='value(networkInterfaces[0].networkIP)' </dev/null)"`,
		`echo "VM server IP: ${VM_IP}"`,
		`echo "VM port: ${VM_PORT}"`,
		"",
		"# The tunnel: the VM's port VM_PORT forwards to the source database.",
		`ssh_vm -- -f -N -o ExitOnForwardFailure=yes -o ServerAliveInterval=60 \`,
		`  -R "0.0.0.0:${VM_PORT}:${SOURCE_DB_LOCAL_IP}:${SOURCE_DB_LOCAL_PORT}"`,
		`echo "The SSH tunnel to ${SOURCE_DB_LOCAL_IP}:${SOURCE_DB_LOCAL_PORT} is open on ${VM_IP}:${VM_PORT}."`)
	return b.String()
}
