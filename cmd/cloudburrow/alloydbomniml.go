package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// AlloyDB AI's model calls on the AlloyDB Omni engine (#2290): the relay
// (alloydb.OmniRelay) that Omni's ML agent signs in to and calls Vertex
// AI through, published to the cluster on a Service of its own at port
// 443, whose cluster IP each Omni server's /etc/hosts gives Google's names
// (components.WithAlloyDBOmniML).

// alloyDBOmniRelayService is the relay's published name.
const alloyDBOmniRelayService = "alloydb-googleapis"

// alloyDBOmniRelayPortFile keeps the relay's port from one `up` to the
// next, and is what `env` reads it from.
func alloyDBOmniRelayPortFile(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "alloydb-omni-relay-port")
}

// alloyDBOmniKeysDir is where each server's service account key is kept.
func alloyDBOmniKeysDir(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "alloydb-ml-keys")
}

// alloyDBRelayWait bounds how long an Omni server's start waits for the
// relay's Service to be published, and alloyDBRelayPoll how often it
// looks (#2681); tests shorten them.
var (
	alloyDBRelayWait = 2 * time.Minute
	alloyDBRelayPoll = time.Second
)

// serveOmniRelay starts the relay at the port it had before when it is
// free; serveOmniRelayLocked does it with relayMu held.
func (s *alloyDBService) serveOmniRelay(api *alloydb.Server) error {
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	s.relayStopped = false
	_, err := s.serveOmniRelayLocked(api)
	return err
}

func (s *alloyDBService) serveOmniRelayLocked(api *alloydb.Server) (*alloydb.OmniRelay, error) {
	host := s.cfg.BindAddress
	var r *alloydb.OmniRelay
	var err error
	if b, rerr := os.ReadFile(alloyDBOmniRelayPortFile(s.cfg)); rerr == nil {
		if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
			r, err = api.ServeOmniRelay(net.JoinHostPort(host, strconv.Itoa(p)), alloyDBOmniKeysDir(s.cfg))
		}
	}
	if r == nil {
		if r, err = api.ServeOmniRelay(net.JoinHostPort(host, "0"), alloyDBOmniKeysDir(s.cfg)); err != nil {
			return nil, err
		}
	}
	_, port, _ := net.SplitHostPort(r.Addr())
	_ = os.WriteFile(alloyDBOmniRelayPortFile(s.cfg), []byte(port+"\n"), 0o644)
	s.omniRelay = r
	return r, nil
}

// relay is the relay serving now, nil when none is.
func (s *alloyDBService) relay() *alloydb.OmniRelay {
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	return s.omniRelay
}

// ensureOmniRelay is the relay serving now, started again when it is not
// (its start at `up` failed): a relay that comes back is picked up.
func (s *alloyDBService) ensureOmniRelay(api *alloydb.Server) (*alloydb.OmniRelay, error) {
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	if s.omniRelay != nil {
		return s.omniRelay, nil
	}
	if s.relayStopped {
		return nil, errors.New("AlloyDB is stopping")
	}
	r, err := s.serveOmniRelayLocked(api)
	if err == nil {
		s.logf("AlloyDB: the AlloyDB Omni model relay is serving at %s", r.Addr())
	}
	return r, err
}

// relayServiceIP is the relay's Service's cluster IP as the cluster-host
// publication reads it now, "" while it is not published.
func (s *alloyDBService) relayServiceIP() string {
	if s.host == nil {
		return ""
	}
	return s.host().ServiceIP(alloyDBOmniRelayService)
}

