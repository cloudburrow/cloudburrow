package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/egress"
	"github.com/cloudburrow/cloudburrow/internal/googlerelay"
)

// googleAPIsRelayService is the shared Google API relay's published name
// (#2689): a Service of its own, cloudburrow-host-googleapis, at HTTPS's
// port, which the cluster's DNS answers every *.googleapis.com name with
// (cluster.GoogleAPIsRule).
const googleAPIsRelayService = "googleapis"

// googleAPIsRelayTarget is the name the cluster's DNS answers every
// *.googleapis.com name with: the relay's Service.
func googleAPIsRelayTarget(cfg config.Config) string {
	return dedicatedServiceName(googleAPIsRelayService) + "." + cfg.Cluster.Namespace + ".svc.cluster.local"
}

// googleAPIsRelayDir keeps the relay's CA from one `up` to the next.
func googleAPIsRelayDir(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "googleapis-relay")
}

// googleAPIsRelay runs the shared relay (internal/googlerelay) on a port
// of the instance's range, handing each API the instance serves to its
// port (internal/egress's map, the one the outbound dispatchers use) and
// refusing the rest.
type googleAPIsRelay struct {
	cfg   config.Config
	out   io.Writer
	relay *googlerelay.Relay
}

func (g *googleAPIsRelay) Name() string { return "googleapis-relay" }

func (g *googleAPIsRelay) Start(context.Context) error {
	served := func(api string) string {
		if f := egress.Local(); f != nil {
			return f(api)
		}
		return ""
	}
	r, err := googlerelay.Serve(net.JoinHostPort(g.cfg.BindAddress, "0"), googleAPIsRelayDir(g.cfg), served,
		func(format string, args ...any) { fmt.Fprintf(g.out, "  "+format+"\n", args...) })
	if err != nil {
		return fmt.Errorf("the shared Google API relay: %w", err)
	}
	g.relay = r
	return nil
}

// Addr is the relay's bound address, "" before Start.
func (g *googleAPIsRelay) Addr() string {
	if g == nil {
		return ""
	}
	return g.relay.Addr()
}

func (g *googleAPIsRelay) Stop(context.Context) error {
	if g == nil || g.relay == nil {
		return nil
	}
	err := g.relay.Close()
	g.relay = nil
	return err
}
