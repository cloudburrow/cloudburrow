package main

import (
	"fmt"
	"net"
	"strconv"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// earlyPort is a host endpoint whose address something is told before its
// server binds: the in-cluster fronts' and the storage server's arguments,
// and their NetworkPolicies' egress ports, are written as the components
// are configured, which is before the CLI-hosted APIs start.
type earlyPort struct {
	what string
	port *int
	on   bool
}

// earlyPorts are cfg's endpoints that are named before they bind (see
// earlyPort), each with whether this instance serves it.
func earlyPorts(cfg *config.Config) []earlyPort {
	return []earlyPort{
		// The BigQuery and Pub/Sub fronts and the storage server read
		// Resource Manager (--resourcemanager, --iam-check; #1392, #1532,
		// #1879, #2341), and Workbench's notebooks list projects with it
		// (#2198). It always runs.
		{"Resource Manager", &cfg.Endpoints.ResourceManager, true},
		// The storage server verifies the URLs IAM service accounts sign
		// against the metadata server's certificates (#1787), and the
		// credentials' token_uri names it. It always runs.
		{"the metadata server", &cfg.Endpoints.Metadata, true},
		// The Pub/Sub, Firestore, Cloud Storage and Spanner fronts reach
		// Cloud KMS (#1874, #1881, #1938, #1950).
		{"Cloud KMS", &cfg.Endpoints.KMS, serviceEnabled(*cfg, config.ServiceKMS)},
		// The BigQuery front runs imported ONNX and TensorFlow models and
		// Apache Spark procedures on these (#1711, #1775, #2104).
		{"the ONNX runner", &cfg.Endpoints.ONNX, onnxRunnerEnabled(*cfg)},
		{"the TensorFlow converter", &cfg.Endpoints.TFConvert, tfConverterEnabled(*cfg)},
		{"the Spark procedure runner", &cfg.Endpoints.Spark, sparkRunnerEnabled(*cfg)},
	}
}

// pinEarlyPorts gives every OS-assigned (0) endpoint of earlyPorts that
// this instance serves a port now, from the instance's range (holdPort),
// and keeps it bound until its server takes it (takeHeldPort), as
// pinKMSPort and pinLocalAIPort do. Without it `up --port-resourcemanager
// 0` wrote cloudburrow-host:0 into the fronts' arguments and NetworkPolicy
// egress port 0, which the API server refuses (#2399), and an OS-assigned
// metadata, Cloud KMS, ONNX, TensorFlow or Spark port left the front
// without the address at all. It runs after the preflight port checks,
// which would otherwise find the held ports taken.
func pinEarlyPorts(cfg *config.Config) error {
	for _, p := range earlyPorts(cfg) {
		if !p.on || *p.port != 0 {
			continue
		}
		port, err := holdPort(cfg.BindAddress)
		if err != nil {
			return fmt.Errorf("choose a port for %s: %w", p.what, err)
		}
		*p.port = port
	}
	return nil
}

// heldAddr is the address holdPort keyed port's listener by.
func heldAddr(cfg config.Config, port int) string {
	return net.JoinHostPort(cfg.BindAddress, strconv.Itoa(port))
}

// liveLoopback is the loopback address of the port the server named name
// bound, as live (the running instance's bound addresses) reports it, or
// of port when live has none yet. A lazy reader of an endpoint (Workbench's
// notebooks) asks this rather than the configuration, whose port is 0 when
// the OS chose it.
func liveLoopback(live func() map[string]string, name string, port int) string {
	if live != nil {
		if _, p, err := net.SplitHostPort(live()[name]); err == nil {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				return loopbackPort(n)
			}
		}
	}
	return loopbackPort(port)
}