// wireOmniML gives the engine the relay's keys and each Omni server's ML
// settings, whether or not the relay started: an Omni server's start
// starts it again when it is not serving, waits for its Service, and
// fails when either never comes (withOmniML).
func (s *alloyDBService) wireOmniML(api *alloydb.Server) {
	s.engine.mlKey = func(server, project string) ([]byte, error) {
		if r := s.relay(); r != nil {
			return r.Key(server, project)
		}
		return nil, nil
	}
	s.engine.removeKey = func(server string) {
		if r := s.relay(); r != nil {
			r.RemoveKey(server)
		}
	}
	s.engine.omniML = func(ctx context.Context, spec alloydb.ServerSpec) (components.AlloyDBOmniML, error) {
		r, err := s.ensureOmniRelay(api)
		if err != nil {
			return components.AlloyDBOmniML{}, fmt.Errorf("CloudBurrow's AlloyDB Omni model relay is not running: %w", err)
		}
		return omniRelaySettings(ctx, spec, r.Key, s.relayServiceIP, api.CACertPEM(), alloyDBRelayWait, alloyDBRelayPoll)
	}
}

// omniRelaySettings are spec's ML agent's settings: its key, and the
// relay's Service's cluster IP, read again every poll until it is
// published (a relay published, or published again, meanwhile is picked
// up) for at most wait, after which it fails naming the relay.
func omniRelaySettings(ctx context.Context, spec alloydb.ServerSpec, key func(server, project string) ([]byte, error),
	relayIP func() string, ca string, wait, poll time.Duration) (components.AlloyDBOmniML, error) {
	k, err := key(spec.Server, spec.Project)
	if err != nil {
		return components.AlloyDBOmniML{}, fmt.Errorf("its service account key from CloudBurrow's AlloyDB Omni model relay: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		if ip := relayIP(); ip != "" {
			return components.AlloyDBOmniML{RelayIP: ip, Names: alloydb.OmniPinnedNames(), Key: k, CAPEM: ca}, nil
		}
		if !time.Now().Before(deadline) {
			return components.AlloyDBOmniML{}, fmt.Errorf("CloudBurrow's AlloyDB Omni model relay (Service %s) was not published in the cluster within %s",
				dedicatedServiceName(alloyDBOmniRelayService), wait)
		}
		select {
		case <-ctx.Done():
			return components.AlloyDBOmniML{}, fmt.Errorf("waiting for CloudBurrow's AlloyDB Omni model relay (Service %s): %w",
				dedicatedServiceName(alloyDBOmniRelayService), ctx.Err())
		case <-time.After(poll):
		}
	}
}

// OmniRelayAddr is the relay's bound address, "" when it is not serving.
func (s *alloyDBService) OmniRelayAddr() string {
	if s == nil {
		return ""
	}
	if r := s.relay(); r != nil {
		return r.Addr()
	}
	return ""
}

// recordedAlloyDBOmniRelay is the relay's address as `up` last bound it,
// for `env`: "" when it never was.
func recordedAlloyDBOmniRelay(cfg config.Config) string {
	b, err := os.ReadFile(alloyDBOmniRelayPortFile(cfg))
	if err != nil {
		return ""
	}
	p, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || p <= 0 {
		return ""
	}
	host := cfg.BindAddress
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(p))
}

// withOmniML gives b, an Omni server's backend, its ML agent's settings.
// An Omni server never starts without them (#2681): with no relay, or no
// published Service for it in time, its start fails with an error naming
// the relay, so its google_ml_integration never has a Google endpoint to
// fall back to. A server on PostgreSQL is unchanged: its calls go to the
// model gateway.
func (e *alloyDBEngine) withOmniML(ctx context.Context, b components.Backend, spec alloydb.ServerSpec) (components.Backend, error) {
	omni := components.AlloyDBOmniImage(spec.Version)
	if !spec.Omni.Accepted() || omni == "" || b.Image != omni {
		return b, nil
	}
	fail := func(why error) (components.Backend, error) {
		return b, fmt.Errorf("AlloyDB Omni server %s is not started without CloudBurrow's model relay, so its google_ml_integration calls never reach Google: %w",
			spec.Server, why)
	}
	if e.omniML == nil {
		return fail(errors.New("the relay is not configured"))
	}
	ml, err := e.omniML(ctx, spec)
	switch {
	case err != nil:
		return fail(err)
	case ml.RelayIP == "" || len(ml.Key) == 0:
		return fail(errors.New("the relay gave no address or key"))
	}
	return components.WithAlloyDBOmniML(b, ml), nil
}
