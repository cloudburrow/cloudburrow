package main

// Google's Ops Agent in VM images (#2139): the agent (Fluent Bit and the
// OpenTelemetry Collector, installed at a pinned version from Google's
// package repository, internal/service/compute/guest/Dockerfile.*) writes
// a VM's logs and metrics to this instance's Cloud Logging and Cloud
// Monitoring. The guest is told where they are by two variables of its
// pod, each an in-cluster host:port of the cloudburrow-host Service
// (clusterHost.InCluster); the guest's fence (usr/lib/cloudburrow/ops-agent)
// resolves them and lets the agent's processes send to those two
// addresses and nothing else, and the agent does not start without them.
// Both are published to the cluster whenever Compute Engine is served
// (up.go). Cloud Logging is its own port, in the clear, where Fluent Bit
// presents the VM's service account's token; Cloud Monitoring is the
// instance's Google API relay (internal/googlerelay), as the Collector's
// exporter presents one only over TLS (#3435).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

const (
	// opsAgentLoggingEnv and opsAgentMonitoringEnv name the variables.
	opsAgentLoggingEnv    = "CLOUDBURROW_LOGGING_HOST"
	opsAgentMonitoringEnv = "CLOUDBURROW_MONITORING_HOST"
)

// telemetryHosts are the in-cluster addresses of Logging and of the relay
// that serves Monitoring, ""
// for one not served.
func (s *computeService) telemetryHosts() (logging, monitoring string) {
	if s == nil || s.opsAgentHosts == nil {
		return "", ""
	}
	return s.opsAgentHosts()
}

// opsAgentEnv is the pod's environment for the guest's Ops Agent: the
// variable of each endpoint that is served, none when neither is.
func (b *computeVMs) opsAgentEnv() []any {
	if b.opsAgentHosts == nil {
		return nil
	}
	logging, monitoring := b.opsAgentHosts()
	var env []any
	if logging != "" {
		env = append(env, map[string]string{"name": opsAgentLoggingEnv, "value": logging})
	}
	if monitoring != "" {
		env = append(env, map[string]string{"name": opsAgentMonitoringEnv, "value": monitoring})
	}
	return env
}

// renewOpsAgent, the end of the pod's seed script, puts the image's Ops
// Agent script (compute.OpsAgentScript) on a boot disk an earlier release
// seeded: the disk keeps /usr, and that release's script points the agent
// at an address the pod's environment no longer names (#3435). A disk
// without the script is left without it.
const renewOpsAgent = "; if [ -f " + compute.OpsAgentScriptPath + " ] && [ -f /disk" + compute.OpsAgentScriptPath +
	" ]; then cp -a " + compute.OpsAgentScriptPath + " /disk" + compute.OpsAgentScriptPath + "; fi"

// opsAgentHostsWait bounds how long adoptOpsAgent waits for the addresses:
// up takes VMs back before it publishes its services to the cluster.
const opsAgentHostsWait = 10 * time.Minute

// adoptOpsAgent brings the Ops Agent of a VM started by an earlier release,
// and taken back running (Adopt, Resume), to this one's Cloud Monitoring:
// the pod's environment names the port that release's agent wrote metrics
// to without a credential, which is refused now (#3413), and cannot be
// changed. It runs in the background: the VM is usable meanwhile, and a
// failure is only the agent's.
func (b *computeVMs) adoptOpsAgent(vm compute.VMSpec) {
	if b.opsAgentHosts == nil || b.bg == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(b.bg, opsAgentHostsWait)
		defer cancel()
		logging, monitoring := b.opsAgentHosts()
		for monitoring == "" {
			select {
			case <-ctx.Done():
				return // Cloud Monitoring is not served.
			case <-time.After(2 * time.Second):
			}
			logging, monitoring = b.opsAgentHosts()
		}
		if _, err := b.kubectl(ctx, "exec", vm.Key, "-c", "vm", "--", "sh", "-c", adoptOpsAgentScript(logging, monitoring)); err != nil && ctx.Err() == nil {
			b.logf("instance %s: its Ops Agent was not pointed at this release's Cloud Monitoring; stop and start the instance to do it: %v", vm.Name, err)
		}
	}()
}

// adoptOpsAgentScript installs this release's Ops Agent script in a
// running guest and starts the fence again with the addresses, and with it
// the agent, where it runs (its units require the fence's). It does
// nothing in a guest without the agent, or that has both already.
func adoptOpsAgentScript(logging, monitoring string) string {
	script := compute.OpsAgentScript()
	sum := sha256.Sum256(script)
	return fmt.Sprintf(`set -e
f=%[1]s
[ -f $f ] || exit 0
have=$(sha256sum < $f)
[ "${have%%%% *}" != %[2]s ] || [ "$%[4]s" != "%[6]s" ] || exit 0
echo %[3]s | base64 -d > $f.new
chmod 755 $f.new
mv $f.new $f
systemctl set-environment %[5]s="%[7]s" %[4]s="%[6]s"
systemctl --no-block try-restart cloudburrow-ops-agent-fence.service
`, compute.OpsAgentScriptPath, hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(script),
		opsAgentMonitoringEnv, opsAgentLoggingEnv, monitoring, logging)
}
